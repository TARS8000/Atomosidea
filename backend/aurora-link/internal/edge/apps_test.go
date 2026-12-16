package edge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

const appID = "abc0123456"

func (tn *testNode) setApps(view, share bool) {
	tn.t.Helper()
	if err := tn.st.Update(func(s *store.State) error {
		s.Settings.AppsViewEnabled = view
		s.Settings.AppsShareEnabled = share
		return nil
	}); err != nil {
		tn.t.Fatal(err)
	}
}

// setupAppsEvil は B が悪い相手 M のアプリを見る状態（「見る」が全部 ON・M が見せていると知らせてきた）にする。
func setupAppsEvil(t *testing.T) (*testNode, *evilPeer) {
	b, m := setupEvil(t, 1e9)
	b.setApps(true, false)
	b.updatePeer(m.id.NodeID, func(p *store.Peer) { p.AllowAppsView = true })
	b.n.setRemoteApps(m.id.NodeID, true)
	return b, m
}

func gzBytes(n int) []byte {
	return append([]byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0, 0, 3}, bytes.Repeat([]byte{7}, n)...)
}

// 見せる条件（4.13.1）：満たさなければ 403 で点数にしない（core に届かない）。hello の apps は相手ごと。
func TestAppsShareCondition(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	link(a, b)
	link(c, b)
	cert := certOf(t, a.id)
	list := `{"apps":[{"id":"` + appID + `","kind":"game","title":"t","description":"","created_at":"2026-01-01T00:00:00Z","has_thumbnail":false,"entry":"index.html"}]}`
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, list)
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
	paths := []string{"/aurora/v1/games", "/aurora/v1/sites?q=x", "/aurora/v1/games/" + appID,
		"/aurora/v1/sites/" + appID + "/thumbnail", "/aurora/v1/games/" + appID + "/files/index.html"}
	check403 := func(what string) {
		t.Helper()
		for _, p := range paths {
			if resp, body := get(p); resp.StatusCode != 403 {
				t.Fatalf("%s %s: %d %s", what, p, resp.StatusCode, body)
			}
		}
		if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
			t.Fatalf("%s: scored %v", what, ks)
		}
		if b.core.last() != nil {
			t.Fatalf("%s: request reached core", what)
		}
	}
	// 既定は OFF
	check403("default")
	if hello().Apps {
		t.Fatal("hello apps should be false by default")
	}
	// 全体だけ ON（相手ごとは OFF）
	b.setApps(false, true)
	check403("share without peer flag")
	// 相手ごとだけ ON
	b.setApps(false, false)
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = true })
	check403("peer flag without share")
	// 動画の share_enabled・allow_share は関係しない（動画を見せずにアプリだけ見せられる）
	b.setApps(false, true)
	if err := b.st.Update(func(s *store.State) error { s.Settings.ShareEnabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if !hello().Apps {
		t.Fatal("hello apps should be true for A")
	}
	if resp, body := get("/aurora/v1/games"); resp.StatusCode != 200 || !strings.Contains(string(body), appID) {
		t.Fatalf("games: %d %s", resp.StatusCode, body)
	}
	if b.core.last() == nil || b.core.last().URL.Path != "/export/v1/games" {
		t.Fatal("core not asked")
	}
	if resp, _ := get("/aurora/v1/videos"); resp.StatusCode != 403 {
		t.Fatalf("videos should stay off: %d", resp.StatusCode)
	}
	// C には見せていない（相手ごと）
	_, cbody, err := peerRaw(t, fn, c.id.TunnelIP, certOf(t, c.id), b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n")
	if err != nil || strings.Contains(string(cbody), `"apps":true`) {
		t.Fatalf("hello for C: %v %s", err, cbody)
	}
	// 心拍も相手ごと
	b.n.sendHeartbeats(t.Context())
	if !a.n.remoteApps(b.id.NodeID) || c.n.remoteApps(b.id.NodeID) {
		t.Fatalf("heartbeat apps: A=%v C=%v", a.n.remoteApps(b.id.NodeID), c.n.remoteApps(b.id.NodeID))
	}
	// 見せるのをやめたら次の心拍で false
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = false })
	b.n.sendHeartbeats(t.Context())
	if a.n.remoteApps(b.id.NodeID) {
		t.Fatal("remote_apps should be false after share is turned off")
	}
	// 形の違うアプリのパスは今までどおり点数（見せていなくても）
	if resp, _ := get("/aurora/v1/games/" + appID + "/files/.env"); resp.StatusCode != 404 {
		t.Fatalf(".env: %d", resp.StatusCode)
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindUnknownPath) {
		t.Fatal(".env should be unknown_path")
	}
}

