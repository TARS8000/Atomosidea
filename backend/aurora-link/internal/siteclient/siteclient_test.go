package siteclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type seenReq struct {
	Path   string
	Query  string
	Host   string
	Cookie string
	Auth   string
}

// fakeSite は Atomosidea の nginx の代わり。
type fakeSite struct {
	mu   sync.Mutex
	reqs []seenReq
	h    http.HandlerFunc
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, seenReq{r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Get("Cookie"), r.Header.Get("Authorization")})
	f.mu.Unlock()
	f.h(w, r)
}

func (f *fakeSite) requests() []seenReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenReq(nil), f.reqs...)
}

func newSite(t *testing.T, h http.HandlerFunc) (*fakeSite, *Client) {
	t.Helper()
	fs := &fakeSite{h: h}
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	c := New(srv.URL+"/", "localhost")
	if err := c.CheckConfig(); err != nil {
		t.Fatal(err)
	}
	return fs, c
}

func writeJSON(w http.ResponseWriter, s string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Set-Cookie", "session=abc; Path=/")
	io.WriteString(w, s)
}

const listJSON = `[
 {"id":"aaaaaaaaa1","title":"公開‮動画","description":"説明\n2行目","thumbnail_path":"/videos/thumbnails/aaaaaaaaa1","team_id":"","status":"public","aurora_share":true,"created_at":"2026-12-01T10:00:00.123+09:00","uploader_id":"u1","filename":"x.mp4"},
 {"id":"aaaaaaaaa2","title":"非公開","status":"private","team_id":"","created_at":"2026-12-01T10:00:00Z"},
 {"id":"aaaaaaaaa3","title":"チーム","status":"public","aurora_share":true,"team_id":"t1","created_at":"2026-12-01T10:00:00Z"},
 {"id":"BAD","title":"形が違う","status":"public","aurora_share":true,"team_id":"","created_at":"2026-12-01T10:00:00Z"},
 {"id":"aaaaaaaaa4","title":"","thumbnail_path":"http://evil.example/x.png","status":"public","aurora_share":true,"team_id":"","created_at":"2026-11-01T00:00:00Z"},
 {"id":"aaaaaaaaa1","title":"重複","status":"public","aurora_share":true,"team_id":"","created_at":"2026-12-01T10:00:00Z"}
]`

func TestListPublicFiltersAndCleans(t *testing.T) {
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/videos" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, listJSON)
	})
	vs, err := c.ListPublic(context.Background(), "猫 & 犬")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 {
		t.Fatalf("want 2 videos, got %d: %+v", len(vs), vs)
	}
	v := vs[0]
	if v.ID != "aaaaaaaaa1" || v.Title != "公開動画" || v.Description != "説明\n2行目" || !v.HasThumbnail {
		t.Fatalf("unexpected first video: %+v", v)
	}
	if v.CreatedAt != "2026-12-01T01:00:00Z" {
		t.Fatalf("created_at not normalized: %q", v.CreatedAt)
	}
	if vs[1].ID != "aaaaaaaaa4" || vs[1].HasThumbnail || vs[1].Title != "(無題)" {
		t.Fatalf("unexpected second video: %+v", vs[1])
	}
	reqs := fs.requests()
	if len(reqs) != 1 {
		t.Fatalf("want 1 request, got %d", len(reqs))
	}
	if reqs[0].Host != "localhost" || reqs[0].Auth != "" || reqs[0].Cookie != "" {
		t.Fatalf("bad request hygiene: %+v", reqs[0])
	}
	if reqs[0].Query != "aurora=1&q=%E7%8C%AB+%26+%E7%8A%AC" {
		t.Fatalf("query not escaped: %q", reqs[0].Query)
	}
	// 2 回目も Cookie を送らない（Set-Cookie を覚えない）
	if _, err := c.ListPublic(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	reqs = fs.requests()
	if reqs[1].Cookie != "" || reqs[1].Query != "aurora=1" {
		t.Fatalf("second request leaked cookie or query: %+v", reqs[1])
	}
}

func TestListPublicRejectsLongQuery(t *testing.T) {
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, "[]") })
	if _, err := c.ListPublic(context.Background(), strings.Repeat("あ", 101)); err == nil {
		t.Fatal("want error for long query")
	}
	if len(fs.requests()) != 0 {
		t.Fatal("site must not be called")
	}
}

