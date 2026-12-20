package siteclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aurora-link/internal/protocol"
)

func siteJSON(i int, status string) string {
	return fmt.Sprintf(`{"id":"s%09d","user_id":"u","title":"t%d","description":"","minio_path":"m","entry_point_path":"index.html",`+
		`"thumbnail_url":null,"status":%q,"aurora_share":true,"created_at":"2026-01-01T00:00:00Z"}`, i, i, status)
}

// 静的サイトの一覧は件数の上限が無いので、通った項目が 100 件そろったら読むのをやめる。
func TestListAppsStopsAt100(t *testing.T) {
	var wrote atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "[")
		for i := 0; i < 5000; i++ {
			if i > 0 {
				io.WriteString(w, ",")
			}
			st := "public"
			if i%3 == 0 {
				st = "private"
			}
			n, err := io.WriteString(w, siteJSON(i, st))
			if err != nil {
				return
			}
			wrote.Add(int64(n))
		}
		io.WriteString(w, "]")
	}))
	defer srv.Close()
	c := New(srv.URL, "localhost")
	as, err := c.ListApps(context.Background(), protocol.AppSite, "")
	if err != nil || len(as) != protocol.MaxAppListItems {
		t.Fatalf("%v %d", err, len(as))
	}
	for _, a := range as {
		if a.Kind != protocol.AppSite || a.Entry != "index.html" || a.HasThumbnail {
			t.Fatalf("bad item %+v", a)
		}
	}
}

func TestListAppsShapes(t *testing.T) {
	body := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	defer srv.Close()
	c := New(srv.URL, "localhost")
	body = "null"
	if as, err := c.ListApps(context.Background(), protocol.AppSite, ""); err != nil || len(as) != 0 {
		t.Fatalf("null: %v %d", err, len(as))
	}
	// 型の違う項目・入口の形が違う項目・チームの項目・重複は落とす
	body = "[" + siteJSON(1, "public") + `,{"id":5},` + strings.Replace(siteJSON(2, "public"), `"index.html"`, `"../x.html"`, 1) + "," +
		strings.Replace(siteJSON(3, "public"), `"user_id"`, `"team_id":"t1","user_id"`, 1) + "," + siteJSON(1, "public") + "]"
	as, err := c.ListApps(context.Background(), protocol.AppSite, "")
	if err != nil || len(as) != 1 || as[0].ID != "s000000001" {
		t.Fatalf("filter: %v %+v", err, as)
	}
	for _, bad := range []string{`{}`, `[`, `[1,2`, `"x"`} {
		body = bad
		if _, err := c.ListApps(context.Background(), protocol.AppSite, ""); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := c.ListApps(context.Background(), "video", ""); err == nil {
		t.Fatal("bad kind accepted")
	}
}

func TestOpenAppFileRules(t *testing.T) {
	var gotHost, gotAE, gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotAE, gotCookie = r.Host, r.Header.Get("Accept-Encoding"), r.Header.Get("Cookie")
		switch r.URL.Path {
		case "/g.wasm.gz":
			w.Header().Set("Content-Encoding", "gzip")
			w.Write([]byte{0x1F, 0x8B, 0x08, 0})
		case "/y.js":
			w.Header().Set("Content-Encoding", "gzip")
			w.Write([]byte{0x1F, 0x8B, 0x08, 0})
		case "/b.js.br":
			w.Header().Set("Content-Encoding", "br")
			w.Write([]byte{1})
		case "/a.js":
			io.WriteString(w, "x()")
		case "/redir.js":
			http.Redirect(w, r, "http://evil.example/", http.StatusFound)
		case "/forbidden.js":
			w.WriteHeader(403)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "localhost")
	c.AppDomain = "sites.example"
	open := func(p string) (string, bool, error) {
		ap, ok := protocol.ParseAppPath(p)
		if !ok {
			t.Fatalf("path %q", p)
		}
		body, _, gz, err := c.OpenAppFile(context.Background(), "abc0123456", ap)
		if err != nil {
			return "", false, err
		}
		defer body.Close()
		b, _ := io.ReadAll(body)
		return string(b), gz, nil
	}
	if b, gz, err := open("a.js"); err != nil || gz || b != "x()" {
		t.Fatalf("a.js: %v %v %q", err, gz, b)
	}
	if gotHost != "abc0123456.sites.example" || gotAE != "" || gotCookie != "" {
		t.Fatalf("request: host %q ae %q cookie %q", gotHost, gotAE, gotCookie)
	}
	if _, gz, err := open("g.wasm.gz"); err != nil || !gz {
		t.Fatalf("wasm.gz: %v %v", err, gz)
	}
	for _, p := range []string{"y.js", "b.js.br", "redir.js", "forbidden.js", "missing.js"} {
		if _, _, err := open(p); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
	if _, _, err := open("redir.js"); err == nil || err == ErrNotFound {
		// 302 は 200 でない（StatusError）
		if err == nil {
			t.Fatal("redirect accepted")
		}
	}
	// 圧縮を展開する Transport を差し替えても、展開したものは使わない
	c.HTTP = &http.Client{}
	if _, _, err := open("y.js"); err == nil {
		t.Fatal("transparently decompressed file accepted")
	}
	// ドメインが無ければ読まない
	c.AppDomain = ""
	if _, _, err := open("a.js"); err != ErrNotFound {
		t.Fatalf("no domain: %v", err)
	}
}

func TestValidAppThumbnailPath(t *testing.T) {
	for _, c := range []struct {
		kind, p string
		ok      bool
	}{
		{protocol.AppGame, "/games/thumbnails/a.png", true},
		{protocol.AppSite, "/static-sites/thumbnails/a_b-c.jpg", true},
		{protocol.AppGame, "/static-sites/thumbnails/a.png", false},
		{protocol.AppSite, "/games/thumbnails/a.png", false},
		{protocol.AppGame, "/games/thumbnails/..", false},
		{protocol.AppGame, "/games/thumbnails/a/b.png", false},
		{protocol.AppGame, "http://evil/games/thumbnails/a.png", false},
		{"video", "/games/thumbnails/a.png", false},
	} {
		if ValidAppThumbnailPath(c.kind, c.p) != c.ok {
			t.Errorf("%s %q", c.kind, c.p)
		}
	}
}
