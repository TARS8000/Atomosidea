package main

// ホームを増やす（Docs/AuroraLoginMultiHome.md 3 章・13 章「増やす予約」）の、DB を使う試験。AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。
// 鯖A と鯖C を 1 つの DB で動かす：行は role と peer_node_id で分かれる。どちらとして動くか（署名の鍵・自分のノード ID・相手の一覧）は
// homeEnv.as で替え、core の代わり（relayCore）は、相手の鯖あての口をその鯖の待ち受けの関数に直に渡す。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// relayCore は core の代わり。今どちらの鯖として動いているか（cur）を覚え、相手の鯖あての requests・homes を、
// 相手の待ち受けの関数に X-Aurora-Peer = cur で渡す。key と peers は鯖ごとの答え。down の鯖には届かない（502）。
type relayCore struct {
	mu    sync.Mutex
	cur   string
	sites map[string]*homeSite
	down  map[string]bool
	busy  map[string]bool // edge の回数制限（429）を返す鯖
	hits  map[string]int
}

type homeSite struct {
	srv   testServer
	name  string
	peers []loginPeer
	web   string // 相手の login/key に載せる画面のオリジン（空なら載せない）
	// keyFail は login/key に返す失敗の状態（先頭から 1 回ずつ使う。空ならふつうに答える）
	keyFail []int
}

