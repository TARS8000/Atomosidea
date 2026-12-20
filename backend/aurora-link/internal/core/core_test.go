package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aurora-link/internal/protocol"
)

const testKey = "k-0123456789abcdef0123456789abcdef"

var (
	nodeA = strings.Repeat("a", 32)
	nodeB = strings.Repeat("b", 32)
	nodeC = strings.Repeat("c", 32)
	nodeD = strings.Repeat("d", 32)
	nodeE = strings.Repeat("e", 32)
	nodeF = strings.Repeat("f", 32)
	nodeG = strings.Repeat("g", 32)
	nodeH = strings.Repeat("h", 32)
)

// ---- 試験の道具 ----

type call struct {
	Method string
	Path   string
	Query  string
	Body   string
	Header http.Header
}

type recorder struct {
	mu    sync.Mutex
	calls []call
}

func (rc *recorder) add(r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(b))
	rc.mu.Lock()
	rc.calls = append(rc.calls, call{r.Method, r.URL.Path, r.URL.RawQuery, string(b), r.Header.Clone()})
	rc.mu.Unlock()
}

func (rc *recorder) list() []call {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]call(nil), rc.calls...)
}

func (rc *recorder) count(prefix string) int {
	n := 0
	for _, c := range rc.list() {
		if strings.HasPrefix(c.Path, prefix) {
			n++
		}
	}
	return n
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t     *testing.T
	s     *Server
	pub   http.Handler
	exp   http.Handler
	edge  *recorder
	site  *recorder
	clock *fakeClock
	logs  *syncBuffer
}

