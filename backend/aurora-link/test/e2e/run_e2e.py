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
#                                       順番は 1〜9・11・12・13・14・15・16・17・18・19・10（10 は最後にコンテナの守りを確かめる）
#                                       18（チーム）だけなら --only 1,18（A・B がつながっていなければ 18 がつなぐ）。19 も同じ
#   python -I run_e2e.py --self-check   compose の検証と fakesite の build・単体試験だけ
#
# ノード：A・B（ふつう）、C（細工した中身を返す偽の Atomosidea の前に本物の edge・core）、
# D（A・B・C とつながるだけ。知らせで C を隔離するか）、E（自動公開モードだけでつながる。17。Docs/AuroraLink.md 4.14.11）、attacker（鍵を持つ・持たない攻撃者。
# serve で「登録された悪い相手の鯖」、tcp-flood で鍵なしの TCP の洪水にもなる）。
# ゲーム・静的サイト（14〜16。Docs/AuroraLink.md 4.13.11）は core-a の :8082（127.0.0.1:18191）・core-d の :8082（18194）と、
# 本物の frontend/nginx/aurora-apps.conf と起動スクリプトの nginx（web-a、18192）に Host を付けて送る。
# チーム（18。Docs/AuroraLink.md 4.15）は A の利用者が B の公開チームと投稿を読む（偽の Atomosidea の /api/teams）。
# 印（19。Docs/AuroraLink.md 4.16・4.17）は「ほかの鯖に見せる」印（aurora_share）の付いた作品だけが A に見え、外すとすぐ
# 見えなくなること（動画・ゲーム・サイト・チーム）と、音楽（偽の Atomosidea の /api/music）を確かめる。印は偽の Atomosidea の
# 試験だけの入口（/_test/aurora-share、ループバックだけ）で付け外しする。
import argparse
import base64
import datetime
import hashlib
import http.client
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
COMPOSE_FILE = os.path.join(HERE, "compose.e2e.yml")
SECCOMP_FILE = os.path.normpath(os.path.join(HERE, "..", "..", "seccomp", "aurora.json"))
PROJECT = "aurora-e2e"

PORTS = {"a": 18181, "b": 18182, "c": 18183, "d": 18184, "e": 18185}
ADMIN = "Bearer admin-token"
USER = "Bearer user-token"
SUSPENDED_ADMIN = "Bearer suspended-admin-token"

EDGES = ["edge-a", "edge-b", "edge-c", "edge-d", "edge-e"]
CORES = ["core-a", "core-b", "core-c", "core-d", "core-e"]
SITES = ["site-a", "site-b", "site-c", "site-d", "site-e"]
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


# compose run -d で動かした一度きりのコンテナ（名前は aurora-e2e- で始める）。最後に必ず消す
RUN_NAMES = []


def compose_run_detached(name, *cmd, volumes=()):
    subprocess.run(["docker", "rm", "-f", name], capture_output=True, timeout=60)
    args = ["run", "-d", "--name", name]
    for v in volumes:
        args += ["-v", v]
    RUN_NAMES.append(name)
    compose(*args, "attacker", *cmd, timeout=120)
    return name


def docker_stop_logs(name, timeout=30):
    # SIGTERM で止め（serve は止まるときに結果を 1 行の JSON で出す）、ログの JSON を返す
    subprocess.run(["docker", "stop", "-t", str(timeout), name], capture_output=True, timeout=timeout + 30)
    r = subprocess.run(["docker", "logs", name], capture_output=True, text=True, encoding="utf-8",
                       errors="replace", timeout=60)
    return r.stdout


def docker_rm(*names):
    for n in names:
        subprocess.run(["docker", "rm", "-f", n], capture_output=True, timeout=60)
        if n in RUN_NAMES:
            RUN_NAMES.remove(n)


def docker_cpu(service):
    # docker stats の CPU（%）。読めなければ None
    cid = container_id(service)
    if not cid:
        return None
    r = subprocess.run(["docker", "stats", "--no-stream", "--format", "{{.CPUPerc}}", cid],
                       capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=60)
    try:
        return float(r.stdout.strip().rstrip("%"))
    except ValueError:
        return None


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

def http_req(node, path, method="GET", token=None, body=None, timeout=15, headers=None):
    url = f"http://127.0.0.1:{PORTS[node]}{path}"
    data = None
    headers = dict(headers or {})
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


def add_peer_raw(node, invite_code, allow_view=True, allow_share=True):
    return http_json(
        node, "/api/aurora/admin/peers", "POST", ADMIN,
        {"invite": invite_code, "allow_view": allow_view, "allow_share": allow_share},
    )


def add_peer(node, invite_code, allow_view=True, allow_share=True):
    status, js, raw = add_peer_raw(node, invite_code, allow_view, allow_share)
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


def attacker_tcp_garbage(addr, send_bytes=0, frame_len=None):
    args = ["tcp-garbage", "--addr", addr, "--timeout", "20s"]
    if send_bytes:
        args += ["--send-bytes", str(send_bytes)]
    if frame_len is not None:
        args += ["--frame-len", str(frame_len)]
    return compose_run_json("attacker", *args, timeout=60)


def attacker_udp_probe(addr, count=5):
    return compose_run_json("attacker", "udp-probe", "--addr", addr, "--count", str(count), "--wait", "3s", timeout=60)


def attacker_request(peer_wg, peer_ed, endpoint, path, method="GET", count=1, wrong_tls=False, body_size=0,
                     dir_="/data", volumes=(), udp_port=None):
    args = [
        "request", "--dir", dir_,
        "--peer-wg", peer_wg, "--peer-ed", peer_ed,
        "--endpoint", endpoint, "--path", path, "--method", method,
        "--count", str(count), "--settle", "8s", "--req-timeout", "15s",
    ]
    if wrong_tls:
        args.append("--wrong-tls-key")
    if body_size:
        args += ["--body-size", str(body_size)]
    if udp_port is not None:
        args += ["--udp-port", str(udp_port)]
    run = ["run", "--rm", "-T"]
    for v in volumes:
        run += ["-v", v]
    r = compose(*run, "attacker", *args, timeout=120)
    return last_json(r.stdout)


# C の edge の鍵（名前付きボリューム）。「乗っ取られた C」として C の鍵で攻撃するときに攻撃者に読み取り専用で付ける
C_KEYS_VOLUME = f"{PROJECT}_edge-c-data:/ckeys:ro"


def compromised_c_attack(target, endpoint, count=6):
    # 乗っ取られた C：C の鍵（WireGuard と Ed25519）で target にトンネルを張り、決まりにないパス（..）を送る。
    # 正しい鯖は相手の不調では点数にしないので、C を隔離させるのは C の名での攻撃だけ
    keys = decode_invite(admin_invite(target))
    return attacker_request(keys["wg"], keys["ed"], endpoint, "/aurora/v1/../../etc/passwd", count=count,
                            dir_="/ckeys", volumes=(C_KEYS_VOLUME,), udp_port=0 if endpoint.startswith("tcp://") else None)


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

    # 6c: C の鯖が壊れている（サイトが 500）→ C の core・edge は 503 unavailable → A は点数にせず、隔離しない
    # （正しい鯖の不調・作り直しで、ほかの鯖から隔離されない）
    e500_id = manifest_slot(man, "e500")["id"]
    before = peer_field("a", c_id, "score", 0) or 0
    codes = []
    for _ in range(30):
        s, _, _ = http_req("a", f"/api/aurora/peers/{c_id}/videos/{e500_id}", timeout=30)
        codes.append(s)
    time.sleep(2)
    after = peer_field("a", c_id, "score", 0) or 0
    q = peer_field("a", c_id, "quarantined")
    record("6c C's own site broken (500) -> A gets 503/502, C not scored, not quarantined",
           all(c in (502, 503) for c in codes) and after <= before + 0.01 and not q,
           f"codes={sorted(set(codes))} score {before:.1f}->{after:.1f} quarantined={q}")

    # 6c'': 乗っ取られた C（C の鍵を持つ攻撃者）がトンネル越しに A へ ".." を送る → A は C を traversal で隔離する
    r = compromised_c_attack("a", "udp://edge-a:51820")
    ok, reason = wait_quarantined("a", c_id, timeout=60)
    record("6c'' compromised C (C's keys) sends ../ to A -> A quarantines C (traversal)",
           ok and "traversal" in (reason or ""),
           f"handshake={r.get('handshake')} codes={r.get('status_codes')} errors={r.get('errors')} reason={reason}")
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
    # IP で書いたループバック・リンクローカルは取り込み（招待を貼る）で 400
    literal = {
        "/data/ep-loop": "tcp://127.0.0.1:8080",            # edge 自身の内部 API
        "/data/ep-meta": "udp://169.254.169.254:51820",     # クラウドのメタデータ
    }
    # ホスト名は名前を引くたびに変わりうるので、送るとき（解決したアドレス）に断る
    hostnames = {"/data/ep-host": "tcp://localhost:8080"}
    ids = []
    try:
        import_codes = {}
        for d, ep in literal.items():
            inv = attacker_invite(d, "evil-endpoint", [ep])
            st, js, _ = add_peer_raw("a", inv["code"])
            import_codes[ep] = st
            if st == 200:
                ids.append(inv["node_id"])
        for d, ep in hostnames.items():
            inv = attacker_invite(d, "evil-endpoint", [ep])
            add_peer("a", inv["code"])
            ids.append(inv["node_id"])

        def refused():
            logs = service_logs("edge-a", since=since)
            lines = [ln for ln in logs.splitlines() if "destination address not allowed" in ln]
            found = {ep: any(ep in ln for ln in lines) for ep in hostnames.values()}
            return all(found.values()), found
        ok, found = wait_for(refused, timeout=40, interval=3)
        # edge-a の内部 API（:8080）に WireGuard のフレームが届いていない＝つながっていない
        logs = service_logs("edge-a", since=since)
        tripped = "tripwire fired" in logs
        record("6e endpoint policy: IP loopback/link-local -> 400 at import, hostname->loopback refused when sending",
               ok and not tripped and all(s == 400 for s in import_codes.values()),
               f"import={import_codes} refused={found} tripwire={tripped}")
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

    # 長さ 65535 のフレームと名乗って 62 バイトだけ送る（本体を待つ）→ 何も返さず AuthTimeout（10 秒）ごろに切る
    tcp = attacker_tcp_garbage("edge-a:7443", send_bytes=64, frame_len=65535)
    ok_tcp = tcp.get("bytes_received", 1) == 0 and (tcp.get("closed_by_peer") or tcp.get("connected") is False)
    ms = tcp.get("closed_after_ms", 0)
    timing_ok = 1000 <= ms <= 20000 if tcp.get("connected") else True
    record("7b tcp-garbage (incomplete frame): 0 bytes, closed near AuthTimeout", ok_tcp and timing_ok, json.dumps(tcp))

    # 長さ 60 の、WireGuard の形でないフレーム → device に渡さず、すぐ切る（AuthTimeout を待たない）
    tcp = attacker_tcp_garbage("edge-a:7443", send_bytes=64, frame_len=60)
    ok_tcp = tcp.get("bytes_received", 1) == 0 and tcp.get("closed_by_peer") is True
    record("7d tcp-garbage (not a WireGuard message): 0 bytes, closed at once (< 1 s)",
           ok_tcp and tcp.get("closed_after_ms", 99999) < 1000, json.dumps(tcp))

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


def wait_release_code(edge, timeout=30):
    # edge は先にトンネルを閉じて相手に知らせ、そのあとで release-code.txt を書く（閉じるのを先にする）。
    # なので相手が隔離に気づいた直後には、まだ status --json にコードが無いことがある。出るまで待つ
    ok, code = wait_for(lambda: (lambda c: (bool(c), c))(release_code_of(edge)), timeout=timeout, interval=1)
    return code if ok else None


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
        code = wait_release_code("edge-b")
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
        good = wait_release_code("edge-b")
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

    # B も C を隔離する（乗っ取られた C が B にも TCP で ".." を送る。C のサイトの 500 では隔離しない）
    pair("b", "c")
    ok, _ = wait_online("b", c_id, timeout=90)
    r = compromised_c_attack("b", "tcp://edge-b:7443")
    ok_b, reason_b = wait_quarantined("b", c_id, timeout=60)
    record("9c B quarantines C too (compromised C sends ../ over TCP)", ok_b and "traversal" in (reason_b or ""),
           f"online_before={ok} handshake={r.get('handshake')} codes={r.get('status_codes')} reason={reason_b}")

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

    # C（本物の edge）は「ほかの鯖にこの鯖が隔離されています」を見られる（隔離したときに送られる最後の心拍。
    # 印は C のノード ID を鍵にした HMAC なので、C は自分の印として読み解ける）。A・B の最後の心拍は、隔離のきっかけを
    # 作った「C の鍵を持つ攻撃者」の接続先へ行く（本当に乗っ取られた C ならそこが C）ので、本物の edge-c に届くのは
    # 知らせで隔離した D の最後の心拍。A の点数による隔離の最後の心拍が相手に届くことは場面 11（11j）で確かめる。
    def reported_on_c():
        s = admin_status("c")
        by = {r.get("by") for r in s.get("reported_us") or []}
        return (d_id in by), sorted(by)
    ok, by = wait_for(reported_on_c, timeout=60, interval=3)
    record("9f C's status shows reported_us from D (D's farewell heartbeat, tag resolved by C)", ok,
           f"reported_us_by={by} a_included={a_id in (by or [])} b_included={b_id in (by or [])}")

    # D は知らせで隔離した相手を自分の知らせには載せない（増幅しない）→ D を経て別の鯖に広がらない
    # （C を知らせているのは A・B だけ。D の心拍に C は載らないことを A の側で確かめる）
    pa = peer_by_id(admin_status("a"), c_id) or {}
    by_a = {r.get("by") for r in pa.get("reports") or []}
    record("9g report-based quarantine is not re-broadcast (A has no report about C from D)", d_id not in by_a,
           f"a_reports_about_c_by={sorted(by_a)}")


# ---------------------------------------------------------------- scenario 11: malicious peer server

# aurora-attack serve の動画（cmd/aurora-attack/serve.go の evilVideos と同じ ID）。
EVIL_OK = "evok000001"  # 正しい中身（比べるため。A は 200 で渡す）
# 細工した応答（ID, パス）。A の利用者に 200 で（全部）届いてはいけない
EVIL_CRAFTED = [
    ("evabs00001", "/hls/playlist.m3u8"),        # 絶対 URL の再生リスト
    ("evkey00001", "/hls/360p/playlist.m3u8"),   # EXT-X-KEY
    ("evtrv00001", "/hls/360p/playlist.m3u8"),   # ../ のセグメント
    ("evhtm00001", "/hls/360p/segment000.ts"),   # HTML のセグメント
    ("evsvg00001", "/thumbnail"),                # SVG のサムネイル
    ("evhtt00001", "/thumbnail"),                # HTML のサムネイル
    ("evpg100001", "/thumbnail"),                # PNG のマジック + HTML
    ("evpg200001", "/thumbnail"),                # 正しい PNG の先頭 + 64 KiB + HTML（流しながら見つける）
    ("evbgt00001", "/thumbnail"),                # Content-Length 6 MiB
    ("evbgs00001", "/hls/360p/segment000.ts"),   # Content-Length 70 MiB
    ("evbgc00001", "/hls/360p/segment000.ts"),   # 長さを言わずに 70 MiB
    ("evbgj00001", ""),                          # 2 MiB の詳細
    ("evslw00001", "/hls/playlist.m3u8"),        # 1 バイトずつ遅く
    ("ev302a0001", ""),                          # 302 → core-a:8081
    ("ev302b0001", "/hls/playlist.m3u8"),        # 302 → 相手の hello
    ("evidm00001", ""),                          # 別の動画の ID
]
EVIL_FUTURE = "evfut00001"  # created_at が 2099 年（一覧から落ちる）
EVIL_CTYPE = "evctp00001"   # 正しい中身を text/html で返す
EVIL_MARKERS = [b"<script", b"<svg", b"<html", b"evil.example", b"<!DOCTYPE"]


def admin_events(node, limit=500):
    st, js, _ = http_json(node, f"/api/aurora/admin/events?limit={limit}", "GET", ADMIN)
    return (js or {}).get("events") or [] if st == 200 else []


def tcp_counters(node):
    return admin_status(node).get("tcp") or {}


def scenario_evil_peer(a_id):
    # 登録された悪い相手の鯖（aurora-attack serve）。A の edge へ TCP（tcp://edge-a:7443）でつなぎ、A の依頼に細工した
    # 応答を返す。A は 1 つずつ断り（502）、点数にし、隔離し（隔離でその TCP の接続も切る）、A の利用者には何も届かない。
    name = f"{PROJECT}-evilpeer"
    evdir = "/data/evilpeer"
    inv = attacker_invite(evdir, "evil-peer")  # 接続先なし（悪い鯖から A へつなぐ）
    evil_id = inv["node_id"]
    add_peer("a", inv["code"])
    a_keys = decode_invite(admin_invite("a"))
    # 1 つずつ確かめるため、しばらく A の隔離の点数を上げておく（最後に 100 に戻して隔離させる）
    put_settings("a", quarantine_threshold=10000)
    summary = {}
    try:
        compose_run_detached(name, "serve", "--dir", evdir, "--peer-wg", a_keys["wg"], "--peer-ed", a_keys["ed"],
                             "--endpoint", "tcp://edge-a:7443", "--udp-port", "0", "--heartbeat", "5s",
                             "--duration", "15m")
        ok, _ = wait_online("a", evil_id, timeout=90)
        p = peer_by_id(admin_status("a"), evil_id) or {}
        record("11 evil peer server (TCP) online at A", ok, f"endpoint={p.get('endpoint')} verified_at={p.get('verified_at')}")
        if not ok:
            dump_logs(["edge-a"])
            return

        # 11a: 比べるための正しい中身は A の利用者に届く（細工したものだけが断られることを示す）
        base = f"/api/aurora/peers/{evil_id}/videos/"
        good = {}
        for sub in ("", "/thumbnail", "/hls/playlist.m3u8", "/hls/360p/playlist.m3u8", "/hls/360p/segment000.ts"):
            s, h, body = http_req("a", base + EVIL_OK + sub, timeout=60)
            good[sub or "detail"] = s
        record("11a evil peer's honest control video is delivered (detail, thumbnail, playlists, segment)",
               all(s == 200 for s in good.values()), str(good))

        # 11b: 細工した応答は 1 つも 200 で（全部）届かず、細工の印も届かない
        before = peer_field("a", evil_id, "score", 0) or 0
        got = {}
        leaked = []
        for vid, sub in EVIL_CRAFTED:
            s, h, body = http_req("a", base + vid + sub, timeout=120)
            got[f"{vid}{sub}"] = s
            if s == 200 or any(m.lower() in body.lower() for m in EVIL_MARKERS):
                leaked.append(f"{vid}{sub}={s}:{body[:60]!r}")
        after = peer_field("a", evil_id, "score", 0) or 0
        record("11b crafted responses (abs URL, EXT-X-KEY, ../, HTML segment, SVG/HTML/polyglot thumbnails, "
               "oversized, slow, 302, id mismatch) never reach A's users",
               not leaked and all(s != 200 for s in got.values()),
               f"leaked={leaked} statuses={got}")

        # 11c: 違う Content-Type の正しい中身は、A が決めた Content-Type でだけ渡す（text/html にはならない）
        ct = {}
        for sub, want in (("/hls/playlist.m3u8", "application/vnd.apple.mpegurl"), ("/thumbnail", "image/png")):
            s, h, body = http_req("a", base + EVIL_CTYPE + sub, timeout=60)
            ct[sub] = (s, h.get("Content-Type"), h.get("X-Content-Type-Options"))
        record("11c peer's wrong Content-Type is never passed on (A sets its own, nosniff)",
               all(s != 200 or ((c or "").startswith(w) and n == "nosniff")
                   for (s, c, n), w in zip(ct.values(), ("application/vnd.apple.mpegurl", "image/png"))),
               str(ct))

        # 11d: 一覧は整えてある（未来の日付の項目は落ち、細工した印は出ない）。すべての鯖の一覧でも同じ
        st, js, raw = http_json("a", f"/api/aurora/peers/{evil_id}/videos")
        ids = {v.get("id") for v in (js or {}).get("videos", [])}
        st2, js2, raw2 = http_json("a", "/api/aurora/videos")
        all_ids = {(v.get("node_id"), v.get("id")) for v in (js2 or {}).get("videos", [])}
        record("11d lists from the evil peer: future-dated item dropped, honest items kept",
               st == 200 and EVIL_OK in ids and EVIL_FUTURE not in ids and (evil_id, EVIL_FUTURE) not in all_ids,
               f"status={st} n={len(ids)} future_listed={EVIL_FUTURE in ids} aggregated_status={st2}")

        # 11e: A は点数にした（中身の誤り・大きすぎる・決まりにないステータス）
        kinds = {e.get("kind") for e in admin_events("a") if e.get("node_id") == evil_id}
        want = {"invalid_response", "oversize_response", "bad_status"}
        record("11e A scored the evil peer (invalid_response, oversize_response, bad_status)",
               want <= kinds and after > before, f"kinds={sorted(kinds)} score {before:.1f}->{after:.1f}")

        # 11f: しきい値を 100 に戻すと、次の細工で隔離する。隔離で悪い鯖の TCP の接続を切り、つなぎ直しは認証されない
        tcp_before = tcp_counters("a")
        put_settings("a", quarantine_threshold=100)
        http_req("a", base + "evabs00001/hls/playlist.m3u8", timeout=60)
        ok, reason = wait_quarantined("a", evil_id, timeout=60)
        record("11f evil peer quarantined by A (score)",
               ok and ("invalid_response" in (reason or "") or "oversize_response" in (reason or "")),
               f"reason={reason}")
        s, _, body = http_req("a", base + EVIL_OK, timeout=30)
        record("11g quarantined evil peer is no longer reachable from A", s in (403, 404, 503), f"status={s}")

        def cut():
            t = tcp_counters("a")
            ok = (t.get("disconnected", 0) > tcp_before.get("disconnected", 0)
                  and t.get("auth_timeouts", 0) > tcp_before.get("auth_timeouts", 0))
            return ok, {k: (tcp_before.get(k), t.get(k)) for k in ("disconnected", "auth_timeouts", "inbound", "pending")}
        ok, det = wait_for(cut, timeout=60, interval=3)
        p = peer_by_id(admin_status("a"), evil_id) or {}
        record("11h quarantine severs the evil peer's TCP connection at once; its reconnects never authenticate",
               ok and not p.get("online"), f"tcp(before,after)={det} online={p.get('online')}")
    finally:
        put_settings("a", quarantine_threshold=100)
        try:
            out = docker_stop_logs(name)
            summary = last_json(out)
        except Exception as e:  # noqa: BLE001
            summary = {"error": str(e)}
        docker_rm(name)
    hits = summary.get("hits") or {}
    crafted_hits = sum(v for k, v in hits.items() if any(vid in k for vid, _ in EVIL_CRAFTED))
    record("11i A never followed the evil peer's redirects, and the crafted responses really came from the peer",
           summary.get("redirect_followed") == 0 and crafted_hits >= len(EVIL_CRAFTED),
           f"redirect_followed={summary.get('redirect_followed')} crafted_hits={crafted_hits} "
           f"heartbeats_ok={summary.get('heartbeats_ok')}")
    # 隔離した相手には、その相手の印だけを載せた最後の心拍を送る（相手の管理者が「隔離された」を見られる）
    record("11j A's farewell heartbeat with the evil peer's report tag reached it",
           (hits.get("farewell") or 0) >= 1, f"farewell={hits.get('farewell')}")
    return evil_id


