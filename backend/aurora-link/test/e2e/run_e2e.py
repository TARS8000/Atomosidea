#!/usr/bin/env python3
# Aurora-Link 通し試験ランナー（Docs/AuroraLink.md §4.12）。
#
# Windows ホストで `python -I run_e2e.py` として動かす。標準ライブラリだけを使う
# （subprocess で docker / docker compose、urllib で 127.0.0.1:1818x の core を叩く）。
#
# シナリオごとに PASS / FAIL / SKIP を 1 行で出し、1 つでも FAIL なら終了コードを 0 以外にする。
# 失敗したときは関係するコンテナのログの末尾を出す。待ち時間はすべて上限つき。
#
# 使い方:
#   python -I run_e2e.py                全部のシナリオを動かす（build → up → 試験 → down -v）
#   python -I run_e2e.py --keep         最後に down しない（あとで docker compose ... で調べる）
#   python -I run_e2e.py --no-build     既にあるイメージを使う
#   python -I run_e2e.py --only 2,4,10  指定したシナリオだけ（1 を外すと、動いているスタックをそのまま使う）
#   python -I run_e2e.py --self-check   compose の検証と fakesite の build・単体試験だけ
#
# ノード：A・B（ふつう）、C（細工した中身を返す偽の Atomosidea の前に本物の edge・core）、
# D（A・B・C とつながるだけ。知らせで C を隔離するか）、attacker（鍵を持つ・持たない攻撃者）。
import argparse
import base64
import hashlib
import http.client
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
COMPOSE_FILE = os.path.join(HERE, "compose.e2e.yml")
SECCOMP_FILE = os.path.normpath(os.path.join(HERE, "..", "..", "seccomp", "aurora.json"))
PROJECT = "aurora-e2e"

PORTS = {"a": 18181, "b": 18182, "c": 18183, "d": 18184}
ADMIN = "Bearer admin-token"
USER = "Bearer user-token"
SUSPENDED_ADMIN = "Bearer suspended-admin-token"

EDGES = ["edge-a", "edge-b", "edge-c", "edge-d"]
CORES = ["core-a", "core-b", "core-c", "core-d"]
SITES = ["site-a", "site-b", "site-c", "site-d"]
HARDENED = SITES + EDGES + CORES + ["attacker"]

# edge の AuthTimeout は 10 秒（tcpbind の既定）。
AUTH_TIMEOUT = 10.0

PNG_MAGIC = b"\x89PNG\r\n\x1a\n"

# 方針 auto で「別々の鯖から隔離の知らせ」で隔離したときの理由の終わり（edge の reasonReportsSuffix）
REPORTS_REASON_SUFFIX = "鯖から隔離の知らせ"

results = []  # (name, status, detail)


def log(msg):
    print(msg, flush=True)


def record(name, ok, detail=""):
    status = "PASS" if ok else "FAIL"
    results.append((name, status, detail))
    log(f"[{status}] {name}" + (f" :: {detail}" if detail else ""))
    return ok


def skip(name, detail=""):
    results.append((name, "SKIP", detail))
    log(f"[SKIP] {name}" + (f" :: {detail}" if detail else ""))


# ---------------------------------------------------------------- docker compose

def compose(*args, check=True, capture=True, timeout=600):
    cmd = ["docker", "compose", "-p", PROJECT, "-f", COMPOSE_FILE, *args]
    r = subprocess.run(
        cmd,
        capture_output=capture,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=timeout,
    )
    if check and r.returncode != 0:
        out = (r.stdout or "") + (r.stderr or "")
        raise RuntimeError(f"compose {' '.join(args)} failed ({r.returncode}):\n{out}")
    return r


def compose_exec_json(service, *cmd, timeout=120, check=True):
    r = compose("exec", "-T", service, *cmd, timeout=timeout, check=check)
    return last_json(r.stdout)


def compose_run_json(service, *cmd, timeout=180):
    # run は一度きりのコンテナ。--rm で後片付けする。attacker のイメージは ENTRYPOINT が /aurora-attack なので、
    # cmd はサブコマンドから書く。
    r = compose("run", "--rm", "-T", service, *cmd, timeout=timeout)
    return last_json(r.stdout)


def last_json(text):
    # 出力はきれいに整形した 1 つの JSON（manifest）のことも、1 行ずつの JSON（attacker の結果）のこともある。
    # まず全体を 1 つの値として読み、だめなら本文の中の JSON 値を順に拾って最後のものを返す。
    stripped = text.strip()
    try:
        return json.loads(stripped)
    except json.JSONDecodeError:
        pass
    dec = json.JSONDecoder()
    last = None
    i, n = 0, len(text)
    while i < n:
        if text[i] in "{[":
            try:
                obj, end = dec.raw_decode(text, i)
                last = obj
                i = end
                continue
            except json.JSONDecodeError:
                pass
        i += 1
    if last is None:
        raise RuntimeError(f"no JSON in output:\n{text[:500]}")
    return last


def container_id(service):
    r = compose("ps", "-q", service)
    return r.stdout.strip()


def dump_logs(services, tail=40):
    for s in services:
        log(f"----- logs: {s} (last {tail}) -----")
        try:
            r = compose("logs", "--no-color", "--tail", str(tail), s, check=False, timeout=60)
            log(r.stdout.rstrip())
        except Exception as e:  # noqa: BLE001
            log(f"(could not read logs for {s}: {e})")


def service_logs(service, since=None):
    args = ["logs", "--no-color"]
    if since:
        args += ["--since", since]
    r = compose(*args, service, check=False, timeout=60)
    return r.stdout


# ---------------------------------------------------------------- HTTP (core)

