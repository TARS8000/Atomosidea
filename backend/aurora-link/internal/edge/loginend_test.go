package edge

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// coreGot は fake core が受けた依頼のうち、method・path の合うものの X-Aurora-Peer を返す。
func coreGot(c *fakeCore, method, path string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.reqs {
		if r.Method == method && r.URL.Path == path {
			out = append(out, r.Header.Get(protocol.HeaderPeer))
		}
	}
	return out
}

func waitLoginEnd(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasKind(tn *testNode, nodeID string, k monitor.Kind) bool {
	for _, got := range tn.fmon.kinds(nodeID) {
		if got == k {
			return true
		}
	}
	return false
}

// 相手を隔離するとき：外す前に、login を名乗った相手へ DELETE login/sessions を送り、
// この鯖の auth-service（core の export）にも、その相手を家にする人のセッションを消させる（Docs/AuroraLogin.md 5.1）。
func TestLoginEndOnQuarantine(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "new", Login: true})
	m.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/aurora/v1/login/sessions" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "x", 404)
	})
	b.core.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	b.n.quarantine(mid, "test", kindAdmin, false)
	waitLoginEnd(t, "peer told", func() bool { return m.hitCount("/aurora/v1/login/sessions") == 1 })
	waitLoginEnd(t, "local end", func() bool { return len(coreGot(b.core, "DELETE", "/export/v1/login/sessions")) == 1 })
	if got := coreGot(b.core, "DELETE", "/export/v1/login/sessions"); got[0] != mid {
		t.Fatalf("local end for %v, want %s", got, mid)
	}
	waitLoginEnd(t, "login_end event", func() bool { return hasKind(b, mid, monitor.KindLoginEnd) })
}

// login を名乗らない相手（オフ・古い版）には送らない。この鯖でログイン共有がオフなら、こちらの auth-service にも頼まない。
// 相手が自分で孤立化を知らせてきたときも、相手には送らない（こちらの人のログインは切る）。
func TestLoginEndNotSentWithoutLogin(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	b.core.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	// 古い版：login を名乗らない。こちらはオン → 相手には送らず、こちらだけ切る
	old := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(old.id, "old"))
	b.updatePeer(old.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	b.n.handleSignal(b.peer(old.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: old.id.NodeID, Status: "ok", Version: "old"})
	b.n.quarantine(old.id.NodeID, "test", kindAdmin, false)
	waitLoginEnd(t, "local end", func() bool { return len(coreGot(b.core, "DELETE", "/export/v1/login/sessions")) == 1 })
	if old.hitCount("/aurora/v1/login/sessions") != 0 {
		t.Fatal("sent to a peer that did not announce login")
	}

	// こちらでオフ・相手もオフ：どちらにも何もしない
	off := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(off.id, "off"))
	b.n.quarantine(off.id.NodeID, "test", kindAdmin, false)
	time.Sleep(100 * time.Millisecond)
	if off.hitCount("/aurora/v1/login/sessions") != 0 || len(coreGot(b.core, "DELETE", "/export/v1/login/sessions")) != 1 {
		t.Fatal("login end without login sharing")
	}

	// 相手が孤立化を知らせてきた：相手には送らない（こちらの人のログインは切る）
	iso := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(iso.id, "iso"))
	b.updatePeer(iso.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	b.n.handleSignal(b.peer(iso.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: iso.id.NodeID, Status: "ok", Version: "new", Login: true})
	b.n.handleSignal(b.peer(iso.id.NodeID), protocol.Signal{Type: protocol.SignalIsolating, NodeID: iso.id.NodeID, Status: protocol.StatusIsolating, Reason: "x"})
	waitLoginEnd(t, "local end (isolating)", func() bool { return len(coreGot(b.core, "DELETE", "/export/v1/login/sessions")) == 2 })
	if iso.hitCount("/aurora/v1/login/sessions") != 0 {
		t.Fatal("sent to an isolating peer")
	}
}

// 相手に届かなければ少し送り直し、それでも駄目なら login_end_failed を残す。
func TestLoginEndRetryAndFailure(t *testing.T) {
	tries, waits := loginEndTries, loginEndWaits
	loginEndWaits = []time.Duration{10 * time.Millisecond}
	t.Cleanup(func() { loginEndTries, loginEndWaits = tries, waits })
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "new", Login: true})
	m.set(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 503) })
	b.n.quarantine(mid, "test", kindAdmin, false)
	waitLoginEnd(t, "failed event", func() bool { return hasKind(b, mid, monitor.KindLoginEndFailed) })
	if n := m.hitCount("/aurora/v1/login/sessions"); n != loginEndTries {
		t.Fatalf("tries = %d, want %d", n, loginEndTries)
	}
}

// 管理者の停止・削除：外す前に相手へ送る（送り終わってから応答する）。
func TestLoginEndOnDisableAndDelete(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	b.core.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for i, op := range []string{"disable", "delete"} {
		m := newEvilPeer(t, fn, nil)
		b.addPeer(peerRecord(m.id, op))
		mid := m.id.NodeID
		b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
		b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "new", Login: true})
		m.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
		var resp *http.Response
		if op == "disable" {
			resp, _ = b.call("PATCH", "/internal/v1/peers/"+mid, `{"enabled":false}`, testKey)
		} else {
			resp, _ = b.call("DELETE", "/internal/v1/peers/"+mid, "", testKey)
		}
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d", op, resp.StatusCode)
		}
		if m.hitCount("/aurora/v1/login/sessions") != 1 {
			t.Fatalf("%s: peer not told before the response", op)
		}
		if got := coreGot(b.core, "DELETE", "/export/v1/login/sessions"); len(got) != i+1 || got[i] != mid {
			t.Fatalf("%s: local end %v", op, got)
		}
	}
}

// 受ける側：login/sessions は、こちらでログイン共有がオンの相手からだけ、送り手のノード ID を付けて core に渡す。
// core・auth-service から相手へ送らせることはできない（edge が自分で送る）。
func TestLoginEndReceiveAndRelayGuard(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9, tripLimit: map[string]int{TripwireCoreViolation: 1000}})
	link(a, b)
	cert := certOf(t, a.id)
	b.core.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	send := func() *http.Response {
		t.Helper()
		resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "DELETE /aurora/v1/login/sessions HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := send(); resp.StatusCode != 403 || len(coreGot(b.core, "DELETE", "/export/v1/login/sessions")) != 0 {
		t.Fatalf("off: %d", resp.StatusCode)
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	if resp := send(); resp.StatusCode != 204 {
		t.Fatalf("on: %d", resp.StatusCode)
	}
	if got := coreGot(b.core, "DELETE", "/export/v1/login/sessions"); len(got) != 1 || got[0] != a.id.NodeID {
		t.Fatalf("core got %v, want the sender %s", got, a.id.NodeID)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored: %v", ks)
	}
	if resp, body := b.call("DELETE", "/internal/v1/login/"+a.id.NodeID+"/sessions", "", testKey); resp.StatusCode != 400 || !strings.Contains(string(body), "bad_path") {
		t.Fatalf("relay: %d %s", resp.StatusCode, body)
	}
}
