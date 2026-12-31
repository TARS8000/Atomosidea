package edge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 引っ越し（Docs/AuroraLoginMove.md 6.6）：古い版の相手と混ざっても点数にならないこと。
//   - 受ける側（鯖C・鯖A として）：相手の版をまだ知らなければ、結果・許可の確かめを受けない（503。core に届かない）。
//     login_move を名乗らない相手には、応答から証明の鎖・予約中の知らせ・引っ越し先を落とし、理由 moved を revoked にする。
//   - 送る側：login_move を名乗らない相手には、引っ越しの要求（purpose・to_sub）と login/moves を送らない（403 remote_no_move）。
func TestLoginMoveServeOldAndNewPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	var mu sync.Mutex
	coreStatus, coreResp, hits := 200, "", 0
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		hits++
		st, body := coreStatus, coreResp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		fmt.Fprint(w, body)
	})
	setCore := func(st int, body string) {
		mu.Lock()
		coreStatus, coreResp = st, body
		mu.Unlock()
	}
	send := func(method, path, body string) (int, string) {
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
		return resp.StatusCode, string(data)
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	cert1 := "auroramove1.eyJ2IjoxfQ.c2ln"
	approved := `{"state":"approved","assertion":"auroralogin1.x.y","moves":["` + cert1 + `"]}`
	moved := `{"active":false,"reason":"moved","moved_to":"` + b.id.NodeID + `"}`
	moving := `{"active":true,"moving":{"to_name":"C","at":1800000000}}`

	// まだ相手の版を知らない：結果・許可の確かめは 503（core に届かない）。要求そのもの（POST）は受ける
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 503 || !strings.Contains(body, "busy") || hits != 0 {
		t.Fatalf("unknown version: %d %s hits=%d", st, body, hits)
	}
	setCore(201, `{"state":"pending"}`)
	if st, body := send("POST", "/aurora/v1/login/requests", loginReqBody(b)); st != 201 {
		t.Fatalf("post before heard: %d %s", st, body)
	}

	// 古い版（login_move を名乗らない）：鎖・知らせ・引っ越し先を落とす
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "old", Login: true})
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || body != `{"state":"approved","assertion":"auroralogin1.x.y"}` {
		t.Fatalf("old approved: %d %s", st, body)
	}
	setCore(200, moved)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != `{"active":false,"reason":"revoked"}` {
		t.Fatalf("old moved: %d %s", st, body)
	}
	setCore(200, moving)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != `{"active":true}` {
		t.Fatalf("old moving: %d %s", st, body)
	}

	// 新しい版：そのまま
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "new", Login: true, LoginMove: true})
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || !strings.Contains(body, cert1) {
		t.Fatalf("new approved: %d %s", st, body)
	}
	setCore(200, moved)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || !strings.Contains(body, `"reason":"moved"`) || !strings.Contains(body, b.id.NodeID) {
		t.Fatalf("new moved: %d %s", st, body)
	}
	// 引っ越しの要求と証明の受け取りの口
	setCore(201, `{"state":"pending"}`)
	moveReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"move","to_sub":"`+loginRID+`"}`, 1)
	if st, body := send("POST", "/aurora/v1/login/requests", moveReq); st != 201 {
		t.Fatalf("move request: %d %s", st, body)
	}
	setCore(200, `{"state":"done","chain":["`+cert1+`"]}`)
	if st, body := send("GET", "/aurora/v1/login/moves/"+loginRID, ""); st != 200 || !strings.Contains(body, cert1) {
		t.Fatalf("moves: %d %s", st, body)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored: %v", ks)
	}
}

func TestLoginMoveRelayOnlyToNewPeers(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			w.WriteHeader(201)
			fmt.Fprint(w, `{"state":"pending"}`)
			return
		}
		fmt.Fprint(w, `{"state":"waiting","at":1800000000}`)
	})
	moveReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"move","to_sub":"`+loginRID+`"}`, 1)
	movesPath := "/internal/v1/login/" + mid + "/moves/" + loginRID
	// login は名乗るが login_move を名乗らない古い版：送らない
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "old", Login: true})
	if resp, body := b.call("POST", "/internal/v1/login/"+mid+"/requests", moveReq, testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "remote_no_move") {
		t.Fatalf("move to old: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.call("GET", movesPath, "", testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "remote_no_move") {
		t.Fatalf("moves to old: %d %s", resp.StatusCode, body)
	}
	if m.hitCount("/aurora/v1/login/requests") != 0 || m.hitCount("/aurora/v1/login/moves/"+loginRID) != 0 {
		t.Fatal("sent move fields to an old peer")
	}
	// ふつうのログインの要求は今までどおり送る
	if resp, body := b.call("POST", "/internal/v1/login/"+mid+"/requests", loginReqBody(b), testKey); resp.StatusCode != 201 {
		t.Fatalf("login to old: %d %s", resp.StatusCode, body)
	}
	_, list := b.call("GET", "/internal/v1/login/peers", "", testKey)
	if !strings.Contains(string(list), `"remote_login_move":false`) {
		t.Fatalf("peers: %s", list)
	}
	// 新しい版
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "new", Login: true, LoginMove: true})
	if resp, body := b.call("POST", "/internal/v1/login/"+mid+"/requests", moveReq, testKey); resp.StatusCode != 201 {
		t.Fatalf("move to new: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.call("GET", movesPath, "", testKey); resp.StatusCode != 200 || !strings.Contains(string(body), "waiting") {
		t.Fatalf("moves to new: %d %s", resp.StatusCode, body)
	}
	_, list = b.call("GET", "/internal/v1/login/peers", "", testKey)
	if !strings.Contains(string(list), `"remote_login_move":true`) {
		t.Fatalf("peers: %s", list)
	}
	// 相手の答えの形の誤り（鎖の形・大きさ）は相手の点数（新しい版の相手は新しい形を知っているはず）
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"state":"done","chain":["notacert"]}`)
	})
	if resp, _ := b.call("GET", movesPath, "", testKey); resp.StatusCode != 502 {
		t.Fatalf("bad chain: %d", resp.StatusCode)
	}
	if ks := scored(b, mid); len(ks) != 1 {
		t.Fatalf("bad chain events: %v", ks)
	}
}

// 閉鎖の予告（Docs/AuroraLoginMove.md 6.4）：closing_at は login_close を名乗った相手にだけ渡す。
// login_move だけを名乗る相手（M3・M4 の版）・古い版には落とす（知らない項目を誤りにして、こちらの点数にするため）。
func TestLoginCloseOnlyToNewPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	closing := `{"active":true,"moving":{"to_name":"C","at":1800000000},"closing_at":1900000000}`
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprint(w, closing)
	})
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	get := func() string {
		t.Helper()
		resp, data, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/login/grants/"+loginRID+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("grant: %v %v", resp, err)
		}
		return string(data)
	}
	hb := func(move, close bool) {
		b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "v",
			Login: true, LoginMove: move, LoginClose: close})
	}
	hb(false, false)
	if got := get(); got != `{"active":true}` {
		t.Fatalf("old: %s", got)
	}
	hb(true, false)
	if got := get(); got != `{"active":true,"moving":{"to_name":"C","at":1800000000}}` {
		t.Fatalf("move only: %s", got)
	}
	hb(true, true)
	if got := get(); !strings.Contains(got, `"closing_at":1900000000`) {
		t.Fatalf("new: %s", got)
	}
	// 隔離・無効から戻した直後（次の心拍の前）は、項目を落とした答えではなく 503（M5 の見直し M-1）
	b.n.forgetRemoteShares(a.id.NodeID)
	if resp, data, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/login/grants/"+loginRID+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil || resp.StatusCode != 503 {
		t.Fatalf("after forgetting the peer: %v %s %v", resp, data, err)
	}
	hb(true, true)
	if got := get(); !strings.Contains(got, `"closing_at":1900000000`) {
		t.Fatalf("after the next heartbeat: %s", got)
	}
	// 心拍で名乗らなくなったら（版を戻した）、また落とす
	hb(true, false)
	if got := get(); strings.Contains(got, "closing_at") {
		t.Fatalf("downgraded: %s", got)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored: %v", ks)
	}
}

// 許可の確かめの name（Docs/AuroraLoginIdServer.md 1.6）：login_name を名乗った相手にだけ渡す。
// 名乗らない古い版の相手（login_move・login_close・login_multihome まで）には落とす。点数にはしない。
func TestLoginNameOnlyToNewPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprint(w, `{"active":true,"closing_at":1900000000,"name":"たろう"}`)
	})
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	get := func() string {
		t.Helper()
		resp, data, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/login/grants/"+loginRID+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("grant: %v %v", resp, err)
		}
		return string(data)
	}
	hb := func(name bool) {
		b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "v",
			Login: true, LoginMove: true, LoginClose: true, LoginMultiHome: true, LoginName: name})
	}
	hb(false)
	if got := get(); got != `{"active":true,"closing_at":1900000000}` {
		t.Fatalf("old (no login_name): %s", got)
	}
	hb(true)
	if got := get(); got != `{"active":true,"closing_at":1900000000,"name":"たろう"}` {
		t.Fatalf("new: %s", got)
	}
	// 隔離・無効から戻した直後は名乗りを忘れる（次の心拍で戻る）
	b.n.forgetRemoteShares(a.id.NodeID)
	if b.n.remoteLoginName(a.id.NodeID) {
		t.Fatal("login_name kept after forgetting the peer")
	}
	hb(true)
	if got := get(); !strings.Contains(got, `"name":"たろう"`) {
		t.Fatalf("after the next heartbeat: %s", got)
	}
	// 版を戻した（名乗らなくなった）ら、また落とす
	hb(false)
	if got := get(); strings.Contains(got, "name") {
		t.Fatalf("downgraded: %s", got)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored: %v", ks)
	}
}

// login_redirect（Docs/AuroraLoginIdServer.md 1.5）：心拍の名乗りを覚え、core への login/peers に載せる。忘れたら false。
func TestLoginRedirectRemembered(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	hb := func(on bool) {
		b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "v",
			Login: true, LoginMove: true, LoginClose: true, LoginMultiHome: true, LoginName: true, LoginRedirect: on})
	}
	peers := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		b.n.handleLoginPeers(rec)
		return rec.Body.String()
	}
	hb(false)
	if b.n.remoteLoginRedirect(a.id.NodeID) || !strings.Contains(peers(), `"remote_login_redirect":false`) {
		t.Fatalf("old peer: %s", peers())
	}
	hb(true)
	if !b.n.remoteLoginRedirect(a.id.NodeID) || !strings.Contains(peers(), `"remote_login_redirect":true`) {
		t.Fatalf("new peer: %s", peers())
	}
	b.n.forgetRemoteShares(a.id.NodeID)
	if b.n.remoteLoginRedirect(a.id.NodeID) {
		t.Fatal("login_redirect kept after forgetting the peer")
	}
}

// login_redirect を名乗るのは AURORA_LOGIN_REDIRECT=1 の鯖（ID 鯖）だけ（Docs/AuroraLoginIdServer.md 1.5.1）。
// ふつうの鯖は名乗らないので、既定のホームをふつうの鯖にした作品鯖はコードの形に落ちる。hello と心拍の両方で見る。
func TestLoginRedirectOnlyIDServer(t *testing.T) {
	fn := newFakeNet()
	id := newTestNode(t, fn, nodeOpt{name: "ID", loginRedirect: true})
	plain := newTestNode(t, fn, nodeOpt{name: "H"})
	w := newTestNode(t, fn, nodeOpt{name: "W", threshold: 1e9})
	link(id, w)
	link(plain, w)
	for _, x := range []*testNode{id, plain, w} {
		for _, y := range []*testNode{id, plain, w} {
			if x != y {
				x.updatePeer(y.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
			}
		}
	}
	for _, src := range []*testNode{id, plain} {
		_, body, err := peerRaw(t, fn, w.id.TunnelIP, certOf(t, w.id), src, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n")
		want := src == id
		if err != nil || strings.Contains(string(body), `"login_redirect":true`) != want {
			t.Fatalf("hello from %s: %v %s", src.n.cfg.NodeName, err, body)
		}
	}
	id.n.sendHeartbeats(t.Context())
	plain.n.sendHeartbeats(t.Context())
	if !w.n.remoteLoginRedirect(id.id.NodeID) || w.n.remoteLoginRedirect(plain.id.NodeID) {
		t.Fatalf("heartbeat: id=%v plain=%v", w.n.remoteLoginRedirect(id.id.NodeID), w.n.remoteLoginRedirect(plain.id.NodeID))
	}
}