def http_req(node, path, method="GET", token=None, body=None, timeout=15):
    url = f"http://127.0.0.1:{PORTS[node]}{path}"
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = token
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            try:
                return resp.status, dict(resp.headers), resp.read()
            except (http.client.IncompleteRead, ConnectionError, OSError) as e:
                # 途中で切られた（流し始めたあとの検査で切った）。-1 で返す
                return -1, dict(resp.headers), f"cut: {type(e).__name__}".encode()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()
    except urllib.error.URLError as e:
        return 0, {}, str(e.reason).encode()
    except (TimeoutError, socket.timeout):
        return 0, {}, b"timeout"
    except (http.client.HTTPException, ConnectionError, OSError) as e:
        return 0, {}, f"{type(e).__name__}: {e}".encode()


def http_json(node, path, method="GET", token=None, body=None, timeout=15):
    status, headers, data = http_req(node, path, method, token, body, timeout)
    parsed = None
    if data:
        try:
            parsed = json.loads(data)
        except (json.JSONDecodeError, UnicodeDecodeError):
            parsed = None
    return status, parsed, data


def wait_for(fn, timeout, interval=2.0, desc=""):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            ok, last = fn()
            if ok:
                return True, last
        except Exception as e:  # noqa: BLE001
            last = e
        time.sleep(interval)
    return False, last


# ---------------------------------------------------------------- invites / identities

def admin_invite(node, ttl_hours=168):
    status, js, raw = http_json(node, "/api/aurora/admin/invite", "POST", ADMIN, {"ttl_hours": ttl_hours})
    if status != 200 or not js or "code" not in js:
        raise RuntimeError(f"invite on {node}: {status} {raw[:200]!r}")
    return js["code"]


def add_peer(node, invite_code, allow_view=True, allow_share=True):
    status, js, raw = http_json(
        node, "/api/aurora/admin/peers", "POST", ADMIN,
        {"invite": invite_code, "allow_view": allow_view, "allow_share": allow_share},
    )
    if status != 200 or not js:
        raise RuntimeError(f"add_peer on {node}: {status} {raw[:200]!r}")
    return js


def delete_peer(node, node_id):
    status, _, _ = http_req(node, f"/api/aurora/admin/peers/{node_id}", "DELETE", ADMIN)
    return status


def admin_status(node):
    status, js, raw = http_json(node, "/api/aurora/admin/status", "GET", ADMIN)
    if status != 200 or not js:
        raise RuntimeError(f"admin status on {node}: {status} {raw[:200]!r}")
    return js


def node_id_of(node):
    return admin_status(node)["node_id"]


def decode_invite(code):
    # "aurora1." + base64url(JSON) + "." + base64url(sig)。中身の wg / ed を取り出す。
    parts = code.split(".")
    if len(parts) != 3 or parts[0] != "aurora1":
        raise RuntimeError(f"bad invite format: {code[:40]!r}")
    pad = "=" * (-len(parts[1]) % 4)
    obj = json.loads(base64.urlsafe_b64decode(parts[1] + pad))
    return obj  # node_id, ed, wg, ep ...


def peer_by_id(status_js, node_id):
    for p in status_js.get("peers", []):
        if p.get("node_id") == node_id:
            return p
    return None


def peer_field(node, peer_id, field, default=None):
    p = peer_by_id(admin_status(node), peer_id)
    return default if p is None else p.get(field, default)


def pair(x, y):
    # x と y を互いに登録する（どちらも招待を作って相手に貼る）
    add_peer(x, admin_invite(y))
    add_peer(y, admin_invite(x))


def wait_online(node, peer_id, timeout=90):
    return wait_for(lambda: (bool(peer_field(node, peer_id, "online")), peer_field(node, peer_id, "online")),
                    timeout=timeout, interval=3)


def wait_quarantined(node, peer_id, timeout=60):
    def check():
        p = peer_by_id(admin_status(node), peer_id)
        return (p is not None and bool(p.get("quarantined"))), (p and p.get("quarantine_reason"))
    return wait_for(check, timeout=timeout, interval=3)


def manifest_slot(manifest, slot):
    for v in manifest["videos"]:
        if v["slot"] == slot:
            return v
    raise RuntimeError(f"slot {slot} not in manifest {manifest.get('name')}")


# ---------------------------------------------------------------- scenario 1: build & up

def scenario_build_up(args):
    if not args.no_build:
        log("building images ...")
        compose("build", timeout=1800)
    log("starting stack ...")
    compose("up", "-d", timeout=600)

    def healthy():
        r = compose("ps", "--format", "json", check=False, timeout=60)
        states = []
        for line in r.stdout.splitlines():
            line = line.strip()
            if not line:
                continue
            try:
                o = json.loads(line)
            except json.JSONDecodeError:
                continue
            states.append((o.get("Service"), o.get("Health") or o.get("State")))
        want = set(SITES + EDGES + CORES)
        ok = want.issubset({s for s, _ in states})
        for s, h in states:
            if s in want and h not in ("healthy", "running"):
                ok = False
        return ok, states

    ok, states = wait_for(healthy, timeout=180, interval=4, desc="healthy")
    if not record("1 build+up: all services healthy", ok, str(states)):
        dump_logs(["edge-a", "core-a", "site-a"])
    return ok


# ---------------------------------------------------------------- scenario 2: admin auth

def scenario_admin_auth():
    # トークンなし・受け付けられないトークンは 401、管理者でない・止められた管理者は 403
    s_none, _, _ = http_req("a", "/api/aurora/admin/status")
    s_bad, _, _ = http_req("a", "/api/aurora/admin/status", token="Bearer nope")
    s_user, _, _ = http_req("a", "/api/aurora/admin/status", token=USER)
    s_susp, _, _ = http_req("a", "/api/aurora/admin/status", token=SUSPENDED_ADMIN)
    s_admin, _, _ = http_req("a", "/api/aurora/admin/status", token=ADMIN)
    s_user_post, _, _ = http_req("a", "/api/aurora/admin/isolate", "POST", USER, {"reason": "x"})
    ok = s_none == 401 and s_bad == 401 and s_user == 403 and s_susp == 403 and s_admin == 200 and s_user_post == 403
    record("2 admin auth (none/bad=401, user/suspended=403, admin=200)", ok,
           f"none={s_none} bad={s_bad} user={s_user} suspended={s_susp} admin={s_admin} user_isolate={s_user_post}")


