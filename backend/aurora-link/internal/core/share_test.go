package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"aurora-link/internal/protocol"
)

// ---- ほかの鯖に見せる印（aurora_share。4.17）による絞り込み ----

// shareSite は印を切り替えられる偽の Atomosidea（動画・ゲーム・チーム・曲を 2 つずつ：印あり・印なし）。
// 詳細はわざと印なしのものも 200 で返し（サイトの API の約束どおり）、HLS・サムネイル・ジャケットは ID を知っていれば返す。
type shareSite struct {
	mu     sync.Mutex
	shared map[string]bool // ID・トークン → 印
	seg    []byte
}

const (
	shVideoOn   = "vshare0001"
	shVideoOff  = "vshare0002"
	shGameOn    = "gshare0001"
	shGameOff   = "gshare0002"
	shTeamOn    = "teamshareon0000000000000"
	shTeamOff   = "teamshareoff000000000000"
	shMusicOn   = "0a0b0c0d01"
	shMusicOff  = "0a0b0c0d02"
	musicMaster = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\n64k/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\n128k/playlist.m3u8\n"
	musicMedia = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:6.000000,\nsegment000.ts\n#EXTINF:3.500000,\nsegment001.ts\n#EXT-X-ENDLIST\n"
)

func newShareSite() *shareSite {
	return &shareSite{shared: map[string]bool{
		shVideoOn: true, shVideoOff: false, shGameOn: true, shGameOff: false,
		shTeamOn: true, shTeamOff: false, shMusicOn: true, shMusicOff: false,
	}, seg: tsBytes(8)}
}

func (s *shareSite) set(id string, v bool) {
	s.mu.Lock()
	s.shared[id] = v
	s.mu.Unlock()
}

func (s *shareSite) is(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shared[id]
}

func (s *shareSite) video(id string) string {
	b, _ := json.Marshal(map[string]any{"id": id, "title": "v " + id, "status": "public", "team_id": "",
		"thumbnail_path": "/videos/thumbnails/" + id, "created_at": "2026-12-01T10:00:00Z", "aurora_share": s.is(id)})
	return string(b)
}

func (s *shareSite) game(id string) string {
	b, _ := json.Marshal(map[string]any{"id": id, "title": "g " + id, "status": "public", "team_id": "",
		"thumbnail_url": "/games/thumbnails/" + id + ".png", "native_width": 640, "native_height": 480, "scale": 1,
		"created_at": "2026-12-01T10:00:00Z", "aurora_share": s.is(id)})
	return string(b)
}

func (s *shareSite) team(token string) string {
	b, _ := json.Marshal(map[string]any{"token": token, "name": "t " + token, "is_public": true,
		"created_at": "2026-12-01T10:00:00Z", "aurora_share": s.is(token)})
	return string(b)
}

func (s *shareSite) music(id string) string {
	b, _ := json.Marshal(map[string]any{"id": id, "title": "m " + id, "artist": "A", "description": "d", "status": "public",
		"team_id": "", "uploader_id": "secret-uploader", "processing_details": "internal",
		"playlist_path": "/api/music/" + id + "/stream/playlist.m3u8", "cover_path": "/api/music/" + id + "/cover/0123456789abcdef.jpg",
		"duration_seconds": 123.5, "created_at": "2026-12-01T10:00:00Z", "aurora_share": s.is(id)})
	return string(b)
}

// list は ?aurora=1 なら印のあるものだけを返す（サイトの API の約束）。印は各項目にも付く。
func (s *shareSite) list(r *http.Request, ids []string, item func(string) string) string {
	only := r.URL.Query().Get("aurora") == "1"
	var out []string
	for _, id := range ids {
		if only && !s.is(id) {
			continue
		}
		out = append(out, item(id))
	}
	return "[" + strings.Join(out, ",") + "]"
}