# ---------------------------------------------------------------- scenario 13: fairness under hostile peers

FAIR_TOTAL = 200  # core の aggregateMaxVideos
AGG_SLOTS = 4  # core の aggregateSlots（同時に動く集めた一覧）


def scenario_fairness(a_id, b_id, manifests):
    # 13a・13b: 登録された悪い相手の鯖 2 つ（aurora-attack serve --list-flood 100）が、一覧に created_at を
    # 今の時刻にした動画を 100 件ずつ返す。全部をまとめて新しい順に切ると 200 件が悪い鯖だけで埋まり、
    # B の（古い）動画が押し出される。core は相手ごとに順番に取るので、B の公開動画はすべて残る。
    # 13c: 1 つの送信元（X-Real-IP）からの使えないトークンの洪水で、ほかの送信元の管理者が締め出されない。
    want_b = {v["id"] for v in manifests["site-b"]["videos"] if v["expect_public"]}
    ok, _ = wait_online("a", b_id, timeout=90)
    if not ok or not want_b:
        record("13 B is online at A before the fairness check", False, f"online={ok} b_public={sorted(want_b)}")
        return
    a_keys = decode_invite(admin_invite("a"))
    flooders = []  # (name, node_id)
    summaries = {}
    q = f"collapse{int(time.time()) % 100000}"
    try:
        for i in (1, 2):
            inv = attacker_invite(f"/data/flood{i}", f"flood-peer-{i}")
            add_peer("a", inv["code"])
            name = f"{PROJECT}-flood{i}"
            compose_run_detached(name, "serve", "--dir", f"/data/flood{i}", "--name", f"flood-peer-{i}",
                                 "--peer-wg", a_keys["wg"], "--peer-ed", a_keys["ed"],
                                 "--endpoint", "tcp://edge-a:7443", "--udp-port", "0", "--heartbeat", "5s",
                                 "--duration", "10m", "--list-flood", "100", "--list-delay", "1500ms")
            flooders.append((name, inv["node_id"]))
        online = [wait_online("a", fid, timeout=90)[0] for _, fid in flooders]
        if not all(online):
            record("13 flood peers online at A", False, f"online={online}")
            dump_logs(["edge-a"])
            return

        # 13a: すべての鯖の一覧
        st = admin_status("a")
        targets = [p for p in st.get("peers") or []
                   if p.get("online") and p.get("enabled") and p.get("allow_view") and not p.get("quarantined")]
        status, js, _ = http_json("a", "/api/aurora/videos", timeout=60)
        vids = (js or {}).get("videos") or []
        errs = (js or {}).get("errors") or []
        per = {}
        for v in vids:
            per[v.get("node_id")] = per.get(v.get("node_id"), 0) + 1
        got_b = {v.get("id") for v in vids if v.get("node_id") == b_id}
        floor_share = FAIR_TOTAL // max(1, len(targets))
        flood_counts = {fid: per.get(fid, 0) for _, fid in flooders}
        record("13a peers stamping created_at=now cannot push B out of the all-servers list (fair share per peer)",
               status == 200 and want_b <= got_b and len(vids) == FAIR_TOTAL
               and all(c >= min(100, floor_share) for c in flood_counts.values())
               and not any(e.get("node_id") in flood_counts for e in errs),
               f"status={status} n={len(vids)} targets={len(targets)} b={len(got_b)}/{len(want_b)} "
               f"flood={list(flood_counts.values())} floor={floor_share} errors={errs}")

        # 13b: 同じ一覧（同じ ?q=）を 4 人（core が同時に動かす集めた一覧の上限 aggregateSlots）が同時に開いても、
        # 相手ごとに問い合わせはほぼ 1 回。?q= の付いた一覧は覚えない（core の listBudget）ので、まとまるのは問い合わせ中に
        # 重なった依頼だけ。悪い鯖は一覧を 1.5 秒待ってから返す（--list-delay）ので、4 本がそろって出れば必ずその中に重なる
        res = []
        lock = threading.Lock()
        start = threading.Barrier(AGG_SLOTS)

        def one():
            try:
                start.wait(30)
            except threading.BrokenBarrierError:
                pass
            s, _, _ = http_req("a", f"/api/aurora/videos?q={q}", timeout=60)
            with lock:
                res.append(s)
        threads = [threading.Thread(target=one) for _ in range(AGG_SLOTS)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(90)
        summaries["13b_statuses"] = sorted(res)

        # 13d: ?q= を替えた集めた一覧を 20 本同時に開く（匿名の利用者がメモリを使い切らせようとする形）。core が同時に
        # 動かすのは 4 本までで、ほかは 3 秒待って 503 busy（悪い鯖は 1.5 秒待つので、4 本ずつでは 3 秒のうちに
        # 全部は回らない）。core は落ちず、そのあとの依頼はふつうに通る
        res_d = []
        start_d = threading.Barrier(20)

        def one_d(i):
            try:
                start_d.wait(30)
            except threading.BrokenBarrierError:
                pass
            s, h, b = http_req("a", f"/api/aurora/videos?q=cap{i}x{int(time.time())}", timeout=60)
            with lock:
                res_d.append((s, b"busy" in (b or b""), bool((h or {}).get("Retry-After"))))
        threads = [threading.Thread(target=one_d, args=(i,)) for i in range(20)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(90)
        after, after_js, _ = http_json("a", "/api/aurora/videos", timeout=60)
        oks = sum(1 for s, _, _ in res_d if s == 200)
        busy = sum(1 for s, b, ra in res_d if s == 503 and b and ra)
        record("13d many concurrent random-q all-servers lists: core runs at most 4, the rest get 503 busy, and it still answers afterwards",
               len(res_d) == 20 and oks + busy == 20 and busy >= 8 and oks >= AGG_SLOTS and after == 200
               and isinstance((after_js or {}).get("videos"), list),
               f"ok={oks} busy={busy} statuses={sorted(s for s, _, _ in res_d)} after={after}")
    finally:
        for name, fid in flooders:
            try:
                summaries[fid] = last_json(docker_stop_logs(name))
            except Exception as e:  # noqa: BLE001
                summaries[fid] = {"error": str(e)}
            docker_rm(name)
            delete_peer("a", fid)
    if "13b_statuses" in summaries:
        key = f"GET /aurora/v1/videos?q={q}"
        fetches = {fid: (summaries.get(fid, {}).get("hits") or {}).get(key, 0) for _, fid in flooders}
        statuses = summaries["13b_statuses"]
        record("13b 4 identical concurrent all-servers lists collapse into at most 2 fetches per peer",
               statuses == [200] * AGG_SLOTS and all(1 <= n <= 2 for n in fetches.values()),
               f"statuses={statuses} fetches_per_peer={list(fetches.values())}")

    # 13c: 一人の送信元から使えないトークンを流し続けても、別の送信元の（core がまだ確かめていない）管理者は入れる
    flood_ip, admin_ip = "198.51.100.7", "198.51.100.8"
    codes = {}
    for i in range(80):
        s, _, _ = http_req("d", "/api/aurora/admin/status", token=f"Bearer junk-{i}-{time.time_ns()}",
                           headers={"X-Real-IP": flood_ip})
        codes[s] = codes.get(s, 0) + 1
    s_admin, _, body = http_req("d", "/api/aurora/admin/status", token="Bearer second-admin-token",
                                headers={"X-Real-IP": admin_ip})
    # 洪水の送信元はそのまま断られ続ける（1 秒 2 回ずつ戻るので、すぐ続けた 5 回のうち多くても 2 回しか通らない）
    again = []
    for i in range(5):
        s, _, b = http_req("d", "/api/aurora/admin/status", token=f"Bearer junk-x{i}-{time.time_ns()}",
                           headers={"X-Real-IP": flood_ip})
        again.append((s, b"rate_limited" in b))
    limited = sum(1 for s, rl in again if s == 429 and rl)
    record("13c junk-token flood from one client is limited per client; another client's fresh admin token still gets in",
           codes.get(429, 0) > 0 and s_admin == 200 and limited >= 3,
           f"flood={codes} admin={s_admin}:{body[:60]!r} flood_again={[s for s, _ in again]}")


# ---------------------------------------------------------------- scenario 12: TCP transport attacks

def probe_peer_on(node):
    # 鍵を持つ・TCP だけの正しい相手（attacker の別の鍵 /data/tcpprobe）を node に登録する
    inv = attacker_invite("/data/tcpprobe", "tcp-probe")
    add_peer(node, inv["code"])
    return inv["node_id"]


def tcp_probe_request(keys, count=3):
    # UDP を使わず TCP だけで node（edge-b）につなぎ、hello を送る
    return attacker_request(keys["wg"], keys["ed"], "tcp://edge-b:7443", "/aurora/v1/hello", count=count,
                            dir_="/data/tcpprobe", udp_port=0)


def scenario_tcp_attacks():
    # B は TCP だけを載せた鯖（tcp://edge-b:7443）。鍵を持たない攻撃者が TCP の待ち受けを叩いても、
    # B の edge は軽いまま、登録した TCP だけの相手はつながる。
    probe_id = probe_peer_on("b")
    b_keys = decode_invite(admin_invite("b"))
    names = []
    try:
        # 12a: 小さなフレームの洪水（すぐ切られる）と、形だけ正しい type 4 のフレームの洪水（少し渡すと読むのを止め、
        # AuthTimeout で切る）。その間も B の CPU は低く、TCP だけの相手は hello が通る
        t0 = tcp_counters("b")
        floods = []
        for frame, extra in (("tiny", []), ("valid4", ["--once"])):
            cmd = ["docker", "compose", "-p", PROJECT, "-f", COMPOSE_FILE, "run", "--rm", "-T", "attacker",
                   "tcp-flood", "--addr", "edge-b:7443", "--conns", "8", "--frame", frame, "--duration", "25s", *extra]
            floods.append((frame, subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                                   encoding="utf-8", errors="replace")))
        time.sleep(5)
        cpu = [docker_cpu("edge-b") for _ in range(3)]
        probe = tcp_probe_request(b_keys, count=5)
        res = {}
        for frame, pr in floods:
            out, _ = pr.communicate(timeout=120)
            try:
                res[frame] = last_json(out)
            except Exception as e:  # noqa: BLE001
                res[frame] = {"error": str(e)}
        t1 = tcp_counters("b")
        tiny, v4 = res.get("tiny", {}), res.get("valid4", {})
        cpu_ok = all(c is not None for c in cpu) and sorted(cpu)[1] < 50
        ok = (tiny.get("closed_by_peer", 0) >= 8 and 0 <= tiny.get("closed_ms_median", 99999) < 1000
              and tiny.get("bytes_received", 1) == 0
              and v4.get("closed_by_peer") == 8 and 8000 <= v4.get("closed_ms_min", 0) and v4.get("closed_ms_max", 99999) <= 20000
              and v4.get("bytes_received", 1) == 0
              and t1.get("bad_frames", 0) - t0.get("bad_frames", 0) >= 8
              and t1.get("pre_auth_held", 0) - t0.get("pre_auth_held", 0) >= 8
              and t1.get("rate_limited", 0) > t0.get("rate_limited", 0))
        record("12a tiny-frame flood closed at once, type-4 flood held then cut at AuthTimeout; nothing sent back",
               ok, f"tiny={tiny} valid4={v4} "
               f"bad_frames+={t1.get('bad_frames', 0) - t0.get('bad_frames', 0)} "
               f"pre_auth_held+={t1.get('pre_auth_held', 0) - t0.get('pre_auth_held', 0)} "
               f"rate_limited+={t1.get('rate_limited', 0) - t0.get('rate_limited', 0)}")
        record("12b during the flood B's edge stays light and a TCP-only peer still gets through",
               cpu_ok and probe.get("handshake") is True and probe.get("status_codes") == {"200": 5},
               f"edge-b cpu%={cpu} probe={probe.get('status_codes')} errors={probe.get('errors')} "
               f"elapsed_ms={probe.get('elapsed_ms')}")

        # 12c: 9 つの送信元（送信元ごとの上限は 8）から 72 本の黙った接続で未認証の枠（64）を埋め続ける。
        # 一番古い未認証の接続から追い出すので、TCP だけの相手は新しくつないでも認証まで行ける
        t0 = tcp_counters("b")
        for i in range(9):
            names.append(compose_run_detached(f"{PROJECT}-hold-{i}", "tcp-flood", "--addr", "edge-b:7443", "--conns", "8",
                                              "--frame", "none", "--duration", "90s", "--reconnect-delay", "500ms"))
        time.sleep(8)
        mid = tcp_counters("b")
        probe = tcp_probe_request(b_keys, count=3)
        t1 = tcp_counters("b")
        record("12c >64 silent unauthenticated connections from 9 sources: oldest evicted, TCP-only peer still connects",
               probe.get("handshake") is True and probe.get("status_codes") == {"200": 3}
               and t1.get("evicted", 0) > t0.get("evicted", 0) and mid.get("pending", 0) >= 48,
               f"pending={mid.get('pending')} inbound={mid.get('inbound')} evicted+={t1.get('evicted', 0) - t0.get('evicted', 0)} "
               f"rejected+={t1.get('rejected', 0) - t0.get('rejected', 0)} probe={probe.get('status_codes')} "
               f"errors={probe.get('errors')}")
    finally:
        docker_rm(*names)
        delete_peer("b", probe_id)


# ---------------------------------------------------------------- scenarios 14-16: games / static sites (apps)

# Docs/AuroraLink.md 4.13.11。core-a の :8082（アプリの配信口）・core-d の :8082・web-a（本物の aurora-apps.conf の nginx）
APPS_PORT = {"a": 18191, "d": 18194}
WEB_A_PORT = 18192
APPS_SUFFIX = "apps.aurora-e2e.test"
APPS_PORT_SUFFIX = ":3102"
MAIN_ORIGIN = "http://127.0.0.1:3102"
APPS_CSP_STATIC = ("default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; "
                   "style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; "
                   "font-src 'self' data:; connect-src 'self' data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; "
                   "manifest-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; webrtc 'block'")
APPS_CSP_CORE = APPS_CSP_STATIC + "; frame-ancestors " + MAIN_ORIGIN
# 拡張子 → 配信口が付ける Content-Type（4.13.2 の表）
APP_TYPES = {"html": "text/html", "htm": "text/html", "js": "text/javascript", "mjs": "text/javascript", "css": "text/css",
             "json": "application/json", "wasm": "application/wasm", "data": "application/octet-stream",
             "bin": "application/octet-stream", "png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg",
             "gif": "image/gif", "webp": "image/webp", "ico": "image/x-icon", "svg": "image/svg+xml",
             "woff": "font/woff", "woff2": "font/woff2", "ttf": "font/ttf", "otf": "font/otf", "mp3": "audio/mpeg",
             "ogg": "audio/ogg", "wav": "audio/wav", "mp4": "video/mp4", "webm": "video/webm", "txt": "text/plain",
             "xml": "application/xml"}
# 細工の印（A の利用者に届いてはいけない）
APP_MARKERS = [b"<script", b"evil.example", b"EVILCOOKIE", b"default-src *", b"<!DOCTYPE"]


class AppResp:
    def __init__(self, status, msg, body, cut=False, n=0, found=()):
        self.status, self.msg, self.body, self.cut, self.n, self.found = status, msg, body, cut, n, set(found)

    def h(self, name):
        return self.msg.get(name) if self.msg is not None else None

    def all(self, name):
        return (self.msg.get_all(name) or []) if self.msg is not None else []


def app_req(port, host, path, method="GET", headers=(), timeout=120, keep=1 << 20, scan=()):
    """Host と生のパスをそのまま送る（http.client。%xx・..・// も書き換えない）。本文は keep バイトまで残し、
    それより後ろは数えながら scan の印を探す（大きなファイルでもメモリに溜めない）。途中で切られたら cut。"""
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        conn.putrequest(method, path, skip_host=True, skip_accept_encoding=True)
        conn.putheader("Host", host)
        for k, v in headers:
            conn.putheader(k, v)
        conn.endheaders()
        resp = conn.getresponse()
        kept, n, tail, found, cut = bytearray(), 0, b"", set(), False
        try:
            while True:
                chunk = resp.read(1 << 16)
                if not chunk:
                    break
                n += len(chunk)
                if len(kept) < keep:
                    kept += chunk[:keep - len(kept)]
                window = (tail + chunk).lower()
                for m in scan:
                    if m.lower() in window:
                        found.add(m)
                tail = chunk[-64:]
        except (http.client.IncompleteRead, ConnectionError, OSError):
            cut = True
        return AppResp(resp.status, resp.msg, bytes(kept), cut, n, found)
    except (OSError, http.client.HTTPException) as e:
        return AppResp(0, None, f"{type(e).__name__}: {e}".encode())
    finally:
        conn.close()


def app_host(letter, app_id, node_id, suffix=APPS_SUFFIX + APPS_PORT_SUFFIX):
    return f"{letter}-{app_id}-{node_id}.{suffix}"


def app_type(path, gz):
    name = path.rsplit("/", 1)[-1].lower()
    parts = name.split(".")
    if parts[-1] in ("gz", "br"):
        return APP_TYPES[parts[-2]] if gz else "application/octet-stream"
    return APP_TYPES[parts[-1]]


def apps_header_problems(r, via_nginx=False, ok=True):
    # 4.13.8 の表（:8082）と 4.13.9（nginx を通すと CSP が 2 つ）
    p = []
    csp = r.all("Content-Security-Policy")
    if via_nginx:
        if sorted(csp) != sorted([APPS_CSP_CORE, APPS_CSP_STATIC]):
            p.append(f"csp={csp}")
    elif csp != [APPS_CSP_CORE]:
        p.append(f"csp={csp}")
    for name, want in (("X-Content-Type-Options", "nosniff"), ("Referrer-Policy", "no-referrer"),
                       ("Cross-Origin-Opener-Policy", "same-origin"), ("Cross-Origin-Resource-Policy", "same-origin"),
                       ("X-Robots-Tag", "noindex, nofollow, noarchive"),
                       # CSP が止めない WebRTC・DNS の先読み・リダイレクト・移動も止める（Chrome 152 から）、Service Worker の登録に
                       # ブラウザーのキャッシュを使わせない
                       ("Connection-Allowlist", "(response-origin)"), ("X-DNS-Prefetch-Control", "off"),
                       ("Vary", "Service-Worker")):
        if r.all(name) != [want]:
            p.append(f"{name}={r.all(name)}")
    if r.h("Origin-Agent-Cluster") != "?1":
        p.append("origin-agent-cluster")
    pp = r.h("Permissions-Policy") or ""
    if "camera=()" not in pp or "microphone=()" not in pp or "geolocation=()" not in pp:
        p.append(f"permissions-policy={pp[:60]}")
    for name in ("Set-Cookie", "Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "X-Frame-Options",
                 "Location", "Refresh", "Link", "Content-Disposition", "ETag", "Last-Modified"):
        if r.h(name) is not None:
            p.append(f"has {name}")
    cc = r.h("Cache-Control")
    if ok and cc != "private, max-age=300":
        p.append(f"cache-control={cc}")
    if not ok and cc != "no-store":
        p.append(f"error cache-control={cc}")
    return p


def site_log_requests(service):
    # 偽の Atomosidea の依頼の記録（1 行の JSON）
    out = []
    for ln in service_logs(service).splitlines():
        i = ln.find("{")
        if i < 0:
            continue
        try:
            o = json.loads(ln[i:])
        except json.JSONDecodeError:
            continue
        if o.get("msg") == "request":
            out.append(o)
    return out


def app_file_requests(service, app_id, path=None):
    return [o for o in site_log_requests(service)
            if (o.get("host") or "").startswith(app_id + ".") and (path is None or o.get("path") == path)]


def manifest_app(man, slot):
    for a in man.get("apps") or []:
        if a["slot"] == slot:
            return a
    raise RuntimeError(f"app slot {slot} not in manifest {man.get('name')}")


def public_status(node):
    st, js, _ = http_json(node, "/api/aurora/status")
    return (js or {}) if st == 200 else {}


def wait_remote_apps(node, peer_id, want, timeout=60):
    return wait_for(lambda: (bool(peer_field(node, peer_id, "remote_apps")) == want, peer_field(node, peer_id, "remote_apps")),
                    timeout=timeout, interval=2)


def wait_status(port, host, path, want, timeout=40):
    def check():
        s = app_req(port, host, path, timeout=15).status
        return s == want, s
    return wait_for(check, timeout=timeout, interval=1)


def scenario_apps_happy(a_id, b_id, manifests):
    man = manifests["site-b"]
    try:
        gpub, gpriv, gteam = (manifest_app(man, s) for s in ("gpub", "gpriv", "gteam"))
        spub, spriv, sbad = (manifest_app(man, s) for s in ("spub", "spriv", "sbadentry"))
    except RuntimeError as e:
        record("14 fakesite has games and sites", False, str(e))
        return False
    ok, _ = wait_online("a", b_id, timeout=90)
    if not ok:
        record("14 B is online at A before the apps check", False)
        return False
    g_host, s_host = app_host("g", gpub["id"], b_id), app_host("s", spub["id"], b_id)

    # 14a: 既定はどれも OFF。片方（A が見る）だけ ON にしても、B が見せなければ何も出ず、B には何も届かない
    sa = public_status("a")
    adm_a, adm_b = admin_status("a"), admin_status("b")
    pa = peer_by_id(adm_a, b_id) or {}
    pb = peer_by_id(adm_b, a_id) or {}
    defaults_off = ((sa.get("apps") or {}).get("configured") is True and (sa.get("apps") or {}).get("enabled") is False
                    and not pa.get("allow_apps_view") and not pa.get("allow_apps_share") and not pa.get("remote_apps")
                    and not pb.get("allow_apps_view") and not pb.get("allow_apps_share")
                    and (adm_b.get("settings") or {}).get("apps_share_enabled") is False
                    and (adm_a.get("settings") or {}).get("apps_view_enabled") is False)
    st_list, js_list, _ = http_json("a", "/api/aurora/games")
    st_peer, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/games")
    r_off = app_req(APPS_PORT["a"], g_host, "/index.html")
    put_settings("a", apps_view_enabled=True)
    patch_peer("a", b_id, allow_apps_view=True)
    time.sleep(13)  # 心拍（10 秒）と core の状態の覚え（3 秒）を過ぎても
    pa = peer_by_id(admin_status("a"), b_id) or {}
    sa1 = public_status("a")
    st_list1, js_list1, _ = http_json("a", "/api/aurora/games")
    r_one = app_req(APPS_PORT["a"], g_host, "/index.html")
    st_peer1, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/games")
    site_api = [o for o in site_log_requests("site-b")
                if (o.get("path") or "").startswith(("/api/games", "/api/static-sites"))]
    host_reqs = app_file_requests("site-b", gpub["id"])
    b_unknown = [e for e in admin_events("b") if e.get("node_id") == a_id and e.get("kind") in ("unknown_path", "traversal")]
    record("14a apps are off by default on both sides; A viewing alone shows nothing and nothing reaches B",
           defaults_off and st_list == 200 and (js_list or {}).get("apps") == [] and (js_list or {}).get("errors") == []
           and st_peer == 404 and r_off.status == 403
           and pa.get("remote_apps") is False and (sa1.get("apps") or {}).get("peers_online") == 0
           and st_list1 == 200 and (js_list1 or {}).get("apps") == [] and r_one.status == 403 and st_peer1 == 404
           and not site_api and not host_reqs and not b_unknown,
           f"defaults_off={defaults_off} list={st_list}:{js_list} peer={st_peer} file={r_off.status} | one-sided: "
           f"remote_apps={pa.get('remote_apps')} apps={sa1.get('apps')} list={st_list1}:{(js_list1 or {}).get('apps')} "
           f"file={r_one.status} peer={st_peer1} | site-b api={len(site_api)} files={len(host_reqs)} b_events={len(b_unknown)}")

    # 14b: B も見せる → 心拍のあと A の remote_apps が true、peers_online が 1
    put_settings("b", apps_share_enabled=True)
    patch_peer("b", a_id, allow_apps_share=True)
    ok, ra = wait_remote_apps("a", b_id, True, timeout=45)

    def enabled():
        s = public_status("a").get("apps") or {}
        return s.get("enabled") is True and s.get("peers_online") == 1, s
    ok2, apps_st = wait_for(enabled, timeout=20, interval=1)
    record("14b both sides opt in -> A sees remote_apps=true, status.apps enabled with 1 peer", ok and ok2,
           f"remote_apps={ra} apps={apps_st}")

    # 14c: 一覧は公開のゲーム・サイトだけ（非公開・チーム・入口が php のサイトは出ない）。詳細の url は core が作る
    lists = {}
    for kind in ("games", "sites"):
        st1, j1, _ = http_json("a", f"/api/aurora/{kind}")
        st2, j2, _ = http_json("a", f"/api/aurora/peers/{b_id}/{kind}")
        lists[kind] = (st1, {(x.get("node_id"), x.get("id")) for x in (j1 or {}).get("apps", [])}, (j1 or {}).get("errors"),
                       st2, {x.get("id") for x in (j2 or {}).get("apps", [])})
    lists_ok = (lists["games"][0] == 200 and lists["games"][1] == {(b_id, gpub["id"])} and lists["games"][2] == []
                and lists["games"][3] == 200 and lists["games"][4] == {gpub["id"]}
                and lists["sites"][0] == 200 and lists["sites"][1] == {(b_id, spub["id"])} and lists["sites"][2] == []
                and lists["sites"][3] == 200 and lists["sites"][4] == {spub["id"]})
    st_g, jg, _ = http_json("a", f"/api/aurora/peers/{b_id}/games/{gpub['id']}")
    st_s, js_, _ = http_json("a", f"/api/aurora/peers/{b_id}/sites/{spub['id']}")
    jg, js_ = jg or {}, js_ or {}
    leaked_keys = [k for k in ("uploader_id", "game_url", "team_id", "status", "processing_details", "minio_path", "user_id")
                   if k in jg or k in js_]
    detail_ok = (st_g == 200 and jg.get("url") == f"http://{g_host}/index.html" and jg.get("kind") == "game"
                 and jg.get("entry") == "index.html" and jg.get("width") == 960 and jg.get("height") == 600
                 and jg.get("scale") == 0.8 and jg.get("offset_x") == -12 and jg.get("node_id") == b_id
                 and st_s == 200 and js_.get("url") == f"http://{s_host}/index.html" and "width" not in js_
                 and not leaked_keys)
    hidden = {}
    for kind, a in (("games", gpriv), ("games", gteam), ("sites", spriv), ("sites", sbad)):
        s, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/{kind}/{a['id']}")
        hidden[a["slot"]] = s
    record("14c lists show only B's public game/site; detail url is http://g-<id>-<node>.apps.aurora-e2e.test:3102/index.html",
           lists_ok and detail_ok and all(s == 404 for s in hidden.values()),
           f"lists={lists} detail={st_g}:{jg.get('url')} site={st_s}:{js_.get('url')} leaked={leaked_keys} hidden={hidden}")

    # 14d: core-a の :8082 に正しい Host で：B のファイルと同じバイト、決めた Content-Type、gzip はそのまま、ヘッダーの組
    bad = []
    for kind, a, host in (("game", gpub, g_host), ("site", spub, s_host)):
        for path, f in sorted(a["files"].items()):
            if path == "fake.png":
                continue
            gz = f.get("encoding") == "gzip"
            r = app_req(APPS_PORT["a"], host, "/" + path,
                        headers=(("Cookie", "atm_refresh=secret"), ("Authorization", "Bearer admin-token"),
                                 ("Referer", "http://127.0.0.1:3102/aurora")))
            probs = apps_header_problems(r)
            if r.status != 200 or r.cut or hashlib.sha256(r.body).hexdigest() != f["sha256"]:
                probs.append(f"status={r.status} cut={r.cut} n={r.n}")
            if r.h("Content-Type") != app_type(path, gz):
                probs.append(f"type={r.h('Content-Type')}")
            if (r.h("Content-Encoding") == "gzip") != gz or (gz and r.body[:3] != b"\x1f\x8b\x08"):
                probs.append(f"encoding={r.h('Content-Encoding')}")
            if probs:
                bad.append(f"{kind}:{path}:{probs}")
    r_root = app_req(APPS_PORT["a"], g_host, "/")
    r_q = app_req(APPS_PORT["a"], g_host, "/index.html?v=1&x=%2e%2e")
    r_head = app_req(APPS_PORT["a"], g_host, "/index.html", method="HEAD")
    r_robots = app_req(APPS_PORT["a"], g_host, "/robots.txt")
    want_idx = gpub["files"]["index.html"]["sha256"]
    extra_ok = (r_root.status == 200 and hashlib.sha256(r_root.body).hexdigest() == want_idx
                and r_q.status == 200 and hashlib.sha256(r_q.body).hexdigest() == want_idx
                and r_head.status == 200 and r_head.n == 0
                and r_head.h("Content-Length") == str(gpub["files"]["index.html"]["size"])
                and r_robots.status == 200 and b"Disallow: /" in r_robots.body)
    for r in (r_root, r_q, r_head, r_robots):
        if apps_header_problems(r):
            bad.append(f"extra:{apps_header_problems(r)}")
    # B の偽の Atomosidea に届いた依頼には利用者の Cookie・Authorization も Accept-Encoding も無い
    reqs = app_file_requests("site-b", gpub["id"]) + app_file_requests("site-b", spub["id"])
    creds = [o for o in reqs if o.get("cookie") or o.get("auth") or o.get("accept_encoding")]
    record("14d core :8082 serves B's files byte-identical with fixed types (gzip kept), the full header set, "
           "'/' and ?query -> index.html, HEAD, robots.txt; B's site never sees cookies/auth/Accept-Encoding",
           not bad and extra_ok and bool(reqs) and not creds,
           f"bad={bad[:6]} root={r_root.status} q={r_q.status} head={r_head.status}/{r_head.n} robots={r_robots.status} "
           f"site_requests={len(reqs)} with_creds={len(creds)}")

    # 14e: Host 違いは 404 で B に届かない。形は正しいが登録していないノードは 403。s- のラベルでゲームの ID は B が 404。
    #      /.aurora-auth は 204、A が B の「アプリを見る」を切ると 403
    before = len(app_file_requests("site-b", gpub["id"]))
    wrong_hosts = {
        "sslip": app_host("g", gpub["id"], b_id, "127-0-0-1.sslip.io:3102"),
        "port": app_host("g", gpub["id"], b_id, APPS_SUFFIX + ":3101"),
        "noport": app_host("g", gpub["id"], b_id, APPS_SUFFIX),
        "upper": app_host("g", gpub["id"], b_id, "127-0-0-1.NIP.IO:3102"),
        "upperlabel": app_host("G", gpub["id"], b_id),
        "main": "127.0.0.1:3102",
        "local-game": f"{gpub['id']}.localhost",
        "suffix-only": APPS_SUFFIX + APPS_PORT_SUFFIX,
    }
    wh = {k: app_req(APPS_PORT["a"], h, "/index.html").status for k, h in wrong_hosts.items()}
    wh_auth = {k: app_req(APPS_PORT["a"], h, "/.aurora-auth").status for k, h in wrong_hosts.items()}
    after = len(app_file_requests("site-b", gpub["id"]))
    unreg = app_req(APPS_PORT["a"], app_host("g", gpub["id"], "a" * 32), "/index.html").status
    s_label = app_req(APPS_PORT["a"], app_host("s", gpub["id"], b_id), "/index.html")
    auth_ok = app_req(APPS_PORT["a"], g_host, "/.aurora-auth")
    patch_peer("a", b_id, allow_apps_view=False)
    ok_off, st_off = wait_status(APPS_PORT["a"], g_host, "/.aurora-auth", 403, timeout=20)
    file_off = app_req(APPS_PORT["a"], g_host, "/index.html").status
    patch_peer("a", b_id, allow_apps_view=True)
    ok_on, _ = wait_status(APPS_PORT["a"], g_host, "/.aurora-auth", 204, timeout=20)
    record("14e Host must match exactly (sslip.io/port/case/main/local-game -> 404, never reaches B); unregistered node -> 403; "
           "s- label with a game id -> 404 from B; /.aurora-auth 204, 403 after allow_apps_view off",
           all(s == 404 for s in wh.values()) and all(s == 403 for s in wh_auth.values()) and after == before
           and unreg == 403 and s_label.status == 404 and not apps_header_problems(s_label, ok=False)
           and auth_ok.status == 204 and ok_off and file_off == 403 and ok_on,
           f"wrong_host={wh} auth={wh_auth} b_requests {before}->{after} unregistered={unreg} s_label={s_label.status} "
           f"auth={auth_ok.status} off={st_off}/{file_off} on_again={ok_on}")

    # 14f: サムネイル
    tg = http_req("a", f"/api/aurora/peers/{b_id}/games/{gpub['id']}/thumbnail")
    ts_ = http_req("a", f"/api/aurora/peers/{b_id}/sites/{spub['id']}/thumbnail")
    record("14f app thumbnails through A are real PNGs (image/png, nosniff)",
           tg[0] == 200 and tg[2][:8] == PNG_MAGIC and (tg[1].get("Content-Type") or "").startswith("image/png")
           and tg[1].get("X-Content-Type-Options") == "nosniff" and ts_[0] == 200 and ts_[2][:8] == PNG_MAGIC,
           f"game={tg[0]}:{tg[1].get('Content-Type')} site={ts_[0]}")

    # 14g: 非公開・チームのゲームのファイルは 404（B の core が公開を確かめる）。B のサイトの fake.png（中身は HTML）は 404 で、
    #      A は B を点数にしない
    before_score = peer_field("a", b_id, "score", 0) or 0
    before_ev = len([e for e in admin_events("a") if e.get("node_id") == b_id])
    hid = {
        "private-game": app_req(APPS_PORT["a"], app_host("g", gpriv["id"], b_id), "/index.html").status,
        "team-game": app_req(APPS_PORT["a"], app_host("g", gteam["id"], b_id), "/index.html").status,
        "private-site": app_req(APPS_PORT["a"], app_host("s", spriv["id"], b_id), "/index.html").status,
        "fake.png": app_req(APPS_PORT["a"], s_host, "/fake.png").status,
        "missing": app_req(APPS_PORT["a"], g_host, "/nothing-here.js").status,
    }
    time.sleep(1)
    after_score = peer_field("a", b_id, "score", 0) or 0
    after_ev = [e for e in admin_events("a") if e.get("node_id") == b_id]
    record("14g B's private/team apps and its HTML-as-png file are 404 through A; A does not score B",
           all(s == 404 for s in hid.values()) and after_score <= before_score + 0.01 and len(after_ev) == before_ev,
           f"{hid} score {before_score:.1f}->{after_score:.1f} events {before_ev}->{len(after_ev)}")

    # 14h: B が見せるのをやめる → 心拍のあと A の一覧は空で errors も空、ファイルは 403。A が全体を切る → enabled false、403。
    #      core-d（AURORA_APPS_ORIGIN なし）は configured false で、:8082 はどれも 404（/.aurora-auth だけは 403）
    patch_peer("b", a_id, allow_apps_share=False)
    ok_ra, _ = wait_remote_apps("a", b_id, False, timeout=45)
    time.sleep(4)
    st_l, jl, _ = http_json("a", "/api/aurora/games")
    f_unshared = app_req(APPS_PORT["a"], g_host, "/index.html").status
    patch_peer("b", a_id, allow_apps_share=True)
    wait_remote_apps("a", b_id, True, timeout=45)
    put_settings("a", apps_view_enabled=False)
    ok_dis, apps_dis = wait_for(lambda: ((public_status("a").get("apps") or {}).get("enabled") is False,
                                         public_status("a").get("apps")), timeout=20, interval=1)
    f_disabled = app_req(APPS_PORT["a"], g_host, "/index.html").status
    put_settings("a", apps_view_enabled=True)
    d_apps = public_status("d").get("apps") or {}
    d_statuses = {p: app_req(APPS_PORT["d"], app_host("g", gpub["id"], b_id), p).status
                  for p in ("/index.html", "/.aurora-auth", "/robots.txt")}
    record("14h B stops sharing -> A's list empty with no errors and files 403; A turns viewing off -> disabled, 403; "
           "core-d without AURORA_APPS_ORIGIN: configured=false, its :8082 answers 404 (auth 403)",
           ok_ra and st_l == 200 and (jl or {}).get("apps") == [] and (jl or {}).get("errors") == [] and f_unshared == 403
           and ok_dis and f_disabled == 403 and d_apps.get("configured") is False and d_apps.get("enabled") is False
           and d_statuses == {"/index.html": 404, "/.aurora-auth": 403, "/robots.txt": 404},
           f"remote_apps_off={ok_ra} list={st_l}:{jl} file_unshared={f_unshared} disabled={apps_dis}/{f_disabled} "
           f"d_apps={d_apps} d={d_statuses}")
    ok, _ = wait_for(lambda: ((public_status("a").get("apps") or {}).get("peers_online", 0) >= 1, None), timeout=60, interval=2)
    return ok


# aurora-attack serve --apps のアプリ（cmd/aurora-attack/serveapps.go と同じ ID）
EVIL_APP_OK = "apok000001"
EVIL_APP_BUDGET = "apbud00001"
EVIL_APP_SITE = "apsite0001"
EVIL_APP_HONEST_FILES = {"index.html": "text/html", "main.js": "text/javascript", "Build/game.wasm.gz": "application/wasm",
                         "logo.png": "image/png"}
EVIL_APP_BAD_FILES = ["evil.png", "poly.png", "big.data", "big2.data", "redir.js", "bad.wasm.gz", "x.js.br", "y.js",
                      "w.wasm", "f.woff2"]
EVIL_APP_BAD_LISTS = ["entrytrv", "entryabs", "entrydot", "entryjs", "dupid", "wrongkind", "over101", "bigjson"]
EVIL_APP_BAD_DETAILS = ["apetrv0001", "apeabs0001", "apedot0001", "apejs00001", "apkind0001", "apbig00001", "apidm00001",
                        "ap302d0001"]


def budget_burst(host, paths, workers=8):
    res = {}
    lock = threading.Lock()
    it = iter(paths)

    def work():
        while True:
            with lock:
                p = next(it, None)
            if p is None:
                return
            # 503（busy：core・edge の枠が一杯で相手に送っていない）は待って送り直す（予算には数えられない）
            for _ in range(20):
                r = app_req(APPS_PORT["a"], host, p, timeout=60)
                if r.status != 503:
                    break
                time.sleep(0.5)
            with lock:
                res[p] = r.status
    threads = [threading.Thread(target=work) for _ in range(workers)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(600)
    return res


def scenario_evil_apps(a_id, manifests):
    # 登録された悪い相手の鯖が「アプリを見せている」と知らせ（serve --apps）、細工したアプリを返す。A は 1 つずつ断り、
    # 点数にし、隔離する。A の利用者には決めた Content-Type と A のヘッダーでしか届かない（4.13.11 の場面 15）
    name = f"{PROJECT}-evilapps"
    evdir = "/data/evilapps"
    inv = attacker_invite(evdir, "evil-apps-peer")
    evil_id = inv["node_id"]
    add_peer("a", inv["code"])
    patch_peer("a", evil_id, allow_apps_view=True)
    put_settings("a", apps_view_enabled=True, quarantine_threshold=10000)
    a_keys = decode_invite(admin_invite("a"))
    host = app_host("g", EVIL_APP_OK, evil_id)
    summary = {}
    budget_reread = 0
    before = 0
    try:
        compose_run_detached(name, "serve", "--dir", evdir, "--name", "evil-apps-peer", "--peer-wg", a_keys["wg"],
                             "--peer-ed", a_keys["ed"], "--endpoint", "tcp://edge-a:7443", "--udp-port", "0",
                             "--heartbeat", "5s", "--duration", "25m", "--apps")
        ok, _ = wait_online("a", evil_id, timeout=90)
        ok2, ra = wait_remote_apps("a", evil_id, True, timeout=40)
        # core は edge の状態を statusCacheTTL（3 秒）覚えるので、core の側でも見えるようになるまで待つ
        ok3, auth = wait_status(APPS_PORT["a"], host, "/.aurora-auth", 204, timeout=20)
        record("15 evil apps peer online at A and announces apps (remote_apps=true); core-a sees it (/.aurora-auth 204)",
               ok and ok2 and ok3, f"online={ok} remote_apps={ra} auth={auth}")
        if not (ok and ok2 and ok3):
            dump_logs(["edge-a"])
            return None

        # 15a: 比べるための正しいアプリは届く（一覧・詳細・サムネイル・ファイル・サイト）。2099 年の項目は一覧から落ちる
        st, jl, _ = http_json("a", f"/api/aurora/peers/{evil_id}/games")
        ids = {x.get("id") for x in (jl or {}).get("apps", [])}
        st_d, jd, _ = http_json("a", f"/api/aurora/peers/{evil_id}/games/{EVIL_APP_OK}")
        st_t, _, tb = http_req("a", f"/api/aurora/peers/{evil_id}/games/{EVIL_APP_OK}/thumbnail")
        good = {}
        for p in EVIL_APP_HONEST_FILES:
            r = app_req(APPS_PORT["a"], host, "/" + p)
            good[p] = (r.status, r.h("Content-Type"), r.h("Content-Encoding"), apps_header_problems(r))
        site_r = app_req(APPS_PORT["a"], app_host("s", EVIL_APP_SITE, evil_id), "/index.html")
        good_ok = all(s == 200 and c == EVIL_APP_HONEST_FILES[p] and not pr for p, (s, c, _, pr) in good.items())
        record("15a evil peer's honest control app is delivered (list without the 2099 item, detail url, thumbnail, files, site)",
               st == 200 and ids == {EVIL_APP_OK, EVIL_APP_BUDGET} and st_d == 200
               and (jd or {}).get("url") == f"http://{host}/index.html" and st_t == 200 and tb[:8] == PNG_MAGIC
               and good_ok and good["Build/game.wasm.gz"][2] == "gzip" and site_r.status == 200,
               f"list={st}:{sorted(ids)} detail={st_d} thumb={st_t} files={good} site={site_r.status}")

        # 15b: 細工した一覧・詳細は 1 つも 200 で届かず、細工の中身（../x.html・evil.example）も出ない
        before = peer_field("a", evil_id, "score", 0) or 0
        lst, det, leaked = {}, {}, []
        for q in EVIL_APP_BAD_LISTS:
            s, h, body = http_req("a", f"/api/aurora/peers/{evil_id}/games?q={q}", timeout=60)
            lst[q] = s
            if s == 200 or b"evil.example" in body or b"../x.html" in body:
                leaked.append(f"list:{q}={s}")
        for vid in EVIL_APP_BAD_DETAILS:
            s, h, body = http_req("a", f"/api/aurora/peers/{evil_id}/games/{vid}", timeout=60)
            det[vid] = s
            if s == 200 or b"evil.example" in body:
                leaked.append(f"detail:{vid}={s}")
        st_agg, jagg, _ = http_json("a", "/api/aurora/games?q=entrytrv", timeout=60)
        agg_ids = {(x.get("node_id"), x.get("id")) for x in (jagg or {}).get("apps", [])}
        agg_err = {e.get("node_id") for e in (jagg or {}).get("errors", [])}
        record("15b crafted lists (bad entry ../ https:// ./ .js, duplicate id, wrong kind, 101 items, 2 MiB) and details "
               "(bad entry, wrong kind, 2 MiB, id mismatch, 302) never reach A's users",
               not leaked and st_agg == 200 and evil_id in agg_err and not any(n == evil_id for n, _ in agg_ids),
               f"leaked={leaked} lists={lst} details={det} aggregated={st_agg} errors_has_evil={evil_id in agg_err}")

        # 15c: 細工したファイルは 1 つも 200 で（全部）届かず、細工の印も届かない。cookie.js は正しい JavaScript なので、
        #      A の決めた text/javascript と A のヘッダーでだけ届く（Set-Cookie・ACAO・相手の CSP・Refresh・Link は出ない）
        files, leaked = {}, []
        for p in EVIL_APP_BAD_FILES:
            r = app_req(APPS_PORT["a"], host, "/" + p, timeout=300, keep=1 << 16, scan=APP_MARKERS)
            files[p] = "cut" if (r.status == 200 and r.cut) else r.status
            if (r.status == 200 and not r.cut) or r.found:
                leaked.append(f"{p}={r.status} cut={r.cut} n={r.n} found={sorted(m.decode() for m in r.found)}")
        rc = app_req(APPS_PORT["a"], host, "/cookie.js", scan=APP_MARKERS)
        cookie_ok = (rc.status == 200 and rc.h("Content-Type") == "text/javascript"
                     and rc.body == b"console.log('aurora cookie.js');\n" and not apps_header_problems(rc) and not rc.found)
        after = peer_field("a", evil_id, "score", 0) or 0
        record("15c crafted files (HTML as png, polyglot png, 200 MiB declared, 130 MiB streamed, 302, bad gzip marker, "
               "br marker, Content-Encoding, wrong magic) never reach A's users; cookie.js only with A's type and headers",
               not leaked and cookie_ok and all(v != 200 for v in files.values()),
               f"leaked={leaked} files={files} cookie.js={rc.status}:{rc.h('Content-Type')}:{apps_header_problems(rc)} "
               f"score {before:.1f}->{after:.1f}")

        # 15d: どのパスにも 200 を返すゲーム：A の利用者が 2001 個の違うパスを読むと 2001 個目は 403 で app_budget。
        #      そのあとの新しいパスは相手に取りに行かない（相手への依頼は 2001 回のまま）。読んだパスは読める
        bhost = app_host("g", EVIL_APP_BUDGET, evil_id)
        res = budget_burst(bhost, [f"/f/{i:04d}.txt" for i in range(2001)])
        n200 = sum(1 for s in res.values() if s == 200)
        n403 = sum(1 for s in res.values() if s == 403)
        more = {p: app_req(APPS_PORT["a"], bhost, p).status for p in ("/g/0001.txt", "/g/0002.txt", "/g/0003.txt")}
        known = [p for p, s in sorted(res.items()) if s == 200][:2]
        again = {p: app_req(APPS_PORT["a"], bhost, p).status for p in known}
        budget_reread = len(known)
        ev = [e for e in admin_events("a") if e.get("node_id") == evil_id and e.get("kind") == "app_budget"]
        record("15d 2001 distinct files of one app: 2000 delivered, the 2001st refused (403) with app_budget; new paths are "
               "then refused without asking the peer; known paths still load",
               len(res) == 2001 and n200 == 2000 and n403 == 1 and all(s == 403 for s in more.values())
               and all(s == 200 for s in again.values()) and len(ev) >= 1,
               f"ok={n200} refused={n403} other={sorted(set(res.values()) - {200, 403})} new_after={more} known={again} "
               f"app_budget_events={len(ev)}")

        # 15f・15g: A は点数にした。キャッシュ（web-a の nginx）に入れてから隔離すると、/.aurora-auth は 403 で、
        #           キャッシュにあったファイルも出ない
        kinds = {e.get("kind") for e in admin_events("a") if e.get("node_id") == evil_id}
        want = {"invalid_response", "oversize_response", "bad_status", "app_budget"}
        record("15f A scored the evil apps peer (invalid_response, oversize_response, bad_status, app_budget)",
               want <= kinds and (peer_field("a", evil_id, "score", 0) or 0) > before, f"kinds={sorted(kinds)}")
        w1 = app_req(WEB_A_PORT, host, "/main.js")
        w2 = app_req(WEB_A_PORT, host, "/main.js")
        put_settings("a", quarantine_threshold=100)
        app_req(APPS_PORT["a"], host, "/evil.png")
        okq, reason = wait_quarantined("a", evil_id, timeout=60)
        ok_auth, st_auth = wait_status(APPS_PORT["a"], host, "/.aurora-auth", 403, timeout=20)
        ok_web, st_web = wait_status(WEB_A_PORT, host, "/main.js", 403, timeout=20)
        core_file = app_req(APPS_PORT["a"], host, "/main.js").status
        record("15g quarantined by score; /.aurora-auth 403; the file cached in nginx (web-a) is refused too",
               w1.status == 200 and w2.status == 200 and okq and ok_auth and ok_web and core_file == 403,
               f"cached={w1.status},{w2.status} quarantined={okq} reason={reason} auth={st_auth} web={st_web} core={core_file}")

        # 15e は 15g のあと（しきい値を 100 に戻してから）。15 の間は悪い相手を点数だけで隔離しないよう 10000 にしている
        # 15e: 鍵を持つ別の相手（A は見せていない）がアプリの依頼を送る：正しい形は 403 で点数なし、決まりにないパス
        #      （.env・.exe・17 段・513 バイト）は unknown_path、.. は traversal で、隔離される
        probe = attacker_invite("/data/appprobe", "app-probe")
        probe_id = probe["node_id"]
        add_peer("a", probe["code"])
        gid_a = manifest_app(manifests["site-a"], "gpub")["id"]
        base = f"/aurora/v1/games/{gid_a}"
        try:
            r0 = attacker_request(a_keys["wg"], a_keys["ed"], "udp://edge-a:51820", base + "/files/index.html", count=2,
                                  dir_="/data/appprobe")
            r1 = attacker_request(a_keys["wg"], a_keys["ed"], "udp://edge-a:51820", "/aurora/v1/games", count=1,
                                  dir_="/data/appprobe")
            score0 = peer_field("a", probe_id, "score", 0) or 0
            # info（"peer added"）は点数にならない記録なので除く
            ev0 = [e.get("kind") for e in admin_events("a") if e.get("node_id") == probe_id and e.get("kind") != "info"]
            codes = {}
            for label, path in (("dotfile", base + "/files/.env"), ("exe", base + "/files/a.exe"),
                                ("17-segments", base + "/files/" + "a/" * 16 + "x.js"),
                                ("513-bytes", base + "/files/" + "a" * 510 + ".js")):
                rr = attacker_request(a_keys["wg"], a_keys["ed"], "udp://edge-a:51820", path, count=1, dir_="/data/appprobe")
                codes[label] = rr.get("status_codes")
            rr = attacker_request(a_keys["wg"], a_keys["ed"], "udp://edge-a:51820", base + "/files/../../x", count=2,
                                  dir_="/data/appprobe")
            codes["traversal"] = rr.get("status_codes")
            okq, reason = wait_quarantined("a", probe_id, timeout=60)
            kinds = {e.get("kind") for e in admin_events("a") if e.get("node_id") == probe_id}
            record("15e a peer A does not share with: valid app requests 403 without score; .env/.exe/17 segments/513 bytes "
                   "-> unknown_path, ../ -> traversal -> quarantined",
                   r0.get("status_codes") == {"403": 2} and r1.get("status_codes") == {"403": 1} and score0 == 0 and not ev0
                   and okq and {"unknown_path", "traversal"} <= kinds,
                   f"valid={r0.get('status_codes')} list={r1.get('status_codes')} score_after_valid={score0} events={ev0} "
                   f"bad={codes} quarantined={okq} reason={reason} kinds={sorted(kinds)}")
        finally:
            delete_peer("a", probe_id)
    finally:
        put_settings("a", quarantine_threshold=100)
        try:
            summary = last_json(docker_stop_logs(name))
        except Exception as e:  # noqa: BLE001
            summary = {"error": str(e)}
        docker_rm(name)
    hits = summary.get("hits") or {}
    crafted = {p: sum(v for k, v in hits.items() if k.endswith(f"/games/{EVIL_APP_OK}/files/{p}")) for p in EVIL_APP_BAD_FILES}
    record("15h A never followed redirects, every crafted file really came from the peer, and the budget app was asked "
           "exactly 2001 times (+ re-reads of known files)",
           summary.get("redirect_followed") == 0 and all(v >= 1 for v in crafted.values())
           and hits.get("budget-file") == 2001 + budget_reread,
           f"redirect_followed={summary.get('redirect_followed')} crafted_hits={crafted} budget_file={hits.get('budget-file')}")
    return evil_id


def web_a_run(env):
    # web-a のイメージ（公式の入口 → 起動スクリプト）で nginx -T を動かす（設定を出して終わる）
    args = ["run", "--rm", "-T"]
    for k, v in env.items():
        args += ["-e", f"{k}={v}"]
    r = compose(*args, "web-a", "nginx", "-T", check=False, timeout=120)
    return r.returncode, (r.stdout or "") + (r.stderr or "")


def scenario_apps_nginx(a_id, b_id, manifests):
    # 本物の frontend/nginx/aurora-apps.conf と起動スクリプトの nginx（web-a）を core-a（別名 aurora-core）の前に置く
    gpub = manifest_app(manifests["site-b"], "gpub")
    g_host = app_host("g", gpub["id"], b_id)

    # 16a: 起動スクリプト
    main_conf = compose("exec", "-T", "web-a", "cat", "/etc/nginx/aurora.d/main.conf", check=False).stdout
    http_conf = compose("exec", "-T", "web-a", "cat", "/etc/nginx/aurora.d/http.conf", check=False).stdout
    started = "peer games/sites are served on http://{label}.apps.aurora-e2e.test:3102" in service_logs("web-a")
    bad_values = {
        "empty": {"AURORA_APPS_ORIGIN": ""},
        "leading-zero-port": {"AURORA_APPS_ORIGIN": "http://{label}.apps.aurora-e2e.test:03102"},
        "port-65536": {"AURORA_APPS_ORIGIN": "http://{label}.apps.aurora-e2e.test:65536"},
        "ip-suffix": {"AURORA_APPS_ORIGIN": "http://{label}.127.0.0.1:3102"},
        "upper": {"AURORA_APPS_ORIGIN": "http://{label}.apps.AURORA-E2E.test:3102"},
        "quote": {"AURORA_APPS_ORIGIN": 'http://{label}.x";evil.io:3102'},
        "same-as-main": {"AURORA_MAIN_ORIGIN": "http://www.apps.aurora-e2e.test:3102"},
        "static-domain": {"AURORA_STATIC_SITE_DOMAIN": "apps.aurora-e2e.test"},
        # 名前の中の IP を引く公開の DNS（1-2-3-4.<suffix> が攻撃者の IP を指せる）は、上書きの印が無ければ断る
        "nip-io": {"AURORA_APPS_ORIGIN": "http://{label}.127-0-0-1.nip.io:3102"},
        "sslip-io": {"AURORA_APPS_ORIGIN": "http://{label}.172-16-2-109.sslip.io:3001"},
        "dashed-ip-label": {"AURORA_APPS_ORIGIN": "http://{label}.10-0-0-5.wild.example:3102"},
        "nip-io-override-not-true": {"AURORA_APPS_ORIGIN": "http://{label}.127-0-0-1.nip.io:3102",
                                     "AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS": "yes"},
    }
    runs = {}
    for k, env in bad_values.items():
        rc, out = web_a_run(env)
        runs[k] = (rc == 0 and "test is successful" in out and "# configuration file /etc/nginx/aurora.d/" not in out
                   and ("is invalid" in out or "is empty" in out))
    rc, out = web_a_run({})
    good_run = rc == 0 and "# configuration file /etc/nginx/aurora.d/main.conf" in out and "test is successful" in out
    # 上書き（AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true）なら nip.io も通り、警告を出す。frame-src はそのアプリ 1 つだけ
    rc, out = web_a_run({"AURORA_APPS_ORIGIN": "http://{label}.127-0-0-1.nip.io:3102",
                         "AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS": "true"})
    override_run = (rc == 0 and "test is successful" in out and "WARNING: AURORA_APPS_ORIGIN uses a public wildcard-IP DNS" in out
                    and 'set $aurora_frame_src "http://${aurora_app_page_label}.127-0-0-1.nip.io:3102";' in out)
    exact_line = 'set $aurora_frame_src "http://${aurora_app_page_label}.apps.aurora-e2e.test:3102";'
    record("16a startup script: valid AURORA_APPS_ORIGIN writes main.conf (frame-src = the one app's origin, no wildcard) and "
           "http.conf; invalid values and public wildcard-IP DNS (nip.io, sslip.io, 1-2-3-4 labels) write nothing and nginx -t "
           "still passes; AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true allows nip.io with a warning",
           started and exact_line in main_conf and "*." not in main_conf and "if ($aurora_app_page_label)" in main_conf
           and "apps\\.aurora-e2e\\.test" in http_conf and good_run and override_run and all(runs.values()),
           f"started={started} main={main_conf.strip()[-120:]!r} http_has_suffix={'aurora-e2e' in http_conf} "
           f"good={good_run} override={override_run} bad={runs}")

    # 16b: 正しい Host で 200、ヘッダーは表のとおりで CSP が 2 つ、gzip はそのまま。Cookie などを付けても B には届かない
    rs = {}
    for p in ("/index.html", "/Build/game.wasm.gz", "/TemplateData/logo.png"):
        rs[p] = app_req(WEB_A_PORT, g_host, p, headers=(("Cookie", "atm_refresh=secret"),
                                                       ("Authorization", "Bearer admin-token"),
                                                       ("Referer", "http://127.0.0.1:3102/")))
    probs = {p: apps_header_problems(r, via_nginx=True) for p, r in rs.items()}
    same = {p: r.status == 200 and hashlib.sha256(r.body).hexdigest() == gpub["files"][p[1:]]["sha256"] for p, r in rs.items()}
    creds = [o for o in app_file_requests("site-b", gpub["id"]) if o.get("cookie") or o.get("auth") or o.get("accept_encoding")]
    # Service Worker の登録・更新の依頼（Service-Worker: script）は nginx も core（:8082）も 403 で、B に届かない
    sw_before = len(app_file_requests("site-b", gpub["id"]))
    sw = {"nginx /sw.js": app_req(WEB_A_PORT, g_host, "/sw.js", headers=(("Service-Worker", "script"),)),
          "nginx /main.js": app_req(WEB_A_PORT, g_host, "/main.js", headers=(("Service-Worker", "script"),)),
          "core /main.js": app_req(APPS_PORT["a"], g_host, "/main.js", headers=(("Service-Worker", "script"),))}
    sw_ok = (all(r.status == 403 for r in sw.values()) and b"service_worker_refused" in sw["core /main.js"].body
             and len(app_file_requests("site-b", gpub["id"])) == sw_before)
    record("16b' Service-Worker: script requests are refused (403) by nginx and by core, never forwarded to B",
           sw_ok, f"{ {k: r.status for k, r in sw.items()} } b_requests {sw_before}->{len(app_file_requests('site-b', gpub['id']))}")
    record("16b through nginx: 200 with both CSPs (static + core's frame-ancestors), nosniff, no Set-Cookie; gzip passed as is",
           all(same.values()) and not any(probs.values()) and rs["/Build/game.wasm.gz"].h("Content-Encoding") == "gzip"
           and rs["/Build/game.wasm.gz"].h("Content-Type") == "application/wasm" and not creds,
           f"same={same} problems={probs} creds_at_b={len(creds)}")

    # 16c: 正規でないパスは 404（%2e%2e は nginx の 400）で core にも B にも届かない、POST は 403、
    #      クエリだけ違う依頼は同じキャッシュ
    before = len(app_file_requests("site-b", gpub["id"]))
    weird = {}
    for p in ("/%2e%2e/index.html", "/%2E%2E/index.html", "//index.html", "/./index.html", "/a/../index.html", "/x/..",
              "/a%20b.html", "/~x.html", "/.env", "/index.html%00.js", "/%69ndex.html", "/" + "a/" * 16 + "x.js"):
        weird[p] = app_req(WEB_A_PORT, g_host, p).status
    post = app_req(WEB_A_PORT, g_host, "/index.html", method="POST", headers=(("Content-Length", "0"),)).status
    after_weird = len(app_file_requests("site-b", gpub["id"]))
    n0 = len(app_file_requests("site-b", gpub["id"], "/main.js"))
    q1 = app_req(WEB_A_PORT, g_host, "/main.js?v=1")
    n1 = len(app_file_requests("site-b", gpub["id"], "/main.js"))
    q2 = app_req(WEB_A_PORT, g_host, "/main.js?v=2")
    q3 = app_req(WEB_A_PORT, g_host, "/main.js")
    n2 = len(app_file_requests("site-b", gpub["id"], "/main.js"))
    record("16c non-canonical paths -> 404/400 (never forwarded), POST -> 403, query variants share one cache entry",
           all(s in (400, 404) for s in weird.values()) and weird["//index.html"] == 404 and post == 403
           and after_weird == before and q1.status == q2.status == q3.status == 200 and n1 == n0 + 1 and n2 == n1,
           f"weird={weird} post={post} b_requests {before}->{after_weird} main.js at B {n0}->{n1}->{n2}")

    # 16d: 配信先のドメインの残り（ドメインそのもの・ラベルの形でない名前・この鯖の利用者のゲームの形）は 404。
    #      画面（default_server）の frame-src の値。Range は 206
    names = {
        "domain": APPS_SUFFIX + APPS_PORT_SUFFIX,
        "other": "foo." + APPS_SUFFIX + APPS_PORT_SUFFIX,
        "local-game-shape": f"{gpub['id']}.{APPS_SUFFIX}{APPS_PORT_SUFFIX}",
        "bad-label": f"x-{gpub['id']}-{b_id}.{APPS_SUFFIX}{APPS_PORT_SUFFIX}",
    }
    name_st = {k: app_req(WEB_A_PORT, h, "/index.html").status for k, h in names.items()}
    main = app_req(WEB_A_PORT, "127.0.0.1:3102", "/")
    rng = app_req(WEB_A_PORT, g_host, "/Build/game.data", headers=(("Range", "bytes=0-9"),))
    size = gpub["files"]["Build/game.data"]["size"]
    record("16d rest of the apps domain -> 404; Range -> 206",
           all(s == 404 for s in name_st.values()) and main.status == 200
           and rng.status == 206 and len(rng.body) == 10 and rng.h("Content-Range") == f"bytes 0-9/{size}",
           f"names={name_st} main={main.status} range={rng.status}:{len(rng.body)}:{rng.h('Content-Range')}")
    scenario_main_frame_src(b_id, gpub["id"], main)

    # 16e: キャッシュに入ったファイルも、A が「アプリを見る」を切る・B が「アプリを見せる」を切る（心拍のあと）と 403
    c1 = app_req(WEB_A_PORT, g_host, "/style.css").status
    c2 = app_req(WEB_A_PORT, g_host, "/style.css").status
    t0 = time.time()
    patch_peer("a", b_id, allow_apps_view=False)
    ok_v, st_v = wait_status(WEB_A_PORT, g_host, "/style.css", 403, timeout=20)
    t_view = time.time() - t0
    patch_peer("a", b_id, allow_apps_view=True)
    ok_v2, _ = wait_status(WEB_A_PORT, g_host, "/style.css", 200, timeout=20)
    t0 = time.time()
    patch_peer("b", a_id, allow_apps_share=False)
    ok_s, st_s = wait_status(WEB_A_PORT, g_host, "/style.css", 403, timeout=45)
    t_share = time.time() - t0
    patch_peer("b", a_id, allow_apps_share=True)
    ok_s2, _ = wait_status(WEB_A_PORT, g_host, "/style.css", 200, timeout=45)
    record("16e a cached file is refused within seconds when A stops viewing B, and after B stops sharing (next heartbeat)",
           c1 == 200 and c2 == 200 and ok_v and ok_v2 and ok_s and ok_s2,
           f"cached={c1},{c2} view_off={st_v} in {t_view:.1f}s back={ok_v2} share_off={st_s} in {t_share:.1f}s back={ok_s2}")


def main_frame_src_cases(b_id, gid):
    # 画面のパス → 期待する frame-src（None はふつうのページの *.<host> だけ）
    exact_g = f"http://g-{gid}-{b_id}.{APPS_SUFFIX}{APPS_PORT_SUFFIX}"
    exact_s = f"http://s-{gid}-{b_id}.{APPS_SUFFIX}{APPS_PORT_SUFFIX}"
    return {
        f"/aurora/{b_id}/games/{gid}": exact_g,
        f"/aurora/{b_id}/games/{gid}/": exact_g,
        f"/aurora/{b_id}/games/{gid}?n=1": exact_g,
        f"/aurora/{b_id}/sites/{gid}": exact_s,
        # 形の違うものはアプリのページではない（画面も枠を出さない）
        f"/aurora/{b_id}/games/{gid}/x": None,
        f"/Aurora/{b_id}/games/{gid}": None,
        f"/aurora/{b_id.upper()}/games/{gid}": None,
        f"/aurora/%{ord(b_id[0]):02x}{b_id[1:]}/games/{gid}": None,
        f"/aurora/{b_id}/videos/{gid}": None,
        f"/aurora/{b_id}/gamesx/{gid}": None,
        "/aurora": None,
        "/": None,
    }


def scenario_main_frame_src(b_id, gid, main):
    # Docs/AuroraLink.md 4.13.9：画面の CSP の frame-src。アプリのページはそのアプリのオリジン 1 つだけ、ほかは利用者の
    # ゲーム・静的サイト（*.<host>）だけ。どちらにもアプリのドメインのワイルドカード・'self' は無い（枠の中のアプリが
    # 1-2-3-4.<ドメイン> のような名前・この鯖の画面へ自分の枠を移せないように）
    default = "http://*.127.0.0.1 http://*.127.0.0.1:3001"
    got, bad = {}, {}
    for path, want in main_frame_src_cases(b_id, gid).items():
        r = app_req(WEB_A_PORT, "127.0.0.1:3102", path)
        got[path] = r.h("X-E2E-Frame-Src")
        if r.status != 200 or got[path] != (want or default):
            bad[path] = got[path]
    # 本番の frontend/nginx.conf の server 2 も同じ 4 行を持ち、frame-ancestors 'none'・X-Frame-Options DENY で、
    # 'self' やアプリのドメインのワイルドカードを frame-src に足さない
    here = os.path.dirname(os.path.abspath(__file__))
    with open(os.path.join(here, "..", "..", "..", "..", "frontend", "nginx.conf"), encoding="utf-8") as f:
        prod = f.read()
    with open(os.path.join(here, "web", "nginx.conf"), encoding="utf-8") as f:
        web = f.read()
    shared = ['set $aurora_frame_src "http://*.$host http://*.$host:3001";', "if ($aurora_app_page_label) {",
              "set $aurora_frame_src \"'none'\";", "include /etc/nginx/aurora.d/main*.conf;"]
    mirror = all(ln in prod and ln in web for ln in shared)
    prod_csp = ("frame-src $aurora_frame_src; frame-ancestors 'none';" in prod and 'X-Frame-Options "DENY"' in prod
                and "$aurora_apps_frame" not in prod and "frame-src 'self'" not in prod
                and "frame-ancestors 'self'" not in prod and 'X-Frame-Options "SAMEORIGIN"' not in prod)
    record("16d' main site's frame-src: an app page allows only that one app origin; other pages only *.<host>; no wildcard "
           "of the apps domain, no 'self'; production nginx.conf has the same lines, frame-ancestors 'none' and XFO DENY",
           main.status == 200 and not bad and mirror and prod_csp,
           f"bad={bad} sample={got.get(f'/aurora/{b_id}/games/{gid}')} mirror={mirror} prod_csp={prod_csp}")
    # AURORA_APPS_ORIGIN が無い（main.conf が無い）nginx では、アプリのページの frame-src は 'none'
    path = f"/aurora/{b_id}/games/{gid}"
    r = compose("run", "--rm", "-T", "--no-deps", "--entrypoint", "sh", "web-a", "-c",
                "mkdir -p /etc/nginx/aurora.d && nginx && sleep 1 && "
                f"wget -S -O /dev/null --header 'Host: 127.0.0.1:3102' 'http://127.0.0.1{path}' 2>&1; "
                "wget -S -O /dev/null --header 'Host: 127.0.0.1:3102' 'http://127.0.0.1/' 2>&1; true",
                check=False, timeout=120)
    out = (r.stdout or "") + (r.stderr or "")
    none_ok = "X-E2E-Frame-Src: 'none'" in out and f"X-E2E-Frame-Src: {default}" in out
    record("16d'' without AURORA_APPS_ORIGIN the app page's frame-src is 'none' (other pages unchanged)",
           none_ok, out.strip()[-300:])


# ---------------------------------------------------------------- scenario 17: auto public mode (4.14)

# compose の AURORA_PUBLIC_EXCHANGE・AURORA_HEARTBEAT（秒）。待ち時間はここから決める
PUB_EXCHANGE = 10.0
HEARTBEAT = 10.0
# 紹介でつながるまで：hello・心拍で remote_public を知る（心拍 1〜2 回）→ B が D・E のカードを覚える（紹介 1 回）→
# D・E が B から相手のカードを受け取って足す（紹介 1〜2 回。両方が足すまでハンドシェイクが通らない）→ 心拍でオンライン
PEX_TIMEOUT = 5 + 3 * HEARTBEAT + 5 * PUB_EXCHANGE + 60
# 相手が WireGuard から外したとき、こちらの「オンライン」が消えるまで（edge の onlineHeartbeat 90 秒）
OFFLINE_TIMEOUT = 90 + 3 * HEARTBEAT + 30
# E の edge の鍵（名前付きボリューム）。B にブロックされた E の名で、攻撃者から扉を叩くときに読み取り専用で付ける
E_KEYS_VOLUME = f"{PROJECT}_edge-e-data:/ekeys:ro"


def public_join(node, endpoint):
    # 扉の依頼は相手側で 10 秒まで（tcpbind の doorClientTimeout）
    return http_json(node, "/api/aurora/admin/public/join", "POST", ADMIN, {"endpoint": endpoint}, timeout=40)


def public_info(node):
    return admin_status(node).get("public") or {}


def blocked_ids(node):
    return {x.get("node_id") for x in public_info(node).get("blocked") or []}


def attacker_door(endpoint, dir_=None, name="door-probe", garbage=0, raw=False, volumes=()):
    args = ["door", "--endpoint", endpoint, "--timeout", "15s"]
    if dir_:
        args += ["--dir", dir_, "--name", name]
    if garbage:
        args += ["--garbage", str(garbage)]
    if raw:
        args.append("--raw")
    run = ["run", "--rm", "-T"]
    for v in volumes:
        run += ["-v", v]
    r = compose(*run, "attacker", *args, timeout=90)
    return last_json(r.stdout)


def counter_delta(before, after, *keys):
    return {k: after.get(k, 0) - before.get(k, 0) for k in keys}


def pub_view(node, peer_id):
    p = peer_by_id(admin_status(node), peer_id) or {}
    return {k: p.get(k) for k in ("online", "origin", "introduced_by", "remote_public", "endpoints", "quarantined")}


def scenario_public_mode(manifests):
    # B・D・E を公開モードにし、E（だれとも招待を交わさない）が B にアドレスで繋ぐ → B の紹介で D と E がつながり、
    # E の利用者が D の公開動画を見られる。公開モード OFF の A の扉は 0 バイトで切る。ごみのカードは AURN invalid。
    # 自動の相手 2 つの知らせでは隔離しない。B を OFF にすると自動の相手を WireGuard から外し扉も閉じる（ON で戻る）。
    # B が E を消すとブロックの一覧に入り、E の扉は refused。最後に公開モードを全部 OFF に戻す（場面 10 に響かせない）
    a_id, b_id, d_id, e_id = (node_id_of(n) for n in "abde")
    stamp = int(time.time())
    names, x_ids = [], []
    e_settings0 = admin_status("e").get("settings") or {}
    try:
        # 17a: 管理者の設定で公開モードにする。A は OFF のまま
        sts = {n: put_settings(n, public_mode=True)[0] for n in "bde"}

        def enabled():
            info = {n: public_info(n) for n in "bde"}
            ok = all(i.get("enabled") is True and i.get("max_peers") == 32 for i in info.values())
            return ok, {n: (i.get("enabled"), i.get("max_peers")) for n, i in info.items()}
        ok, det = wait_for(enabled, timeout=30, interval=2)
        a_off = not public_info("a").get("enabled")
        if not record("17a B, D, E public_mode on via PUT /api/aurora/admin/settings (status public.enabled, max_peers 32); "
                      "A stays off", ok and a_off and all(s == 200 for s in sts.values()),
                      f"put={sts} public={det} a_enabled={public_info('a').get('enabled')}"):
            dump_logs(["edge-b", "edge-d", "edge-e"])
            return

        # 17b: E が B にアドレスで繋ぐ（扉に E のカードを送り、B のカードを受け取る）
        tb0 = tcp_counters("b")
        st, js, raw = public_join("e", "tcp://edge-b:7443")
        if not record("17b E joins B by address (POST /api/aurora/admin/public/join tcp://edge-b:7443) -> 200, origin public",
                      st == 200 and bool(js) and js.get("node_id") == b_id and js.get("origin") == "public"
                      and not js.get("introduced_by"), f"status={st} body={raw[:300]!r}"):
            dump_logs(["edge-e", "edge-b"])
            return

        # 17c: 両方が自動の相手（紹介元なし）としてオンライン。B は E のカードのホスト名の接続先を落とす（送信元の IP と
        # 同じ IP だけを残す）ので E を待ち、E は B の接続先（つないだもの）を先頭に持つ。B の扉の数が動く
        def eb_online():
            pe, pb = pub_view("e", b_id), pub_view("b", e_id)
            ok = all(p.get("online") and p.get("origin") == "public" and not p.get("introduced_by") and p.get("remote_public")
                     for p in (pe, pb))
            return ok, {"e_sees_b": pe, "b_sees_e": pb}
        ok, det = wait_for(eb_online, timeout=90, interval=3)
        tb1 = tcp_counters("b")
        dd = counter_delta(tb0, tb1, "door_requests", "door_accepted", "door_refused")
        d0 = det if isinstance(det, dict) else {}
        ep_ok = ((d0.get("b_sees_e") or {}).get("endpoints") or []) == [] and \
            ((d0.get("e_sees_b") or {}).get("endpoints") or [""])[0] == "tcp://edge-b:7443"
        if not record("17c E and B online as auto peers of each other (origin public, introduced_by empty, remote_public); "
                      "B keeps no hostname endpoint for E; B's tcp.door_requests/door_accepted +1",
                      ok and ep_ok and dd["door_requests"] >= 1 and dd["door_accepted"] >= 1, f"{det} door+={dd}"):
            dump_logs(["edge-e", "edge-b"])
            return

        # 17d: D と B がつながっている（全部を通すときは場面 9 の招待。17 だけのときは D も B にアドレスで繋ぐ）
        d_had = peer_by_id(admin_status("d"), b_id)
        d_via = f"already registered ({(d_had or {}).get('origin')})"
        if d_had is None:
            d_via = "public/join"
            st, js, raw = public_join("d", "tcp://edge-b:7443")
            if st != 200:
                record("17d D connected to B", False, f"D join B: status={st} body={raw[:200]!r}")
                return
        ok, _ = wait_for(lambda: (bool(pub_view("d", b_id).get("online") and pub_view("b", d_id).get("online")
                                       and pub_view("b", d_id).get("remote_public")), None), timeout=90, interval=3)
        record("17d D connected to B and B knows D is public", ok,
               f"via={d_via} d_sees_b={pub_view('d', b_id)} b_sees_d={pub_view('b', d_id)}")

        # 17e: 紹介（PEX）：D と E は B から相手のカードを受け取り、自動の相手（introduced_by は B）として足してつながる
        def pex():
            pe, pd = pub_view("e", d_id), pub_view("d", e_id)
            ok = all(p.get("online") and p.get("origin") == "public" and p.get("introduced_by") == b_id for p in (pe, pd))
            return ok, {"e_sees_d": pe, "d_sees_e": pd}
        ok, det = wait_for(pex, timeout=PEX_TIMEOUT, interval=3)
        record("17e PEX: D and E learn each other via B (origin public, introduced_by B) and come online", ok,
               f"{det} b.public.last_exchange={public_info('b').get('last_exchange')}")
        if not ok:
            dump_logs(["edge-b", "edge-d", "edge-e"])

        # 17f: E の利用者が D の公開動画を見られる（一覧は公開のものだけ・再生リスト）
        man = manifests.get("site-d") or {}
        want = {v["id"] for v in man.get("videos") or [] if v.get("expect_public")}

        def listed():
            st, js, _ = http_json("e", f"/api/aurora/peers/{d_id}/videos")
            got = {v.get("id") for v in (js or {}).get("videos", [])}
            return st == 200 and got == want, (st, sorted(got))
        ok, det = wait_for(listed, timeout=60, interval=3)
        pl = None
        if ok and want:
            pl, _, body = http_req("e", f"/api/aurora/peers/{d_id}/videos/{sorted(want)[0]}/hls/playlist.m3u8")
            ok = pl == 200 and body.startswith(b"#EXTM3U")
        record("17f E's users list D's public videos (only the public ones) and play them", ok and bool(want),
               f"got={det} want={sorted(want)} playlist={pl}")

        # 17g: 公開モード OFF の A の扉：正しいカードでも何も返さずに切る（0 バイト。bad_frames で、door_requests は増えない）
        ta0 = tcp_counters("a")
        r_raw = attacker_door("tcp://edge-a:7443", dir_=f"/data/door-{stamp}", raw=True)
        r_dr = attacker_door("tcp://edge-a:7443", dir_=f"/data/door-{stamp}")
        ta1 = tcp_counters("a")
        da = counter_delta(ta0, ta1, "bad_frames", "door_requests")
        record("17g A (public mode off): door request with a valid card is closed silently (0 bytes, bad_frames)",
               r_raw.get("bytes_received") == 0 and r_raw.get("closed_by_peer") is True and not r_raw.get("replied")
               and r_dr.get("error_kind") == "closed" and not r_dr.get("replied")
               and da["bad_frames"] >= 2 and da["door_requests"] == 0,
               f"raw={r_raw} door_request={r_dr.get('error_kind')}:{r_dr.get('error')} tcp+={da}")

        # 17h: ごみのカード → AURN invalid（B の door_refused が増える）
        tb0 = tcp_counters("b")
        r = attacker_door("tcp://edge-b:7443", garbage=200)
        tb1 = tcp_counters("b")
        dd = counter_delta(tb0, tb1, "door_requests", "door_refused", "door_accepted")
        record("17h garbage card to B's door -> AURN invalid (tcp.door_requests/door_refused +1)",
               r.get("reply_prefix") == "AURN" and r.get("reason") == "invalid"
               and dd["door_requests"] >= 1 and dd["door_refused"] >= 1 and dd["door_accepted"] == 0,
               f"reply={r.get('reply_prefix')} reason={r.get('reason')} err={r.get('error_kind')} tcp+={dd}")

        # 17i: 自動の相手 2 つ（攻撃者の鍵。扉で E に入り、serve で E とつながる）が、心拍の reports で「D を隔離した」と
        # 知らせ続けても、E（方針 auto・しきい値 2）は D を隔離しない（知らせは記録するが票に数えない。4.14.8）
        e_keys = decode_invite(admin_invite("e"))
        put_settings("e", alert_policy="auto", alert_threshold=2)
        door_ok = {}
        for i in (1, 2):
            dir_ = f"/data/pubrep-{stamp}-{i}"
            r = attacker_door("tcp://edge-e:7443", dir_=dir_, name=f"pub-reporter-{i}")
            door_ok[i] = (r.get("reply_prefix"), r.get("card_node_id") == e_id)
            if r.get("node_id"):
                x_ids.append(r["node_id"])
            names.append(compose_run_detached(
                f"{PROJECT}-pubrep-{i}", "serve", "--dir", dir_, "--name", f"pub-reporter-{i}",
                "--peer-wg", e_keys["wg"], "--peer-ed", e_keys["ed"], "--endpoint", "tcp://edge-e:7443",
                "--udp-port", "0", "--heartbeat", "5s", "--duration", "10m", "--report", d_id))
        on = {x: wait_online("e", x, timeout=90)[0] for x in x_ids}
        origins = {x: pub_view("e", x).get("origin") for x in x_ids}

        def reported():
            p = peer_by_id(admin_status("e"), d_id) or {}
            by = {r.get("by") for r in p.get("reports") or []}
            ev = [e.get("detail") or "" for e in admin_events("e")
                  if e.get("kind") == "peer_report" and e.get("node_id") == d_id]
            seen = {x for x in x_ids if x in by or any(x in d for d in ev)}
            return len(x_ids) == 2 and seen == set(x_ids), {"reports_by": sorted(by), "peer_report_events": len(ev)}
        ok_rep, det = wait_for(reported, timeout=60, interval=3)
        time.sleep(15)  # さらに心拍 3 回分
        pd = peer_by_id(admin_status("e"), d_id) or {}
        record("17i two auto peers reporting D are recorded but not counted: E (policy auto, threshold 2) keeps D",
               all(p == "AURA" and c for p, c in door_ok.values()) and all(on.values())
               and all(o == "public" for o in origins.values()) and ok_rep
               and not pd.get("quarantined") and bool(pd.get("online")),
               f"door={door_ok} online={on} origins={origins} {det} d_quarantined={pd.get('quarantined')} "
               f"reason={pd.get('quarantine_reason')} d_online={pd.get('online')}")
        docker_rm(*names)
        names = []
        for x in x_ids:
            delete_peer("e", x)
        put_settings("e", alert_policy=e_settings0.get("alert_policy", "auto"),
                     alert_threshold=e_settings0.get("alert_threshold", 2))

        # 17j: B の公開モードを OFF → 自動の相手（E）を WireGuard から外す（消さない）。扉は何も返さずに切る。
        # 招待の相手（全部を通すときの D）はそのまま
        b_sees_d_origin = pub_view("b", d_id).get("origin")
        put_settings("b", public_mode=False)

        def b_off():
            pb, pe = pub_view("b", e_id), pub_view("e", b_id)
            ok = (public_info("b").get("enabled") is False and pb.get("origin") == "public"
                  and not pb.get("online") and not pe.get("online"))
            return ok, {"b_sees_e": pb, "e_sees_b": pe}
        ok, det = wait_for(b_off, timeout=OFFLINE_TIMEOUT, interval=3)
        tb0 = tcp_counters("b")
        r = attacker_door("tcp://edge-b:7443", dir_=f"/data/door-{stamp}", raw=True)
        tb1 = tcp_counters("b")
        dd = counter_delta(tb0, tb1, "bad_frames", "door_requests")
        d_ok = b_sees_d_origin != "invite" or bool(pub_view("b", d_id).get("online"))
        record("17j B public mode off: auto peer E taken off WireGuard (kept, offline on both sides), door closed "
               "silently (0 bytes), invite peers unaffected",
               ok and r.get("bytes_received") == 0 and r.get("closed_by_peer") is True
               and dd["bad_frames"] >= 1 and dd["door_requests"] == 0 and d_ok,
               f"{det} door={r.get('bytes_received')}B/{r.get('error_kind')} tcp+={dd} "
               f"b_sees_d=({b_sees_d_origin}, online={pub_view('b', d_id).get('online')})")

        # 17k: ON に戻すと E がまた載る
        put_settings("b", public_mode=True)
        ok, det = wait_for(eb_online, timeout=120, interval=3)
        record("17k B public mode on again -> auto peer E is back online", ok, str(det))

        # 17l: B が E を消す → ブロックの一覧に入る
        st = delete_peer("b", e_id)
        bl = blocked_ids("b")
        record("17l B deletes auto peer E -> E listed in B's public.blocked",
               st in (200, 204) and e_id in bl and peer_by_id(admin_status("b"), e_id) is None,
               f"delete={st} blocked={sorted(bl)}")

        # 17m: E がもう一度アドレスで繋いでも、E の鍵で扉を叩いても refused（E はまだ B を持っている）
        tb0 = tcp_counters("b")
        st, js, raw = public_join("e", "tcp://edge-b:7443")
        r = attacker_door("tcp://edge-b:7443", dir_="/ekeys", name="Node E", volumes=(E_KEYS_VOLUME,))
        tb1 = tcp_counters("b")
        dd = counter_delta(tb0, tb1, "door_requests", "door_refused", "door_accepted")
        record("17m blocked E: E's join -> 409 'peer refused: refused'; a door request with E's card -> AURN refused",
               st == 409 and b"peer refused: refused" in raw and r.get("node_id") == e_id
               and r.get("reply_prefix") == "AURN" and r.get("reason") == "refused"
               and dd["door_refused"] >= 2 and dd["door_accepted"] == 0 and peer_by_id(admin_status("b"), e_id) is None,
               f"join={st} {raw[:120]!r} door={r.get('reply_prefix')}{r.get('reason') or ''} "
               f"node_is_e={r.get('node_id') == e_id} tcp+={dd}")

        # 17n: ブロックを解く（DELETE /api/aurora/admin/public/blocked/{node}）→ 一覧から消え、E はまた繋げる
        st_un, _, _ = http_req("b", f"/api/aurora/admin/public/blocked/{e_id}", "DELETE", ADMIN)
        st_un2, _, _ = http_req("b", f"/api/aurora/admin/public/blocked/{e_id}", "DELETE", ADMIN)
        st_j, js, raw = public_join("e", "tcp://edge-b:7443")
        record("17n B unblocks E (204, then 404) -> E can join B again (200)",
               st_un == 204 and st_un2 == 404 and e_id not in blocked_ids("b") and st_j == 200,
               f"unblock={st_un}/{st_un2} join={st_j} {raw[:120]!r}")
    finally:
        # 後片付け（途中で終わっても必ず）。公開モードを全部 OFF に戻す（自動の相手は WireGuard から外れる。
        # 場面 10 はコンテナだけを見る）。自動の相手と ブロックの一覧は state.json に残る（OFF のあいだは使わない）
        docker_rm(*names)
        try:
            e_peers = {p.get("node_id") for p in admin_status("e").get("peers") or []}
            for x in x_ids:
                if x in e_peers:
                    delete_peer("e", x)
        except Exception as e:  # noqa: BLE001
            log(f"17 cleanup: could not remove the reporter peers from E: {e}")
        put_settings("e", alert_policy=e_settings0.get("alert_policy", "auto"),
                     alert_threshold=e_settings0.get("alert_threshold", 2))
        sts = {n: put_settings(n, public_mode=False)[0] for n in "bde"}
        off = {n: public_info(n).get("enabled") for n in "abde"}
        record("17o cleanup: public mode off again on B, D, E", not any(off.values())
               and all(s == 200 for s in sts.values()), f"put={sts} enabled={off}")


# ---------------------------------------------------------------- scenario 18: teams (4.15)

# 相手の鯖の応答に出てはいけない項目（team-service が返す・偽の Atomosidea が混ぜるもの）
TEAM_LEAK_KEYS = ("created_by", "author_id", "team_id", "auto_approve", "allow_member_invite", "is_public",
                  "contact_email", "author_email", "email", "user_id", "role", "members")
EMAIL_RE_CHARS = "@"


def manifest_team(man, slot):
    for t in man.get("teams") or []:
        if t["slot"] == slot:
            return t
    raise RuntimeError(f"team slot {slot} not in manifest {man.get('name')}")


def json_keys(v, out=None):
    # JSON の値の中の全部のキー（入れ子も）
    out = set() if out is None else out
    if isinstance(v, dict):
        for k, x in v.items():
            out.add(k)
            json_keys(x, out)
    elif isinstance(v, list):
        for x in v:
            json_keys(x, out)
    return out


def team_leaks(raw, js, man, allow_ids=()):
    # 応答（生のバイトと読んだ JSON）に、出してはいけない項目・値が無いか。allow_ids は出してよい UUID（投稿の ID）
    probs = []
    keys = json_keys(js) if js is not None else set()
    bad_keys = sorted(keys & set(TEAM_LEAK_KEYS))
    if bad_keys:
        probs.append(f"keys={bad_keys}")
    text = raw.decode("utf-8", "replace") if isinstance(raw, (bytes, bytearray)) else str(raw)
    secrets = set()
    for t in man.get("teams") or []:
        secrets.update((t["id"], t["created_by"], t["email"]))
        for p in t.get("posts") or []:
            secrets.add(p["author_id"])
        if not t["is_public"]:
            # 非公開チームは何も出ない（トークン・名前・投稿の題・本文・ID）
            secrets.update((t["token"], t["name"]))
            for p in t.get("posts") or []:
                secrets.update((p["id"], p["title"], p["body"]))
    found = sorted(s for s in secrets - set(allow_ids) if s and s in text)
    if found:
        probs.append(f"values={[f[:40] for f in found]}")
    if EMAIL_RE_CHARS in text:
        probs.append("email-like '@'")
    return probs


def same_time(a, b):
    # RFC3339 の時刻が同じか（Z と +00:00・小数秒の違いは気にしない）
    try:
        pa = datetime.datetime.fromisoformat(str(a).replace("Z", "+00:00"))
        pb = datetime.datetime.fromisoformat(str(b).replace("Z", "+00:00"))
        return pa == pb
    except ValueError:
        return False


def team_site_requests(service, token=None):
    # 偽の Atomosidea に届いたチームの依頼（/api/teams...）
    out = []
    for o in site_log_requests(service):
        p = o.get("path") or ""
        if not p.startswith("/api/teams"):
            continue
        if token is not None and not p.startswith(f"/api/teams/{token}"):
            continue
        out.append(o)
    return out


def wait_remote_teams(node, peer_id, want, timeout=60):
    return wait_for(lambda: (bool(peer_field(node, peer_id, "remote_teams")) == want, peer_field(node, peer_id, "remote_teams")),
                    timeout=timeout, interval=2)


def peer_events_about(node, peer_id, kinds=None):
    return [e for e in admin_events(node) if e.get("node_id") == peer_id and (kinds is None or e.get("kind") in kinds)]


def ensure_pair_ab():
    # 場面 3 を飛ばして 18 だけを動かしたとき（--only 1,18 など）は、ここで A と B をつなぐ
    a_id, b_id = node_id_of("a"), node_id_of("b")
    if peer_by_id(admin_status("a"), b_id) is None or peer_by_id(admin_status("b"), a_id) is None:
        log("18: A and B are not paired yet; pairing them now")
        if peer_by_id(admin_status("a"), b_id) is None:
            add_peer("a", admin_invite("b"))
        if peer_by_id(admin_status("b"), a_id) is None:
            add_peer("b", admin_invite("a"))
    return a_id, b_id


def team_view(t, b_id):
    # 相手の鯖の利用者に見えてよい形（4.15.1 の「出す」項目 ＋ node_id）
    return {"token": t["token"], "name": t["name"], "description": t["description"], "member_count": t["member_count"],
            "node_id": b_id}


def team_matches(got, t, b_id):
    want = team_view(t, b_id)
    return all(got.get(k) == v for k, v in want.items()) and same_time(got.get("created_at"), t["created_at"])


def scenario_teams(manifests):
    # B の公開チーム（team-service の is_public）とその投稿を、A の利用者が読む（4.15）。
    # 既定はどれも OFF。見せる側（B の teams_share_enabled・allow_teams_share）と見る側（A の teams_view_enabled・
    # allow_teams_view）の 4 つと、B が心拍で知らせる teams がそろったときだけ出る。非公開チームは出ず、トークンを知っていても 404。
    # 応答には UUID・作った人や投稿者の利用者 ID・加入の設定・メールが出ない。最後にスイッチを全部 OFF に戻す
    man = manifests["site-b"]
    try:
        tpub, tpub2, tpriv = (manifest_team(man, s) for s in ("tpub", "tpub2", "tpriv"))
    except RuntimeError as e:
        record("18 fakesite has teams", False, str(e))
        return False
    a_id, b_id = ensure_pair_ab()
    ok, _ = wait_online("a", b_id, timeout=120)
    if not ok:
        record("18 B is online at A before the teams check", False)
        return False
    post_ids = [p["id"] for p in tpub["posts"]]
    try:
        # 18a: 既定はどれも OFF。A が見るだけ ON にしても、B が見せなければ何も出ず、B には何も届かない
        sa = public_status("a")
        adm_a, adm_b = admin_status("a"), admin_status("b")
        pa = peer_by_id(adm_a, b_id) or {}
        pb = peer_by_id(adm_b, a_id) or {}
        defaults_off = ((sa.get("teams") or {}).get("enabled") is False
                        and not pa.get("allow_teams_view") and not pa.get("allow_teams_share") and not pa.get("remote_teams")
                        and not pb.get("allow_teams_view") and not pb.get("allow_teams_share") and not pb.get("remote_teams")
                        and (adm_a.get("settings") or {}).get("teams_view_enabled") is False
                        and (adm_a.get("settings") or {}).get("teams_share_enabled") is False
                        and (adm_b.get("settings") or {}).get("teams_view_enabled") is False
                        and (adm_b.get("settings") or {}).get("teams_share_enabled") is False)
        st_list, js_list, _ = http_json("a", "/api/aurora/teams")
        st_peer, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams")
        st_det, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")
        st_posts, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}/posts")
        put_settings("a", teams_view_enabled=True)
        patch_peer("a", b_id, allow_teams_view=True)
        time.sleep(HEARTBEAT + 3)  # 心拍（10 秒）と core の状態の覚え（3 秒）を過ぎても
        pa = peer_by_id(admin_status("a"), b_id) or {}
        sa1 = public_status("a")
        st_list1, js_list1, _ = http_json("a", "/api/aurora/teams")
        st_peer1, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams")
        st_det1, _, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")
        site_reqs = team_site_requests("site-b")
        b_events = peer_events_about("b", a_id, ("unknown_path", "traversal", "bad_request"))
        record("18a teams are off by default on both sides; A viewing alone shows nothing and nothing reaches B "
               "(A sends no /aurora/v1/teams to a peer that does not share teams)",
               defaults_off and st_list == 200 and (js_list or {}).get("teams") == [] and (js_list or {}).get("errors") == []
               and st_peer == 404 and st_det == 404 and st_posts == 404
               and pa.get("allow_teams_view") is True and not pa.get("remote_teams")
               and (sa1.get("teams") or {}).get("enabled") is True and (sa1.get("teams") or {}).get("peers_online") == 0
               and st_list1 == 200 and (js_list1 or {}).get("teams") == [] and (js_list1 or {}).get("errors") == []
               and st_peer1 == 404 and st_det1 == 404 and not site_reqs and not b_events,
               f"defaults_off={defaults_off} list={st_list}:{js_list} peer={st_peer} detail={st_det} posts={st_posts} | "
               f"one-sided: remote_teams={pa.get('remote_teams')} teams={sa1.get('teams')} list={st_list1}:{js_list1} "
               f"peer={st_peer1} detail={st_det1} | site-b teams requests={len(site_reqs)} b_events={len(b_events)}")

        # 18b: B も見せる（全体 ＋ A への allow_teams_share）→ 心拍のあと A の remote_teams が true、peers_online が 1、
        #      /api/aurora/peers の B に teams:true
        put_settings("b", teams_share_enabled=True)
        patch_peer("b", a_id, allow_teams_share=True)
        ok, rt = wait_remote_teams("a", b_id, True, timeout=3 * HEARTBEAT + 15)

        def enabled():
            s = public_status("a").get("teams") or {}
            return s.get("enabled") is True and s.get("peers_online") == 1, s
        ok2, teams_st = wait_for(enabled, timeout=20, interval=1)
        st_pl, js_pl, _ = http_json("a", "/api/aurora/peers")
        b_item = next((p for p in (js_pl or {}).get("peers", []) if p.get("node_id") == b_id), {})
        record("18b both sides opt in -> A sees remote_teams=true, status.teams enabled with 1 peer, peers[B].teams=true",
               ok and ok2 and st_pl == 200 and b_item.get("teams") is True,
               f"remote_teams={rt} teams={teams_st} peers={st_pl}:{b_item}")

        # 18c: 一覧は B の公開チームだけ（新しい順。非公開は出ない）。member_count・作った日時はそのまま、?q= で絞れる
        def listed():
            st, js, raw = http_json("a", "/api/aurora/teams")
            mine = [t for t in (js or {}).get("teams", []) if t.get("node_id") == b_id]
            return st == 200 and len(mine) == 2, (st, js, raw)
        ok_l, (st_l, js_l, raw_l) = wait_for(listed, timeout=20, interval=2)
        all_b = [t for t in (js_l or {}).get("teams", []) if t.get("node_id") == b_id]
        order_ok = [t.get("token") for t in all_b] == [tpub["token"], tpub2["token"]]
        fields_ok = (len(all_b) == 2 and team_matches(all_b[0], tpub, b_id) and team_matches(all_b[1], tpub2, b_id)
                     and all(t.get("node_name") for t in all_b))
        st_p, js_p, raw_p = http_json("a", f"/api/aurora/peers/{b_id}/teams")
        peer_tokens = [t.get("token") for t in (js_p or {}).get("teams", [])]
        q = urllib.parse.quote("夕焼け")
        st_q, js_q, raw_q = http_json("a", f"/api/aurora/teams?q={q}")
        st_pq, js_pq, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams?q={urllib.parse.quote('SITE-B 公開')}")
        st_qn, js_qn, _ = http_json("a", "/api/aurora/teams?q=no-such-team-xyz")
        q_ok = (st_q == 200 and [t.get("token") for t in (js_q or {}).get("teams", []) if t.get("node_id") == b_id] == [tpub2["token"]]
                and st_pq == 200 and [t.get("token") for t in (js_pq or {}).get("teams", [])] == [tpub["token"]]
                and st_qn == 200 and not [t for t in (js_qn or {}).get("teams", []) if t.get("node_id") == b_id])
        leaks = {k: team_leaks(r, j, man) for k, (r, j) in
                 {"list": (raw_l, js_l), "peer": (raw_p, js_p), "q": (raw_q, js_q)}.items()}
        leaks = {k: v for k, v in leaks.items() if v}
        record("18c A's team list has only B's public teams (newest first) with name/description/member_count/created_at; "
               "?q= filters case-insensitively; no UUID/created_by/auto_approve/allow_member_invite/email",
               ok_l and order_ok and fields_ok and (js_l or {}).get("errors") == [] and st_p == 200
               and peer_tokens == [tpub["token"], tpub2["token"]] and q_ok and not leaks,
               f"list={st_l}:{[(t.get('token'), t.get('name'), t.get('member_count')) for t in all_b]} "
               f"errors={(js_l or {}).get('errors')} peer={st_p}:{peer_tokens} q={st_q}/{st_pq}/{st_qn} leaks={leaks}")

        # 18d: 詳細と投稿（新しい順、題・本文（改行も）・投稿者の表示名・日時）。投稿のない公開チームは空の一覧
        st_d, js_d, raw_d = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")
        st_ps, js_ps, raw_ps = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}/posts")
        st_ps2, js_ps2, raw_ps2 = http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpub2['token']}/posts")
        posts = (js_ps or {}).get("posts") or []
        want_posts = tpub["posts"]
        posts_ok = (len(posts) == len(want_posts) == 2 and all(
            g.get("id") == w["id"] and g.get("title") == w["title"] and g.get("body") == w["body"]
            and g.get("author_name") == w["author_name"] and same_time(g.get("created_at"), w["created_at"])
            for g, w in zip(posts, want_posts)))
        leaks = {k: team_leaks(r, j, man, allow_ids=post_ids) for k, (r, j) in
                 {"detail": (raw_d, js_d), "posts": (raw_ps, js_ps), "posts2": (raw_ps2, js_ps2)}.items()}
        leaks = {k: v for k, v in leaks.items() if v}
        record("18d team detail (with node_id/node_name, member_count) and posts (newest first, body newlines kept, "
               "author_name only) through A; a public team without posts gives an empty list; nothing leaks",
               st_d == 200 and team_matches(js_d or {}, tpub, b_id) and bool((js_d or {}).get("node_name"))
               and st_ps == 200 and posts_ok and st_ps2 == 200 and (js_ps2 or {}).get("posts") == [] and not leaks,
               f"detail={st_d}:{js_d} posts={st_ps}:{[(p.get('title'), p.get('author_name')) for p in posts]} "
               f"posts2={st_ps2}:{js_ps2} leaks={leaks}")

        # 18e: 非公開チームはトークンを知っていても 404（詳細・投稿）。B の core は非公開チームの投稿を読みに行かない
        #      （先に詳細で公開を確かめる）。知らないトークン・形の違うトークンも 404（形違いは 400 でもよい）。
        #      B の偽の Atomosidea に届いたチームの依頼には Cookie・Authorization が無い。A は B を点数にしない
        before_score = peer_field("a", b_id, "score", 0) or 0
        before_ev = len(peer_events_about("a", b_id))
        hid = {
            "private-detail": http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpriv['token']}"),
            "private-posts": http_json("a", f"/api/aurora/peers/{b_id}/teams/{tpriv['token']}/posts"),
            "unknown": http_json("a", f"/api/aurora/peers/{b_id}/teams/{'0' * 24}"),
            "unknown-posts": http_json("a", f"/api/aurora/peers/{b_id}/teams/{'0' * 24}/posts"),
        }
        bad_form = {
            "upper": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token'].upper()}")[0],
            "short": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token'][:23]}")[0],
        }
        time.sleep(1)
        after_score = peer_field("a", b_id, "score", 0) or 0
        after_ev = len(peer_events_about("a", b_id))
        priv_content = [o for o in team_site_requests("site-b", tpriv["token"]) if (o.get("path") or "").endswith("/content")]
        reqs = team_site_requests("site-b")
        creds = [o for o in reqs if o.get("auth") or o.get("cookie")]
        leaks = {k: team_leaks(v[2], v[1], man) for k, v in hid.items()}
        leaks = {k: v for k, v in leaks.items() if v}
        record("18e B's private team is 404 through A even with its token (detail and posts), B's core never reads its posts; "
               "unknown/malformed tokens 404/400; B's site sees no cookies/auth; A does not score B",
               all(v[0] == 404 for v in hid.values()) and all(s in (400, 404) for s in bad_form.values())
               and not priv_content and bool(reqs) and not creds and not leaks
               and after_score <= before_score + 0.01 and after_ev == before_ev,
               f"{ {k: v[0] for k, v in hid.items()} } bad_form={bad_form} private_content_reads={len(priv_content)} "
               f"site_requests={len(reqs)} with_creds={len(creds)} leaks={leaks} "
               f"score {before_score:.1f}->{after_score:.1f} events {before_ev}->{after_ev}")

        # 18f: B が A への allow_teams_share を切る → 心拍のあと A の remote_teams が false、一覧から消え（errors も空）、
        #      詳細・投稿は 404/403、B にはもう依頼が届かない
        patch_peer("b", a_id, allow_teams_share=False)
        ok_rt, _ = wait_remote_teams("a", b_id, False, timeout=3 * HEARTBEAT + 15)

        def gone():
            st, js, _ = http_json("a", "/api/aurora/teams")
            mine = [t for t in (js or {}).get("teams", []) if t.get("node_id") == b_id]
            return st == 200 and not mine and (js or {}).get("errors") == [], (st, js)
        ok_gone, (st_g, js_g) = wait_for(gone, timeout=20, interval=2)
        time.sleep(4)  # core の状態の覚え（3 秒）を過ぎてから、B に届く依頼を数える
        n_before = len(team_site_requests("site-b"))
        off = {
            "peer-list": http_req("a", f"/api/aurora/peers/{b_id}/teams")[0],
            "detail": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")[0],
            "posts": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}/posts")[0],
        }
        st_g2, js_g2, _ = http_json("a", f"/api/aurora/teams?q={urllib.parse.quote('公開')}")
        time.sleep(1)
        n_after = len(team_site_requests("site-b"))
        b_events = peer_events_about("b", a_id, ("unknown_path", "traversal", "bad_request"))
        record("18f B stops sharing with A -> A's remote_teams false, B's teams leave A's list (no errors), "
               "detail/posts 404/403, and no further team requests reach B",
               ok_rt and ok_gone and all(s in (403, 404) for s in off.values())
               and st_g2 == 200 and not [t for t in (js_g2 or {}).get("teams", []) if t.get("node_id") == b_id]
               and n_after == n_before and not b_events,
               f"remote_teams_off={ok_rt} list={st_g}:{js_g} off={off} q={st_g2} site-b requests {n_before}->{n_after} "
               f"b_events={len(b_events)}")

        # 18g: 相手ごとは戻し、B の全体（teams_share_enabled）を切っても同じく消える。戻すとまた見える。
        #      A の全体（teams_view_enabled）を切ると status.teams.enabled が false で一覧は空
        patch_peer("b", a_id, allow_teams_share=True)
        ok_on, _ = wait_remote_teams("a", b_id, True, timeout=3 * HEARTBEAT + 15)
        put_settings("b", teams_share_enabled=False)
        ok_off2, _ = wait_remote_teams("a", b_id, False, timeout=3 * HEARTBEAT + 15)
        ok_gone2, _ = wait_for(gone, timeout=20, interval=2)
        det_off2 = http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")[0]
        put_settings("b", teams_share_enabled=True)
        ok_on2, _ = wait_remote_teams("a", b_id, True, timeout=3 * HEARTBEAT + 15)
        ok_back, _ = wait_for(listed, timeout=20, interval=2)
        put_settings("a", teams_view_enabled=False)

        def view_off():
            s = public_status("a").get("teams") or {}
            st, js, _ = http_json("a", "/api/aurora/teams")
            return (s.get("enabled") is False and st == 200 and (js or {}).get("teams") == []
                    and (js or {}).get("errors") == []), (s, st, js)
        ok_vo, vo = wait_for(view_off, timeout=20, interval=1)
        det_vo = http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")[0]
        record("18g B turns teams_share_enabled off -> gone from A (detail 404/403), on again -> back; "
               "A turns teams_view_enabled off -> status.teams.enabled=false, empty list, detail 404",
               ok_on and ok_off2 and ok_gone2 and det_off2 in (403, 404) and ok_on2 and ok_back and ok_vo and det_vo == 404,
               f"peer_on={ok_on} global_off={ok_off2}/{ok_gone2}/{det_off2} global_on={ok_on2}/{ok_back} "
               f"view_off={ok_vo}:{vo} detail={det_vo}")
    finally:
        # 後片付け（途中で終わっても必ず）：チームのスイッチを全部 OFF に戻す（既定の状態。ほかの場面に響かせない）
        sts = [put_settings(n, teams_view_enabled=False, teams_share_enabled=False)[0] for n in "ab"]
        sts.append(patch_peer("a", b_id, allow_teams_view=False, allow_teams_share=False)[0])
        sts.append(patch_peer("b", a_id, allow_teams_view=False, allow_teams_share=False)[0])
        record("18h cleanup: all team switches off again on A and B", all(s == 200 for s in sts), f"status={sts}")
    return True