func TestJSONLimitsAndStatus(t *testing.T) {
	big := "[" + strings.Repeat(`{"id":"aaaaaaaaa1"},`, (MaxSiteJSONBytes/20)+10) + `{"id":"x"}]`
	cases := []struct {
		name string
		h    http.HandlerFunc
	}{
		{"too large", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, big) }},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest", http.StatusFound)
		}},
		{"500", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 500) }},
		{"html", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html></html>")
		}},
		{"garbage", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `[{"id":`) }},
		{"trailing", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `[] []`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, c := newSite(t, tc.h)
			if _, err := c.ListPublic(context.Background(), ""); err == nil {
				t.Fatal("want error")
			}
			if n := len(fs.requests()); n != 1 {
				t.Fatalf("want exactly 1 request (no redirect follow), got %d", n)
			}
		})
	}
}

func TestPublicVideo(t *testing.T) {
	_, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/videos/aaaaaaaaa1":
			writeJSON(w, `{"id":"aaaaaaaaa1","title":"t","status":"public","aurora_share":true,"team_id":"","thumbnail_path":"/videos/thumbnails/aaaaaaaaa1","created_at":"2026-12-01T10:00:00Z"}`)
		case "/api/videos/aaaaaaaaa2":
			writeJSON(w, `{"id":"aaaaaaaaa2","title":"t","status":"processing","team_id":"","created_at":"2026-12-01T10:00:00Z"}`)
		case "/api/videos/aaaaaaaaa3":
			writeJSON(w, `{"id":"aaaaaaaaa3","title":"t","status":"public","aurora_share":true,"team_id":"team","created_at":"2026-12-01T10:00:00Z"}`)
		case "/api/videos/aaaaaaaaa4":
			writeJSON(w, `{"id":"aaaaaaaaa1","title":"t","status":"public","aurora_share":true,"team_id":"","created_at":"2026-12-01T10:00:00Z"}`)
		case "/api/videos/aaaaaaaaa5":
			http.Error(w, "boom", 500)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	v, err := c.PublicVideo(ctx, "aaaaaaaaa1")
	if err != nil || v.ID != "aaaaaaaaa1" || !v.HasThumbnail() {
		t.Fatalf("public video: %+v %v", v, err)
	}
	for _, id := range []string{"aaaaaaaaa2", "aaaaaaaaa3", "aaaaaaaaa4", "aaaaaaaaa9", "AAAAAAAAA1", "../../x"} {
		if _, err := c.PublicVideo(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: want ErrNotFound, got %v", id, err)
		}
	}
	_, err = c.PublicVideo(ctx, "aaaaaaaaa5")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 500 || errors.Is(err, ErrNotFound) {
		t.Fatalf("want StatusError 500, got %v", err)
	}
}

func TestOpenHLSAndThumbnail(t *testing.T) {
	seg := strings.Repeat("G", 188*4)
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/videos/aaaaaaaaa1/stream/360p/segment001.ts":
			io.WriteString(w, seg)
		case "/api/videos/aaaaaaaaa1/stream/playlist.m3u8":
			io.WriteString(w, strings.Repeat("#", 300<<10)) // 上限 256 KiB を超える（長さは知らせない）
		case "/videos/thumbnails/aaaaaaaaa1":
			io.WriteString(w, "\x89PNG")
		case "/api/videos/aaaaaaaaa1/stream/720p/playlist.m3u8":
			w.WriteHeader(403)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	body, size, err := c.OpenHLS(ctx, "aaaaaaaaa1", "360p/segment001.ts")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(b) != seg || size != int64(len(seg)) {
		t.Fatalf("segment: size=%d err=%v len=%d", size, err, len(b))
	}

	body, _, err = c.OpenHLS(ctx, "aaaaaaaaa1", "playlist.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(body)
	body.Close()
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}

	if _, _, err := c.OpenHLS(ctx, "aaaaaaaaa1", "720p/playlist.m3u8"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("403 should be ErrNotFound, got %v", err)
	}

	before := len(fs.requests())
	for _, p := range []string{"../x", "360p/../../secret", "360p/segment1.ts", "a.m3u8", "playlist.m3u8?x"} {
		if _, _, err := c.OpenHLS(ctx, "aaaaaaaaa1", p); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%q: want ErrNotFound, got %v", p, err)
		}
	}
	for _, p := range []string{"/videos/thumbnails/..", "/videos/thumbnails/.", "/videos/thumbnails/", "/videos/thumbnails/a/b",
		"//evil/videos/thumbnails/x", "/api/videos/aaaaaaaaa1/stream/x", "http://evil/videos/thumbnails/x", "/videos/thumbnails/a?b", "/videos/thumbnails/" + strings.Repeat("a", 129)} {
		if _, _, err := c.OpenThumbnail(ctx, p); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%q: want ErrNotFound, got %v", p, err)
		}
	}
	if len(fs.requests()) != before {
		t.Fatal("invalid paths must not reach the site")
	}
	body, _, err = c.OpenThumbnail(ctx, "/videos/thumbnails/aaaaaaaaa1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(body)
	body.Close()
	if string(b) != "\x89PNG" {
		t.Fatalf("thumbnail body %q", b)
	}
}

