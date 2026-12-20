package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

func siteVideo(id, status, team, thumb string) string {
	b, _ := json.Marshal(map[string]any{
		"id": id, "title": "題 " + id, "description": "説明", "filename": "secret.mp4", "uploader_id": "11111111-2222",
		"thumbnail_path": thumb, "team_id": team, "status": status, "processing_details": "internal",
		"created_at": "2026-12-01T10:00:00+09:00", "aurora_share": true,
	})
	return string(b)
}

// fakeVideoSite は Atomosidea の nginx の代わり。詳細はわざと非公開・チーム限定の動画も 200 で返し、
// HLS・サムネイルは ID を知っていれば誰にでも返す（core が先に公開を確かめることを試す）。
func fakeVideoSite(seg []byte) http.HandlerFunc {
	videos := map[string]string{
		"pub0000001": siteVideo("pub0000001", "public", "", "/videos/thumbnails/pub0000001"),
		"priv000001": siteVideo("priv000001", "private", "", "/videos/thumbnails/priv000001"),
		"proc000001": siteVideo("proc000001", "processing", "", ""),
		"team000001": siteVideo("team000001", "public", "team-1", "/videos/thumbnails/team000001"),
		"badthumb01": siteVideo("badthumb01", "public", "", "/videos/thumbnails/../../api/auth/me"),
		"extthumb01": siteVideo("extthumb01", "public", "", "http://169.254.169.254/latest/meta-data"),
		"svgthumb01": siteVideo("svgthumb01", "public", "", "/videos/thumbnails/svgthumb01"),
		"nothumb001": siteVideo("nothumb001", "public", "", ""),
		"badts00001": siteVideo("badts00001", "public", "", ""),
		"badpl00001": siteVideo("badpl00001", "public", "", ""),
	}
	return func(w http.ResponseWriter, r *http.Request) {
		setJunk(w)
		p := r.URL.Path
		switch {
		case p == "/api/videos":
			var items []string
			for _, id := range []string{"pub0000001", "priv000001", "team000001", "nothumb001"} {
				items = append(items, videos[id])
			}
			writeJ(w, 200, "["+strings.Join(items, ",")+"]")
		case strings.HasPrefix(p, "/api/videos/") && strings.Contains(p, "/stream/"):
			switch {
			case strings.HasPrefix(p, "/api/videos/badts00001/"):
				io.WriteString(w, "<html>"+strings.Repeat("x", 600))
			case strings.HasPrefix(p, "/api/videos/badpl00001/"):
				io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"http://evil/key\"\n")
			case strings.HasSuffix(p, ".m3u8"):
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, masterPlaylist)
			default:
				w.Header().Set("Content-Type", "text/html")
				w.Write(seg)
			}
		case strings.HasPrefix(p, "/api/videos/"):
			if v, ok := videos[strings.TrimPrefix(p, "/api/videos/")]; ok {
				writeJ(w, 200, v)
				return
			}
			writeJ(w, 404, `{"error":"Video not found"}`)
		case p == "/videos/thumbnails/svgthumb01":
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)
		case strings.HasPrefix(p, "/videos/thumbnails/"):
			w.Header().Set("Content-Type", "text/html")
			w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}
}

func exportHdr() map[string]string {
	return map[string]string{protocol.HeaderInternalKey: testKey, protocol.HeaderPeer: nodeB}
}

