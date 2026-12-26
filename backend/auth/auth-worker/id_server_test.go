package main

// ID_SERVER=true の試験（Docs/AuroraLoginIdServer.md 1.3・1.4・1.7。段階 I2）。
// Redis・DB を使うものは AURORA_TEST_REDIS・AURORA_TEST_PG があるときだけ動く。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestIDServerSettings(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{{"", false}, {"false", false}, {"true", true}, {" TRUE ", true}, {"1", false}} {
		t.Setenv("ID_SERVER", tc.v)
		if idServer() != tc.want {
			t.Errorf("ID_SERVER=%q: got %v", tc.v, !tc.want)
		}
	}
	// GOOGLE_CREATE_ACCOUNTS は既定 true（今の動き）。false と書いたときだけ作らない
	for _, tc := range []struct {
		v    string
		want bool
	}{{"", true}, {"true", true}, {"false", false}, {" False ", false}, {"no", true}} {
		t.Setenv("GOOGLE_CREATE_ACCOUNTS", tc.v)
		if googleCreateAccounts() != tc.want {
			t.Errorf("GOOGLE_CREATE_ACCOUNTS=%q: got %v", tc.v, !tc.want)
		}
	}
}

func TestConfigHandlerSiteRole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	get := func() map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		configHandler(c)
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	t.Setenv("ID_SERVER", "")
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "")
	if got := get(); got["site_role"] != "work" || got["google_create"] != true {
		t.Fatalf("work server config: %v", got)
	}
	t.Setenv("ID_SERVER", "true")
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "false")
	if got := get(); got["site_role"] != "id" || got["google_create"] != false {
		t.Fatalf("id server config: %v", got)
	}
}

// TestIDServerCodeFailLimits：ID 鯖は鯖全体の数で全員を止めない（1.7）。本人ごとと接続元 IP ごとで止める。
func TestIDServerCodeFailLimits(t *testing.T) {
	ctx := testRedis(t)
	aurora = auroraConfig{enabled: true, codeFailUser: 5, codeFailSite: 4, codeFailIP: 6, codeFailAlert: 10}
	t.Setenv("ID_SERVER", "true")

	// 本人ごと 5 回
	u1 := uuid.New()
	for i := 0; i < 5; i++ {
		if locked, _ := codeLockedOut(ctx, u1, "ipA"); locked {
			t.Fatalf("locked after %d failures", i)
		}
		recordCodeFailure(ctx, u1, "ipA")
	}
	if locked, _ := codeLockedOut(ctx, u1, "ipB"); !locked {
		t.Error("per-user limit not applied on the ID server")
	}
	// 鯖全体は codeFailSite（4）を超えているが、ほかの IP のほかの人は止まらない
	if locked, _ := codeLockedOut(ctx, uuid.New(), "ipB"); locked {
		t.Error("site-wide count must not lock everyone on the ID server")
	}
	// 同じ IP からは 6 回で、ほかの人も止まる（人を替えて数を増やされないように）
	recordCodeFailure(ctx, uuid.New(), "ipA")
	if locked, _ := codeLockedOut(ctx, uuid.New(), "ipA"); !locked {
		t.Error("per-IP limit not applied")
	}
	if ttl := redisClient.TTL(ctx, aCodeFailIPKey("ipA")).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("per-IP ttl %v", ttl)
	}
	// しきい値を超えても止めない（知らせるだけ。dbAuth が無いので記録は書かない）
	for i := 0; i < 10; i++ {
		recordCodeFailure(ctx, uuid.New(), "ipC"+string(rune('a'+i)))
	}
	if locked, _ := codeLockedOut(ctx, uuid.New(), "ipD"); locked {
		t.Error("alert threshold must not pause code entry")
	}

	// 作品鯖（ID_SERVER なし）は今までどおり鯖全体で止める
	t.Setenv("ID_SERVER", "")
	if locked, _ := codeLockedOut(ctx, uuid.New(), "ipD"); !locked {
		t.Error("work server must keep the site-wide limit")
	}
}