# ---------------------------------------------------------------- scenario 3: invites A<->B

def scenario_pair_ab():
    a_id = node_id_of("a")
    b_id = node_id_of("b")
    code_a = admin_invite("a")
    code_b = admin_invite("b")
    add_peer("b", code_a)  # B が A を登録
    add_peer("a", code_b)  # A が B を登録

    def both_online():
        sa = admin_status("a")
        sb = admin_status("b")
        pa = peer_by_id(sa, b_id)
        pb = peer_by_id(sb, a_id)
        ok = bool(pa and pa.get("online") and pb and pb.get("online"))
        return ok, {"a_sees_b": pa and pa.get("online"), "b_sees_a": pb and pb.get("online")}

    ok, detail = wait_for(both_online, timeout=90, interval=3)
    if not record("3 invites A<->B, peers online", ok, str(detail)):
        dump_logs(["edge-a", "edge-b"])
    return ok, a_id, b_id


# ---------------------------------------------------------------- scenario 4: watch B's public videos through A

def scenario_watch(b_id, manifests):
    man = manifests["site-b"]
    pub = [v for v in man["videos"] if v["expect_public"]]
    hidden = [v for v in man["videos"] if not v["expect_public"]]
    if not pub or not hidden:
        skip("4 watch B's videos", "fakesite manifest lacks public/hidden videos")
        return

    status, js, raw = http_json("a", f"/api/aurora/peers/{b_id}/videos")
    listed_ids = {v["id"] for v in (js or {}).get("videos", [])}
    want_ids = {v["id"] for v in pub}
    ok_list = status == 200 and listed_ids == want_ids
    record("4a A lists B's public videos only", ok_list,
           f"status={status} got={sorted(listed_ids)} want={sorted(want_ids)}")

    v = pub[0]
    status, js, _ = http_json("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}")
    record("4b A reads B's public video detail", status == 200 and js and js.get("id") == v["id"], f"status={status}")

    if v.get("thumbnail_path"):
        st, hdr, data = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/thumbnail")
        record("4c thumbnail is a real PNG", st == 200 and data[:8] == PNG_MAGIC, f"status={st} magic={data[:8]!r}")

    st, hdr, master = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/hls/playlist.m3u8")
    csp_ok = "sandbox" in (hdr.get("Content-Security-Policy") or "") and hdr.get("X-Content-Type-Options") == "nosniff"
    record("4d master playlist (CSP sandbox, nosniff)", st == 200 and master.startswith(b"#EXTM3U") and csp_ok,
           f"status={st} csp={hdr.get('Content-Security-Policy')!r}")

    st, hdr, media = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/hls/360p/playlist.m3u8")
    record("4e media playlist", st == 200 and b"#EXTINF" in media, f"status={st}")

    st, hdr, seg = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/hls/360p/segment000.ts")
    want = (v.get("files") or {}).get("360p/segment000.ts") or {}
    sha_ok = not want.get("sha256") or hashlib.sha256(seg).hexdigest() == want["sha256"]
    sync_ok = st == 200 and len(seg) > 0 and len(seg) % 188 == 0 and all(seg[i] == 0x47 for i in range(0, min(len(seg), 188 * 5), 188))
    record("4f TS segment has 0x47 sync bytes and the same bytes", sync_ok and sha_ok, f"status={st} len={len(seg)} sha_ok={sha_ok}")

    # 非公開の動画は A から見えない（fakesite は HLS を返すのに、core/edge が公開を確かめて 404 にする）
    h = hidden[0]
    st_detail, _, _ = http_req("a", f"/api/aurora/peers/{b_id}/videos/{h['id']}")
    st_hls, _, _ = http_req("a", f"/api/aurora/peers/{b_id}/videos/{h['id']}/hls/playlist.m3u8")
    record("4g B's non-public video 404 through A", st_detail == 404 and st_hls == 404,
           f"detail={st_detail} hls={st_hls}")

    # 全部の鯖をまとめた一覧（オンラインの相手に並行に問い合わせる）
    status, js, _ = http_json("a", "/api/aurora/videos")
    got = {(x.get("node_id"), x.get("id")) for x in (js or {}).get("videos", [])}
    record("4h aggregated /api/aurora/videos has B's public videos", status == 200 and {(b_id, i) for i in want_ids} <= got,
           f"status={status} n={len(got)} errors={(js or {}).get('errors')}")


# ---------------------------------------------------------------- scenario 5: toggles

def patch_peer(node, peer_id, **fields):
    return http_json(node, f"/api/aurora/admin/peers/{peer_id}", "PATCH", ADMIN, fields)


def put_settings(node, **fields):
    return http_json(node, "/api/aurora/admin/settings", "PUT", ADMIN, fields)


def scenario_toggles(a_id, b_id):
    # 5a: B が A への allow_share を切る → A から B の一覧が 403/空
    patch_peer("b", a_id, allow_share=False)

    def no_share():
        st, js, _ = http_json("a", f"/api/aurora/peers/{b_id}/videos")
        empty = (st in (403,)) or (st == 200 and not (js or {}).get("videos"))
        return empty, st
    ok, st = wait_for(no_share, timeout=40, interval=3)
    record("5a B allow_share=false -> A gets 403/empty", ok, f"status={st}")
    patch_peer("b", a_id, allow_share=True)

    # 5b: A が B への接続（enabled）を切る → A から見て B が offline
    patch_peer("a", b_id, enabled=False)

    def b_offline():
        sa = admin_status("a")
        p = peer_by_id(sa, b_id)
        return (p is not None and not p.get("online")), (p and p.get("online"))
    ok, det = wait_for(b_offline, timeout=40, interval=3)
    record("5b A disables peer B -> offline", ok, f"online={det}")
    patch_peer("a", b_id, enabled=True)
    wait_online("a", b_id, timeout=60)

    # 5c: B 全体を無効化 → B のポートが閉じる（attacker から TCP 接続が拒否される）
    put_settings("b", enabled=False)
    time.sleep(5)
    res = attacker_tcp_garbage("edge-b:7443")
    closed = (res.get("connected") is False) or (res.get("bytes_received", 1) == 0 and res.get("connected"))
    record("5c B settings.enabled=false -> port closed", closed, json.dumps(res))
    put_settings("b", enabled=True)
    ok, _ = wait_online("a", b_id, timeout=60)
    record("5d B enabled again -> A sees B online", ok)


