package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

func TestHelloAndSharingThroughTunnel(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)

	resp, body := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("hello: %d %s", resp.StatusCode, body)
	}
	var h protocol.Hello
	if err := json.Unmarshal(body, &h); err != nil {
		t.Fatal(err)
	}
	if h.NodeID != b.id.NodeID || h.Name != "B" || !h.Sharing || h.Status != protocol.StatusOK || h.Protocol != 1 {
		t.Fatalf("unexpected hello %+v", h)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("content-type %q", ct)
	}

	// B が A に見せない → A の取り次ぎは 403（点数なし）
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowShare = false })
	resp, _ = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("videos with share off: %d", resp.StatusCode)
	}
	if len(b.fmon.kinds(a.id.NodeID)) != 0 || len(a.fmon.kinds(b.id.NodeID)) != 0 {
		t.Fatalf("no score expected: %v / %v", b.fmon.kinds(a.id.NodeID), a.fmon.kinds(b.id.NodeID))
	}
	// hello は見せなくても答え、sharing=false
	resp, body = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/hello", "", testKey)
	_ = json.Unmarshal(body, &h)
	if resp.StatusCode != 200 || h.Sharing {
		t.Fatalf("hello after share off: %d %+v", resp.StatusCode, h)
	}
}

func TestProxyToCoreBuildsFreshRequestsAndCleansResponses(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)

	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/export/v1/videos" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Set-Cookie", "session=leak")
		w.Header().Set("X-Internal", "secret")
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `{"videos":[{"id":"abc0123456","title":"t‮itle","description":"d","created_at":"2026-01-02T03:04:05Z","has_thumbnail":true,"uploader_id":"u-123","team_id":"x"}]}`)
	})
	resp, body := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos?q=hello%20world&evil=1", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("videos: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "uploader_id") || strings.Contains(string(body), "team_id") || strings.Contains(string(body), "‮") {
		t.Fatalf("response not cleaned: %s", body)
	}
	for _, h := range []string{"Set-Cookie", "X-Internal"} {
		if resp.Header.Get(h) != "" {
			t.Fatalf("header %s forwarded", h)
		}
	}
	if resp.Header.Get("Content-Type") != "application/json; charset=utf-8" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("bad headers %v", resp.Header)
	}
	r := b.core.last()
	if r == nil {
		t.Fatal("core not called")
	}
	if r.Header.Get("X-Aurora-Key") != testKey || r.Header.Get("X-Aurora-Peer") != a.id.NodeID {
		t.Fatalf("core headers %v", r.Header)
	}
	if r.URL.RawQuery != "q=hello+world" {
		t.Fatalf("core query %q", r.URL.RawQuery)
	}
	if r.Header.Get("User-Agent") != userAgent || r.Header.Get("Cookie") != "" {
		t.Fatalf("core got forwarded headers %v", r.Header)
	}

	// core が 500 → B は A に 503 unavailable（この鯖の不調。A はそれを 503 busy として返し、点数にしない）
	b.core.set(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) })
	resp, _ = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos/abc0123456", "", testKey)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("core 500: A got %d", resp.StatusCode)
	}
	if a.fmon.has(b.id.NodeID, monitor.KindBadStatus) {
		t.Fatal("A scored B for B's core error")
	}
	if len(b.fmon.kinds(a.id.NodeID)) != 0 {
		t.Fatalf("A scored at B: %v", b.fmon.kinds(a.id.NodeID))
	}

	// B の nginx が混んでいる（core が 503 busy）→ A には 503 busy。A は B を点数にしない（負荷は不正ではない）
	before := len(a.fmon.kinds(b.id.NodeID))
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"busy"}`)
	})
	for _, p := range []string{"/videos", "/videos/abc0123456", "/videos/abc0123456/hls/360p/segment000.ts", "/videos/abc0123456/thumbnail"} {
		resp, body := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+p, "", testKey)
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), `"busy"`) {
			t.Fatalf("core busy %s: A got %d %s", p, resp.StatusCode, body)
		}
	}
	if ks := a.fmon.kinds(b.id.NodeID)[before:]; len(ks) != 0 {
		t.Fatalf("busy peer was scored: %v", ks)
	}
}

func TestPeerRequestValidation(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)

	cases := []struct {
		raw    string
		status int
		kind   monitor.Kind
	}{
		{"GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n", 200, ""},
		{"GET /aurora/v1/nope HTTP/1.1\r\nHost: x\r\n\r\n", 404, monitor.KindUnknownPath},
		{"GET /aurora/v2/hello HTTP/1.1\r\nHost: x\r\n\r\n", 404, monitor.KindUnknownPath},
		{"GET /aurora/v1/videos/ABC0123456 HTTP/1.1\r\nHost: x\r\n\r\n", 404, monitor.KindUnknownPath},
		{"GET /aurora/v1/videos/../hello HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindTraversal},
		{"GET /aurora/v1/videos/%2e%2e/hello HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindTraversal},
		{"GET /aurora/v1//hello HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindTraversal},
		{"GET /aurora/v1/videos/abc0123456/hls/360p\\playlist.m3u8 HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindTraversal},
		{"GET /aurora/v1/hell%6f HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindTraversal},
		{"GET http://x/aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n", 404, monitor.KindUnknownPath},
		{"POST /aurora/v1/hello HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", 405, monitor.KindBadMethod},
		{"DELETE /aurora/v1/videos HTTP/1.1\r\nHost: x\r\n\r\n", 405, monitor.KindBadMethod},
		{"HEAD /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n", 405, monitor.KindBadMethod},
		{"GET /aurora/v1/signals HTTP/1.1\r\nHost: x\r\n\r\n", 405, monitor.KindBadMethod},
		{"OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n", 404, monitor.KindUnknownPath},
		{"GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nhello", 400, monitor.KindOversizeReq},
		{"GET /aurora/v1/videos?q=" + strings.Repeat("a", 101) + " HTTP/1.1\r\nHost: x\r\n\r\n", 400, monitor.KindOversizeReq},
	}
	for _, c := range cases {
		before := len(b.fmon.kinds(a.id.NodeID))
		resp, body, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, c.raw)
		if err != nil {
			t.Fatalf("%q: %v", c.raw, err)
		}
		if resp.StatusCode != c.status {
			t.Fatalf("%q: status %d (want %d) %s", c.raw, resp.StatusCode, c.status, body)
		}
		ks := b.fmon.kinds(a.id.NodeID)
		if c.kind == "" {
			if len(ks) != before {
				t.Fatalf("%q: unexpected events %v", c.raw, ks[before:])
			}
			continue
		}
		if len(ks) != before+1 || ks[len(ks)-1] != c.kind {
			t.Fatalf("%q: events %v, want %s", c.raw, ks[before:], c.kind)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" && resp.StatusCode != 405 {
			t.Fatalf("%q: no nosniff", c.raw)
		}
	}
}

func TestPeerRateLimitAndConcurrency(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	hello := "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n"

	b.lim.setDeny(a.id.NodeID, true)
	resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, hello)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limited: %v %v", resp, err)
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindRateLimited) {
		t.Fatal("no rate_limited event")
	}
	b.lim.setDeny(a.id.NodeID, false)

	var rels []func()
	for range peerConcurrency {
		rel, ok := b.n.acquirePeerSlot(a.id.NodeID)
		if !ok {
			t.Fatal("slot")
		}
		rels = append(rels, rel)
	}
	resp, _, err = peerRaw(t, fn, a.id.TunnelIP, cert, b, hello)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("concurrency: %v %v", resp, err)
	}
	if b.fmon.count(a.id.NodeID, monitor.KindRateLimited) != 2 {
		t.Fatalf("events %v", b.fmon.kinds(a.id.NodeID))
	}
	for _, r := range rels {
		r()
	}
	resp, _, err = peerRaw(t, fn, a.id.TunnelIP, cert, b, hello)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("after release: %v %v", resp, err)
	}
}

func TestSignals(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)

	// 本物の心拍（A → B）
	a.n.sendHeartbeats(t.Context())
	b.n.mu.Lock()
	recv := b.n.rt[a.id.NodeID]
	b.n.mu.Unlock()
	if recv == nil || recv.lastHBRecv.IsZero() || recv.remoteStatus != "ok" || recv.remoteVersion != "test" {
		t.Fatalf("B did not record heartbeat: %+v", recv)
	}
	a.n.mu.Lock()
	sent := a.n.rt[b.id.NodeID]
	a.n.mu.Unlock()
	if sent == nil || sent.lastHBSent.IsZero() {
		t.Fatal("A did not record sent heartbeat")
	}

	post := func(body string) int {
		raw := fmt.Sprintf("POST /aurora/v1/signals HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, raw)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	other, _ := identity.Generate()
	cases := []struct {
		body   string
		status int
		kind   monitor.Kind
	}{
		{`{"type":"heartbeat","node_id":"` + a.id.NodeID + `","status":"ok","version":"x","time":1}`, 204, ""},
		{`{"type":"heartbeat","node_id":"` + other.NodeID + `","status":"ok","version":"x","time":1}`, 400, monitor.KindBadSignal},
		{`{"type":"hug","node_id":"` + a.id.NodeID + `","status":"ok"}`, 400, monitor.KindBadSignal},
		{`not json`, 400, monitor.KindBadSignal},
		{`{"type":"heartbeat","node_id":"` + a.id.NodeID + `","status":"ok","reason":"` + strings.Repeat("x", 17<<10) + `"}`, 413, monitor.KindOversizeReq},
	}
	for _, c := range cases {
		before := len(b.fmon.kinds(a.id.NodeID))
		if got := post(c.body); got != c.status {
			t.Fatalf("%.60s: status %d want %d", c.body, got, c.status)
		}
		ks := b.fmon.kinds(a.id.NodeID)
		if c.kind == "" && len(ks) != before {
			t.Fatalf("unexpected events %v", ks[before:])
		}
		if c.kind != "" && (len(ks) != before+1 || ks[len(ks)-1] != c.kind) {
			t.Fatalf("%.60s: events %v want %s", c.body, ks[before:], c.kind)
		}
	}
	// 本文が上限を超える（Content-Length なし、chunked）
	raw := "POST /aurora/v1/signals HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" +
		fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", 20<<10, strings.Repeat("a", 20<<10))
	resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, raw)
	if err != nil || resp.StatusCode != 413 {
		t.Fatalf("chunked oversize: %v %v", resp, err)
	}

	// isolating → B は A を隔離する
	status := post(`{"type":"isolating","node_id":"` + a.id.NodeID + `","status":"isolating","reason":"infected","version":"x","time":1}`)
	if status != 204 {
		t.Fatalf("isolating: %d", status)
	}
	p := b.peer(a.id.NodeID)
	if !p.Quarantined || p.QuarantineReason != reasonPeerIsolatingPrefix+"infected" {
		t.Fatalf("A not quarantined: %+v", p)
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindPeerIsolating) || !b.fmon.has(a.id.NodeID, monitor.KindQuarantine) {
		t.Fatalf("events %v", b.fmon.kinds(a.id.NodeID))
	}
	eventually(t, "A removed from B's tunnel", func() bool { return !b.tun.hasPeer(a.id.TunnelIP) })
	// 隔離された相手は TLS の時点で断られる
	if _, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n"); err == nil {
		t.Fatal("quarantined peer still served")
	}
}

func TestIdentityMismatchQuarantines(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	x, _ := identity.Generate()

	// A のトンネルのアドレスから、A でない鍵で名乗る
	_, _, err := peerRaw(t, fn, a.id.TunnelIP, certOf(t, x), b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n")
	if err == nil {
		t.Fatal("mismatched key was served")
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindIdentityMismatch) {
		t.Fatalf("events %v", b.fmon.kinds(a.id.NodeID))
	}
	if p := b.peer(a.id.NodeID); !p.Quarantined {
		t.Fatal("A not quarantined after identity mismatch")
	}
	eventually(t, "A removed from tunnel", func() bool { return !b.tun.hasPeer(a.id.TunnelIP) })

	// 登録していないアドレスからは TLS の時点で切る（点数は付けようがない）
	stranger := netip.MustParseAddr("fd61:7572:6f72:1:2:3:4:5")
	if _, _, err := peerRaw(t, fn, stranger, certOf(t, x), b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n"); err == nil {
		t.Fatal("unknown address served")
	}
	if len(b.fmon.kinds(x.NodeID)) != 0 {
		t.Fatal("stranger scored")
	}
	// トンネルの範囲の外のアドレスも断る
	if _, _, err := peerRaw(t, fn, netip.MustParseAddr("10.0.0.1"), certOf(t, x), b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n"); err == nil {
		t.Fatal("non-tunnel address served")
	}
}

func TestReportsFromPeers(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	ids := map[string]*identity.Identity{}
	for _, n := range []string{"A", "C", "X"} {
		id, _ := identity.Generate()
		ids[n] = id
		b.addPeer(peerRecord(id, n))
	}
	a, c, x := ids["A"].NodeID, ids["C"].NodeID, ids["X"].NodeID

	// A が X とこちら（B）を隔離したと知らせる
	b.n.processReports(a, []protocol.Report{{NodeID: x, Reason: "bad playlist"}, {NodeID: b.id.NodeID, Reason: "you look infected"}})
	if b.peer(x).Quarantined {
		t.Fatal("one reporter must not quarantine (threshold 2)")
	}
	st := b.n.status()
	if len(st.ReportedUs) != 1 || st.ReportedUs[0].By != a || st.ReportedUs[0].Reason != "you look infected" {
		t.Fatalf("reported_us %+v", st.ReportedUs)
	}
	if !b.fmon.has(a, monitor.KindReportedUs) || !b.fmon.has(x, monitor.KindPeerReport) {
		t.Fatal("events missing")
	}
	// 2 つ目の鯖 → 隔離（auto）
	b.n.processReports(c, []protocol.Report{{NodeID: x, Reason: "oversize"}})
	p := b.peer(x)
	if !p.Quarantined || p.QuarantineReason != "2"+reasonReportsSuffix {
		t.Fatalf("X not quarantined: %+v", p)
	}
	// 知らせで隔離したものは自分の心拍に載せない
	if r := b.n.ownReports(b.st.Snapshot()); len(r) != 0 {
		t.Fatalf("own reports %+v", r)
	}
	// A の次の心拍で B が消えたら reported_us からも消える
	b.n.processReports(a, nil)
	if st := b.n.status(); len(st.ReportedUs) != 0 {
		t.Fatalf("reported_us not cleared: %+v", st.ReportedUs)
	}
	// 自分で自分を知らせる・知らない相手は無視
	b.n.processReports(a, []protocol.Report{{NodeID: a, Reason: "self"}})
	if b.peer(a).Quarantined {
		t.Fatal("self report quarantined reporter")
	}
}

func TestReportPolicies(t *testing.T) {
	for _, policy := range []string{store.AlertWarn, store.AlertOff} {
		fn := newFakeNet()
		b := newTestNode(t, fn, nodeOpt{name: "B"})
		_ = b.st.Update(func(s *store.State) error { s.Settings.AlertPolicy = policy; s.Settings.AlertThreshold = 1; return nil })
		x, _ := identity.Generate()
		r, _ := identity.Generate()
		b.addPeer(peerRecord(x, "X"))
		b.addPeer(peerRecord(r, "R"))
		b.n.processReports(r.NodeID, []protocol.Report{{NodeID: x.NodeID, Reason: "bad"}})
		if b.peer(x.NodeID).Quarantined {
			t.Fatalf("%s: quarantined", policy)
		}
		got := len(b.fmon.Reports(x.NodeID))
		if (policy == store.AlertWarn) != (got == 1) {
			t.Fatalf("%s: reports recorded %d", policy, got)
		}
	}
}

func TestOwnReportsAndHeartbeatBody(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	ev := newEvilPeer(t, fn, nil)
	a.addPeer(peerRecord(ev.id, "E"))
	now := a.clock.Now().Unix()
	var traversal string
	for i, reason := range []string{"点数 120（traversal）", "3" + reasonReportsSuffix, reasonPeerIsolatingPrefix + "x", "点数 100（bad_status）", "点数 100（rate_limited）"} {
		id, _ := identity.Generate()
		p := peerRecord(id, fmt.Sprint("Q", i))
		p.Quarantined, p.QuarantineReason, p.QuarantinedAt, p.VerifiedAt = true, reason, now-10, 1
		a.addPeer(p)
		if i == 0 {
			traversal = id.NodeID
		}
	}
	// 一度もつながっていない相手（WireGuard の鍵が他人のものかもしれない）は知らせない
	squat, _ := identity.Generate()
	sp := peerRecord(squat, "SQUAT")
	sp.Quarantined, sp.QuarantineReason, sp.QuarantinedAt, sp.QuarantineKind = true, "点数 1000（identity_mismatch）", now-5, "identity_mismatch"
	a.addPeer(sp)
	old, _ := identity.Generate()
	p := peerRecord(old, "OLD")
	p.Quarantined, p.QuarantineReason, p.QuarantinedAt = true, "点数 500（x）", now-25*3600
	a.addPeer(p)

	var got protocol.Signal
	ev.set(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(204)
	})
	a.n.sendHeartbeats(t.Context())
	if got.Type != "heartbeat" || got.NodeID != a.id.NodeID || got.Status != "ok" || got.Version != "test" {
		t.Fatalf("heartbeat %+v", got)
	}
	// 載るのは強い兆候（traversal）で隔離したものだけ。対象は印で、理由は決まった形
	if len(got.Reports) != 1 || got.Reports[0].Reason != "点数（traversal）" || got.Reports[0].NodeID != protocol.ReportTag(traversal, a.id.NodeID) {
		t.Fatalf("reports %+v", got.Reports)
	}
}

func TestQuarantineNotifiesThePeer(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	cert := certOf(t, a.id)
	for i := 0; i < 2; i++ { // traversal 50 点 × 2 = 100
		_, _, _ = peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/videos/../../x HTTP/1.1\r\nHost: x\r\n\r\n")
	}
	if !b.peer(a.id.NodeID).Quarantined {
		t.Fatal("A not quarantined")
	}
	// A は B の最後の心拍で「B に隔離された」と知る
	eventually(t, "A learns it was reported", func() bool {
		st := a.n.status()
		return len(st.ReportedUs) == 1 && st.ReportedUs[0].By == b.id.NodeID && strings.HasPrefix(st.ReportedUs[0].Reason, "点数 100")
	})
	if !a.fmon.has(b.id.NodeID, monitor.KindReportedUs) {
		t.Fatal("A has no reported_us event")
	}
	// その後で B のトンネルから外れる
	eventually(t, "A removed from B's tunnel", func() bool { return !b.tun.hasPeer(a.id.TunnelIP) })
	// A の側では B は隔離されない（知らせは自分のことだけ）
	if a.peer(b.id.NodeID).Quarantined {
		t.Fatal("A quarantined B")
	}
}
