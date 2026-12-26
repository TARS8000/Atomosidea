package main

// 救済の見直し（PR #35）で足した試験。DB を使うので AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// readyAccount は、ホーム鯖に 8 日届いていない（救済できる）ほかの鯖のアカウントを作る。
func readyAccount(t *testing.T, ctx context.Context, name string) rescueFixture {
	t.Helper()
	setWatchStarted(t, ctx, 30*24*time.Hour)
	f := newAuroraAccount(t, ctx, randomNodeID(t), name)
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f.home)
	return f
}

// addSession はセッションを 1 つ作る（grant があれば共通ログインのセッション）。更新用 Cookie の値を返す。
func (f rescueFixture) addSession(grant *uuid.UUID) (uuid.UUID, string) {
	f.t.Helper()
	sid := uuid.New()
	secret := uuid.NewString()
	now := time.Now()
	f.exec(`INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'test')`, sid, f.userID, hashSecret(secret), uuid.NewString(), now.Add(15*time.Minute), now.Add(24*time.Hour), now.Add(30*24*time.Hour))
	if grant != nil {
		f.exec(`INSERT INTO auth_aurora_sessions (session_id, user_id, home_node_id, grant_id) VALUES ($1, $2, $3, $4)`, sid, f.userID, f.home, *grant)
	}
	return sid, sid.String() + "." + secret
}

func (f rescueFixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := dbAuth.QueryRow(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func callRefresh(cookie string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
	c.Request.AddCookie(&http.Cookie{Name: refreshCookieName, Value: cookie})
	refreshHandler(c)
	return w
}

func testHash(t *testing.T) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

// TestRescueSessionsInTransaction（M-1）：セッションは切り替えのトランザクションの中で消える。COMMIT のあとに
// 管理者の接続が切れて（ctx が取り消されて）後始末が走らなくても、古いセッションは残らず、古い更新用 Cookie は 401。
// S-1：救済と重なって、救済のあとに共通ログインのセッションができても、ほかの鯖のアカウントとして続けない。
func TestRescueSessionsInTransaction(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	jwtSecret = []byte(strings.Repeat("k", 32))
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), grace: 7 * 24 * time.Hour, sessMax: 30 * 24 * time.Hour, cacheOK: time.Minute}
	f := readyAccount(t, ctx, "taro@A")
	g := uuid.New()
	_, auroraCookie := f.addSession(&g)
	_, plainCookie := f.addSession(nil)

	rctx, cancel := context.WithCancel(ctx)
	r, err := rescueAccount(rctx, f.userID, uuid.New(), randomLoginID(t, "taro"), testHash(t), "test", time.Now())
	cancel() // COMMIT の直後に管理者の接続が切れた。finishRescue は呼ばない
	if err != nil {
		t.Fatal(err)
	}
	if len(r.revoked) != 2 {
		t.Errorf("revoked in tx = %d, want 2", len(r.revoked))
	}
	if n := f.count("SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.userID); n != 0 {
		t.Fatalf("sessions left after commit: %d", n)
	}
	if n := f.count("SELECT count(*) FROM auth_aurora_sessions WHERE user_id = $1", f.userID); n != 0 {
		t.Fatalf("aurora sessions left after commit: %d", n)
	}
	for name, ck := range map[string]string{"aurora": auroraCookie, "plain": plainCookie} {
		if w := callRefresh(ck); w.Code != http.StatusUnauthorized {
			t.Errorf("refresh with old %s cookie: %d %s", name, w.Code, w.Body)
		}
	}

	// 救済のあとで共通ログインのセッションを作ろうとしても、作らない（issueTokens が行を FOR SHARE で読み直す）
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	if _, _, err := issueTokens(c, sessionUser{ID: f.userID, Username: "taro@A", Home: f.home, GrantID: g}); !errors.Is(err, errAuroraAccountSwitched) {
		t.Fatalf("issueTokens after rescue: %v", err)
	}
	if n := f.count("SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.userID); n != 0 {
		t.Fatalf("issueTokens left a session: %d", n)
	}
	// それでも共通ログインのセッションが残っていたら（救済の前にできて、何かで消えなかった）、更新で閉じる
	g2 := uuid.New()
	sid, ck := f.addSession(&g2)
	redisClient.Set(ctx, bGrantOKKey(g2.String()), 1, time.Minute) // 鯖A は「有効」と答える
	if w := callRefresh(ck); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "ふつうのアカウント") {
		t.Fatalf("refresh of an aurora session on a rescued account: %d %s", w.Code, w.Body)
	}
	if n := f.count("SELECT count(*) FROM auth_sessions WHERE id = $1", sid); n != 0 {
		t.Fatal("aurora session on a rescued account survived refresh")
	}
}

