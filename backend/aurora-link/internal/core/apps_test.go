package core

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unsafe"

	"aurora-link/internal/protocol"
)

const (
	testAppsOrigin = "http://{label}.apps.aurora-e2e.test:3102"
	testMainOrigin = "http://127.0.0.1:3102"
	gameID         = "abc0123456"
)

// ---- 設定（4.13.1・4.13.8） ----

func TestParseAppsOrigin(t *testing.T) {
	good := []struct {
		origin, main, static string
		tail                 string
	}{
		{testAppsOrigin, testMainOrigin, "localhost", ".apps.aurora-e2e.test:3102"},
		{"https://{label}.apps.example.net", "https://www.example.jp", "example.jp", ".apps.example.net"},
		{"http://{label}.a.example:80", "http://example.org/", "example.org", ".a.example"},        // 既定のポートは Host に無い
		{"https://{label}.a.example:443", "http://[::1]:3001", "localhost", ".a.example"},          // IPv6 の画面
		{"https://{label}.a.example:8443", "HTTP://Example.ORG:3001", "x.test", ".a.example:8443"}, // 画面の大文字は小文字に
	}
	for _, c := range good {
		o, err := parseAppsOrigin(c.origin, c.main, c.static, false)
		if err != nil || o == nil || o.hostTail != c.tail {
			t.Errorf("%q: %v %+v", c.origin, err, o)
		}
	}
	if o, err := parseAppsOrigin("", "", "", false); o != nil || err != nil {
		t.Fatal("empty origin should turn the feature off")
	}
	bad := []struct{ origin, main, static string }{
		{"http://x.apps.aurora-e2e.test", testMainOrigin, "localhost"},                       // {label} が無い
		{"http://{label}.nip", testMainOrigin, "localhost"},                                  // ラベル 1 つ
		{"http://{label}.1.2.3.4", testMainOrigin, "localhost"},                              // IP
		{"http://{label}.example.123", testMainOrigin, "localhost"},                          // 最後のラベルに英字が無い
		{"http://{label}.Example.com", testMainOrigin, "localhost"},                          // 大文字
		{"http://{label}.example.com/", testMainOrigin, "localhost"},                         // パス
		{"http://{label}.example.com:0", testMainOrigin, "localhost"},                        // ポート
		{"http://{label}.example.com:65536", testMainOrigin, "localhost"},                    // ポート
		{"http://{label}.example.com:03102", testMainOrigin, "localhost"},                    // 先頭の 0
		{"ftp://{label}.example.com", testMainOrigin, "localhost"},                           // scheme
		{"http://a.{label}.example.com", testMainOrigin, "localhost"},                        // 先頭のラベルでない
		{"http://{label}.-a.example.com", testMainOrigin, "localhost"},                       // - で始まるラベル
		{"http://{label}.example.com?x", testMainOrigin, "localhost"},                        // クエリ
		{"http://{label}." + strings.Repeat("a.", 100) + "com", testMainOrigin, "localhost"}, // 200 文字を超える
		{testAppsOrigin, "", "localhost"},                                                    // 画面のオリジンが無い
		{testAppsOrigin, "http://127.0.0.1:3102/app", "localhost"},                           // 画面にパス
		{testAppsOrigin, "javascript:alert(1)", "localhost"},                                 // 形が違う
		{testAppsOrigin, "http://a b", "localhost"},                                          // 形が違う
		{testAppsOrigin, testMainOrigin, ""},                                                 // サイトのドメインが無い
		{testAppsOrigin, testMainOrigin, "localhost:80"},                                     // ポート付き
		{"http://{label}.example.com", "http://example.com", "localhost"},                    // 画面と同じ
		{"http://{label}.apps.example.com", "http://example.com", "localhost"},               // 画面の下
		{"http://{label}.example.com", "http://www.example.com", "localhost"},                // 画面の上
		{"http://{label}.example.com", "http://127.0.0.1", "example.com"},                    // サイトのドメインと同じ
		{"http://{label}.sites.example.com", "http://127.0.0.1", "example.com"},              // サイトのドメインの下
	}
	for _, c := range bad {
		if o, err := parseAppsOrigin(c.origin, c.main, c.static, false); err == nil {
			t.Errorf("accepted %q %q %q: %+v", c.origin, c.main, c.static, o)
		}
	}
	// New も同じ確かめで起動しない
	if _, err := New(Config{InternalKey: testKey, AppsOrigin: "http://{label}.example.com", MainOrigin: "http://example.com",
		Logger: discardLogger()}); err == nil {
		t.Fatal("New accepted a related domain")
	}
	s, err := New(Config{InternalKey: testKey, Logger: discardLogger()})
	if err != nil || s.apps != nil || s.cfg.AppsListen != ":8082" || s.cfg.StaticSiteDomain != "localhost" {
		t.Fatalf("defaults: %v %+v", err, s.cfg)
	}
}

