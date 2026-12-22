package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// ホームを増やす（Docs/AuroraLoginMultiHome.md 7.7）：古い版の相手と混ざっても点数にならないこと。
//   - 心拍・hello で login_multihome を名乗り、受けた側は覚える（login_move を名乗らない相手は、名乗っても知らないものとする）。
//   - 受ける側：名乗らない相手には、応答からホームの証明・増やす予約の知らせを落とし、理由 left を revoked にする。
//   - 送る側：名乗らない相手には、増やす要求（purpose add_home）と login/homes を送らない（403 remote_no_multihome）。
//     相手の版を知る前は 503。
func TestLoginMultiHomeFlagInHeartbeatAndHello(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	if b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatal("multihome before heartbeat")
	}
	a.n.sendHeartbeats(context.Background())
	if !b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatal("heartbeat did not carry login_multihome")
	}
	// login_move を名乗らない心拍の login_multihome は信じない（7.7。login_multihome は login_move を前提にする）
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: protocol.StatusOK, LoginMultiHome: true})
	if b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatal("login_multihome without login_move")
	}
	// 名乗らない心拍で忘れる（版を戻した）
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: protocol.StatusOK, LoginMove: true})
	if b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatal("heartbeat without login_multihome kept the flag")
	}
	resp, body := b.call("GET", "/internal/v1/fetch/"+a.id.NodeID+"/hello", "", testKey)
	var h protocol.Hello
	_ = json.Unmarshal(body, &h)
	if resp.StatusCode != 200 || !h.LoginMultiHome || !h.LoginMove || !b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatalf("hello: %d %+v", resp.StatusCode, h)
	}
	// 隔離・無効にしたら忘れる
	b.n.forgetRemoteShares(a.id.NodeID)
	if b.n.remoteLoginMultiHome(a.id.NodeID) {
		t.Fatal("forgetRemoteShares kept login_multihome")
	}
}

func TestLoginMultiHomeServeOldAndNewPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	var mu sync.Mutex
	coreStatus, coreResp, lastPath := 200, "", ""
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		lastPath = r.URL.Path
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
	hb := func(move, multi bool) {
		b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "v",
			Login: true, LoginMove: move, LoginClose: move, LoginMultiHome: multi})
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	hc := protocol.HomeCertPrefix + "eyJ2IjoxfQ.c2ln"
	mc := "auroramove1.eyJ2IjoxfQ.c2ln"
	approved := `{"state":"approved","assertion":"auroralogin1.x.y","moves":["` + mc + `"],"homes":["` + hc + `","` + hc + `"]}`
	left := `{"active":false,"reason":"left"}`
	adding := `{"active":true,"adding_home":{"to_name":"C","at":1800000000}}`
	homeDone := `{"state":"done","cert":"` + hc + `"}`

	// login_move だけの版（M3〜M5）：ホームの証明・予約の知らせを落とし、left は revoked
	hb(true, false)
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || body != `{"state":"approved","assertion":"auroralogin1.x.y","moves":["`+mc+`"]}` {
		t.Fatalf("move-only approved: %d %s", st, body)
	}
	setCore(200, left)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != `{"active":false,"reason":"revoked"}` {
		t.Fatalf("move-only left: %d %s", st, body)
	}
	setCore(200, adding)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != `{"active":true}` {
		t.Fatalf("move-only adding: %d %s", st, body)
	}
	// 増やす予約を名乗らない相手に返そうとしたら返さない（503。core の誤り）
	setCore(200, `{"state":"scheduled","hid":"`+loginRID+`","at":1800000000}`)
	if st, _ := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 503 {
		t.Fatalf("add_home schedule to old peer: %d", st)
	}
	// 古い版（login_move も名乗らない）：引っ越しの項目も落とす
	hb(false, false)
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || body != `{"state":"approved","assertion":"auroralogin1.x.y"}` {
		t.Fatalf("old approved: %d %s", st, body)
	}
	setCore(200, left)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != `{"active":false,"reason":"revoked"}` {
		t.Fatalf("old left: %d %s", st, body)
	}
	// login_multihome だけ名乗って login_move を名乗らない：知らないものとして落とす
	hb(false, true)
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || body != `{"state":"approved","assertion":"auroralogin1.x.y"}` {
		t.Fatalf("multihome without move: %d %s", st, body)
	}

	// 新しい版：そのまま
	hb(true, true)
	setCore(200, approved)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || strings.Count(body, hc) != 2 || !strings.Contains(body, mc) {
		t.Fatalf("new approved: %d %s", st, body)
	}
	setCore(200, left)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != left {
		t.Fatalf("new left: %d %s", st, body)
	}
	setCore(200, adding)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != adding {
		t.Fatalf("new adding: %d %s", st, body)
	}
	setCore(200, `{"state":"scheduled","hid":"`+loginRID+`","at":1800000000}`)
	if st, body := send("GET", "/aurora/v1/login/requests/"+loginRID, ""); st != 200 || !strings.Contains(body, `"hid":"`+loginRID+`"`) {
		t.Fatalf("new add_home schedule: %d %s", st, body)
	}
	// 増やす要求と login/homes の口（core の export に取り次ぐ。組の相手かは auth-service が見る）
	setCore(201, `{"state":"pending"}`)
	addReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"add_home","to_sub":"`+loginRID+`"}`, 1)
	if st, body := send("POST", "/aurora/v1/login/requests", addReq); st != 201 {
		t.Fatalf("add_home request: %d %s", st, body)
	}
	setCore(200, homeDone)
	if st, body := send("GET", "/aurora/v1/login/homes/"+loginRID, ""); st != 200 || body != homeDone {
		t.Fatalf("homes: %d %s", st, body)
	}
	mu.Lock()
	if lastPath != "/export/v1/login/homes/"+loginRID {
		t.Fatalf("core path %s", lastPath)
	}
	mu.Unlock()
	setCore(404, `{"error":"not_found"}`)
	if st, body := send("GET", "/aurora/v1/login/homes/"+loginRID, ""); st != 404 || !strings.Contains(body, "not_found") {
		t.Fatalf("homes 404: %d %s", st, body)
	}
	// core の形の誤り（外す証明の無い left）は返さない（相手の点数にもしない）
	setCore(200, `{"state":"left","cert":"`+hc+`"}`)
	if st, _ := send("GET", "/aurora/v1/login/homes/"+loginRID, ""); st != 503 {
		t.Fatalf("bad core homes: %d", st)
	}
	// login/homes は POST・DELETE を受けない（点数）
	if st, _ := send("DELETE", "/aurora/v1/login/homes/"+loginRID, ""); st != 405 {
		t.Fatalf("homes delete: %d", st)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 1 {
		t.Fatalf("scored: %v", ks)
	}
}

// login/homes は相手ごとに 1 秒 1 回・最大 10 回（7.7）。
func TestLoginHomesRateLimit(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"state":"cancelled"}`)
	})
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowLogin = true })
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: "ok", Version: "v",
		Login: true, LoginMove: true, LoginMultiHome: true})
	ok, limited := 0, 0
	for range 14 {
		resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/login/homes/"+loginRID+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		switch resp.StatusCode {
		case 200:
			ok++
		case 429:
			limited++
		default:
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	if ok < 10 || ok > 11 || limited == 0 {
		t.Fatalf("ok=%d limited=%d", ok, limited)
	}
}

