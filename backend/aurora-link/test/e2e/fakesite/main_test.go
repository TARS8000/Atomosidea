package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var idRe = regexp.MustCompile(`^[a-z0-9]{10}$`)

func newTestServer(t *testing.T, name, mode string) (*site, *httptest.Server) {
	t.Helper()
	s, err := newSite(name, mode)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.handler(slog.New(slog.NewJSONHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return s, srv
}

func get(t *testing.T, url, auth string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, b
}

func TestDeterministic(t *testing.T) {
	a, _ := newSite("site-b", modeNormal)
	b, _ := newSite("site-b", modeNormal)
	for i := range a.videos {
		if a.videos[i].Meta.ID != b.videos[i].Meta.ID {
			t.Fatal("ids differ")
		}
		if !idRe.MatchString(a.videos[i].Meta.ID) {
			t.Fatalf("bad id %q", a.videos[i].Meta.ID)
		}
		for p, f := range a.videos[i].Files {
			if !bytes.Equal(f.data, b.videos[i].Files[p].data) {
				t.Fatalf("file %s differs", p)
			}
		}
	}
	if videoID("site-b", "pub1") == videoID("site-a", "pub1") {
		t.Fatal("ids must depend on the name")
	}
}

func TestNormalSite(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)

	code, _, body := get(t, srv.URL+"/api/videos?aurora=1", "")
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	var list []siteVideo
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, v := range s.videos {
		if v.ExpectPublic {
			want[v.Meta.ID] = true
		}
	}
	if len(list) != len(want) || len(want) != 3 {
		t.Fatalf("list has %d, want %d", len(list), len(want))
	}
	for _, v := range list {
		if !want[v.ID] || v.Status != statusPublic || v.TeamID != "" {
			t.Fatalf("unexpected listed video %+v", v)
		}
	}
	for i := 1; i < len(list); i++ {
		if list[i].CreatedAt.After(list[i-1].CreatedAt) {
			t.Fatal("list must be newest first")
		}
	}

	code, _, body = get(t, srv.URL+"/api/videos?q=%E5%A4%95%E7%84%BC%E3%81%91", "")
	if code != 200 || strings.Count(string(body), `"id"`) != 1 {
		t.Fatalf("search: %d %s", code, body)
	}

	for _, v := range s.videos {
		code, _, _ := get(t, srv.URL+"/api/videos/"+v.Meta.ID, "")
		if (code == 200) != v.DetailOK {
			t.Fatalf("detail %s: %d", v.Slot, code)
		}
		// HLS は公開でなくても返る（本物の nginx → MinIO と同じ）
		code, hdr, pl := get(t, srv.URL+"/api/videos/"+v.Meta.ID+"/stream/playlist.m3u8", "")
		if code != 200 || !strings.HasPrefix(string(pl), "#EXTM3U\n") || hdr.Get("Content-Type") != "application/vnd.apple.mpegurl" {
			t.Fatalf("master %s: %d %q", v.Slot, code, pl)
		}
		code, _, pl = get(t, srv.URL+"/api/videos/"+v.Meta.ID+"/stream/360p/playlist.m3u8", "")
		if code != 200 || !strings.Contains(string(pl), "segment002.ts\n#EXT-X-ENDLIST") {
			t.Fatalf("media %s: %d", v.Slot, code)
		}
		for _, seg := range []string{"segment000.ts", "segment001.ts", "segment002.ts"} {
			code, _, b := get(t, srv.URL+"/api/videos/"+v.Meta.ID+"/stream/360p/"+seg, "")
			if code != 200 || len(b) == 0 || len(b)%188 != 0 {
				t.Fatalf("segment %s/%s: %d len %d", v.Slot, seg, code, len(b))
			}
			for i := 0; i < len(b); i += 188 {
				if b[i] != 0x47 {
					t.Fatalf("sync byte at %d", i)
				}
			}
		}
		if v.Meta.ThumbnailPath != "" {
			code, hdr, b := get(t, srv.URL+v.Meta.ThumbnailPath, "")
			if code != 200 || !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) || hdr.Get("Content-Type") != "image/png" {
				t.Fatalf("thumb %s: %d", v.Slot, code)
			}
		}
	}

	if code, _, _ := get(t, srv.URL+"/api/videos/"+s.videos[0].Meta.ID+"/stream/../../etc/passwd", ""); code == 200 {
		t.Fatal("traversal must not be served")
	}
	if code, _, _ := get(t, srv.URL+"/api/videos/0123456789/stream/playlist.m3u8", ""); code != 404 {
		t.Fatalf("unknown id: %d", code)
	}
}