# ---------------------------------------------------------------- scenario 19: aurora_share（ほかの鯖に見せる印）と音楽

# 印を外してから相手の一覧・詳細・HLS から消えるまでの上限（Docs/AuroraLink.md 4.17.2：見せる側の core の覚え 5 秒 ＋
# 見る側の一覧の覚え 5 秒）。測るときは問い合わせの間隔の分だけ余裕を足す
SHARE_HIDE_LIMIT = 10.0
SHARE_HIDE_SLACK = 2.5
MUSIC_LEAK_KEYS = ("uploader_id", "team_id", "status", "processing_details", "playlist_path", "cover_path",
                   "aurora_share", "cover_scanning")


def site_share(service, kind, slot, on):
    # 偽の Atomosidea の試験だけの入口で印を付け外しする（fakesite の share.go。ループバックからだけ受ける）
    q = urllib.parse.urlencode({"kind": kind, "slot": slot, "on": "1" if on else "0"})
    out = compose_exec_json(service, "/fakesite", "fetch", f"http://127.0.0.1:8080/_test/aurora-share?{q}", timeout=60)
    if (out or {}).get("status") != 200:
        raise RuntimeError(f"toggle {kind}/{slot} on {service}: {out}")


def manifest_music(man, slot):
    for m in man.get("music") or []:
        if m["slot"] == slot:
            return m
    raise RuntimeError(f"music slot {slot} not in manifest {man.get('name')}")


