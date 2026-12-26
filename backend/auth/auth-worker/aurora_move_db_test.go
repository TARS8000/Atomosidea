package main

// 引っ越しの、DB を使う試験（Docs/AuroraLoginMove.md 11 章の「予約」「付け替え」）。AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// fakeCore は core の /auth/v1/login/... の代わり。peers と、パスごとの答えを返す。
type fakeCore struct {
	mu      sync.Mutex
	self    string
	peers   []loginPeer
	quar    *[]heldLoginPeer // nil なら古い edge（quarantined を送らない）
	isol    bool
	answers map[string]fakeAnswer // "GET <node>/moves/<mid>" など
	hits    map[string]int
}

type fakeAnswer struct {
	status int
	body   string
}

func newFakeCore(self string, peers ...loginPeer) *fakeCore {
	return &fakeCore{self: self, peers: peers, answers: map[string]fakeAnswer{}, hits: map[string]int{}}
}

func (f *fakeCore) set(key string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[key] = fakeAnswer{status, body}
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/auth/v1/login/")
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + rest
	f.hits[key]++
	if rest == "peers" {
		m := map[string]any{"self": f.self, "peers": f.peers, "isolated": f.isol}
		if f.quar != nil {
			m["quarantined"] = *f.quar
		}
		_ = json.NewEncoder(w).Encode(m)
		return
	}
	a, ok := f.answers[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}`))
		return
	}
	w.WriteHeader(a.status)
	_, _ = w.Write([]byte(a.body))
}

func resetPeersCache() {
	peersCache.Lock()
	peersCache.at = time.Time{}
	peersCache.Unlock()
}

// callH はハンドラーを 1 回呼ぶ（JWT の代わりに userUUID を入れる）。
func callH(h gin.HandlerFunc, who uuid.UUID, body any, params ...gin.Param) *httptest.ResponseRecorder {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set("userUUID", who)
	h(c)
	c.Writer.WriteHeaderNow()
	return w
}

// callPeer は鯖どうしの口を 1 回呼ぶ（X-Aurora-Peer の代わりに peer を渡す）。
func callPeer(h func(http.ResponseWriter, *http.Request, string), peer, name, value string) (int, map[string]any) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.SetPathValue(name, value)
	h(w, r, peer)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

func newLocalUser(t *testing.T, ctx context.Context, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider, password_hash) VALUES ($1, $2, $3, 'local', $4)`,
		id, name, randomLoginID(t, "mv"), testHash(t)); err != nil {
		t.Fatal(err)
	}
	return id
}