func TestLoginMultiHomeRelayOnlyToNewPeers(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	hc := protocol.HomeCertPrefix + "eyJ2IjoxfQ.c2ln"
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			w.WriteHeader(201)
			fmt.Fprint(w, `{"state":"pending"}`)
			return
		}
		fmt.Fprint(w, `{"state":"done","cert":"`+hc+`"}`)
	})
	addReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"add_home","to_sub":"`+loginRID+`"}`, 1)
	moveReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"move","to_sub":"`+loginRID+`"}`, 1)
	reqPath := "/internal/v1/login/" + mid + "/requests"
	homesPath := "/internal/v1/login/" + mid + "/homes/" + loginRID
	hb := func(move, multi bool) {
		b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "v", Login: true, LoginMove: move, LoginMultiHome: multi})
	}
	// 相手の版を知る前は 503（届かない扱い。送らない）
	if resp, body := b.call("GET", homesPath, "", testKey); resp.StatusCode != 503 || !strings.Contains(string(body), "peer_unknown") {
		t.Fatalf("homes before heard: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.call("POST", reqPath, addReq, testKey); resp.StatusCode != 503 {
		t.Fatalf("add_home before heard: %d %s", resp.StatusCode, body)
	}
	// login_move だけの版・古い版・login_move の無い login_multihome：送らない
	for _, c := range [][2]bool{{true, false}, {false, false}, {false, true}} {
		hb(c[0], c[1])
		if resp, body := b.call("POST", reqPath, addReq, testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "remote_no_multihome") {
			t.Fatalf("%v add_home: %d %s", c, resp.StatusCode, body)
		}
		if resp, body := b.call("GET", homesPath, "", testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "remote_no_multihome") {
			t.Fatalf("%v homes: %d %s", c, resp.StatusCode, body)
		}
		_, list := b.call("GET", "/internal/v1/login/peers", "", testKey)
		if !strings.Contains(string(list), `"remote_login_multihome":false`) {
			t.Fatalf("%v peers: %s", c, list)
		}
	}
	if m.hitCount("/aurora/v1/login/requests") != 0 || m.hitCount("/aurora/v1/login/homes/"+loginRID) != 0 {
		t.Fatal("sent multihome fields to an old peer")
	}
	// login_move だけの版にも、引っ越しの要求とふつうのログインは今までどおり送る
	hb(true, false)
	if resp, body := b.call("POST", reqPath, moveReq, testKey); resp.StatusCode != 201 {
		t.Fatalf("move to move-only: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.call("POST", reqPath, loginReqBody(b), testKey); resp.StatusCode != 201 {
		t.Fatalf("login to move-only: %d %s", resp.StatusCode, body)
	}
	// 新しい版
	hb(true, true)
	if resp, body := b.call("POST", reqPath, addReq, testKey); resp.StatusCode != 201 {
		t.Fatalf("add_home to new: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.call("GET", homesPath, "", testKey); resp.StatusCode != 200 || !strings.Contains(string(body), hc) {
		t.Fatalf("homes to new: %d %s", resp.StatusCode, body)
	}
	_, list := b.call("GET", "/internal/v1/login/peers", "", testKey)
	if !strings.Contains(string(list), `"remote_login_multihome":true`) {
		t.Fatalf("peers: %s", list)
	}
	if b.call2xxMethod(t, "POST", homesPath) {
		t.Fatal("POST homes accepted")
	}
	// 相手の答えの形の誤り（証明の頭・6 つ以上）は相手の点数
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/homes/") {
			fmt.Fprint(w, `{"state":"done","cert":"auroramove1.a.b"}`)
			return
		}
		fmt.Fprint(w, `{"state":"approved","assertion":"a","homes":["`+strings.Repeat(hc+`","`, 5)+hc+`"]}`)
	})
	if resp, _ := b.call("GET", homesPath, "", testKey); resp.StatusCode != 502 {
		t.Fatalf("bad homes cert: %d", resp.StatusCode)
	}
	if resp, _ := b.call("GET", "/internal/v1/login/"+mid+"/requests/"+loginRID, "", testKey); resp.StatusCode != 502 {
		t.Fatalf("six homes: %d", resp.StatusCode)
	}
	if ks := scored(b, mid); len(ks) != 2 {
		t.Fatalf("bad homes events: %v", ks)
	}
}

// call2xxMethod は内部 API に本文なしで送り、2xx だったか。
func (tn *testNode) call2xxMethod(t *testing.T, method, path string) bool {
	t.Helper()
	resp, _ := tn.call(method, path, "", testKey)
	return resp.StatusCode/100 == 2
}