// remote_apps が false の相手にはアプリの依頼を送らない（古い版の相手に unknown_path の点数を付けさせない）。
// hello の apps で remote_apps が入れ替わる。隔離・無効で false に戻る。
func TestAppsNotSentWithoutRemoteApps(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/aurora/v1/hello" {
			fmt.Fprintf(w, `{"protocol":1,"node_id":%q,"name":"M","version":"1","sharing":false,"status":"ok","time":1,"apps":true}`, mid)
			return
		}
		fmt.Fprint(w, `{"apps":[]}`)
	})
	path := "/internal/v1/fetch/" + mid + "/games"
	// 「見る」が OFF
	if resp, _ := b.call("GET", path, "", testKey); resp.StatusCode != 403 {
		t.Fatalf("view off: %d", resp.StatusCode)
	}
	b.setApps(true, false)
	b.updatePeer(mid, func(p *store.Peer) { p.AllowAppsView = true })
	// 相手が見せていると知らせてきていない
	if resp, body := b.call("GET", path, "", testKey); resp.StatusCode != 403 || !strings.Contains(string(body), "apps not shared") {
		t.Fatalf("remote_apps false: %d %s", resp.StatusCode, body)
	}
	if m.hitCount("/aurora/v1/games") != 0 {
		t.Fatal("request sent to a peer that does not share apps")
	}
	// hello で知る
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/hello", "", testKey); resp.StatusCode != 200 {
		t.Fatal("hello")
	}
	if !b.n.remoteApps(mid) {
		t.Fatal("hello apps not recorded")
	}
	if resp, body := b.call("GET", path, "", testKey); resp.StatusCode != 200 {
		t.Fatalf("after hello: %d %s", resp.StatusCode, body)
	}
	// 状態に出る
	_, sbody := b.call("GET", "/internal/v1/status", "", testKey)
	var st struct {
		Settings map[string]any `json:"settings"`
		Peers    []map[string]any
	}
	if err := json.Unmarshal(sbody, &st); err != nil || st.Settings["apps_view_enabled"] != true || st.Settings["apps_share_enabled"] != false ||
		st.Peers[0]["allow_apps_view"] != true || st.Peers[0]["allow_apps_share"] != false || st.Peers[0]["remote_apps"] != true {
		t.Fatalf("status: %s", sbody)
	}
	// 心拍に apps が無ければ false（古い版の相手）
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok"})
	if b.n.remoteApps(mid) {
		t.Fatal("heartbeat without apps should clear remote_apps")
	}
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Apps: true})
	if !b.n.remoteApps(mid) {
		t.Fatal("heartbeat apps not recorded")
	}
	// 無効にすると false
	resp, body := b.call("PATCH", "/internal/v1/peers/"+mid, `{"enabled":false}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	if b.n.remoteApps(mid) {
		t.Fatal("disable should clear remote_apps")
	}
	// 隔離すると false
	b.updatePeer(mid, func(p *store.Peer) { p.Enabled = true })
	b.n.setRemoteApps(mid, true)
	b.n.quarantine(mid, "test", "test", false)
	if b.n.remoteApps(mid) {
		t.Fatal("quarantine should clear remote_apps")
	}
}

// 内部 API の相手の追加・変更・設定の新しい項目（省けば OFF）。
func TestAppsInternalAPIFields(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	if p := b.peer(mid); p.AllowAppsView || p.AllowAppsShare {
		t.Fatal("default should be off")
	}
	resp, body := b.call("PATCH", "/internal/v1/peers/"+mid, `{"allow_apps_view":true,"allow_apps_share":true}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	if p := b.peer(mid); !p.AllowAppsView || !p.AllowAppsShare || !p.AllowView {
		t.Fatalf("patch fields: %+v", p)
	}
	resp, body = b.call("PUT", "/internal/v1/settings", `{"apps_view_enabled":true,"apps_share_enabled":true}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("settings: %d %s", resp.StatusCode, body)
	}
	if s := b.st.Snapshot().Settings; !s.AppsViewEnabled || !s.AppsShareEnabled {
		t.Fatalf("settings: %+v", s)
	}
	resp, _ = b.call("PUT", "/internal/v1/settings", `{"apps_view_enabled":"yes"}`, testKey)
	if resp.StatusCode != 400 {
		t.Fatalf("bad type accepted: %d", resp.StatusCode)
	}
}

// 取り次ぎ（4.13.5）：1〜7 のそれぞれが決まった点数になり、相手のヘッダーは渡らない。
func TestAppFileRelayChecks(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	base := "/internal/v1/fetch/" + mid + "/games/" + appID + "/files/"
	png := pngBytes()
	poly := append(append(append([]byte{}, png...), bytes.Repeat([]byte{1}, 64<<10)...), []byte("<script>x</script>")...)
	cases := []struct {
		name, path string
		h          http.HandlerFunc
		status     int
		kind       monitor.Kind
	}{
		{"content-encoding", "y.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzBytes(10))
		}, 502, monitor.KindInvalidResponse},
		{"marker on a plain path", "a.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(protocol.HeaderAppEncoding, "gzip")
			_, _ = w.Write(gzBytes(10))
		}, 502, monitor.KindInvalidResponse},
		{"br marker", "x.js.br", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(protocol.HeaderAppEncoding, "br")
			_, _ = w.Write([]byte{1, 2, 3})
		}, 502, monitor.KindInvalidResponse},
		{"two markers", "g.wasm.gz", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add(protocol.HeaderAppEncoding, "gzip")
			w.Header().Add(protocol.HeaderAppEncoding, "gzip")
			_, _ = w.Write(gzBytes(10))
		}, 502, monitor.KindInvalidResponse},
		{"gzip marker without gzip", "bad.wasm.gz", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(protocol.HeaderAppEncoding, "gzip")
			_, _ = w.Write([]byte("\x00asm\x01\x00\x00\x00"))
		}, 502, monitor.KindInvalidResponse},
		{"content-length too large", "big.data", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(200<<20))
			w.WriteHeader(200)
			_, _ = w.Write([]byte{1})
		}, 502, monitor.KindOversizeResp},
		{"html named png", "evil.png", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "<!doctype html><script>alert(1)</script>")
		}, 502, monitor.KindInvalidResponse},
		{"wrong magic wasm", "w.wasm", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "<html>")
		}, 502, monitor.KindInvalidResponse},
		{"wrong magic woff2", "f.woff2", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "wOFF....")
		}, 502, monitor.KindInvalidResponse},
		{"polyglot png", "poly.png", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(poly)
		}, 200, monitor.KindInvalidResponse},
		{"redirect", "redir.js", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://evil.example/", http.StatusFound)
		}, 502, monitor.KindBadStatus},
		{"peer 404 passes", "missing.js", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}, 404, ""},
		{"peer 403 passes", "x.js", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", 403)
		}, 403, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m.set(c.h)
			before := len(b.fmon.kinds(mid))
			resp, body := b.call("GET", base+c.path, "", testKey)
			if resp.StatusCode != c.status {
				t.Fatalf("status %d want %d: %s", resp.StatusCode, c.status, body)
			}
			if c.status == 200 && len(body) == len(poly) {
				t.Fatal("polyglot fully delivered")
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
}

// 長さを言わずに 128 MiB を超えて流すと切って oversize_response。
func TestAppFileRelayChunkedOversize(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 130 MiB")
	}
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	chunk := bytes.Repeat([]byte{9}, 1<<20)
	m.set(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 130; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/big2.data", "", testKey)
	if resp.StatusCode != 200 || int64(len(body)) > protocol.MaxAppFileBytes {
		t.Fatalf("status %d len %d", resp.StatusCode, len(body))
	}
	if !b.fmon.has(mid, monitor.KindOversizeResp) {
		t.Fatalf("events %v", b.fmon.kinds(mid))
	}
}

// 正しいファイルは、こちらが決めた種類とヘッダーでだけ届く（Set-Cookie・CSP・ACAO・相手の Content-Type は渡さない）。
func TestAppFileRelayPassesValid(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	gz := gzBytes(5000)
	js := []byte("console.log('ok');")
	m.set(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Set-Cookie", "a=b")
		h.Set("Content-Security-Policy", "default-src *")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/aurora/v1/games/" + appID + "/files/Build/game.wasm.gz":
			h.Set(protocol.HeaderAppEncoding, "gzip")
			_, _ = w.Write(gz)
		case "/aurora/v1/games/" + appID + "/files/Build/plain.data.gz":
			_, _ = w.Write([]byte("not gzip"))
		case "/aurora/v1/games/" + appID + "/files/cookie.js":
			_, _ = w.Write(js)
		case "/aurora/v1/games/" + appID + "/files/TemplateData/logo.png":
			_, _ = w.Write(pngBytes())
		default:
			http.NotFound(w, r)
		}
	})
	check := func(path, ct, enc string, want []byte) {
		t.Helper()
		resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/"+path, "", testKey)
		if resp.StatusCode != 200 || !bytes.Equal(body, want) {
			t.Fatalf("%s: %d %q", path, resp.StatusCode, body)
		}
		if resp.Header.Get("Content-Type") != ct || resp.Header.Get(protocol.HeaderAppEncoding) != enc {
			t.Fatalf("%s: headers %v", path, resp.Header)
		}
		for _, k := range []string{"Set-Cookie", "Content-Security-Policy", "Access-Control-Allow-Origin", "Content-Encoding"} {
			if resp.Header.Get(k) != "" {
				t.Fatalf("%s: %s forwarded", path, k)
			}
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: no nosniff", path)
		}
	}
	check("Build/game.wasm.gz", "application/wasm", "gzip", gz)
	check("Build/plain.data.gz", "application/octet-stream", "", []byte("not gzip"))
	check("cookie.js", "text/javascript", "", js)
	check("TemplateData/logo.png", "image/png", "", pngBytes())
	if ks := b.fmon.kinds(mid); len(ks) != 0 {
		t.Fatalf("unexpected events %v", ks)
	}
}

// 一覧の検索語は相手に渡す（動画の一覧と同じ。?q= のほかのクエリは渡さない）。
func TestAppListForwardsQuery(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	var mu sync.Mutex
	got := map[string]string{}
	m.set(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = r.URL.RawQuery
		mu.Unlock()
		kind := "game"
		if r.URL.Path == "/aurora/v1/sites" {
			kind = "site"
		}
		fmt.Fprintf(w, `{"apps":[{"id":"%s","kind":"%s","title":"t","description":"","created_at":"2026-01-01T00:00:00Z","has_thumbnail":false,"entry":"index.html"}]}`, appID, kind)
	})
	for _, c := range []struct{ path, peerPath, want string }{
		{"/games?q=%E3%81%82%20b&x=1", "/aurora/v1/games", "q=%E3%81%82+b"},
		{"/sites?q=docs", "/aurora/v1/sites", "q=docs"},
	} {
		resp, body := b.call("GET", "/internal/v1/fetch/"+mid+c.path, "", testKey)
		if resp.StatusCode != 200 || !strings.Contains(string(body), appID) {
			t.Fatalf("%s: %d %s", c.path, resp.StatusCode, body)
		}
		mu.Lock()
		q := got[c.peerPath]
		mu.Unlock()
		if q != c.want {
			t.Fatalf("%s: peer got query %q, want %q", c.path, q, c.want)
		}
	}
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/games", "", testKey); resp.StatusCode != 200 {
		t.Fatal("games without q")
	}
	mu.Lock()
	defer mu.Unlock()
	if got["/aurora/v1/games"] != "" {
		t.Fatalf("query without q: %q", got["/aurora/v1/games"])
	}
}

// 予算（4.13.5）：新しいファイルが上限を超えたら 403 app too large と app_budget。同じパスは 1 回、404 は数えない。
func TestAppFileBudget(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	b.n.budget = apps.NewBudget(apps.BudgetOptions{MaxFiles: 3, MaxBytes: 1 << 20, Now: b.clock.Now})
	m.set(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing.js"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/big.data"):
			_, _ = w.Write(bytes.Repeat([]byte{1}, 2<<20)) // 長さを言わずに予算を超える
		default:
			fmt.Fprint(w, "x();")
		}
	})
	get := func(p string) int {
		t.Helper()
		resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/"+p, "", testKey)
		return resp.StatusCode
	}
	for _, p := range []string{"a.js", "b.js", "a.js", "a.js", "missing.js", "c.js"} {
		want := 200
		if p == "missing.js" {
			want = 404
		}
		if got := get(p); got != want {
			t.Fatalf("%s: %d", p, got)
		}
	}
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/d.js", "", testKey)
	if resp.StatusCode != 403 || !strings.Contains(string(body), "app too large") {
		t.Fatalf("4th file: %d %s", resp.StatusCode, body)
	}
	if !b.fmon.has(mid, monitor.KindAppBudget) {
		t.Fatalf("no app_budget event: %v", b.fmon.kinds(mid))
	}
	if m.hitCount("/aurora/v1/games/"+appID+"/files/d.js") != 1 {
		t.Fatal("d.js should have been asked once")
	}
	// 超えたあとの新しいファイルは相手に取りに行かない（d.js も e.js も 403、相手への依頼は増えない）
	for _, p := range []string{"d.js", "e.js"} {
		resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/"+p, "", testKey)
		if resp.StatusCode != 403 || !strings.Contains(string(body), "app too large") {
			t.Fatalf("%s after the budget: %d %s", p, resp.StatusCode, body)
		}
	}
	if m.hitCount("/aurora/v1/games/"+appID+"/files/d.js") != 1 || m.hitCount("/aurora/v1/games/"+appID+"/files/e.js") != 0 {
		t.Fatal("blocked app's new files must not be fetched from the peer")
	}
	// 覚えたファイルは読める
	if get("a.js") != 200 {
		t.Fatal("known file blocked")
	}
	// 別のアプリは別
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/sites/"+appID+"/files/a.js", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("other app: %d", resp.StatusCode)
	}
	// 流しながら超える
	b.n.budget = apps.NewBudget(apps.BudgetOptions{MaxBytes: 1 << 20, Now: b.clock.Now})
	before := b.fmon.count(mid, monitor.KindAppBudget)
	resp, body = b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/big.data", "", testKey)
	if resp.StatusCode != 200 || len(body) >= 2<<20 {
		t.Fatalf("streamed over budget: %d %d", resp.StatusCode, len(body))
	}
	if b.fmon.count(mid, monitor.KindAppBudget) != before+1 {
		t.Fatal("no app_budget while streaming")
	}
	// app_budget はほかの鯖に知らせない
	if reportableKinds[string(monitor.KindAppBudget)] {
		t.Fatal("app_budget must not be reported")
	}
}

// ファイルの取り次ぎは outApps（相手ごと 8）と outRL を少し待つ（すぐに 503 にしない）。
func TestAppFileWaitsForSlots(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "x();") })
	var rels []func()
	for range outAppsInflight {
		rel, ok := b.n.outApps.acquire(t.Context(), mid, 0)
		if !ok {
			t.Fatal("slot")
		}
		rels = append(rels, rel)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(300 * time.Millisecond)
		rels[0]()
	}()
	start := time.Now()
	resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/a.js", "", testKey)
	wg.Wait()
	if resp.StatusCode != 200 || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("outApps wait: %d %s after %v", resp.StatusCode, body, time.Since(start))
	}
	for _, r := range rels[1:] {
		r()
	}
	// 回数の枠を使い切っても、ファイルは少し待って通る（appRateReserve を超えて戻るまで）
	for b.n.outRL.Allow(mid) {
	}
	if resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/games/"+appID+"/files/b.js", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("outRL wait: %d %s", resp.StatusCode, body)
	}
}

// 受ける側：相手ごとのファイルの同時の数（appPool）を超えたら 503 busy（点数にしない）。
func TestAppPoolOnPeerServer(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	b.setApps(false, true)
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = true })
	b.core.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "x();") })
	var rels []func()
	for range peerAppConcurrency {
		rel, ok := b.n.appPool.acquire(t.Context(), a.id.NodeID, 0)
		if !ok {
			t.Fatal("slot")
		}
		rels = append(rels, rel)
	}
	raw := "GET /aurora/v1/games/" + appID + "/files/a.js HTTP/1.1\r\nHost: x\r\n\r\n"
	resp, _, err := peerRaw(t, fn, a.id.TunnelIP, certOf(t, a.id), b, raw)
	if err != nil || resp.StatusCode != 503 {
		t.Fatalf("busy: %v %v", resp, err)
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("scored %v", ks)
	}
	for _, r := range rels {
		r()
	}
	resp, body, err := peerRaw(t, fn, a.id.TunnelIP, certOf(t, a.id), b, raw)
	if err != nil || resp.StatusCode != 200 || string(body) != "x();" {
		t.Fatalf("after release: %v %s %v", resp, body, err)
	}
	if got := b.core.last().URL.Path; got != "/export/v1/games/"+appID+"/files/a.js" {
		t.Fatalf("core path %q", got)
	}
}

// ファイルを待つ依頼（outApps・回数の空き）は fetchPool・outInfl を持たず、回数は appRateReserve を残す：
// 同じ相手へのファイルの嵐のあいだも、一覧・詳細・サムネイル・動画は 503 busy にならない（4.13.5）。
func TestAppFileWaitersDoNotStarveOtherKinds(t *testing.T) {
	b, m := setupAppsEvil(t)
	mid := m.id.NodeID
	block := make(chan struct{})
	var atPeer atomic.Int32
	item := `{"id":"` + appID + `","kind":"game","title":"t","description":"","created_at":"2026-01-01T00:00:00Z","has_thumbnail":false,"entry":"index.html"}`
	list := `{"apps":[` + item + `]}`
	m.set(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/files/") {
			atPeer.Add(1)
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "x();")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/"+appID) {
			fmt.Fprint(w, item)
			return
		}
		fmt.Fprint(w, list)
	})
	client := b.internal.Client()
	get := func(path string) (int, error) {
		req, err := http.NewRequest("GET", b.internal.URL+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("X-Aurora-Key", testKey)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
	// 相手ごとの取り次ぎの枠（maxFetchPerPeer）より多くのファイルを一度に頼む
	const files = maxFetchPerPeer + 16
	var wg sync.WaitGroup
	codes := make(chan int, files)
	for i := range files {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, err := get(fmt.Sprintf("/internal/v1/fetch/%s/games/%s/files/f%d.js", mid, appID, i))
			if err != nil {
				code = -1
			}
			codes <- code
		}()
	}
	// 8 本が相手で止まり、残りが outApps を待つまで
	deadline := time.Now().Add(5 * time.Second)
	for atPeer.Load() < outAppsInflight && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if got := atPeer.Load(); got != outAppsInflight {
		t.Fatalf("files in flight at the peer: %d want %d", got, outAppsInflight)
	}
	// ファイルを待つ依頼があっても、一覧・詳細はすぐ通る（前は fetchPool が埋まって 503 busy）
	for i := range 20 {
		code, err := get("/internal/v1/fetch/" + mid + "/games")
		if err != nil || code != 200 {
			t.Fatalf("list %d during file storm: %d %v", i, code, err)
		}
	}
	// ファイルが回数を取れるところまで取っても、ほかの依頼の分（appRateReserve）は残る
	for b.n.outRL.AllowAbove(mid, appRateReserve) {
	}
	for i := range 20 {
		if code, err := get("/internal/v1/fetch/" + mid + "/games/" + appID); err != nil || code != 200 {
			t.Fatalf("detail %d with files draining the rate: %d %v", i, code, err)
		}
	}
	close(block)
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Fatalf("file status %d", c)
		}
	}
}