func (s *shareSite) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/api/videos":
			writeJ(w, 200, s.list(r, []string{shVideoOn, shVideoOff}, s.video))
		case p == "/api/games":
			writeJ(w, 200, s.list(r, []string{shGameOn, shGameOff}, s.game))
		case p == "/api/teams":
			writeJ(w, 200, s.list(r, []string{shTeamOn, shTeamOff}, s.team))
		case p == "/api/music":
			writeJ(w, 200, s.list(r, []string{shMusicOn, shMusicOff}, s.music))
		case p == "/api/videos/"+shVideoOn || p == "/api/videos/"+shVideoOff:
			writeJ(w, 200, s.video(strings.TrimPrefix(p, "/api/videos/")))
		case p == "/api/games/"+shGameOn || p == "/api/games/"+shGameOff:
			writeJ(w, 200, s.game(strings.TrimPrefix(p, "/api/games/")))
		case p == "/api/teams/"+shTeamOn || p == "/api/teams/"+shTeamOff:
			writeJ(w, 200, s.team(strings.TrimPrefix(p, "/api/teams/")))
		case p == "/api/teams/"+shTeamOn+"/content" || p == "/api/teams/"+shTeamOff+"/content":
			writeJ(w, 200, `[]`)
		case p == "/api/music/"+shMusicOn || p == "/api/music/"+shMusicOff:
			writeJ(w, 200, s.music(strings.TrimPrefix(p, "/api/music/")))
		case strings.HasSuffix(p, "/stream/playlist.m3u8") && strings.HasPrefix(p, "/api/music/"):
			io.WriteString(w, musicMaster)
		case strings.HasSuffix(p, "/playlist.m3u8") && strings.HasPrefix(p, "/api/music/"):
			io.WriteString(w, musicMedia)
		case strings.HasSuffix(p, "/stream/playlist.m3u8"):
			io.WriteString(w, masterPlaylist)
		case strings.Contains(p, "/stream/") && strings.HasSuffix(p, ".ts"):
			w.Write(s.seg)
		case strings.HasPrefix(p, "/videos/thumbnails/"), strings.HasPrefix(p, "/games/thumbnails/"),
			strings.HasPrefix(p, "/api/music/") && strings.Contains(p, "/cover/"):
			w.Write(pngBytes)
		default:
			writeJ(w, 404, `{"error":"nf"}`)
		}
	}
}

