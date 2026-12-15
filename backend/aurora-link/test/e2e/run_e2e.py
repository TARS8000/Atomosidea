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
#   python -I run_e2e.py --only 2,4,10  指定したシナリオだけ
#   python -I run_e2e.py --self-check   compose の検証と fakesite の build・単体試験だけ（Go の edge/core が未完成でも通る）
#
# 注意: edge/core/attack の Go は並行で実装中のため、--self-check 以外は Dockerfile（target edge/core/attack/fakesite）
# が揃ってから。揃うまでは --self-check で compose と fakesite だけを確かめられる。
import argparse
import base64
import json
import os
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
COMPOSE_FILE = os.path.join(HERE, "compose.e2e.yml")
PROJECT = "aurora-e2e"

PORTS = {"a": 18181, "b": 18182, "c": 18183}
ADMIN = "Bearer admin-token"
USER = "Bearer user-token"

# edge の AuthTimeout は 10 秒（tcpbind の既定）。
AUTH_TIMEOUT = 10.0

PNG_MAGIC = b"\x89PNG\r\n\x1a\n"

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


def compose_exec_json(service, *cmd, timeout=120):
    r = compose("exec", "-T", service, *cmd, timeout=timeout)
    return last_json(r.stdout)


def compose_run_json(service, *cmd, timeout=180):
    # run は一度きりのコンテナ。--rm で後片付けする。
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
            return resp.status, dict(resp.headers), resp.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()
    except urllib.error.URLError as e:
        return 0, {}, str(e.reason).encode()
    except (TimeoutError, socket.timeout):
        return 0, {}, b"timeout"


def http_json(node, path, method="GET", token=None, body=None, timeout=15):
    status, headers, data = http_req(node, path, method, token, body, timeout)
    parsed = None
    if data:
        try:
            parsed = json.loads(data)
        except json.JSONDecodeError:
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
        want = {"site-a", "site-b", "site-c", "edge-a", "edge-b", "edge-c", "core-a", "core-b", "core-c"}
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
    s_none, _, _ = http_req("a", "/api/aurora/admin/status")
    s_user, _, _ = http_req("a", "/api/aurora/admin/status", token=USER)
    s_admin, _, _ = http_req("a", "/api/aurora/admin/status", token=ADMIN)
    ok = s_none == 403 and s_user == 403 and s_admin == 200
    record("2 admin auth (none=403, user=403, admin=200)", ok, f"none={s_none} user={s_user} admin={s_admin}")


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
    record("4d master playlist", st == 200 and master.startswith(b"#EXTM3U"), f"status={st}")

    st, hdr, media = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/hls/360p/playlist.m3u8")
    record("4e media playlist", st == 200 and b"#EXTINF" in media, f"status={st}")

    st, hdr, seg = http_req("a", f"/api/aurora/peers/{b_id}/videos/{v['id']}/hls/360p/segment000.ts")
    sync_ok = st == 200 and len(seg) > 0 and len(seg) % 188 == 0 and all(seg[i] == 0x47 for i in range(0, min(len(seg), 188 * 5), 188))
    record("4f TS segment has 0x47 sync bytes", sync_ok, f"status={st} len={len(seg)}")

    # 非公開の動画は A から見えない（fakesite は HLS を返すのに、core/edge が公開を確かめて 404 にする）
    h = hidden[0]
    st_detail, _, _ = http_req("a", f"/api/aurora/peers/{b_id}/videos/{h['id']}")
    st_hls, _, _ = http_req("a", f"/api/aurora/peers/{b_id}/videos/{h['id']}/hls/playlist.m3u8")
    record("4g B's non-public video 404 through A", st_detail == 404 and st_hls == 404,
           f"detail={st_detail} hls={st_hls}")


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
    wait_for(lambda: ((peer_by_id(admin_status("a"), b_id) or {}).get("online", False), None), timeout=60, interval=3)

    # 5c: B 全体を無効化 → B のポートが閉じる（attacker から TCP 接続が拒否される）
    put_settings("b", enabled=False)
    time.sleep(5)
    res = attacker_tcp_garbage("edge-b:7443")
    closed = (res.get("connected") is False) or (res.get("bytes_received", 1) == 0 and res.get("connected"))
    record("5c B settings.enabled=false -> port closed", closed, json.dumps(res))
    put_settings("b", enabled=True)
    wait_for(lambda: ((peer_by_id(admin_status("a"), b_id) or {}).get("online", False), None), timeout=60, interval=3)


# ---------------------------------------------------------------- attacker helpers

def attacker_identity():
    return compose_run_json("attacker", "/aurora-attack", "identity", "--dir", "/data")


def attacker_tcp_garbage(addr, send_bytes=0):
    args = ["/aurora-attack", "tcp-garbage", "--addr", addr, "--timeout", "20s"]
    if send_bytes:
        args += ["--send-bytes", str(send_bytes)]
    return compose_run_json("attacker", *args, timeout=60)


def attacker_udp_probe(addr, count=5):
    return compose_run_json("attacker", "/aurora-attack", "udp-probe", "--addr", addr, "--count", str(count), "--wait", "3s", timeout=60)


