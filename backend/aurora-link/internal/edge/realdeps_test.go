package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aurora-link/internal/monitor"
	"aurora-link/internal/store"
)

// requireReal は store・monitor・invite・hls の実物が使えるか確かめ、使えなければ飛ばす
// （ほかの部品がまだ TODO のときでも、この試験以外は偽物で動く）。
func requireReal(t *testing.T) {
	t.Helper()
	ok := func(f func()) (ok bool) {
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		f()
		return true
	}
	if !ok(func() { _ = store.DefaultState("x") }) || !ok(func() { _ = monitor.New(monitor.Options{}) }) ||
		!inviteUsable() || !hlsUsable() {
		t.Skip("store / monitor / invite / hls のどれかが未実装")
	}
}

// TestWithRealDependencies は実物の store・monitor・invite・hls（トンネルだけ偽物）で、
// 招待の交換 → 取り次ぎ → 細工した応答で隔離（state.json に残る）→ 孤立と解除 を通す。
func TestWithRealDependencies(t *testing.T) {
	requireReal(t)
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", realStore: true, realMon: true})
	b := newTestNode(t, fn, nodeOpt{name: "B", realStore: true, realMon: true})

	invOf := func(n *testNode) string {
		resp, body := n.call("POST", "/internal/v1/invite", `{"ttl_hours":24}`, testKey)
		if resp.StatusCode != 200 {
			t.Fatalf("invite: %d %s", resp.StatusCode, body)
		}
		var v struct{ Code string }
		_ = json.Unmarshal(body, &v)
		return v.Code
	}
	if resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+invOf(a)+`"}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("B adds A: %d %s", resp.StatusCode, body)
	}
	if resp, body := a.call("POST", "/internal/v1/peers", `{"invite":"`+invOf(b)+`"}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("A adds B: %d %s", resp.StatusCode, body)
	}

	// 正しい中身はそのまま届く
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/export/v1/videos":
			fmt.Fprint(w, `{"videos":[{"id":"abc0123456","title":"hello","description":"","created_at":"2026-01-02T03:04:05Z","has_thumbnail":false}]}`)
		case "/export/v1/videos/abc0123456/hls/playlist.m3u8":
			fmt.Fprint(w, masterPlaylist)
		case "/export/v1/videos/abc0123456/hls/360p/playlist.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nhttps://evil.example/a.ts\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	})
	resp, body := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"abc0123456"`) {
		t.Fatalf("videos: %d %s", resp.StatusCode, body)
	}
	resp, _ = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos/abc0123456/hls/playlist.m3u8", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("playlist: %d", resp.StatusCode)
	}
	// B の core が細工した再生リストを返す → B の edge が止めて「ない」（404）にする（相手 A の点数にはしない）
	resp, _ = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos/abc0123456/hls/360p/playlist.m3u8", "", testKey)
	if resp.StatusCode != 404 {
		t.Fatalf("bad core playlist: %d", resp.StatusCode)
	}
	if b.mon.Score(a.id.NodeID) != 0 {
		t.Fatal("A scored for B's core error")
	}

	// A に B のふりをして決まりにないパスを送り続けさせる → B が A を隔離し、state.json に残る
	cert := certOf(t, a.id)
	for i := 0; i < 2; i++ {
		_, _, _ = peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/videos/..%2f..%2fetc HTTP/1.1\r\nHost: x\r\n\r\n")
	}
	p, _ := b.st.Peer(a.id.NodeID)
	if !p.Quarantined {
		t.Fatalf("A not quarantined (score %.0f)", b.mon.Score(a.id.NodeID))
	}
	raw, err := os.ReadFile(filepath.Join(b.dir, store.FileName))
	if err != nil || !strings.Contains(string(raw), `"quarantined": true`) && !strings.Contains(string(raw), `"quarantined":true`) {
		t.Fatalf("quarantine not persisted: %s", raw)
	}
	eventually(t, "A removed from B's tunnel", func() bool { return !b.tun.hasPeer(a.id.TunnelIP) })
	ev := b.mon.Events(10)
	found := false
	for _, e := range ev {
		if e.Kind == monitor.KindTraversal && e.NodeID == a.id.NodeID {
			found = true
		}
	}
	if !found {
		t.Fatalf("events %+v", ev)
	}

	// A が孤立する → B に知らせる（B はすでに A を隔離しているので届かない）
	resp, _ = a.call("POST", "/internal/v1/isolate", `{"reason":"test"}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	code, err := readReleaseCode(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Open(a.dir, "A")
	if err != nil || !reloaded.Snapshot().Isolation.Isolated || reloaded.Snapshot().Isolation.ReleaseCodeHash != hashReleaseCode(code) {
		t.Fatalf("isolation not persisted: %v", err)
	}
	resp, body = a.call("POST", "/internal/v1/release-isolation", `{"code":"`+code+`"}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("release: %d %s", resp.StatusCode, body)
	}
	if a.st.Snapshot().Isolation.Isolated || !a.tun.IsUp() {
		t.Fatal("not released")
	}
}
