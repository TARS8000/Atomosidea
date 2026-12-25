package core

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/protocol"
)

// fakeAuthSite は /api/auth/me だけに答える偽の nginx。
func fakeAuthSite(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/auth/me" {
		http.NotFound(w, r)
		return
	}
	switch r.Header.Get("Authorization") {
	case "Bearer admintoken", "Bearer admintoken2":
		writeJ(w, 200, `{"id":"u1","isAdmin":true,"status":"active"}`)
	case "Bearer usertoken":
		writeJ(w, 200, `{"id":"u2","isAdmin":false,"status":"active"}`)
	case "Bearer inactive":
		writeJ(w, 200, `{"id":"u3","isAdmin":true,"status":"suspended"}`)
	case "Bearer broken":
		writeJ(w, 500, `{"error":"db"}`)
	default:
		writeJ(w, 401, `{"error":"unauthorized"}`)
	}
}

// adminEdge は管理者向けの内部 API に答える偽の edge。
func adminEdge(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(protocol.HeaderInternalKey) != testKey {
		writeJ(w, 401, `{"error":"bad key"}`)
		return
	}
	switch {
	case r.URL.Path == "/internal/v1/status":
		setJunk(w)
		writeJ(w, 200, `{"node_id":"x","peers":[]}`)
	case r.URL.Path == "/internal/v1/events":
		writeJ(w, 200, `{"events":[]}`)
	case r.URL.Path == "/internal/v1/invite":
		writeJ(w, 200, `{"code":"AURORA1-xxx"}`)
	case r.URL.Path == "/internal/v1/invites/inspect" && r.Method == "POST":
		writeJ(w, 200, `{"node_id":"`+nodeA+`","already_registered":false}`)
	case r.URL.Path == "/internal/v1/peers" && r.Method == "POST":
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "expired") {
			writeJ(w, 400, `{"error":"invite expired"}`)
			return
		}
		writeJ(w, 200, `{"node_id":"`+nodeA+`"}`)
	case r.URL.Path == "/internal/v1/peers/"+nodeA && r.Method == "PATCH":
		writeJ(w, 200, `{"node_id":"`+nodeA+`","enabled":false}`)
	case r.URL.Path == "/internal/v1/peers/"+nodeA && r.Method == "DELETE":
		w.WriteHeader(204)
	case r.URL.Path == "/internal/v1/peers/"+nodeA+"/release":
		writeJ(w, 200, `{"node_id":"`+nodeA+`"}`)
	case r.URL.Path == "/internal/v1/peers/"+nodeB:
		writeJ(w, 500, `{"error":"internal secret path /data/x"}`)
	case r.URL.Path == "/internal/v1/peers/"+nodeC:
		writeJ(w, 401, `{"error":"bad key"}`)
	case r.URL.Path == "/internal/v1/peers/"+nodeD:
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>")
	case r.URL.Path == "/internal/v1/public/join" && r.Method == "POST":
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "off.example") {
			writeJ(w, 409, `{"error":"public mode is off"}`)
			return
		}
		if strings.Contains(string(b), "silent.example") {
			writeJ(w, 502, `{"error":"no answer (the peer may not be in public mode)"}`)
			return
		}
		if strings.Contains(string(b), "iso.example") {
			writeJ(w, 503, `{"error":"isolated"}`)
			return
		}
		if strings.Contains(string(b), "leak.example") {
			writeJ(w, 502, `{"error":"dial tcp 10.0.0.5:7443: secret detail"}`)
			return
		}
		writeJ(w, 200, `{"node_id":"`+nodeA+`","origin":"public"}`)
	case r.URL.Path == "/internal/v1/public/blocked/"+nodeA && r.Method == "DELETE":
		w.WriteHeader(204)
	case r.URL.Path == "/internal/v1/release-isolation":
		writeJ(w, 403, `{"error":"wrong code"}`)
	case r.URL.Path == "/internal/v1/settings", r.URL.Path == "/internal/v1/isolate":
		writeJ(w, 200, `{"ok":true}`)
	default:
		writeJ(w, 404, `{"error":"not found"}`)
	}
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestAdminAuth(t *testing.T) {
	h := newHarness(t, adminEdge, fakeAuthSite)
	path := "/api/aurora/admin/status"
	cases := []struct {
		name string
		hdr  map[string]string
		code int
		site int // /api/auth/me を呼ぶ回数
	}{
		{"no header", nil, 401, 0},
		{"basic", map[string]string{"Authorization": "Basic YTpi"}, 401, 0},
		{"empty bearer", map[string]string{"Authorization": "Bearer "}, 401, 0},
		{"lowercase", map[string]string{"Authorization": "bearer admintoken"}, 401, 0},
		{"too long", bearer(strings.Repeat("a", 4096)), 401, 0},
		{"space in token", bearer("admin token"), 401, 0},
		{"unknown token", bearer("nope"), 401, 1},
		{"not admin", bearer("usertoken"), 403, 1},
		{"inactive admin", bearer("inactive"), 403, 1},
		{"auth broken", bearer("broken"), 503, 1},
	}
	for _, c := range cases {
		before := h.site.count("/api/auth/me")
		w := serve(h.pub, "GET", path, "", c.hdr)
		if w.Code != c.code {
			t.Fatalf("%s: want %d got %d %s", c.name, c.code, w.Code, w.Body)
		}
		if got := h.site.count("/api/auth/me") - before; got != c.site {
			t.Fatalf("%s: /api/auth/me called %d times, want %d", c.name, got, c.site)
		}
	}
	if n := len(h.edge.list()); n != 0 {
		t.Fatalf("edge must not be called without an admin: %d", n)
	}
	// 断ったトークン（401・403）は 30 秒覚え、/api/auth/me を呼び直さない（同じ答えを返す）
	before := h.site.count("/api/auth/me")
	for _, c := range []struct {
		tok  string
		code int
	}{{"usertoken", 403}, {"nope", 401}, {"inactive", 403}} {
		if w := serve(h.pub, "GET", path, "", bearer(c.tok)); w.Code != c.code {
			t.Fatalf("cached %s: want %d got %d", c.tok, c.code, w.Code)
		}
	}
	if h.site.count("/api/auth/me") != before {
		t.Fatal("negative results must be cached")
	}
	// 確かめられなかったもの（503）は覚えない
	serve(h.pub, "GET", path, "", bearer("broken"))
	if h.site.count("/api/auth/me") != before+1 {
		t.Fatal("auth_unavailable must not be cached")
	}
	h.clock.Advance(deniedCacheTTL)
	serve(h.pub, "GET", path, "", bearer("usertoken"))
	if h.site.count("/api/auth/me") != before+2 {
		t.Fatal("negative cache must expire")
	}
	h.clock.Advance(time.Minute) // 回数の上限を戻す

	// 管理者：通り、30 秒覚える
	before = h.site.count("/api/auth/me")
	w := serve(h.pub, "GET", path, "", map[string]string{"Authorization": "Bearer admintoken", "Cookie": "refresh=x"})
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"node_id":"x","peers":[]}` {
		t.Fatalf("admin status: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Content-Type") != jsonContentType || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("admin headers: %v", w.Header())
	}
	assertNoJunk(t, w.Header())
	for i := 0; i < 3; i++ {
		serve(h.pub, "GET", path, "", bearer("admintoken"))
	}
	if got := h.site.count("/api/auth/me") - before; got != 1 {
		t.Fatalf("admin check should be cached: %d calls", got)
	}
	h.clock.Advance(29 * time.Second)
	serve(h.pub, "GET", path, "", bearer("admintoken"))
	if got := h.site.count("/api/auth/me") - before; got != 1 {
		t.Fatalf("still cached at 29s: %d calls", got)
	}
	h.clock.Advance(2 * time.Second)
	serve(h.pub, "GET", path, "", bearer("admintoken"))
	if got := h.site.count("/api/auth/me") - before; got != 2 {
		t.Fatalf("cache should expire after 30s: %d calls", got)
	}
	// 別のトークンは別に確かめる
	serve(h.pub, "GET", path, "", bearer("admintoken2"))
	if got := h.site.count("/api/auth/me") - before; got != 3 {
		t.Fatalf("different token must be checked: %d calls", got)
	}

	// edge には鍵だけ、利用者のトークン・Cookie は渡さない
	for _, c := range h.edge.list() {
		if c.Header.Get(protocol.HeaderInternalKey) != testKey || c.Header.Get("Authorization") != "" || c.Header.Get("Cookie") != "" {
			t.Fatalf("bad edge request headers: %v", c.Header)
		}
	}
	// トークンはログに出ない
	if strings.Contains(h.logs.String(), "admintoken") || strings.Contains(h.logs.String(), "broken") {
		t.Fatalf("token leaked to logs: %s", h.logs.String())
	}
}

func TestAuthCacheBounded(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	c := newAuthCache(4, 30*time.Second, clock.Now)
	for i := 0; i < 10; i++ {
		c.add([32]byte{byte(i)})
		clock.Advance(time.Second)
	}
	if c.len() > 4 {
		t.Fatalf("cache grew past its bound: %d", c.len())
	}
	if !c.ok([32]byte{9}) || c.ok([32]byte{0}) {
		t.Fatal("eviction should drop the oldest entries")
	}
	clock.Advance(31 * time.Second)
	if c.ok([32]byte{9}) {
		t.Fatal("entry should expire")
	}
}

func TestAdminForwarding(t *testing.T) {
	h := newHarness(t, adminEdge, fakeAuthSite)
	adm := bearer("admintoken")
	type tc struct {
		method, path, body string
		code               int
		edgeMethod         string
		edgePath           string
		edgeQuery          string
		edgeBody           string
		respContains       string
	}
	cases := []tc{
		{"PATCH", "/api/aurora/admin/peers/" + nodeA, "{ \"enabled\" : false }", 200, "PATCH", "/internal/v1/peers/" + nodeA, "", `{"enabled":false}`, `"enabled":false`},
		{"DELETE", "/api/aurora/admin/peers/" + nodeA, "", 204, "DELETE", "/internal/v1/peers/" + nodeA, "", "", ""},
		{"POST", "/api/aurora/admin/peers/" + nodeA + "/release", "", 200, "POST", "/internal/v1/peers/" + nodeA + "/release", "", "", nodeA},
		{"POST", "/api/aurora/admin/invite", "", 200, "POST", "/internal/v1/invite", "", "{}", "AURORA1"},
		{"POST", "/api/aurora/admin/invite/inspect", `{"invite":"x"}`, 200, "POST", "/internal/v1/invites/inspect", "", `{"invite":"x"}`, nodeA},
		{"POST", "/api/aurora/admin/peers", `{"invite":"expired","allow_view":true}`, 400, "POST", "/internal/v1/peers", "", `{"invite":"expired","allow_view":true}`, "invite expired"},
		{"PUT", "/api/aurora/admin/settings", `{"enabled":true}`, 200, "PUT", "/internal/v1/settings", "", `{"enabled":true}`, "ok"},
		{"POST", "/api/aurora/admin/isolate", `{"reason":"test"}`, 200, "POST", "/internal/v1/isolate", "", `{"reason":"test"}`, "ok"},
		{"POST", "/api/aurora/admin/release-isolation", `{"code":"ABCDE-FGHIJ"}`, 403, "POST", "/internal/v1/release-isolation", "", `{"code":"ABCDE-FGHIJ"}`, "wrong code"},
		{"POST", "/api/aurora/admin/public/join", `{ "endpoint" : "tcp://203.0.113.5:7443" }`, 200, "POST", "/internal/v1/public/join", "", `{"endpoint":"tcp://203.0.113.5:7443"}`, `"origin":"public"`},
		{"POST", "/api/aurora/admin/public/join", "", 200, "POST", "/internal/v1/public/join", "", "{}", nodeA},
		{"POST", "/api/aurora/admin/public/join", `{"endpoint":"tcp://off.example:7443"}`, 409, "POST", "/internal/v1/public/join", "", `{"endpoint":"tcp://off.example:7443"}`, "public mode is off"},
		// edge が決めた 502・503 の理由は渡す。知らない理由は edge_error（中身を漏らさない）
		{"POST", "/api/aurora/admin/public/join", `{"endpoint":"tcp://silent.example:7443"}`, 502, "POST", "/internal/v1/public/join", "", `{"endpoint":"tcp://silent.example:7443"}`, "no answer (the peer may not be in public mode)"},
		{"POST", "/api/aurora/admin/public/join", `{"endpoint":"tcp://iso.example:7443"}`, 503, "POST", "/internal/v1/public/join", "", `{"endpoint":"tcp://iso.example:7443"}`, `"isolated"`},
		{"POST", "/api/aurora/admin/public/join", `{"endpoint":"tcp://leak.example:7443"}`, 502, "POST", "/internal/v1/public/join", "", `{"endpoint":"tcp://leak.example:7443"}`, "edge_error"},
		{"DELETE", "/api/aurora/admin/public/blocked/" + nodeA, "", 204, "DELETE", "/internal/v1/public/blocked/" + nodeA, "", "", ""},
		{"GET", "/api/aurora/admin/events?limit=9999&x=1", "", 200, "GET", "/internal/v1/events", "limit=500", "", "events"},
		{"GET", "/api/aurora/admin/events?limit=abc", "", 200, "GET", "/internal/v1/events", "limit=100", "", "events"},
		{"GET", "/api/aurora/admin/events?limit=20", "", 200, "GET", "/internal/v1/events", "limit=20", "", "events"},
		{"PATCH", "/api/aurora/admin/peers/" + nodeB, `{}`, 502, "PATCH", "/internal/v1/peers/" + nodeB, "", "{}", "edge_error"},
		{"PATCH", "/api/aurora/admin/peers/" + nodeC, `{}`, 502, "PATCH", "/internal/v1/peers/" + nodeC, "", "{}", "edge_error"},
		{"PATCH", "/api/aurora/admin/peers/" + nodeD, `{}`, 502, "PATCH", "/internal/v1/peers/" + nodeD, "", "{}", "bad_response"},
	}
	for _, c := range cases {
		before := len(h.edge.list())
		w := serve(h.pub, c.method, c.path, c.body, adm)
		if w.Code != c.code {
			t.Fatalf("%s %s: want %d got %d %s", c.method, c.path, c.code, w.Code, w.Body)
		}
		if c.respContains != "" && !strings.Contains(w.Body.String(), c.respContains) {
			t.Fatalf("%s %s: body %s", c.method, c.path, w.Body)
		}
		if strings.Contains(w.Body.String(), "/data/x") {
			t.Fatalf("edge 5xx body must not pass through: %s", w.Body)
		}
		calls := h.edge.list()[before:]
		if len(calls) != 1 {
			t.Fatalf("%s %s: want 1 edge call, got %d", c.method, c.path, len(calls))
		}
		got := calls[0]
		if got.Method != c.edgeMethod || got.Path != c.edgePath || got.Query != c.edgeQuery || got.Body != c.edgeBody {
			t.Fatalf("%s %s: edge got %s %s ?%s %q", c.method, c.path, got.Method, got.Path, got.Query, got.Body)
		}
	}

	// 本文の検査（edge まで送らない）
	bad := []struct {
		body string
		code int
	}{
		{`[1,2]`, 400},
		{`"str"`, 400},
		{`not json`, 400},
		{`{"a":1} {"b":2}`, 400},
		{`{"a":`, 400},
		{`{"a":"` + strings.Repeat("x", 64<<10) + `"}`, 413},
	}
	for _, b := range bad {
		before := len(h.edge.list())
		w := serve(h.pub, "PUT", "/api/aurora/admin/settings", b.body, adm)
		if w.Code != b.code {
			t.Fatalf("body %.20q: want %d got %d", b.body, b.code, w.Code)
		}
		if len(h.edge.list()) != before {
			t.Fatalf("body %.20q must not reach edge", b.body)
		}
	}
	// 形の違うノード ID は、管理者でも edge まで送らない
	before := len(h.edge.list())
	for _, p := range []string{"/api/aurora/admin/peers/" + strings.ToUpper(nodeA), "/api/aurora/admin/peers/" + nodeA + "%2Frelease"} {
		if w := serve(h.pub, "PATCH", p, "{}", adm); w.Code != 404 {
			t.Fatalf("%s: want 404 got %d", p, w.Code)
		}
	}
	for _, p := range []string{"/api/aurora/admin/public/blocked/" + strings.ToUpper(nodeA), "/api/aurora/admin/public/blocked/" + nodeA + "%2Fx", "/api/aurora/admin/public/blocked/abc", "/api/aurora/admin/public/blocked/" + nodeA + "/x"} {
		if w := serve(h.pub, "DELETE", p, "", adm); w.Code != 404 {
			t.Fatalf("DELETE %s: want 404 got %d", p, w.Code)
		}
	}
	// 決まったメソッドだけ（GET の join・POST の blocked は edge まで送らない）
	if w := serve(h.pub, "GET", "/api/aurora/admin/public/join", "", adm); w.Code != 405 && w.Code != 404 {
		t.Fatalf("GET public/join: want 404/405 got %d", w.Code)
	}
	if w := serve(h.pub, "POST", "/api/aurora/admin/public/blocked/"+nodeA, "{}", adm); w.Code != 405 && w.Code != 404 {
		t.Fatalf("POST public/blocked: want 404/405 got %d", w.Code)
	}
	if len(h.edge.list()) != before {
		t.Fatal("invalid node must not reach edge")
	}
	// 管理者でなければ本文も読まずに断る
	if w := serve(h.pub, "PUT", "/api/aurora/admin/settings", `{"enabled":false}`, bearer("usertoken")); w.Code != 403 {
		t.Fatalf("non-admin: want 403 got %d", w.Code)
	}
	if len(h.edge.list()) != before {
		t.Fatal("non-admin must not reach edge")
	}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/aurora/admin/public/join", `{"endpoint":"tcp://203.0.113.5:7443"}`},
		{"DELETE", "/api/aurora/admin/public/blocked/" + nodeA, ""},
	} {
		if w := serve(h.pub, c.method, c.path, c.body, bearer("usertoken")); w.Code != 403 {
			t.Fatalf("non-admin %s %s: want 403 got %d", c.method, c.path, w.Code)
		}
		if w := serve(h.pub, c.method, c.path, c.body, nil); w.Code != 401 {
			t.Fatalf("no auth %s %s: want 401 got %d", c.method, c.path, w.Code)
		}
	}
	if len(h.edge.list()) != before {
		t.Fatal("non-admin must not reach edge (public)")
	}
}

func TestAdminEdgeDown(t *testing.T) {
	h := newHarness(t, nil, fakeAuthSite)
	h.s.edge.base = "http://127.0.0.1:1"
	w := serve(h.pub, "GET", "/api/aurora/admin/status", "", bearer("admintoken"))
	if w.Code != 502 || strings.Contains(w.Body.String(), "127.0.0.1") {
		t.Fatalf("edge down: %d %s", w.Code, w.Body)
	}
}

// メンテナンス中（nginx が /api/auth/me も 503 にする）でも、AdminCheckURL（auth-service へ直接）で管理者を確かめられる。
// 管理者でない・無効なトークンは、これまでどおり断る。作品の一覧などは SiteURL（nginx）のまま。
func TestAdminCheckURLDuringMaintenance(t *testing.T) {
	h := newHarness(t, adminEdge, func(w http.ResponseWriter, r *http.Request) {
		writeJ(w, 503, `{"error":"maintenance"}`)
	})
	path := "/api/aurora/admin/status"
	// 行き先が SiteURL のまま（nginx）だと、メンテナンスの 503 で確かめられない
	if w := serve(h.pub, "GET", path, "", bearer("admintoken")); w.Code != 503 {
		t.Fatalf("via site during maintenance: want 503 got %d %s", w.Code, w.Body)
	}
	auth := &recorder{}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.add(r)
		fakeAuthSite(w, r)
	}))
	t.Cleanup(as.Close)
	s, err := New(Config{EdgeURL: h.s.cfg.EdgeURL, SiteURL: h.s.cfg.SiteURL, AdminCheckURL: as.URL, InternalKey: testKey,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	pub := s.PublicHandler()
	for _, c := range []struct {
		tok  string
		code int
	}{{"admintoken", 200}, {"usertoken", 403}, {"inactive", 403}, {"nope", 401}} {
		if w := serve(pub, "GET", path, "", bearer(c.tok)); w.Code != c.code {
			t.Fatalf("%s: want %d got %d %s", c.tok, c.code, w.Code, w.Body)
		}
	}
	if n := auth.count("/api/auth/me"); n != 4 {
		t.Fatalf("auth-service /api/auth/me called %d times, want 4", n)
	}
	// 作品の一覧（公開の API）は AdminCheckURL へ行かない
	before := len(auth.list())
	serve(pub, "GET", "/api/aurora/videos", "", nil)
	if len(auth.list()) != before {
		t.Fatal("public lists must not go to AdminCheckURL")
	}
	// 形の違う AdminCheckURL は起動しない
	if _, err := New(Config{InternalKey: testKey, AdminCheckURL: "http://u:p@auth-service:8080",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}); err == nil {
		t.Fatal("bad AdminCheckURL must be rejected")
	}
}