# ---------------------------------------------------------------- attacker helpers

def attacker_identity(dir_="/data"):
    return compose_run_json("attacker", "identity", "--dir", dir_)


def attacker_invite(dir_, name, endpoints=()):
    args = ["invite", "--dir", dir_, "--name", name]
    for e in endpoints:
        args += ["--endpoint", e]
    return compose_run_json("attacker", *args)


def attacker_tcp_garbage(addr, send_bytes=0):
    args = ["tcp-garbage", "--addr", addr, "--timeout", "20s"]
    if send_bytes:
        args += ["--send-bytes", str(send_bytes)]
    return compose_run_json("attacker", *args, timeout=60)


def attacker_udp_probe(addr, count=5):
    return compose_run_json("attacker", "udp-probe", "--addr", addr, "--count", str(count), "--wait", "3s", timeout=60)


def attacker_request(peer_wg, peer_ed, endpoint, path, method="GET", count=1, wrong_tls=False, body_size=0):
    args = [
        "request", "--dir", "/data",
        "--peer-wg", peer_wg, "--peer-ed", peer_ed,
        "--endpoint", endpoint, "--path", path, "--method", method,
        "--count", str(count), "--settle", "8s", "--req-timeout", "15s",
    ]
    if wrong_tls:
        args.append("--wrong-tls-key")
    if body_size:
        args += ["--body-size", str(body_size)]
    return compose_run_json("attacker", *args, timeout=120)


# ---------------------------------------------------------------- scenario 6: malicious C + attacker

# 細工した中身（slot → 試すファイル）。C の core・edge が外に出さないので、A には 200 で届いてはいけない
CRAFTED = {
    "abs": ["/hls/playlist.m3u8"],
    "trv": ["/hls/playlist.m3u8"],
    "key": ["/hls/360p/playlist.m3u8"],
    "html": ["/hls/360p/segment000.ts"],
    "svg": ["/thumbnail"],
    "thumbtrv": ["/thumbnail"],
    "big": ["/hls/360p/segment000.ts"],
    "team": ["", "/hls/playlist.m3u8"],
    "proc": ["", "/hls/playlist.m3u8"],
}

BAD_TEXT = ["‮", "‬", "⁦", "⁩", "​", "‏", "﻿", "\x07", "\x00", "\x1b"]


def scenario_malicious(a_id, manifests):
    # C を A に登録する
    c_id = node_id_of("c")
    pair("a", "c")
    ok, _ = wait_online("a", c_id, timeout=90)
    record("6 A<->C online", ok)
    man = manifests["site-c"]

    # 6a: C の偽の Atomosidea の細工は、C の core・edge（本物）が外に出さない。A には 200 で届かず、題は整えてある
    st, js, raw = http_json("a", f"/api/aurora/peers/{c_id}/videos")
    titles = [v.get("title", "") + v.get("description", "") for v in (js or {}).get("videos", [])]
    listed = {v.get("id") for v in (js or {}).get("videos", [])}
    lies = {manifest_slot(man, s)["id"] for s in ("team", "proc")}
    # <script> などは文字としては残ってよい（画面は文字として出す）。制御文字・方向の制御・嘘の動画だけを見る
    clean_ok = st == 200 and bool(titles) and not any(b in t for t in titles for b in BAD_TEXT) and not (listed & lies)
    delivered = []
    for slot, subs in CRAFTED.items():
        vid = manifest_slot(man, slot)["id"]
        for sub in subs:
            s, _, body = http_req("a", f"/api/aurora/peers/{c_id}/videos/{vid}{sub}", timeout=60)
            if s == 200:
                delivered.append(f"{slot}{sub}={s}:{len(body)}")
    sc = peer_field("a", c_id, "score", 0) or 0
    record("6a C's crafted content never reaches A (list cleaned, crafted files not 200)",
           clean_ok and not delivered,
           f"list={st} n={len(titles)} delivered={delivered} score_c={sc}")

    # 6b: C の nginx が混んでいる（429）→ C の core は 503 busy → A は busy をそのまま返し、C を点数にしない
    busy_id = manifest_slot(man, "busy")["id"]
    before = peer_field("a", c_id, "score", 0) or 0
    codes = []
    for _ in range(30):
        s, j, _ = http_json("a", f"/api/aurora/peers/{c_id}/videos/{busy_id}")
        codes.append((s, (j or {}).get("error")))
    after = peer_field("a", c_id, "score", 0) or 0
    q = peer_field("a", c_id, "quarantined")
    record("6b C busy (site 429) -> A gets 503 busy, C not scored",
           all(c == (503, "busy") for c in codes) and after <= before + 0.01 and not q,
           f"codes={sorted(set(codes))} score {before:.1f}->{after:.1f} quarantined={q}")

    # 6c: C の鯖が壊れている（500）→ C は 502 → A は点数にし、しきい値で C を隔離する
    e500_id = manifest_slot(man, "e500")["id"]
    got502 = 0
    for _ in range(30):
        s, _, _ = http_req("a", f"/api/aurora/peers/{c_id}/videos/{e500_id}", timeout=30)
        if s == 502:
            got502 += 1
        if peer_field("a", c_id, "quarantined"):
            break
    ok, reason = wait_quarantined("a", c_id, timeout=60)
    record("6c C broken (site 500) -> 502 and quarantined by A", ok and got502 > 0 and "bad_status" in (reason or ""),
           f"502s={got502} reason={reason}")
    st, _, _ = http_req("a", f"/api/aurora/peers/{c_id}/videos")
    record("6c' quarantined C is no longer reachable from A", st in (403, 404, 503), f"status={st}")

    # 6d: 攻撃者を A に登録し、トンネル越しに決まりにないパス・traversal・メソッドを送る → 隔離される
    att = attacker_identity()
    att_invite = attacker_invite("/data", "attacker")
    add_peer("a", att_invite["code"], allow_view=True, allow_share=True)
    inv_a = decode_invite(admin_invite("a"))
    att_id = att["node_id"]

    r1 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/../../etc/passwd", count=5)
    r2 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/admin/secret", count=10)
    r3 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/videos", method="DELETE", count=10)

    ok, reason = wait_quarantined("a", att_id, timeout=60)
    record("6d attacker: forbidden paths/traversal/methods -> quarantine", ok and r1.get("handshake") is True,
           f"handshakes={r1.get('handshake')},{r2.get('handshake')},{r3.get('handshake')} "
           f"codes={r1.get('status_codes')},{r2.get('status_codes')},{r3.get('status_codes')} reason={reason}")

    # 6e: 招待の接続先が中（ループバック・クラウドのメタデータ）を指していても、edge は送らない・つながない
    scenario_endpoint_policy()
    return c_id


