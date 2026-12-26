package main

// 共通ログインの、DB を使うテスト。AURORA_TEST_PG（PostgreSQL の接続文字列）と AURORA_TEST_REDIS があるときだけ動く。
// テストごとに使い捨ての DB を前提にする（表を作り、行を足す）。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testUsersDDL は auth-db の init.sql の users と同じ形（権限の付与は除く）。
const testUsersDDL = `CREATE TABLE IF NOT EXISTS users (
    id            UUID PRIMARY KEY,
    username      VARCHAR(255),
    google_name   VARCHAR(255),
    email         VARCHAR(255) NOT NULL,
    password_hash VARCHAR(255),
    provider      VARCHAR(50) NOT NULL DEFAULT 'local',
    provider_id   VARCHAR(255),
    is_admin      BOOLEAN NOT NULL DEFAULT FALSE,
    status        VARCHAR(50) NOT NULL DEFAULT 'active',
    created_at    TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(provider, email),
    UNIQUE(provider, provider_id)
)`

func testDB(t *testing.T) context.Context {
	t.Helper()
	dsn := os.Getenv("AURORA_TEST_PG")
	if dsn == "" {
		t.Skip("AURORA_TEST_PG is not set")
	}
	ctx := testRedis(t)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close(); dbAuth = nil })
	dbAuth = pool
	if _, err := dbAuth.Exec(ctx, testUsersDDL); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuthSchema(ctx); err != nil {
		t.Fatal(err)
	}
	// 試験で読むための、アカウントの代表のホーム（表示のホーム。選ばなかったアカウントは印）と状態（アカウントの状態か、行の答え）
	if _, err := dbAuth.Exec(ctx, `CREATE OR REPLACE VIEW test_acct_home AS
		SELECT a.user_id,
		  CASE WHEN a.home_state = 'superseded' THEN 'superseded:' || a.user_id::text ELSE h.home_node_id END AS home_node_id,
		  CASE WHEN a.home_state = 'superseded' THEN a.user_id ELSE h.home_user_id END AS home_user_id,
		  CASE WHEN a.home_state <> 'ok' THEN a.home_state WHEN COALESCE(h.home_note, '') <> '' THEN h.home_note ELSE 'ok' END AS home_state,
		  COALESCE(h.home_name, '') AS home_name, a.last_login_at
		FROM auth_aurora_accounts a LEFT JOIN LATERAL (SELECT * FROM auth_aurora_account_homes x WHERE x.user_id = a.user_id
		  ORDER BY x.display DESC, x.added_at LIMIT 1) h ON TRUE`); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// syncTestHomes は、試験が auth_aurora_accounts に直に入れた行を、ホームの表に写す（入れるときの写しと同じ）。
func syncTestHomes(t *testing.T, ctx context.Context) {
	t.Helper()
	if _, err := dbAuth.Exec(ctx, syncAccountHomesSQL); err != nil {
		t.Fatal(err)
	}
}

// fakeHome はホーム鯖（の core を通した許可の確かめ）の代わり。許可の ID ごとに、返す答えを決める。
type fakeHome struct {
	mu     sync.Mutex
	grants map[string]string // gid → "" なら有効、"revoked" などなら無効の理由。無ければ 404
}

func (f *fakeHome) set(gid uuid.UUID, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants[gid.String()] = reason
}

func (f *fakeHome) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, gid, ok := strings.Cut(r.URL.Path, "/grants/")
	f.mu.Lock()
	reason, found := f.grants[gid]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case found && reason == "unknown_peer":
		// こちらの edge の答え（この鯖で相手を消した）
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"unknown_peer"}`))
	case !ok || !found:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}`))
	case reason == "":
		_, _ = w.Write([]byte(`{"active":true}`))
	default:
		_, _ = w.Write([]byte(`{"active":false,"reason":"` + reason + `"}`))
	}
}