def wait_remote_music(node, peer_id, want, timeout=60):
    return wait_for(lambda: (bool(peer_field(node, peer_id, "remote_music")) == want, peer_field(node, peer_id, "remote_music")),
                    timeout=timeout, interval=2)


def measure_hidden(check, limit=SHARE_HIDE_LIMIT + SHARE_HIDE_SLACK):
    # 印を外した直後から、check() が (True, 詳細) になるまでの秒数。上限の 1.5 倍まで待つ（遅れても値を出すため）
    t0 = time.time()
    ok, det = wait_for(check, timeout=limit * 1.5, interval=0.5)
    return ok, round(time.time() - t0, 1), det


def scenario_aurora_share(manifests):
    # 4.17：B の作品のうち「ほかの鯖に見せる」印（aurora_share）が付いたものだけが A に見える。印の無い公開作品は
    # 一覧に出ず、ID を知っていても 404。印を外すと 10 秒ほどで一覧・詳細・HLS から消える（動画・ゲーム・サイト・チーム）。
    # 4.16：B の印の付いた曲は A から一覧・詳細・ジャケット・HLS が取れ、印の無い・非公開・チームの曲は一覧に無く 404。
    # 最後に印と、ここで ON にしたアプリ・チームのスイッチを元に戻す
    man = manifests["site-b"]
    try:
        pub1, nosv = manifest_slot(man, "pub1"), manifest_slot(man, "noshare")
        gpub, gnos, snos = (manifest_app(man, s) for s in ("gpub", "gnoshare", "snoshare"))
        tpub, tnos = manifest_team(man, "tpub"), manifest_team(man, "tnoshare")
        mpub, mpub2, mnos, mpriv, mteam = (manifest_music(man, s) for s in ("mpub", "mpub2", "mnoshare", "mpriv", "mteam"))
    except RuntimeError as e:
        record("19 fakesite has aurora_share items and music", False, str(e))
        return False
    a_id, b_id = ensure_pair_ab()
    ok, _ = wait_online("a", b_id, timeout=120)
    if not ok:
        record("19 B is online at A before the aurora_share check", False)
        return False
    pa0, pb0 = peer_by_id(admin_status("a"), b_id) or {}, peer_by_id(admin_status("b"), a_id) or {}
    sa0, sb0 = admin_status("a").get("settings") or {}, admin_status("b").get("settings") or {}
    toggled = []  # (kind, slot, 元の印)

    def flip(kind, slot, on, orig):
        site_share("site-b", kind, slot, on)
        toggled.append((kind, slot, orig))

    vbase = f"/api/aurora/peers/{b_id}/videos"
    try:
        # 19a 動画：印のある公開動画は見え、印の無い公開動画は一覧に無く詳細・HLS・サムネイルが 404
        def v_ids():
            st, js, _ = http_json("a", vbase)
            return st, {v.get("id") for v in (js or {}).get("videos", [])}
        st_l, ids = v_ids()
        st_agg, js_agg, _ = http_json("a", "/api/aurora/videos")
        agg = {(v.get("node_id"), v.get("id")) for v in (js_agg or {}).get("videos", [])}
        hid = {
            "detail": http_req("a", f"{vbase}/{nosv['id']}")[0],
            "master": http_req("a", f"{vbase}/{nosv['id']}/hls/playlist.m3u8")[0],
            "segment": http_req("a", f"{vbase}/{nosv['id']}/hls/360p/segment000.ts")[0],
            "thumbnail": http_req("a", f"{vbase}/{nosv['id']}/thumbnail")[0],
        }
        record("19a B's public video without aurora_share is not in A's lists and 404s (detail/HLS/thumbnail); "
               "a marked one is listed",
               st_l == 200 and pub1["id"] in ids and nosv["id"] not in ids and (b_id, nosv["id"]) not in agg
               and (b_id, pub1["id"]) in agg and all(s == 404 for s in hid.values())
               and nosv.get("aurora_share") is False and pub1.get("aurora_share") is True,
               f"list={st_l}:{sorted(ids)} agg_has_noshare={(b_id, nosv['id']) in agg} hidden={hid}")

        # 19b 動画：印を外すと 10 秒ほどで一覧・詳細・HLS から消え、付け直すと戻る
        st_m0 = http_req("a", f"{vbase}/{pub1['id']}/hls/playlist.m3u8")[0]
        flip("video", "pub1", False, True)

        def v_gone():
            st, got = v_ids()
            d = http_req("a", f"{vbase}/{pub1['id']}")[0]
            m = http_req("a", f"{vbase}/{pub1['id']}/hls/playlist.m3u8")[0]
            s = http_req("a", f"{vbase}/{pub1['id']}/hls/360p/segment000.ts")[0]
            return st == 200 and pub1["id"] not in got and d == 404 and m == 404 and s == 404, (st, d, m, s)
        ok_g, secs, det = measure_hidden(v_gone)
        site_share("site-b", "video", "pub1", True)
        ok_b, _ = wait_for(lambda: (pub1["id"] in v_ids()[1] and http_req("a", f"{vbase}/{pub1['id']}")[0] == 200, None),
                           timeout=30, interval=1)
        record(f"19b unmarking B's video hides it from A's list/detail/HLS within {SHARE_HIDE_LIMIT:.0f}s; re-marking brings it back",
               st_m0 == 200 and ok_g and secs <= SHARE_HIDE_LIMIT + SHARE_HIDE_SLACK and ok_b,
               f"before={st_m0} hidden={ok_g} after {secs}s last={det} back={ok_b}")

        # 19c ゲーム・サイト：A が見る・B が見せるを ON にして、印の無いものは一覧に無く 404、印を外すとすぐ消える
        put_settings("a", apps_view_enabled=True)
        put_settings("b", apps_share_enabled=True)
        patch_peer("a", b_id, allow_apps_view=True)
        patch_peer("b", a_id, allow_apps_share=True)
        ok_ra, _ = wait_remote_apps("a", b_id, True, timeout=3 * HEARTBEAT + 15)

        def app_ids(kind):
            st, js, _ = http_json("a", f"/api/aurora/peers/{b_id}/{kind}")
            return st, {x.get("id") for x in (js or {}).get("apps", [])}
        ok_l, _ = wait_for(lambda: (gpub["id"] in app_ids("games")[1], None), timeout=30, interval=1)
        g_ids, s_ids = app_ids("games")[1], app_ids("sites")[1]
        a_hid = {
            "game-detail": http_req("a", f"/api/aurora/peers/{b_id}/games/{gnos['id']}")[0],
            "site-detail": http_req("a", f"/api/aurora/peers/{b_id}/sites/{snos['id']}")[0],
            "game-thumb": http_req("a", f"/api/aurora/peers/{b_id}/games/{gnos['id']}/thumbnail")[0],
            "game-file": app_req(APPS_PORT["a"], app_host("g", gnos["id"], b_id), "/index.html").status,
            "site-file": app_req(APPS_PORT["a"], app_host("s", snos["id"], b_id), "/index.html").status,
        }
        g_host = app_host("g", gpub["id"], b_id)
        f0 = app_req(APPS_PORT["a"], g_host, "/index.html").status
        record("19c B's game/site without aurora_share: not listed, detail/thumbnail/files 404 through A; marked game is listed",
               ok_ra and ok_l and gnos["id"] not in g_ids and snos["id"] not in s_ids
               and all(s == 404 for s in a_hid.values()) and f0 == 200,
               f"remote_apps={ok_ra} games={sorted(g_ids)} sites={sorted(s_ids)} hidden={a_hid} gpub_file={f0}")

        flip("game", "gpub", False, True)

        def g_gone():
            st, got = app_ids("games")
            d = http_req("a", f"/api/aurora/peers/{b_id}/games/{gpub['id']}")[0]
            f = app_req(APPS_PORT["a"], g_host, "/index.html").status
            return st == 200 and gpub["id"] not in got and d == 404 and f in (403, 404), (st, d, f)
        ok_g, secs, det = measure_hidden(g_gone)
        site_share("site-b", "game", "gpub", True)
        ok_b, _ = wait_for(lambda: (gpub["id"] in app_ids("games")[1], None), timeout=30, interval=1)
        record(f"19d unmarking B's game hides it from A's list/detail/files within {SHARE_HIDE_LIMIT:.0f}s; re-marking brings it back",
               ok_g and secs <= SHARE_HIDE_LIMIT + SHARE_HIDE_SLACK and ok_b,
               f"hidden={ok_g} after {secs}s last={det} back={ok_b}")

        # 19e チーム：同じく ON にして、印の無い公開チームは一覧に無く詳細・投稿が 404、印を外すとすぐ消える
        put_settings("a", teams_view_enabled=True)
        put_settings("b", teams_share_enabled=True)
        patch_peer("a", b_id, allow_teams_view=True)
        patch_peer("b", a_id, allow_teams_share=True)
        ok_rt, _ = wait_remote_teams("a", b_id, True, timeout=3 * HEARTBEAT + 15)

        def team_tokens():
            st, js, _ = http_json("a", f"/api/aurora/peers/{b_id}/teams")
            return st, [t.get("token") for t in (js or {}).get("teams", [])]
        ok_l, (st_t, toks) = wait_for(lambda: (tpub["token"] in team_tokens()[1], team_tokens()), timeout=30, interval=1)
        t_hid = {
            "detail": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tnos['token']}")[0],
            "posts": http_req("a", f"/api/aurora/peers/{b_id}/teams/{tnos['token']}/posts")[0],
        }
        st_q, js_q, raw_q = http_json("a", f"/api/aurora/teams?q={urllib.parse.quote('見せない')}")
        no_content = [o for o in team_site_requests("site-b", tnos["token"]) if (o.get("path") or "").endswith("/content")]
        record("19e B's public team without aurora_share: not listed (nor by ?q=), detail/posts 404 and its posts never read; "
               "marked teams listed",
               ok_rt and ok_l and toks == [tpub["token"], tpub2_token(man)] and all(s == 404 for s in t_hid.values())
               and st_q == 200 and not [t for t in (js_q or {}).get("teams", []) if t.get("node_id") == b_id]
               and tnos["name"].encode() not in (raw_q or b"") and not no_content,
               f"remote_teams={ok_rt} tokens={toks} hidden={t_hid} q={st_q} content_reads={len(no_content)}")

        flip("team", "tpub", False, True)

        def t_gone():
            st, got = team_tokens()
            d = http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}")[0]
            p = http_req("a", f"/api/aurora/peers/{b_id}/teams/{tpub['token']}/posts")[0]
            return st == 200 and tpub["token"] not in got and d == 404 and p == 404, (st, d, p)
        ok_g, secs, det = measure_hidden(t_gone)
        site_share("site-b", "team", "tpub", True)
        ok_b, _ = wait_for(lambda: (tpub["token"] in team_tokens()[1], None), timeout=30, interval=1)
        record(f"19f unmarking B's team hides it from A's list/detail/posts within {SHARE_HIDE_LIMIT:.0f}s; re-marking brings it back",
               ok_g and secs <= SHARE_HIDE_LIMIT + SHARE_HIDE_SLACK and ok_b,
               f"hidden={ok_g} after {secs}s last={det} back={ok_b}")

        # 19g 音楽：動画のスイッチ（ON のまま）に従う。B は心拍で music を知らせ、A の /api/aurora/peers の B に music:true
        ok_rm, rm = wait_remote_music("a", b_id, True, timeout=3 * HEARTBEAT + 15)
        mbase = f"/api/aurora/peers/{b_id}/music"

        def m_ids():
            st, js, raw = http_json("a", mbase)
            return st, [m.get("id") for m in (js or {}).get("music", [])], js, raw
        want = [m["id"] for m in man["music"] if m.get("expect_shared")]
        ok_ml, (st_ml, got, js_ml, raw_ml) = wait_for(lambda: ((r := m_ids())[1] == want, r), timeout=30, interval=1)
        st_pl, js_pl, _ = http_json("a", "/api/aurora/peers")
        b_item = next((p for p in (js_pl or {}).get("peers", []) if p.get("node_id") == b_id), {})
        st_agg, js_agg, _ = http_json("a", "/api/aurora/music")
        agg = [(m.get("node_id"), m.get("id")) for m in (js_agg or {}).get("music", [])]
        st_q, js_q, _ = http_json("a", f"/api/aurora/music?q={urllib.parse.quote('sunset')}")
        q_ids = [m.get("id") for m in (js_q or {}).get("music", []) if m.get("node_id") == b_id]
        leaked = sorted(json_keys(js_ml) & set(MUSIC_LEAK_KEYS)) if js_ml is not None else ["(no json)"]
        record("19g A lists B's marked public songs (newest first) on the peer and all-servers lists, ?q= matches the artist, "
               "peers[B].music=true; unmarked/private/team songs absent; no internal fields",
               ok_rm and ok_ml and st_ml == 200 and want == [mpub["id"], mpub2["id"]]
               and st_pl == 200 and b_item.get("music") is True
               and st_agg == 200 and [x for x in agg if x[0] == b_id] == [(b_id, i) for i in want]
               and (js_agg or {}).get("errors") == [] and st_q == 200 and q_ids == [mpub2["id"]] and not leaked,
               f"remote_music={rm} list={st_ml}:{got} want={want} peers.music={b_item.get('music')} "
               f"agg={st_agg}:{len(agg)} errors={(js_agg or {}).get('errors')} q={st_q}:{q_ids} leaked={leaked}")

        # 19h 音楽：詳細（項目）・ジャケット（JPEG・同じバイト）・HLS（マスター → 64k → セグメントが同じバイト）
        st_d, js_d, _ = http_json("a", f"{mbase}/{mpub['id']}")
        js_d = js_d or {}
        d_ok = (st_d == 200 and js_d.get("id") == mpub["id"] and js_d.get("title") == mpub["title"]
                and js_d.get("artist") == mpub["artist"] and js_d.get("description") == mpub["description"]
                and abs((js_d.get("duration_seconds") or 0) - mpub["duration_seconds"]) < 0.01
                and js_d.get("has_cover") is True and js_d.get("node_id") == b_id and bool(js_d.get("node_name"))
                and same_time(js_d.get("created_at"), mpub["created_at"])
                and not (set(js_d) & set(MUSIC_LEAK_KEYS)))
        st_c, hc, cover = http_req("a", f"{mbase}/{mpub['id']}/cover")
        c_ok = (st_c == 200 and (hc.get("Content-Type") or "").startswith("image/jpeg") and hc.get("X-Content-Type-Options") == "nosniff"
                and hashlib.sha256(cover).hexdigest() == (mpub.get("cover") or {}).get("sha256"))
        st_c2 = http_req("a", f"{mbase}/{mpub2['id']}/cover")[0]
        st_ms, hm, master = http_req("a", f"{mbase}/{mpub['id']}/hls/playlist.m3u8")
        st_v, _, variant = http_req("a", f"{mbase}/{mpub['id']}/hls/64k/playlist.m3u8")
        st_s, _, seg = http_req("a", f"{mbase}/{mpub['id']}/hls/64k/segment000.ts")
        seg_want = (mpub.get("files") or {}).get("64k/segment000.ts") or {}
        h_ok = (st_ms == 200 and master.startswith(b"#EXTM3U") and b"64k/playlist.m3u8" in master and b"128k/playlist.m3u8" in master
                and "sandbox" in (hm.get("Content-Security-Policy") or "")
                and st_v == 200 and b"#EXTINF" in variant and b"segment000.ts" in variant
                and st_s == 200 and hashlib.sha256(seg).hexdigest() == seg_want.get("sha256"))
        record("19h B's marked song through A: detail (title/artist/duration/has_cover/node), cover JPEG with the same bytes "
               "(song without cover 404), HLS master -> 64k -> segment with the same bytes",
               d_ok and c_ok and st_c2 == 404 and h_ok,
               f"detail={st_d}:{js_d} cover={st_c}:{hc.get('Content-Type')} nocover={st_c2} master={st_ms} variant={st_v} "
               f"segment={st_s}:{len(seg)}")

        # 19i 音楽：印の無い・非公開・チームの曲は ID を知っていても 404（詳細・ジャケット・HLS）。形の違う ID は 404/400。
        #      B の偽の Atomosidea に届いた /api/music の依頼には Cookie・Authorization が無い
        m_hid = {}
        for m in (mnos, mpriv, mteam):
            m_hid[m["slot"]] = (http_req("a", f"{mbase}/{m['id']}")[0], http_req("a", f"{mbase}/{m['id']}/cover")[0],
                                http_req("a", f"{mbase}/{m['id']}/hls/playlist.m3u8")[0],
                                http_req("a", f"{mbase}/{m['id']}/hls/64k/segment000.ts")[0])
        bad = {
            "upper": http_req("a", f"{mbase}/{mpub['id'].upper()}")[0],
            "short": http_req("a", f"{mbase}/{mpub['id'][:9]}")[0],
            "bad-hls": http_req("a", f"{mbase}/{mpub['id']}/hls/360p/playlist.m3u8")[0],
        }
        mreqs = [o for o in site_log_requests("site-b") if (o.get("path") or "").startswith("/api/music")]
        creds = [o for o in mreqs if o.get("auth") or o.get("cookie")]
        record("19i B's unmarked/private/team songs 404 through A (detail/cover/HLS/segment); malformed ids and paths 404/400; "
               "B's site sees /api/music without cookies/auth",
               all(all(s == 404 for s in v) for v in m_hid.values()) and all(s in (400, 404) for s in bad.values())
               and bool(mreqs) and not creds,
               f"hidden={m_hid} bad={bad} site_requests={len(mreqs)} with_creds={len(creds)}")

        # 19j 音楽：印を外すと 10 秒ほどで一覧・詳細・HLS から消え、付け直すと戻る
        flip("music", "mpub", False, True)

        def m_gone():
            st, ids2, _, _ = m_ids()
            d = http_req("a", f"{mbase}/{mpub['id']}")[0]
            ms = http_req("a", f"{mbase}/{mpub['id']}/hls/playlist.m3u8")[0]
            s = http_req("a", f"{mbase}/{mpub['id']}/hls/64k/segment001.ts")[0]
            return st == 200 and mpub["id"] not in ids2 and d == 404 and ms == 404 and s == 404, (st, d, ms, s)
        ok_g, secs, det = measure_hidden(m_gone)
        site_share("site-b", "music", "mpub", True)
        ok_b, _ = wait_for(lambda: (mpub["id"] in m_ids()[1], None), timeout=30, interval=1)
        record(f"19j unmarking B's song hides it from A's list/detail/HLS within {SHARE_HIDE_LIMIT:.0f}s; re-marking brings it back",
               ok_g and secs <= SHARE_HIDE_LIMIT + SHARE_HIDE_SLACK and ok_b,
               f"hidden={ok_g} after {secs}s last={det} back={ok_b}")

        # 19k 音楽は動画のスイッチに従う：B が A への allow_share を切ると remote_music が false、一覧から消え 403/404
        patch_peer("b", a_id, allow_share=False)
        ok_off, _ = wait_remote_music("a", b_id, False, timeout=3 * HEARTBEAT + 15)
        time.sleep(4)
        st_off = http_req("a", mbase)[0]
        st_doff = http_req("a", f"{mbase}/{mpub['id']}")[0]
        st_aoff, js_aoff, _ = http_json("a", "/api/aurora/music")
        patch_peer("b", a_id, allow_share=True)
        ok_on, _ = wait_remote_music("a", b_id, True, timeout=3 * HEARTBEAT + 15)
        record("19k B stops sharing videos with A -> remote_music false, peer music 403/404, all-servers list has no B songs "
               "(no errors); sharing again -> back",
               ok_off and st_off in (403, 404) and st_doff in (403, 404) and st_aoff == 200
               and not [m for m in (js_aoff or {}).get("music", []) if m.get("node_id") == b_id]
               and (js_aoff or {}).get("errors") == [] and ok_on,
               f"remote_music_off={ok_off} list={st_off} detail={st_doff} agg={st_aoff}:{js_aoff} on={ok_on}")
    finally:
        # 後片付け（途中で終わっても必ず）：印を元に戻し、アプリ・チームのスイッチを始めの値に戻す
        errs = []
        for kind, slot, orig in toggled:
            try:
                site_share("site-b", kind, slot, orig)
            except Exception as e:  # noqa: BLE001
                errs.append(str(e))
        sts = [put_settings("a", apps_view_enabled=bool(sa0.get("apps_view_enabled")),
                            teams_view_enabled=bool(sa0.get("teams_view_enabled")))[0],
               put_settings("b", apps_share_enabled=bool(sb0.get("apps_share_enabled")),
                            teams_share_enabled=bool(sb0.get("teams_share_enabled")))[0],
               patch_peer("a", b_id, allow_apps_view=bool(pa0.get("allow_apps_view")),
                          allow_teams_view=bool(pa0.get("allow_teams_view")))[0],
               patch_peer("b", a_id, allow_share=pb0.get("allow_share", True) is not False, allow_apps_share=bool(pb0.get("allow_apps_share")),
                          allow_teams_share=bool(pb0.get("allow_teams_share")))[0]]
        record("19l cleanup: marks restored on B's site, app/team switches back to their previous values",
               not errs and all(s == 200 for s in sts), f"errors={errs} status={sts}")
    return True


