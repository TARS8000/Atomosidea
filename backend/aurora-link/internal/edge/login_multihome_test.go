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

// 名乗らない相手からの add_home・login/homes は受けない（403 no_multihome。点数にしない。core に届かない）。版を知る前は 503。
// 許可の確かめの left は、版を知る前（忘れたあと）は revoked に変えずに 503。名乗りが変われば、その場で落とし方も変わる
// （PR #45 見直し L-1・L-5）。
func TestLoginMultiHomeServeFromOldPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	var mu sync.Mutex
	hits := 0
	coreBody := `{"state":"pending"}`
	coreStatus := 201
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		hits++
		st, body := coreStatus, coreBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		fmt.Fprint(w, body)
	})
	setCore := func(st int, body string) {
		mu.Lock()
		coreStatus, coreBody = st, body
		mu.Unlock()
	}
	hitCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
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
	addReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"add_home","to_sub":"`+loginRID+`"}`, 1)
	homes := "/aurora/v1/login/homes/" + loginRID

	// 版を知る前：503（core に届かない）
	if st, body := send("POST", "/aurora/v1/login/requests", addReq); st != 503 || !strings.Contains(body, "busy") {
		t.Fatalf("add_home before heard: %d %s", st, body)
	}
	if st, body := send("GET", homes, ""); st != 503 || !strings.Contains(body, "busy") {
		t.Fatalf("homes before heard: %d %s", st, body)
	}
	// 名乗らない（login_move だけ・古い版・login_move の無い login_multihome）：403、core に届かない
	for _, c := range [][2]bool{{true, false}, {false, false}, {false, true}} {
		hb(c[0], c[1])
		if st, body := send("POST", "/aurora/v1/login/requests", addReq); st != 403 || !strings.Contains(body, "no_multihome") {
			t.Fatalf("%v add_home: %d %s", c, st, body)
		}
		if st, body := send("GET", homes, ""); st != 403 || !strings.Contains(body, "no_multihome") {
			t.Fatalf("%v homes: %d %s", c, st, body)
		}
	}
	if hitCount() != 0 {
		t.Fatalf("core hit %d times", hitCount())
	}
	// ふつうのログイン・引っ越しの要求は名乗らなくても受ける
	hb(true, false)
	moveReq := strings.Replace(loginReqBody(b), `}`, `,"purpose":"move","to_sub":"`+loginRID+`"}`, 1)
	for _, body := range []string{loginReqBody(b), moveReq} {
		if st, out := send("POST", "/aurora/v1/login/requests", body); st != 201 {
			t.Fatalf("login/move from move-only peer: %d %s", st, out)
		}
	}

	// 許可の確かめの left：名乗りが true → false → true と変わるたびに落とし方が変わる
	left := `{"active":false,"reason":"left","hid":"` + loginRID + `"}`
	setCore(200, left)
	for _, c := range []struct {
		multi bool
		want  string
	}{{true, left}, {false, `{"active":false,"reason":"revoked"}`}, {true, left}} {
		hb(true, c.multi)
		if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != c.want {
			t.Fatalf("multi=%v left: %d %s", c.multi, st, body)
		}
	}
	// 忘れたあと（次の心拍の前）は revoked にせず 503
	b.n.forgetRemoteShares(a.id.NodeID)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 503 || strings.Contains(body, "revoked") {
		t.Fatalf("left after forgetting: %d %s", st, body)
	}
	hb(true, true)
	if st, body := send("GET", "/aurora/v1/login/grants/"+loginRID, ""); st != 200 || body != left {
		t.Fatalf("left after the next heartbeat: %d %s", st, body)
	}
	if ks := scored(b, a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored: %v", ks)
	}
}

// 相手から読む応答の上限は、相手の名乗りで 16・8・4 KiB（PR #45 見直し L-2・L-5）。超えたら 502 と相手の点数。
func TestLoginRelayResponseLimitByVersion(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.AllowLogin = true })
	mc := protocol.MoveCertPrefix + strings.Repeat("m", protocol.MaxMoveCertLen-len(protocol.MoveCertPrefix)-4) + ".sig"
	hc := protocol.HomeCertPrefix + strings.Repeat("h", protocol.MaxHomeCertLen-len(protocol.HomeCertPrefix)-4) + ".sig"
	// 正しい形で約 9.3 KiB（ログインの証明 2 KiB・鎖 4 つ・ホームの証明 1 つ）
	mid9k := `{"state":"approved","assertion":"` + strings.Repeat("a", protocol.MaxAssertionLen) + `","moves":["` + strings.Join([]string{mc, mc, mc, mc}, `","`) + `"],"homes":["` + hc + `"]}`
	// いちばん大きい正しい形（ホームの証明 5 つ。約 13.3 KiB）
	max13k := strings.Replace(mid9k, `"homes":["`+hc+`"]`, `"homes":["`+strings.Join([]string{hc, hc, hc, hc, hc}, `","`)+`"]`, 1)
	// 正しい形のまま 16 KiB を超える（JSON の空白で伸ばす。大きさの検査だけで弾くことを確かめる。PR #45 再見直し L2-3）
	over := max13k[:len(max13k)-1] + strings.Repeat(" ", protocol.MaxLoginRespBytes-len(max13k)+2) + "}"
	if _, err := protocol.CleanLoginResponse(protocol.LoginRoute{Kind: protocol.LoginRequest, ID: loginRID}, "GET", 200, []byte(max13k+strings.Repeat(" ", 100))); err != nil {
		t.Fatalf("padded valid response: %v", err)
	}
	if len(mid9k) <= protocol.MaxLoginRespBytesV2 || len(max13k) > protocol.MaxLoginRespBytes || len(over) <= protocol.MaxLoginRespBytes {
		t.Fatalf("sizes %d %d %d", len(mid9k), len(max13k), len(over))
	}
	var mu sync.Mutex
	resp := ""
	m.set(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := resp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})
	get := func(body string) int {
		t.Helper()
		mu.Lock()
		resp = body
		mu.Unlock()
		r, _ := b.call("GET", "/internal/v1/login/"+mid+"/requests/"+loginRID, "", testKey)
		return r.StatusCode
	}
	hb := func(move, multi bool) {
		b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Version: "v", Login: true, LoginMove: move, LoginMultiHome: multi})
	}
	hb(true, true)
	for _, body := range []string{mid9k, max13k} {
		if st := get(body); st != 200 {
			t.Fatalf("multihome peer, %d bytes: %d", len(body), st)
		}
	}
	if ks := scored(b, mid); len(ks) != 0 {
		t.Fatalf("scored for valid responses: %v", ks)
	}
	if st := get(over); st != 502 {
		t.Fatalf("over 16 KiB: %d", st)
	}
	if ks := scored(b, mid); len(ks) != 1 {
		t.Fatalf("over 16 KiB events: %v", ks)
	}
	tooLarge := func() int {
		n := 0
		for _, e := range b.fmon.Events(100) {
			if e.NodeID == mid && strings.Contains(e.Detail, "too large for the peer's version") {
				n++
			}
		}
		return n
	}
	if tooLarge() != 1 {
		t.Fatal("over 16 KiB should be scored as too large (not as a bad shape)")
	}
	// 決まりにない状態（500）は、大きくても点数にしない（PR #45 再見直し L2-1）
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, strings.Repeat("e", 6000))
	})
	hb(false, false)
	if r, _ := b.call("GET", "/internal/v1/login/"+mid+"/requests/"+loginRID, "", testKey); r.StatusCode != 502 {
		t.Fatalf("big 500: %d", r.StatusCode)
	}
	if ks := scored(b, mid); len(ks) != 1 {
		t.Fatalf("big 500 scored: %v", ks)
	}
	m.set(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := resp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})
	// login_move だけの相手は 8 KiB まで
	hb(true, false)
	if st := get(`{"state":"approved","assertion":"a","moves":["` + mc + `"]}`); st != 200 {
		t.Fatalf("move-only small: %d", st)
	}
	if st := get(mid9k); st != 502 {
		t.Fatalf("move-only over 8 KiB: %d", st)
	}
	if tooLarge() != 2 {
		t.Fatalf("move-only over 8 KiB should be scored as too large for the version")
	}
	// 古い版は 4 KiB まで
	hb(false, false)
	if st := get(`{"state":"approved","assertion":"` + strings.Repeat("a", protocol.MaxAssertionLen) + `","moves":["` + mc + `","` + mc + `"]}`); st != 502 {
		t.Fatalf("old over 4 KiB: %d", st)
	}
	if ks := scored(b, mid); len(ks) != 3 || tooLarge() != 3 {
		t.Fatalf("events: %v %d", ks, tooLarge())
	}
}