func TestAdminDetailSeesHidden(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	for _, v := range s.videos {
		if v.ExpectPublic {
			continue
		}
		if code, _, _ := get(t, srv.URL+"/api/videos/"+v.Meta.ID, adminToken); code != 200 {
			t.Fatalf("admin detail %s: %d", v.Slot, code)
		}
	}
}

func TestMe(t *testing.T) {
	_, srv := newTestServer(t, "site-a", modeNormal)
	cases := []struct {
		auth  string
		code  int
		admin bool
	}{
		{"", 401, false},
		{"Bearer nope", 401, false},
		{userToken, 200, false},
		{adminToken, 200, true},
		{suspendedAdminToken, 200, true},
	}
	for _, c := range cases {
		code, _, body := get(t, srv.URL+"/api/auth/me", c.auth)
		if code != c.code {
			t.Fatalf("%q: %d", c.auth, code)
		}
		if code == 200 {
			var me struct {
				ID      string `json:"id"`
				IsAdmin bool   `json:"isAdmin"`
				Status  string `json:"status"`
			}
			if err := json.Unmarshal(body, &me); err != nil || me.IsAdmin != c.admin || me.ID == "" {
				t.Fatalf("%q: %s", c.auth, body)
			}
		}
	}
}

func TestEvilSite(t *testing.T) {
	s, srv := newTestServer(t, "site-c", modeEvil)
	code, _, body := get(t, srv.URL+"/api/videos?aurora=1", "")
	if code != 200 {
		t.Fatal(code)
	}
	var list []siteVideo
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	slots := map[string]*video{}
	for _, v := range s.videos {
		slots[v.Slot] = v
	}
	// 嘘の項目（チーム限定・変換中）も一覧に混ざっている
	var lies int
	for _, v := range list {
		if v.TeamID != "" || v.Status != statusPublic {
			lies++
		}
	}
	if lies != 2 {
		t.Fatalf("want 2 lying items, got %d", lies)
	}
	if !strings.Contains(slots["bidi"].Meta.Title, "\u202E") {
		t.Fatal("bidi title")
	}
	_, _, pl := get(t, srv.URL+"/api/videos/"+slots["abs"].Meta.ID+"/stream/playlist.m3u8", "")
	if !strings.Contains(string(pl), "https://evil.example/") {
		t.Fatal("abs playlist")
	}
	_, _, seg := get(t, srv.URL+"/api/videos/"+slots["html"].Meta.ID+"/stream/360p/segment000.ts", "")
	if !bytes.Contains(seg, []byte("<script>")) {
		t.Fatal("html segment")
	}
	// 壊れた詳細（500）と混んだ nginx（429）
	if code, _, _ := get(t, srv.URL+"/api/videos/"+slots["e500"].Meta.ID, ""); code != 500 {
		t.Fatalf("e500 detail: %d", code)
	}
	if code, _, _ := get(t, srv.URL+"/api/videos/"+slots["busy"].Meta.ID, ""); code != 429 {
		t.Fatalf("busy detail: %d", code)
	}
	_, hdr, svg := get(t, srv.URL+"/videos/thumbnails/"+slots["svg"].Meta.ID, "")
	if !bytes.Contains(svg, []byte("<svg")) || hdr.Get("Content-Type") != "image/png" {
		t.Fatal("svg thumbnail")
	}
	if testing.Short() {
		return
	}
	resp, err := http.Get(srv.URL + "/api/videos/" + slots["big"].Meta.ID + "/stream/360p/segment000.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ContentLength != -1 {
		t.Fatalf("big segment must be streamed without length, got %d", resp.ContentLength)
	}
	head := make([]byte, 188*3)
	if _, err := io.ReadFull(resp.Body, head); err != nil || head[0] != 0x47 || head[188] != 0x47 {
		t.Fatal("big segment prefix")
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if total := n + int64(len(head)); total <= 64<<20 || total%188 != 0 {
		t.Fatalf("big segment size %d", total)
	}
}