def tpub2_token(man):
    return manifest_team(man, "tpub2")["token"]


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
        # 互換 ABI（int 0x80）の呼び出しは seccomp が殺す（x86 の subArchitectures を外した）
        compat = rep.get("compat_abi") or {}
        compat_ok = bool(compat) and all(str(v).startswith("killed") for v in compat.values())
        # edge・core は Landlock を掛ける（/proc/self/mem・execve を断る）
        landlock = ((rep.get("sandbox") or {}).get("results") or {}).get("landlock")
        landlock_ok = landlock == "applied" or svc == "attacker"
        this = (rep.get("ok") is True and writable == want_writable
                and all(v == "operation not permitted" for v in denied.values()) and len(denied) >= 4
                and (rep.get("pid1") or {}).get("seccomp") == "2" and compat_ok and landlock_ok)
        sc_ok = sc_ok and this
        sc_detail.append(f"{svc}:" + ("ok" if this else f"FAIL problems={rep.get('problems')} writable={writable} "
                                      f"denied={denied} compat={compat} landlock={landlock}"))
    record("10c selfcheck in every edge/core/attacker: hardened, writes only to /data (core: nowhere), "
           "compat ABI killed, Landlock applied", sc_ok, " | ".join(sc_detail))

    # 10d: core は外へ出ない：イメージに CA 証明書の束が無い（HTTPS で外に送るものは無い）
    try:
        with tempfile.TemporaryDirectory() as td:
            dst = os.path.join(td, "ca.crt")
            r = subprocess.run(["docker", "cp", f"{container_id('core-a')}:/etc/ssl/certs/ca-certificates.crt", dst],
                               capture_output=True, text=True, timeout=60)
            ca_absent = r.returncode != 0 and not os.path.exists(dst)
            ca_detail = (r.stderr or r.stdout or "").strip()[:200]
    except Exception as e:  # noqa: BLE001
        ca_absent, ca_detail = False, f"error {e}"
    record("10d core image has no CA bundle (core has no egress)", ca_absent, ca_detail)

    scenario_core_no_egress()


