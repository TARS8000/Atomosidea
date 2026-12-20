package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 公開するコンテンツのジャンル（4.17）：前の版の state.json（音楽・静的サイトの項目が無い）は動画・ゲームの値を引き継ぎ、
// 設定を保存したら値を書く（あとで動画・ゲームを変えても一緒に変わらない）。状態にはいつも 5 つとも載る。
func TestGenreSettingsSplit(t *testing.T) {
	b, _ := setupEvil(t, 1e9)
	if err := b.st.Update(func(s *store.State) error {
		s.Settings.ShareEnabled, s.Settings.AppsShareEnabled = true, true
		s.Settings.MusicShareEnabled, s.Settings.SitesShareEnabled = nil, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status := func() map[string]any {
		t.Helper()
		_, body := b.call("GET", "/internal/v1/status", "", testKey)
		var st struct {
			Settings map[string]any `json:"settings"`
		}
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatalf("status: %s", body)
		}
		return st.Settings
	}
	if s := status(); s["music_share_enabled"] != true || s["sites_share_enabled"] != true {
		t.Fatalf("inherited: %v", s)
	}
	// 動画・ゲームだけ切る：音楽・静的サイトは引き継いだ値（ON）のまま
	if resp, body := b.call("PUT", "/internal/v1/settings", `{"share_enabled":false,"apps_share_enabled":false}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("settings: %d %s", resp.StatusCode, body)
	}
	s := status()
	if s["share_enabled"] != false || s["apps_share_enabled"] != false || s["music_share_enabled"] != true || s["sites_share_enabled"] != true {
		t.Fatalf("after split: %v", s)
	}
	if st := b.st.Snapshot().Settings; st.MusicShareEnabled == nil || st.SitesShareEnabled == nil {
		t.Fatalf("not written: %+v", st)
	}
	// 音楽・静的サイトだけを変えられる
	if resp, body := b.call("PUT", "/internal/v1/settings", `{"music_share_enabled":false,"sites_share_enabled":false}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("settings: %d %s", resp.StatusCode, body)
	}
	if st := b.st.Snapshot().Settings; st.MusicShared() || st.SitesShared() {
		t.Fatalf("music/sites: %+v", st)
	}
	if resp, _ := b.call("PUT", "/internal/v1/settings", `{"music_share_enabled":"no"}`, testKey); resp.StatusCode != 400 {
		t.Fatalf("bad type accepted: %d", resp.StatusCode)
	}
}

// ジャンルごとに見せる：ゲームと静的サイト、動画と音楽は別々に切れる。切ったジャンルは 403（点数なし）、hello の
// apps はどちらかを見せていれば true、music は音楽のジャンルに従う。
func TestGenreSharePerKind(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/export/v1/games":
			fmt.Fprint(w, `{"apps":[]}`)
		case "/export/v1/sites":
			fmt.Fprint(w, `{"apps":[]}`)
		case "/export/v1/videos":
			fmt.Fprint(w, `{"videos":[]}`)
		case "/export/v1/music":
			fmt.Fprint(w, `{"music":[]}`)
		default:
			http.NotFound(w, r)
		}
	})
	get := func(path string) int {
		t.Helper()
		resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	hello := func() protocol.Hello {
		t.Helper()
		_, body, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		var h protocol.Hello
		if err := json.Unmarshal(body, &h); err != nil {
			t.Fatalf("hello: %s", body)
		}
		return h
	}
	set := func(video, music, games, sites bool) {
		t.Helper()
		if err := b.st.Update(func(s *store.State) error {
			s.Settings.ShareEnabled, s.Settings.AppsShareEnabled = video, games
			s.Settings.MusicShareEnabled, s.Settings.SitesShareEnabled = &music, &sites
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = true; p.AllowShare = true })

	set(true, false, true, false)
	if g, s, v, m := get("/aurora/v1/games"), get("/aurora/v1/sites"), get("/aurora/v1/videos"), get("/aurora/v1/music"); g != 200 || s != 403 || v != 200 || m != 403 {
		t.Fatalf("games/videos only: games=%d sites=%d videos=%d music=%d", g, s, v, m)
	}
	if h := hello(); !h.Apps || h.Music || !h.Sharing {
		t.Fatalf("hello games/videos only: %+v", h)
	}
	set(false, true, false, true)
	if g, s, v, m := get("/aurora/v1/games"), get("/aurora/v1/sites"), get("/aurora/v1/videos"), get("/aurora/v1/music"); g != 403 || s != 200 || v != 403 || m != 200 {
		t.Fatalf("sites/music only: games=%d sites=%d videos=%d music=%d", g, s, v, m)
	}
	if h := hello(); !h.Apps || !h.Music || h.Sharing {
		t.Fatalf("hello sites/music only: %+v", h)
	}
	set(true, true, false, false)
	if h := hello(); h.Apps {
		t.Fatalf("hello without games/sites: %+v", h)
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored %v", ks)
	}
}
