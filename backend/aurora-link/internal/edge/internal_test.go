package edge

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/tunnel"
)

func TestInternalAuth(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})

	resp, body := b.call("GET", "/internal/v1/healthz", "", "")
	if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != `{"ok":true}` {
		t.Fatalf("healthz: %d %s", resp.StatusCode, body)
	}
	ia := b.trips[TripwireInternalAuth]
	for i, key := range []string{"", "wrong", testKey[:len(testKey)-1], testKey + "x"} {
		resp, body := b.call("GET", "/internal/v1/status", "", key)
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"error"`) {
			t.Fatalf("key %d: %d %s", i, resp.StatusCode, body)
		}
		if ia.count() != i+1 {
			t.Fatalf("tripwire hits %d", ia.count())
		}
	}
	if b.st.Snapshot().Isolation.Isolated {
		t.Fatal("isolated too early")
	}
	// 鍵が 2 つ（片方は正しい）も誤り
	req, _ := http.NewRequest("GET", b.internal.URL+"/internal/v1/status", nil)
	req.Header.Add("X-Aurora-Key", testKey)
	req.Header.Add("X-Aurora-Key", "other")
	r2, err := b.internal.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 401 {
		t.Fatalf("two keys: %d", r2.StatusCode)
	}
	eventually(t, "isolated by internal_auth", func() bool { return b.st.Snapshot().Isolation.Isolated })
	if src := b.st.Snapshot().Isolation.Source; src != "tripwire:internal_auth" {
		t.Fatalf("source %q", src)
	}
	// 正しい鍵なら通る
	resp, _ = b.call("GET", "/internal/v1/status", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("good key: %d", resp.StatusCode)
	}
	// healthz は鍵を見ないので数えない
	before := ia.count()
	b.call("GET", "/internal/v1/healthz", "", "")
	if ia.count() != before {
		t.Fatal("healthz counted")
	}
}

func TestInternalAuthWithoutTripwires(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", tripwires: []string{}})
	for i := 0; i < 20; i++ {
		resp, _ := b.call("GET", "/internal/v1/status", "", "nope")
		if resp.StatusCode != 401 {
			t.Fatal(resp.StatusCode)
		}
		resp, _ = b.call("GET", "/internal/v1/unknown", "", testKey)
		if resp.StatusCode != 404 {
			t.Fatal(resp.StatusCode)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if b.st.Snapshot().Isolation.Isolated {
		t.Fatal("isolated with tripwires disabled")
	}
}

func TestInternalStatusShape(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	a.n.sendHeartbeats(t.Context())
	b.tun.mu.Lock()
	b.tun.stats = []tunnel.PeerStats{{PublicKey: a.id.WGPub, Endpoint: "udp://192.0.2.1:51820", LastHandshake: b.clock.Now().Add(-10 * time.Second), RxBytes: 5, TxBytes: 7}}
	b.tun.mu.Unlock()

	resp, body := b.call("GET", "/internal/v1/status", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"node_id", "node_id_display", "name", "version", "tunnel_ip", "endpoints", "listening", "settings", "isolation", "reported_us", "peers"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("status missing %s: %s", k, body)
		}
	}
	if strings.Contains(string(body), "release_code_hash") || strings.Contains(string(body), testKey) {
		t.Fatal("status leaks secrets")
	}
	var st Status
	_ = json.Unmarshal(body, &st)
	if st.NodeID != b.id.NodeID || st.NodeIDDisplay != identity.FormatNodeID(b.id.NodeID) || !st.Listening.Up || st.Listening.UDP != 51820 {
		t.Fatalf("status %+v", st)
	}
	if len(st.Peers) != 1 {
		t.Fatalf("peers %+v", st.Peers)
	}
	p := st.Peers[0]
	if !p.Online || p.Endpoint != "udp://192.0.2.1:51820" || p.RxBytes != 5 || p.LastHeartbeat == 0 || p.RemoteStatus != "ok" {
		t.Fatalf("peer status %+v", p)
	}
	var pm map[string]any
	pb, _ := json.Marshal(p)
	_ = json.Unmarshal(pb, &pm)
	for _, k := range []string{"node_id", "node_id_display", "name", "endpoints", "enabled", "allow_view", "allow_share", "quarantined", "quarantine_reason", "quarantined_at", "online", "endpoint", "last_handshake", "last_heartbeat", "remote_status", "remote_version", "rx_bytes", "tx_bytes", "score", "reports", "added_at"} {
		if _, ok := pm[k]; !ok {
			t.Fatalf("peer status missing %s", k)
		}
	}
	// 心拍が古くなるとオフライン
	b.clock.Advance(2 * time.Minute)
	if st := b.n.status(); st.Peers[0].Online {
		t.Fatal("still online with old heartbeat")
	}
}

func TestInternalEvents(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	for i := 0; i < 5; i++ {
		b.mon.Log("", monitor.KindInfo, "x")
	}
	resp, body := b.call("GET", "/internal/v1/events?limit=3", "", testKey)
	var out struct {
		Events []monitor.Event `json:"events"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(body, &out) != nil || len(out.Events) != 3 {
		t.Fatalf("events: %d %s", resp.StatusCode, body)
	}
	for _, q := range []string{"limit=0", "limit=x", "limit=-1"} {
		if resp, _ := b.call("GET", "/internal/v1/events?"+q, "", testKey); resp.StatusCode != 400 {
			t.Fatalf("%s: %d", q, resp.StatusCode)
		}
	}
	if resp, _ := b.call("GET", "/internal/v1/events?limit=100000", "", testKey); resp.StatusCode != 200 {
		t.Fatal("big limit should clamp")
	}
}

