package main

// LOCAL_LOGIN_MODE=admin_only の試験（Docs/AuroraLoginIdServer.md 1.2・1.7。段階 I1）。
// DB を使うものは AURORA_TEST_PG・AURORA_TEST_REDIS があるときだけ動く。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func TestLocalLoginModeValues(t *testing.T) {
	for _, tc := range []struct{ v, want string }{
		{"", "all"}, {"all", "all"}, {" ALL ", "all"}, {"admin_only", "admin_only"}, {"Admin_Only", "admin_only"},
		// 書き間違いは閉じる側（admin_only）に倒す
		{"adminonly", "admin_only"}, {"none", "admin_only"},
	} {
		t.Setenv("LOCAL_LOGIN_MODE", tc.v)
		if got := localLoginMode(); got != tc.want {
			t.Errorf("LOCAL_LOGIN_MODE=%q: got %q want %q", tc.v, got, tc.want)
		}
	}
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", " abc ")
	if !isDefaultHome("abc") || isDefaultHome("abd") || isDefaultHome("") {
		t.Fatal("isDefaultHome")
	}
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", "")
	if isDefaultHome("") {
		t.Fatal("empty default home must match nothing")
	}
}

func TestConfigHandlerLocalLogin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", strings.Repeat("a", 32))
	t.Setenv("ADMIN_REGISTRATION_DISABLED", "true")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	configHandler(c)
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["local_login"] != "admin_only" || got["default_home"] != strings.Repeat("a", 32) || got["admin_registration"] != false {
		t.Fatalf("config: %v", got)
	}
	// admin_only では一般の登録を断るので、LOCAL_REGISTRATION_ENABLED=true でも false を返す（I5 の 9）
	t.Setenv("LOCAL_REGISTRATION_ENABLED", "true")
	for _, c := range []struct {
		mode string
		want bool
	}{{"admin_only", false}, {"all", true}} {
		t.Setenv("LOCAL_LOGIN_MODE", c.mode)
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		configHandler(ctx)
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["local_registration"] != c.want {
			t.Fatalf("%s: local_registration = %v", c.mode, got["local_registration"])
		}
	}
}

// adminOnlyFixture は、管理者・一般・救済した人・2 段階認証のある一般・Google の人を作る。
type adminOnlyFixture struct {
	ctx                                     context.Context
	admin, plain, rescued, mfaUser, googleU uuid.UUID
	adminID, plainID, rescuedID, mfaID      string
	secret                                  []byte
}

const adminOnlyTestPassword = "correct-horse-battery"

