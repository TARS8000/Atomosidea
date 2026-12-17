package edge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

const (
	masterPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\n360p/playlist.m3u8\n"
	mediaPlaylist  = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:10.000000,\nsegment000.ts\n#EXT-X-ENDLIST\n"
)

func tsBytes(packets int) []byte {
	b := make([]byte, packets*188)
	for i := 0; i < len(b); i += 188 {
		b[i] = 0x47
		b[i+1] = byte(i)
	}
	return b
}

func pngBytes() []byte {
	return append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{1}, 2000)...)
}

// setupEvil は B と悪い相手 M（B が登録した相手のふり）を用意する。
func setupEvil(t *testing.T, threshold float64) (*testNode, *evilPeer) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: threshold})
	m := newEvilPeer(t, fn, nil)
	b.addPeer(peerRecord(m.id, "M"))
	return b, m
}

func TestFetchRejectsMaliciousResponses(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	vid := "abc0123456"
	base := "/internal/v1/fetch/" + mid + "/videos/" + vid

	cases := []struct {
		name    string
		path    string
		handler http.HandlerFunc
		status  int
		kind    monitor.Kind
	}{
		{"absolute url playlist", base + "/hls/playlist.m3u8", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://evil.example/x.m3u8\n")
		}, 502, monitor.KindInvalidResponse},
		{"traversal playlist", base + "/hls/360p/playlist.m3u8", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n../../secret.ts\n#EXT-X-ENDLIST\n")
		}, 502, monitor.KindInvalidResponse},
		{"non-TS segment", base + "/hls/360p/segment000.ts", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "<html><script>alert(1)</script></html>")
		}, 502, monitor.KindInvalidResponse},
		{"oversize json (content-length)", base, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(protocol.MaxJSONBytes+10))
			_, _ = w.Write(bytes.Repeat([]byte(" "), protocol.MaxJSONBytes+10))
		}, 502, monitor.KindOversizeResp},
		{"oversize json (chunked)", "/internal/v1/fetch/" + mid + "/videos", func(w http.ResponseWriter, r *http.Request) {
			for i := 0; i < 20; i++ {
				_, _ = w.Write(bytes.Repeat([]byte(" "), 64<<10))
				w.(http.Flusher).Flush()
			}
		}, 502, monitor.KindOversizeResp},
		{"html thumbnail", base + "/thumbnail", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "<!doctype html><svg onload=alert(1)>")
		}, 502, monitor.KindInvalidResponse},
		{"png magic followed by html (polyglot)", base + "/thumbnail", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(append(pngBytes()[:16:16], []byte("<html><script>alert(1)</script>")...))
		}, 502, monitor.KindInvalidResponse},
		{"redirect", base, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/aurora/v1/hello", http.StatusFound)
		}, 502, monitor.KindBadStatus},
		// 相手の鯖の不調（5xx）は正しい相手でも起こるので点数にしない
		{"server error is not scored", base, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "x", 500)
		}, 502, ""},
		{"video id mismatch", base, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"id":"zzz0123456","title":"t","created_at":"2026-01-01T00:00:00Z"}`)
		}, 502, monitor.KindInvalidResponse},
		{"bad json", base, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"id":"abc0123456","title":"t","created_at":"2026-01-01T00:00:00Z"} trailing`)
		}, 502, monitor.KindInvalidResponse},
		{"hello of another node", "/internal/v1/fetch/" + mid + "/hello", func(w http.ResponseWriter, r *http.Request) {
			other, _ := identity.Generate()
			fmt.Fprintf(w, `{"protocol":1,"node_id":%q,"name":"x","status":"ok"}`, other.NodeID)
		}, 502, monitor.KindInvalidResponse},
		{"peer 404 passes through", base, func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}, 404, ""},
		{"peer 429 passes through", base, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "slow down", 429)
		}, 429, ""},
		// 相手の鯖が混んでいる（相手の nginx の上限）のは不正ではない：503 busy のまま返し、点数にしない
		{"peer 503 passes through as busy", base + "/hls/360p/segment000.ts", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":"busy"}`)
		}, 503, ""},
		{"peer 503 on json passes through", base, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "overloaded", 503)
		}, 503, ""},
		{"peer 502 is not scored", base, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad gateway", 502)
		}, 502, ""},
		{"peer 401 is not scored", base, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "x", 401)
		}, 502, ""},
		{"peer 204 is scored", base, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(204)
		}, 502, monitor.KindBadStatus},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m.set(c.handler)
			before := len(b.fmon.kinds(mid))
			resp, body := b.call("GET", c.path, "", testKey)
			if resp.StatusCode != c.status {
				t.Fatalf("status %d want %d: %s", resp.StatusCode, c.status, body)
			}
			if resp.StatusCode >= 400 && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
				t.Fatalf("error not json: %q", resp.Header.Get("Content-Type"))
			}
			if c.status == 503 && !strings.Contains(string(body), `"busy"`) {
				t.Fatalf("503 must say busy: %s", body)
			}
			ks := b.fmon.kinds(mid)[before:]
			if c.kind == "" {
				if len(ks) != 0 {
					t.Fatalf("unexpected events %v", ks)
				}
				return
			}
			if len(ks) != 1 || ks[0] != c.kind {
				t.Fatalf("events %v want %s", ks, c.kind)
			}
		})
	}
	if m.hitCount("/aurora/v1/hello") != 1 {
		t.Fatalf("redirect was followed (hello hits %d)", m.hitCount("/aurora/v1/hello"))
	}
}