func TestExportOnlyAuroraShared(t *testing.T) {
	site := newShareSite()
	h := newHarness(t, nil, site.handler())
	hd := exportHdr()
	get := func(p string) *httptest.ResponseRecorder { return serve(h.exp, "GET", p, "", hd) }

	// 一覧：印のあるものだけ
	for _, c := range []struct{ path, on, off string }{
		{"/export/v1/videos", shVideoOn, shVideoOff},
		{"/export/v1/games", shGameOn, shGameOff},
		{"/export/v1/teams", shTeamOn, shTeamOff},
		{"/export/v1/music", shMusicOn, shMusicOff},
	} {
		w := get(c.path)
		if w.Code != 200 || !strings.Contains(w.Body.String(), c.on) || strings.Contains(w.Body.String(), c.off) {
			t.Fatalf("%s: %d %s", c.path, w.Code, w.Body)
		}
	}
	// 詳細・中身：印のないものは 404（サイトは詳細を 200 で返すが、aurora_share:false）
	for _, p := range []string{
		"/export/v1/videos/" + shVideoOff, "/export/v1/videos/" + shVideoOff + "/hls/playlist.m3u8",
		"/export/v1/videos/" + shVideoOff + "/hls/360p/segment001.ts", "/export/v1/videos/" + shVideoOff + "/thumbnail",
		"/export/v1/games/" + shGameOff, "/export/v1/games/" + shGameOff + "/thumbnail",
		"/export/v1/teams/" + shTeamOff, "/export/v1/teams/" + shTeamOff + "/posts",
		"/export/v1/music/" + shMusicOff, "/export/v1/music/" + shMusicOff + "/cover",
		"/export/v1/music/" + shMusicOff + "/hls/playlist.m3u8", "/export/v1/music/" + shMusicOff + "/hls/64k/segment000.ts",
	} {
		if w := get(p); w.Code != 404 {
			t.Fatalf("%s: want 404 got %d %s", p, w.Code, w.Body)
		}
	}
	for _, c := range h.site.list() {
		if strings.Contains(c.Path, "/stream/") && (strings.Contains(c.Path, shVideoOff) || strings.Contains(c.Path, shMusicOff)) ||
			strings.Contains(c.Path, "thumbnails/"+shVideoOff) || strings.Contains(c.Path, "thumbnails/"+shGameOff) ||
			strings.Contains(c.Path, shMusicOff+"/cover/") {
			t.Fatalf("file of a non-shared item was read: %s", c.Path)
		}
	}
	// 印のあるものは見える
	for _, p := range []string{
		"/export/v1/videos/" + shVideoOn, "/export/v1/videos/" + shVideoOn + "/hls/playlist.m3u8",
		"/export/v1/videos/" + shVideoOn + "/hls/360p/segment001.ts", "/export/v1/videos/" + shVideoOn + "/thumbnail",
		"/export/v1/games/" + shGameOn, "/export/v1/games/" + shGameOn + "/thumbnail",
		"/export/v1/teams/" + shTeamOn, "/export/v1/teams/" + shTeamOn + "/posts",
		"/export/v1/music/" + shMusicOn, "/export/v1/music/" + shMusicOn + "/cover",
		"/export/v1/music/" + shMusicOn + "/hls/playlist.m3u8", "/export/v1/music/" + shMusicOn + "/hls/64k/playlist.m3u8",
		"/export/v1/music/" + shMusicOn + "/hls/64k/segment000.ts",
	} {
		if w := get(p); w.Code != 200 {
			t.Fatalf("%s: want 200 got %d %s", p, w.Code, w.Body)
		}
	}

	// 印を外す：一覧・詳細はすぐ、HLS・サムネイル・ジャケット（覚えた結果を使う）は publicOKTTL のうちに 404
	for _, id := range []string{shVideoOn, shGameOn, shTeamOn, shMusicOn} {
		site.set(id, false)
	}
	for _, p := range []string{"/export/v1/videos", "/export/v1/games", "/export/v1/teams", "/export/v1/music"} {
		w := get(p)
		if w.Code != 200 || strings.Contains(w.Body.String(), "share0001") || strings.Contains(w.Body.String(), shTeamOn) ||
			strings.Contains(w.Body.String(), shMusicOn) {
			t.Fatalf("%s after unshare: %d %s", p, w.Code, w.Body)
		}
	}
	for _, p := range []string{"/export/v1/videos/" + shVideoOn, "/export/v1/games/" + shGameOn,
		"/export/v1/teams/" + shTeamOn, "/export/v1/music/" + shMusicOn} {
		if w := get(p); w.Code != 404 {
			t.Fatalf("%s after unshare: want 404 got %d", p, w.Code)
		}
	}
	media := []string{
		"/export/v1/videos/" + shVideoOn + "/hls/360p/segment001.ts", "/export/v1/videos/" + shVideoOn + "/thumbnail",
		"/export/v1/games/" + shGameOn + "/thumbnail", "/export/v1/teams/" + shTeamOn + "/posts",
		"/export/v1/music/" + shMusicOn + "/cover", "/export/v1/music/" + shMusicOn + "/hls/64k/segment000.ts",
	}
	if publicOKTTL > 5*time.Second || publicNGTTL > 5*time.Second {
		t.Fatalf("public cache TTL too long: %v / %v", publicOKTTL, publicNGTTL)
	}
	h.clock.Advance(publicOKTTL)
	for _, p := range media {
		if w := get(p); w.Code != 404 {
			t.Fatalf("%s after TTL: want 404 got %d", p, w.Code)
		}
	}
	// 印を付け直せば publicNGTTL のうちに見える
	for _, id := range []string{shVideoOn, shGameOn, shTeamOn, shMusicOn} {
		site.set(id, true)
	}
	h.clock.Advance(publicNGTTL)
	for _, p := range media {
		if w := get(p); w.Code != 200 {
			t.Fatalf("%s after reshare: want 200 got %d", p, w.Code)
		}
	}
}