// 名前の中の IP を引く公開の DNS（nip.io・sslip.io など）は、AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true のときだけ（4.13.1・§5）。
// その下の 1-2-3-4.<suffix> が攻撃者の IP を指せるため（画面の CSP をワイルドカードにしないことと合わせて守る）。
func TestParseAppsOriginPublicWildcardDNS(t *testing.T) {
	public := []struct{ origin, main, static string }{
		{"http://{label}.172-16-2-109.nip.io:3001", "http://172-16-2-109.sslip.io:3001", "172-16-2-109.sslip.io"},
		{"http://{label}.127-0-0-1.nip.io:3102", testMainOrigin, "localhost"},
		{"http://{label}.nip.io", testMainOrigin, "localhost"},
		{"http://{label}.apps.sslip.io", "http://example.org", "example.org"},
		{"https://{label}.x.traefik.me", "http://example.org", "example.org"},
		{"http://{label}.10-0-0-5.xip.io", "http://example.org", "example.org"},
		{"http://{label}.app.1u.ms", "http://example.org", "example.org"},
		{"http://{label}.7f000001.c0a80001.rbndr.us", "http://example.org", "example.org"},
		{"http://{label}.10-0-0-5.wildcard-dns.example", "http://example.org", "example.org"}, // ダッシュの IPv4 のラベル
	}
	for _, c := range public {
		if o, err := parseAppsOrigin(c.origin, c.main, c.static, false); err == nil || !strings.Contains(err.Error(), "wildcard-IP DNS") {
			t.Errorf("accepted public wildcard DNS %q: %v %+v", c.origin, err, o)
		}
		if o, err := parseAppsOrigin(c.origin, c.main, c.static, true); err != nil || o == nil {
			t.Errorf("override refused %q: %v", c.origin, err)
		}
	}
	// 似ているが違う名前は通る
	for _, sfx := range []string{"nip.io.example.com", "xnip.io", "sslip.iox", "apps.1-2-3.example", "a1-2-3-4.example"} {
		if _, err := parseAppsOrigin("http://{label}."+sfx, "http://example.org", "example.org", false); err != nil {
			t.Errorf("%q refused: %v", sfx, err)
		}
	}
	// 上書きがあっても、ほかの決まり（画面と同じドメインなど）はそのまま
	if _, err := parseAppsOrigin("http://{label}.172-16-2-109.sslip.io:3001", "http://172-16-2-109.sslip.io:3001", "localhost", true); err == nil {
		t.Fatal("override skipped the domain relation check")
	}
	// New も同じ（設定の AppsAllowPublicDNS）
	cfg := Config{InternalKey: testKey, AppsOrigin: "http://{label}.127-0-0-1.nip.io:3102", MainOrigin: testMainOrigin, Logger: discardLogger()}
	if _, err := New(cfg); err == nil {
		t.Fatal("New accepted nip.io without the override")
	}
	cfg.AppsAllowPublicDNS = true
	if s, err := New(cfg); err != nil || s.apps == nil || s.apps.hostTail != ".127-0-0-1.nip.io:3102" {
		t.Fatalf("New with the override: %v", err)
	}
}

func TestAppsOriginURLAndCSP(t *testing.T) {
	o, err := parseAppsOrigin(testAppsOrigin, testMainOrigin, "localhost", false)
	if err != nil {
		t.Fatal(err)
	}
	if u := o.url(protocol.AppGame, gameID, nodeB, "index.html"); u != "http://g-"+gameID+"-"+nodeB+".apps.aurora-e2e.test:3102/index.html" {
		t.Fatalf("url %q", u)
	}
	if o.url(protocol.AppSite, gameID, nodeB, "../x.html") != "" || o.url("video", gameID, nodeB, "index.html") != "" {
		t.Fatal("bad url built")
	}
	if csp := o.csp(); !strings.HasSuffix(csp, "frame-ancestors "+testMainOrigin) || !strings.Contains(csp, "connect-src 'self' data: blob:;") ||
		!strings.Contains(csp, "object-src 'none'") {
		t.Fatalf("csp %q", csp)
	}
	var nilO *appsOrigin
	if !strings.HasSuffix(nilO.csp(), "frame-ancestors 'none'") {
		t.Fatal("csp without origin")
	}
}

// ---- 試験の道具 ----

type atp struct {
	id, name                                      string
	enabled, view, quar, online, appsView, remote bool
}

func appsStatusJSON(enabled, isolated, appsView bool, peers ...atp) string {
	type p struct {
		NodeID        string `json:"node_id"`
		Name          string `json:"name"`
		Enabled       bool   `json:"enabled"`
		AllowView     bool   `json:"allow_view"`
		Quarantined   bool   `json:"quarantined"`
		Online        bool   `json:"online"`
		AllowAppsView bool   `json:"allow_apps_view"`
		RemoteApps    bool   `json:"remote_apps"`
	}
	ps := []p{}
	for _, x := range peers {
		ps = append(ps, p{x.id, x.name, x.enabled, x.view, x.quar, x.online, x.appsView, x.remote})
	}
	b, _ := json.Marshal(map[string]any{
		"node_id":   strings.Repeat("z", 32),
		"name":      "この鯖",
		"settings":  map[string]any{"enabled": enabled, "share_enabled": true, "apps_view_enabled": appsView, "apps_share_enabled": false},
		"isolation": map[string]any{"isolated": isolated},
		"peers":     ps,
	})
	return string(b)
}

// appPeer は「アプリを見る」条件を満たす相手。
func appPeer(id string) atp {
	return atp{id: id, name: "peer-" + id[:1], enabled: true, online: true, appsView: true, remote: true}
}

type appsHarness struct {
	*harness
	apps http.Handler
}