func (rc *relayCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/auth/v1/login/")
	rc.mu.Lock()
	cur := rc.cur
	self := rc.sites[cur]
	rc.hits[r.Method+" "+rest]++
	node, tail, _ := strings.Cut(rest, "/")
	target, known := rc.sites[node]
	down := rc.down[node]
	rc.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if rest == "peers" {
		_ = json.NewEncoder(w).Encode(map[string]any{"self": cur, "name": self.name, "peers": self.peers})
		return
	}
	if !known {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"unknown_peer"}`))
		return
	}
	if rc.isBusy(node) && tail != "key" {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
		return
	}
	if down {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"unreachable"}`))
		return
	}
	if tail == "key" {
		rc.mu.Lock()
		fail := 0
		if len(target.keyFail) > 0 {
			fail, target.keyFail = target.keyFail[0], target.keyFail[1:]
		}
		rc.mu.Unlock()
		if fail != 0 {
			w.WriteHeader(fail)
			_, _ = w.Write([]byte(`{"error":"x"}`))
			return
		}
		key := map[string]string{"kid": target.srv.kid(), "pub": target.srv.b64()}
		if target.web != "" {
			key["web_origin"] = target.web
		}
		_ = json.NewEncoder(w).Encode(key)
		return
	}
	req := httptest.NewRequest(r.Method, "/", r.Body)
	switch {
	case r.Method == http.MethodPost && tail == "requests":
		peerCreateRequest(w, req, cur)
	case strings.HasPrefix(tail, "requests/"):
		req.SetPathValue("rid", strings.TrimPrefix(tail, "requests/"))
		if r.Method == http.MethodDelete {
			peerDeleteRequest(w, req, cur)
		} else {
			peerGetRequest(w, req, cur)
		}
	case strings.HasPrefix(tail, "homes/"):
		req.SetPathValue("hid", strings.TrimPrefix(tail, "homes/"))
		peerHomeStatus(w, req, cur)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}`))
	}
}

func (rc *relayCore) isBusy(node string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.busy[node]
}

type homeEnv struct {
	t        *testing.T
	ctx      context.Context
	core     *relayCore
	a, c     testServer
	b, old   testServer
	xa, xc   uuid.UUID // 鯖A の本人・鯖C の本人
	grantB   uuid.UUID // 鯖A の本人が鯖B に出した許可
	sessions map[uuid.UUID]uuid.UUID
}

func newHomeEnv(t *testing.T) *homeEnv {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	e := &homeEnv{t: t, ctx: ctx, a: newTestServer(t, 'a'), c: newTestServer(t, 'c'), b: newTestServer(t, 'b'), old: newTestServer(t, 'o'),
		sessions: map[uuid.UUID]uuid.UUID{}}
	e.a.node, e.c.node, e.b.node, e.old.node = randomNodeID(t), randomNodeID(t), randomNodeID(t), randomNodeID(t)
	peer := func(s testServer, name string, multi bool) loginPeer {
		return loginPeer{NodeID: s.node, NodeIDDisplay: formatNodeID(s.node), Name: name, Online: true, RemoteLogin: true, RemoteLoginMove: true,
			RemoteLoginMultiHome: multi}
	}
	e.core = &relayCore{sites: map[string]*homeSite{
		e.a.node: {srv: e.a, name: "鯖A", peers: []loginPeer{peer(e.c, "鯖C", true), peer(e.b, "鯖B", true), peer(e.old, "古い鯖", false)}},
		e.c.node: {srv: e.c, name: "鯖C", peers: []loginPeer{peer(e.a, "鯖A", true), peer(e.b, "鯖B", true), peer(e.old, "古い鯖", false)}},
	}, down: map[string]bool{}, busy: map[string]bool{}, hits: map[string]int{}}
	srv := httptest.NewServer(e.core)
	t.Cleanup(srv.Close)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute,
		reauth: 10 * time.Minute, codeFailUser: 5, codeFailSite: 50, startIP: 100, startHome: 100, pendingHome: 50, pendingAll: 500,
		peerPollEvery: time.Millisecond}
	for _, s := range []testServer{e.a, e.c} {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO site_backups (kind, node_id, login_kid) VALUES ('backup', $1, $2)`, s.node, s.kid()); err != nil {
			t.Fatal(err)
		}
	}
	e.xa = newLocalUser(t, ctx, "たろう@A")
	e.xc = newLocalUser(t, ctx, "たろう@C")
	e.grantB = uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)`, e.grantB, e.xa, e.b.node); err != nil {
		t.Fatal(err)
	}
	e.as(e.c)
	return e
}

// as は、これから s の鯖として動く（署名の鍵・自分のノード ID・相手の一覧）。
func (e *homeEnv) as(s testServer) {
	e.core.mu.Lock()
	e.core.cur = s.node
	e.core.mu.Unlock()
	aurora.signKey = s.priv
	resetPeersCache()
}

func (e *homeEnv) setDown(s testServer, down bool) {
	e.core.mu.Lock()
	e.core.down[s.node] = down
	e.core.mu.Unlock()
}

// call は本人のセッションつきでハンドラーを呼ぶ（確かめ直しの Google 版などでセッションを見るため）。
func (e *homeEnv) call(h gin.HandlerFunc, who uuid.UUID, body any) *httptest.ResponseRecorder {
	return callH(h, who, body)
}

func (e *homeEnv) link(user uuid.UUID) *homeLink {
	e.t.Helper()
	l, err := scanHomeLink(dbAuth.QueryRow(e.ctx, "SELECT "+homeLinkCols+" FROM auth_aurora_home_links WHERE user_id = $1 ORDER BY id DESC LIMIT 1", user))
	if err != nil || l == nil {
		e.t.Fatalf("link of %s: %v", user, err)
	}
	return l
}

// start は鯖C で増やす要求を出し、コードを返す。
func (e *homeEnv) start() string {
	e.t.Helper()
	e.as(e.c)
	w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "temp-password-1"})
	var r struct {
		Code string `json:"code"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Code == "" {
		e.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	return r.Code
}

// approve は鯖A でコードを入れて増やすを許可する。
func (e *homeEnv) approve(code string, body map[string]string) *httptest.ResponseRecorder {
	e.as(e.a)
	b := map[string]string{"code": code, "decision": "allow"}
	for k, v := range body {
		b[k] = v
	}
	return e.call(approveHandler, e.xa, b)
}

