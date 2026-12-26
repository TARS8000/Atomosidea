package main

// 管理者による救済（Docs/AuroraLoginMove.md 7 章）のテスト。DB を使うものは AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

func TestRescueClockFrom(t *testing.T) {
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	before := start.Add(-48 * time.Hour)
	after := start.Add(48 * time.Hour)
	later := start.Add(72 * time.Hour)

	// 記録の無い鯖は、記録を始めた時刻から数える（すぐ救済できる扱いにしない）
	if got := rescueClockFrom(start, nil, nil, nil); !got.Equal(start) {
		t.Errorf("no records: %v", got)
	}
	// 記録を始める前の時刻は使わない
	if got := rescueClockFrom(start, &before, nil, nil); !got.Equal(start) {
		t.Errorf("old last_ok: %v", got)
	}
	// いちばん遅いもの
	if got := rescueClockFrom(start, &after, &later, nil); !got.Equal(later) {
		t.Errorf("removed after last ok: %v", got)
	}
	if got := rescueClockFrom(start, &later, &after, &before); !got.Equal(later) {
		t.Errorf("last ok latest: %v", got)
	}

	h := homeWatch{ClockFrom: start}
	if h.ready(start.Add(7*24*time.Hour - time.Second)) {
		t.Error("ready before 7 days")
	}
	if !h.ready(start.Add(7 * 24 * time.Hour)) {
		t.Error("not ready after 7 days")
	}
	if (homeWatch{}).ready(time.Now()) {
		t.Error("zero clock must not be ready")
	}
	// 届かなくてもログインが続く日数を短くしても、7 日より短くはならない。長ければそちらに合わせる
	aurora.grace = 24 * time.Hour
	if rescueWait() != 7*24*time.Hour {
		t.Errorf("rescueWait with 1 day grace = %v", rescueWait())
	}
	aurora.grace = 10 * 24 * time.Hour
	if rescueWait() != 10*24*time.Hour {
		t.Errorf("rescueWait with 10 days grace = %v", rescueWait())
	}
}