func scalar[T any](t *testing.T, ctx context.Context, q string, args ...any) T {
	t.Helper()
	var v T
	if err := dbAuth.QueryRow(ctx, q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// putMoveRequest は鯖C から届いた引っ越しの要求を、鯖A の Redis に置く（コードは KDPF-7QXM）。
func putMoveRequest(t *testing.T, ctx context.Context, peer, toSub string) aReq {
	t.Helper()
	code, _ := normalizeLoginCode("KDPF-7QXM")
	req := aReq{Peer: peer, RID: uuid.NewString(), CodeHash: loginCodeHash(code), State: "pending", Created: time.Now().Unix(),
		Exp: time.Now().Add(5 * time.Minute).Unix(), Purpose: "move", ToSub: toSub}
	b, _ := json.Marshal(req)
	ref, _ := json.Marshal(map[string]string{"peer": peer, "rid": req.RID})
	if err := redisClient.Set(ctx, aReqKey(peer, req.RID), b, 10*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, aCodeKey(req.CodeHash), ref, 10*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	return req
}

// TestMoveSchedule（鯖A）：確かめ直し・打ち込みの確かめ・1 人 1 つ・予約のあいだ証明を作らない・取り消し（本人・管理者・
// パスワードの変更）と 24 時間の待ち・3 日後に署名して許可を moved で終える・そのあとは許可も引っ越しもできない。
func TestMoveSchedule(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	a, c, b := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'b')
	a.node, c.node, b.node = randomNodeID(t), randomNodeID(t), randomNodeID(t)
	core := newFakeCore(a.node,
		loginPeer{NodeID: c.node, NodeIDDisplay: formatNodeID(c.node), Name: "鯖C", Online: true, RemoteLogin: true, RemoteLoginMove: true},
		loginPeer{NodeID: b.node, NodeIDDisplay: formatNodeID(b.node), Name: "鯖B", Online: true, RemoteLogin: true, RemoteLoginMove: true})
	core.set("GET "+c.node+"/key", 200, `{"kid":"`+c.kid()+`","pub":"`+c.b64()+`"}`)
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, signKey: a.priv,
		codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute, reauth: 10 * time.Minute, codeFailUser: 5, codeFailSite: 50}
	resetPeersCache()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO site_backups (kind, node_id, login_kid) VALUES ('backup', $1, $2)`, a.node, a.kid()); err != nil {
		t.Fatal(err)
	}
	x := newLocalUser(t, ctx, "たろう")
	admin := newLocalUser(t, ctx, "管理者")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	// 本人は鯖B へのログインを許可している
	gid := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)`, gid, x, b.node); err != nil {
		t.Fatal(err)
	}
	y := uuid.NewString()

	// lookup：引っ越しの確かめ（必ず確かめ直す・今許可している鯖）
	putMoveRequest(t, ctx, c.node, y)
	w := callH(approveLookupHandler, x, map[string]string{"code": "KDPF-7QXM"})
	var lk struct {
		Purpose        string           `json:"purpose"`
		ReauthRequired bool             `json:"reauth_required"`
		Grants         []map[string]any `json:"grants"`
		Name           string           `json:"name"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lk) != nil || lk.Purpose != "move" || !lk.ReauthRequired || len(lk.Grants) != 1 || lk.Name != "鯖C" {
		t.Fatalf("lookup: %d %s", w.Code, w.Body)
	}
	approve := func(body map[string]string) *httptest.ResponseRecorder {
		body["code"], body["decision"] = "KDPF-7QXM", "allow"
		return callH(approveHandler, x, body)
	}
	// 打ち込みの確かめが無い・確かめ直しが無い（ログインしたばかりでも）・パスワードが違う：予約しない
	if w := approve(map[string]string{"password": "temp-password-1"}); w.Code != 400 {
		t.Fatalf("no confirm: %d %s", w.Code, w.Body)
	}
	if w := approve(map[string]string{"confirm": "引っ越す"}); w.Code != 400 {
		t.Fatalf("no password: %d %s", w.Code, w.Body)
	}
	if w := approve(map[string]string{"confirm": "引っ越す", "password": "wrong-password"}); w.Code != 400 {
		t.Fatalf("wrong password: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_moves WHERE user_id = $1", x); n != 0 {
		t.Fatalf("moves after refused approvals: %d", n)
	}
	w = approve(map[string]string{"confirm": "引っ越す", "password": "temp-password-1"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "scheduled") {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	mid := scalar[uuid.UUID](t, ctx, "SELECT id FROM auth_aurora_moves WHERE user_id = $1 AND state = 'waiting'", x)
	eff := scalar[time.Time](t, ctx, "SELECT effective_at FROM auth_aurora_moves WHERE id = $1", mid)
	if d := time.Until(eff); d < 71*time.Hour || d > 73*time.Hour {
		t.Fatalf("effective in %v, want 72h", d)
	}
	// 鯖C の poll：予約（mid と決まる時刻と、本人が許可していた鯖）。期限までは何度でも返す
	keys, _ := redisClient.Keys(ctx, "aurora_login_a:req:"+c.node+":*").Result()
	if len(keys) != 1 {
		t.Fatalf("request keys: %v", keys)
	}
	reqID := strings.TrimPrefix(keys[0], "aurora_login_a:req:"+c.node+":")
	for i := 0; i < 2; i++ {
		st, m := callPeer(peerGetRequest, c.node, "rid", reqID)
		if st != 200 || m["state"] != "scheduled" || m["mid"] != mid.String() || len(m["peers"].([]any)) != 1 {
			t.Fatalf("poll %d: %d %v", i, st, m)
		}
	}
	// 予約のあいだ：証明は作らない（waiting）。許可の確かめには moving が付く。ほかの鯖からは 404
	if st, m := callPeer(peerMoveStatus, c.node, "mid", mid.String()); st != 200 || m["state"] != "waiting" {
		t.Fatalf("moves before eff: %d %v", st, m)
	}
	if st, _ := callPeer(peerMoveStatus, b.node, "mid", mid.String()); st != 404 {
		t.Fatalf("moves from another peer: %d", st)
	}
	// 鯖C が moves/{mid} を聞いた＝予約を受け取った（M-2）。帯にも出す
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_moves WHERE id = $1 AND acked_at IS NOT NULL", mid); n != 1 {
		t.Fatal("not acked after the new home asked")
	}
	if v := moveNotices(ctx, x, "local"); v["moving_out"] == nil || v["moving_out"].(gin.H)["acked"] != true {
		t.Fatalf("notice while waiting: %v", v)
	}
	if st, m := callPeer(peerGrantStatus, b.node, "gid", gid.String()); st != 200 || m["active"] != true || m["moving"] == nil {
		t.Fatalf("grant while waiting: %d %v", st, m)
	}
	if err := finalizeMove(ctx, mid, a.node, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves WHERE id = $1", mid); s != "waiting" {
		t.Fatalf("finalized before eff: %s", s)
	}
	// 1 人 1 つ：2 つ目は断る
	putMoveRequest(t, ctx, c.node, uuid.NewString())
	if w := approve(map[string]string{"confirm": "引っ越す", "password": "temp-password-1"}); w.Code != 403 {
		t.Fatalf("second move: %d %s", w.Code, w.Body)
	}
	// 本人の取り消し → 24 時間は次の予約をできない
	if w := callH(cancelMoveOutHandler, x, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if st, m := callPeer(peerMoveStatus, c.node, "mid", mid.String()); st != 200 || m["state"] != "cancelled" {
		t.Fatalf("moves after cancel: %d %v", st, m)
	}
	putMoveRequest(t, ctx, c.node, y)
	if w := approve(map[string]string{"confirm": "引っ越す", "password": "temp-password-1"}); w.Code != 403 || !strings.Contains(w.Body.String(), "24 時間") {
		t.Fatalf("cooldown: %d %s", w.Code, w.Body)
	}
	// パスワードの変更で取り消す（ここでは許可も全部取り消す場面の関数を直接呼ぶ）。管理者の取り消し
	addWaiting := func() uuid.UUID {
		id := uuid.New()
		if _, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_moves SET cancelled_at = now() - interval '2 days' WHERE user_id = $1`, x); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves (id, user_id, to_node_id, to_user_id, to_name, to_kid, to_pub, effective_at)
			VALUES ($1, $2, $3, $4, '鯖C', $5, $6, now() + interval '72 hours')`, id, x, c.node, y, c.kid(), []byte(c.pub)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// パスワードの変更：同じトランザクションで取り消す（S-2。同じハッシュを入れ直して、あとの確かめ直しを変えない）
	m2 := addWaiting()
	hash := scalar[string](t, ctx, "SELECT password_hash FROM users WHERE id = $1", x)
	if err := setPassword(ctx, x, hash, false, ""); err != nil {
		t.Fatal(err)
	}
	if by := scalar[string](t, ctx, "SELECT cancelled_by FROM auth_aurora_moves WHERE id = $1", m2); by != "password" {
		t.Fatalf("password change: %s", by)
	}
	// 2 段階認証などで許可を全部取り消す場面：リクエストが切れていても取り消す（S-2）
	m2b := addWaiting()
	gone, stop := context.WithCancel(ctx)
	stop()
	revokeAuroraGrants(gone, x, "mfa enabled")
	if by := scalar[string](t, ctx, "SELECT cancelled_by FROM auth_aurora_moves WHERE id = $1", m2b); by != "mfa" {
		t.Fatalf("mfa with a cancelled request: %s", by)
	}
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_grants SET revoked_at = NULL, revoked_reason = NULL WHERE id = $1", gid); err != nil {
		t.Fatal(err) // あとの確かめのため、許可を戻す
	}
	// 確かめ直しのあとにパスワードが変わっていたら予約しない（S-2：予約とパスワードの変更が同時に起きたとき）
	if _, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_moves SET cancelled_at = now() - interval '2 days' WHERE user_id = $1`, x); err != nil {
		t.Fatal(err)
	}
	before, _ := passwordChangedAt(ctx, dbAuth, x)
	old := before.Add(-time.Hour)
	if _, _, err := scheduleMove(ctx, x, approveTarget{req: aReq{Peer: c.node, ToSub: y}}, c.kid(), c.pub, nil, &old); !errors.Is(err, errPasswordChanged) {
		t.Fatalf("schedule after a password change: %v", err)
	}
	m3 := addWaiting()
	if w := callH(adminCancelMoveHandler, x, nil, gin.Param{Key: "id", Value: m3.String()}); w.Code != 403 {
		t.Fatalf("admin cancel by a normal user: %d", w.Code)
	}
	if w := callH(adminCancelMoveHandler, admin, nil, gin.Param{Key: "id", Value: m3.String()}); w.Code != 204 {
		t.Fatalf("admin cancel: %d %s", w.Code, w.Body)
	}
	if by := scalar[string](t, ctx, "SELECT cancelled_by FROM auth_aurora_moves WHERE id = $1", m3); by != "admin" {
		t.Fatalf("admin cancel: %s", by)
	}
	// 3 日後、鯖C が予約を受け取っていない（mid を知らない）：決めずに取り消す（M-2。system の取り消しは 24 時間の待ちに数えない）
	m4x := addWaiting()
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_moves SET effective_at = now() - interval '1 minute' WHERE id = $1", m4x); err != nil {
		t.Fatal(err)
	}
	if v := moveNotices(ctx, x, "local"); v["moving_out"] == nil || v["moving_out"].(gin.H)["acked"] != false {
		t.Fatalf("notice while not acked: %v", v)
	}
	if err := finalizeMove(ctx, m4x, a.node, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := scalar[string](t, ctx, "SELECT state || '/' || cancelled_by FROM auth_aurora_moves WHERE id = $1", m4x); s != "cancelled/system" {
		t.Fatalf("not acked move: %s", s)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL", x); n != 1 {
		t.Fatalf("grants after a not acked move: %d", n)
	}
	// 3 日後（鯖C が受け取っている）：証明に署名し、許可を moved で終える
	m4 := addWaiting()
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_moves SET effective_at = now() - interval '1 minute', acked_at = now() WHERE id = $1", m4); err != nil {
		t.Fatal(err)
	}
	if err := finalizeMove(ctx, m4, a.node, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves WHERE id = $1", m4); s != "done" {
		t.Fatalf("not done: %s", s)
	}
	st, m := callPeer(peerMoveStatus, c.node, "mid", m4.String())
	chain, _ := m["chain"].([]any)
	if st != 200 || m["state"] != "done" || len(chain) != 1 {
		t.Fatalf("moves after done: %d %v", st, m)
	}
	cert, msg, sig, err := parseMoveCert(chain[0].(string))
	if err != nil || cert.Iss != a.node || cert.Sub != x.String() || cert.To != c.node || cert.ToSub != y || cert.ToKid != c.kid() ||
		cert.Kid != a.kid() || cert.Mid != m4.String() || !verifyEd(a, msg, sig) {
		t.Fatalf("certificate: %+v %v", cert, err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL", x); n != 0 {
		t.Fatalf("grants left after the move: %d", n)
	}
	if st, m := callPeer(peerGrantStatus, b.node, "gid", gid.String()); st != 200 || m["reason"] != "moved" || m["moved_to"] != c.node {
		t.Fatalf("grant after move: %d %v", st, m)
	}
	// 引っ越したあと：ほかの鯖へのログインも、もう一度の引っ越しも許可できない
	putMoveRequest(t, ctx, c.node, y)
	if w := callH(approveLookupHandler, x, map[string]string{"code": "KDPF-7QXM"}); w.Code != 403 || !strings.Contains(w.Body.String(), "引っ越しました") {
		t.Fatalf("lookup after move: %d %s", w.Code, w.Body)
	}
	if v := moveNotices(ctx, x, "local"); v["moving_out"] != nil {
		t.Fatalf("notice after move: %v", v)
	}
	// 待つあいだに管理者になった・消された人の予約は決めない
	z := newLocalUser(t, ctx, "じろう")
	m5 := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves (id, user_id, to_node_id, to_user_id, to_kid, to_pub, effective_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() - interval '1 minute')`, m5, z, c.node, uuid.New(), c.kid(), []byte(c.pub)); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET status = 'suspended' WHERE id = $1", z); err != nil {
		t.Fatal(err)
	}
	if err := finalizeMove(ctx, m5, a.node, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := scalar[string](t, ctx, "SELECT state || '/' || cancelled_by FROM auth_aurora_moves WHERE id = $1", m5); s != "cancelled/system" {
		t.Fatalf("suspended user's move: %s", s)
	}
	// 決めるのと取り消すのが同時：どちらか一方だけ（決まったら取り消しは 0 件、取り消したら証明は無い）
	for i := 0; i < 5; i++ {
		r := newLocalUser(t, ctx, "同時")
		m6 := uuid.New()
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves (id, user_id, to_node_id, to_user_id, to_kid, to_pub, effective_at, acked_at)
			VALUES ($1, $2, $3, $4, $5, $6, now() - interval '1 minute', now())`, m6, r, c.node, uuid.New(), c.kid(), []byte(c.pub)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var ferr error
		var cancelled int
		wg.Add(2)
		go func() { defer wg.Done(); ferr = finalizeMove(ctx, m6, a.node, time.Now()) }()
		go func() { defer wg.Done(); cancelled = cancelMoves(ctx, "id = $1", "self", m6) }()
		wg.Wait()
		if ferr != nil {
			t.Fatal(ferr)
		}
		st := scalar[string](t, ctx, "SELECT state || '/' || (cert IS NOT NULL)::text FROM auth_aurora_moves WHERE id = $1", m6)
		if !(st == "done/true" && cancelled == 0) && !(st == "cancelled/false" && cancelled == 1) {
			t.Fatalf("finalize and cancel at once: %s, cancelled %d", st, cancelled)
		}
	}
}

func verifyEd(s testServer, msg, sig []byte) bool {
	return len(sig) == 64 && ed25519.Verify(s.pub, msg, sig)
}