func newAdminOnlyFixture(t *testing.T) adminOnlyFixture {
	t.Helper()
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	jwtSecret = []byte(strings.Repeat("k", 32))
	t.Setenv("MFA_ENCRYPTION_KEY", strings.Repeat("m", 40))
	aurora = auroraConfig{grace: 7 * 24 * time.Hour, sessMax: 30 * 24 * time.Hour}
	f := adminOnlyFixture{ctx: ctx, admin: uuid.New(), plain: uuid.New(), rescued: uuid.New(), mfaUser: uuid.New(), googleU: uuid.New(),
		adminID: randomLoginID(t, "adm"), plainID: randomLoginID(t, "pln"), rescuedID: randomLoginID(t, "rsc"), mfaID: randomLoginID(t, "mfa")}
	hash, _ := bcrypt.GenerateFromPassword([]byte(adminOnlyTestPassword), bcrypt.MinCost)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES
		($1, 'admin', $2, $9, 'local', TRUE), ($3, 'plain', $4, $9, 'local', FALSE),
		($5, 'rescued', $6, $9, 'local', FALSE), ($7, 'mfa', $8, $9, 'local', FALSE)`,
		f.admin, f.adminID, f.plain, f.plainID, f.rescued, f.rescuedID, f.mfaUser, f.mfaID, string(hash))
	exec(`INSERT INTO users (id, username, email, provider, provider_id) VALUES ($1, 'g', $2, 'google', $2)`, f.googleU, f.googleU.String()+"@example.com")
	// 救済した人：ホームの行は残り、home_state = 'rescued'（aurora_rescue.go と同じ形）
	exec(`INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name, home_state) VALUES ($1, $2, $3, 'A', 'rescued')`,
		f.rescued, randomNodeID(t), uuid.New())
	f.secret = make([]byte, 20)
	if _, err := rand.Read(f.secret); err != nil {
		t.Fatal(err)
	}
	enc, err := encryptMFASecret(f.mfaUser, f.secret)
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO auth_mfa (user_id, secret_enc) VALUES ($1, $2)", f.mfaUser, enc)
	return f
}

func postJSON(h gin.HandlerFunc, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		c.Request.AddCookie(cookie)
	}
	h(c)
	return w
}

func refreshCookieOf(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, ck := range w.Result().Cookies() {
		if ck.Name == refreshCookieName && ck.Value != "" {
			return ck
		}
	}
	t.Fatalf("no refresh cookie in %s", w.Body)
	return nil
}

func failureCount(t *testing.T, ctx context.Context, loginID string) int64 {
	t.Helper()
	n, _ := redisClient.Get(ctx, loginFailureKey(loginID)).Int64()
	return n
}

// TestAdminOnlyLogin：admin_only では、管理者と救済した人だけがパスワードで入れる。
// 一般の人は 403 で、失敗の数は消さない。2 段階認証のある人は 2 段目のあとで断る（L-2-1 の順番）。
func TestAdminOnlyLogin(t *testing.T) {
	f := newAdminOnlyFixture(t)
	login := func(id, pass string) *httptest.ResponseRecorder {
		return postJSON(loginHandler, map[string]string{"username": id, "password": pass}, nil)
	}

	// all（既定）：一般の人も入れる（今の動き）
	t.Setenv("LOCAL_LOGIN_MODE", "")
	if w := login(f.plainID, adminOnlyTestPassword); w.Code != http.StatusOK {
		t.Fatalf("all mode: %d %s", w.Code, w.Body)
	}

	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	// 間違ったパスワードは今までどおり 401（admin_only でも「いるかどうか」を漏らさない）
	w := login(f.plainID, "wrong-password")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d %s", w.Code, w.Body)
	}
	// ID 鯖へ移した人が前のユーザー名で入ろうとしたときのため「ID 鯖でログイン」へ案内する（I5 の 8）。
	// いるユーザー名・いないユーザー名・移したユーザー名で同じ文（ユーザー名があるかどうかを漏らさない）
	wrong := w.Body.String()
	if !strings.Contains(wrong, "「ID 鯖でログイン」") {
		t.Fatalf("admin_only 401 lacks the ID server hint: %s", wrong)
	}
	if w := login("no-such-user-"+uuid.NewString()[:8], "wrong-password"); w.Code != http.StatusUnauthorized || w.Body.String() != wrong {
		t.Fatalf("unknown user: %d %s", w.Code, w.Body)
	}
	var origHash string
	if err := dbAuth.QueryRow(f.ctx, "SELECT password_hash FROM users WHERE id = $1", f.plain).Scan(&origHash); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(f.ctx, "UPDATE users SET provider = 'aurora', password_hash = NULL, email = $2 WHERE id = $1", f.plain,
		strings.Repeat("b", 32)+":"+f.plain.String()); err != nil {
		t.Fatal(err)
	}
	if w := login(f.plainID, adminOnlyTestPassword); w.Code != http.StatusUnauthorized || w.Body.String() != wrong {
		t.Fatalf("migrated user with the old password: %d %s", w.Code, w.Body)
	}
	if _, err := dbAuth.Exec(f.ctx, "UPDATE users SET provider = 'local', password_hash = $2, email = $3 WHERE id = $1", f.plain,
		origHash, f.plainID); err != nil {
		t.Fatal(err)
	}
	redisClient.Del(f.ctx, loginFailureKey(f.plainID))
	recordLoginFailure(f.ctx, f.plainID)
	if n := failureCount(t, f.ctx, f.plainID); n != 1 {
		t.Fatalf("failures after a wrong password = %d", n)
	}
	w = login(f.plainID, adminOnlyTestPassword)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"admin_only"`) || strings.Contains(w.Body.String(), "token") {
		t.Fatalf("general user in admin_only: %d %s", w.Code, w.Body)
	}
	if n := failureCount(t, f.ctx, f.plainID); n != 1 {
		t.Fatalf("403 must not clear failures: %d", n)
	}
	var n int
	if err := dbAuth.QueryRow(f.ctx, "SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.plain).Scan(&n); err != nil || n != 1 {
		// all のときの 1 つだけ（403 でセッションを作らない）
		t.Fatalf("sessions of the general user: %d %v", n, err)
	}
	if w := login(f.adminID, adminOnlyTestPassword); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"token"`) {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	if w := login(f.rescuedID, adminOnlyTestPassword); w.Code != http.StatusOK {
		t.Fatalf("rescued user (D-1): %d %s", w.Code, w.Body)
	}

	// 2 段階認証のある一般の人：パスワードのあとは引換券（403 にしない）。2 段目が通ったあとで 403、失敗の数は消さない
	w = login(f.mfaID, adminOnlyTestPassword)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mfa_required":true`) {
		t.Fatalf("mfa user first step: %d %s", w.Code, w.Body)
	}
	var first struct {
		Token string `json:"mfa_token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	redisClient.Set(f.ctx, loginFailureKey(f.mfaID), 2, time.Hour)
	code := totpAt(f.secret, time.Now().Unix()/totpPeriod)
	w = postJSON(loginMFAHandler, map[string]string{"mfa_token": first.Token, "code": code}, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"admin_only"`) {
		t.Fatalf("mfa user second step: %d %s", w.Code, w.Body)
	}
	if n := failureCount(t, f.ctx, f.mfaID); n != 2 {
		t.Fatalf("403 after mfa must not clear failures: %d", n)
	}
	if err := dbAuth.QueryRow(f.ctx, "SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.mfaUser).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions of the mfa user: %d %v", n, err)
	}

	// 切り替えの前に出た引換券でも、切り替えたあとは入れない
	t.Setenv("LOCAL_LOGIN_MODE", "all")
	w = login(f.mfaID, adminOnlyTestPassword)
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	code = totpAt(f.secret, time.Now().Unix()/totpPeriod+1)
	if w := postJSON(loginMFAHandler, map[string]string{"mfa_token": first.Token, "code": code}, nil); w.Code != http.StatusForbidden {
		t.Fatalf("challenge issued before the switch: %d %s", w.Code, w.Body)
	}
}

