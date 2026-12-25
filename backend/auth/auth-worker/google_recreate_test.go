package main

// 消した Google のアカウントの作り直し（Docs/AuroraLoginIdServer.md 11 章の 3-2）。
// ID 鯖では同じ Google のアカウントで新しいアカウント（新しい UUID）を作り直せる。作品鯖（ID 鯖でない鯖）は今のまま断る。
// DB を使うので AURORA_TEST_PG・AURORA_TEST_REDIS があるときだけ動く。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

// fakeGoogle は Google のトークンの交換と userinfo の代わり（認可コードをそのまま Google の ID にする）。
func fakeGoogle(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": r.Form.Get("code"), "token_type": "Bearer", "expires_in": 3600})
		case "/userinfo":
			id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "email": id + "@example.com", "verified_email": true, "name": "G " + id})
		default:
			http.NotFound(w, r)
		}
	}))
	oldCfg, oldURL := googleOauthConfig, googleUserInfoURL
	googleOauthConfig = &oauth2.Config{ClientID: "x", ClientSecret: "y", Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}}
	googleUserInfoURL = srv.URL + "/userinfo"
	t.Cleanup(func() { srv.Close(); googleOauthConfig, googleUserInfoURL = oldCfg, oldURL })
}

// googleLogin は Google のコールバックを通し、行き先（/login?error=... か、コードを付けた成功の行き先）を返す。
func googleLogin(t *testing.T, googleID string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/auth/google/callback?state=st&code="+googleID, nil)
	c.Request.AddCookie(&http.Cookie{Name: oauthStateCookieName, Value: "st"})
	googleCallbackHandler(c)
	return w.Header().Get("Location")
}

func TestDeletedGoogleRecreate(t *testing.T) {
	ctx := testDB(t)
	fakeGoogle(t)
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "true")
	userOf := func(gid string) (uuid.UUID, bool) {
		var id uuid.UUID
		err := dbAuth.QueryRow(ctx, "SELECT id FROM users WHERE provider = 'google' AND provider_id = $1", gid).Scan(&id)
		return id, err == nil
	}
	row := func(id uuid.UUID) string {
		return scalar[string](t, ctx, "SELECT status || ' ' || COALESCE(provider_id, '-') || ' ' || email FROM users WHERE id = $1", id)
	}
	gid := "g" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	// ID 鯖：作る → 消す → 同じ Google のアカウントで新しいアカウントを作り直せる
	t.Setenv("ID_SERVER", "true")
	if loc := googleLogin(t, gid); strings.Contains(loc, "error=") {
		t.Fatalf("first login: %s", loc)
	}
	u1, ok := userOf(gid)
	if !ok {
		t.Fatal("no account created")
	}
	if _, st, msg := finishUserDeletion(ctx, u1, "google", nil, func() {}); st != 0 {
		t.Fatalf("delete: %d %s", st, msg)
	}
	if r := row(u1); r != "deleted_data - deleted:"+u1.String() {
		t.Fatalf("deleted row on the ID server: %s", r)
	}
	if loc := googleLogin(t, gid); strings.Contains(loc, "error=") {
		t.Fatalf("re-create: %s", loc)
	}
	u2, ok := userOf(gid)
	if !ok || u2 == u1 {
		t.Fatalf("re-created account: %v %s (old %s)", ok, u2, u1)
	}
	if r := row(u2); r != "active "+gid+" "+gid+"@example.com" {
		t.Fatalf("new account: %s", r)
	}
	if r := row(u1); r != "deleted_data - deleted:"+u1.String() {
		t.Fatalf("old row changed: %s", r)
	}

	// 前の版で消した行（provider_id とメールが残っている）も、ログインのときに外して作り直す
	old := uuid.New()
	gid2 := gid + "b"
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, email, provider, provider_id, status) VALUES ($1, $2, 'google', $3, 'deleted_data')`,
		old, gid2+"@example.com", gid2); err != nil {
		t.Fatal(err)
	}
	// 作らない設定（移し終わるまで）なら、外しても作らない
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "false")
	if loc := googleLogin(t, gid2); !strings.Contains(loc, "error=no_new_accounts") {
		t.Fatalf("re-create while GOOGLE_CREATE_ACCOUNTS=false: %s", loc)
	}
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "true")
	if loc := googleLogin(t, gid2); strings.Contains(loc, "error=") {
		t.Fatalf("re-create over a legacy row: %s", loc)
	}
	if u, ok := userOf(gid2); !ok || u == old || row(old) != "deleted_data - deleted:"+old.String() {
		t.Fatalf("legacy row: %v %s %s", ok, u, row(old))
	}

	// 作品鯖（ID 鯖でない）：今の決まりのまま。消しても provider_id は残り、作り直しを断る
	t.Setenv("ID_SERVER", "")
	gid3 := gid + "c"
	if loc := googleLogin(t, gid3); strings.Contains(loc, "error=") {
		t.Fatalf("work server login: %s", loc)
	}
	u3, _ := userOf(gid3)
	if _, st, _ := finishUserDeletion(ctx, u3, "google", nil, func() {}); st != 0 {
		t.Fatal("work server delete")
	}
	if r := row(u3); r != "deleted_data "+gid3+" "+gid3+"@example.com" {
		t.Fatalf("deleted row on a work server: %s", r)
	}
	if loc := googleLogin(t, gid3); !strings.Contains(loc, "error=account_disabled") {
		t.Fatalf("work server re-create: %s", loc)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users WHERE email LIKE $1", gid3+"%"); n != 1 {
		t.Fatalf("work server created a new account: %d", n)
	}
}