// TestMoveIn（鯖C）：引っ越しを始められる人、決まった証明を受け取って確かめる・違う証明は断る・取り消しを知る、
// ほかの鯖へのログインの許可に鎖を添える。1 つのアカウントは 1 回だけ。
func TestMoveIn(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	a, c, b := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'b')
	a.node, c.node, b.node = randomNodeID(t), randomNodeID(t), randomNodeID(t)
	core := newFakeCore(c.node, loginPeer{NodeID: a.node, Name: "鯖A", Online: true, RemoteLogin: true, RemoteLoginMove: true},
		loginPeer{NodeID: b.node, Name: "鯖B", Online: true, RemoteLogin: true})
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, signKey: c.priv,
		codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute, startIP: 100, startHome: 100, pendingHome: 50}
	resetPeersCache()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, a.node, a.kid(), []byte(a.pub)); err != nil {
		t.Fatal(err)
	}
	y := newLocalUser(t, ctx, "たろう")
	// 管理者・ほかの鯖のアカウントは受けられない
	admin := newLocalUser(t, ctx, "管理者")
	_, _ = dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin)
	if p, _ := moveInEligible(ctx, admin); p == "" {
		t.Fatal("admin can receive a move")
	}
	linked := newAuroraAccount(t, ctx, randomNodeID(t), "x@A")
	if p, _ := moveInEligible(ctx, linked.userID); p == "" {
		t.Fatal("aurora account can receive a move")
	}
	// 引っ越し元の一覧は、引っ越しの形を知っている鯖だけ（鯖B は login_move を名乗っていない）
	w := callH(moveStatusHandler, y, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), a.node) || strings.Contains(w.Body.String(), b.node) || !strings.Contains(w.Body.String(), `"can_start":true`) {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	// 予約された引っ越し（鯖A の poll の結果を書いた形）
	mid, x := uuid.New(), uuid.NewString()
	eff := time.Now().Add(-time.Minute).Truncate(time.Second)
	peers, _ := json.Marshal([]movePeerEntry{{NodeID: b.node, Name: "鯖B"}, {NodeID: randomNodeID(t), Name: "鯖D"}})
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, mid, from_node_id, from_name, effective_at, state, peers_snapshot)
		VALUES ($1, $2, $3, '鯖A', $4, 'waiting', $5)`, y, mid, a.node, eff, peers); err != nil {
		t.Fatal(err)
	}
	// 2 つ目は始められない（1 回だけ）
	if w := callH(moveStartHandler, y, map[string]string{"from": a.node}); w.Code != 409 {
		t.Fatalf("second start: %d %s", w.Code, w.Body)
	}
	in, _ := loadMoveIn(ctx, y)
	// まだ決まっていない（鯖A は waiting）
	core.set("GET "+a.node+"/moves/"+mid.String(), 200, `{"state":"waiting","at":`+formatInt(eff.Unix()+60)+`}`)
	fetchMoveIn(ctx, in)
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", y); s != "waiting" {
		t.Fatalf("state: %s", s)
	}
	// 違う人あての証明（to_sub が違う）は断る
	bad := certWithMid(t, a, x, c, uuid.NewString(), eff.Unix(), mid.String())
	core.set("GET "+a.node+"/moves/"+mid.String(), 200, `{"state":"done","chain":["`+bad+`"]}`)
	fetchMoveIn(ctx, in)
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", y); s != "waiting" {
		t.Fatalf("accepted a certificate for another user: %s", s)
	}
	// 正しい証明：確かめて保管する
	good := certWithMid(t, a, x, c, y.String(), eff.Unix(), mid.String())
	core.set("GET "+a.node+"/moves/"+mid.String(), 200, `{"state":"done","chain":["`+good+`"]}`)
	fetchMoveIn(ctx, in)
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", y); s != "done" {
		t.Fatalf("not received: %s", s)
	}
	if got := userMoveChain(ctx, y); len(got) != 1 || got[0] != good {
		t.Fatalf("chain: %v", got)
	}
	// 画面：引っ越し元と、本人が許可していた鯖とのつながり（鯖B はつながっている、鯖D はつながっていない）
	w = callH(moveStatusHandler, y, nil)
	if !strings.Contains(w.Body.String(), `"connected":true`) || !strings.Contains(w.Body.String(), `"connected":false`) || !strings.Contains(w.Body.String(), `"can_start":false`) {
		t.Fatalf("status after done: %s", w.Body)
	}
	// ほかの鯖へのログインを許可するとき、鎖を添える
	req := aReq{Peer: b.node, RID: uuid.NewString(), CodeHash: strings.Repeat("cd", 32), State: "pending", Created: time.Now().Unix(), Exp: time.Now().Add(5 * time.Minute).Unix()}
	raw, _ := json.Marshal(req)
	_ = redisClient.Set(ctx, aReqKey(b.node, req.RID), raw, 10*time.Minute).Err()
	if _, err := grantAndApprove(ctx, y, "たろう", approveTarget{req: req, self: loginPeers{Self: c.node}}); err != nil {
		t.Fatal(err)
	}
	st, m := callPeer(peerGetRequest, b.node, "rid", req.RID)
	if mv, _ := m["moves"].([]any); st != 200 || len(mv) != 1 || mv[0] != good {
		t.Fatalf("approved without moves: %d %v", st, m)
	}
	// 取り消された引っ越しは cancelled になり、始め直せる
	z := newLocalUser(t, ctx, "はなこ")
	mid2 := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, mid, from_node_id, effective_at, state) VALUES ($1, $2, $3, now() - interval '1 minute', 'waiting')`, z, mid2, a.node)
	core.set("GET "+a.node+"/moves/"+mid2.String(), 200, `{"state":"cancelled"}`)
	in2, _ := loadMoveIn(ctx, z)
	fetchMoveIn(ctx, in2)
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", z); s != "cancelled" {
		t.Fatalf("cancelled: %s", s)
	}
	in2, _ = loadMoveIn(ctx, z)
	if in2.blocks(time.Now()) {
		t.Fatal("a cancelled move blocks a new start")
	}
	// 決まる前に引っ越し元で取り消された：本人が開くと（3 日待たずに）cancelled になり、始め直せる
	q := newLocalUser(t, ctx, "さくら")
	mid3 := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, mid, from_node_id, from_name, effective_at, state) VALUES ($1, $2, $3, '鯖A', now() + interval '3 days', 'waiting')`, q, mid3, a.node)
	core.set("GET "+a.node+"/moves/"+mid3.String(), 200, `{"state":"cancelled"}`)
	w = callH(moveStatusHandler, q, nil)
	if !strings.Contains(w.Body.String(), `"state":"cancelled"`) || !strings.Contains(w.Body.String(), `"can_start":true`) {
		t.Fatalf("cancelled before the effective time: %s", w.Body)
	}
}

// TestMoveInStartRaces（鯖C。見直し M-2）：同じ人が同時に 2 回始めても鯖A への要求は 1 つ、期限を過ぎても鯖A に聞いてから
// expired にする（期限の直前の許可を取りこぼさない）、鯖A に届かない「やめる」は行を残す、もう許可されていたら予約として受け取る。
func TestMoveInStartRaces(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	a.node, c.node = randomNodeID(t), randomNodeID(t)
	core := newFakeCore(c.node, loginPeer{NodeID: a.node, Name: "鯖A", Online: true, RemoteLogin: true, RemoteLoginMove: true})
	core.set("GET "+a.node+"/key", 200, `{"kid":"`+a.kid()+`","pub":"`+a.b64()+`"}`)
	core.set("POST "+a.node+"/requests", 201, `{}`)
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, signKey: c.priv,
		codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute, startIP: 100, startHome: 100, pendingHome: 50}
	resetPeersCache()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, a.node, a.kid(), []byte(a.pub)); err != nil {
		t.Fatal(err)
	}
	y := newLocalUser(t, ctx, "たろう")

	// 同時に 2 回：1 つだけ通り、鯖A への要求も 1 つ
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = callH(moveStartHandler, y, map[string]string{"from": a.node}).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, code := range codes {
		if code == 200 {
			ok++
		} else if code != 409 {
			t.Fatalf("start: %v", codes)
		}
	}
	core.mu.Lock()
	sent := core.hits["POST "+a.node+"/requests"]
	core.mu.Unlock()
	if ok != 1 || sent != 1 {
		t.Fatalf("concurrent starts: %v, requests sent %d", codes, sent)
	}
	rid := scalar[uuid.UUID](t, ctx, "SELECT rid FROM auth_aurora_moves_in WHERE user_id = $1 AND state = 'requested'", y)
	reqKey := "GET " + a.node + "/requests/" + rid.String()

	// 鯖A に届かない「やめる」：行を残す（鯖A の要求が残っているかもしれない）
	core.set(reqKey, 200, `{"state":"pending"}`)
	core.set("DELETE "+a.node+"/requests/"+rid.String(), 503, `{"error":"busy"}`)
	if w := callH(cancelMoveInHandler, y, nil); w.Code != 502 {
		t.Fatalf("cancel while the home is unreachable: %d %s", w.Code, w.Body)
	}
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", y); s != "requested" {
		t.Fatalf("row after a failed cancel: %s", s)
	}

	// 期限を過ぎたあとに、鯖A が「期限の直前に許可した」と答える：expired にせず、予約として受け取り、すぐ moves/{mid} を聞く
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET request_exp = now() - interval '5 minutes' WHERE user_id = $1", y); err != nil {
		t.Fatal(err)
	}
	mid := uuid.New()
	at := time.Now().Add(72 * time.Hour).Unix()
	core.set(reqKey, 200, `{"state":"scheduled","mid":"`+mid.String()+`","at":`+formatInt(at)+`,"peers":[]}`)
	core.set("GET "+a.node+"/moves/"+mid.String(), 200, `{"state":"waiting","at":`+formatInt(at)+`}`)
	in, _ := loadMoveIn(ctx, y)
	if st := pollMoveRequest(ctx, in); st != "waiting" {
		t.Fatalf("poll after the deadline: %s", st)
	}
	core.mu.Lock()
	asked := core.hits["GET "+a.node+"/moves/"+mid.String()]
	core.mu.Unlock()
	if asked != 1 {
		t.Fatalf("did not tell the old home that the move was received: %d", asked)
	}
	if m := scalar[uuid.UUID](t, ctx, "SELECT mid FROM auth_aurora_moves_in WHERE user_id = $1 AND state = 'waiting'", y); m != mid {
		t.Fatalf("mid: %s", m)
	}

	// 2 回目の見直し S-1：期限より前の 404（始めたばかりで、鯖A にまだ要求が届いていない）は expired にしない
	early := newLocalUser(t, ctx, "はやと")
	ridE := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, state) VALUES ($1, $2, now() + interval '10 minutes', $3, 'requested')`, early, ridE, a.node)
	in, _ = loadMoveIn(ctx, early)
	if st := pollMoveRequest(ctx, in); st != "pending" {
		t.Fatalf("poll before the request reached the old home (404): %s", st)
	}
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", early); s != "requested" {
		t.Fatalf("row after an early 404: %s", s)
	}
	// そのあと鯖A に要求が届いて許可されれば、予約として受け取る
	midE := uuid.New()
	core.set("GET "+a.node+"/requests/"+ridE.String(), 200, `{"state":"scheduled","mid":"`+midE.String()+`","at":`+formatInt(at)+`,"peers":[]}`)
	if st := pollMoveRequest(ctx, in); st != "waiting" {
		t.Fatalf("poll after the early 404: %s", st)
	}

	// 期限を過ぎて鯖A が 404：expired
	z := newLocalUser(t, ctx, "じろう")
	rid2 := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, state) VALUES ($1, $2, now() - interval '5 minutes', $3, 'requested')`, z, rid2, a.node)
	in, _ = loadMoveIn(ctx, z)
	if st := pollMoveRequest(ctx, in); st != "expired" {
		t.Fatalf("poll after the deadline (404): %s", st)
	}
	// 期限を過ぎて鯖A に届かない：1 時間までは待つ
	q := newLocalUser(t, ctx, "さくら")
	rid3 := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, state) VALUES ($1, $2, now() - interval '5 minutes', $3, 'requested')`, q, rid3, a.node)
	core.set("GET "+a.node+"/requests/"+rid3.String(), 503, `{"error":"busy"}`)
	in, _ = loadMoveIn(ctx, q)
	if st := pollMoveRequest(ctx, in); st != "pending" {
		t.Fatalf("poll while the home is unreachable: %s", st)
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET request_exp = now() - interval '2 hours' WHERE user_id = $1", q)
	in, _ = loadMoveIn(ctx, q)
	if st := pollMoveRequest(ctx, in); st != "expired" {
		t.Fatalf("poll an hour after the deadline: %s", st)
	}

	// 「やめる」を押したとき、鯖A でもう許可されていた：予約として受け取り、409（取り消しは鯖A で）
	r := newLocalUser(t, ctx, "はなこ")
	rid4, mid4 := uuid.New(), uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, state) VALUES ($1, $2, now() + interval '5 minutes', $3, 'requested')`, r, rid4, a.node)
	core.set("GET "+a.node+"/requests/"+rid4.String(), 200, `{"state":"scheduled","mid":"`+mid4.String()+`","at":`+formatInt(at)+`,"peers":[]}`)
	if w := callH(cancelMoveInHandler, r, nil); w.Code != 409 {
		t.Fatalf("cancel after the old home approved: %d %s", w.Code, w.Body)
	}
	if s := scalar[string](t, ctx, "SELECT state FROM auth_aurora_moves_in WHERE user_id = $1", r); s != "waiting" {
		t.Fatalf("row after cancel of an approved request: %s", s)
	}
	// 鯖A に届く「やめる」：行を消す
	u := newLocalUser(t, ctx, "ゆき")
	rid5 := uuid.New()
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, state) VALUES ($1, $2, now() + interval '5 minutes', $3, 'requested')`, u, rid5, a.node)
	core.set("GET "+a.node+"/requests/"+rid5.String(), 200, `{"state":"pending"}`)
	core.set("DELETE "+a.node+"/requests/"+rid5.String(), 204, ``)
	if w := callH(cancelMoveInHandler, u, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_moves_in WHERE user_id = $1", u); n != 0 {
		t.Fatalf("row after cancel: %d", n)
	}
}

func formatInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func certWithMid(t *testing.T, from testServer, fromSub string, to testServer, toSub string, eff int64, mid string) string {
	t.Helper()
	tok, err := signMoveCert(from.priv, moveCert{Iss: from.node, Kid: from.kid(), Mid: mid, Sub: fromSub,
		To: to.node, ToKid: to.kid(), ToPub: base64.StdEncoding.EncodeToString(to.pub), ToSub: toSub, Iat: eff - 259200, Eff: eff})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// TestRelink（鯖B）：表の場面（付け替える・今のホーム鯖のアカウントがもうある・2 つ以上・救済した・止めた・付け替えるものが無い）、
// is_admin・id・作った日が変わらない、古いセッションが消える、同じ mid は 1 回、表示名は「名前@鯖C」。
func TestRelink(t *testing.T) {
	ctx := testDB(t)
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	a.node, c.node = randomNodeID(t), randomNodeID(t)
	profile := &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(profile)
	defer psrv.Close()
	oldProfile, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldProfile, oldKey }()
	core := newFakeCore(randomNodeID(t))
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, maxAccts: 1 << 30, newDay: 1 << 30}
	resetPeersCache()
	for _, s := range []testServer{a, c} {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, s.node, s.kid(), []byte(s.pub)); err != nil {
			t.Fatal(err)
		}
	}
	v := bReq{Home: c.node, HomeName: "鯖C"}
	eff := time.Now().Add(-time.Hour).Unix()
	login := func(f rescueFixture, toSub string) (sessionUser, error) {
		cert := certFor(t, a, f.homeUser.String(), c, toSub, eff)
		as := auroraAssertion{Iss: c.node, Sub: toSub, Gid: uuid.NewString(), Name: "たろう"}
		chain := checkMoveChain(ctx, c.node, as, []string{cert})
		if chain == nil {
			t.Fatal("chain rejected")
		}
		return findOrCreateAuroraAccount(ctx, v, as, chain)
	}

	// 付け替える
	f := newAuroraAccount(t, ctx, a.node, "たろうA@鯖A")
	// 前のホーム（鯖A）での名前を控えてある
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET home_display_name = 'たろうA' WHERE user_id = $1", f.userID); err != nil {
		t.Fatal(err)
	}
	gid := uuid.New()
	oldSid, _ := f.addSession(&gid)
	created := scalar[time.Time](t, ctx, "SELECT created_at FROM users WHERE id = $1", f.userID)
	before := scalar[int](t, ctx, "SELECT count(*) FROM users")
	y := uuid.NewString()
	u, err := login(f, y)
	if err != nil || u.ID != f.userID || u.Home != c.node {
		t.Fatalf("relink: %+v %v", u, err)
	}
	// 付け替えで、ホームでの名前は今のホーム（鯖C）の証明の名前になる（前のホームの名前を残さない。PR #53 見直し 2）
	if s := scalar[string](t, ctx, "SELECT COALESCE(home_display_name, '') FROM auth_aurora_account_homes WHERE user_id = $1", f.userID); s != "たろう" {
		t.Fatalf("home_display_name after relink: %q", s)
	}
	var pid, name string
	var isAdmin bool
	var created2 time.Time
	if err := dbAuth.QueryRow(ctx, "SELECT provider_id, username, is_admin, created_at FROM users WHERE id = $1", f.userID).Scan(&pid, &name, &isAdmin, &created2); err != nil {
		t.Fatal(err)
	}
	if pid != c.node+":"+y || name != "たろう@鯖C" || isAdmin || !created2.Equal(created) {
		t.Fatalf("users after relink: %s %s %v %v", pid, name, isAdmin, created2)
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id || ':' || home_user_id || ':' || home_state FROM test_acct_home WHERE user_id = $1", f.userID); h != c.node+":"+y+":ok" {
		t.Fatalf("account after relink: %s", h)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", oldSid); n != 0 {
		t.Fatal("old session survived the relink")
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != before {
		t.Fatalf("a new account was created: %d → %d", before, n)
	}
	time.Sleep(50 * time.Millisecond)
	profile.mu.Lock()
	pname := profile.names[f.userID.String()]
	profile.mu.Unlock()
	if pname != "たろう@鯖C" || scalar[bool](t, ctx, "SELECT profile_synced FROM auth_aurora_relinks WHERE user_id = $1", f.userID) != true {
		t.Fatalf("profile name: %q", pname)
	}
	if v := moveNotices(ctx, f.userID, "aurora"); v["relinked"] == nil {
		t.Fatalf("relinked notice: %v", v)
	}
	// 名前を返さない古い版の鯖C の確かめ（rawName が空）でも、前のホームの名前（たろうA）に替わらない
	syncLinkedName(ctx, f.userID, c.node, "", "鯖C")
	if n := scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", f.userID); n != "たろう@鯖C" {
		t.Fatalf("renamed by the old home's name after relink: %q", n)
	}
	// 同じ証明でもう一度：付け替えは 1 回だけ（もう鯖C のアカウントなので、ふつうに入る）
	u2, err := login(f, y)
	if err != nil || u2.ID != f.userID || scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", f.userID) != 1 {
		t.Fatalf("second login: %+v %v", u2, err)
	}

	// 今のホーム鯖のアカウントがもうある：自動では付け替えず、今のアカウントで入る（入ったあとで選ばせる。M4）
	f2 := newAuroraAccount(t, ctx, a.node, "じろう@鯖A")
	cur := newAuroraAccount(t, ctx, c.node, "じろう@鯖C")
	u, err = login(f2, cur.homeUser.String())
	if err != nil || u.ID != cur.userID {
		t.Fatalf("both accounts: %+v %v", u, err)
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id FROM test_acct_home WHERE user_id = $1", f2.userID); h != a.node {
		t.Fatal("the old account was relinked although the new home account exists")
	}

	// 救済した・止めた・消したアカウント：付け替えず 403、新しいアカウントも作らない
	for _, mk := range []func(f rescueFixture){
		func(f rescueFixture) {
			f.exec("UPDATE users SET provider = 'local', email = $2, provider_id = NULL WHERE id = $1", f.userID, randomLoginID(t, "rs"))
			f.exec("UPDATE auth_aurora_accounts SET home_state = 'rescued' WHERE user_id = $1", f.userID)
		},
		func(f rescueFixture) { f.exec("UPDATE users SET status = 'suspended' WHERE id = $1", f.userID) },
		func(f rescueFixture) {
			f.exec("UPDATE users SET status = 'deleted_data', username = NULL WHERE id = $1", f.userID)
		},
	} {
		g := newAuroraAccount(t, ctx, a.node, "さぶろう@鯖A")
		mk(g)
		n0 := scalar[int](t, ctx, "SELECT count(*) FROM users")
		if _, err := login(g, uuid.NewString()); err == nil {
			t.Fatal("relinked a rescued/suspended/deleted account")
		}
		if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
			t.Fatal("created a new account instead")
		}
	}

	// 引っ越し元のアカウントが 2 つ（A → C → D で、鯖A と鯖C の両方）：どちらにも付け替えず 403
	d := newTestServer(t, 'd')
	d.node = randomNodeID(t)
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, d.node, d.kid(), []byte(d.pub)); err != nil {
		t.Fatal(err)
	}
	pa := newAuroraAccount(t, ctx, a.node, "しろう@鯖A")
	pc := newAuroraAccount(t, ctx, c.node, "しろう@鯖C")
	zsub := uuid.NewString()
	chain2 := []string{certFor(t, a, pa.homeUser.String(), c, pc.homeUser.String(), eff), certFor(t, c, pc.homeUser.String(), d, zsub, eff)}
	as := auroraAssertion{Iss: d.node, Sub: zsub, Gid: uuid.NewString(), Name: "しろう"}
	res := checkMoveChain(ctx, d.node, as, chain2)
	if res == nil || len(res.Sources) != 2 {
		t.Fatalf("two sources: %+v", res)
	}
	// M4：どちらにも付け替えず、鯖D のアカウントを新しく作って入り、選ぶ画面を出す
	if u, err := findOrCreateAuroraAccount(ctx, bReq{Home: d.node, HomeName: "鯖D"}, as, res); err != nil || u.ID == pa.userID || u.ID == pc.userID {
		t.Fatalf("two old accounts: %+v %v", u, err)
	} else if n := scalar[int](t, ctx, "SELECT cardinality(candidates) FROM auth_aurora_choices WHERE user_id = $1", u.ID); n != 2 {
		t.Fatalf("two old accounts: choice %d", n)
	}

	// 付け替えるものが無い：ふつうに新しく作る
	nobody := rescueFixture{homeUser: uuid.New()}
	u, err = login(nobody, uuid.NewString())
	if err != nil || u.ID == uuid.Nil {
		t.Fatalf("no source: %+v %v", u, err)
	}

	// 鎖が確かめられない（鯖C の鍵が証明と違う）：付け替えず、ふつうのログイン
	other := newTestServer(t, 'z')
	f3 := newAuroraAccount(t, ctx, a.node, "ごろう@鯖A")
	badCert, _ := signMoveCert(a.priv, moveCert{Iss: a.node, Kid: a.kid(), Mid: uuid.NewString(), Sub: f3.homeUser.String(), To: c.node,
		ToKid: other.kid(), ToPub: other.b64(), ToSub: uuid.NewString(), Iat: eff, Eff: eff})
	if checkMoveChain(ctx, c.node, auroraAssertion{Sub: uuid.NewString()}, []string{badCert}) != nil {
		t.Fatal("bad chain accepted")
	}

	// 見直し S-1：付け替えたあと、鯖A の古い sub の証明（鯖A を控えから戻した・鯖A の管理者が悪い）：403、新しいアカウントも作らない
	n0 := scalar[int](t, ctx, "SELECT count(*) FROM users")
	_, err = findOrCreateAuroraAccount(ctx, bReq{Home: a.node, HomeName: "鯖A"}, auroraAssertion{Iss: a.node, Sub: f.homeUser.String(), Gid: uuid.NewString(), Name: "たろう"}, nil)
	var refused *assertionRefusal
	if !errors.As(err, &refused) || refused.status != 403 || !strings.Contains(refused.msg, "引っ越しました") {
		t.Fatalf("old sub after relink: %v", err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created a new account for the old sub")
	}

	// 見直し M-1：鯖B とつながっている悪い鯖M が「鯖A の鍵」をでっち上げた鎖で、鯖A の人のアカウントを自分の鯖に付け替えようとする
	m := newTestServer(t, 'm')
	m.node = randomNodeID(t)
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, m.node, m.kid(), []byte(m.pub)); err != nil {
		t.Fatal(err)
	}
	victim := newAuroraAccount(t, ctx, a.node, "ひがい@鯖A")
	fakeA := testServer{node: a.node}
	fakeA.pub, fakeA.priv, _ = ed25519.GenerateKey(nil)
	mx, my := uuid.NewString(), uuid.NewString()
	evil := []string{certFor(t, m, mx, fakeA, victim.homeUser.String(), eff), certFor(t, fakeA, victim.homeUser.String(), m, my, eff)}
	eas := auroraAssertion{Iss: m.node, Sub: my, Gid: uuid.NewString(), Name: "あく"}
	echain := checkMoveChain(ctx, m.node, eas, evil)
	eu, err := findOrCreateAuroraAccount(ctx, bReq{Home: m.node, HomeName: "鯖M"}, eas, echain)
	if err == nil && eu.ID == victim.userID {
		t.Fatal("the victim's account was taken over")
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id || ':' || home_user_id FROM test_acct_home WHERE user_id = $1", victim.userID); h != a.node+":"+victim.homeUser.String() {
		t.Fatalf("the victim's account was relinked: %s", h)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", victim.userID); n != 0 {
		t.Fatal("relink recorded for the victim")
	}

	// 見直し S-3：鯖A が鍵を替えて、鯖B の管理者がまだ認めていない。引っ越し元のアカウントがこの鯖にある：作らずに 409 で待たせる
	a2 := testServer{node: a.node}
	a2.pub, a2.priv, _ = ed25519.GenerateKey(nil)
	f4 := newAuroraAccount(t, ctx, a.node, "ろくろう@鯖A")
	y4 := uuid.NewString()
	as4 := auroraAssertion{Iss: c.node, Sub: y4, Gid: uuid.NewString(), Name: "ろくろう"}
	ch4 := checkMoveChain(ctx, c.node, as4, []string{certFor(t, a2, f4.homeUser.String(), c, y4, eff)})
	if ch4 == nil || !ch4.Pending {
		t.Fatalf("key changed with a local account: %+v", ch4)
	}
	n0 = scalar[int](t, ctx, "SELECT count(*) FROM users")
	_, err = findOrCreateAuroraAccount(ctx, v, as4, ch4)
	if !errors.As(err, &refused) || refused.status != 409 {
		t.Fatalf("key changed: %v", err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created a new account while the key was not confirmed")
	}
	// 引っ越し元のアカウントがこの鯖に無いなら、ふつうのログイン（新しく作る）
	if ch := checkMoveChain(ctx, c.node, as4, []string{certFor(t, a2, uuid.NewString(), c, y4, eff)}); ch != nil {
		t.Fatalf("key changed without a local account: %+v", ch)
	}

	// 同時に 2 本の付け替え：1 回だけ付け替わり、どちらも同じアカウントで入る
	f5 := newAuroraAccount(t, ctx, a.node, "ななこ@鯖A")
	y5 := uuid.NewString()
	as5 := auroraAssertion{Iss: c.node, Sub: y5, Gid: uuid.NewString(), Name: "ななこ"}
	ch5 := checkMoveChain(ctx, c.node, as5, []string{certFor(t, a, f5.homeUser.String(), c, y5, eff)})
	if ch5 == nil {
		t.Fatal("chain rejected")
	}
	n0 = scalar[int](t, ctx, "SELECT count(*) FROM users")
	var wg sync.WaitGroup
	ids := make([]uuid.UUID, 2)
	errs := make([]error, 2)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			u, err := findOrCreateAuroraAccount(ctx, v, as5, ch5)
			ids[i], errs[i] = u.ID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != f5.userID {
			t.Fatalf("concurrent relink %d: %v %v", i, ids[i], errs[i])
		}
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", f5.userID); n != 1 {
		t.Fatalf("relinks: %d", n)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("concurrent relink created an account")
	}
}