// TestAdminOnlyRefresh：admin_only に切り替えたら、一般のローカル・Google のセッションは作り直さずに消す。
// 管理者・救済した人は続けられる。起動のときの掃除（revokeAdminOnlySessions）も同じ人だけを消す。
func TestAdminOnlyRefresh(t *testing.T) {
	f := newAdminOnlyFixture(t)
	t.Setenv("LOCAL_LOGIN_MODE", "all")
	cookies := map[uuid.UUID]*http.Cookie{}
	for _, id := range []struct {
		u  uuid.UUID
		id string
	}{{f.admin, f.adminID}, {f.plain, f.plainID}, {f.rescued, f.rescuedID}} {
		w := postJSON(loginHandler, map[string]string{"username": id.id, "password": adminOnlyTestPassword}, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("login %s: %d %s", id.id, w.Code, w.Body)
		}
		cookies[id.u] = refreshCookieOf(t, w)
	}

	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	w := postJSON(refreshHandler, nil, cookies[f.plain])
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "ID 鯖") {
		t.Fatalf("general refresh: %d %s", w.Code, w.Body)
	}
	var n int
	if err := dbAuth.QueryRow(f.ctx, "SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.plain).Scan(&n); err != nil || n != 0 {
		t.Fatalf("general session must be deleted: %d %v", n, err)
	}
	for _, u := range []uuid.UUID{f.admin, f.rescued} {
		if w := postJSON(refreshHandler, nil, cookies[u]); w.Code != http.StatusOK {
			t.Fatalf("refresh %s: %d %s", u, w.Code, w.Body)
		}
	}

	// 起動のときの掃除：Google の人・一般の人のセッションを消し、管理者・救済した人・ほかの鯖のアカウントは残す
	aur := newAuroraAccount(t, f.ctx, randomNodeID(t), "hana@A")
	now := time.Now()
	for _, u := range []uuid.UUID{f.googleU, f.plain, f.admin, f.rescued, aur.userID} {
		sid := uuid.New()
		if _, err := dbAuth.Exec(f.ctx, `INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, sid, u, []byte(sid.String()), uuid.NewString(), now.Add(15*time.Minute), now.Add(time.Hour), now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LOCAL_LOGIN_MODE", "all")
	revokeAdminOnlySessions(f.ctx) // all では何もしない
	count := func(u uuid.UUID) int {
		var n int
		_ = dbAuth.QueryRow(f.ctx, "SELECT count(*) FROM auth_sessions WHERE user_id = $1", u).Scan(&n)
		return n
	}
	if count(f.googleU) != 1 || count(f.plain) != 1 {
		t.Fatal("all mode must not revoke sessions")
	}
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	revokeAdminOnlySessions(f.ctx)
	if count(f.googleU) != 0 || count(f.plain) != 0 {
		t.Fatalf("general sessions left: google %d plain %d", count(f.googleU), count(f.plain))
	}
	if count(f.admin) == 0 || count(f.rescued) == 0 || count(aur.userID) != 1 {
		t.Fatalf("kept sessions: admin %d rescued %d aurora %d", count(f.admin), count(f.rescued), count(aur.userID))
	}
}

// TestAdminOnlyRegisterAndGoogle：admin_only では一般の登録を LOCAL_REGISTRATION_ENABLED に関係なく断り、
// 管理者コードの登録だけ通す。/oauth/exchange も 403。ADMIN_REGISTRATION_DISABLED=true なら管理者の登録も断る。
func TestAdminOnlyRegisterAndGoogle(t *testing.T) {
	f := newAdminOnlyFixture(t)
	oldCode := adminRegistrationCode
	adminRegistrationCode = strings.Repeat("c", 24)
	defer func() { adminRegistrationCode = oldCode }()
	oldProfileURL := profileServiceURL
	profileServiceURL = "http://127.0.0.1:1" // プロフィールは作れなくてよい（ログに出るだけ）
	defer func() { profileServiceURL = oldProfileURL }()

	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	t.Setenv("LOCAL_REGISTRATION_ENABLED", "true") // 書き間違えても一般の登録は通らない
	reg := func(extra map[string]string) *httptest.ResponseRecorder {
		body := map[string]string{"username": randomLoginID(t, "new"), "password": adminOnlyTestPassword}
		for k, v := range extra {
			body[k] = v
		}
		return postJSON(registerHandler, body, nil)
	}
	if w := reg(nil); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"admin_only"`) {
		t.Fatalf("general register: %d %s", w.Code, w.Body)
	}
	if w := reg(map[string]string{"adminCode": adminRegistrationCode}); w.Code != http.StatusCreated {
		t.Fatalf("admin register: %d %s", w.Code, w.Body)
	}
	t.Setenv("ADMIN_REGISTRATION_DISABLED", "true")
	if w := reg(map[string]string{"adminCode": adminRegistrationCode}); w.Code != http.StatusForbidden {
		t.Fatalf("admin register while disabled: %d %s", w.Code, w.Body)
	}

	// Google：コールバックが出した 1 回きりのコードがあっても、admin_only ではセッションにしない
	redisClient.Set(f.ctx, oauthCodeKeyPrefix+"testcode", f.googleU.String(), time.Minute)
	if w := postJSON(oauthExchangeHandler, map[string]string{"code": "testcode"}, nil); w.Code != http.StatusForbidden {
		t.Fatalf("oauth exchange: %d %s", w.Code, w.Body)
	}
	t.Setenv("LOCAL_LOGIN_MODE", "all")
	if w := postJSON(oauthExchangeHandler, map[string]string{"code": "testcode"}, nil); w.Code != http.StatusOK {
		t.Fatalf("oauth exchange in all mode: %d %s", w.Code, w.Body)
	}
}

