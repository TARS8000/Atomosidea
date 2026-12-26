package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tunnel"
)

const (
	loginRID = "0f0e0d0c-0b0a-4908-8706-050403020100"
	loginKey = `{"kid":"0123456789abcdef","pub":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`
)

// scored は相手の点数になった出来事の種類（記録だけの info は除く）。
func scored(tn *testNode, nodeID string) []monitor.Kind {
	var out []monitor.Kind
	for _, k := range tn.fmon.kinds(nodeID) {
		if k != monitor.KindInfo {
			out = append(out, k)
		}
	}
	return out
}

func loginReqBody(tn *testNode) string {
	return fmt.Sprintf(`{"v":1,"rid":%q,"code_hash":%q,"exp":%d}`, loginRID, strings.Repeat("ab", 32), tn.n.now().Unix()+300)
}

// 鯖A として受ける側（serveLogin）：ログイン共有をオンにしていない相手には 403（点数なし・core に届かない）。
// オンなら決まりの形だけを core の export に取り次ぎ（メソッド・本文・相手のノード ID）、core の応答も検査する。
// 形の違う依頼は点数にする。自動の相手はオンにできない。
func TestLoginServeConditionAndRelay(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	var mu sync.Mutex
	var got struct{ method, path, peer, body string }
	coreResp := `{"state":"pending"}`
	coreStatus := 201
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		got.method, got.path, got.peer, got.body = r.Method, r.URL.Path, r.Header.Get(protocol.HeaderPeer), string(data)
		st, body := coreStatus, coreResp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		fmt.Fprint(w, body)
	})
	send := func(method, path, body string) (*http.Response, []byte) {
		t.Helper()
		raw := method + " " + path + " HTTP/1.1\r\nHost: x\r\n"
		if body != "" {
			raw += fmt.Sprintf("Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		} else {
			raw += "\r\n"
		}
		resp, data, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, raw)
		if err != nil {
			t.Fatal(err)
		}
		return resp, data
	}

	// 既定は OFF：403、core に届かない、点数なし
	if resp, body := send("POST", "/aurora/v1/login/requests", loginReqBody(b)); resp.StatusCode != 403 || !strings.Contains(string(body), "not_shared") {
		t.Fatalf("default: %d %s", resp.StatusCode, body)
	}
	if b.core.last() != nil || len(scored(b, a.id.NodeID)) != 0 {
		t.Fatal("default: reached core or scored")
	}
	var h protocol.Hello
	_, hb := send("GET", "/aurora/v1/hello", "")
	if err := json.Unmarshal(hb, &h); err != nil || h.Login {
		t.Fatalf("hello login should be false: %s", hb)
	}

	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	_, hb = send("GET", "/aurora/v1/hello", "")
	if err := json.Unmarshal(hb, &h); err != nil || !h.Login {
		t.Fatalf("hello login should be true: %s", hb)
	}
	// 結果・許可の確かめは、相手の版（login_move）を知ってから受ける（Docs/AuroraLoginMove.md 6.6）。ここでは心拍を聞いたことにする
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "new", Login: true})
	resp, body := send("POST", "/aurora/v1/login/requests", loginReqBody(b))
	if resp.StatusCode != 201 || string(body) != `{"state":"pending"}` {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	if got.method != "POST" || got.path != "/export/v1/login/requests" || got.peer != a.id.NodeID || got.body != loginReqBody(b) {
		t.Fatalf("core got %+v", got)
	}
	coreStatus, coreResp = 200, `{"state":"approved","assertion":"auroralogin1.x.y"}`
	mu.Unlock()
	if resp, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); resp.StatusCode != 200 || !strings.Contains(string(body), "auroralogin1.x.y") {
		t.Fatalf("get: %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	coreStatus, coreResp = 204, ``
	mu.Unlock()
	if resp, _ := send("DELETE", "/aurora/v1/login/requests/"+loginRID, ""); resp.StatusCode != 204 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	// core が余計な項目を付けた・決まりにない状態：相手には渡さず 503（相手の点数にならない形）
	mu.Lock()
	coreStatus, coreResp = 200, `{"active":true,"user":"secret"}`
	mu.Unlock()
	if resp, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); resp.StatusCode != 503 || strings.Contains(string(body), "secret") {
		t.Fatalf("bad core response: %d %s", resp.StatusCode, body)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("valid requests scored: %v", ks)
	}

	// 形の違う依頼は点数にする
	cases := []struct {
		method, path, body string
		status             int
		kind               monitor.Kind
	}{
		{"POST", "/aurora/v1/login/requests", `{"v":1,"rid":"x","code_hash":"y","exp":1}`, 400, monitor.KindBadSignal},
		{"POST", "/aurora/v1/login/requests", strings.Replace(loginReqBody(b), `"v":1`, `"v":1,"user":"taro"`, 1), 400, monitor.KindBadSignal},
		{"GET", "/aurora/v1/login/users", "", 404, monitor.KindUnknownPath},
		{"GET", "/aurora/v1/login/requests/NOT-A-UUID", "", 404, monitor.KindUnknownPath},
		{"PUT", "/aurora/v1/login/key", "", 405, monitor.KindBadMethod},
		{"POST", "/aurora/v1/login/grants/" + loginRID, "{}", 405, monitor.KindBadMethod},
	}
	for _, c := range cases {
		before := len(scored(b, a.id.NodeID))
		resp, body := send(c.method, c.path, c.body)
		if resp.StatusCode != c.status {
			t.Fatalf("%s %s: %d %s", c.method, c.path, resp.StatusCode, body)
		}
		ks := scored(b, a.id.NodeID)[before:]
		if len(ks) != 1 || ks[0] != c.kind {
			t.Fatalf("%s %s: events %v want %s", c.method, c.path, ks, c.kind)
		}
	}

	// 自動の相手はオンにできない（PATCH は 400、保存も断る）
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = false })
	if err := b.st.Update(func(s *store.State) error {
		p := s.FindPeer(a.id.NodeID)
		p.Origin = store.OriginPublic
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if resp, body := b.call("PATCH", "/internal/v1/peers/"+a.id.NodeID, `{"allow_login":true}`, testKey); resp.StatusCode != 400 || !strings.Contains(string(body), "invited peer") {
		t.Fatalf("public peer allow_login: %d %s", resp.StatusCode, body)
	}
}

// 鯖B として送る側（handleLoginRelay）：こちらでオンにしていない相手には送らない。相手の応答は決まりの形だけを通し、
// 違えば invalid_response の点数にする。相手の 503 は busy（点数なし）。決まりにない形の依頼は core_violation。
func TestLoginRelayToPeer(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9, tripLimit: map[string]int{TripwireCoreViolation: 1000}})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	keyPath := "/internal/v1/login/" + mid + "/key"
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, loginKey)
	})
	if resp, body := b.call("GET", keyPath, "", testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "not_shared") {
		t.Fatalf("off: %d %s", resp.StatusCode, body)
	}
	if m.hitCount("/aurora/v1/login/key") != 0 {
		t.Fatal("sent to a peer without login sharing")
	}
	_, list := b.call("GET", "/internal/v1/login/peers", "", testKey)
	if strings.Contains(string(list), mid) {
		t.Fatalf("peer listed while off: %s", list)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	_, list = b.call("GET", "/internal/v1/login/peers", "", testKey)
	if !strings.Contains(string(list), mid) || !strings.Contains(string(list), b.id.NodeID) {
		t.Fatalf("peer not listed: %s", list)
	}
	// 相手から hello・心拍をまだ聞いていない（起動の直後）→ 届かない扱い（503）。送らない
	if resp, body := b.call("GET", keyPath, "", testKey); resp.StatusCode != 503 || !strings.Contains(string(body), "peer_unknown") {
		t.Fatalf("not heard yet: %d %s", resp.StatusCode, body)
	}
	// login を名乗らない相手（オフ・共通ログインを知らない古い版）→ 403。送らない（古い版は知らないパスとして点数にするため）
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "old"})
	if resp, body := b.call("GET", keyPath, "", testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "remote_off") {
		t.Fatalf("remote off: %d %s", resp.StatusCode, body)
	}
	if m.hitCount("/aurora/v1/login/key") != 0 {
		t.Fatal("sent to a peer that did not announce login")
	}
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "new", Login: true})
	if resp, body := b.call("GET", keyPath, "", testKey); resp.StatusCode != 200 || string(body) != loginKey {
		t.Fatalf("key: %d %s", resp.StatusCode, body)
	}
	cases := []struct {
		name    string
		method  string
		path    string
		body    string
		handler http.HandlerFunc
		status  int
		kind    monitor.Kind
	}{
		{"extra field", "GET", keyPath, "", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, strings.Replace(loginKey, `{`, `{"x":1,`, 1))
		}, 502, monitor.KindInvalidResponse},
		{"assertion without approved", "GET", "/internal/v1/login/" + mid + "/requests/" + loginRID, "", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"state":"pending","assertion":"auroralogin1.a.b"}`)
		}, 502, monitor.KindInvalidResponse},
		{"too large", "GET", "/internal/v1/login/" + mid + "/grants/" + loginRID, "", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"active":false,"reason":"`+strings.Repeat("a", 5000)+`"}`)
		}, 502, monitor.KindInvalidResponse},
		{"busy", "GET", keyPath, "", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "x", 503)
		}, 503, ""},
		{"peer error not scored", "GET", keyPath, "", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "x", 500)
		}, 502, ""},
		{"grant inactive", "GET", "/internal/v1/login/" + mid + "/grants/" + loginRID, "", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"active":false,"reason":"revoked"}`)
		}, 200, ""},
		{"post request", "POST", "/internal/v1/login/" + mid + "/requests", loginReqBody(b), func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" {
				http.Error(w, "x", 400)
				return
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"state":"pending"}`)
		}, 201, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m.set(c.handler)
			before := len(scored(b, mid))
			resp, body := b.call(c.method, c.path, c.body, testKey)
			if resp.StatusCode != c.status {
				t.Fatalf("status %d want %d: %s", resp.StatusCode, c.status, body)
			}
			ks := scored(b, mid)[before:]
			if c.kind == "" && len(ks) != 0 || c.kind != "" && (len(ks) != 1 || ks[0] != c.kind) {
				t.Fatalf("events %v want %q", ks, c.kind)
			}
		})
	}
	// 決まりにない形は core の誤り（トリップワイヤー）
	trips := b.trips[TripwireCoreViolation].count()
	for _, p := range []string{"/internal/v1/login/" + mid + "/users", "/internal/v1/login/BAD/key"} {
		if resp, _ := b.call("GET", p, "", testKey); resp.StatusCode != 400 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := b.call("DELETE", keyPath, "", testKey); resp.StatusCode != 405 {
		t.Fatalf("delete key: %d", resp.StatusCode)
	}
	if got := b.trips[TripwireCoreViolation].count() - trips; got != 3 {
		t.Fatalf("core violations %d want 3", got)
	}
}