// TestHomeMovedVerdict（鯖B）：ホーム鯖が「引っ越した」と答えたら、そのセッションを切り、home_state を moved にして引っ越し先を覚える。
// 予約中（moving）は覚えて、本人の画面に出す。
func TestHomeMovedVerdict(t *testing.T) {
	ctx := testDB(t)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "たろう@鯖A")
	core := newFakeCore(randomNodeID(t))
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, grace: 7 * 24 * time.Hour, cacheOK: time.Minute}
	g := uuid.New()
	sid, _ := f.addSession(&g)
	core.set("GET "+f.home+"/grants/"+g.String(), 200, `{"active":true,"moving":{"to_name":"鯖C","at":`+formatInt(time.Now().Add(72*time.Hour).Unix())+`}}`)
	v, err := auroraRefreshVerdict(ctx, sid)
	if err != nil || v.revoke != "" {
		t.Fatalf("moving: %+v %v", v, err)
	}
	if n := moveNotices(ctx, f.userID, "aurora"); n["home_moving"] == nil {
		t.Fatalf("moving notice: %v", n)
	}
	redisClient.Del(ctx, bGrantOKKey(g.String()))
	to := randomNodeID(t)
	core.set("GET "+f.home+"/grants/"+g.String(), 200, `{"active":false,"reason":"moved","moved_to":"`+to+`"}`)
	v, err = auroraRefreshVerdict(ctx, sid)
	if err != nil || v.revoke != "home: moved" {
		t.Fatalf("moved: %+v %v", v, err)
	}
	endAuroraUser(ctx, sid, v)
	if s := scalar[string](t, ctx, "SELECT home_state FROM test_acct_home WHERE user_id = $1", f.userID); s != "moved" {
		t.Fatalf("home_state: %s", s)
	}
	if s := scalar[string](t, ctx, "SELECT moved_to FROM auth_aurora_account_moves WHERE user_id = $1", f.userID); s != to {
		t.Fatalf("moved_to: %s", s)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", sid); n != 0 {
		t.Fatal("session survived")
	}
}