// ---- 音楽の export の形（4.16.4） ----

func TestExportMusicShape(t *testing.T) {
	site := newShareSite()
	h := newHarness(t, nil, site.handler())
	hd := exportHdr()
	w := serve(h.exp, "GET", "/export/v1/music?q=%E7%8C%AB", "", hd)
	l := decode[protocol.MusicList](t, w)
	if w.Code != 200 || len(l.Music) != 1 || l.Music[0].ID != shMusicOn || l.Music[0].Artist != "A" ||
		l.Music[0].DurationSeconds != 123.5 || !l.Music[0].HasCover {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"secret-uploader", "internal", "cover_path", "playlist_path", "status", "team", "0123456789abcdef"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("list leaks %q: %s", leak, w.Body)
		}
	}
	for _, c := range h.site.list() {
		if c.Path == "/api/music" && c.Query != "aurora=1&q=%E7%8C%AB" {
			t.Fatalf("music list query: %q", c.Query)
		}
	}
	w = serve(h.exp, "GET", "/export/v1/music/"+shMusicOn, "", hd)
	raw := decode[map[string]any](t, w)
	if w.Code != 200 || len(raw) != 7 || raw["id"] != shMusicOn || raw["has_cover"] != true {
		t.Fatalf("detail: %d %v", w.Code, raw)
	}
	w = serve(h.exp, "GET", "/export/v1/music/"+shMusicOn+"/hls/playlist.m3u8", "", hd)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "128k/playlist.m3u8") || w.Header().Get("Cache-Control") != masterPlaylistCacheControl {
		t.Fatalf("master: %d %v %s", w.Code, w.Header(), w.Body)
	}
	w = serve(h.exp, "GET", "/export/v1/music/"+shMusicOn+"/hls/128k/playlist.m3u8", "", hd)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "segment001.ts") {
		t.Fatalf("media: %d %s", w.Code, w.Body)
	}
	w = serve(h.exp, "GET", "/export/v1/music/"+shMusicOn+"/hls/128k/segment001.ts", "", hd)
	if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp2t" || !bytes.Equal(w.Body.Bytes(), site.seg) {
		t.Fatalf("segment: %d %v", w.Code, w.Header())
	}
	w = serve(h.exp, "GET", "/export/v1/music/"+shMusicOn+"/cover", "", hd)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("cover: %d %v", w.Code, w.Header())
	}
	// 形の違うパス（動画の画質の名前・大文字・..）は 404 で、サイトに問い合わせない
	before := len(h.site.list())
	for _, p := range []string{"/hls/360p/playlist.m3u8", "/hls/64k/../playlist.m3u8", "/hls/64K/segment000.ts", "/thumbnail", "/hls/64k/segment1.ts"} {
		if w := serve(h.exp, "GET", "/export/v1/music/"+shMusicOn+p, "", hd); w.Code != 404 {
			t.Fatalf("%s: want 404 got %d", p, w.Code)
		}
	}
	if n := len(h.site.list()); n != before {
		t.Fatalf("site called for bad paths: %d", n-before)
	}
}

// ---- 音楽の利用者 API（4.16.5）と古い版の相手 ----