func TestMe(t *testing.T) {
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/me" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer good":
			writeJSON(w, `{"id":"u1","isAdmin":true,"status":"active","email":"x"}`)
		case "Bearer gone":
			w.WriteHeader(404)
		case "Bearer broken":
			w.WriteHeader(502)
		default:
			w.WriteHeader(401)
		}
	})
	ctx := context.Background()
	m, err := c.Me(ctx, "Bearer good")
	if err != nil || !m.IsAdmin || m.Status != "active" || m.ID != "u1" {
		t.Fatalf("me: %+v %v", m, err)
	}
	for _, a := range []string{"Bearer bad", "Bearer gone"} {
		if _, err := c.Me(ctx, a); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: want ErrUnauthorized, got %v", a, err)
		}
	}
	if _, err := c.Me(ctx, "Bearer broken"); err == nil || errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrNotFound) {
		t.Fatalf("502 should be another error, got %v", err)
	}
	n := len(fs.requests())
	for _, a := range []string{"", "Bearer " + strings.Repeat("a", MaxAuthorizationBytes), "Bearer a\r\nX: y", "Bearer \x00"} {
		if _, err := c.Me(ctx, a); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("want ErrUnauthorized for bad header, got %v", err)
		}
	}
	if len(fs.requests()) != n {
		t.Fatal("bad headers must not reach the site")
	}
	// Authorization は Me だけ
	for _, r := range fs.requests() {
		if r.Path != "/api/auth/me" && r.Auth != "" {
			t.Fatalf("authorization leaked to %s", r.Path)
		}
	}
}

func TestCheckConfig(t *testing.T) {
	for _, u := range []string{"ftp://x", "http://", "http://u:p@x", "http://x/?a=b", "x", "http://x#f"} {
		if err := New(u, "localhost").CheckConfig(); err == nil {
			t.Fatalf("%q: want error", u)
		}
	}
	if err := New("http://frontend:80", "bad host\r\n").CheckConfig(); err == nil {
		t.Fatal("want error for bad host")
	}
	if err := New("http://frontend:80", "localhost").CheckConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestCapReader(t *testing.T) {
	for _, n := range []int{0, 9, 10} {
		r := &CapReader{R: strings.NewReader(strings.Repeat("x", n)), N: 10}
		b, err := io.ReadAll(r)
		if err != nil || len(b) != n {
			t.Fatalf("n=%d: %v %d", n, err, len(b))
		}
	}
	r := &CapReader{R: strings.NewReader(strings.Repeat("x", 11)), N: 10}
	if _, err := io.ReadAll(r); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestStripURLError(t *testing.T) {
	_, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {})
	c.BaseURL = "http://127.0.0.1:1"
	_, err := c.ListPublic(context.Background(), "secret-ish")
	if err == nil || strings.Contains(err.Error(), "127.0.0.1:1/api") || strings.Contains(fmt.Sprint(err), "secret-ish") {
		t.Fatalf("error should not contain the url: %v", err)
	}
}

// 長さが分かっていれば 1 回だけ領域を取り、言った長さ・上限と違えば誤り。
func TestReadCappedLen(t *testing.T) {
	data := []byte("0123456789")
	if b, err := ReadCappedLen(bytes.NewReader(data), 10, 10); err != nil || string(b) != "0123456789" || cap(b) != 10 {
		t.Fatalf("exact: %q %v cap=%d", b, err, cap(b))
	}
	if _, err := ReadCappedLen(bytes.NewReader(data), 9, 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("declared over max: %v", err)
	}
	if _, err := ReadCappedLen(bytes.NewReader(data), 100, 5); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("more than declared: %v", err)
	}
	if _, err := ReadCappedLen(bytes.NewReader(data), 100, 20); err == nil {
		t.Fatal("shorter than declared accepted")
	}
	if b, err := ReadCappedLen(bytes.NewReader(data), 10, -1); err != nil || len(b) != 10 {
		t.Fatalf("unknown length: %v", err)
	}
	if _, err := ReadCappedLen(bytes.NewReader(data), 9, -1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("unknown length over max: %v", err)
	}
}