def scenario_endpoint_policy():
    # ホストと Docker の VM の時計のずれを見込んで少し前から読む
    since = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - 15))
    targets = {
        "/data/ep-host": "tcp://localhost:8080",           # ホスト名：つなぐときに解決したアドレス（127.0.0.1）で断る
        "/data/ep-loop": "tcp://127.0.0.1:8080",            # IP：SetPeers で断る（edge 自身の内部 API）
        "/data/ep-meta": "udp://169.254.169.254:51820",     # クラウドのメタデータ
    }
    ids = []
    try:
        for d, ep in targets.items():
            inv = attacker_invite(d, "evil-endpoint", [ep])
            add_peer("a", inv["code"])
            ids.append(inv["node_id"])

        def refused():
            logs = service_logs("edge-a", since=since)
            lines = [ln for ln in logs.splitlines() if "destination address not allowed" in ln]
            found = {ep: any(ep in ln for ln in lines) for ep in targets.values()}
            return all(found.values()), found
        ok, found = wait_for(refused, timeout=40, interval=3)
        # edge-a の内部 API（:8080）に WireGuard のフレームが届いていない＝つながっていない
        logs = service_logs("edge-a", since=since)
        tripped = "tripwire fired" in logs
        record("6e endpoint policy: loopback/link-local endpoints refused after resolution", ok and not tripped,
               f"refused={found} tripwire={tripped}")
    finally:
        for i in ids:
            delete_peer("a", i)


# ---------------------------------------------------------------- scenario 7: unregistered + raw ports

def scenario_unregistered():
    # 登録していない身元ではハンドシェイクもデータも通らない。
    # 攻撃者の /data の鍵は A には登録済みだが B には登録していないので、B へ投げると未登録になる。
    try:
        b_keys = decode_invite(admin_invite("b"))
        r = attacker_request(b_keys["wg"], b_keys["ed"], "tcp://edge-b:7443", "/aurora/v1/hello", count=3)
        no_handshake = r.get("handshake") is False
        no_data = not r.get("status_codes")
        record("7a unregistered identity -> no handshake, no data", no_handshake and no_data, json.dumps(r))
    except Exception as e:  # noqa: BLE001
        record("7a unregistered identity -> no handshake, no data", False, str(e))

    tcp = attacker_tcp_garbage("edge-a:7443", send_bytes=64)
    ok_tcp = tcp.get("bytes_received", 1) == 0 and (tcp.get("closed_by_peer") or tcp.get("connected") is False)
    # 切られるまでの時間が AuthTimeout（10 秒）前後
    ms = tcp.get("closed_after_ms", 0)
    timing_ok = 1000 <= ms <= 20000 if tcp.get("connected") else True
    record("7b tcp-garbage: 0 bytes, closed near AuthTimeout", ok_tcp and timing_ok, json.dumps(tcp))

    udp = attacker_udp_probe("edge-a:51820", count=5)
    record("7c udp-probe: no reply", udp.get("reply") is False, json.dumps(udp))


# ---------------------------------------------------------------- scenario 8: self-isolation

def edge_status_cli(edge):
    # docker exec <edge> /aurora-edge status --json（孤立中なら isolation.release_code に解除コード）
    r = compose("exec", "-T", edge, "/aurora-edge", "status", "--json", timeout=60)
    return last_json(r.stdout)


def release_code_of(edge):
    cli = edge_status_cli(edge)
    return (cli.get("isolation") or {}).get("release_code") or cli.get("release_code")