// 救済（Docs/AuroraLoginMove.md 7.1）のための一覧：ログイン共有をオンにしている相手を隔離したら、peers から外し、
// quarantined に理由（自動か管理者か）つきで載せる。止めた（無効）・ログイン共有を外した相手は載せない。孤立中は isolated。
func TestLoginPeersQuarantined(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	type held struct {
		NodeID string `json:"node_id"`
		By     string `json:"by"`
		Kind   string `json:"kind"`
		Since  int64  `json:"since"`
	}
	type list struct {
		Peers []struct {
			NodeID string `json:"node_id"`
		} `json:"peers"`
		Quarantined []held `json:"quarantined"`
		Isolated    bool   `json:"isolated"`
		NetOK       *bool  `json:"net_ok"`
		PeerCount   *int   `json:"peer_count"`
	}
	get := func() list {
		t.Helper()
		resp, body := b.call("GET", "/internal/v1/login/peers", "", testKey)
		var l list
		if resp.StatusCode != 200 || json.Unmarshal(body, &l) != nil {
			t.Fatalf("login peers: %d %s", resp.StatusCode, body)
		}
		return l
	}
	if l := get(); len(l.Peers) != 1 || len(l.Quarantined) != 0 || l.Isolated || l.NetOK == nil || *l.NetOK || l.PeerCount == nil || *l.PeerCount != 1 {
		t.Fatalf("before (no handshake yet: net_ok=false): %+v", l)
	}
	// どれかの相手と 5 分以内に握手した → net_ok。6 分前なら false（鯖B の回線が切れて edge だけ動いている）
	b.tun.mu.Lock()
	b.tun.stats = []tunnel.PeerStats{{PublicKey: m.id.WGPub, LastHandshake: b.clock.Now().Add(-4 * time.Minute)}}
	b.tun.mu.Unlock()
	if l := get(); !*l.NetOK {
		t.Fatalf("handshake 4 min ago: %+v", l)
	}
	b.tun.mu.Lock()
	b.tun.stats[0].LastHandshake = b.clock.Now().Add(-6 * time.Minute)
	b.tun.mu.Unlock()
	if l := get(); *l.NetOK {
		t.Fatalf("handshake 6 min ago: %+v", l)
	}
	b.tun.mu.Lock()
	b.tun.stats[0].LastHandshake = b.clock.Now().Add(-time.Minute)
	b.tun.mu.Unlock()
	b.updatePeer(mid, func(p *store.Peer) {
		p.Quarantined, p.QuarantineKind, p.QuarantinedAt, p.QuarantineReason = true, kindReport, 1234, "3"+reasonReportsSuffix
	})
	l := get()
	if len(l.Peers) != 0 || len(l.Quarantined) != 1 || l.Quarantined[0] != (held{mid, "auto", kindReport, 1234}) || *l.PeerCount != 1 {
		t.Fatalf("auto quarantine (still counted as a peer): %+v", l)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.QuarantineKind = kindAdmin })
	if l := get(); len(l.Quarantined) != 1 || l.Quarantined[0].By != "admin" {
		t.Fatalf("admin quarantine: %+v", l)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.QuarantineKind = kindIsolating; p.Enabled = false })
	if l := get(); len(l.Peers) != 0 || len(l.Quarantined) != 0 || *l.PeerCount != 0 {
		t.Fatalf("disabled: %+v", l)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.Enabled = true; p.AllowLogin = false })
	if l := get(); len(l.Peers) != 0 || len(l.Quarantined) != 0 || *l.PeerCount != 1 {
		t.Fatalf("login off (still a peer): %+v", l)
	}
	// 2 つ目の相手（ログイン共有なし）も数える
	m2 := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m2.id, "M2"))
	if l := get(); *l.PeerCount != 2 {
		t.Fatalf("two peers: %+v", l)
	}
	b.updatePeer(m2.id.NodeID, func(p *store.Peer) { p.Enabled = false })
	if l := get(); *l.PeerCount != 1 {
		t.Fatalf("second peer disabled: %+v", l)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true; p.Unquarantine() })
	b.n.forceIsolated.Store(true)
	if l := get(); len(l.Peers) != 0 || len(l.Quarantined) != 0 || !l.Isolated || *l.NetOK {
		t.Fatalf("isolated: %+v", l)
	}
}