func TestRescueAccountProblem(t *testing.T) {
	cases := []struct {
		provider, status, state string
		admin                   bool
		want                    string
	}{
		{"aurora", "active", "ok", false, ""},
		{"aurora", "active", "gone", false, ""},
		{"aurora", "active", "revoked", false, ""},
		{"aurora", "active", "ok", true, "admin"},
		{"aurora", "suspended", "ok", false, "not_active"},
		{"aurora", "deleted_data", "ok", false, "not_active"},
		{"aurora", "active", "moved", false, "moved"},
		{"aurora", "active", "rescued", false, "rescued"},
		{"local", "active", "rescued", false, "rescued"},
		{"aurora", "active", "superseded", false, "rescued"},
		{"local", "active", "ok", false, "not_aurora"},
		{"google", "active", "ok", false, "not_aurora"},
	}
	for _, c := range cases {
		if got := rescueAccountProblem(c.provider, c.admin, c.status, c.state); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

func TestRescuedDisplayName(t *testing.T) {
	cases := map[string]string{
		"たろう@鯖A":       "たろう",
		"taro@a@b":     "taro",
		"taro＠鯖A":      "taro",
		"  hanako @x":  "hanako",
		"@鯖A":          "taro_1", // 空ならユーザー名
		"user@aurora":  "user",
		"":             "taro_1",
		"a\u202eb@x":   "taro_1", // 表示名の決まりに合わない
		"❤\ufe0fたろう@x": "❤たろう",   // 字形を選ぶ印は消す
	}
	for in, want := range cases {
		if got := rescuedDisplayName(in, "taro_1"); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

// ---- DB を使うもの ----

func randomNodeID(t *testing.T) string {
	t.Helper()
	const alpha = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] = alpha[int(b[i])%len(alpha)]
	}
	return string(b)
}

// randomLoginID は prefix_ と 8 文字の乱数のユーザー名（loginIDProblem に合う）。
func randomLoginID(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s_%x", prefix, b)
}

// rescueFixture はほかの鯖のアカウントを 1 つ作る。
type rescueFixture struct {
	ctx      context.Context
	t        *testing.T
	home     string
	userID   uuid.UUID
	homeUser uuid.UUID
	name     string
}

func newAuroraAccount(t *testing.T, ctx context.Context, home, name string) rescueFixture {
	t.Helper()
	f := rescueFixture{ctx: ctx, t: t, home: home, userID: uuid.New(), homeUser: uuid.New(), name: name}
	pid, err := auroraProviderID(home, f.homeUser.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider, provider_id, created_at) VALUES ($1, $2, $3, 'aurora', $3, now() - interval '60 days')`,
		f.userID, name, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name, last_login_at)
		VALUES ($1, $2, $3, 'A', now() - interval '30 days')`, f.userID, home, f.homeUser); err != nil {
		t.Fatal(err)
	}
	syncTestHomes(t, ctx)
	return f
}

func (f rescueFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := dbAuth.Exec(f.ctx, q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// setWatchStarted は記録を始めた時刻を動かす（表は 1 行だけ）。見回りは、いま成功していて、止まったことが無い扱いにする。
func setWatchStarted(t *testing.T, ctx context.Context, ago time.Duration) {
	t.Helper()
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_watch SET started_at = $1, last_seen_at = now(), resumed_at = NULL WHERE id = 1", time.Now().Add(-ago)); err != nil {
		t.Fatal(err)
	}
}

// TestRescueConditions：7 日届いていないときだけ救済できる（7.1）。鯖A が動いていれば、だれも 7 日使っていなくても救済できない。
// つながりを消しても・まとめて止めても、7 日は飛ばさない。管理者・止めているアカウントは対象外。
func TestRescueConditions(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	home := randomNodeID(t)
	f := newAuroraAccount(t, ctx, home, "たろう@A")
	admin := uuid.New()
	// ログイン ID に乱数を混ぜる（同じ DB で流し直しても「もう使われています」で落ちないように）
	idA, idB, idJ := randomLoginID(t, "taro"), randomLoginID(t, "taro"), randomLoginID(t, "jiro")
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	try := func(loginID string) error {
		_, err := rescueAccount(ctx, f.userID, admin, loginID, string(hash), "test", time.Now())
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		rr, ok := err.(*rescueRefusal)
		if !ok || rr.status != http.StatusForbidden {
			t.Fatalf("%s: want 403 refusal, got %v", what, err)
		}
	}

	// 1. 鯖A は動いている（edge の一覧でオンライン）が、だれも 7 日以上使っていない（最後のログインは 30 日前・セッションも無い）
	if err := observeAuroraHomes(ctx, loginPeers{Quarantined: &[]heldLoginPeer{}, NetOK: netYes(), Self: testSelf, Peers: []loginPeer{{NodeID: home, Online: true, RemoteLogin: false}}}); err != nil {
		t.Fatal(err)
	}
	refused("home online, nobody used it", try(idA))

	// 2. 最後に届いたのが 6 日前：まだ
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '6 days' WHERE node_id = $1", home)
	refused("6 days", try(idA))

	// 3. つながりを消した（一覧に無い）：消した時刻から 7 日を数える。すぐには救済できない
	if err := observeAuroraHomes(ctx, loginPeers{Quarantined: &[]heldLoginPeer{}, NetOK: netYes(), Self: testSelf}); err != nil {
		t.Fatal(err)
	}
	var removed *time.Time
	if err := dbAuth.QueryRow(ctx, "SELECT removed_at FROM auth_aurora_home_status WHERE node_id = $1", home).Scan(&removed); err != nil || removed == nil {
		t.Fatalf("removed_at not written: %v", err)
	}
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '20 days' WHERE node_id = $1", home)
	refused("peer just removed", try(idA))

	// 4. 一覧に戻ったら消えた時刻は消え、オフラインの相手には「届いた」を書かない
	if err := observeAuroraHomes(ctx, loginPeers{Quarantined: &[]heldLoginPeer{}, NetOK: netYes(), Self: testSelf, Peers: []loginPeer{{NodeID: home, Online: false}}}); err != nil {
		t.Fatal(err)
	}
	var lastOK time.Time
	if err := dbAuth.QueryRow(ctx, "SELECT removed_at, last_ok_at FROM auth_aurora_home_status WHERE node_id = $1", home).Scan(&removed, &lastOK); err != nil {
		t.Fatal(err)
	}
	if removed != nil || time.Since(lastOK) < 19*24*time.Hour {
		t.Fatalf("relisted offline: removed=%v last_ok=%v", removed, lastOK)
	}

	// 5. まとめて止めた：止めた時刻から数える。止めているあいだは、オンラインでも「届いた」を書かない
	f.exec("INSERT INTO auth_aurora_home_blocks (node_id, blocked_at) VALUES ($1, now() - interval '2 days')", home)
	if err := observeAuroraHomes(ctx, loginPeers{Quarantined: &[]heldLoginPeer{}, NetOK: netYes(), Self: testSelf, Peers: []loginPeer{{NodeID: home, Online: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := dbAuth.QueryRow(ctx, "SELECT last_ok_at FROM auth_aurora_home_status WHERE node_id = $1", home).Scan(&lastOK); err != nil || time.Since(lastOK) < 19*24*time.Hour {
		t.Fatalf("blocked home got last_ok: %v %v", lastOK, err)
	}
	refused("blocked 2 days ago", try(idA))
	f.exec("DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", home)

	// 6. 記録を始めたばかり（M2 を入れた直後）：記録の無い鯖もすぐには救済できない
	home2 := randomNodeID(t)
	f2 := newAuroraAccount(t, ctx, home2, "jiro@B")
	setWatchStarted(t, ctx, time.Hour)
	if _, err := rescueAccount(ctx, f2.userID, admin, idJ, string(hash), "test", time.Now()); err == nil {
		t.Fatal("rescued right after the watch started")
	}
	setWatchStarted(t, ctx, 30*24*time.Hour)

	// 7. 管理者・止めているアカウントは、7 日届いていなくても対象外
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '8 days', removed_at = now() - interval '8 days' WHERE node_id = $1", home)
	f.exec("UPDATE users SET is_admin = TRUE WHERE id = $1", f.userID)
	refused("admin", try(idA))
	f.exec("UPDATE users SET is_admin = FALSE, status = 'suspended' WHERE id = $1", f.userID)
	refused("suspended", try(idA))
	f.exec("UPDATE users SET status = 'active' WHERE id = $1", f.userID)

	// 8. 7 日たった：救済できる
	if err := try(idA); err != nil {
		t.Fatalf("rescue after 8 days: %v", err)
	}
	// 2 回目は断る
	refused("twice", try(idB))
}

// appRolePool は auth-db の init.sql と同じ権限のロール（users は SELECT・INSERT・UPDATE・DELETE だけ）でつなぐ。
func appRolePool(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
	for _, q := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rescue_test_app') THEN CREATE ROLE rescue_test_app NOLOGIN; END IF; END $$`,
		"GRANT USAGE ON SCHEMA public TO rescue_test_app",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rescue_test_app",
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rescue_test_app",
	} {
		if _, err := dbAuth.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE rescue_test_app")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// fakeProfile は profile-service の内部 API の代わり（表示名の書き換えを覚える）。
type fakeProfile struct {
	mu    sync.Mutex
	names map[string]string
}

func (p *fakeProfile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/internal/users/") || !strings.HasSuffix(r.URL.Path, "/username") ||
		r.Header.Get("X-Internal-Key") != internalAPIKey {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/users/"), "/username")
	var b struct {
		Username string `json:"username"`
	}
	_ = json.NewDecoder(r.Body).Decode(&b)
	p.mu.Lock()
	p.names[id] = b.Username
	p.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// TestRescueFlow：管理者の API で切り替える。users は ALTER せず（ALTER の権限の無いロールで）UPDATE する。
// そのあとユーザー名と仮パスワードで入れ、パスワードの変更を求められる。表示名は「@」以降を落とす。is_admin は FALSE のまま。
// 鯖A が戻ってきて鯖A の証明で入ろうとしても 403 で、新しいアカウントも作らない。
func TestRescueFlow(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	dsn := os.Getenv("AURORA_TEST_PG")
	superPool := dbAuth
	prof := &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(prof)
	defer psrv.Close()
	oldProfileURL, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	defer func() { profileServiceURL, internalAPIKey = oldProfileURL, oldKey }()
	jwtSecret = []byte(strings.Repeat("k", 32))
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), grace: 7 * 24 * time.Hour, sessMax: 30 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)

	home := randomNodeID(t)
	f := newAuroraAccount(t, ctx, home, "たろう@鯖A")
	other := newAuroraAccount(t, ctx, randomNodeID(t), "hanako@C") // 届いている鯖の人
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", home)
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now())", other.home)
	// 作品の代わり：ログインのセッション（切り替えで消える）
	sid := uuid.New()
	now := time.Now()
	f.exec(`INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'test')`, sid, f.userID, []byte(sid.String()), uuid.NewString(), now.Add(15*time.Minute), now.Add(24*time.Hour), now.Add(30*24*time.Hour))
	f.exec(`INSERT INTO auth_aurora_sessions (session_id, user_id, home_node_id, grant_id) VALUES ($1, $2, $3, $4)`, sid, f.userID, home, uuid.New())

	adminID, plainID := uuid.New(), uuid.New()
	adminHash, _ := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	f.exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'admin', $2, $3, 'local', TRUE), ($4, 'plain', $5, $3, 'local', FALSE)`,
		adminID, "admin_"+adminID.String()[:8], string(adminHash), plainID, "plain_"+plainID.String()[:8])
	f.exec("INSERT INTO auth_retired_login_ids (login_id) VALUES ('old_name') ON CONFLICT DO NOTHING")

	// ここから先は、アプリと同じ権限のロールで動かす
	app := appRolePool(t, ctx, dsn)
	dbAuth = app
	defer func() { dbAuth = superPool }()
	if _, err := dbAuth.Exec(ctx, "ALTER TABLE users ADD COLUMN rescue_probe TEXT"); err == nil {
		t.Fatal("the app role can ALTER users; the test would not prove anything")
	}
	columns := func() string {
		var s string
		if err := superPool.QueryRow(ctx, `SELECT string_agg(column_name || ':' || data_type || ':' || is_nullable, ',' ORDER BY ordinal_position)
			FROM information_schema.columns WHERE table_name = 'users'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := columns()

	call := func(who uuid.UUID, target uuid.UUID, body any) *httptest.ResponseRecorder {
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
	flowID := randomLoginID(t, "taro")
	good := map[string]string{"login_id": strings.ToUpper(flowID), "note": "非公開の作品の題名で確かめた", "confirm_name": "たろう@鯖A", "admin_password": "admin-password"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}

	if w := call(plainID, f.userID, good); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, other.userID, with("confirm_name", "hanako@C")); w.Code != http.StatusForbidden {
		t.Fatalf("home reached recently: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("confirm_name", "たろう")); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong confirm name: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("login_id", "ab@c")); w.Code != http.StatusBadRequest {
		t.Fatalf("bad login id: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("login_id", "admin")); w.Code != http.StatusBadRequest {
		t.Fatalf("reserved login id: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("login_id", "old_name")); w.Code != http.StatusBadRequest {
		t.Fatalf("retired login id: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("note", " ")); w.Code != http.StatusBadRequest {
		t.Fatalf("empty note: %d %s", w.Code, w.Body)
	}
	if w := call(adminID, f.userID, with("admin_password", "wrong-password")); w.Code == http.StatusOK {
		t.Fatalf("wrong admin password accepted: %s", w.Body)
	}
	if w := call(adminID, f.userID, with("login_id", "plain_"+plainID.String()[:8])); w.Code != http.StatusBadRequest {
		t.Fatalf("taken login id: %d %s", w.Code, w.Body)
	}

	w := call(adminID, f.userID, good)
	if w.Code != http.StatusOK {
		t.Fatalf("rescue: %d %s", w.Code, w.Body)
	}
	var resp struct {
		Temp     string `json:"temp_password"`
		LoginID  string `json:"login_id"`
		Username string `json:"username"`
		Warning  string `json:"warning"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Temp) != 14 || resp.LoginID != flowID || resp.Username != "たろう" || resp.Warning != "" {
		t.Fatalf("response: %+v %v", resp, err)
	}
	if after := columns(); after != before {
		t.Fatalf("users columns changed:\n%s\n%s", before, after)
	}

	// users の行：ふつうのアカウントの形。id・作った日はそのまま、is_admin は FALSE
	var (
		provider, email, username, status string
		providerID                        *string
		isAdmin, mustChange               bool
		created                           time.Time
	)
	if err := superPool.QueryRow(ctx, `SELECT provider, email, provider_id, username, is_admin, status, created_at FROM users WHERE id = $1`, f.userID).
		Scan(&provider, &email, &providerID, &username, &isAdmin, &status, &created); err != nil {
		t.Fatal(err)
	}
	if provider != "local" || email != flowID || providerID != nil || username != "たろう" || isAdmin || status != "active" || time.Since(created) < 59*24*time.Hour {
		t.Fatalf("user row: %s %s %v %s admin=%v %s %v", provider, email, providerID, username, isAdmin, status, created)
	}
	if err := superPool.QueryRow(ctx, "SELECT must_change FROM auth_password_state WHERE user_id = $1", f.userID).Scan(&mustChange); err != nil || !mustChange {
		t.Fatalf("must_change: %v %v", mustChange, err)
	}
	var state string
	var n int
	if err := superPool.QueryRow(ctx, "SELECT home_state FROM test_acct_home WHERE user_id = $1", f.userID).Scan(&state); err != nil || state != "rescued" {
		t.Fatalf("home_state: %q %v", state, err)
	}
	if err := superPool.QueryRow(ctx, "SELECT count(*) FROM auth_sessions WHERE user_id = $1", f.userID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions left: %d %v", n, err)
	}
	if err := superPool.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_rescues WHERE user_id = $1 AND admin_id = $2 AND login_id = $3 AND profile_synced", f.userID, adminID, flowID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rescue record: %d %v", n, err)
	}
	prof.mu.Lock()
	if prof.names[f.userID.String()] != "たろう" {
		t.Errorf("profile name = %q", prof.names[f.userID.String()])
	}
	prof.mu.Unlock()

	// ユーザー名と仮パスワードで入れる（パスワードの変更を求められる）
	login := func(user, pass string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"username": user, "password": pass})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
		c.Request.Header.Set("Content-Type", "application/json")
		loginHandler(c)
		return w
	}
	lw := login(strings.ToUpper(flowID), resp.Temp)
	if lw.Code != http.StatusOK || !strings.Contains(lw.Body.String(), `"must_change_password":true`) {
		t.Fatalf("local login: %d %s", lw.Code, lw.Body)
	}
	if lw := login(flowID, "wrong-password"); lw.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", lw.Code)
	}

	// 2 回目・止める・戻すは断る
	if w := call(adminID, f.userID, with("confirm_name", "たろう")); w.Code != http.StatusForbidden {
		t.Fatalf("second rescue: %d %s", w.Code, w.Body)
	}

	// 鯖A が戻ってきた：鯖A の証明で入ろうとしても 403。新しいアカウントも作らない
	var usersBefore int
	_ = superPool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&usersBefore)
	aurora.maxAccts, aurora.newDay = 1000, 20
	_, err := findOrCreateAuroraAccount(ctx, bReq{Home: home, HomeName: "鯖A"}, auroraAssertion{Sub: f.homeUser.String(), Gid: uuid.NewString(), Name: "たろう"}, nil)
	ae, ok := err.(*assertionRefusal)
	if !ok || ae.status != http.StatusForbidden || !strings.Contains(ae.msg, "ふつうのアカウントに切り替えました") {
		t.Fatalf("login from home after rescue: %v", err)
	}
	var usersAfter int
	_ = superPool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&usersAfter)
	if usersAfter != usersBefore {
		t.Fatalf("a new account was created: %d → %d", usersBefore, usersAfter)
	}
	if err := superPool.QueryRow(ctx, "SELECT is_admin FROM users WHERE id = $1", f.userID).Scan(&isAdmin); err != nil || isAdmin {
		t.Fatalf("is_admin after all: %v %v", isAdmin, err)
	}
	// 本人が消したあとでも（users の行が無い）、鯖A の証明で新しいアカウントを作らない
	f.exec("DELETE FROM users WHERE id = $1", f.userID)
	_, err = findOrCreateAuroraAccount(ctx, bReq{Home: home, HomeName: "鯖A"}, auroraAssertion{Sub: f.homeUser.String(), Gid: uuid.NewString(), Name: "たろう"}, nil)
	if ae, ok := err.(*assertionRefusal); !ok || ae.status != http.StatusForbidden {
		t.Fatalf("login from home after the rescued account was deleted: %v", err)
	}
	_ = superPool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&usersAfter)
	if usersAfter != usersBefore-1 {
		t.Fatalf("users after delete: %d → %d", usersBefore, usersAfter)
	}

	// ほかの鯖のアカウント（救済していない）は、今までどおり鯖A の証明で入れる
	u, err := findOrCreateAuroraAccount(ctx, bReq{Home: other.home, HomeName: "C"}, auroraAssertion{Sub: other.homeUser.String(), Gid: uuid.NewString(), Name: "hanako"}, nil)
	if err != nil || u.ID != other.userID {
		t.Fatalf("normal aurora login: %v %v", u.ID, err)
	}
}