func TestExportAuth(t *testing.T) {
	h := newHarness(t, nil, fakeVideoSite(tsBytes(4)))
	cases := []struct {
		name   string
		method string
		hdr    map[string]string
		code   int
	}{
		{"no key", "GET", map[string]string{protocol.HeaderPeer: nodeB}, 401},
		{"wrong key", "GET", map[string]string{protocol.HeaderInternalKey: testKey[:len(testKey)-1] + "X", protocol.HeaderPeer: nodeB}, 401},
		{"short key", "GET", map[string]string{protocol.HeaderInternalKey: "k", protocol.HeaderPeer: nodeB}, 401},
		{"no peer", "GET", map[string]string{protocol.HeaderInternalKey: testKey}, 400},
		{"bad peer", "GET", map[string]string{protocol.HeaderInternalKey: testKey, protocol.HeaderPeer: "x"}, 400},
		{"post", "POST", exportHdr(), 405},
		{"head", "HEAD", exportHdr(), 405},
	}
	for _, c := range cases {
		w := serve(h.exp, c.method, "/export/v1/videos", "", c.hdr)
		if w.Code != c.code {
			t.Fatalf("%s: want %d got %d", c.name, c.code, w.Code)
		}
	}
	// X-Aurora-Peer が 2 つ
	req, _ := http.NewRequest("GET", "/export/v1/videos", nil)
	req.Header.Set(protocol.HeaderInternalKey, testKey)
	req.Header.Add(protocol.HeaderPeer, nodeB)
	req.Header.Add(protocol.HeaderPeer, nodeC)
	w := httptest.NewRecorder()
	h.exp.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("duplicate peer header: %d", w.Code)
	}
	for _, p := range []string{"/export/v1/hello", "/export/v1/signals", "/export/v1/", "/export/v1/nothing", "/export/v2/videos",
		"/api/aurora/videos", "/export/v1/videos/pub0000001/hls/../../../api/auth/me", "/export/v1/videos/pub0000001/hls/%2e%2e/x",
		"/export/v1/videos/PUB0000001", "/export/v1/videos/pub0000001/hls/360p/segment1.ts", "/export/v1//videos"} {
		if w := serve(h.exp, "GET", p, "", exportHdr()); w.Code != 404 {
			t.Fatalf("%s: want 404 got %d", p, w.Code)
		}
	}
	if n := len(h.site.list()); n != 0 {
		t.Fatalf("site must not be called for rejected requests: %d", n)
	}
}

