package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

const (
	musicID     = "0a1b2c3d4e"
	musicMaster = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\n64k/playlist.m3u8\n"
	musicMedia  = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.000000,\nsegment000.ts\n#EXT-X-ENDLIST\n"
)

func musicJSON(id string) string {
	return `{"id":"` + id + `","title":"曲","artist":"歌手","description":"説明","created_at":"2026-01-01T00:00:00Z","duration_seconds":61.5,"has_cover":true}`
}

// 見せる側（4.16.1・4.16.3）：音楽は動画の「見せる」（share_enabled・allow_share）に従い、hello・心拍の music で相手ごとに知らせる。
// 見せていなければ 403 not shared（点数なし・core に届かない）。見せていれば一覧・詳細・ジャケット・HLS を core の export から取り次ぐ。
func TestMusicShareCondition(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	link(a, b)
	link(c, b)
	cert := certOf(t, a.id)
	ts := make([]byte, 188*4)
	for i := 0; i < len(ts); i += 188 {
		ts[i] = 0x47
	}
	coreBody := map[string]string{
		"/export/v1/music":                                       `{"music":[` + strings.Replace(musicJSON(musicID), `{`, `{"uploader_id":"secret-user",`, 1) + `]}`,
		"/export/v1/music/" + musicID:                            musicJSON(musicID),
		"/export/v1/music/" + musicID + "/hls/playlist.m3u8":     musicMaster,
		"/export/v1/music/" + musicID + "/hls/64k/playlist.m3u8": musicMedia,
		"/export/v1/music/" + musicID + "/hls/64k/segment000.ts": string(ts),
		"/export/v1/music/" + musicID + "/cover":                 "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01",
	}
	var coreMu sync.Mutex
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		coreMu.Lock()
		body, ok := coreBody[r.URL.Path]
		coreMu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	})
	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, body, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}
	hello := func() protocol.Hello {
		t.Helper()
		_, body := get("/aurora/v1/hello")
		var h protocol.Hello
		if err := json.Unmarshal(body, &h); err != nil {
			t.Fatalf("hello: %s", body)
		}
		return h
	}
	paths := []string{"/aurora/v1/music", "/aurora/v1/music?q=x", "/aurora/v1/music/" + musicID, "/aurora/v1/music/" + musicID + "/cover",
		"/aurora/v1/music/" + musicID + "/hls/playlist.m3u8", "/aurora/v1/music/" + musicID + "/hls/64k/segment000.ts"}
	// 既定（動画を見せている）なら見せる
	if h := hello(); !h.Music || !h.Sharing {
		t.Fatalf("hello: %+v", h)
	}
	for _, p := range paths {
		if resp, body := get(p); resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", p, resp.StatusCode, body)
		}
	}
	resp, body := get("/aurora/v1/music?q=%E6%9B%B2")
	if !strings.Contains(string(body), musicID) || strings.Contains(string(body), "secret-user") ||
		resp.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("list: %s", body)
	}
	if last := b.core.last(); last == nil || last.URL.Path != "/export/v1/music" || last.URL.Query().Get("q") != "曲" {
		t.Fatalf("core not asked with q: %v", last)
	}
	if resp, _ := get("/aurora/v1/music/" + musicID + "/hls/playlist.m3u8"); resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("master cache-control %q", resp.Header.Get("Cache-Control"))
	}
	if resp, _ := get("/aurora/v1/music/" + musicID + "/hls/64k/playlist.m3u8"); resp.StatusCode != 200 ||
		resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("media playlist: %d", resp.StatusCode)
	}
	if resp, _ := get("/aurora/v1/music/" + musicID + "/cover"); resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("cover: %v", resp.Header)
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("valid requests scored %v", ks)
	}
	// 相手ごとの「見せる」を切ると 403（点数なし・core に届かない）
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowShare = false })
	before := b.core.count()
	for _, p := range paths {
		if resp, body := get(p); resp.StatusCode != 403 || !strings.Contains(string(body), "not shared") {
			t.Fatalf("share off %s: %d %s", p, resp.StatusCode, body)
		}
	}
	if b.core.count() != before {
		t.Fatal("request reached core")
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("not shared scored %v", ks)
	}
	if hello().Music {
		t.Fatal("hello music should follow allow_share")
	}
	// 心拍も相手ごと
	b.n.sendHeartbeats(t.Context())
	if a.n.musicViewable(a.st.Snapshot(), a.peer(b.id.NodeID)) || !c.n.musicViewable(c.st.Snapshot(), c.peer(b.id.NodeID)) {
		t.Fatal("heartbeat music should be per peer")
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowShare = true })
	b.n.sendHeartbeats(t.Context())
	if !a.n.musicViewable(a.st.Snapshot(), a.peer(b.id.NodeID)) {
		t.Fatal("heartbeat music should come back")
	}
	// 全体の「見せる」を切っても同じ
	if err := b.st.Update(func(s *store.State) error { s.Settings.ShareEnabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if resp, _ := get("/aurora/v1/music"); resp.StatusCode != 403 {
		t.Fatalf("global share off: %d", resp.StatusCode)
	}
	if err := b.st.Update(func(s *store.State) error { s.Settings.ShareEnabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	// core の応答が決まりに合わなければ 404（相手の点数にしない）
	for name, h := range map[string]string{
		"/aurora/v1/music":                                   `{"music":[` + musicJSON("BAD") + `]}`,
		"/aurora/v1/music/" + musicID:                        musicJSON("ffffffffff"),
		"/aurora/v1/music/" + musicID + "/hls/playlist.m3u8": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/playlist.m3u8\n",
	} {
		coreMu.Lock()
		coreBody["/export/v1/"+strings.TrimPrefix(name, "/aurora/v1/")] = h
		coreMu.Unlock()
		if resp, body := get(name); resp.StatusCode != 404 {
			t.Fatalf("bad core %s: %d %s", name, resp.StatusCode, body)
		}
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("core errors scored the peer: %v", ks)
	}
	// 形の違う音楽のパスは今までどおり点数
	for _, p := range []string{"/aurora/v1/music/" + musicID + "/hls/360p/playlist.m3u8", "/aurora/v1/music/" + musicID + "/thumbnail"} {
		if resp, _ := get(p); resp.StatusCode != 404 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindUnknownPath) {
		t.Fatal("bad music path should be unknown_path")
	}
}

// 取り込む側（4.16.1・4.16.3）：相手が hello・心拍で music を知らせてこなければ（音楽を知らない古い版の相手を含む）
// 403 music not shared で相手に送らない（古い相手に送ると unknown_path の点数にされる）。「見る」を切っても 403。
func TestMusicNotSentWithoutRemoteMusic(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	helloMusic := false
	var mu sync.Mutex
	m.set(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hm := helloMusic
		mu.Unlock()
		switch {
		case r.URL.Path == "/aurora/v1/hello":
			extra := ""
			if hm {
				extra = `,"music":true`
			}
			fmt.Fprintf(w, `{"protocol":1,"node_id":%q,"name":"M","version":"1","sharing":true,"status":"ok","time":1%s}`, mid, extra)
		case r.URL.Path == "/aurora/v1/music":
			fmt.Fprint(w, `{"music":[`+musicJSON(musicID)+`]}`)
		case r.URL.Path == "/aurora/v1/music/"+musicID:
			fmt.Fprint(w, musicJSON(musicID))
		case strings.HasSuffix(r.URL.Path, "/hls/playlist.m3u8"):
			fmt.Fprint(w, musicMaster)
		default:
			http.NotFound(w, r)
		}
	})
	paths := []string{"music", "music/" + musicID, "music/" + musicID + "/hls/playlist.m3u8"}
	check403 := func(what string) {
		t.Helper()
		for _, p := range paths {
			resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/"+p, "", testKey)
			if resp.StatusCode != 403 {
				t.Fatalf("%s %s: %d %s", what, p, resp.StatusCode, body)
			}
			if m.hitCount("/aurora/v1/"+p) != 0 {
				t.Fatalf("%s: request sent to the peer", what)
			}
		}
	}
	// 古い版の相手（hello に music が無い）
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/hello", "", testKey); resp.StatusCode != 200 {
		t.Fatal("hello")
	}
	check403("old peer")
	// 動画は今までどおり取りに行ける
	if b.n.musicViewable(b.st.Snapshot(), b.peer(mid)) {
		t.Fatal("old peer should not be music-viewable")
	}
	// 新しい版の相手（hello で music:true）
	mu.Lock()
	helloMusic = true
	mu.Unlock()
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/hello", "", testKey); resp.StatusCode != 200 {
		t.Fatal("hello")
	}
	for _, p := range paths {
		if resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/"+p, "", testKey); resp.StatusCode != 200 {
			t.Fatalf("after hello %s: %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/music?q=abc", "", testKey); resp.StatusCode != 200 {
		t.Fatal("music with q")
	}
	if ks := b.fmon.kinds(mid); len(ks) != 0 {
		t.Fatalf("valid responses scored: %v", ks)
	}
	// 状態に出る
	_, sbody := b.call("GET", "/internal/v1/status", "", testKey)
	if !strings.Contains(string(sbody), `"remote_music":true`) {
		t.Fatalf("status: %s", sbody)
	}
	// 「見る」を切ると送らない
	b.updatePeer(mid, func(p *store.Peer) { p.AllowView = false })
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/music", "", testKey)
	if resp.StatusCode != 403 {
		t.Fatalf("view off: %d %s", resp.StatusCode, body)
	}
	b.updatePeer(mid, func(p *store.Peer) { p.AllowView = true })
	// 心拍に music が無ければ false（古い版の相手・見せるのをやめた）
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Teams: true})
	if b.n.musicViewable(b.st.Snapshot(), b.peer(mid)) {
		t.Fatal("heartbeat without music should clear remote_music")
	}
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Music: true})
	if !b.n.musicViewable(b.st.Snapshot(), b.peer(mid)) {
		t.Fatal("heartbeat music not recorded")
	}
	// 隔離すると false
	b.n.quarantine(mid, "test", "test", false)
	b.n.mu.Lock()
	rm := b.n.rtLocked(mid).remoteMusic
	b.n.mu.Unlock()
	if rm {
		t.Fatal("quarantine should clear remote_music")
	}
}