func newAppsHarness(t *testing.T, origin string, edgeH, siteH http.HandlerFunc) *appsHarness {
	t.Helper()
	h := &harness{t: t, edge: &recorder{}, site: &recorder{},
		clock: &fakeClock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}, logs: &syncBuffer{}}
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.edge.add(r)
		if edgeH == nil {
			http.NotFound(w, r)
			return
		}
		edgeH(w, r)
	}))
	ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-Host", r.Host)
		h.site.add(r)
		if siteH == nil {
			http.NotFound(w, r)
			return
		}
		siteH(w, r)
	}))
	t.Cleanup(es.Close)
	t.Cleanup(ss.Close)
	s, err := New(Config{EdgeURL: es.URL, SiteURL: ss.URL, InternalKey: testKey, AppsOrigin: origin,
		MainOrigin: testMainOrigin, StaticSiteDomain: "localhost", Logger: slog.New(slog.NewJSONHandler(h.logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s.now = h.clock.Now
	h.s, h.pub, h.exp = s, s.PublicHandler(), s.ExportHandler()
	return &appsHarness{harness: h, apps: s.AppsHandler()}
}

func appHost(kind, id, node string) string {
	return protocol.AppLabel(kind, id, node) + ".apps.aurora-e2e.test:3102"
}

// serveHost は Host を付けて :8082 を呼ぶ。
func serveHost(h http.Handler, method, host, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

var (
	gzBody  = append([]byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0, 0, 3}, make([]byte, 100)...)
	pngFull = append(append([]byte{}, pngBytes...), make([]byte, 600)...)
)

// edgeAppFile は偽の edge の取り次ぎ（edge が確かめたあとの形で返す）。
func edgeAppFile(w http.ResponseWriter, r *http.Request, node, rest string) {
	switch {
	case strings.HasSuffix(rest, "/files/index.html"), strings.HasSuffix(rest, "/files/docs/index.html"):
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Set-Cookie", "evil=1")
		io.WriteString(w, "<!doctype html><p>game</p>")
	case strings.HasSuffix(rest, "/files/Build/game.wasm.gz"):
		w.Header().Set("Content-Type", "application/wasm")
		w.Header().Set(protocol.HeaderAppEncoding, "gzip")
		w.Write(gzBody)
	case strings.HasSuffix(rest, "/files/logo.png"):
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngFull)
	case strings.HasSuffix(rest, "/files/wrongtype.js"):
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "x()")
	case strings.HasSuffix(rest, "/files/marker.js"):
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set(protocol.HeaderAppEncoding, "gzip")
		w.Write(gzBody)
	case strings.HasSuffix(rest, "/files/html.png"):
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, "<!doctype html><script>alert(1)</script>")
	case strings.HasSuffix(rest, "/files/ce.js"):
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gzBody)
	case strings.HasSuffix(rest, "/files/big.data"):
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(protocol.MaxAppFileBytes+1))
		w.WriteHeader(200)
	case strings.HasSuffix(rest, "/files/forbidden.js"):
		writeJ(w, 403, `{"error":"apps not shared"}`)
	case strings.HasSuffix(rest, "/files/busy.js"):
		writeJ(w, 503, `{"error":"busy"}`)
	default:
		writeJ(w, 404, `{"error":"not_found"}`)
	}
}

func assertAppsHeaders(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	h := w.Header()
	want := map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Origin-Agent-Cluster":         "?1",
		"Permissions-Policy":           appsPermissionsPolicy,
		"X-Robots-Tag":                 "noindex, nofollow, noarchive",
		// CSP が止めない WebRTC・DNS の先読み・リダイレクトも止める（Chrome 152 から）
		"Connection-Allowlist":   "(response-origin)",
		"X-DNS-Prefetch-Control": "off",
		"Vary":                   "Service-Worker",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Fatalf("%s: %s = %q", what, k, h.Get(k))
		}
	}
	if csp := h.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self';") || !strings.Contains(csp, "frame-ancestors ") ||
		!strings.Contains(csp, "; webrtc 'block';") {
		t.Fatalf("%s: csp %q", what, csp)
	}
	for _, k := range []string{"Set-Cookie", "Access-Control-Allow-Origin", "X-Frame-Options", "Location", "Content-Disposition", "Etag", "Last-Modified"} {
		if h.Get(k) != "" {
			t.Fatalf("%s: %s present", what, k)
		}
	}
	if w.Code == 200 {
		if h.Get("Cache-Control") != "private, max-age=300" {
			t.Fatalf("%s: cache %q", what, h.Get("Cache-Control"))
		}
	} else {
		if h.Get("Cache-Control") != "no-store" && w.Code != 204 {
			t.Fatalf("%s: error cache %q", what, h.Get("Cache-Control"))
		}
		if w.Code != 204 && w.Code != 405 && !strings.HasPrefix(w.Body.String(), "Aurora-Link: ") && w.Body.Len() > 0 {
			t.Fatalf("%s: error body %q", what, w.Body)
		}
	}
}

// ---- :8082（4.13.8） ----

func TestAppsListenerHostExactMatch(t *testing.T) {
	st := appsStatusJSON(true, false, true, appPeer(nodeB))
	h := newAppsHarness(t, testAppsOrigin, edgeMux(st, edgeAppFile), nil)
	good := appHost(protocol.AppGame, gameID, nodeB)
	w := serveHost(h.apps, "GET", good, "/index.html")
	if w.Code != 200 || w.Body.String() != "<!doctype html><p>game</p>" || w.Header().Get("Content-Type") != "text/html" {
		t.Fatalf("good host: %d %q %v", w.Code, w.Body, w.Header())
	}
	assertAppsHeaders(t, w, "good host")
	if !strings.HasSuffix(w.Header().Get("Content-Security-Policy"), "frame-ancestors "+testMainOrigin) {
		t.Fatal("frame-ancestors")
	}
	n := h.edge.count("/internal/v1/fetch/")
	bad := []string{
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test",           // ポートが無い
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test:3101",      // ポート違い
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test:03102",     // 先頭の 0
		"G-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test:3102",      // 大文字
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.TEST:3102",      // 大文字
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.example:3102",   // 違うドメイン
		"g-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test:3102.",     // 末尾の .
		"g-" + gameID + "-" + nodeB + ".x.apps.aurora-e2e.test:3102",    // ラベルが 2 つ
		"x-" + gameID + "-" + nodeB + ".apps.aurora-e2e.test:3102",      // 種類
		"g-" + gameID + "-" + nodeB[:31] + ".apps.aurora-e2e.test:3102", // ノード ID の長さ
		"apps.aurora-e2e.test:3102", "127.0.0.1:3102", "", "localhost",
	}
	for _, host := range bad {
		w := serveHost(h.apps, "GET", host, "/index.html")
		if w.Code != 404 {
			t.Errorf("host %q: %d", host, w.Code)
		}
		assertAppsHeaders(t, w, "bad host "+host)
	}
	// 登録していない（見てはいけない）相手のノード ID：403、edge に送らない
	if w := serveHost(h.apps, "GET", appHost(protocol.AppGame, gameID, nodeC), "/index.html"); w.Code != 403 {
		t.Fatalf("unknown node: %d", w.Code)
	}
	if h.edge.count("/internal/v1/fetch/") != n {
		t.Fatal("bad host reached edge")
	}
}