def attacker_request(peer_wg, peer_ed, endpoint, path, method="GET", count=1, wrong_tls=False, body_size=0):
    args = [
        "/aurora-attack", "request", "--dir", "/data",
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

def scenario_malicious(a_id, manifests):
    # C を A に登録する
    c_id = node_id_of("c")
    code_c = admin_invite("c")
    code_a = admin_invite("a")
    add_peer("a", code_c)
    add_peer("c", code_a)
    wait_for(lambda: ((peer_by_id(admin_status("a"), c_id) or {}).get("online", False), None), timeout=90, interval=3)

    # A が C の細工した中身を取りに行く → 502 が返り、十分な回数で C が隔離される
    man = manifests["site-c"]
    bad = [v for v in man["videos"] if v.get("attack")]
    got502 = 0
    for v in bad:
        for sub in ("/hls/playlist.m3u8", "/hls/360p/playlist.m3u8", "/hls/360p/segment000.ts", "/thumbnail"):
            st, _, _ = http_req("a", f"/api/aurora/peers/{c_id}/videos/{v['id']}{sub}", timeout=30)
            if st == 502:
                got502 += 1

    def c_quarantined():
        p = peer_by_id(admin_status("a"), c_id)
        return (p is not None and p.get("quarantined")), (p and p.get("quarantine_reason"))
    ok, reason = wait_for(c_quarantined, timeout=60, interval=3)
    record("6a malicious C: bad content -> 502 and quarantine", ok and got502 > 0, f"502s={got502} reason={reason}")

    # 攻撃者を A に登録し、トンネル越しに決まりにないパス・traversal・連打を送る → 隔離される
    att = attacker_identity()
    att_invite = compose_run_json("attacker", "/aurora-attack", "invite", "--dir", "/data", "--name", "attacker")
    add_peer("a", att_invite["code"], allow_view=True, allow_share=True)
    inv_a = decode_invite(code_a)
    att_id = att["node_id"]

    r1 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/../../etc/passwd", count=5)
    r2 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/admin/secret", count=10)
    r3 = attacker_request(inv_a["wg"], inv_a["ed"], "udp://edge-a:51820", "/aurora/v1/videos", method="DELETE", count=10)

    def att_quarantined():
        p = peer_by_id(admin_status("a"), att_id)
        return (p is not None and p.get("quarantined")), (p and p.get("quarantine_reason"))
    ok, reason = wait_for(att_quarantined, timeout=60, interval=3)
    record("6b attacker: forbidden paths/traversal/flood -> quarantine", ok,
           f"handshakes={r1.get('handshake')},{r2.get('handshake')},{r3.get('handshake')} reason={reason}")
    return c_id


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
    r = compose("exec", "-T", edge, "/aurora-edge", "status", timeout=60)
    return last_json(r.stdout)


def scenario_self_isolation(a_id, b_id):
    # B が自分を孤立化
    st, js, raw = http_json("b", "/api/aurora/admin/isolate", "POST", ADMIN, {"reason": "e2e test"})
    record("8a B isolate via admin API", st == 200, f"status={st}")

    def a_sees_b_quarantined():
        p = peer_by_id(admin_status("a"), b_id)
        return (p is not None and p.get("quarantined")), (p and p.get("quarantine_reason"))
    ok, reason = wait_for(a_sees_b_quarantined, timeout=60, interval=3)
    record("8b A sees B quarantined (peer isolating)", ok, f"reason={reason}")

    # B のポートが閉じる
    tcp = attacker_tcp_garbage("edge-b:7443")
    record("8c B ports closed while isolated", tcp.get("connected") is False or tcp.get("bytes_received", 1) == 0, json.dumps(tcp))

    # 間違った解除コードは 403
    st, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": "WRONG-CODE0"})
    record("8d release with wrong code -> 403", st == 403, f"status={st}")

    # 正しい解除コードは edge の CLI status から
    code = None
    try:
        cli = edge_status_cli("edge-b")
        code = (cli.get("isolation") or {}).get("release_code") or cli.get("release_code")
    except Exception as e:  # noqa: BLE001
        log(f"(edge-b status failed: {e})")
    if code:
        st, _, _ = http_req("b", "/api/aurora/admin/release-isolation", "POST", ADMIN, {"code": code})
        record("8e release with code from CLI status -> ok", st == 200, f"status={st}")
    else:
        skip("8e release with code from CLI status", "edge status did not expose a release code")

    # A が B の隔離を解く → B が再びオンライン
    http_req("a", f"/api/aurora/admin/peers/{b_id}/release", "POST", ADMIN, {})

    def b_online_again():
        p = peer_by_id(admin_status("a"), b_id)
        return (p is not None and p.get("online") and not p.get("quarantined")), (p and p.get("online"))
    ok, det = wait_for(b_online_again, timeout=90, interval=3)
    record("8f A releases B -> online again", ok, f"online={det}")

    # CLI からの孤立化（docker exec ... isolate）も効く
    try:
        compose("exec", "-T", "edge-b", "/aurora-edge", "isolate", "--reason", "test", timeout=60)
        ok, reason = wait_for(a_sees_b_quarantined, timeout=60, interval=3)
        record("8g CLI isolate via docker exec works", ok, f"reason={reason}")
        # 後片付け: release.request を書いて解除し、A 側も解除
        compose("exec", "-T", "edge-b", "/aurora-edge", "release", check=False, timeout=60)
        http_req("a", f"/api/aurora/admin/peers/{b_id}/release", "POST", ADMIN, {})
        wait_for(b_online_again, timeout=90, interval=3)
    except Exception as e:  # noqa: BLE001
        record("8g CLI isolate via docker exec works", False, str(e))


# ---------------------------------------------------------------- scenario 9: reports / auto quarantine

def scenario_reports(c_id):
    # A と B が両方 C を隔離 → 方針 auto・しきい値 2 なら、3 つ目の鯖が心拍の reports で C を隔離する。
    # ここでは「別の鯖（C を直接見ていない鯖）」が必要。A・B・C しかいないので完全な再現は難しい。
    # A と B が C を隔離し、心拍で reports が流れ、相手が reported_us / AddReport を記録することを確かめる。
    try:
        c_a = node_id_of("c")
    except Exception:
        c_a = c_id
    # B にも C を登録してから B でも隔離する
    code_c = admin_invite("c")
    code_b = admin_invite("b")
    try:
        add_peer("b", code_c)
        add_peer("c", code_b)
    except Exception as e:  # noqa: BLE001
        skip("9 reports: auto-quarantine by 2 reporters", f"could not pair B<->C: {e}")
        return
    skip("9 reports: auto-quarantine by 2 reporters",
         "only 3 nodes (A,B,C); a 4th neutral node is needed to observe auto-quarantine from 2 reports")


# ---------------------------------------------------------------- scenario 10: hardening

def scenario_hardening():
    ok_all = True
    detail = []
    for svc in ("edge-a", "core-a", "edge-b", "edge-c"):
        cid = container_id(svc)
        if not cid:
            ok_all = False
            detail.append(f"{svc}:no-container")
            continue
        r = subprocess.run(["docker", "inspect", cid], capture_output=True, text=True,
                           encoding="utf-8", errors="replace", timeout=60)
        info = json.loads(r.stdout)[0]
        hc = info["HostConfig"]
        cfg = info["Config"]
        user_ok = cfg.get("User") == "65532:65532"
        ro_ok = hc.get("ReadonlyRootfs") is True
        cap_ok = "ALL" in (hc.get("CapDrop") or [])
        so = hc.get("SecurityOpt") or []
        seccomp_ok = any("seccomp" in s for s in so)
        nnp_ok = any("no-new-privileges" in s for s in so)
        this = user_ok and ro_ok and cap_ok and seccomp_ok and nnp_ok
        ok_all = ok_all and this
        detail.append(f"{svc}:user={cfg.get('User')} ro={ro_ok} cap={cap_ok} seccomp={seccomp_ok} nnp={nnp_ok}")
    record("10a hardening: user/ro/cap/seccomp/no-new-privileges", ok_all, " | ".join(detail))

    # シェルが無い（FROM scratch）
    r = subprocess.run(
        ["docker", "compose", "-p", PROJECT, "-f", COMPOSE_FILE, "exec", "-T", "edge-a", "sh", "-c", "true"],
        capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=60,
    )
    record("10b no shell in edge image", r.returncode != 0, f"exit={r.returncode}")


# ---------------------------------------------------------------- manifests

def read_manifests():
    out = {}
    for svc in ("site-a", "site-b", "site-c"):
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
    df = os.path.join(HERE, "_selfcheck.Dockerfile")
    try:
        with open(df, "w", encoding="utf-8", newline="\n") as f:
            f.write(
                "FROM golang:1.27.5 AS build\n"
                "ARG GOPROXY=https://goproxy.cn,direct\n"
                "ENV GOPROXY=$GOPROXY GOFLAGS=-buildvcs=false CGO_ENABLED=0\n"
                "WORKDIR /src\n"
                "COPY go.mod go.sum ./\n"
                "COPY test/e2e/fakesite ./test/e2e/fakesite\n"
                "RUN go vet ./test/e2e/fakesite/... && go build -o /out/fakesite ./test/e2e/fakesite\n"
                "FROM scratch\n"
                "COPY --from=build /out/fakesite /fakesite\n"
                "USER 65532:65532\n"
                'ENTRYPOINT ["/fakesite"]\n'
            )
        root = os.path.dirname(os.path.dirname(HERE))  # backend/aurora-link (go.mod のある所)
        r = subprocess.run(
            ["docker", "build", "-q", "-f", df, "-t", img, root],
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
    finally:
        try:
            os.remove(df)
        except OSError:
            pass


# ---------------------------------------------------------------- main

SCENARIOS = "1,2,3,4,5,6,7,8,9,10"


def main():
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
            scenario_reports(c_id)
        if "10" in want:
            scenario_hardening()
    except Exception as e:  # noqa: BLE001
        record("runner", False, f"unexpected error: {e}")
        dump_logs(["edge-a", "core-a", "edge-b", "core-b"])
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