# 本番の compose（リポジトリの直下）。10e で aurora-core のネットワークを確かめる
PROD_COMPOSE_FILE = os.path.normpath(os.path.join(HERE, "..", "..", "..", "..", "docker-compose.yml"))
# 本番の compose が必ず求める値（${X:?}）。10e は config を描くだけなので、ダミーで足りる
PROD_REQUIRED_DUMMY = ("AUTH_SERVICE_DB_PASSWORD", "INTERNAL_API_KEY", "POSTGRES_PASSWORD", "POSTGRES_USER",
                       "REDIS_PASSWORD", "SFSP_API_KEY", "SFSP_WORKER_DB_PASSWORD", "TEAM_SERVICE_DB_PASSWORD")
# 外の宛先（IP そのものと、外の名前）。対照（ctl のネットワークがあるとき）は届き、外したあとは届かないこと
EGRESS_TARGETS = ("1.1.1.1:443", "example.com:80")


def netns_probe(cid, addr, name):
    # core-d のネットワーク名前空間に、攻撃者のイメージ（tcp-garbage）を一度きり入れて外へつなげてみる。
    # core のイメージにはシェルも道具も無いので、同じ名前空間（経路・resolv.conf・Docker の DNS）を借りる。
    # 試すコンテナも守りは同じにする（読み取り専用・uid 65532・capability なし・同じ seccomp）
    RUN_NAMES.append(name)
    try:
        r = subprocess.run(
            ["docker", "run", "--rm", "--name", name, "--network", f"container:{cid}",
             "--read-only", "--user", "65532:65532", "--cap-drop", "ALL",
             "--security-opt", "no-new-privileges:true", "--security-opt", f"seccomp={SECCOMP_FILE}",
             "--pids-limit", "64", "--memory", "256m",
             "aurora-e2e-attack", "tcp-garbage", "--addr", addr, "--timeout", "4s"],
            capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=90,
        )
        try:
            return last_json(r.stdout)
        except RuntimeError:
            return {"probe_error": f"rc={r.returncode} {(r.stderr or r.stdout).strip()[:200]}"}
    except subprocess.TimeoutExpired:
        return {"probe_error": "timeout"}
    finally:
        docker_rm(name)