// schedule は始めて・許可して・鯖C が予約を受け取るまで進める（返すのは組の ID）。
func (e *homeEnv) schedule() uuid.UUID {
	e.t.Helper()
	code := e.start()
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		e.t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	e.as(e.c)
	if w := e.call(homeLinkPollHandler, e.xc, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "waiting") {
		e.t.Fatalf("poll: %d %s", w.Code, w.Body)
	}
	return *e.link(e.xc).Hid
}

// due は両方の行の決まる時刻を ago 前にする（3 日を待たない）。
func (e *homeEnv) due(ago time.Duration) {
	e.t.Helper()
	if _, err := dbAuth.Exec(e.ctx, `UPDATE auth_aurora_home_links SET effective_at = $3, sign_after = NULL, last_try_at = NULL
		WHERE user_id IN ($1, $2) AND state = 'waiting'`, e.xa, e.xc, time.Now().Add(-ago)); err != nil {
		e.t.Fatal(err)
	}
}

// step は s の鯖として、本人の行を 1 回進める（見回り 1 回ぶん）。
func (e *homeEnv) step(s testServer, user uuid.UUID) *homeLink {
	e.t.Helper()
	e.as(s)
	l := e.link(user)
	if l.State == "requested" {
		pollHomeRequest(e.ctx, l)
	} else {
		processHomeLink(e.ctx, l, time.Now())
	}
	return e.link(user)
}

func (e *homeEnv) pair() uuid.UUID {
	e.t.Helper()
	hid := e.schedule()
	e.due(time.Minute)
	e.step(e.a, e.xa)
	e.step(e.c, e.xc)
	if la := e.step(e.a, e.xa); !la.paired() {
		e.t.Fatalf("A not paired: %+v", la)
	}
	if lc := e.link(e.xc); !lc.paired() {
		e.t.Fatalf("C not paired: %+v", lc)
	}
	return hid
}