func TestAppsListenerRequests(t *testing.T) {
	st := appsStatusJSON(true, false, true, appPeer(nodeB))
	h := newAppsHarness(t, testAppsOrigin, edgeMux(st, edgeAppFile), nil)
	host := appHost(protocol.AppGame, gameID, nodeB)
	siteHost := appHost(protocol.AppSite, gameID, nodeB)

	// / は index.html、クエリは捨てる
	for _, target := range []string{"/", "/?v=1", "/index.html?v=1&x=%2e%2e"} {
		w := serveHost(h.apps, "GET", host, target)
		if w.Code != 200 || w.Body.String() != "<!doctype html><p>game</p>" {
			t.Fatalf("%s: %d %q", target, w.Code, w.Body)
		}
	}
	for _, c := range h.edge.list() {
		if strings.HasPrefix(c.Path, "/internal/v1/fetch/") && (c.Query != "" || c.Header.Get("Cookie") != "") {
			t.Fatalf("query or cookie forwarded: %+v", c)
		}
	}
	if w := serveHost(h.apps, "GET", siteHost, "/docs/"); w.Code != 200 {
		t.Fatalf("/docs/: %d", w.Code)
	}
	last := h.edge.list()[len(h.edge.list())-1]
	if last.Path != "/internal/v1/fetch/"+nodeB+"/sites/"+gameID+"/files/docs/index.html" {
		t.Fatalf("edge path %q", last.Path)
	}
	// gzip のまま（Content-Encoding: gzip と表の種類）
	w := serveHost(h.apps, "GET", host, "/Build/game.wasm.gz")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/wasm" || w.Header().Get("Content-Encoding") != "gzip" ||
		w.Body.String() != string(gzBody) || w.Header().Get(protocol.HeaderAppEncoding) != "" {
		t.Fatalf("wasm.gz: %d %v", w.Code, w.Header())
	}
	assertAppsHeaders(t, w, "wasm.gz")
	if w := serveHost(h.apps, "GET", host, "/logo.png"); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("png: %d", w.Code)
	}
	// Service Worker の登録・更新（Service-Worker: script）は 403 で edge に送らない（隔離のあとも残る Service Worker を作らせない）
	nsw := h.edge.count("/internal/v1/fetch/")
	for _, target := range []string{"/sw.js", "/Build/sw.js", "/index.html"} {
		req := httptest.NewRequest("GET", target, nil)
		req.Host = host
		req.Header.Set("Service-Worker", "script")
		w := httptest.NewRecorder()
		h.apps.ServeHTTP(w, req)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "service_worker_refused") {
			t.Fatalf("service worker %s: %d %q", target, w.Code, w.Body)
		}
		assertAppsHeaders(t, w, "service worker")
	}
	if h.edge.count("/internal/v1/fetch/") != nsw {
		t.Fatal("service worker script request reached edge")
	}
	// HEAD はヘッダーだけ
	if w := serveHost(h.apps, "HEAD", host, "/logo.png"); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != fmt.Sprint(len(pngFull)) {
		t.Fatalf("HEAD: %d %d %v", w.Code, w.Body.Len(), w.Header())
	}
	// robots.txt は自分で答える
	n := h.edge.count("/internal/v1/fetch/")
	w = serveHost(h.apps, "GET", host, "/robots.txt")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Disallow: /") || h.edge.count("/internal/v1/fetch/") != n {
		t.Fatalf("robots: %d %q", w.Code, w.Body)
	}
	assertAppsHeaders(t, w, "robots")
	// 確かめ直し（edge の言い分を信じない）
	for _, p := range []string{"/wrongtype.js", "/marker.js", "/html.png", "/ce.js", "/big.data"} {
		w := serveHost(h.apps, "GET", host, p)
		if w.Code != 502 || !strings.Contains(w.Body.String(), "bad_response") {
			t.Errorf("%s: %d %q", p, w.Code, w.Body)
		}
		assertAppsHeaders(t, w, p)
	}
	// edge の誤りの対応
	for p, code := range map[string]int{"/missing.js": 404, "/forbidden.js": 403, "/busy.js": 503} {
		w := serveHost(h.apps, "GET", host, p)
		if w.Code != code {
			t.Errorf("%s: %d want %d", p, w.Code, code)
		}
		assertAppsHeaders(t, w, p)
	}
	// 形の違うパス・メソッド（edge に送らない）
	n = h.edge.count("/internal/v1/fetch/")
	for _, p := range []string{"/.env", "/a.exe", "/a/../b.js", "/%2e%2e/a.js", "/a//b.js", "/x", "/a%20b.js",
		"/" + strings.Repeat("a/", 16) + "b.js"} {
		w := serveHost(h.apps, "GET", host, p)
		if w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
		w := serveHost(h.apps, m, host, "/index.html")
		if w.Code != 405 {
			t.Errorf("%s: %d", m, w.Code)
		}
		assertAppsHeaders(t, w, m)
	}
	if h.edge.count("/internal/v1/fetch/") != n {
		t.Fatal("bad request reached edge")
	}
}