// TestRespondWithLoginGuard：口ごとの断りを抜けても、セッションを作る手前で断る。共通ログインのセッション（Home あり）は通す。
func TestRespondWithLoginGuard(t *testing.T) {
	f := newAdminOnlyFixture(t)
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	respondWithLogin(c, http.StatusOK, sessionUser{ID: f.googleU, Username: "g", CreatedAt: time.Now()}, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("guard: %d %s", w.Code, w.Body)
	}
	if ok, err := localSessionAllowed(f.ctx, dbAuth, f.googleU, false); ok || err != nil {
		t.Fatalf("google user allowed: %v %v", ok, err)
	}
	if ok, err := localSessionAllowed(f.ctx, dbAuth, f.rescued, false); !ok || err != nil {
		t.Fatalf("rescued user refused: %v %v", ok, err)
	}
}

// TestDefaultHomeLimits：既定のホーム（ID 鯖）には、ホームごとの 1 時間の上限を掛けない。IP ごとの上限は残す（1.7）。
func TestDefaultHomeLimits(t *testing.T) {
	ctx := testRedis(t)
	idHome, other := randomNodeID(t), randomNodeID(t)
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	aurora = auroraConfig{startIP: 1000, startHome: 2, pendingHome: 1000}
	now := time.Now()
	for i := 0; i < 5; i++ {
		msg, err := startAllowed(ctx, "ip"+strings.Repeat("x", i), idHome, now)
		if err != nil || msg != "" {
			t.Fatalf("default home start %d: %q %v", i, msg, err)
		}
	}
	var refused bool
	for i := 0; i < 5; i++ {
		msg, err := startAllowed(ctx, "ipo"+strings.Repeat("x", i), other, now)
		if err != nil {
			t.Fatal(err)
		}
		refused = refused || msg != ""
	}
	if !refused {
		t.Fatal("other homes must keep the per-home limit")
	}
	aurora.startIP = 2
	var ipRefused bool
	for i := 0; i < 4; i++ {
		msg, _ := startAllowed(ctx, "same-ip", idHome, now)
		ipRefused = ipRefused || msg != ""
	}
	if !ipRefused {
		t.Fatal("the per-IP limit must stay for the default home")
	}
}