const (
	nodeNew = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	nodeOld = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func musicStatusJSON() string {
	b, _ := json.Marshal(map[string]any{
		"node_id": strings.Repeat("z", 32), "name": "この鯖",
		"settings":  map[string]any{"enabled": true, "share_enabled": true},
		"isolation": map[string]any{"isolated": false},
		"peers": []map[string]any{
			{"node_id": nodeNew, "name": "新しい鯖", "enabled": true, "allow_view": true, "online": true, "remote_music": true},
			{"node_id": nodeOld, "name": "古い鯖", "enabled": true, "allow_view": true, "online": true},
		},
	})
	return string(b)
}

func musicEdge(t *testing.T) http.HandlerFunc {
	item := func(id string) protocol.Music {
		return protocol.Music{ID: id, Title: "曲 " + id, Artist: "A", CreatedAt: "2026-12-01T10:00:00Z", DurationSeconds: 61, HasCover: true}
	}
	return edgeMux(musicStatusJSON(), func(w http.ResponseWriter, r *http.Request, node, rest string) {
		if node != nodeNew {
			t.Errorf("music fetched from %s (%s)", node, rest)
			writeJ(w, 403, `{"error":"music not shared"}`)
			return
		}
		switch {
		case rest == "music":
			// 検索語は edge にそのまま渡る（渡らないと相手の鯖で絞れない）
			if q := r.URL.Query().Get("q"); q != "" && q != "x" {
				t.Errorf("music list q=%q", q)
			}
			if r.URL.Query().Get("q") == "x" {
				writeJ(w, 200, `{"music":[]}`)
				return
			}
			b, _ := json.Marshal(protocol.MusicList{Music: []protocol.Music{item(shMusicOn)}})
			writeJ(w, 200, string(b))
		case rest == "music/"+shMusicOn:
			b, _ := json.Marshal(item(shMusicOn))
			writeJ(w, 200, string(b))
		case rest == "music/"+shMusicOn+"/cover":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBytes)
		case rest == "music/"+shMusicOn+"/hls/playlist.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, musicMaster)
		case rest == "music/"+shMusicOn+"/hls/64k/segment000.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(tsBytes(4))
		default:
			writeJ(w, 404, `{"error":"not found"}`)
		}
	})
}