def scenario_core_no_egress():
    # 10e: 本番の compose では aurora-core は internal のネットワーク（aurora-internal・aurora-site）にだけいて、
    # ポートを公開せず、network_mode も替えない（＝外への経路が無い）
    try:
        with tempfile.TemporaryDirectory() as td:
            env_file = os.path.join(td, "dummy.env")
            with open(env_file, "w", encoding="utf-8") as f:
                f.write("".join(f"{k}=dummy\n" for k in PROD_REQUIRED_DUMMY))
            r = subprocess.run(
                ["docker", "compose", "--env-file", env_file, "-f", PROD_COMPOSE_FILE, "--profile", "aurora",
                 "config", "--format", "json"],
                capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=120,
            )
        cfg = json.loads(r.stdout)
        core = cfg["services"]["aurora-core"]
        nets = sorted((core.get("networks") or {}).keys())
        internal = {n: (cfg.get("networks") or {}).get(n, {}).get("internal") is True for n in nets}
        static_ok = (bool(nets) and all(internal.values()) and not core.get("ports")
                     and not core.get("network_mode") and not core.get("extra_hosts"))
        static_detail = f"networks={internal} ports={core.get('ports')} network_mode={core.get('network_mode')}"
    except Exception as e:  # noqa: BLE001
        static_ok, static_detail = False, f"error {e}"
    record("10e prod compose: aurora-core only on internal networks, no ports, no network_mode",
           static_ok, static_detail)

    # 10f: 実際の名前空間で確かめる。e2e の core-x は 127.0.0.1 にポートを出すためだけに internal でない x-ctl にも
    # いる（本番には無い）。対照として ctl があるうちは外へ届くことを見てから、core-d から d-ctl を外し、
    # 本番と同じ internal のネットワーク（d-int・d-site）だけになった core-d の名前空間から、外の IP にも
    # 外の名前にも届かない（経路が無い・Docker の DNS が外の名前を引かない）ことを確かめる。
    # 試験の最後なので外したままでよい（--keep で残したとき、core-d の 18184 は使えなくなる）
    cid = container_id("core-d")
    if not cid:
        record("10f core-d (production networks only) cannot reach outside", False, "no core-d container")
        return
    control = {a: netns_probe(cid, a, f"aurora-e2e-egress-ctl-{i}") for i, a in enumerate(EGRESS_TARGETS)}
    if not all(p.get("connected") is True for p in control.values()):
        skip("10f core-d (production networks only) cannot reach outside",
             f"control could not reach outside even with the test-only ctl network (no internet?): {control}")
        return
    info = inspect("core-d")
    ctl = [n for n in (info["NetworkSettings"]["Networks"] or {}) if n.endswith("_d-ctl")]
    for n in ctl:
        subprocess.run(["docker", "network", "disconnect", n, cid], capture_output=True, timeout=60)
    info = inspect("core-d")
    left = sorted((info["NetworkSettings"]["Networks"] or {}).keys())
    left_internal = {}
    for n in left:
        r = subprocess.run(["docker", "network", "inspect", "-f", "{{.Internal}}", n],
                           capture_output=True, text=True, timeout=60)
        left_internal[n] = r.stdout.strip() == "true"
    probe = {a: netns_probe(cid, a, f"aurora-e2e-egress-{i}") for i, a in enumerate(EGRESS_TARGETS)}
    ip_p, name_p = probe[EGRESS_TARGETS[0]], probe[EGRESS_TARGETS[1]]
    ok = (bool(ctl) and bool(left) and all(left_internal.values())
          and all(p.get("connected") is False for p in probe.values())
          and "unreachable" in (ip_p.get("error") or "")
          and "lookup" in (name_p.get("error") or ""))
    record("10f core-d on production networks only: outside IP unreachable, outside name does not resolve "
           "(control with the test-only ctl network reached both)", ok,
           f"networks={left_internal} ip={ip_p.get('error')} name={name_p.get('error')}")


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
        try:
            listed = sorted(a["kind"] for a in man["apps"] if a["expect_listed"])
            record("fakesite manifest has 1 listed game and 1 listed site", listed == ["game", "site"], f"listed={listed}")
        except Exception as e:  # noqa: BLE001
            record("fakesite manifest has 1 listed game and 1 listed site", False, str(e))
        try:
            pubs = sorted(t["slot"] for t in man["teams"] if t["is_public"] and t["aurora_share"])
            privs = sorted(t["slot"] for t in man["teams"] if not t["is_public"])
            noshare = sorted(t["slot"] for t in man["teams"] if t["is_public"] and not t["aurora_share"])
            record("fakesite manifest has 2 marked public teams, 1 unmarked public team and 1 private team",
                   pubs == ["tpub", "tpub2"] and privs == ["tpriv"] and noshare == ["tnoshare"],
                   f"public={pubs} private={privs} unmarked={noshare}")
        except Exception as e:  # noqa: BLE001
            record("fakesite manifest has 2 marked public teams, 1 unmarked public team and 1 private team", False, str(e))
        try:
            shared = [m["slot"] for m in man["music"] if m["expect_shared"]]
            record("fakesite manifest has 2 shared songs (mpub, mpub2) out of 5", shared == ["mpub", "mpub2"] and len(man["music"]) == 5,
                   f"shared={shared} n={len(man['music'])}")
        except Exception as e:  # noqa: BLE001
            record("fakesite manifest has 2 shared songs (mpub, mpub2) out of 5", False, str(e))
        subprocess.run(["docker", "image", "rm", "-f", img], capture_output=True, timeout=60)