func TestAppsListenerAuthAndConditions(t *testing.T) {
	cases := []struct {
		name   string
		status string
		auth   int
		file   int
	}{
		{"viewable", appsStatusJSON(true, false, true, appPeer(nodeB)), 204, 200},
		{"apps view off", appsStatusJSON(true, false, false, appPeer(nodeB)), 403, 403},
		{"link disabled", appsStatusJSON(false, false, true, appPeer(nodeB)), 403, 403},
		{"isolated", appsStatusJSON(true, true, true, appPeer(nodeB)), 403, 403},
		{"peer apps view off", appsStatusJSON(true, false, true, atp{id: nodeB, enabled: true, online: true, remote: true}), 403, 403},
		{"peer not sharing", appsStatusJSON(true, false, true, atp{id: nodeB, enabled: true, online: true, appsView: true}), 403, 403},
		{"peer quarantined", appsStatusJSON(true, false, true, atp{id: nodeB, enabled: true, quar: true, appsView: true, remote: true}), 403, 403},
		{"peer disabled", appsStatusJSON(true, false, true, atp{id: nodeB, appsView: true, remote: true}), 403, 403},
		// オフラインでも見る条件は満たす（edge が答える）
		{"offline", appsStatusJSON(true, false, true, atp{id: nodeB, enabled: true, appsView: true, remote: true}), 204, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newAppsHarness(t, testAppsOrigin, edgeMux(c.status, edgeAppFile), nil)
			host := appHost(protocol.AppGame, gameID, nodeB)
			w := serveHost(h.apps, "GET", host, appsAuthPath)
			if w.Code != c.auth {
				t.Fatalf("auth %d want %d", w.Code, c.auth)
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("auth cache-control")
			}
			if w := serveHost(h.apps, "GET", host, "/index.html"); w.Code != c.file {
				t.Fatalf("file %d want %d", w.Code, c.file)
			}
			if c.file == 403 && h.edge.count("/internal/v1/fetch/") != 0 {
				t.Fatal("request reached edge")
			}
		})
	}
	// Host が違う・edge に届かない auth は 403（404 にしない）
	h := newAppsHarness(t, testAppsOrigin, edgeMux(appsStatusJSON(true, false, true, appPeer(nodeB)), edgeAppFile), nil)
	if w := serveHost(h.apps, "GET", "evil.example", appsAuthPath); w.Code != 403 {
		t.Fatalf("auth bad host: %d", w.Code)
	}
	h2 := newAppsHarness(t, testAppsOrigin, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, nil)
	if w := serveHost(h2.apps, "GET", appHost(protocol.AppGame, gameID, nodeB), appsAuthPath); w.Code != 403 {
		t.Fatalf("auth edge down: %d", w.Code)
	}
}

// AURORA_APPS_ORIGIN が無ければ :8082 はどれも 404（auth は 403）、利用者向けは空。
func TestAppsDisabledWithoutOrigin(t *testing.T) {
	st := appsStatusJSON(true, false, true, appPeer(nodeB))
	h := newAppsHarness(t, "", edgeMux(st, edgeAppFile), nil)
	host := appHost(protocol.AppGame, gameID, nodeB)
	if w := serveHost(h.apps, "GET", host, "/index.html"); w.Code != 404 {
		t.Fatalf("file: %d", w.Code)
	}
	if w := serveHost(h.apps, "GET", host, appsAuthPath); w.Code != 403 {
		t.Fatalf("auth: %d", w.Code)
	}
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	var s struct {
		Apps appsStatusJS `json:"apps"`
	}
	json.Unmarshal(w.Body.Bytes(), &s)
	if s.Apps.Configured || s.Apps.Enabled || s.Apps.PeersOnline != 0 {
		t.Fatalf("status: %s", w.Body)
	}
	if w := serve(h.pub, "GET", "/api/aurora/games", "", nil); w.Code != 200 || w.Body.String() != `{"apps":[],"errors":[]}` {
		t.Fatalf("games: %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"/api/aurora/peers/" + nodeB + "/games", "/api/aurora/peers/" + nodeB + "/sites/" + gameID,
		"/api/aurora/peers/" + nodeB + "/games/" + gameID + "/thumbnail"} {
		if w := serve(h.pub, "GET", p, "", nil); w.Code != 404 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	if h.edge.count("/internal/v1/fetch/") != 0 {
		t.Fatal("request reached edge")
	}
}

// ---- 利用者向け（4.13.7） ----

func appListJSON(kind, prefix string, n int, base time.Time) string {
	var as []protocol.App
	for i := 0; i < n; i++ {
		as = append(as, protocol.App{ID: fmt.Sprintf("%s%09d", prefix, i), Kind: kind, Title: fmt.Sprintf("%s-%d", prefix, i),
			CreatedAt: base.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339), Entry: "index.html"})
	}
	b, _ := json.Marshal(protocol.AppList{Apps: as})
	return string(b)
}

func TestUserAppsEndpoints(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := appsStatusJSON(true, false, true,
		appPeer(nodeB),
		appPeer(nodeC), // 見せるのをやめたばかり（403）
		atp{id: nodeD, name: "videos only", enabled: true, view: true, online: true},
		atp{id: nodeE, name: "apps offline", enabled: true, appsView: true, remote: true},
		appPeer(nodeF), // 誤り
	)
	h := newAppsHarness(t, testAppsOrigin, edgeMux(st, func(w http.ResponseWriter, r *http.Request, node, rest string) {
		switch {
		case node == nodeC:
			writeJ(w, 403, `{"error":"apps not shared"}`)
		case node == nodeF:
			writeJ(w, 502, `{"error":"bad"}`)
		case rest == "games":
			writeJ(w, 200, appListJSON("game", "g", 3, base))
		case rest == "sites":
			writeJ(w, 200, `{"apps":[{"id":"s000000000","kind":"site","title":"s","created_at":"2026-01-01T00:00:00Z","entry":"docs/start.htm"}]}`)
		case rest == "games/"+gameID:
			writeJ(w, 200, `{"id":"`+gameID+`","kind":"game","title":"<x>","created_at":"2026-01-01T00:00:00Z","entry":"index.html","width":960,"secret":"s"}`)
		case rest == "games/zzz0123456":
			writeJ(w, 200, `{"id":"`+gameID+`","kind":"game","title":"x","created_at":"2026-01-01T00:00:00Z","entry":"index.html"}`)
		case rest == "games/bad0123456":
			writeJ(w, 200, `{"id":"bad0123456","kind":"game","title":"x","created_at":"2026-01-01T00:00:00Z","entry":"../x.html"}`)
		case rest == "games/"+gameID+"/thumbnail":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngFull)
		default:
			writeJ(w, 404, `{"error":"not_found"}`)
		}
	}), nil)

	// status
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	var s struct {
		Apps appsStatusJS `json:"apps"`
	}
	json.Unmarshal(w.Body.Bytes(), &s)
	if !s.Apps.Configured || !s.Apps.Enabled || s.Apps.PeersOnline != 3 {
		t.Fatalf("status: %s", w.Body)
	}
	// peers：動画だけ・アプリだけの相手も出る
	w = serve(h.pub, "GET", "/api/aurora/peers", "", nil)
	peers := decode[struct{ Peers []publicPeer }](t, w).Peers
	got := map[string]publicPeer{}
	for _, p := range peers {
		got[p.NodeID] = p
	}
	if len(peers) != 5 || !got[nodeB].Apps || got[nodeB].Videos || !got[nodeD].Videos || got[nodeD].Apps || !got[nodeE].Apps || got[nodeE].Online {
		t.Fatalf("peers: %s", w.Body)
	}
	// 集めた一覧：403 は黙って飛ばす、ほかの誤りは errors、オフラインの相手には聞かない
	w = serve(h.pub, "GET", "/api/aurora/games", "", nil)
	var agg struct {
		Apps []struct {
			ID     string `json:"id"`
			NodeID string `json:"node_id"`
			URL    string `json:"url"`
		} `json:"apps"`
		Errors []peerError `json:"errors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &agg); err != nil || w.Code != 200 {
		t.Fatalf("games: %d %s", w.Code, w.Body)
	}
	if len(agg.Apps) != 3 || len(agg.Errors) != 1 || agg.Errors[0].NodeID != nodeF {
		t.Fatalf("games: %s", w.Body)
	}
	if agg.Apps[0].URL != "http://g-g000000000-"+nodeB+".apps.aurora-e2e.test:3102/index.html" {
		t.Fatalf("url %q", agg.Apps[0].URL)
	}
	if h.edge.count("/internal/v1/fetch/"+nodeE) != 0 || h.edge.count("/internal/v1/fetch/"+nodeD) != 0 {
		t.Fatal("asked an offline or videos-only peer")
	}
	// ?q= は edge に渡る
	serve(h.pub, "GET", "/api/aurora/sites?q=abc", "", nil)
	found := false
	for _, c := range h.edge.list() {
		if c.Path == "/internal/v1/fetch/"+nodeB+"/sites" && c.Query == "q=abc" {
			found = true
		}
	}
	if !found {
		t.Fatal("q not forwarded")
	}
	// 相手 1 つの一覧
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/sites", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"url":"http://s-s000000000-`+nodeB+`.apps.aurora-e2e.test:3102/docs/start.htm"`) {
		t.Fatalf("peer sites: %d %s", w.Code, w.Body)
	}
	// 詳細
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/games/"+gameID, "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "<x>") ||
		!strings.Contains(w.Body.String(), `"width":960`) || !strings.Contains(w.Body.String(), `"node_name":"peer-b"`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}
	for _, id := range []string{"zzz0123456", "bad0123456"} {
		if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/games/"+id, "", nil); w.Code != 502 {
			t.Fatalf("%s: %d", id, w.Code)
		}
	}
	// サムネイル
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/games/"+gameID+"/thumbnail", "", nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("thumbnail: %d", w.Code)
	}
	// 見てはいけない相手は edge に送らずに 404
	n := h.edge.count("/internal/v1/fetch/")
	for _, p := range []string{"/api/aurora/peers/" + nodeD + "/games", "/api/aurora/peers/" + nodeD + "/games/" + gameID,
		"/api/aurora/peers/" + nodeD + "/games/" + gameID + "/thumbnail", "/api/aurora/peers/" + nodeG + "/sites",
		"/api/aurora/peers/" + nodeB + "/games/ABC0123456", "/api/aurora/peers/" + nodeB + "/videogames"} {
		if w := serve(h.pub, "GET", p, "", nil); w.Code != 404 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	if h.edge.count("/internal/v1/fetch/") != n {
		t.Fatal("request reached edge")
	}
}