// TestRescueMoved（鯖B）：引っ越した人の救済（7.1・4.9 の 2）。引っ越し先が、この鯖のログイン共有の相手に置かれているあいだは
// （オフライン・自動の隔離中も）救済しない。管理者が外した・一度もつながっていないときだけ、ふつうの条件（鯖A の 7 日）で救済できる。
// 一覧を読めない・古い edge で registered が無いときは救済しない。
func TestRescueMoved(t *testing.T) {
	ctx := testDB(t)
	core := newFakeCore(randomNodeID(t))
	core.quar = &[]heldLoginPeer{}
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, grace: 7 * 24 * time.Hour, sessMax: 30 * 24 * time.Hour, cacheOK: time.Minute}
	to := randomNodeID(t)
	type edgeView struct {
		peers []loginPeer
		quar  *[]heldLoginPeer
		isol  bool
	}
	try := func(v edgeView, name string) error {
		core.mu.Lock()
		core.peers, core.quar, core.isol = v.peers, v.quar, v.isol
		core.mu.Unlock()
		resetPeersCache()
		f := readyAccount(t, ctx, name+"@A")
		f.exec("UPDATE auth_aurora_account_homes SET home_note = 'moved' WHERE user_id = $1", f.userID)
		f.exec("INSERT INTO auth_aurora_account_moves (user_id, moved_to) VALUES ($1, $2)", f.userID, to)
		_, err := rescueAccount(ctx, f.userID, uuid.New(), randomLoginID(t, name), testHash(t), "test", time.Now())
		return err
	}
	none := &[]heldLoginPeer{}
	listed := []loginPeer{{NodeID: to, Name: "鯖C", RemoteLogin: true}}
	// ログイン共有の相手にいる（オフラインでも）：救済しない
	if err := try(edgeView{peers: listed, quar: none}, "a"); err == nil {
		t.Fatal("rescued while the new home is a login peer")
	}
	// edge が自動で隔離している：救済しない
	if err := try(edgeView{quar: &[]heldLoginPeer{{NodeID: to, By: "auto", Kind: "report"}}}, "b"); err == nil {
		t.Fatal("rescued while the new home is quarantined automatically")
	}
	// 古い edge（quarantined が無い）・この鯖が孤立中：分からないので救済しない
	if err := try(edgeView{}, "c"); err == nil {
		t.Fatal("rescued without the quarantined list (old edge)")
	}
	if err := try(edgeView{quar: none, isol: true}, "d"); err == nil {
		t.Fatal("rescued while this server is isolated")
	}
	// 管理者が隔離した・外した（一覧に無い）：ふつうの条件で救済できる
	if err := try(edgeView{quar: &[]heldLoginPeer{{NodeID: to, By: "admin", Kind: "admin"}}}, "e"); err != nil {
		t.Fatalf("not rescued after the admin quarantined the new home: %v", err)
	}
	if err := try(edgeView{quar: none}, "f"); err != nil {
		t.Fatalf("not rescued after the admin removed the new home: %v", err)
	}

	// 元のホームをまとめて止めている：止めたホームが出した moved は数えない（オーナーの決定 2026-12-21）。
	// 引っ越し先がログイン共有の相手にいても、ふつうのアカウントと同じく止めた日から 7 日で救済できる
	core.mu.Lock()
	core.peers, core.quar, core.isol = listed, none, false
	core.mu.Unlock()
	resetPeersCache()
	admin := newLocalUser(t, ctx, "rescueadmin")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	blockedMoved := func(name string, ago time.Duration) rescueFixture {
		f := readyAccount(t, ctx, name+"@A")
		f.exec("UPDATE auth_aurora_account_homes SET home_note = 'moved' WHERE user_id = $1", f.userID)
		f.exec("INSERT INTO auth_aurora_account_moves (user_id, moved_to) VALUES ($1, $2)", f.userID, to)
		f.exec("INSERT INTO auth_aurora_home_blocks (node_id, blocked_at) VALUES ($1, now() - $2::interval)", f.home, fmt.Sprintf("%d seconds", int(ago.Seconds())))
		return f
	}
	// 一覧の rescue_ok と、引っ越し先の表示（そのまま出す）
	listed1 := func(f rescueFixture) map[string]any {
		w := callH(adminAuroraAccountsHandler, admin, nil)
		var body struct {
			Accounts []map[string]any `json:"accounts"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		for _, a := range body.Accounts {
			if a["id"] == f.userID.String() {
				return a
			}
		}
		t.Fatalf("account not listed: %d %s", w.Code, w.Body)
		return nil
	}
	g := blockedMoved("g", 8*24*time.Hour)
	if a := listed1(g); a["rescue_ok"] != true || a["moved_to"] == nil {
		t.Fatalf("list: blocked home, moved: %v", a)
	}
	if _, err := rescueAccount(ctx, g.userID, uuid.New(), randomLoginID(t, "g"), testHash(t), "test", time.Now()); err != nil {
		t.Fatalf("not rescued although the old home is blocked for 8 days: %v", err)
	}
	// 止めてから 7 日たっていない：救済しない（今の 7 日の数え方のまま）
	h := blockedMoved("h", 24*time.Hour)
	if a := listed1(h); a["rescue_ok"] != false || a["rescue_problem"] != "home_recent" {
		t.Fatalf("list: blocked 1 day ago: %v", a)
	}
	_, err := rescueAccount(ctx, h.userID, uuid.New(), randomLoginID(t, "h"), testHash(t), "test", time.Now())
	var rr *rescueRefusal
	if !errors.As(err, &rr) || !strings.Contains(rr.msg, "止めています") || strings.Contains(rr.msg, "引っ越しを使えます") {
		t.Fatalf("rescued 1 day after the block, or the reason talks about moving: %v", err)
	}

	// 救済の前の確かめ（ハンドラー）：止めて 8 日なら条件は通り、表示名の確かめ（400）まで進む。止めるのをやめると moved の決まりに戻り 403
	k := blockedMoved("k", 8*24*time.Hour)
	pre := func() *httptest.ResponseRecorder {
		return callH(adminAuroraRescueHandler, admin, map[string]string{"login_id": randomLoginID(t, "k"), "note": "test", "confirm_name": "違う名前"},
			gin.Param{Key: "id", Value: k.userID.String()})
	}
	if w := pre(); w.Code != 400 || !strings.Contains(w.Body.String(), "表示名") {
		t.Fatalf("handler, blocked 8 days, moved: %d %s", w.Code, w.Body)
	}
	if w := callH(adminAuroraHomeBlockHandler(false), admin, nil, gin.Param{Key: "node", Value: k.home}); w.Code != 204 {
		t.Fatalf("unblock: %d", w.Code)
	}
	if w := pre(); w.Code != 403 {
		t.Fatalf("handler after unblock: %d %s", w.Code, w.Body)
	}
	if a := listed1(k); a["rescue_ok"] != false || a["rescue_problem"] != "moved" {
		t.Fatalf("list after unblock: %v", a)
	}
	if _, err := rescueAccount(ctx, k.userID, uuid.New(), randomLoginID(t, "k"), testHash(t), "test", time.Now()); err == nil {
		t.Fatal("rescued after unblock while the new home is a login peer")
	}

	// 止めるのをやめる操作は、救済のトランザクション（共有のロック）が終わるのを待つ（見直し L-1）
	m := blockedMoved("m", 8*24*time.Hour)
	ltx, err := dbAuth.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ltx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", homeBlocksLock); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- callH(adminAuroraHomeBlockHandler(false), admin, nil, gin.Param{Key: "node", Value: m.home}).Code
	}()
	select {
	case code := <-done:
		t.Fatalf("unblock did not wait for a rescue in progress: %d", code)
	case <-time.After(300 * time.Millisecond):
	}
	if err := ltx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 204 {
		t.Fatalf("unblock: %d", code)
	}
}

// TestRelinkBlockedHome（鯖B）：鯖B が「まとめて止めた」鯖が鎖の中にあり、鎖の中の引っ越し元のアカウントがこの鯖にあれば付け替えない
// （403、新しいアカウントも作らない。鎖が通らなくても。オーナーの決定 2026-12-21。Docs/AuroraLoginMove.md 4.8・4.10）。
// 止めるのをやめれば今までどおり付け替える。前に引っ越しを終えた人・引っ越し元のアカウントが無い人は、ふつうに入る。
func TestRelinkBlockedHome(t *testing.T) {
	ctx := testDB(t)
	a, c, d := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'd')
	a.node, c.node, d.node = randomNodeID(t), randomNodeID(t), randomNodeID(t)
	profile := &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(profile)
	defer psrv.Close()
	oldProfile, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldProfile, oldKey }()
	core := newFakeCore(randomNodeID(t))
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, maxAccts: 1 << 30, newDay: 1 << 30}
	resetPeersCache()
	for _, s := range []testServer{a, c, d} {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, s.node, s.kid(), []byte(s.pub)); err != nil {
			t.Fatal(err)
		}
	}
	block := func(node string) {
		if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1) ON CONFLICT DO NOTHING", node); err != nil {
			t.Fatal(err)
		}
	}
	unblock := func(node string) {
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", node); err != nil {
			t.Fatal(err)
		}
	}
	eff := time.Now().Add(-time.Hour).Unix()
	v := bReq{Home: c.node, HomeName: "鯖C"}
	type tryRes struct {
		u   sessionUser
		err error
	}
	// 鯖A の人 f の、鯖C への引っ越し証明でログインする
	try := func(f rescueFixture, toSub string) tryRes {
		as := auroraAssertion{Iss: c.node, Sub: toSub, Gid: uuid.NewString(), Name: "たろう"}
		chain := checkMoveChain(ctx, c.node, as, []string{certFor(t, a, f.homeUser.String(), c, toSub, eff)})
		if chain == nil {
			t.Fatal("chain rejected")
		}
		u, err := findOrCreateAuroraAccount(ctx, v, as, chain)
		return tryRes{u, err}
	}
	try2 := func(f rescueFixture, toSub string) tryRes {
		as := auroraAssertion{Iss: c.node, Sub: toSub, Gid: uuid.NewString(), Name: "たろう"}
		chain := checkMoveChain(ctx, c.node, as, []string{certFor(t, a, f.homeUser.String(), c, toSub, eff)})
		u, err := findOrCreateAuroraAccount(ctx, v, as, chain)
		return tryRes{u, err}
	}
	stillAtA := func(f rescueFixture) {
		t.Helper()
		if h := scalar[string](t, ctx, "SELECT home_node_id || ':' || home_user_id FROM test_acct_home WHERE user_id = $1", f.userID); h != a.node+":"+f.homeUser.String() {
			t.Fatalf("relinked although the old home is blocked: %s", h)
		}
		if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", f.userID); n != 0 {
			t.Fatal("relink recorded although the old home is blocked")
		}
	}
	// 403。「7 日で救済」は、元の行のホームが止めた鯖で救済の条件が当たるときだけ（ほかは管理者への連絡だけ）
	check403 := func(r tryRes, rescue bool) {
		t.Helper()
		var refused *assertionRefusal
		if !errors.As(r.err, &refused) || refused.status != 403 || !strings.Contains(refused.msg, "管理者") || strings.Contains(refused.msg, "7 日") != rescue {
			t.Fatalf("want 403 (rescue hint %v): %+v %v", rescue, r.u, r.err)
		}
	}
	refused403 := func(r tryRes) { t.Helper(); check403(r, true) }
	refusedContact := func(r tryRes) { t.Helper(); check403(r, false) }

	// 鯖A を止めている：付け替えず 403、新しいアカウントも作らない
	f := newAuroraAccount(t, ctx, a.node, "たろう@鯖A")
	block(a.node)
	y := uuid.NewString()
	n0 := scalar[int](t, ctx, "SELECT count(*) FROM users")
	refused403(try(f, y))
	stillAtA(f)
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created a new account while the old home is blocked")
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'login_refused' AND peer_node_id = $1 AND detail = 'blocked server in the move chain'", c.node); n == 0 {
		t.Fatal("no login_refused record")
	}
	// 止めるのをやめる：今までどおり付け替える
	unblock(a.node)
	if r := try(f, y); r.err != nil || r.u.ID != f.userID {
		t.Fatalf("relink after unblock: %+v %v", r.u, r.err)
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id FROM test_acct_home WHERE user_id = $1", f.userID); h != c.node {
		t.Fatalf("not relinked after unblock: %s", h)
	}

	// 鎖の途中の鯖を止めている（A → C → D で、鯖C を止めた。鯖B にあるのは鯖A のアカウント）：付け替えず 403
	g := newAuroraAccount(t, ctx, a.node, "じろう@鯖A")
	block(c.node)
	csub, dsub := uuid.NewString(), uuid.NewString()
	as := auroraAssertion{Iss: d.node, Sub: dsub, Gid: uuid.NewString(), Name: "じろう"}
	chain := checkMoveChain(ctx, d.node, as, []string{certFor(t, a, g.homeUser.String(), c, csub, eff), certFor(t, c, csub, d, dsub, eff)})
	if chain == nil {
		t.Fatal("chain rejected")
	}
	u, err := findOrCreateAuroraAccount(ctx, bReq{Home: d.node, HomeName: "鯖D"}, as, chain)
	refusedContact(tryRes{u, err}) // 途中の鯖を止めた：救済は開かないので、連絡だけ
	stillAtA(g)
	unblock(c.node)

	// 元の行より前の鯖だけを止めている（X → A → C で鯖X を止めた。鯖B にあるのは鯖A のアカウント）：付け替えに効かないので、付け替える
	x := newTestServer(t, 'x')
	x.node = randomNodeID(t)
	pre := newAuroraAccount(t, ctx, a.node, "くろう@鯖A")
	block(x.node)
	py := uuid.NewString()
	pas := auroraAssertion{Iss: c.node, Sub: py, Gid: uuid.NewString(), Name: "くろう"}
	pchain := checkMoveChain(ctx, c.node, pas, []string{certFor(t, x, uuid.NewString(), a, pre.homeUser.String(), eff), certFor(t, a, pre.homeUser.String(), c, py, eff)})
	if pchain == nil || pchain.Blocked {
		t.Fatalf("blocked server before the old home: %+v", pchain)
	}
	if u, err := findOrCreateAuroraAccount(ctx, v, pas, pchain); err != nil || u.ID != pre.userID {
		t.Fatalf("relink with a blocked server before the old home: %+v %v", u, err)
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id FROM test_acct_home WHERE user_id = $1", pre.userID); h != c.node {
		t.Fatalf("not relinked: %s", h)
	}
	unblock(x.node)

	// 元のホームと途中の鯖の両方を止めた（A → C → D で鯖A と鯖C）：元のホームを止めているので「7 日で救済」
	g2 := newAuroraAccount(t, ctx, a.node, "とおる@鯖A")
	block(a.node)
	block(c.node)
	c2, d2 := uuid.NewString(), uuid.NewString()
	as2 := auroraAssertion{Iss: d.node, Sub: d2, Gid: uuid.NewString(), Name: "とおる"}
	ch2 := checkMoveChain(ctx, d.node, as2, []string{certFor(t, a, g2.homeUser.String(), c, c2, eff), certFor(t, c, c2, d, d2, eff)})
	u, err = findOrCreateAuroraAccount(ctx, bReq{Home: d.node, HomeName: "鯖D"}, as2, ch2)
	refused403(tryRes{u, err})
	stillAtA(g2)
	unblock(a.node)
	unblock(c.node)

	// 元の行が引っ越し済み（moved）でも、元のホームを止めているなら救済は開く（止めたホームの moved は数えない。
	// オーナーの決定 2026-12-21）：救済の文
	mv := newAuroraAccount(t, ctx, a.node, "はちろう@鯖A")
	mv.exec("UPDATE auth_aurora_account_homes SET home_note = 'moved' WHERE user_id = $1", mv.userID)
	block(a.node)
	refused403(try(mv, uuid.NewString()))
	// 止めて 7 日たって救済したあと、引っ越し先から鎖を添えて来る：付け替えず 403「ユーザー名とパスワードで入ってください」
	setWatchStarted(t, ctx, 30*24*time.Hour)
	mv.exec("UPDATE auth_aurora_home_blocks SET blocked_at = now() - interval '8 days' WHERE node_id = $1", a.node)
	mv.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '9 days') ON CONFLICT (node_id) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at", a.node)
	if _, err := rescueAccount(ctx, mv.userID, uuid.New(), randomLoginID(t, "mv"), testHash(t), "test", time.Now()); err != nil {
		t.Fatalf("rescue a moved account of a blocked home: %v", err)
	}
	if r := try(mv, uuid.NewString()); r.err == nil || !strings.Contains(r.err.Error(), "ユーザー名とパスワード") {
		t.Fatalf("chain login after the rescue: %+v %v", r.u, r.err)
	}
	stillAtA(mv)
	mv.exec("UPDATE auth_aurora_home_blocks SET blocked_at = now() WHERE node_id = $1", a.node)
	stillAtA(mv)
	unblock(a.node)

	// 付け替えを決めるトランザクションの中でも確かめる（前の確かめのあとに止めた）
	h := newAuroraAccount(t, ctx, a.node, "さぶろう@鯖A")
	hy := uuid.NewString()
	has := auroraAssertion{Iss: c.node, Sub: hy, Gid: uuid.NewString(), Name: "さぶろう"}
	hchain := checkMoveChain(ctx, c.node, has, []string{certFor(t, a, h.homeUser.String(), c, hy, eff)})
	if hchain == nil {
		t.Fatal("chain rejected")
	}
	src := relinkCandidate{UserID: h.userID, HomeNode: a.node, HomeSub: h.homeUser}
	block(a.node)
	_, err = relinkAccount(ctx, v, has, src, *hchain)
	refused403(tryRes{err: err})
	stillAtA(h)
	unblock(a.node)

	// 鎖の中の引っ越し元のアカウントがこの鯖に無い（鯖A の人が鯖B に来たことが無い）：取られるものが無いので、鎖を無いものとして
	// 今のホーム鯖の人としてふつうに入る（新しく作る）
	nobody := rescueFixture{homeUser: uuid.New()}
	block(a.node)
	n0 = scalar[int](t, ctx, "SELECT count(*) FROM users")
	if r := try2(nobody, uuid.NewString()); r.err != nil || r.u.ID == uuid.Nil || r.u.Home != c.node {
		t.Fatalf("no old account, chain with a blocked server: %+v %v", r.u, r.err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0+1 {
		t.Fatal("no new account for a person without an old account")
	}
	// 鎖が通らないときも同じ
	{
		other := newTestServer(t, 'y')
		ny := uuid.NewString()
		bad, _ := signMoveCert(a.priv, moveCert{Iss: a.node, Kid: a.kid(), Mid: uuid.NewString(), Sub: uuid.NewString(), To: c.node,
			ToKid: other.kid(), ToPub: other.b64(), ToSub: ny, Iat: eff, Eff: eff})
		nas := auroraAssertion{Iss: c.node, Sub: ny, Gid: uuid.NewString(), Name: "はなこ"}
		if r, err := findOrCreateAuroraAccount(ctx, v, nas, checkMoveChain(ctx, c.node, nas, []string{bad})); err != nil || r.ID == uuid.Nil {
			t.Fatalf("no old account, bad chain with a blocked server: %+v %v", r, err)
		}
	}
	// 鎖が通らなくても（鯖C の鍵が証明と違う）、止めた鯖の名前があれば 403
	other := newTestServer(t, 'z')
	k := newAuroraAccount(t, ctx, a.node, "しろう@鯖A")
	ky := uuid.NewString()
	bad, _ := signMoveCert(a.priv, moveCert{Iss: a.node, Kid: a.kid(), Mid: uuid.NewString(), Sub: k.homeUser.String(), To: c.node,
		ToKid: other.kid(), ToPub: other.b64(), ToSub: ky, Iat: eff, Eff: eff})
	kas := auroraAssertion{Iss: c.node, Sub: ky, Gid: uuid.NewString(), Name: "しろう"}
	kchain := checkMoveChain(ctx, c.node, kas, []string{bad})
	n0 = scalar[int](t, ctx, "SELECT count(*) FROM users")
	u, err = findOrCreateAuroraAccount(ctx, v, kas, kchain)
	refused403(tryRes{u, err})
	stillAtA(k)
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created a new account with a bad chain from a blocked server")
	}
	unblock(a.node)
	// 鎖を添えなければ、ふつうのログイン（今までどおり）
	if r, err := findOrCreateAuroraAccount(ctx, v, kas, nil); err != nil || r.ID == uuid.Nil {
		t.Fatalf("login without a chain: %+v %v", r, err)
	}

	// 止めるのと付け替えが同時：止める側がロックを持つあいだ付け替えは待ち、止めたあとは付け替えない
	m := newAuroraAccount(t, ctx, a.node, "ごろう@鯖A")
	my := uuid.NewString()
	mas := auroraAssertion{Iss: c.node, Sub: my, Gid: uuid.NewString(), Name: "ごろう"}
	mchain := checkMoveChain(ctx, c.node, mas, []string{certFor(t, a, m.homeUser.String(), c, my, eff)})
	if mchain == nil || mchain.Blocked {
		t.Fatalf("chain: %+v", mchain)
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertHomeBlock(ctx, tx, a.node); err != nil {
		t.Fatal(err)
	}
	done := make(chan tryRes, 1)
	go func() {
		u, err := findOrCreateAuroraAccount(ctx, v, mas, mchain)
		done <- tryRes{u, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("relink did not wait for the block: %+v %v", r.u, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	refused403(<-done)
	stillAtA(m)
	unblock(a.node)

	// 前に引っ越しを終えた人（鯖B ではもう鯖C のアカウント）：鯖C が毎回添える古い鎖に止めた鯖があっても、ふつうに入る
	if r := try(f, y); r.err != nil || r.u.ID != f.userID {
		t.Fatalf("before block: %+v %v", r.u, r.err)
	}
	block(a.node)
	n0 = scalar[int](t, ctx, "SELECT count(*) FROM users")
	if r := try2(f, y); r.err != nil || r.u.ID != f.userID {
		t.Fatalf("already moved, old chain with a blocked server: %+v %v", r.u, r.err)
	}
	// 鎖が通らなくても同じ（鍵の違う古い鎖）
	stale, _ := signMoveCert(a.priv, moveCert{Iss: a.node, Kid: a.kid(), Mid: uuid.NewString(), Sub: f.homeUser.String(), To: c.node,
		ToKid: other.kid(), ToPub: other.b64(), ToSub: y, Iat: eff, Eff: eff})
	fas := auroraAssertion{Iss: c.node, Sub: y, Gid: uuid.NewString(), Name: "たろう"}
	if r, err := findOrCreateAuroraAccount(ctx, v, fas, checkMoveChain(ctx, c.node, fas, []string{stale})); err != nil || r.ID != f.userID {
		t.Fatalf("already moved, bad old chain with a blocked server: %+v %v", r, err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created an account for a person who already moved")
	}
	// 鯖A のアカウントと鯖C のアカウントが両方ある（4.9 の 4）：鯖A を止めていても、鯖C のアカウントでふつうに入る（付け替えない）
	pa := newAuroraAccount(t, ctx, a.node, "ろくろう@鯖A")
	pc := newAuroraAccount(t, ctx, c.node, "ろくろう@鯖C")
	if r := try(pa, pc.homeUser.String()); r.err != nil || r.u.ID != pc.userID {
		t.Fatalf("both accounts, blocked old home: %+v %v", r.u, r.err)
	}
	stillAtA(pa)
	unblock(a.node)

	// 見直し M-1：元の行の (iss, sub) が鎖に 2 回出る（A → P → A → D）。止めた鯖は後ろの出方から見るので、
	// 付け替えに効かない途中の鯖P を止めても付け替える。鯖A を止めれば 403（救済の文）
	p := newTestServer(t, 'p')
	p.node = randomNodeID(t)
	loop := func(f rescueFixture) (auroraAssertion, *moveChainResult) {
		psub, dsub := uuid.NewString(), uuid.NewString()
		as := auroraAssertion{Iss: d.node, Sub: dsub, Gid: uuid.NewString(), Name: "もどる"}
		ch := checkMoveChain(ctx, d.node, as, []string{certFor(t, a, f.homeUser.String(), p, psub, eff),
			certFor(t, p, psub, a, f.homeUser.String(), eff), certFor(t, a, f.homeUser.String(), d, dsub, eff)})
		return as, ch
	}
	vd := bReq{Home: d.node, HomeName: "鯖D"}
	ret := newAuroraAccount(t, ctx, a.node, "もどる@鯖A")
	block(a.node)
	las, lch := loop(ret)
	u, err = findOrCreateAuroraAccount(ctx, vd, las, lch)
	refused403(tryRes{u, err})
	stillAtA(ret)
	unblock(a.node)
	block(p.node)
	las, lch = loop(ret)
	if lch == nil || lch.Blocked {
		t.Fatalf("A → P → A → D with P blocked: %+v", lch)
	}
	if u, err := findOrCreateAuroraAccount(ctx, vd, las, lch); err != nil || u.ID != ret.userID {
		t.Fatalf("A → P → A → D with P blocked: %+v %v", u, err)
	}
	if h := scalar[string](t, ctx, "SELECT home_node_id FROM test_acct_home WHERE user_id = $1", ret.userID); h != d.node {
		t.Fatalf("not relinked: %s", h)
	}
	unblock(p.node)

	// 見直し S-1：元の行が 2 つ（(鯖A, a) と (鯖C, c)、鎖 A → C → D）で、鯖A だけを止めた：救済は開かないので連絡だけ
	sa := newAuroraAccount(t, ctx, a.node, "ふたり@鯖A")
	sc := newAuroraAccount(t, ctx, c.node, "ふたり@鯖C")
	block(a.node)
	ssub := uuid.NewString()
	sas := auroraAssertion{Iss: d.node, Sub: ssub, Gid: uuid.NewString(), Name: "ふたり"}
	sch := checkMoveChain(ctx, d.node, sas, []string{certFor(t, a, sa.homeUser.String(), c, sc.homeUser.String(), eff),
		certFor(t, c, sc.homeUser.String(), d, ssub, eff)})
	u, err = findOrCreateAuroraAccount(ctx, vd, sas, sch)
	refusedContact(tryRes{u, err})
	stillAtA(sa)

	// 見直し S-2：元の行がもともと入れない（救済した・止めた）：止めた鯖の文より先に、今の断りの文
	for _, tc := range []struct {
		mk   func(f rescueFixture)
		want string
	}{
		{func(f rescueFixture) {
			f.exec("UPDATE users SET provider = 'local', email = $2, provider_id = NULL WHERE id = $1", f.userID, randomLoginID(t, "rs"))
			f.exec("UPDATE auth_aurora_accounts SET home_state = 'rescued' WHERE user_id = $1", f.userID)
		}, "ユーザー名とパスワード"},
		{func(f rescueFixture) { f.exec("UPDATE users SET status = 'suspended' WHERE id = $1", f.userID) }, "止められています"},
	} {
		g := newAuroraAccount(t, ctx, a.node, "しずか@鯖A")
		tc.mk(g)
		r := try(g, uuid.NewString())
		var refused *assertionRefusal
		if !errors.As(r.err, &refused) || refused.status != 403 || !strings.Contains(refused.msg, tc.want) {
			t.Fatalf("blocked chain, unusable old account: want %q: %v", tc.want, r.err)
		}
		stillAtA(g)
	}
	unblock(a.node)

	// 止める画面（ハンドラー）を通す：付け替えの途中（共有のロック）なら、止めるのはそれが終わるのを待つ
	admin := newLocalUser(t, ctx, "blockadmin")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	ltx, err := dbAuth.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ltx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", homeBlocksLock); err != nil {
		t.Fatal(err)
	}
	hdone := make(chan int, 1)
	go func() {
		hdone <- callH(adminAuroraHomeBlockHandler(true), admin, nil, gin.Param{Key: "node", Value: a.node}).Code
	}()
	select {
	case code := <-hdone:
		t.Fatalf("block did not wait for a relink in progress: %d", code)
	case <-time.After(300 * time.Millisecond):
	}
	if err := ltx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-hdone; code != 204 || !scalar[bool](t, ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_home_blocks WHERE node_id = $1)", a.node) {
		t.Fatalf("block handler: %d", code)
	}
	if w := callH(adminAuroraHomeBlockHandler(false), admin, nil, gin.Param{Key: "node", Value: a.node}); w.Code != 204 ||
		scalar[bool](t, ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_home_blocks WHERE node_id = $1)", a.node) {
		t.Fatalf("unblock handler: %d", w.Code)
	}
}