// TestRescueConcurrent：2 人の管理者が同時に押しても、1 回だけ通る。
func TestRescueConcurrent(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	f := readyAccount(t, ctx, "jiro@A")
	hash := testHash(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = rescueAccount(ctx, f.userID, uuid.New(), randomLoginID(t, "jiro"), hash, "test", time.Now())
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		var rr *rescueRefusal
		switch {
		case err == nil:
			ok++
		case errors.Is(err, errRescueConflict), errors.As(err, &rr) && rr.status == http.StatusForbidden:
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("successes = %d (%v)", ok, errs)
	}
	if n := f.count("SELECT count(*) FROM auth_aurora_rescues WHERE user_id = $1", f.userID); n != 1 {
		t.Fatalf("rescue records = %d", n)
	}
}

// TestRescueAfterwards：プロフィールの書き換えに失敗しても切り替えは終わる（warning・profile_synced=false）。
// 救済したアカウントは新しいアカウントの上限に数えない。本人（または管理者）が消すと、ユーザー名は控えられ、
// 鯖A の証明では「消されています」と断り、新しく作らない。
func TestRescueAfterwards(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer fail.Close()
	oldURL, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = fail.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldURL, oldKey }()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), grace: 7 * 24 * time.Hour, newDay: 1000}

	f := readyAccount(t, ctx, "saburo@A")
	adminID := uuid.New()
	adminHash, _ := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	f.exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'admin', $2, $3, 'local', TRUE)`,
		adminID, randomLoginID(t, "admin"), string(adminHash))
	loginID := randomLoginID(t, "saburo")
	w := callRescue(adminID, f.userID, map[string]string{"login_id": loginID, "note": "test", "confirm_name": "saburo@A", "admin_password": "admin-password"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"warning"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rescue with profile failure: %d %s %q", w.Code, w.Body, w.Header().Get("Cache-Control"))
	}
	if n := f.count("SELECT count(*) FROM auth_aurora_rescues WHERE user_id = $1 AND NOT profile_synced", f.userID); n != 1 {
		t.Fatal("profile_synced should be false")
	}
	if n := f.count("SELECT count(*) FROM users WHERE id = $1 AND provider = 'local'", f.userID); n != 1 {
		t.Fatal("not switched")
	}

	// 上限：救済したアカウントは数えない
	var active int
	if err := dbAuth.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_accounts WHERE home_state <> 'rescued'").Scan(&active); err != nil {
		t.Fatal(err)
	}
	aurora.maxAccts = int64(active + 1)
	if _, err := findOrCreateAuroraAccount(ctx, bReq{Home: f.home, HomeName: "A"}, auroraAssertion{Sub: uuid.NewString(), Gid: uuid.NewString(), Name: "new1"}, nil); err != nil {
		t.Fatalf("new account under the limit (rescued not counted): %v", err)
	}
	if _, err := findOrCreateAuroraAccount(ctx, bReq{Home: f.home, HomeName: "A"}, auroraAssertion{Sub: uuid.NewString(), Gid: uuid.NewString(), Name: "new2"}, nil); err == nil {
		t.Fatal("limit not applied")
	}
	aurora.maxAccts = 1000

	// 消す（ローカルのアカウントとして消す＝管理画面の「消す」も今の provider で消す）
	if err := deleteLocalUser(ctx, f.userID); err != nil {
		t.Fatal(err)
	}
	if n := f.count("SELECT count(*) FROM auth_retired_login_ids WHERE login_id = $1", loginID); n != 1 {
		t.Fatal("login id not retired")
	}
	before := f.count("SELECT count(*) FROM users")
	_, err := findOrCreateAuroraAccount(ctx, bReq{Home: f.home, HomeName: "A"}, auroraAssertion{Sub: f.homeUser.String(), Gid: uuid.NewString(), Name: "saburo"}, nil)
	var ae *assertionRefusal
	if !errors.As(err, &ae) || ae.status != http.StatusForbidden || !strings.Contains(ae.msg, "消されています") {
		t.Fatalf("home login after the rescued account was deleted: %v", err)
	}
	if after := f.count("SELECT count(*) FROM users"); after != before {
		t.Fatalf("a new account was created: %d → %d", before, after)
	}
}

func callRescue(who, target uuid.UUID, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "id", Value: target.String()}}
	c.Set("userUUID", who)
	adminAuroraRescueHandler(c)
	return w
}

// TestRescueAdminReauth：管理者に 2 段階認証があれば、コードが無いと 400（mfa_required）、違うと 400、合えば通る。
// Google の管理者は、最近ログインし直していなければ 403（reauth_required）。名前が使われていれば、管理者の確かめの前に断る。
func TestRescueAdminReauth(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	t.Setenv("MFA_ENCRYPTION_KEY", strings.Repeat("m", 40))
	prof := &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(prof)
	defer psrv.Close()
	oldURL, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldURL, oldKey }()
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}

	f := readyAccount(t, ctx, "shiro@A")
	adminID, googleID, plainID := uuid.New(), uuid.New(), uuid.New()
	adminHash, _ := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	f.exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'admin', $2, $3, 'local', TRUE)`,
		adminID, randomLoginID(t, "admin"), string(adminHash))
	f.exec(`INSERT INTO users (id, username, email, provider, provider_id, is_admin) VALUES ($1, 'g', $2, 'google', $2, TRUE)`,
		googleID, googleID.String()+"@example.com")
	takenID := randomLoginID(t, "taken")
	f.exec(`INSERT INTO users (id, username, email, password_hash, provider) VALUES ($1, 'p', $2, $3, 'local')`, plainID, takenID, string(adminHash))
	secret := make([]byte, 20)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	enc, err := encryptMFASecret(adminID, secret)
	if err != nil {
		t.Fatal(err)
	}
	f.exec("INSERT INTO auth_mfa (user_id, secret_enc) VALUES ($1, $2)", adminID, enc)

	loginID := randomLoginID(t, "shiro")
	body := func(extra ...string) map[string]string {
		m := map[string]string{"login_id": loginID, "note": "test", "confirm_name": "shiro@A", "admin_password": "admin-password"}
		for i := 0; i+1 < len(extra); i += 2 {
			m[extra[i]] = extra[i+1]
		}
		return m
	}
	// 使われている名前は、管理者のパスワードが違っても（確かめの前に）400 の「もう使われています」
	if w := callRescue(adminID, f.userID, body("login_id", takenID, "admin_password", "wrong")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "もう使われています") {
		t.Fatalf("taken login id before reauth: %d %s", w.Code, w.Body)
	}
	if w := callRescue(adminID, f.userID, body()); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"mfa_required":true`) {
		t.Fatalf("no code: %d %s", w.Code, w.Body)
	}
	cur := time.Now().Unix() / totpPeriod
	wrong := "000000"
	for _, s := range []int64{cur - 1, cur, cur + 1} {
		if totpAt(secret, s) == wrong {
			wrong = "999999"
		}
	}
	if w := callRescue(adminID, f.userID, body("admin_code", wrong)); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong code: %d %s", w.Code, w.Body)
	}
	if w := callRescue(googleID, f.userID, body()); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "reauth_required") {
		t.Fatalf("google admin without recent login: %d %s", w.Code, w.Body)
	}
	if n := f.count("SELECT count(*) FROM users WHERE id = $1 AND provider = 'aurora'", f.userID); n != 1 {
		t.Fatal("switched before a successful reauth")
	}
	if w := callRescue(adminID, f.userID, body("admin_code", totpAt(secret, cur))); w.Code != http.StatusOK {
		t.Fatalf("right code: %d %s", w.Code, w.Body)
	}
}