// TestRegrantKeepsNewSession：取り消してから出し直すと許可の ID が替わる。古い端末のセッションが更新して
// ホーム鯖に「その許可は無い」と言われても、出し直したあとの新しいログインは切らない。
// 許可ひとつの取り消しでは、アカウントの home_state は変えない。ホーム鯖でアカウントが無くなったときだけ gone にする。
func TestRegrantKeepsNewSession(t *testing.T) {
	ctx := testDB(t)
	home := &fakeHome{grants: map[string]string{}}
	srv := httptest.NewServer(home)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL,
		grace: 7 * 24 * time.Hour, cacheOK: time.Minute}

	userID := uuid.New()
	homeUser := uuid.New()
	pid, err := auroraProviderID(testHome, homeUser.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider, provider_id) VALUES ($1, 'たろう@A', $2, 'aurora', $2)`, userID, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id) VALUES ($1, $2, $3)`, userID, testHome, homeUser); err != nil {
		t.Fatal(err)
	}
	syncTestHomes(t, ctx)
	newSession := func(gid uuid.UUID) uuid.UUID {
		sid := uuid.New()
		now := time.Now()
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at, user_agent)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'test')`, sid, userID, []byte(sid.String()), uuid.NewString(), now.Add(15*time.Minute), now.Add(24*time.Hour), now.Add(30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_sessions (session_id, user_id, home_node_id, grant_id) VALUES ($1, $2, $3, $4)`, sid, userID, testHome, gid); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	alive := func(sid uuid.UUID) bool {
		var n int
		if err := dbAuth.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", sid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	homeState := func() string {
		var s string
		if err := dbAuth.QueryRow(ctx, "SELECT home_state FROM test_acct_home WHERE user_id = $1", userID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	refresh := func(sid uuid.UUID) string {
		v, err := auroraRefreshVerdict(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if !v.aurora {
			t.Fatalf("session %s not seen as aurora", sid)
		}
		if v.revoke != "" {
			endAuroraUser(ctx, sid, v)
		}
		return v.revoke
	}

	// 古い端末（許可 g1）。鯖A で取り消して出し直したので、ホーム鯖に g1 はもう無く、新しい許可は g2
	g1, g2 := uuid.New(), uuid.New()
	oldSid := newSession(g1)
	home.set(g2, "")
	newSid := newSession(g2)

	if r := refresh(oldSid); !strings.HasPrefix(r, "grant not found") {
		t.Fatalf("old session verdict = %q", r)
	}
	if alive(oldSid) {
		t.Error("old session (revoked grant) still alive")
	}
	if !alive(newSid) {
		t.Fatal("new session (re-granted) was ended by the old one's refresh")
	}
	if s := homeState(); s != "ok" {
		t.Errorf("home_state = %q after one grant went away, want ok", s)
	}
	if r := refresh(newSid); r != "" || !alive(newSid) {
		t.Fatalf("new session refresh: revoke=%q alive=%v", r, alive(newSid))
	}

	// 新しい許可も取り消すと、そのセッションは切れる（home_state はそのまま）
	home.set(g2, "revoked")
	redisClient.Del(ctx, bGrantOKKey(g2.String()))
	if r := refresh(newSid); r != "home: revoked" || alive(newSid) {
		t.Fatalf("revoked grant: revoke=%q alive=%v", r, alive(newSid))
	}
	if s := homeState(); s != "ok" {
		t.Errorf("home_state = %q after revoke, want ok", s)
	}

	// この鯖の管理者が相手（ホーム鯖）を消した（こちらの edge の 404 unknown_peer）：そのセッションだけを消し、
	// 同じ許可のほかのセッションと home_state はそのまま
	g4 := uuid.New()
	home.set(g4, "unknown_peer")
	s4a, s4b := newSession(g4), newSession(g4)
	if r := refresh(s4a); r != "peer removed here" || alive(s4a) {
		t.Fatalf("peer removed: revoke=%q alive=%v", r, alive(s4a))
	}
	if !alive(s4b) {
		t.Error("peer removed here ended other sessions too")
	}
	if s := homeState(); s != "ok" {
		t.Errorf("home_state = %q after peer removed here, want ok", s)
	}

	// ホーム鯖でアカウントが無くなったときは gone にする
	g3 := uuid.New()
	home.set(g3, "gone")
	s3 := newSession(g3)
	if r := refresh(s3); r != "home: gone" || alive(s3) {
		t.Fatalf("gone: revoke=%q alive=%v", r, alive(s3))
	}
	if s := homeState(); s != "gone" {
		t.Errorf("home_state = %q, want gone", s)
	}
}

// TestHomeEndSessions：ホーム鯖からの「ログインを終える」知らせ（DELETE /aurora/v1/peer/login/sessions。Docs/AuroraLogin.md 5.1）は、
// 送り手（X-Aurora-Peer）を家にする人のセッションだけを消す。ほかのホーム鯖の人と、アカウントそのものは残す。
// この鯖がホーム鯖になれなくても（署名の鍵が無くても）受ける。
func TestHomeEndSessions(t *testing.T) {
	ctx := testDB(t)
	// 共通ログインがオフ・署名の鍵なしでも受ける（相手を外したときの切断を失敗にしない）
	aurora = auroraConfig{enabled: false, authKey: strings.Repeat("s", 40)}
	h := peerHandlerAny(peerEndSessions)

	mkUser := func(home string) (uuid.UUID, uuid.UUID) {
		userID, homeUser := uuid.New(), uuid.New()
		pid, err := auroraProviderID(home, homeUser.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider, provider_id) VALUES ($1, 'u', $2, 'aurora', $2)`, userID, pid); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id) VALUES ($1, $2, $3)`, userID, home, homeUser); err != nil {
			t.Fatal(err)
		}
		syncTestHomes(t, ctx)
		sid := uuid.New()
		now := time.Now()
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at, user_agent)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'test')`, sid, userID, []byte(sid.String()), uuid.NewString(), now.Add(15*time.Minute), now.Add(24*time.Hour), now.Add(30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_sessions (session_id, user_id, home_node_id, grant_id) VALUES ($1, $2, $3, $4)`, sid, userID, home, uuid.New()); err != nil {
			t.Fatal(err)
		}
		return userID, sid
	}
	count := func(q string, args ...any) int {
		var n int
		if err := dbAuth.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	u1, s1 := mkUser(testHome)
	_, s2 := mkUser(testHome)
	u3, s3 := mkUser(testEvil)

	// 鍵が違えば何もしない
	r := httptest.NewRequest("DELETE", "/aurora/v1/peer/login/sessions", nil)
	r.Header.Set("X-Aurora-Auth-Key", "wrong")
	r.Header.Set("X-Aurora-Peer", testHome)
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusUnauthorized || count("SELECT count(*) FROM auth_sessions WHERE id = ANY($1)", []uuid.UUID{s1, s2, s3}) != 3 {
		t.Fatalf("bad key: %d", w.Code)
	}

	// testHome からの知らせ：testHome の人のセッションだけが消える
	if w := peerCall(h, "DELETE", "/aurora/v1/peer/login/sessions", testHome, nil); w.Code != http.StatusNoContent {
		t.Fatalf("end: %d %s", w.Code, w.Body)
	}
	if n := count("SELECT count(*) FROM auth_sessions WHERE id = ANY($1)", []uuid.UUID{s1, s2}); n != 0 {
		t.Errorf("home's sessions left: %d", n)
	}
	if n := count("SELECT count(*) FROM auth_sessions WHERE id = $1", s3); n != 1 {
		t.Error("another home's session was ended")
	}
	if n := count("SELECT count(*) FROM users WHERE id = ANY($1)", []uuid.UUID{u1, u3}); n != 2 {
		t.Error("accounts must stay")
	}
	if n := count("SELECT count(*) FROM auth_aurora_sessions WHERE home_node_id = $1", testHome); n != 0 {
		t.Errorf("aurora session rows left: %d", n)
	}
	if n := count("SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_ended_sessions' AND peer_node_id = $1", testHome); n != 1 {
		t.Errorf("audit rows: %d", n)
	}
}