func TestInternalSettings(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)

	resp, body := b.call("PUT", "/internal/v1/settings", `{"enabled":false}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	var st Status
	_ = json.Unmarshal(body, &st)
	if st.Settings.Enabled || st.Listening.Up || b.tun.IsUp() || len(b.tun.peerIPs()) != 0 {
		t.Fatalf("disable did not close tunnel: %+v up=%v peers=%v", st.Settings, b.tun.IsUp(), b.tun.peerIPs())
	}
	// 無効のあいだは取り次がない
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+a.id.NodeID+"/hello", "", testKey); resp.StatusCode != 503 {
		t.Fatalf("fetch while disabled: %d", resp.StatusCode)
	}
	resp, _ = b.call("PUT", "/internal/v1/settings", `{"enabled":true,"share_enabled":false,"node_name":"  New‮Name ","alert_policy":"warn","alert_threshold":3,"quarantine_threshold":250}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	s := b.st.Snapshot().Settings
	if !s.Enabled || s.ShareEnabled || s.NodeName != "NewName" || s.AlertPolicy != "warn" || s.AlertThreshold != 3 || s.QuarantineThreshold != 250 {
		t.Fatalf("settings %+v", s)
	}
	if !b.tun.IsUp() || !b.tun.hasPeer(a.id.TunnelIP) {
		t.Fatal("tunnel not back up")
	}
	b.fmon.mu.Lock()
	th := b.fmon.threshold
	b.fmon.mu.Unlock()
	if th != 250 {
		t.Fatalf("monitor threshold %v", th)
	}
	for _, bad := range []string{
		`{"alert_policy":"maybe"}`, `{"alert_threshold":0}`, `{"alert_threshold":11}`,
		`{"quarantine_threshold":5}`, `{"quarantine_threshold":20000}`, `{"node_name":"   "}`,
		`{"unknown":1}`, `{"enabled":"yes"}`, `{}{}`, ``, `[`,
	} {
		if resp, body := b.call("PUT", "/internal/v1/settings", bad, testKey); resp.StatusCode != 400 {
			t.Fatalf("%s: %d %s", bad, resp.StatusCode, body)
		}
	}
	big := `{"node_name":"` + strings.Repeat("a", 70<<10) + `"}`
	if resp, _ := b.call("PUT", "/internal/v1/settings", big, testKey); resp.StatusCode != 400 {
		t.Fatal("huge body accepted")
	}
}