func TestUserAppsDisabledByView(t *testing.T) {
	st := appsStatusJSON(true, false, false, appPeer(nodeB))
	h := newAppsHarness(t, testAppsOrigin, edgeMux(st, edgeAppFile), nil)
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	if !strings.Contains(w.Body.String(), `"apps":{"configured":true,"enabled":false,"peers_online":0}`) {
		t.Fatalf("status: %s", w.Body)
	}
	if w := serve(h.pub, "GET", "/api/aurora/sites", "", nil); w.Body.String() != `{"apps":[],"errors":[]}` {
		t.Fatalf("sites: %s", w.Body)
	}
	if h.edge.count("/internal/v1/fetch/") != 0 {
		t.Fatal("request reached edge")
	}
}

func TestMediaAuthAppThumbnails(t *testing.T) {
	st := appsStatusJSON(true, false, true, appPeer(nodeB), atp{id: nodeC, enabled: true, view: true, online: true})
	h := newAppsHarness(t, testAppsOrigin, edgeMux(st, nil), nil)
	cases := map[string]int{
		"/api/aurora/peers/" + nodeB + "/games/" + gameID + "/thumbnail":  204,
		"/api/aurora/peers/" + nodeB + "/sites/" + gameID + "/thumbnail":  204,
		"/api/aurora/peers/" + nodeC + "/games/" + gameID + "/thumbnail":  403, // 動画だけの相手
		"/api/aurora/peers/" + nodeC + "/videos/" + gameID + "/thumbnail": 204,
		"/api/aurora/peers/" + nodeB + "/videos/" + gameID + "/thumbnail": 403, // アプリだけの相手
		"/api/aurora/peers/" + nodeB + "/games/" + gameID + "/files/a.js": 403,
		"/api/aurora/peers/" + nodeB + "/games/" + gameID:                 403,
		"/api/aurora/peers/" + nodeB + "/apps/" + gameID + "/thumbnail":   403,
	}
	for uri, want := range cases {
		w := serve(h.pub, "GET", "/api/aurora/media-auth", "", map[string]string{"X-Original-URI": uri})
		if w.Code != want {
			t.Errorf("%s: %d want %d", uri, w.Code, want)
		}
	}
}

// ---- export（4.13.6） ----

func siteGameJSON(id, status, team string) string {
	return fmt.Sprintf(`{"id":%q,"title":"g-%s","description":"d","status":%q,"game_url":"http://x/","thumbnail_url":"/games/thumbnails/%s.png",`+
		`"uploader_id":"u1","team_id":%q,"scale":1.25,"offset_x":2,"offset_y":3,"native_width":960,"native_height":600,`+
		`"processing_details":"secret","aurora_share":true,"created_at":"2026-01-02T03:04:05Z"}`, id, id, status, id, team)
}