def scenario_self_isolation(a_id, b_id):
    def a_sees_b_quarantined():
        p = peer_by_id(admin_status("a"), b_id)
        return (p is not None and p.get("quarantined")), (p and p.get("quarantine_reason"))

    def b_online_again():
        p = peer_by_id(admin_status("a"), b_id)
        return (p is not None and p.get("online") and not p.get("quarantined")), (p and p.get("online"))

    # B が自分を孤立化
    st, js, raw = http_json("b", "/api/aurora/admin/isolate", "POST", ADMIN, {"reason": "e2e test"}, timeout=30)
    record("8a B isolate via admin API", st == 200 and (js or {}).get("isolation", {}).get("isolated") is True, f"status={st}")

    ok, reason = wait_for(a_sees_b_quarantined, timeout=60, interval=3)
    record("8b A sees B quarantined (peer isolating)", ok, f"reason={reason}")

    # B のポートが閉じる
    tcp = attacker_tcp_garbage("edge-b:7443")
    record("8c B ports closed while isolated", tcp.get("connected") is False or tcp.get("bytes_received", 1) == 0, json.dumps(tcp))

    # 間違った解除コードは 403
    st, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": "WRONG-CODE0"})
    record("8d release with wrong code -> 403", st == 403, f"status={st}")

    # 正しい解除コードは edge の CLI status --json から
    code = None
    try:
        code = release_code_of("edge-b")
    except Exception as e:  # noqa: BLE001
        log(f"(edge-b status failed: {e})")
    if code:
        st, js, _ = http_json("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": code})
        record("8e release with code from `aurora-edge status --json` -> 200",
               st == 200 and not (js or {}).get("isolation", {}).get("isolated"), f"status={st} code_len={len(code)}")
    else:
        record("8e release with code from `aurora-edge status --json` -> 200", False, "edge status did not expose a release code")

    # A が B の隔離を解く → B が再びオンライン
    http_req("a", f"/api/aurora/admin/peers/{b_id}/release", "POST", ADMIN, {})
    ok, det = wait_for(b_online_again, timeout=90, interval=3)
    record("8f A releases B -> online again", ok, f"online={det}")

    # CLI からの孤立化（docker exec ... isolate）も効く
    try:
        compose("exec", "-T", "edge-b", "/aurora-edge", "isolate", "--reason", "test", timeout=60)
        ok, reason = wait_for(a_sees_b_quarantined, timeout=60, interval=3)
        record("8g CLI isolate via docker exec works", ok, f"reason={reason}")
    except Exception as e:  # noqa: BLE001
        record("8g CLI isolate via docker exec works", False, str(e))

    # 5 回間違えたら 10 分受け付けない（正しいコードも 429）
    try:
        good = release_code_of("edge-b")
        codes = []
        for _ in range(5):
            s, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": "AAAAA-AAAAA"})
            codes.append(s)
        s6, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": "AAAAA-AAAAA"})
        s_good, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": good or ""})
        still = (admin_status("b").get("isolation") or {}).get("isolated")
        record("8h 5 wrong codes -> locked (429), even the right code is refused",
               codes == [403] * 5 and s6 == 429 and s_good == 429 and still is True and bool(good),
               f"wrong={codes} sixth={s6} right_code_while_locked={s_good} still_isolated={still}")
    except Exception as e:  # noqa: BLE001
        record("8h 5 wrong codes -> locked (429), even the right code is refused", False, str(e))

    # ホストの操作（docker exec ... release）は鍵のかかった解除コードと関係なく解ける
    compose("exec", "-T", "edge-b", "/aurora-edge", "release", check=False, timeout=60)
    ok, iso = wait_for(lambda: (not (admin_status("b").get("isolation") or {}).get("isolated"),
                                (admin_status("b").get("isolation") or {}).get("isolated")), timeout=30, interval=2)
    record("8i CLI release via docker exec works during lockout", ok, f"isolated={iso}")
    http_req("a", f"/api/aurora/admin/peers/{b_id}/release", "POST", ADMIN, {})
    ok, det = wait_for(b_online_again, timeout=90, interval=3)
    record("8j A releases B again -> online", ok, f"online={det}")


# ---------------------------------------------------------------- scenario 9: reports / auto quarantine

def scenario_reports(a_id, b_id, c_id, manifests):
    # A と B が C を隔離 → 心拍の reports で知らせる → 方針 auto・しきい値 2 の D は、C と心拍しか交わして
    # いない（C の中身を一度も取りに行かない）のに C を隔離する。C の側には reported_us が出る。
    if not (a_id and b_id and c_id):
        skip("9 reports: auto-quarantine by 2 reporters", "needs scenarios 3 and 6")
        return
    d_id = node_id_of("d")
    st, js, _ = put_settings("d", alert_policy="auto", alert_threshold=2)
    record("9 D settings: alert_policy=auto, alert_threshold=2", st == 200, f"status={st}")

    pair("d", "a")
    pair("d", "b")
    pair("d", "c")
    online = {}
    for name, pid in (("a", a_id), ("b", b_id), ("c", c_id)):
        ok, _ = wait_online("d", pid, timeout=90)
        online[name] = ok
    record("9a D online with A, B and C", all(online.values()), str(online))

    # A の知らせ（C を隔離した）が D に届く。1 鯖だけなのでまだ隔離しない
    def one_report():
        p = peer_by_id(admin_status("d"), c_id) or {}
        by = {r.get("by") for r in p.get("reports") or []}
        return (a_id in by and not p.get("quarantined")), {"by": sorted(by), "quarantined": p.get("quarantined")}
    ok, det = wait_for(one_report, timeout=60, interval=3)
    record("9b D got A's report about C, not yet quarantined (1 < 2)", ok, str(det))

    # B も C を隔離する（C の壊れた中身で 502 を重ねる）
    pair("b", "c")
    ok, _ = wait_online("b", c_id, timeout=90)
    e500_id = manifest_slot(manifests["site-c"], "e500")["id"]
    for _ in range(30):
        http_req("b", f"/api/aurora/peers/{c_id}/videos/{e500_id}", timeout=30)
        if peer_field("b", c_id, "quarantined"):
            break
    ok_b, reason_b = wait_quarantined("b", c_id, timeout=60)
    record("9c B quarantines C too", ok_b, f"reason={reason_b}")

    # D は 2 鯖からの知らせで C を隔離する（D 自身は C を点数にしていない）
    ok, reason = wait_quarantined("d", c_id, timeout=90)
    p = peer_by_id(admin_status("d"), c_id) or {}
    by = sorted({r.get("by") for r in p.get("reports") or []})
    score = p.get("score", 0) or 0
    record("9d D quarantines C from reports of A and B (policy auto, threshold 2)",
           ok and REPORTS_REASON_SUFFIX in (reason or "") and a_id in by and b_id in by and score == 0,
           f"reason={reason} reports_by={by} d_score_for_c={score}")
    # D の C は外されている（つながらない）
    ok, _ = wait_for(lambda: (not peer_field("d", c_id, "online"), None), timeout=60, interval=3)
    record("9e D no longer connects to C", ok)

    # C（本物の edge）は「ほかの鯖にこの鯖が隔離されています」を見られる（隔離の前に送られる最後の心拍）
    def reported_on_c():
        s = admin_status("c")
        by = {r.get("by") for r in s.get("reported_us") or []}
        return ({a_id, b_id} <= by), sorted(by)
    ok, by = wait_for(reported_on_c, timeout=60, interval=3)
    record("9f C's status shows reported_us from A and B (and D)", ok, f"reported_us_by={by} d_included={d_id in (by or [])}")

    # D は知らせで隔離した相手を自分の知らせには載せない（増幅しない）→ D を経て別の鯖に広がらない
    # （C を知らせているのは A・B だけ。D の心拍に C は載らないことを A の側で確かめる）
    pa = peer_by_id(admin_status("a"), c_id) or {}
    by_a = {r.get("by") for r in pa.get("reports") or []}
    record("9g report-based quarantine is not re-broadcast (A has no report about C from D)", d_id not in by_a,
           f"a_reports_about_c_by={sorted(by_a)}")