func TestInternalInviteAndPeers(t *testing.T) {
	if !inviteUsable() {
		t.Skip("invite は未実装")
	}
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})

	resp, body := a.call("POST", "/internal/v1/invite", `{"ttl_hours":2}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("invite: %d %s", resp.StatusCode, body)
	}
	var inv struct {
		Code      string   `json:"code"`
		NodeID    string   `json:"node_id"`
		Name      string   `json:"name"`
		Endpoints []string `json:"endpoints"`
		ExpiresAt int64    `json:"expires_at"`
	}
	_ = json.Unmarshal(body, &inv)
	if inv.NodeID != a.id.NodeID || inv.Name != "A" || len(inv.Endpoints) != 1 || inv.ExpiresAt != a.clock.Now().Add(2*time.Hour).Unix() {
		t.Fatalf("invite %+v", inv)
	}
	parsed, err := invite.Parse(inv.Code, a.clock.Now())
	if err != nil || parsed.NodeID != a.id.NodeID {
		t.Fatalf("parse own invite: %v", err)
	}
	for _, bad := range []string{`{"ttl_hours":0}`, `{"ttl_hours":721}`, `{"ttl":1}`} {
		if resp, _ := a.call("POST", "/internal/v1/invite", bad, testKey); resp.StatusCode != 400 {
			t.Fatalf("%s: %d", bad, resp.StatusCode)
		}
	}
	if resp, _ := a.call("POST", "/internal/v1/invite", "", testKey); resp.StatusCode != 200 {
		t.Fatal("empty body invite")
	}

	// 自分の招待は取り込まない
	if resp, body := a.call("POST", "/internal/v1/peers", `{"invite":"`+inv.Code+`"}`, testKey); resp.StatusCode != 400 {
		t.Fatalf("own invite: %d %s", resp.StatusCode, body)
	}
	// B が A を取り込む（allow_share=false）
	resp, body = b.call("POST", "/internal/v1/peers", `{"invite":" `+inv.Code+`\n","allow_view":true,"allow_share":false}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("add: %d %s", resp.StatusCode, body)
	}
	var ps PeerStatus
	_ = json.Unmarshal(body, &ps)
	if ps.NodeID != a.id.NodeID || ps.Name != "A" || !ps.Enabled || !ps.AllowView || ps.AllowShare || len(ps.Endpoints) != 1 {
		t.Fatalf("peer status %+v", ps)
	}
	if !b.tun.hasPeer(a.id.TunnelIP) {
		t.Fatal("peer not in tunnel")
	}
	b.tun.mu.Lock()
	pc := b.tun.peers[0]
	b.tun.mu.Unlock()
	if pc.Endpoint != "udp://198.51.100.1:51820" || pc.Keepalive != 25 || pc.PublicKey != a.id.WGPub {
		t.Fatalf("peer config %+v", pc)
	}
	// 2 回目は登録済み
	if resp, _ := b.call("POST", "/internal/v1/peers", `{"invite":"`+inv.Code+`"}`, testKey); resp.StatusCode != 400 {
		t.Fatal("duplicate accepted")
	}
	// 別のノードが A と同じ WireGuard の鍵（同じトンネルのアドレス）を名乗る招待は取り込まない
	c, _ := identity.Generate()
	forged := *c
	forged.WGPub = a.id.WGPub
	fcode, err := invite.Create(&forged, "C", nil, time.Hour, b.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+fcode+`"}`, testKey); resp.StatusCode != 400 || !strings.Contains(string(body), "collides") {
		t.Fatalf("colliding invite: %d %s", resp.StatusCode, body)
	}
	// 期限切れ・壊れた招待
	expired, _ := invite.Create(a.id, "A", nil, time.Hour, a.clock.Now().Add(-3*time.Hour))
	for _, bad := range []string{expired, "aurora1.xxx.yyy", strings.Repeat("a", 5000), ""} {
		if resp, _ := b.call("POST", "/internal/v1/peers", `{"invite":"`+bad+`"}`, testKey); resp.StatusCode != 400 {
			t.Fatalf("bad invite accepted: %.30s", bad)
		}
	}

	// PATCH
	resp, body = b.call("PATCH", "/internal/v1/peers/"+a.id.NodeID, `{"name":"Alpha","enabled":false}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	_ = json.Unmarshal(body, &ps)
	if ps.Name != "Alpha" || ps.Enabled {
		t.Fatalf("patched %+v", ps)
	}
	if b.tun.hasPeer(a.id.TunnelIP) {
		t.Fatal("disabled peer still in tunnel")
	}
	for _, c := range []struct{ path, body string }{
		{"/internal/v1/peers/" + strings.ToUpper(a.id.NodeID), `{"enabled":true}`},
		{"/internal/v1/peers/" + a.id.NodeID, `{"name":""}`},
		{"/internal/v1/peers/" + a.id.NodeID, `{"node_id":"x"}`},
	} {
		if resp, _ := b.call("PATCH", c.path, c.body, testKey); resp.StatusCode != 400 {
			t.Fatalf("%s %s: %d", c.path, c.body, resp.StatusCode)
		}
	}
	other, _ := identity.Generate()
	if resp, _ := b.call("PATCH", "/internal/v1/peers/"+other.NodeID, `{"enabled":true}`, testKey); resp.StatusCode != 404 {
		t.Fatal("patch unknown")
	}
	// DELETE
	if resp, _ := b.call("DELETE", "/internal/v1/peers/"+a.id.NodeID, "", testKey); resp.StatusCode != 204 {
		t.Fatal("delete")
	}
	if resp, _ := b.call("DELETE", "/internal/v1/peers/"+a.id.NodeID, "", testKey); resp.StatusCode != 404 {
		t.Fatal("delete twice")
	}
	if len(b.st.Snapshot().Peers) != 0 {
		t.Fatal("peer not deleted")
	}
	if resp, _ := b.call("POST", "/internal/v1/peers/"+a.id.NodeID+"/release", "", testKey); resp.StatusCode != 404 {
		t.Fatal("release unknown")
	}
}

func TestPeerFromInviteRejectsCollisions(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	a, _ := identity.Generate()
	ed := identity.EncodeKey(a.EdPub)
	wg := identity.EncodeKey(a.WGPub[:])
	own := identity.EncodeKey(b.id.WGPub[:])
	cases := []struct {
		node, ed, wg string
		eps          []string
	}{
		{b.id.NodeID, identity.EncodeKey(b.id.EdPub), own, nil}, // 自分
		{a.NodeID, ed, own, nil},                                // WireGuard の鍵が自分と同じ
		{a.NodeID, identity.EncodeKey(b.id.EdPub), wg, nil},     // ノード ID と鍵が合わない
		{a.NodeID, ed, identity.EncodeKey(make([]byte, 32)), nil},
		{a.NodeID, ed, wg, []string{"http://x:1"}},
		{a.NodeID, ed, wg, []string{"udp://a:1", "udp://b:1", "udp://c:1", "udp://d:1", "udp://e:1"}},
		{"short", ed, wg, nil},
	}
	for i, c := range cases {
		if _, err := b.n.peerFromInvite(c.node, "x", c.ed, c.wg, c.eps); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	p, err := b.n.peerFromInvite(a.NodeID, "‮Evil\x00Name", ed, wg, []string{"tcp://203.0.113.5:7443"})
	if err != nil || p.Name != "EvilName" {
		t.Fatalf("good invite: %v %+v", err, p)
	}
}

func TestUnknownInternalEndpoints(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", tripLimit: map[string]int{TripwireCoreViolation: 1000}})
	cv := b.trips[TripwireCoreViolation]
	cases := []struct {
		method, path string
		status       int
	}{
		{"GET", "/internal/v1/admin", 404},
		{"GET", "/internal/v2/status", 400},
		{"DELETE", "/internal/v1/status", 405},
		{"GET", "/internal/v1/isolate", 405},
		{"GET", "/internal/v1/peers/x/y/z", 404},
		{"GET", "/", 400},
	}
	for _, c := range cases {
		before := cv.count()
		resp, _ := b.call(c.method, c.path, "", testKey)
		if resp.StatusCode != c.status {
			t.Fatalf("%s %s: %d", c.method, c.path, resp.StatusCode)
		}
		if cv.count() != before+1 {
			t.Fatalf("%s %s: no violation", c.method, c.path)
		}
	}
}