// fakeAppSite は偽の Atomosidea（ゲーム・静的サイトの API と nginx の server 1）。
func fakeAppSite(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.Header.Get("X-Test-Host")
		if strings.HasSuffix(host, ".localhost") {
			// server 1（Host が <id>.<STATIC_SITE_DOMAIN>）
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "" {
				t.Errorf("file request carries %v", r.Header)
			}
			id := strings.TrimSuffix(host, ".localhost")
			switch r.URL.Path {
			case "/index.html":
				io.WriteString(w, "<html>"+id+"</html>")
			case "/Build/game.wasm.gz":
				w.Header().Set("Content-Encoding", "gzip")
				w.Write(gzBody)
			case "/a.js.gz":
				w.Header().Set("Content-Encoding", "br")
				w.Write(gzBody)
			case "/y.js":
				w.Header().Set("Content-Encoding", "gzip")
				w.Write(gzBody)
			case "/fake.png":
				io.WriteString(w, "<!doctype html><script>alert(1)</script>")
			case "/logo.png":
				w.Write(pngFull)
			case "/big.data":
				w.Header().Set("Content-Length", fmt.Sprint(protocol.MaxAppFileBytes+1))
				w.WriteHeader(200)
			case "/busy.js":
				w.WriteHeader(429)
			default:
				http.NotFound(w, r)
			}
			return
		}
		switch r.URL.Path {
		case "/api/games":
			writeJ(w, 200, "["+siteGameJSON(gameID, "public", "")+","+siteGameJSON("pri0123456", "private", "")+","+
				siteGameJSON("tea0123456", "public", "team1")+"]")
		case "/api/games/" + gameID:
			writeJ(w, 200, siteGameJSON(gameID, "public", ""))
		case "/api/games/pri0123456":
			writeJ(w, 200, siteGameJSON("pri0123456", "private", ""))
		case "/api/games/tea0123456":
			writeJ(w, 403, `{"error":"team"}`)
		case "/api/static-sites":
			writeJ(w, 200, `null`)
		case "/games/thumbnails/" + gameID + ".png":
			w.Write(pngFull)
		default:
			writeJ(w, 404, `{"error":"nf"}`)
		}
	}
}

func TestExportApps(t *testing.T) {
	h2 := newAppsHarness(t, testAppsOrigin, nil, fakeAppSite(t))
	hdr := exportHdr()
	// 一覧：公開・チームなしだけ、出さない項目は落とす
	w := serve(h2.exp, "GET", "/export/v1/games", "", hdr)
	l := decode[protocol.AppList](t, w)
	if w.Code != 200 || len(l.Apps) != 1 || l.Apps[0].ID != gameID || l.Apps[0].Entry != "index.html" || l.Apps[0].Width != 960 ||
		l.Apps[0].Scale != 1.25 || !l.Apps[0].HasThumbnail {
		t.Fatalf("games: %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"secret", "uploader", "game_url", "team", "u1", "status"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("leaked %q: %s", leak, w.Body)
		}
	}
	if w := serve(h2.exp, "GET", "/export/v1/sites", "", hdr); w.Code != 200 || w.Body.String() != `{"apps":[]}` {
		t.Fatalf("sites null: %d %s", w.Code, w.Body)
	}
	// 詳細：非公開・チームは 404
	if w := serve(h2.exp, "GET", "/export/v1/games/"+gameID, "", hdr); w.Code != 200 {
		t.Fatalf("detail: %d", w.Code)
	}
	for _, id := range []string{"pri0123456", "tea0123456", "zzz0123456"} {
		if w := serve(h2.exp, "GET", "/export/v1/games/"+id, "", hdr); w.Code != 404 {
			t.Fatalf("%s: %d", id, w.Code)
		}
		// ファイルも（公開を確かめてから。nginx には聞かない）
		n := len(h2.site.list())
		if w := serve(h2.exp, "GET", "/export/v1/games/"+id+"/files/index.html", "", hdr); w.Code != 404 {
			t.Fatalf("%s file: %d", id, w.Code)
		}
		for _, c := range h2.site.list()[n:] {
			if c.Header.Get("X-Test-Host") != "" && strings.HasSuffix(c.Header.Get("X-Test-Host"), ".localhost") {
				t.Fatalf("%s: file asked", id)
			}
		}
	}
	// サムネイル
	if w := serve(h2.exp, "GET", "/export/v1/games/"+gameID+"/thumbnail", "", hdr); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("thumbnail: %d", w.Code)
	}
	// ファイル
	w = serve(h2.exp, "GET", "/export/v1/games/"+gameID+"/files/index.html", "", hdr)
	if w.Code != 200 || w.Body.String() != "<html>"+gameID+"</html>" || w.Header().Get("Content-Type") != "text/html" {
		t.Fatalf("file: %d %q %v", w.Code, w.Body, w.Header())
	}
	var fileReq *call
	for _, c := range h2.site.list() {
		if c.Path == "/index.html" {
			c := c
			fileReq = &c
		}
	}
	if fileReq == nil || fileReq.Header.Get("X-Test-Host") != gameID+".localhost" {
		t.Fatalf("file host: %+v", fileReq)
	}
	w = serve(h2.exp, "GET", "/export/v1/games/"+gameID+"/files/Build/game.wasm.gz", "", hdr)
	if w.Code != 200 || w.Header().Get(protocol.HeaderAppEncoding) != "gzip" || w.Header().Get("Content-Type") != "application/wasm" ||
		w.Header().Get("Content-Encoding") != "" || w.Body.String() != string(gzBody) {
		t.Fatalf("wasm.gz: %d %v", w.Code, w.Header())
	}
	if w := serve(h2.exp, "GET", "/export/v1/games/"+gameID+"/files/logo.png", "", hdr); w.Code != 200 {
		t.Fatalf("png: %d", w.Code)
	}
	for p, code := range map[string]int{
		"a.js.gz":   404, // br
		"y.js":      404, // Encoded でないパスの gzip
		"fake.png":  404, // png という名前の HTML
		"big.data":  404, // 128 MiB を超える
		"nope.js":   404,
		"busy.js":   503,
		"../x.js":   404,
		".env":      404,
		"a.exe":     404,
		"index.htm": 404,
	} {
		if w := serve(h2.exp, "GET", "/export/v1/games/"+gameID+"/files/"+p, "", hdr); w.Code != code {
			t.Errorf("%s: %d want %d", p, w.Code, code)
		}
	}
	// 公開は publicCache で覚える（キーは g:<id>）
	if _, ok := h2.s.public.get("g:" + gameID); !ok {
		t.Fatal("public cache")
	}
}