# ---------------------------------------------------------------- scenario 10: hardening

def inspect(service):
    cid = container_id(service)
    if not cid:
        return None
    r = subprocess.run(["docker", "inspect", cid], capture_output=True, text=True,
                       encoding="utf-8", errors="replace", timeout=60)
    return json.loads(r.stdout)[0]


def seccomp_from_inspect(security_opts):
    for s in security_opts:
        if s.startswith("seccomp="):
            try:
                return json.loads(s[len("seccomp="):])
            except json.JSONDecodeError:
                return s[len("seccomp="):]
    return None


def scenario_hardening():
    with open(SECCOMP_FILE, encoding="utf-8") as f:
        want_seccomp = json.load(f)

    # 10a: docker inspect（設定）。全部の守ったコンテナ（偽の Atomosidea・edge・core・攻撃者）
    ok_all = True
    detail = []
    for svc in HARDENED:
        info = inspect(svc)
        if not info:
            ok_all = False
            detail.append(f"{svc}:no-container")
            continue
        hc = info["HostConfig"]
        cfg = info["Config"]
        so = hc.get("SecurityOpt") or []
        checks = {
            "user": cfg.get("User") == "65532:65532",
            "ro": hc.get("ReadonlyRootfs") is True,
            "cap": "ALL" in (hc.get("CapDrop") or []) and not hc.get("CapAdd"),
            "nnp": any(s.startswith("no-new-privileges") and not s.endswith("false") for s in so),
            "seccomp": seccomp_from_inspect(so) == want_seccomp,
            "priv": hc.get("Privileged") is False,
            "ipc": hc.get("IpcMode") == "none",
            "mqueue_ro": "/dev/mqueue" in (hc.get("Tmpfs") or {}) and "ro" in (hc.get("Tmpfs") or {}).get("/dev/mqueue", ""),
            "pids": hc.get("PidsLimit") == 64,
            "mem": hc.get("Memory") == 256 * 1024 * 1024,
            "no_sock": not any("docker.sock" in (m.get("Source") or "") for m in info.get("Mounts") or []),
            "no_bind": not any(m.get("Type") == "bind" for m in info.get("Mounts") or []),
        }
        bad = [k for k, v in checks.items() if not v]
        ok_all = ok_all and not bad
        detail.append(f"{svc}:" + ("ok" if not bad else "FAIL(" + ",".join(bad) + ")"))
    record("10a inspect: user 65532, read_only, cap_drop ALL, no-new-privileges, our seccomp, ipc none, limits",
           ok_all, " | ".join(detail))

    # 10b: シェルが無い（FROM scratch）
    shells = {}
    for svc in ("edge-a", "core-a", "attacker", "site-a"):
        for sh in ("sh", "/bin/sh"):
            r = subprocess.run(
                ["docker", "compose", "-p", PROJECT, "-f", COMPOSE_FILE, "exec", "-T", svc, sh, "-c", "true"],
                capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=60,
            )
            shells[f"{svc}:{sh}"] = r.returncode
    record("10b no shell in edge/core/attacker/fakesite images", all(v != 0 for v in shells.values()), str(shells))

    # 10c: 中から確かめる（selfcheck）：uid・capability・NoNewPrivs・seccomp（PID 1 とも）、書けるのは /data だけ、
    # 独自の seccomp だけが断る呼び出し（AF_UNIX・AF_NETLINK のソケット、実行できるメモリ）が断られる
    checks = {}
    for svc in EDGES:
        checks[svc] = ("/aurora-edge", "selfcheck")
    for svc in CORES:
        checks[svc] = ("/aurora-core", "selfcheck")
    checks["attacker"] = ("/aurora-attack", "selfcheck")
    sc_detail = []
    sc_ok = True
    cores_ca = {}
    for svc, cmd in checks.items():
        try:
            rep = compose_exec_json(svc, *cmd, timeout=60, check=False)
        except Exception as e:  # noqa: BLE001
            sc_ok = False
            sc_detail.append(f"{svc}:error {e}")
            continue
        writable = sorted(k for k, v in (rep.get("writable") or {}).items() if v == "writable")
        denied = rep.get("denied") or {}
        want_writable = [] if svc.startswith("core") else ["/data"]
        this = (rep.get("ok") is True and writable == want_writable
                and all(v == "operation not permitted" for v in denied.values()) and len(denied) >= 4
                and (rep.get("pid1") or {}).get("seccomp") == "2")
        if svc.startswith("core"):
            cores_ca[svc] = rep.get("ca_certificates", 0)
        sc_ok = sc_ok and this
        sc_detail.append(f"{svc}:" + ("ok" if this else f"FAIL problems={rep.get('problems')} writable={writable} denied={denied}"))
    record("10c selfcheck in every edge/core/attacker: hardened, writes only to /data (core: nowhere)", sc_ok,
           " | ".join(sc_detail))

    # 10d: core のイメージに CA 証明書の束がある（Discord の Webhook に HTTPS で送るため）
    ca_ok = bool(cores_ca) and all(n >= 50 for n in cores_ca.values())
    try:
        with tempfile.TemporaryDirectory() as td:
            dst = os.path.join(td, "ca.crt")
            r = subprocess.run(["docker", "cp", f"{container_id('core-a')}:/etc/ssl/certs/ca-certificates.crt", dst],
                               capture_output=True, text=True, timeout=60)
            with open(dst, encoding="utf-8", errors="replace") as f:
                pem = f.read().count("BEGIN CERTIFICATE")
    except Exception as e:  # noqa: BLE001
        pem = f"error {e}"
    record("10d core image has CA certificates (parsable by Go)", ca_ok and isinstance(pem, int) and pem >= 50,
           f"selfcheck={cores_ca} pem_blocks={pem}")