// TestDefaultHomeNewAccountLimit：既定のホームの人は、1 日の数・全体の数の上限に当たらずにアカウントを作れる。ほかのホームは今のまま。
func TestDefaultHomeNewAccountLimit(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	idHome, other := randomNodeID(t), randomNodeID(t)
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), grace: 7 * 24 * time.Hour, sessMax: 30 * 24 * time.Hour,
		maxAccts: 1000000, newDay: 0}
	if _, err := findOrCreateAuroraAccount(ctx, bReq{Home: idHome, HomeName: "ID"}, auroraAssertion{Sub: uuid.NewString(), Gid: uuid.NewString(), Name: "taro"}, nil); err != nil {
		t.Fatalf("default home new account: %v", err)
	}
	_, err := findOrCreateAuroraAccount(ctx, bReq{Home: other, HomeName: "B"}, auroraAssertion{Sub: uuid.NewString(), Gid: uuid.NewString(), Name: "jiro"}, nil)
	if ae, ok := err.(*assertionRefusal); !ok || ae.status != http.StatusForbidden {
		t.Fatalf("other home must keep the limit: %v", err)
	}

	// 全体の数（AURORA_LOGIN_MAX_ACCOUNTS）は既定のホームの人を除いて数える（オーナーの決定）
	if _, err := dbAuth.Exec(ctx, "TRUNCATE auth_aurora_accounts, auth_aurora_account_homes"); err != nil {
		t.Fatal(err)
	}
	aurora.maxAccts, aurora.newDay = 2, 1000000
	create := func(home string) error {
		_, err := findOrCreateAuroraAccount(ctx, bReq{Home: home, HomeName: "x"}, auroraAssertion{Sub: uuid.NewString(), Gid: uuid.NewString(), Name: "n"}, nil)
		return err
	}
	for i := 0; i < 3; i++ { // ID 鯖の人は上限を超えて作れる
		if err := create(idHome); err != nil {
			t.Fatalf("default home account %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ { // ID 鯖の人が 3 人いても、ほかのホームは 2 人まで作れる
		if err := create(other); err != nil {
			t.Fatalf("other home account %d with default-home accounts over the limit: %v", i, err)
		}
	}
	if ae, ok := create(other).(*assertionRefusal); !ok || ae.status != http.StatusForbidden {
		t.Fatal("other home over the limit must be refused")
	}
	// 既定のホームを決めていなければ、今までどおり全員を数える
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", "")
	if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_accounts WHERE user_id IN (SELECT user_id FROM auth_aurora_account_homes WHERE home_node_id = $1)", other); err != nil {
		t.Fatal(err)
	}
	if ae, ok := create(other).(*assertionRefusal); !ok || ae.status != http.StatusForbidden {
		t.Fatal("without a default home, every account must be counted")
	}
}