func TestFetchPassesValidContent(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	base := "/internal/v1/fetch/" + mid + "/videos/abc0123456"
	chk := b.n.chk

	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("X-Evil", "1")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/aurora/v1/videos/abc0123456/hls/playlist.m3u8":
			fmt.Fprint(w, strings.ReplaceAll(masterPlaylist, "\n", "\r\n"))
		case "/aurora/v1/videos/abc0123456/hls/360p/playlist.m3u8":
			fmt.Fprint(w, mediaPlaylist)
		case "/aurora/v1/videos/abc0123456/hls/360p/segment000.ts":
			_, _ = w.Write(tsBytes(1000)) // chunked、複数回に分かれる
		case "/aurora/v1/videos/abc0123456/thumbnail":
			_, _ = w.Write(pngBytes())
		case "/aurora/v1/videos":
			if r.URL.RawQuery != "q=%E3%81%82+b" {
				http.Error(w, "bad q "+r.URL.RawQuery, 400)
				return
			}
			fmt.Fprint(w, `{"videos":[{"id":"abc0123456","title":"<b>x</b>","description":"","created_at":"2026-01-02T03:04:05+09:00","has_thumbnail":true,"secret":"s"}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	check := func(path, wantCT string, want []byte) {
		t.Helper()
		resp, body := b.call("GET", path, "", testKey)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != wantCT {
			t.Fatalf("%s: content-type %q", path, ct)
		}
		if resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("X-Evil") != "" {
			t.Fatalf("%s: forwarded headers %v", path, resp.Header)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: no nosniff", path)
		}
		if want != nil && !bytes.Equal(body, want) {
			t.Fatalf("%s: body %q want %q", path, body, want)
		}
	}
	wantMaster, err := chk.ValidatePlaylist([]byte(masterPlaylist), chk.KindForPath("playlist.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	wantMedia, err := chk.ValidatePlaylist([]byte(mediaPlaylist), chk.KindForPath("360p/playlist.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	check(base+"/hls/playlist.m3u8", "application/vnd.apple.mpegurl", wantMaster)
	check(base+"/hls/360p/playlist.m3u8", "application/vnd.apple.mpegurl", wantMedia)
	check(base+"/hls/360p/segment000.ts", "video/mp2t", tsBytes(1000))
	check(base+"/thumbnail", "image/png", pngBytes())
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/videos?q=%E3%81%82%20b&x=1", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("videos: %d %s", resp.StatusCode, body)
	}
	var l protocol.VideoList
	if err := json.Unmarshal(body, &l); err != nil || len(l.Videos) != 1 || l.Videos[0].CreatedAt != "2026-01-01T18:04:05Z" {
		t.Fatalf("videos: %s", body)
	}
	if strings.Contains(string(body), "secret") || strings.Contains(string(body), "<b>") {
		t.Fatalf("not cleaned/escaped: %s", body)
	}
	if ks := b.fmon.kinds(mid); len(ks) != 0 {
		t.Fatalf("unexpected events %v", ks)
	}
}

func TestFetchSegmentLosesSyncMidStream(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		seg := tsBytes(2000)
		seg[188*1500] = 'X' // 先頭は正しく、途中で崩れる
		_, _ = w.Write(seg)
	})
	req, _ := http.NewRequest("GET", b.internal.URL+"/internal/v1/fetch/"+mid+"/videos/abc0123456/hls/360p/segment000.ts", nil)
	req.Header.Set("X-Aurora-Key", testKey)
	resp, err := b.internal.Client().Do(req)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("broken segment was delivered completely")
	}
	eventually(t, "invalid_response recorded", func() bool { return b.fmon.has(mid, monitor.KindInvalidResponse) })
}

// 先頭は正しい PNG で、後ろに HTML を隠したサムネイル（画像と HTML の両方として読める）は途中で切り、点数にする。
func TestFetchThumbnailPolyglotMidStream(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		body := append(pngBytes(), bytes.Repeat([]byte{7}, 200<<10)...)
		body = append(body, []byte("<!DOCTYPE html><HTML><script>alert(document.cookie)</script>")...)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	})
	req, _ := http.NewRequest("GET", b.internal.URL+"/internal/v1/fetch/"+mid+"/videos/abc0123456/thumbnail", nil)
	req.Header.Set("X-Aurora-Key", testKey)
	resp, err := b.internal.Client().Do(req)
	var got []byte
	if err == nil {
		got, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("polyglot thumbnail was delivered completely")
	}
	if bytes.Contains(got, []byte("<script>")) {
		t.Fatal("markup reached the caller")
	}
	eventually(t, "invalid_response recorded", func() bool { return b.fmon.has(mid, monitor.KindInvalidResponse) })
}

func TestFetchQuarantinesAtThreshold(t *testing.T) {
	b, m := setupEvil(t, 100)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>") })
	for i := 0; i < 4; i++ { // 25 点 × 4 = 100
		resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/videos/abc0123456/thumbnail", "", testKey)
		if resp.StatusCode != 502 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	p := b.peer(mid)
	if !p.Quarantined || !strings.HasPrefix(p.QuarantineReason, "点数 100") {
		t.Fatalf("M not quarantined: %+v", p)
	}
	eventually(t, "M removed from tunnel", func() bool { return !b.tun.hasPeer(m.id.TunnelIP) })
	resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/videos", "", testKey)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("quarantined fetch: %d", resp.StatusCode)
	}
	// 隔離された相手は心拍の reports に載る
	if r := b.n.ownReports(b.st.Snapshot()); len(r) != 1 || r[0].NodeID != protocol.ReportTag(mid, b.id.NodeID) {
		t.Fatalf("own reports %+v", r)
	}
	// 管理者が解くと点数も消え、トンネルに戻る
	resp, body := b.call("POST", "/internal/v1/peers/"+mid+"/release", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("release: %d %s", resp.StatusCode, body)
	}
	var ps PeerStatus
	_ = json.Unmarshal(body, &ps)
	if ps.Quarantined || ps.Score != 0 {
		t.Fatalf("after release %+v", ps)
	}
	if !b.tun.hasPeer(m.id.TunnelIP) {
		t.Fatal("M not back in tunnel")
	}
}

func TestFetchHelloIsolatingQuarantines(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"protocol":1,"node_id":%q,"name":"M","version":"v","sharing":true,"status":"isolating","time":1}`, mid)
	})
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/hello", "", testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("hello: %d %s", resp.StatusCode, body)
	}
	p := b.peer(mid)
	if !p.Quarantined || !strings.HasPrefix(p.QuarantineReason, reasonPeerIsolatingPrefix) {
		t.Fatalf("not quarantined: %+v", p)
	}
	if !b.fmon.has(mid, monitor.KindPeerIsolating) {
		t.Fatal("no peer_isolating event")
	}
}