// TestApproveDecidedLeavesNoGrant：許可を押したときに要求がもう待ちでなければ（拒否・取り消しと競り合った）、409 にし、
// 許可の行も残さない。待ちなら、許可の行を書いて要求を「許可した」にする。
func TestApproveDecidedLeavesNoGrant(t *testing.T) {
	ctx := testDB(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), signKey: priv, codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute}
	userID := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email) VALUES ($1, 'taro', $2)`, userID, userID.String()+"@x"); err != nil {
		t.Fatal(err)
	}
	peer := testSelf
	grants := func() int {
		var n int
		if err := dbAuth.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL", userID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	put := func(state string) approveTarget {
		req := aReq{Peer: peer, RID: uuid.NewString(), CodeHash: strings.Repeat("ab", 32), State: state, Created: time.Now().Unix(), Exp: time.Now().Add(5 * time.Minute).Unix()}
		b, _ := json.Marshal(req)
		if err := redisClient.Set(ctx, aReqKey(peer, req.RID), b, 10*time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		req.State = "pending" // 画面が読んだときは待ちだった
		return approveTarget{req: req, self: loginPeers{Self: testHome}}
	}

	// 読んだあとに拒否された（もう待ちでない）：409 になり、許可の行は書かない
	if _, err := grantAndApprove(ctx, userID, "taro", put("denied")); !errors.Is(err, errAReqDecided) {
		t.Fatalf("decided: %v", err)
	}
	if n := grants(); n != 0 {
		t.Fatalf("grant left after 409: %d", n)
	}
	// 読んだあとに要求が消えた（相手が取り下げた）：同じ
	gone := put("pending")
	redisClient.Del(ctx, aReqKey(peer, gone.req.RID))
	if _, err := grantAndApprove(ctx, userID, "taro", gone); !errors.Is(err, errAReqDecided) || grants() != 0 {
		t.Fatalf("gone: %v grants=%d", err, grants())
	}
	// 待ちのまま：許可の行を書き、要求は「許可した」になる
	ok := put("pending")
	gid, err := grantAndApprove(ctx, userID, "taro", ok)
	if err != nil || grants() != 1 {
		t.Fatalf("approve: %v grants=%d", err, grants())
	}
	v, found, err := loadAReq(ctx, peer, ok.req.RID)
	if err != nil || !found || v.State != "approved" || v.Assertion == "" {
		t.Fatalf("request after approve: %+v %v %v", v, found, err)
	}
	if gid == uuid.Nil {
		t.Fatal("no grant id")
	}
}