func TestExportVisibility(t *testing.T) {
	seg := tsBytes(20)
	h := newHarness(t, nil, fakeVideoSite(seg))
	hd := exportHdr()

	// 一覧：公開・チームなしだけ
	w := serve(h.exp, "GET", "/export/v1/videos?q=%E9%A1%8C&team=team-1", "", hd)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	list := decode[protocol.VideoList](t, w)
	if len(list.Videos) != 2 || list.Videos[0].ID != "pub0000001" || list.Videos[1].ID != "nothumb001" ||
		!list.Videos[0].HasThumbnail || list.Videos[1].HasThumbnail {
		t.Fatalf("list: %+v", list)
	}
	for _, c := range h.site.list() {
		if c.Path == "/api/videos" && c.Query != "aurora=1&q=%E9%A1%8C" {
			t.Fatalf("only aurora=1 and q may be forwarded: %q", c.Query)
		}
	}
	for _, leak := range []string{"secret.mp4", "11111111", "team-1", "internal", "uploader", "filename", "status"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("list leaks %q: %s", leak, w.Body)
		}
	}

	// 詳細
	w = serve(h.exp, "GET", "/export/v1/videos/pub0000001", "", hd)
	raw := decode[map[string]any](t, w)
	if w.Code != 200 || len(raw) != 5 || raw["id"] != "pub0000001" || raw["created_at"] != "2026-12-01T01:00:00Z" || raw["has_thumbnail"] != true {
		t.Fatalf("detail: %d %v", w.Code, raw)
	}
	for _, id := range []string{"priv000001", "proc000001", "team000001", "none000001"} {
		if w := serve(h.exp, "GET", "/export/v1/videos/"+id, "", hd); w.Code != 404 {
			t.Fatalf("%s detail: want 404 got %d", id, w.Code)
		}
	}

	// 非公開・チーム限定の HLS・サムネイルは、この鯖が中身を返せても 404（読みに行かない）
	for _, id := range []string{"priv000001", "proc000001", "team000001", "none000001"} {
		for _, p := range []string{"/hls/playlist.m3u8", "/hls/360p/playlist.m3u8", "/hls/360p/segment001.ts", "/thumbnail"} {
			if w := serve(h.exp, "GET", "/export/v1/videos/"+id+p, "", hd); w.Code != 404 {
				t.Fatalf("%s%s: want 404 got %d", id, p, w.Code)
			}
		}
		for _, c := range h.site.list() {
			if strings.Contains(c.Path, "/stream/") && strings.Contains(c.Path, id) || strings.HasPrefix(c.Path, "/videos/thumbnails/"+id) {
				t.Fatalf("site file of non-public video %s was read: %s", id, c.Path)
			}
		}
	}

	// 形の違うサムネイルの場所は読みに行かない
	for _, id := range []string{"badthumb01", "extthumb01", "nothumb001"} {
		if w := serve(h.exp, "GET", "/export/v1/videos/"+id+"/thumbnail", "", hd); w.Code != 404 {
			t.Fatalf("%s thumbnail: want 404 got %d", id, w.Code)
		}
	}
	for _, c := range h.site.list() {
		if !strings.HasPrefix(c.Path, "/api/videos") && c.Path != "/videos/thumbnails/pub0000001" && c.Path != "/videos/thumbnails/svgthumb01" {
			t.Fatalf("unexpected site request: %s", c.Path)
		}
	}
	// 画像でないサムネイルは出さない
	if w := serve(h.exp, "GET", "/export/v1/videos/svgthumb01/thumbnail", "", hd); w.Code != 404 || strings.Contains(w.Body.String(), "svg") {
		t.Fatalf("svg thumbnail: want 404 got %d %s", w.Code, w.Body)
	}

	// 公開の動画
	w = serve(h.exp, "GET", "/export/v1/videos/pub0000001/thumbnail", "", hd)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), pngBytes) {
		t.Fatalf("thumbnail: %d %v", w.Code, w.Header())
	}
	assertMedia(t, w)
	w = serve(h.exp, "GET", "/export/v1/videos/pub0000001/hls/playlist.m3u8", "", hd)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" || !strings.Contains(w.Body.String(), "360p/playlist.m3u8") {
		t.Fatalf("playlist: %d %v %s", w.Code, w.Header(), w.Body)
	}
	assertMasterPlaylist(t, w)
	w = serve(h.exp, "GET", "/export/v1/videos/pub0000001/hls/360p/segment001.ts", "", hd)
	if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp2t" || !bytes.Equal(w.Body.Bytes(), seg) {
		t.Fatalf("segment: %d %v len=%d", w.Code, w.Header(), w.Body.Len())
	}
	assertMedia(t, w)
	// 中身の形が違う HLS は出さない
	if w := serve(h.exp, "GET", "/export/v1/videos/badts00001/hls/360p/segment001.ts", "", hd); w.Code != 404 || strings.Contains(w.Body.String(), "html") {
		t.Fatalf("bad ts: want 404 got %d", w.Code)
	}
	if w := serve(h.exp, "GET", "/export/v1/videos/badpl00001/hls/playlist.m3u8", "", hd); w.Code != 404 || strings.Contains(w.Body.String(), "evil") {
		t.Fatalf("bad playlist: want 404 got %d", w.Code)
	}
}

func TestExportPublicCache(t *testing.T) {
	h := newHarness(t, nil, fakeVideoSite(tsBytes(4)))
	hd := exportHdr()
	detail := func() int { return h.site.count("/api/videos/pub0000001") - h.site.count("/api/videos/pub0000001/") }
	for i := 0; i < 5; i++ {
		if w := serve(h.exp, "GET", "/export/v1/videos/pub0000001/hls/360p/segment001.ts", "", hd); w.Code != 200 {
			t.Fatalf("segment: %d", w.Code)
		}
	}
	if n := detail(); n != 1 {
		t.Fatalf("public check should be cached: %d detail calls", n)
	}
	// 覚えるのは publicOKTTL（5 秒）まで（印を外したらすぐ見えなくなるように。4.17.2）
	h.clock.Advance(publicOKTTL - time.Second)
	serve(h.exp, "GET", "/export/v1/videos/pub0000001/hls/360p/segment002.ts", "", hd)
	if n := detail(); n != 1 {
		t.Fatalf("still cached at 4s: %d", n)
	}
	h.clock.Advance(2 * time.Second)
	serve(h.exp, "GET", "/export/v1/videos/pub0000001/hls/360p/segment003.ts", "", hd)
	if n := detail(); n != 2 {
		t.Fatalf("cache should expire after 5s: %d", n)
	}
	// 非公開も短く覚える
	before := h.site.count("/api/videos/priv000001")
	for i := 0; i < 3; i++ {
		serve(h.exp, "GET", "/export/v1/videos/priv000001/hls/playlist.m3u8", "", hd)
	}
	if n := h.site.count("/api/videos/priv000001") - before; n != 1 {
		t.Fatalf("negative result should be cached briefly: %d", n)
	}
}