# ---------------------------------------------------------------- main

SCENARIOS = "1,2,3,4,5,6,7,8,9,11,12,13,14,15,16,17,18,19,10"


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
        if "11" in want:
            scenario_evil_peer(a_id or node_id_of("a"))
        if "12" in want:
            scenario_tcp_attacks()
        if "13" in want:
            scenario_fairness(a_id or node_id_of("a"), b_id or node_id_of("b"), manifests)
        if "14" in want:
            scenario_apps_happy(a_id or node_id_of("a"), b_id or node_id_of("b"), manifests)
        if "15" in want:
            scenario_evil_apps(a_id or node_id_of("a"), manifests)
        if "16" in want:
            scenario_apps_nginx(a_id or node_id_of("a"), b_id or node_id_of("b"), manifests)
        if "17" in want:
            scenario_public_mode(manifests)
        if "18" in want:
            scenario_teams(manifests)
        if "19" in want:
            scenario_aurora_share(manifests)
        if "10" in want:
            scenario_hardening()
    except Exception as e:  # noqa: BLE001
        record("runner", False, f"unexpected error: {e}")
        dump_logs(["edge-a", "core-a", "edge-b", "core-b", "edge-c", "edge-d", "edge-e"])
    finally:
        docker_rm(*list(RUN_NAMES))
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