// 取り込む側の中身の検査：決まりに合わない応答は 502 と invalid_response などの点数。
func TestMusicFetchRejectsBadResponses(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Music: true})
	base := "/internal/v1/fetch/" + mid + "/music"
	cases := []struct {
		name, path, body string
		kind             monitor.Kind
	}{
		{"list not json", "", `{"music":[`, monitor.KindInvalidResponse},
		{"list bad id", "", `{"music":[` + musicJSON("BAD") + `]}`, monitor.KindInvalidResponse},
		{"list duplicate", "", `{"music":[` + musicJSON(musicID) + `,` + musicJSON(musicID) + `]}`, monitor.KindInvalidResponse},
		{"list number items", "", `{"music":[0,0]}`, monitor.KindInvalidResponse},
		{"detail other id", "/" + musicID, musicJSON("ffffffffff"), monitor.KindInvalidResponse},
		{"video variant in music master", "/" + musicID + "/hls/playlist.m3u8", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/playlist.m3u8\n", monitor.KindInvalidResponse},
		{"absolute url", "/" + musicID + "/hls/playlist.m3u8", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://evil/64k/playlist.m3u8\n", monitor.KindInvalidResponse},
		{"non-TS segment", "/" + musicID + "/hls/64k/segment000.ts", "<html>" + strings.Repeat("x", 600), monitor.KindInvalidResponse},
		{"svg cover", "/" + musicID + "/cover", `<svg xmlns="http://www.w3.org/2000/svg"/>`, monitor.KindInvalidResponse},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, c.body) })
			before := len(b.fmon.kinds(mid))
			resp, body := b.call("GET", base+c.path, "", testKey)
			if resp.StatusCode != 502 {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			ks := b.fmon.kinds(mid)[before:]
			if len(ks) != 1 || ks[0] != c.kind {
				t.Fatalf("events %v want %s", ks, c.kind)
			}
		})
	}
	// 整えて渡す：未来の日時は一覧から落とし、知らない項目は落とす、長さの NaN 相当（範囲の外）は 0
	m.set(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"music":[`+strings.Replace(musicJSON(musicID), `61.5`, `1e300`, 1)+`,`+
			strings.Replace(musicJSON("ffffffffff"), "2026-01-01", "2999-01-01", 1)+`],"x":1}`)
	})
	resp, body := b.call("GET", base, "", testKey)
	var l protocol.MusicList
	if resp.StatusCode != 200 || json.Unmarshal(body, &l) != nil || len(l.Music) != 1 || l.Music[0].DurationSeconds != 0 {
		t.Fatalf("clean: %d %s", resp.StatusCode, body)
	}
	// 形の違う音楽のパスは core_violation（相手に送らない）
	for _, p := range []string{"/" + musicID + "/hls/360p/segment000.ts", "/ABCDEFGHIJ", "/" + musicID + "/files/x"} {
		if resp, _ := b.call("GET", base+p, "", testKey); resp.StatusCode != 400 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
}

// count は core に届いた依頼の数。
func (c *fakeCore) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}