// ---- メモリの上限（limits.go） ----

func TestAppsListBudget(t *testing.T) {
	if listFlightReserve < appListReserve || listFlightReserve < videoListReserve {
		t.Fatal("listFlightReserve must cover both lists")
	}
	if listBudget < aggregateConcurrency*listFlightReserve {
		t.Fatal("listBudget too small")
	}
	as := make([]protocol.App, protocol.MaxAppListItems, 2*protocol.MaxAppListItems)
	for i := range as {
		as[i] = protocol.App{ID: strings.Repeat("a", 10), Kind: "game", Title: strings.Repeat("語", protocol.MaxTitleRunes),
			Description: strings.Repeat("😀", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339),
			Entry: strings.Repeat("a", protocol.MaxAppPathBytes)}
	}
	if n := appsBytes(as); n > appListReserve {
		t.Fatalf("largest app list %d > %d", n, appListReserve)
	}
	if sz := int(unsafe.Sizeof(protocol.App{})); sz > appHeaderBytes {
		t.Fatalf("protocol.App %d > appHeaderBytes", sz)
	}
	o, _ := parseAppsOrigin("https://{label}."+strings.Repeat("a", 60)+"."+strings.Repeat("b", 60)+"."+strings.Repeat("c", 60)+".com:65535", "http://x.example", "y.example", false)
	entry := strings.Repeat(strings.Repeat("a", 100)+"/", 5) + "ab.html" // 512 バイト
	u := o.url(protocol.AppGame, gameID, nodeB, entry)
	if u == "" || len(u) > appURLMaxBytes {
		t.Fatalf("url %d > %d", len(u), appURLMaxBytes)
	}
	worst := nodeApp{protocol.App{ID: gameID, Kind: "game", Title: strings.Repeat("<", protocol.MaxTitleRunes),
		Description: strings.Repeat("<", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339), HasThumbnail: true,
		Entry: entry, Width: 8192, Height: 8192, Scale: 0.123456789, OffsetX: -4096, OffsetY: -4096},
		nodeB, strings.Repeat(" ", protocol.MaxNameRunes), u}
	if b, _ := json.Marshal(worst); len(b) > aggAppItemMaxJSON {
		t.Fatalf("largest app item %d > %d", len(b), aggAppItemMaxJSON)
	}
	if sz := int(unsafe.Sizeof(aggAppItem{})); sz > aggAppItemBytes {
		t.Fatalf("aggAppItem %d > %d", sz, aggAppItemBytes)
	}
}

// edge が active:false と答えた相手（公開モードを OFF にした自動の相手。4.7）は、有効・見る・未隔離でも利用者に見せない：
// 一覧・オンラインの数・media-auth（キャッシュの中身）・アプリの配信口。active の無い前の版の edge は今までどおり。
func TestInactivePeersHidden(t *testing.T) {
	peer := func(id string, active any) map[string]any {
		m := map[string]any{"node_id": id, "name": "p-" + id[:1], "enabled": true, "allow_view": true, "quarantined": false,
			"online": true, "allow_apps_view": true, "remote_apps": true}
		if active != nil {
			m["active"] = active
		}
		return m
	}
	b, _ := json.Marshal(map[string]any{
		"node_id":   strings.Repeat("z", 32),
		"name":      "この鯖",
		"settings":  map[string]any{"enabled": true, "share_enabled": true, "apps_view_enabled": true},
		"isolation": map[string]any{"isolated": false},
		"peers":     []any{peer(nodeA, true), peer(nodeB, false), peer(nodeC, nil)},
	})
	h := newAppsHarness(t, testAppsOrigin, edgeMux(string(b), edgeAppFile), nil)
	got := decode[map[string]any](t, serve(h.pub, "GET", "/api/aurora/status", "", nil))
	apps, _ := got["apps"].(map[string]any)
	if got["peers_online"] != float64(2) || apps["peers_online"] != float64(2) {
		t.Fatalf("status: %v", got)
	}
	peers := decode[struct {
		Peers []publicPeer `json:"peers"`
	}](t, serve(h.pub, "GET", "/api/aurora/peers", "", nil))
	if len(peers.Peers) != 2 || peers.Peers[0].NodeID != nodeA || peers.Peers[1].NodeID != nodeC {
		t.Fatalf("peers: %+v", peers)
	}
	for node, want := range map[string]int{nodeA: 204, nodeB: 403, nodeC: 204} {
		for _, uri := range []string{
			"/api/aurora/peers/" + node + "/videos/abc0000000/hls/360p/segment001.ts",
			"/api/aurora/peers/" + node + "/games/" + gameID + "/thumbnail",
		} {
			if w := serve(h.pub, "GET", "/api/aurora/media-auth", "", map[string]string{"X-Original-URI": uri}); w.Code != want {
				t.Errorf("media-auth %s: %d want %d", uri, w.Code, want)
			}
		}
		if w := serveHost(h.apps, "GET", appHost(protocol.AppGame, gameID, node), appsAuthPath); w.Code != want {
			t.Errorf("apps auth %s: %d want %d", node[:1], w.Code, want)
		}
	}
	if h.edge.count("/internal/v1/fetch/"+nodeB) != 0 {
		t.Fatal("app request for an inactive peer reached edge")
	}
}