func newHarness(t *testing.T, edgeH, siteH http.HandlerFunc) *harness {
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
		h.site.add(r)
		if siteH == nil {
			http.NotFound(w, r)
			return
		}
		siteH(w, r)
	}))
	t.Cleanup(es.Close)
	t.Cleanup(ss.Close)
	s, err := New(Config{
		EdgeURL:     es.URL,
		SiteURL:     ss.URL,
		InternalKey: testKey,
		Logger:      slog.New(slog.NewJSONHandler(h.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.now = h.clock.Now
	h.s = s
	h.pub = s.PublicHandler()
	h.exp = s.ExportHandler()
	t.Cleanup(func() {
		if strings.Contains(h.logs.String(), testKey) {
			t.Error("internal key leaked into logs")
		}
	})
	return h
}

func serve(handler http.Handler, method, target string, body string, hdr map[string]string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func writeJ(w http.ResponseWriter, status int, s string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, s)
}

type tp struct {
	id, name                    string
	enabled, view, quar, online bool
}

func statusJSON(enabled, isolated bool, peers ...tp) string {
	type p struct {
		NodeID      string `json:"node_id"`
		Name        string `json:"name"`
		Enabled     bool   `json:"enabled"`
		AllowView   bool   `json:"allow_view"`
		AllowShare  bool   `json:"allow_share"`
		Quarantined bool   `json:"quarantined"`
		Online      bool   `json:"online"`
		Score       float64
	}
	var ps []p
	for _, x := range peers {
		ps = append(ps, p{x.id, x.name, x.enabled, x.view, true, x.quar, x.online, 1.5})
	}
	b, _ := json.Marshal(map[string]any{
		"node_id":   strings.Repeat("z", 32),
		"name":      "この鯖",
		"settings":  map[string]any{"enabled": enabled, "share_enabled": true},
		"isolation": map[string]any{"isolated": isolated},
		"peers":     ps,
	})
	return string(b)
}

// edgeMux は偽の edge（鍵を確かめ、状態と取り次ぎに答える）。
func edgeMux(status string, fetch func(w http.ResponseWriter, r *http.Request, node, rest string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(protocol.HeaderInternalKey) != testKey {
			writeJ(w, 401, `{"error":"bad key"}`)
			return
		}
		switch {
		case r.URL.Path == "/internal/v1/status":
			writeJ(w, 200, status)
		case strings.HasPrefix(r.URL.Path, "/internal/v1/fetch/") && fetch != nil:
			rest := strings.TrimPrefix(r.URL.Path, "/internal/v1/fetch/")
			node, rest, _ := strings.Cut(rest, "/")
			fetch(w, r, node, rest)
		default:
			writeJ(w, 404, `{"error":"not found"}`)
		}
	}
}

func videoListJSON(prefix string, n int, base time.Time, step time.Duration) string {
	var vs []protocol.Video
	for i := 0; i < n; i++ {
		vs = append(vs, protocol.Video{
			ID:        fmt.Sprintf("%s%07d", prefix, i),
			Title:     fmt.Sprintf("%s-%d", prefix, i),
			CreatedAt: base.Add(-time.Duration(i) * step).Format(time.RFC3339),
		})
	}
	b, _ := json.Marshal(protocol.VideoList{Videos: vs})
	return string(b)
}

func tsBytes(packets int) []byte {
	b := make([]byte, 188*packets)
	for i := 0; i < len(b); i += 188 {
		b[i] = 0x47
	}
	return b
}

const masterPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\n360p/playlist.m3u8\n"

var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("bad json %q: %v", w.Body.String(), err)
	}
	return v
}

// ---- 設定 ----

func TestNewRejectsBadConfig(t *testing.T) {
	cases := []Config{
		{InternalKey: ""},
		{InternalKey: "short"},
		{InternalKey: strings.Repeat("x", 31)},
		{InternalKey: strings.Repeat("x", 31) + " "},
		{InternalKey: testKey, EdgeURL: "ftp://edge"},
		{InternalKey: testKey, EdgeURL: "http://edge/path"},
		{InternalKey: testKey, SiteURL: "http://u:p@frontend"},
		{InternalKey: testKey, SiteHost: "a b"},
	}
	for i, c := range cases {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		if _, err := New(c); err == nil {
			t.Fatalf("case %d: want error", i)
		}
	}
	s, err := New(Config{InternalKey: testKey, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if s.cfg.Listen != ":8080" || s.cfg.ExportListen != ":8081" || s.edge.base != "http://aurora-edge:8080" ||
		s.site.BaseURL != "http://frontend:80" || s.site.Host != "localhost" {
		t.Fatalf("defaults not applied: %+v", s.cfg)
	}
}

func TestRunStartsAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, Config{InternalKey: testKey, Listen: "127.0.0.1:0", ExportListen: "127.0.0.1:0", AppsListen: "127.0.0.1:0",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	if err := Run(context.Background(), Config{InternalKey: "short"}); err == nil {
		t.Fatal("want error for short key")
	}
}

// ---- 利用者向け ----

func TestHealthzAndUnknownPaths(t *testing.T) {
	h := newHarness(t, nil, nil)
	w := serve(h.pub, "GET", "/api/aurora/healthz", "", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"ok":true}` {
		t.Fatalf("healthz: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("healthz headers: %v", w.Header())
	}
	for _, p := range []string{"/", "/api", "/api/aurora", "/api/aurora/", "/api/videos", "/export/v1/videos", "/api/auroraX/status",
		"/internal/v1/status", "/api/aurora/nothing", "/api/aurora/healthz/"} {
		w := serve(h.pub, "GET", p, "", nil)
		if w.Code != 404 {
			t.Fatalf("%s: want 404, got %d", p, w.Code)
		}
	}
	if len(h.edge.list()) != 0 || len(h.site.list()) != 0 {
		t.Fatal("unknown paths must not call edge or site")
	}
}

func TestPathValidationNoEdgeCall(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false), func(w http.ResponseWriter, r *http.Request, node, rest string) {
		w.WriteHeader(500)
	}), nil)
	id := "abcdefghij"
	base := "/api/aurora/peers/" + nodeA + "/videos/" + id
	bad := []struct{ method, path string }{
		{"GET", "/api/aurora/peers/" + strings.ToUpper(nodeA) + "/videos"},
		{"GET", "/api/aurora/peers/short/videos"},
		{"GET", "/api/aurora/peers/" + nodeA + "1/videos"},
		{"GET", "/api/aurora/peers/" + nodeA + "/videos/ABCDEFGHIJ"},
		{"GET", "/api/aurora/peers/" + nodeA + "/videos/abc"},
		{"GET", "/api/aurora/peers/" + nodeA + "/videos/abcdefghijk"},
		{"GET", base + "/hls/../../../../internal/v1/status"},
		{"GET", base + "/hls/360p/../playlist.m3u8"},
		{"GET", base + "/hls/./playlist.m3u8"},
		{"GET", base + "/hls/360p/segment1.ts"},
		{"GET", base + "/hls/360p/segment0000001.ts"},
		{"GET", base + "/hls/360p/segment001.mp4"},
		{"GET", base + "/hls/"},
		{"GET", base + "/hls"},
		{"GET", base + "/hls/playlist.m3u8/extra"},
		{"GET", base + "/hls/%2e%2e/playlist.m3u8"},
		{"GET", base + "/hls/360p%2Fplaylist.m3u8"},
		{"GET", "/api/aurora/peers/%61" + nodeA[1:] + "/videos"},
		{"GET", base + "/thumbnail/x"},
		{"GET", base + "/thumbnails"},
		{"GET", "/api/aurora/peers/" + nodeA + "//videos"},
		{"GET", base + "/hls/360p\\segment001.ts"},
		{"POST", "/api/aurora/videos"},
		{"PUT", base + "/hls/playlist.m3u8"},
		{"DELETE", "/api/aurora/peers/" + nodeA + "/videos"},
		{"PATCH", "/api/aurora/admin/peers/BAD"},
		{"DELETE", "/api/aurora/admin/peers/" + nodeA + "x"},
		{"POST", "/api/aurora/admin/peers/short/release"},
	}
	for _, b := range bad {
		w := serve(h.pub, b.method, b.path, "", nil)
		if w.Code != 404 {
			t.Fatalf("%s %s: want 404, got %d %s", b.method, b.path, w.Code, w.Body)
		}
	}
	w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+"/videos?q="+strings.Repeat("x", 101), "", nil)
	if w.Code != 400 {
		t.Fatalf("long query: want 400, got %d", w.Code)
	}
	w = serve(h.pub, "GET", "/api/aurora/videos?q="+strings.Repeat("x", 101), "", nil)
	if w.Code != 400 {
		t.Fatalf("long query: want 400, got %d", w.Code)
	}
	if n := len(h.edge.list()); n != 0 {
		t.Fatalf("invalid input reached edge %d times: %+v", n, h.edge.list())
	}
	if n := len(h.site.list()); n != 0 {
		t.Fatalf("invalid input reached site %d times", n)
	}

	// 正しい形はそのままの正規の形で edge に届く
	for path, want := range map[string]string{
		base + "/hls/360p/segment001.ts":         "/internal/v1/fetch/" + nodeA + "/videos/" + id + "/hls/360p/segment001.ts",
		base + "/hls/playlist.m3u8":              "/internal/v1/fetch/" + nodeA + "/videos/" + id + "/hls/playlist.m3u8",
		base + "/hls/1080p/playlist.m3u8":        "/internal/v1/fetch/" + nodeA + "/videos/" + id + "/hls/1080p/playlist.m3u8",
		base + "/thumbnail":                      "/internal/v1/fetch/" + nodeA + "/videos/" + id + "/thumbnail",
		base:                                     "/internal/v1/fetch/" + nodeA + "/videos/" + id,
		"/api/aurora/peers/" + nodeA + "/videos": "/internal/v1/fetch/" + nodeA + "/videos",
	} {
		before := len(h.edge.list())
		serve(h.pub, "GET", path, "", nil)
		calls := h.edge.list()[before:]
		found := false
		for _, c := range calls {
			if c.Path == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: edge did not get %s (got %+v)", path, want, calls)
		}
	}
}

func TestQueryForwarding(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, `{"videos":[]}`)
		}), nil)
	serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+"/videos?q=%E7%8C%AB%E2%80%AE&x=1&q=2", "", nil)
	// 書字方向の上書き文字は落ち、q 以外は渡さない
	var fetched bool
	for _, c := range h.edge.list() {
		if strings.HasPrefix(c.Path, "/internal/v1/fetch/") {
			fetched = true
			if c.Query != "q=%E7%8C%AB" {
				t.Fatalf("query not cleaned: %q", c.Query)
			}
		}
	}
	if !fetched {
		t.Fatal("edge fetch not called")
	}
}

func TestStatusAndPeers(t *testing.T) {
	st := statusJSON(true, false,
		tp{nodeA, "Alpha‮", true, true, false, true},
		tp{nodeB, "Bravo", true, true, false, false},
		tp{nodeC, "Charlie", true, true, true, true},  // 隔離中
		tp{nodeD, "Delta", true, false, false, true},  // 見ない
		tp{nodeE, "Echo", false, true, false, true},   // 無効
		tp{"BADNODE", "Bad", true, true, false, true}, // 形が違う
	)
	h := newHarness(t, edgeMux(st, nil), nil)
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	got := decode[map[string]any](t, w)
	if got["available"] != true || got["enabled"] != true || got["isolated"] != false || got["peers_online"] != float64(1) || got["name"] != "この鯖" {
		t.Fatalf("status: %v", got)
	}
	w = serve(h.pub, "GET", "/api/aurora/peers", "", nil)
	peers := decode[struct {
		Peers []publicPeer `json:"peers"`
	}](t, w)
	if len(peers.Peers) != 2 || peers.Peers[0].NodeID != nodeA || peers.Peers[0].Name != "Alpha" || !peers.Peers[0].Online ||
		peers.Peers[1].NodeID != nodeB || peers.Peers[1].Online || !strings.Contains(peers.Peers[0].NodeIDDisplay, "-") {
		t.Fatalf("peers: %+v", peers)
	}
	if strings.Contains(w.Body.String(), "score") || strings.Contains(w.Body.String(), "allow_share") {
		t.Fatalf("peers must not expose admin fields: %s", w.Body)
	}
	// 状態は少しだけ覚える
	n := h.edge.count("/internal/v1/status")
	serve(h.pub, "GET", "/api/aurora/status", "", nil)
	if h.edge.count("/internal/v1/status") != n {
		t.Fatal("status should be cached briefly")
	}
	h.clock.Advance(4 * time.Second)
	serve(h.pub, "GET", "/api/aurora/status", "", nil)
	if h.edge.count("/internal/v1/status") != n+1 {
		t.Fatal("status cache should expire")
	}
}

func TestStatusEdgeDown(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, nil)
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"available":false,"enabled":false,"apps":{"configured":false,"enabled":false,"peers_online":0},"teams":{"enabled":false,"peers_online":0},"music":{"enabled":false,"peers_online":0}}` {
		t.Fatalf("status when edge down: %d %s", w.Code, w.Body)
	}
	w = serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if w.Code != 502 {
		t.Fatalf("videos when edge down: %d", w.Code)
	}
}

func TestAggregation(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := statusJSON(true, false,
		tp{nodeA, "Alpha", true, true, false, true},
		tp{nodeB, "Bravo", true, true, false, true},    // 500 を返す
		tp{nodeC, "Charlie", true, true, false, false}, // オフライン
		tp{nodeD, "Delta", true, true, true, true},     // 隔離中
		tp{nodeE, "Echo", true, false, false, true},    // 見ない
		tp{nodeF, "Foxtrot", false, true, false, true}, // 無効
		tp{nodeG, "Golf", true, true, false, true},     // 壊れた JSON
		tp{nodeH, "Hotel‮", true, true, false, true},   // 正常
	)
	h := newHarness(t, edgeMux(st, func(w http.ResponseWriter, r *http.Request, node, rest string) {
		if rest != "videos" {
			w.WriteHeader(404)
			return
		}
		switch node {
		case nodeA:
			writeJ(w, 200, videoListJSON("aaa", 3, t0, 2*time.Minute)) // 0, -2, -4 分
		case nodeH:
			writeJ(w, 200, videoListJSON("hhh", 2, t0.Add(-time.Minute), 2*time.Minute)) // -1, -3 分
		case nodeB:
			writeJ(w, 500, `{"error":"boom"}`)
		case nodeG:
			writeJ(w, 200, `{"videos":[{"id":"BAD"}]}`)
		default:
			t.Errorf("edge fetch for peer that must not be queried: %s", node)
			w.WriteHeader(500)
		}
	}), nil)
	w := serve(h.pub, "GET", "/api/aurora/videos?q=x", "", nil)
	if w.Code != 200 {
		t.Fatalf("aggregate: %d %s", w.Code, w.Body)
	}
	got := decode[struct {
		Videos []nodeVideo `json:"videos"`
		Errors []peerError `json:"errors"`
	}](t, w)
	wantOrder := []string{"aaa0000000", "hhh0000000", "aaa0000001", "hhh0000001", "aaa0000002"}
	if len(got.Videos) != len(wantOrder) {
		t.Fatalf("want %d videos, got %+v", len(wantOrder), got.Videos)
	}
	for i, id := range wantOrder {
		v := got.Videos[i]
		if v.ID != id {
			t.Fatalf("order[%d]: want %s got %s", i, id, v.ID)
		}
		switch v.NodeID {
		case nodeA:
			if v.NodeName != "Alpha" {
				t.Fatalf("node name: %+v", v)
			}
		case nodeH:
			if v.NodeName != "Hotel" {
				t.Fatalf("node name not sanitized: %+v", v)
			}
		default:
			t.Fatalf("unexpected node: %+v", v)
		}
	}
	errs := map[string]string{}
	for _, e := range got.Errors {
		errs[e.NodeID] = e.Error
	}
	if len(errs) != 2 || errs[nodeB] != "bad_gateway" || errs[nodeG] != "bad_response" {
		t.Fatalf("errors: %+v", got.Errors)
	}
	for _, c := range h.edge.list() {
		if strings.HasPrefix(c.Path, "/internal/v1/fetch/") && c.Query != "q=x" {
			t.Fatalf("query not forwarded: %+v", c)
		}
	}
	if n := h.edge.count("/internal/v1/fetch/"); n != 4 {
		t.Fatalf("want 4 fetches (A, B, G, H), got %d", n)
	}
	raw := decode[map[string][]map[string]any](t, w)
	for _, k := range []string{"id", "title", "description", "created_at", "has_thumbnail", "node_id", "node_name"} {
		if _, ok := raw["videos"][0][k]; !ok {
			t.Fatalf("missing key %s in %v", k, raw["videos"][0])
		}
	}
}

func TestAggregationCapAndDisabled(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	enabled := true
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		en := enabled
		mu.Unlock()
		st := statusJSON(en, false,
			tp{nodeA, "A", true, true, false, true},
			tp{nodeB, "B", true, true, false, true},
			tp{nodeC, "C", true, true, false, true})
		edgeMux(st, func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, videoListJSON(node[:3], 100, t0.Add(-time.Duration(node[0]-'a')*time.Second), time.Minute))
		})(w, r)
	}, nil)
	w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	got := decode[struct {
		Videos []nodeVideo `json:"videos"`
	}](t, w)
	if len(got.Videos) != aggregateMaxVideos {
		t.Fatalf("want %d, got %d", aggregateMaxVideos, len(got.Videos))
	}
	for i := 1; i < len(got.Videos); i++ {
		if got.Videos[i-1].CreatedAt < got.Videos[i].CreatedAt {
			t.Fatalf("not sorted at %d", i)
		}
	}

	mu.Lock()
	enabled = false
	mu.Unlock()
	h.clock.Advance(time.Minute)
	n := h.edge.count("/internal/v1/fetch/")
	w = serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"videos":[],"errors":[]}` {
		t.Fatalf("disabled: %d %s", w.Code, w.Body)
	}
	if h.edge.count("/internal/v1/fetch/") != n {
		t.Fatal("disabled must not query peers")
	}
}

func TestAggregationConcurrencyLimit(t *testing.T) {
	var peers []tp
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("%c%c", 'a'+i%26, 'a'+i/26) + strings.Repeat("a", 30)
		peers = append(peers, tp{id, "p", true, true, false, true})
	}
	var mu sync.Mutex
	cur, peak := 0, 0
	h := newHarness(t, edgeMux(statusJSON(true, false, peers...), func(w http.ResponseWriter, r *http.Request, node, rest string) {
		mu.Lock()
		cur++
		if cur > peak {
			peak = cur
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		cur--
		mu.Unlock()
		writeJ(w, 200, `{"videos":[]}`)
	}), nil)
	w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > aggregateConcurrency || peak < 2 {
		t.Fatalf("peak concurrency %d (limit %d)", peak, aggregateConcurrency)
	}
}

func TestPeerVideoDetailAndList(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			switch rest {
			case "videos":
				writeJ(w, 200, videoListJSON("abc", 2, time.Now(), time.Minute))
			case "videos/abc0000000":
				writeJ(w, 200, `{"id":"abc0000000","title":"t\u0007","description":"d","created_at":"2026-12-01T21:00:00+09:00","has_thumbnail":true,"uploader_id":"secret"}`)
			case "videos/abc0000001":
				writeJ(w, 200, `{"id":"abc0000009","title":"t","created_at":"2026-12-01T00:00:00Z"}`)
			case "videos/abc0000002":
				writeJ(w, 403, `{"error":"no"}`)
			case "videos/abc0000003":
				writeJ(w, 429, `{"error":"slow down"}`)
			case "videos/abc0000004":
				writeJ(w, 503, `{"error":"isolated"}`)
			case "videos/abc0000006":
				writeJ(w, 503, `{"error":"busy"}`)
			case "videos/abc0000007/thumbnail":
				writeJ(w, 503, `{"error":"busy"}`)
			default:
				writeJ(w, 404, `{"error":"nf"}`)
			}
		}), nil)
	w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+"/videos/abc0000000", "", nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	raw := decode[map[string]any](t, w)
	if raw["node_id"] != nodeA || raw["node_name"] != "Alpha" || raw["title"] != "t" || raw["created_at"] != "2026-12-01T12:00:00Z" {
		t.Fatalf("detail: %v", raw)
	}
	if _, ok := raw["uploader_id"]; ok {
		t.Fatal("unknown fields must not pass through")
	}
	for id, code := range map[string]int{"abc0000001": 502, "abc0000002": 403, "abc0000003": 429, "abc0000004": 503, "abc0000005": 404, "abc0000006": 503} {
		w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+"/videos/"+id, "", nil)
		if w.Code != code {
			t.Fatalf("%s: want %d got %d", id, code, w.Code)
		}
	}
	// 混んでいる（busy）と止まっている（unavailable）を分けて伝える（画面の言い方が違う）
	for path, want := range map[string]string{
		"/videos/abc0000004":           `"unavailable"`,
		"/videos/abc0000006":           `"busy"`,
		"/videos/abc0000007/thumbnail": `"busy"`,
		"/videos/abc0000003":           `"rate_limited"`,
	} {
		w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+path, "", nil)
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s: want %s got %d %s", path, want, w.Code, w.Body.String())
		}
	}
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeA+"/videos", "", nil)
	list := decode[struct {
		Videos []nodeVideo `json:"videos"`
	}](t, w)
	if len(list.Videos) != 2 || list.Videos[0].NodeID != nodeA || list.Videos[0].NodeName != "Alpha" {
		t.Fatalf("peer list: %+v", list)
	}
}

// junkHeaders は上流が付けてくる、利用者に渡してはいけないヘッダー。
var junkHeaders = map[string]string{
	"Set-Cookie":                  "session=stolen; Path=/",
	"X-Upstream-Secret":           "s3cr3t",
	"Access-Control-Allow-Origin": "*",
	"Server":                      "evil/1.0",
	"Location":                    "http://evil.example/",
	"Content-Disposition":         "attachment; filename=x.html",
	"Link":                        "<http://evil.example>; rel=preload",
	"Refresh":                     "0;url=http://evil.example/",
}

func setJunk(w http.ResponseWriter) {
	for k, v := range junkHeaders {
		w.Header().Set(k, v)
	}
}

func assertNoJunk(t *testing.T, h http.Header) {
	t.Helper()
	for k := range junkHeaders {
		if h.Get(k) != "" {
			t.Fatalf("upstream header %s leaked: %v", k, h)
		}
	}
}

func TestHeaderHygieneUser(t *testing.T) {
	seg := tsBytes(10)
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			setJunk(w)
			switch rest {
			case "videos/abc0000000":
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, `{"id":"abc0000000","title":"<script>","created_at":"2026-12-01T00:00:00Z"}`)
			case "videos/abc0000000/thumbnail":
				w.Header().Set("Content-Type", "image/png; charset=x")
				w.Write(pngBytes)
			case "videos/abc0000001/thumbnail":
				w.Header().Set("Content-Type", "image/svg+xml")
				io.WriteString(w, "<svg onload=alert(1)>")
			case "videos/abc0000002/thumbnail":
				w.Header().Set("Content-Type", "image/png")
				io.WriteString(w, "<svg onload=alert(1)>")
			case "videos/abc0000000/hls/playlist.m3u8":
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, masterPlaylist)
			case "videos/abc0000001/hls/playlist.m3u8":
				io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://evil.example/x.m3u8\n")
			case "videos/abc0000000/hls/360p/segment001.ts":
				w.Header().Set("Content-Type", "text/html")
				w.Write(seg)
			case "videos/abc0000001/hls/360p/segment001.ts":
				io.WriteString(w, "<html>"+strings.Repeat("x", 1000))
			case "videos/abc0000003/hls/360p/segment001.ts":
				w.Header().Set("Content-Length", fmt.Sprint(protocol.MaxSegmentBytes+1))
				w.WriteHeader(200)
			default:
				w.WriteHeader(404)
			}
		}), nil)
	client := map[string]string{"Cookie": "refresh=topsecret", "Authorization": "Bearer usertoken", "X-Forwarded-For": "1.2.3.4"}
	base := "/api/aurora/peers/" + nodeA + "/videos/"

	w := serve(h.pub, "GET", base+"abc0000000", "", client)
	if w.Code != 200 || w.Header().Get("Content-Type") != jsonContentType || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("json headers: %d %v", w.Code, w.Header())
	}
	assertNoJunk(t, w.Header())

	w = serve(h.pub, "GET", base+"abc0000000/thumbnail", "", client)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), pngBytes) {
		t.Fatalf("thumbnail: %d %v", w.Code, w.Header())
	}
	assertMedia(t, w)
	for _, id := range []string{"abc0000001", "abc0000002"} {
		w = serve(h.pub, "GET", base+id+"/thumbnail", "", client)
		if w.Code != 502 || strings.Contains(w.Body.String(), "svg") {
			t.Fatalf("%s thumbnail: want 502, got %d %s", id, w.Code, w.Body)
		}
		assertNoJunk(t, w.Header())
	}

	w = serve(h.pub, "GET", base+"abc0000000/hls/playlist.m3u8", "", client)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" || !strings.HasPrefix(w.Body.String(), "#EXTM3U\n") ||
		!strings.Contains(w.Body.String(), "360p/playlist.m3u8") {
		t.Fatalf("playlist: %d %v %q", w.Code, w.Header(), w.Body)
	}
	assertMasterPlaylist(t, w)
	w = serve(h.pub, "GET", base+"abc0000001/hls/playlist.m3u8", "", client)
	if w.Code != 502 || strings.Contains(w.Body.String(), "evil") {
		t.Fatalf("bad playlist: want 502, got %d %s", w.Code, w.Body)
	}

	w = serve(h.pub, "GET", base+"abc0000000/hls/360p/segment001.ts", "", client)
	if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp2t" || !bytes.Equal(w.Body.Bytes(), seg) ||
		w.Header().Get("Content-Length") != fmt.Sprint(len(seg)) {
		t.Fatalf("segment: %d %v len=%d", w.Code, w.Header(), w.Body.Len())
	}
	assertMedia(t, w)
	w = serve(h.pub, "GET", base+"abc0000001/hls/360p/segment001.ts", "", client)
	if w.Code != 502 || strings.Contains(w.Body.String(), "html") {
		t.Fatalf("bad segment: want 502, got %d", w.Code)
	}
	w = serve(h.pub, "GET", base+"abc0000003/hls/360p/segment001.ts", "", client)
	if w.Code != 502 {
		t.Fatalf("oversize segment: want 502, got %d", w.Code)
	}

	// edge には利用者のヘッダーを何も渡さない
	for _, c := range h.edge.list() {
		if c.Header.Get(protocol.HeaderInternalKey) != testKey {
			t.Fatalf("missing internal key: %+v", c)
		}
		for _, k := range []string{"Cookie", "Authorization", "X-Forwarded-For"} {
			if c.Header.Get(k) != "" {
				t.Fatalf("client header %s leaked to edge: %+v", k, c.Header)
			}
		}
	}
}

func assertMedia(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	assertMediaCache(t, w, "private, max-age=300")
}

// assertMasterPlaylist はマスタープレイリストの応答のヘッダーを確かめる（覚えさせない no-cache）。
func assertMasterPlaylist(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	assertMediaCache(t, w, "no-cache")
}

func assertMediaCache(t *testing.T, w *httptest.ResponseRecorder, cacheControl string) {
	t.Helper()
	hd := w.Header()
	if hd.Get("Content-Security-Policy") != mediaCSP || hd.Get("X-Content-Type-Options") != "nosniff" || hd.Get("Cache-Control") != cacheControl {
		t.Fatalf("media headers: %v", hd)
	}
	assertNoJunk(t, hd)
}

// 途中で上限を超えた・切れた TS は接続を切る（正しいものとして受け取らせない）。
func TestSegmentTruncatedAborts(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false), func(w http.ResponseWriter, r *http.Request, node, rest string) {
		// 長さを言わずに上限を超えて送る
		w.WriteHeader(200)
		chunk := tsBytes(1000)
		for sent := 0; sent <= protocol.MaxSegmentBytes; sent += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}), nil)
	srv := httptest.NewServer(h.pub)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/aurora/peers/" + nodeA + "/videos/abc0000000/hls/360p/segment001.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err == nil {
		t.Fatalf("want broken transfer, read %d bytes cleanly", n)
	}
	if n > protocol.MaxSegmentBytes {
		t.Fatalf("read past the limit: %d", n)
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// ---- 集めた一覧：今の時刻を書いた相手が、ほかの相手の動画を押し出せない ----

func TestAggregationFairShare(t *testing.T) {
	old := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	counts := map[string]int{nodeA: 100, nodeB: 100, nodeC: 100, nodeD: 100}
	var mu sync.Mutex
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := map[string]int{}
		for k, v := range counts {
			c[k] = v
		}
		mu.Unlock()
		edgeMux(statusJSON(true, false,
			tp{nodeA, "A", true, true, false, true},
			tp{nodeB, "B", true, true, false, true},
			tp{nodeC, "C", true, true, false, true},
			tp{nodeD, "Evil", true, true, false, true}),
			func(w http.ResponseWriter, r *http.Request, node, rest string) {
				if node == nodeD {
					// 悪い相手：全部の created_at を今にする（24 時間の未来の上限の内側）
					writeJ(w, 200, videoListJSON("ddd", c[node], time.Now().UTC(), 0))
					return
				}
				writeJ(w, 200, videoListJSON(node[:3], c[node], old.Add(-time.Duration(node[0]-'a')*time.Second), time.Minute))
			})(w, r)
	}, nil)
	get := func(q string) map[string]int {
		w := serve(h.pub, "GET", "/api/aurora/videos?q="+q, "", nil)
		got := decode[struct {
			Videos []nodeVideo `json:"videos"`
		}](t, w)
		if len(got.Videos) != aggregateMaxVideos {
			t.Fatalf("want %d videos, got %d", aggregateMaxVideos, len(got.Videos))
		}
		per := map[string]int{}
		for i, v := range got.Videos {
			per[v.NodeID]++
			if i > 0 && got.Videos[i-1].CreatedAt < v.CreatedAt {
				t.Fatalf("not newest-first at %d", i)
			}
		}
		return per
	}
	// 4 つの相手が 100 件ずつ：どれも 50 件（今の時刻を書いた相手も 50 件まで）
	per := get("a")
	for _, n := range []string{nodeA, nodeB, nodeC, nodeD} {
		if per[n] != aggregateMaxVideos/4 {
			t.Fatalf("unfair share: %v", per)
		}
	}
	// 少ない相手の余りはほかに回る
	mu.Lock()
	counts[nodeA] = 10
	mu.Unlock()
	per = get("b")
	if per[nodeA] != 10 || per[nodeB]+per[nodeC]+per[nodeD] != 190 {
		t.Fatalf("redistribution: %v", per)
	}
	for _, n := range []string{nodeB, nodeC, nodeD} {
		if per[n] < 63 || per[n] > 64 {
			t.Fatalf("redistribution not even: %v", per)
		}
	}
}

func TestFairMergeLastRoundByTime(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(node string, n int, base time.Time) []aggItem {
		var l []aggItem
		for i := 0; i < n; i++ {
			// 相手が並べた順は信じない（逆順で渡す）
			l = append(l, aggItem{nodeVideo{protocol.Video{ID: fmt.Sprint(node, i)}, node, ""}, base.Add(time.Duration(i) * time.Hour)})
		}
		return l
	}
	out := fairMerge([][]aggItem{mk("a", 3, t0), mk("b", 3, t0.Add(time.Minute)), mk("c", 1, t0.Add(-time.Hour))}, 5)
	// 1 回目：a2・b2・c0、2 回目（2 件分）：b1・a1（新しい順）
	var ids []string
	for _, it := range out {
		ids = append(ids, it.v.ID)
	}
	if strings.Join(ids, ",") != "b2,a2,b1,a1,c0" {
		t.Fatalf("order: %v", ids)
	}
	if len(fairMerge(nil, 5)) != 0 || len(fairMerge([][]aggItem{mk("a", 3, t0)}, 0)) != 0 {
		t.Fatal("empty")
	}
}

// ---- 同じ相手・同じ ?q= への問い合わせはまとめ、少しだけ覚える ----

func TestAggregationCollapsesIdenticalFanOuts(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	var gateOnce sync.Once
	open := func() { gateOnce.Do(func() { close(gate) }) }
	h := newHarness(t, edgeMux(statusJSON(true, false,
		tp{nodeA, "A", true, true, false, true},
		tp{nodeB, "B", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			<-gate
			writeJ(w, 200, videoListJSON(node[:3], 2, t0, time.Minute))
		}), nil)
	t.Cleanup(open)
	var wg sync.WaitGroup
	codes := make([]int, aggregateSlots) // 同時に動くのは aggregateSlots 本まで
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = serve(h.pub, "GET", "/api/aurora/videos?q=same", "", nil).Code
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.edge.count("/internal/v1/fetch/") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("fan-out did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // ほかの依頼が問い合わせを始めてしまう余地を与える
	open()
	wg.Wait()
	for i, c := range codes {
		if c != 200 {
			t.Fatalf("request %d: %d", i, c)
		}
	}
	if n := h.edge.count("/internal/v1/fetch/"); n != 2 {
		t.Fatalf("%d identical lists caused %d peer fetches (want 2)", len(codes), n)
	}
	// ?q= の付いた一覧は覚えない（同時のものをまとめるだけ）：終わったあとの同じ依頼は問い合わせ直す
	serve(h.pub, "GET", "/api/aurora/videos?q=same", "", nil)
	if n := h.edge.count("/internal/v1/fetch/"); n != 4 {
		t.Fatalf("q results must not be cached: %d", n)
	}
	// ?q= なしの一覧は覚える。期限が過ぎれば問い合わせ直す
	serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if n := h.edge.count("/internal/v1/fetch/"); n != 6 {
		t.Fatalf("empty query cached: %d", n)
	}
	h.clock.Advance(listCacheTTL)
	serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if n := h.edge.count("/internal/v1/fetch/"); n != 8 {
		t.Fatalf("after ttl: %d", n)
	}
	c := h.s.lists
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.flights) != 0 || len(c.cache) != 2 || c.used <= 0 || c.used > c.budget {
		t.Fatalf("flights %d cache %d used %d", len(c.flights), len(c.cache), c.used)
	}
}