func TestHomeLinkFlow(t *testing.T) {
	e := newHomeEnv(t)
	// 鯖C：選べる今のホームと、始められるか
	w := e.call(homeLinkStatusHandler, e.xc, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"can_start":true`) || !strings.Contains(w.Body.String(), e.a.node) || strings.Contains(w.Body.String(), e.old.node) {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	// 確かめ直しが無いと始められない（3.5。鯖C でも必ず）
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node}); w.Code != 400 {
		t.Fatalf("start without password: %d %s", w.Code, w.Body)
	}
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "wrong"}); w.Code != 400 {
		t.Fatalf("start with a wrong password: %d %s", w.Code, w.Body)
	}
	// 古い版の鯖とは始められない
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.old.node, "password": "temp-password-1"}); w.Code != 403 {
		t.Fatalf("start with an old peer: %d %s", w.Code, w.Body)
	}
	code := e.start()
	if l := e.link(e.xc); l.State != "requested" || l.Role != "starter" || l.PeerKid != e.a.kid() {
		t.Fatalf("starter row: %+v", l)
	}
	// 2 回目の「始める」は 409（1 人 1 つ）
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "temp-password-1"}); w.Code != 403 && w.Code != 409 {
		t.Fatalf("second start: %d %s", w.Code, w.Body)
	}

	// 鯖A：コードを引くと増やす版の確かめ（必ず確かめ直す・「増やす」）
	e.as(e.a)
	w = e.call(approveLookupHandler, e.xa, map[string]string{"code": code})
	var lk struct {
		Purpose, ConfirmWord, Name string
		ReauthRequired             bool `json:"reauth_required"`
		Grants                     []map[string]any
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lk) != nil || !strings.Contains(w.Body.String(), `"purpose":"add_home"`) ||
		!strings.Contains(w.Body.String(), `"confirm_word":"増やす"`) || !lk.ReauthRequired || len(lk.Grants) != 1 {
		t.Fatalf("lookup: %d %s", w.Code, w.Body)
	}
	for name, body := range map[string]map[string]string{
		"no confirm":     {"password": "temp-password-1"},
		"move word":      {"confirm": "引っ越す", "password": "temp-password-1"},
		"no password":    {"confirm": "増やす"},
		"wrong password": {"confirm": "増やす", "password": "wrong"},
	} {
		if w := e.approve(code, body); w.Code != 400 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_home_links WHERE user_id = $1", e.xa); n != 0 {
		t.Fatal("scheduled after refused approvals")
	}
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	la := e.link(e.xa)
	if la.Role != "approver" || la.State != "waiting" || la.Hid == nil || la.AckedAt != nil || la.PeerSub == nil || *la.PeerSub != e.xc ||
		la.PeerKid != e.c.kid() {
		t.Fatalf("approver row: %+v", la)
	}
	if d := time.Until(*la.EffectiveAt); d < 71*time.Hour || d > 73*time.Hour {
		t.Fatalf("effective in %v", d)
	}
	// 鯖A の帯：鯖C がまだ予約を受け取っていない
	if v := moveNotices(e.ctx, e.xa, "local"); v["adding_home"] == nil || v["adding_home"].(gin.H)["acked"] != false {
		t.Fatalf("notice before ack: %v", v)
	}
	// 鯖C の poll：予約（hid）を受け取って waiting。すぐ鯖A の homes/{hid} を聞くので、鯖A は acked
	e.as(e.c)
	if w := e.call(homeLinkPollHandler, e.xc, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "waiting") {
		t.Fatalf("poll: %d %s", w.Code, w.Body)
	}
	lc := e.link(e.xc)
	if lc.State != "waiting" || lc.Hid == nil || *lc.Hid != *la.Hid || !lc.EffectiveAt.Equal(*la.EffectiveAt) || len(lc.Peers) != 1 || lc.Peers[0].NodeID != e.b.node {
		t.Fatalf("starter after scheduled: %+v", lc)
	}
	if la = e.link(e.xa); la.AckedAt == nil {
		t.Fatal("approver not acked")
	}
	if v := moveNotices(e.ctx, e.xa, "local"); v["adding_home"] == nil || v["adding_home"].(gin.H)["acked"] != true {
		t.Fatalf("notice after ack: %v", v)
	}
	if v := moveNotices(e.ctx, e.xc, "local"); v["adding_home"] == nil || v["adding_home"].(gin.H)["peer_name"] != "鯖A" {
		t.Fatalf("notice on C: %v", v)
	}
	// 鯖B の許可の確かめに adding_home（相手の名前と決まる時刻）
	e.as(e.a)
	if st, m := callPeer(peerGrantStatus, e.b.node, "gid", e.grantB.String()); st != 200 || m["adding_home"] == nil || m["adding_home"].(map[string]any)["to_name"] != "鯖C" {
		t.Fatalf("grant status while waiting: %d %v", st, m)
	}
	// ほかの鯖からの homes/{hid} は 404。組の相手には waiting と決まる時刻だけ（証明は無い）
	if st, _ := callPeer(peerHomeStatus, e.b.node, "hid", la.Hid.String()); st != 404 {
		t.Fatalf("homes from another peer: %d", st)
	}
	if st, m := callPeer(peerHomeStatus, e.c.node, "hid", la.Hid.String()); st != 200 || m["state"] != "waiting" || m["cert"] != nil || m["at"] == nil {
		t.Fatalf("homes while waiting: %d %v", st, m)
	}
	// 決まる前は署名しない（見回り）
	runHomeLinks(e.ctx)
	if l := e.link(e.xa); l.State != "waiting" || l.MyCert != "" {
		t.Fatalf("signed before eff: %+v", l)
	}

	// 決まる時刻：鯖A は鯖C に聞いてから署名（鯖C の証明はまだ無い）
	e.due(time.Minute)
	la = e.step(e.a, e.xa)
	if la.State != "done" || la.MyCert == "" || la.PeerCert != "" || la.paired() {
		t.Fatalf("A after eff: %+v", la)
	}
	ac, err := verifyHomeCert(la.MyCert, e.a.node, e.a.kid(), e.a.pub)
	if err != nil || ac.Act != "add" || ac.Sub != e.xa.String() || ac.To != e.c.node || ac.ToSub != e.xc.String() || ac.ToKid != e.c.kid() || ac.Hid != la.Hid.String() {
		t.Fatalf("A cert: %+v %v", ac, err)
	}
	// 組ができる前は、ログインに証明を添えない
	if c := userHomeCerts(e.ctx, e.xa); c != nil {
		t.Fatalf("certs before the pair: %v", c)
	}
	// 鯖C：鯖A の証明を受け取って確かめ、鯖A の users.id を知ってから署名する
	lc = e.step(e.c, e.xc)
	if !lc.paired() || lc.PeerCert != la.MyCert || lc.PeerSub == nil || *lc.PeerSub != e.xa {
		t.Fatalf("C after eff: %+v", lc)
	}
	cc, err := verifyHomeCert(lc.MyCert, e.c.node, e.c.kid(), e.c.pub)
	if err != nil || cc.Sub != e.xc.String() || cc.To != e.a.node || cc.ToSub != e.xa.String() || cc.ToKid != e.a.kid() || cc.Hid != ac.Hid || cc.Eff != ac.Eff {
		t.Fatalf("C cert: %+v %v", cc, err)
	}
	// 鯖A：鯖C の証明を受け取る → 組ができた
	la = e.step(e.a, e.xa)
	if !la.paired() || la.PeerCert != lc.MyCert {
		t.Fatalf("A after C signed: %+v", la)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_added' AND user_id IN ($1, $2)", e.xa, e.xc); n != 2 {
		t.Fatalf("home_added audits: %d", n)
	}
	// 一度だけの知らせ
	if v := moveNotices(e.ctx, e.xa, "local"); v["home_added"] == nil || v["adding_home"] != nil {
		t.Fatalf("notice after the pair: %v", v)
	}
	e.call(homeLinkSeenHandler, e.xa, nil)
	if v := moveNotices(e.ctx, e.xa, "local"); v["home_added"] != nil {
		t.Fatalf("notice after seen: %v", v)
	}
	// 決まったあとは何度聞いても同じ証明
	for i := 0; i < 2; i++ {
		if st, m := callPeer(peerHomeStatus, e.c.node, "hid", la.Hid.String()); st != 200 || m["state"] != "done" || m["cert"] != la.MyCert {
			t.Fatalf("homes after done: %d %v", st, m)
		}
	}

	// ログインの許可：新しい鯖B には [自分の証明, 相手の証明] を添える。古い鯖には添えない
	e.as(e.a)
	certs := userHomeCerts(e.ctx, e.xa)
	if len(certs) != 2 || certs[0] != la.MyCert || certs[1] != la.PeerCert {
		t.Fatalf("certs: %v", certs)
	}
	lp, _ := auroraLoginPeers(e.ctx)
	pb, _ := lp.find(e.b.node)
	pold, _ := lp.find(e.old.node)
	for _, tc := range []struct {
		peer  loginPeer
		homes int
	}{{pb, 2}, {pold, 0}} {
		req := putLoginRequest(t, e.ctx, tc.peer.NodeID)
		if _, err := grantAndApprove(e.ctx, e.xa, "たろう", approveTarget{req: req, peer: tc.peer, self: lp}); err != nil {
			t.Fatal(err)
		}
		st, m := callPeer(peerGetRequest, tc.peer.NodeID, "rid", req.RID)
		got, _ := m["homes"].([]any)
		if st != 200 || m["state"] != "approved" || len(got) != tc.homes {
			t.Fatalf("approved for %s: %d %v", tc.peer.Name, st, m)
		}
	}
	// 古い鯖：相手のホーム（鯖C）が許可を出していなければ注意だけ、出していれば許可させない（11 章の 10）
	if block, warn, _ := oldPeerCheck(e.ctx, e.xa, pold); block || !warn {
		t.Fatalf("old peer without the partner's grant: block=%v warn=%v", block, warn)
	}
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)`, uuid.New(), e.xc, e.old.node); err != nil {
		t.Fatal(err)
	}
	// 鯖C に届かなければ控え（予約のときと 1 日 1 回）で決める：控えは鯖C の許可が無いころのもの → 注意だけ
	e.setDown(e.c, true)
	if block, warn, _ := oldPeerCheck(e.ctx, e.xa, pold); block || !warn {
		t.Fatalf("old peer, partner unreachable, old snapshot: block=%v warn=%v", block, warn)
	}
	// 届けばその場で聞き直して止める（控えも書き直す）
	e.setDown(e.c, false)
	if block, _, _ := oldPeerCheck(e.ctx, e.xa, pold); !block {
		t.Fatal("old peer with the partner's grant: not blocked")
	}
	e.setDown(e.c, true)
	if block, _, _ := oldPeerCheck(e.ctx, e.xa, pold); !block {
		t.Fatal("old peer, partner unreachable, new snapshot: not blocked")
	}
	e.setDown(e.c, false)
	code2 := putLoginRequest(t, e.ctx, e.old.node)
	_ = code2
	if w := callH(approveLookupHandler, e.xa, map[string]string{"code": "KDPF-7QXM"}); w.Code != 403 || !strings.Contains(w.Body.String(), "古い版") {
		t.Fatalf("lookup for the old peer: %d %s", w.Code, w.Body)
	}
	if w := callH(approveHandler, e.xa, map[string]string{"code": "KDPF-7QXM", "decision": "allow", "password": "temp-password-1"}); w.Code != 403 {
		t.Fatalf("approve for the old peer: %d %s", w.Code, w.Body)
	}

	// 組のあとは 3 つ目を足せない（どちらの側でも）・引っ越せない
	e.as(e.c)
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "temp-password-1"}); w.Code != 403 || !strings.Contains(w.Body.String(), "2 つまで") {
		t.Fatalf("third home from C: %d %s", w.Code, w.Body)
	}
	e.as(e.a)
	req := putAddHomeRequest(t, e.ctx, e.c.node, uuid.NewString())
	_ = req
	if w := callH(approveLookupHandler, e.xa, map[string]string{"code": "KDPF-7QXM"}); w.Code != 403 {
		t.Fatalf("third home on A: %d %s", w.Code, w.Body)
	}
	if st, _ := loadMoveOut(e.ctx, dbAuth, e.xa); moveOutProblem(st) != homeLinkMoveText {
		t.Fatalf("move while paired: %q", moveOutProblem(st))
	}
	// 組のあとは取り消せない（外すのは H5）
	if w := e.call(homeLinkCancelHandler, e.xa, nil); w.Code != 409 {
		t.Fatalf("cancel after the pair: %d %s", w.Code, w.Body)
	}
}

// putLoginRequest は鯖B（peer）から届いたふつうのログインの要求を置く（コードは KDPF-7QXM）。
func putLoginRequest(t *testing.T, ctx context.Context, peer string) aReq {
	t.Helper()
	req := putMoveRequest(t, ctx, peer, "")
	req.Purpose, req.ToSub = "", ""
	b, _ := json.Marshal(req)
	if err := redisClient.Set(ctx, aReqKey(peer, req.RID), b, 5*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	return req
}

// putAddHomeRequest は鯖C（peer）から届いた増やす要求を置く（コードは KDPF-7QXM）。
func putAddHomeRequest(t *testing.T, ctx context.Context, peer, toSub string) aReq {
	t.Helper()
	req := putMoveRequest(t, ctx, peer, toSub)
	req.Purpose = "add_home"
	b, _ := json.Marshal(req)
	if err := redisClient.Set(ctx, aReqKey(peer, req.RID), b, 5*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	return req
}