func TestUserMusicAPI(t *testing.T) {
	h := newHarness(t, musicEdge(t), nil)
	// status の music：聴ける鯖は remote_music を知らせてきた新しい鯖だけ（古い鯖は数えない）
	if w := serve(h.pub, "GET", "/api/aurora/status", "", nil); !strings.Contains(w.Body.String(), `"music":{"enabled":true,"peers_online":1}`) {
		t.Fatalf("status: %s", w.Body)
	}
	w := serve(h.pub, "GET", "/api/aurora/music", "", nil)
	var all struct {
		Music  []map[string]any `json:"music"`
		Errors []peerError      `json:"errors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &all); err != nil || w.Code != 200 || len(all.Music) != 1 || len(all.Errors) != 0 ||
		all.Music[0]["node_id"] != nodeNew || all.Music[0]["node_name"] != "新しい鯖" || all.Music[0]["artist"] != "A" ||
		all.Music[0]["duration_seconds"] != float64(61) || all.Music[0]["has_cover"] != true {
		t.Fatalf("all: %d %s", w.Code, w.Body)
	}
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+"/music", "", nil)
	if w.Code != 200 || !strings.HasPrefix(w.Body.String(), `{"music":[{"id":"`+shMusicOn) {
		t.Fatalf("peer list: %d %s", w.Code, w.Body)
	}
	// ?q= は相手の鯖まで届く（相手ごと・すべての鯖）
	for _, p := range []string{"/api/aurora/peers/" + nodeNew + "/music?q=x", "/api/aurora/music?q=x"} {
		if w = serve(h.pub, "GET", p, "", nil); w.Code != 200 || strings.Contains(w.Body.String(), shMusicOn) {
			t.Fatalf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+"/music/"+shMusicOn, "", nil)
	if m := decode[map[string]any](t, w); w.Code != 200 || m["id"] != shMusicOn || m["node_id"] != nodeNew {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+"/music/"+shMusicOn+"/cover", "", nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("cover: %d %v", w.Code, w.Header())
	}
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+"/music/"+shMusicOn+"/hls/playlist.m3u8", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "64k/playlist.m3u8") {
		t.Fatalf("master: %d %s", w.Code, w.Body)
	}
	assertMasterPlaylist(t, w)
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+"/music/"+shMusicOn+"/hls/64k/segment000.ts", "", nil)
	if w.Code != 200 || w.Body.Len() != 4*188 {
		t.Fatalf("segment: %d", w.Code)
	}
	assertMedia(t, w)
	// 古い版の相手（remote_music なし）は問い合わせずに 403
	before := h.edge.count("/internal/v1/fetch/" + nodeOld)
	for _, p := range []string{"/music", "/music/" + shMusicOn} {
		if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeOld+p, "", nil); w.Code != 403 || !strings.Contains(w.Body.String(), "forbidden") {
			t.Fatalf("old peer %s: %d %s", p, w.Code, w.Body)
		}
	}
	if n := h.edge.count("/internal/v1/fetch/" + nodeOld); n != before {
		t.Fatalf("old peer was asked for music: %d", n-before)
	}
	// 形の違うパスは 404
	for _, p := range []string{"/music/ZZ", "/music/" + shMusicOn + "/hls/360p/playlist.m3u8", "/music/" + shMusicOn + "/hls",
		"/music/" + shMusicOn + "/thumbnail"} {
		if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeNew+p, "", nil); w.Code != 404 {
			t.Fatalf("%s: want 404 got %d", p, w.Code)
		}
	}
	// 相手の一覧に music
	w = serve(h.pub, "GET", "/api/aurora/peers", "", nil)
	var peers struct {
		Peers []publicPeer `json:"peers"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &peers)
	if len(peers.Peers) != 2 || peers.Peers[0].Music != true || peers.Peers[1].Music != false || !peers.Peers[1].Videos {
		t.Fatalf("peers: %s", w.Body)
	}
}

func TestMediaAuthMusic(t *testing.T) {
	h := newHarness(t, musicEdge(t), nil)
	for _, c := range []struct {
		uri  string
		want int
	}{
		{"/api/aurora/peers/" + nodeNew + "/music/" + shMusicOn + "/hls/64k/segment000.ts", 204},
		{"/api/aurora/peers/" + nodeNew + "/music/" + shMusicOn + "/cover", 204},
		{"/api/aurora/peers/" + nodeOld + "/music/" + shMusicOn + "/cover", 403},
		{"/api/aurora/peers/" + nodeOld + "/videos/" + shVideoOn + "/thumbnail", 204},
		{"/api/aurora/peers/" + nodeNew + "/music/" + shMusicOn + "/coverx", 403},
	} {
		w := serve(h.pub, "GET", "/api/aurora/media-auth", "", map[string]string{"X-Original-URI": c.uri})
		if w.Code != c.want {
			t.Fatalf("%s: want %d got %d", c.uri, c.want, w.Code)
		}
	}
}

func TestMusicListBudget(t *testing.T) {
	if n := unsafe.Sizeof(protocol.Music{}); n > musicHeaderBytes {
		t.Fatalf("protocol.Music is %d bytes > musicHeaderBytes %d", n, musicHeaderBytes)
	}
	if n := unsafe.Sizeof(aggMusicItem{}); n > aggMusicItemBytes {
		t.Fatalf("aggMusicItem is %d bytes > aggMusicItemBytes %d", n, aggMusicItemBytes)
	}
	ms := make([]protocol.Music, protocol.MaxMusicListItems, 2*protocol.MaxMusicListItems)
	for i := range ms {
		ms[i] = protocol.Music{ID: fmt.Sprintf("%010d", i), Title: strings.Repeat("語", protocol.MaxTitleRunes),
			Artist: strings.Repeat("語", protocol.MaxArtistRunes), Description: strings.Repeat("😀", protocol.MaxDescRunes),
			CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	if n := musicBytes(ms); n > listFlightReserve {
		t.Fatalf("largest music list %d > listFlightReserve %d", n, listFlightReserve)
	}
	worst := nodeMusic{protocol.Music{ID: strings.Repeat("a", 10), Title: strings.Repeat("<", protocol.MaxTitleRunes),
		Artist: strings.Repeat("<", protocol.MaxArtistRunes), Description: strings.Repeat("<", protocol.MaxDescRunes),
		CreatedAt: time.Now().UTC().Format(time.RFC3339), DurationSeconds: 1e9, HasCover: true},
		strings.Repeat("a", 32), strings.Repeat("\u2028", protocol.MaxNameRunes)}
	if b, _ := json.Marshal(worst); len(b) > aggMusicItemMaxJSON {
		t.Fatalf("largest music item %d > aggMusicItemMaxJSON %d", len(b), aggMusicItemMaxJSON)
	}
}