# ---------------------------------------------------------------- manifests

def read_manifests():
    out = {}
    for svc in SITES:
        out[svc] = compose_exec_json(svc, "/fakesite", "manifest", timeout=60)
    return out


# ---------------------------------------------------------------- self-check (Go edge/core 不要)

def self_check():
    log("== self-check: compose config ==")
    r = compose("config", "-q", check=False)
    ok = r.returncode == 0
    record("compose config -q", ok, (r.stderr or "").strip()[:300])

    log("== self-check: fakesite build + unit tests (Docker) ==")
    img = "aurora-e2e-selfcheck-fakesite"
    root = os.path.dirname(os.path.dirname(HERE))  # backend/aurora-link (go.mod のある所)
    r = subprocess.run(
        ["docker", "build", "-q", "--target", "fakesite", "--build-arg", "GOPROXY=https://goproxy.cn,direct",
         "-t", img, root],
        capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=900,
    )
    record("fakesite image builds", r.returncode == 0, (r.stderr or r.stdout).strip()[:300])
    if r.returncode == 0:
        r = subprocess.run(["docker", "run", "--rm", "-e", "FAKESITE_NAME=site-b", img, "manifest"],
                           capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=60)
        try:
            man = last_json(r.stdout)
            pub = sum(1 for v in man["videos"] if v["expect_public"])
            record("fakesite manifest has 3 public videos", pub == 3, f"public={pub}")
        except Exception as e:  # noqa: BLE001
            record("fakesite manifest has 3 public videos", False, str(e))
        subprocess.run(["docker", "image", "rm", "-f", img], capture_output=True, timeout=60)


# ---------------------------------------------------------------- main

SCENARIOS = "1,2,3,4,5,6,7,8,9,10"


def main():
    # python -I は PYTHONIOENCODING を読まない。Windows でファイルに出すと cp932 になり、日本語の理由が化けたり
    # 書けない文字で落ちたりするので、ここで UTF-8 にする
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError):
            pass
    ap = argparse.ArgumentParser()
    ap.add_argument("--keep", action="store_true", help="do not tear down at the end")
    ap.add_argument("--no-build", action="store_true", help="use existing images")
    ap.add_argument("--only", default=SCENARIOS, help="comma list of scenarios to run")
    ap.add_argument("--self-check", action="store_true", help="only compose config + fakesite (no edge/core)")
    args = ap.parse_args()

    if args.self_check:
        self_check()
        return summary()

    want = set(args.only.split(","))
    teardown = not args.keep
    try:
        if "1" in want and not scenario_build_up(args):
            log("stack not healthy; aborting remaining scenarios")
            return summary()

        manifests = read_manifests()
        if "2" in want:
            scenario_admin_auth()

        a_id = b_id = c_id = None
        if "3" in want:
            ok, a_id, b_id = scenario_pair_ab()
        if "4" in want and b_id:
            scenario_watch(b_id, manifests)
        if "5" in want and a_id and b_id:
            scenario_toggles(a_id, b_id)
        if "6" in want:
            if not a_id:
                a_id = node_id_of("a")
            c_id = scenario_malicious(a_id, manifests)
        if "7" in want:
            scenario_unregistered()
        if "8" in want:
            if not a_id:
                a_id = node_id_of("a")
            if not b_id:
                b_id = node_id_of("b")
            scenario_self_isolation(a_id, b_id)
        if "9" in want:
            scenario_reports(a_id, b_id, c_id, manifests)
        if "10" in want:
            scenario_hardening()
    except Exception as e:  # noqa: BLE001
        record("runner", False, f"unexpected error: {e}")
        dump_logs(["edge-a", "core-a", "edge-b", "core-b", "edge-c", "edge-d"])
    finally:
        if teardown:
            log("tearing down ...")
            compose("down", "-v", check=False, timeout=180)
        else:
            log("--keep: leaving the stack up")

    return summary()


def summary():
    log("")
    log("================ SUMMARY ================")
    n_pass = sum(1 for _, s, _ in results if s == "PASS")
    n_fail = sum(1 for _, s, _ in results if s == "FAIL")
    n_skip = sum(1 for _, s, _ in results if s == "SKIP")
    for name, status, detail in results:
        log(f"  {status:4}  {name}")
    log(f"PASS={n_pass} FAIL={n_fail} SKIP={n_skip}")
    return 1 if n_fail else 0


if __name__ == "__main__":
    sys.exit(main())