func TestPublicCacheBounded(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	c := newPublicCache(8, clock.Now)
	for i := 0; i < 100; i++ {
		c.put(string(rune('a'+i%26))+string(rune('a'+i/26)), true, siteclient.SiteVideo{})
		clock.Advance(time.Millisecond)
	}
	if c.len() > 8 {
		t.Fatalf("cache grew past its bound: %d", c.len())
	}
}

func TestExportSiteDown(t *testing.T) {
	h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) })
	for _, p := range []string{"/export/v1/videos", "/export/v1/videos/pub0000001", "/export/v1/videos/pub0000001/hls/playlist.m3u8"} {
		w := serve(h.exp, "GET", p, "", exportHdr())
		if w.Code != 502 {
			t.Fatalf("%s: want 502 got %d", p, w.Code)
		}
	}
}

// この鯖の nginx が混んでいる（429・503）ときは 503 busy（相手の edge は点数にしない）。ほかの誤りは 502 のまま。
func TestExportSiteBusy(t *testing.T) {
	for _, code := range []int{429, 503} {
		h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		for _, p := range []string{"/export/v1/videos", "/export/v1/videos/pub0000001",
			"/export/v1/videos/pub0000001/hls/playlist.m3u8", "/export/v1/videos/pub0000001/thumbnail"} {
			w := serve(h.exp, "GET", p, "", exportHdr())
			if w.Code != 503 || !strings.Contains(w.Body.String(), `"busy"`) || w.Header().Get("Retry-After") == "" {
				t.Fatalf("site %d %s: want 503 busy got %d %s", code, p, w.Code, w.Body.String())
			}
		}
	}
	// 詳細は通り、HLS だけが混んでいるとき（nginx の limit_req は場所ごと）も 503
	site := fakeVideoSite(tsBytes(4))
	h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/stream/") || strings.HasPrefix(r.URL.Path, "/videos/thumbnails/") {
			w.WriteHeader(429)
			return
		}
		site(w, r)
	})
	for _, p := range []string{"/export/v1/videos/pub0000001/hls/playlist.m3u8", "/export/v1/videos/pub0000001/hls/360p/segment000.ts",
		"/export/v1/videos/pub0000001/thumbnail"} {
		if w := serve(h.exp, "GET", p, "", exportHdr()); w.Code != 503 {
			t.Fatalf("stream busy %s: want 503 got %d", p, w.Code)
		}
	}
	// 500 は混み具合ではない
	h = newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	if w := serve(h.exp, "GET", "/export/v1/videos", "", exportHdr()); w.Code != 502 {
		t.Fatalf("site 500: want 502 got %d", w.Code)
	}
}

// 上限より大きい中身は相手に 404（502 だと相手が何度も取りに来る）。
func TestWriteSiteErrorTooLargeIsNotFound(t *testing.T) {
	for err, want := range map[error]int{
		siteclient.ErrTooLarge:                          http.StatusNotFound,
		fmt.Errorf("thumb: %w", siteclient.ErrTooLarge): http.StatusNotFound,
		siteclient.ErrNotFound:                          http.StatusNotFound,
		errors.New("boom"):                              http.StatusBadGateway,
	} {
		w := httptest.NewRecorder()
		writeSiteError(w, err)
		if w.Code != want {
			t.Errorf("%v: %d want %d", err, w.Code, want)
		}
	}
}