func TestFetchServerKeyMismatch(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	x, _ := identity.Generate()
	m := newEvilPeer(t, fn, x) // M のアドレスで、X の証明書を出す
	b.addPeer(peerRecord(m.id, "M"))
	m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	resp, _ := b.call("GET", "/internal/v1/fetch/"+m.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !b.fmon.has(m.id.NodeID, monitor.KindIdentityMismatch) || !b.peer(m.id.NodeID).Quarantined {
		t.Fatalf("mismatch not handled: %v", b.fmon.kinds(m.id.NodeID))
	}
	if m.hitCount("/aurora/v1/videos") != 0 {
		t.Fatal("request was sent to a peer with the wrong key")
	}
}

func TestFetchCoreViolations(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", tripLimit: map[string]int{TripwireCoreViolation: 100}})
	known, _ := identity.Generate()
	b.addPeer(peerRecord(known, "K"))
	unknown, _ := identity.Generate()
	cv := b.trips[TripwireCoreViolation]

	type tc struct {
		path      string
		status    int
		violation bool
	}
	cases := []tc{
		{"/internal/v1/fetch/NOTANODE/hello", 400, true},
		{"/internal/v1/fetch/" + known.NodeID, 400, true},
		{"/internal/v1/fetch/" + known.NodeID + "/signals", 400, true},
		{"/internal/v1/fetch/" + known.NodeID + "/admin", 400, true},
		{"/internal/v1/fetch/" + known.NodeID + "/videos/abc0123456/hls/x.sh", 400, true},
		{"/internal/v1/nope", 404, true},
		{"/internal/v1/fetch/" + unknown.NodeID + "/hello", 404, false},
	}
	for _, c := range cases {
		before := cv.count()
		resp, body := b.call("GET", c.path, "", testKey)
		if resp.StatusCode != c.status {
			t.Fatalf("%s: %d %s", c.path, resp.StatusCode, body)
		}
		if got := cv.count() - before; (got == 1) != c.violation {
			t.Fatalf("%s: violation hits %d", c.path, got)
		}
	}
	// 生のパスの細工
	for _, line := range []string{
		"GET /internal/v1/fetch/" + known.NodeID + "/videos/../hello",
		"GET /internal/v1/fetch/" + known.NodeID + "/%68ello",
		"GET /internal/v1//status",
	} {
		before := cv.count()
		if st := b.rawInternal(line, testKey); st != 400 {
			t.Fatalf("%s: %d", line, st)
		}
		if cv.count() != before+1 {
			t.Fatalf("%s: no violation", line)
		}
	}
	// 無効・見ない相手は 403 だけ（トリップワイヤーにしない）
	b.updatePeer(known.NodeID, func(p *store.Peer) { p.AllowView = false })
	before := cv.count()
	resp, _ := b.call("GET", "/internal/v1/fetch/"+known.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 403 || cv.count() != before {
		t.Fatalf("allow_view off: %d", resp.StatusCode)
	}
	b.updatePeer(known.NodeID, func(p *store.Peer) { p.AllowView = true; p.Enabled = false })
	resp, _ = b.call("GET", "/internal/v1/fetch/"+known.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 403 || cv.count() != before {
		t.Fatalf("disabled: %d", resp.StatusCode)
	}
	// 方法違い
	resp, _ = b.call("POST", "/internal/v1/fetch/"+known.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 405 || cv.count() != before+1 {
		t.Fatalf("POST fetch: %d", resp.StatusCode)
	}
}

func TestCoreViolationTripwireIsolates(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	for i := 0; i < 3; i++ {
		resp, _ := b.call("GET", "/internal/v1/fetch/bad/hello", "", testKey)
		if resp.StatusCode != 400 {
			t.Fatal(resp.StatusCode)
		}
	}
	eventually(t, "isolated by core_violation", func() bool { return b.st.Snapshot().Isolation.Isolated })
	iso := b.st.Snapshot().Isolation
	if iso.Source != "tripwire:core_violation" {
		t.Fatalf("source %q", iso.Source)
	}
	resp, body := b.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 503 || !strings.Contains(string(body), `"isolated"`) {
		t.Fatalf("fetch while isolated: %d %s", resp.StatusCode, body)
	}
}