// TestIDSitesHandler：ID 鯖のトップの作品鯖の一覧。ログイン共有がオンの相手だけ、相手の画面の URL つき。
func TestIDSitesHandler(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	on, off, offline, noURL, local := randomNodeID(t), randomNodeID(t), randomNodeID(t), randomNodeID(t), randomNodeID(t)
	core := newFakeCore(randomNodeID(t),
		loginPeer{NodeID: on, Name: "作品鯖1", Online: true, RemoteLogin: true},
		loginPeer{NodeID: local, Name: "手元", Online: true, RemoteLogin: true},
		loginPeer{NodeID: off, Name: "共有オフ", Online: true, RemoteLogin: false},
		loginPeer{NodeID: offline, Name: "落ちている", Online: false, RemoteLogin: true},
		loginPeer{NodeID: noURL, Name: "URL なし", Online: true, RemoteLogin: true},
	)
	core.set("GET "+on+"/key", http.StatusOK, `{"kid":"x","pub":"x","web_origin":"https://works.example/"}`)
	core.set("GET "+noURL+"/key", http.StatusOK, `{"kid":"x","pub":"x","web_origin":"javascript:alert(1)"}`)
	core.set("GET "+local+"/key", http.StatusOK, `{"kid":"x","pub":"x","web_origin":"http://localhost:3000"}`)
	srv := httptest.NewServer(core)
	t.Cleanup(srv.Close)
	aurora = auroraConfig{enabled: true, coreURL: srv.URL}
	resetPeersCache()
	siteURLCache.Lock()
	siteURLCache.m = nil
	siteURLCache.Unlock()

	call := func() map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		idSitesHandler(c)
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// ID 鯖でないなら空
	t.Setenv("ID_SERVER", "")
	if got := call(); got["enabled"] != false || len(got["sites"].([]any)) != 0 {
		t.Fatalf("work server: %v", got)
	}

	t.Setenv("ID_SERVER", "true")
	got := call()
	sites := got["sites"].([]any)
	byName := map[string]map[string]any{}
	for _, s := range sites {
		m := s.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if len(sites) != 4 || byName["共有オフ"] != nil {
		t.Fatalf("sites: %v", sites)
	}
	if byName["作品鯖1"]["url"] != "https://works.example" || byName["作品鯖1"]["local"] != false {
		t.Errorf("url: %v", byName["作品鯖1"])
	}
	// 手元の網の中でしか開けない鯖（NAT の後ろの PC）は URL を出さず、local の印だけ
	if byName["手元"]["url"] != "" || byName["手元"]["local"] != true {
		t.Errorf("local site: %v", byName["手元"])
	}
	if byName["URL なし"]["url"] != "" || byName["落ちている"]["url"] != "" || byName["落ちている"]["online"] != false {
		t.Errorf("bad or offline: %v %v", byName["URL なし"], byName["落ちている"])
	}
	// 落ちている相手には聞きに行かない。URL は覚える（2 回目は聞かない）
	call()
	core.mu.Lock()
	hitsOn, hitsOff := core.hits["GET "+on+"/key"], core.hits["GET "+offline+"/key"]
	core.mu.Unlock()
	if hitsOn != 1 || hitsOff != 0 {
		t.Errorf("key hits: on=%d offline=%d", hitsOn, hitsOff)
	}
	if strings.Contains(string(mustJSON(t, got)), "javascript") {
		t.Error("unsafe origin passed through")
	}
}

// TestIDServerDeleteAccount：ID 鯖ではアカウントを消すとき、profile・team・MinIO・app-db を呼ばない（無いので失敗も出ない）。
func TestIDServerDeleteAccount(t *testing.T) {
	ctx := testDB(t)
	t.Setenv("ID_SERVER", "true")
	dbApp = nil
	minioClientProfile, minioClientGame, minioClientStaticSite, minioClientVideo, minioClientMusic = nil, nil, nil, nil, nil
	profileServiceURL, teamServiceURL = "http://127.0.0.1:1", "http://127.0.0.1:1"
	id := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, provider) VALUES ($1, 'del', $2, 'x', 'local')`,
		id, randomLoginID(t, "del")); err != nil {
		t.Fatal(err)
	}
	cleanup, status, msg := deleteUserAccount(ctx, id, "local")
	if status != 0 || msg != "" || len(cleanup) != 0 {
		t.Fatalf("delete on the ID server: status=%d msg=%q cleanup=%v", status, msg, cleanup)
	}
	var n int
	if err := dbAuth.QueryRow(ctx, "SELECT count(*) FROM users WHERE id = $1", id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("user row left: %d %v", n, err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLocalOrigin(t *testing.T) {
	for _, u := range []string{"http://localhost:3000", "http://127.0.0.1", "http://192.168.1.5:3000", "http://10.0.0.2",
		"http://172.20.0.3", "http://[fd00::1]:3000", "http://100.101.102.103:3000", "http://169.254.1.1",
		"http://myhost:3000", "http://pc.local", "https://atm.home.arpa", "http://x.lan", "http://a.internal", "http://foo.localhost:3000",
		"http://pc.localdomain", "http://atm.fritz.box", "http://x.test", "http://127.1:3000", "http://10.1",
		"http://192-168-1-5.nip.io:3000", "http://app.192.168.1.5.nip.io", "http://app-10-0-0-2.sslip.io", "http://0x7f000001",
		"http://[::ffff:192.168.1.5]", "http://router.home.lan"} {
		if !localOrigin(u) {
			t.Errorf("%s should be local", u)
		}
	}
	for _, u := range []string{"", "https://works.example", "https://atomosidea-web.tail1234.ts.net", "http://203.0.113.5:3000", "https://[2001:db8::1]",
		"https://203-0-113-5.nip.io", "https://app.8.8.8.8.sslip.io", "https://nip.io", "https://example.com.test.example"} {
		if localOrigin(u) {
			t.Errorf("%s should not be local", u)
		}
	}
}
