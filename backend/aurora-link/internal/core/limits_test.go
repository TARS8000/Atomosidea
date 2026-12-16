package core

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
	"time"

	"aurora-link/internal/protocol"
)

// ---- 管理者の確認：ごみのトークンを替えながら送っても /api/auth/me の数は増えない ----

// 覚えていないトークンの /api/auth/me は接続元ごとと core 全体で上限がある（core の nginx の枠を使い切らせない）。
// 上限が埋まっていても、管理者と確かめたことのあるトークンは確かめ直せる。
func TestAdminLookupFloodIsBounded(t *testing.T) {
	h := newHarness(t, adminEdge, fakeAuthSite)
	path := "/api/aurora/admin/status"
	if w := serve(h.pub, "GET", path, "", bearer("admintoken")); w.Code != 200 {
		t.Fatalf("admin: %d", w.Code)
	}
	h.clock.Advance(adminCacheTTL) // 30 秒の覚えは切れる（確かめ直しが要る）。回数の枠はこれで満タン
	before := h.site.count("/api/auth/me")
	limited := 0
	for i := 0; i < 300; i++ {
		w := serve(h.pub, "GET", path, "", bearer(fmt.Sprintf("junk%d", i)))
		switch w.Code {
		case 401:
		case 429:
			limited++
			if w.Header().Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
		default:
			t.Fatalf("junk %d: %d", i, w.Code)
		}
	}
	if got := h.site.count("/api/auth/me") - before; got > int(adminLookupIPBurst) {
		t.Fatalf("300 junk tokens caused %d /api/auth/me calls (limit %v)", got, adminLookupIPBurst)
	}
	if limited < 300-int(adminLookupIPBurst) {
		t.Fatalf("only %d limited", limited)
	}
	// 管理者は締め出されない（確かめ直しはする）
	before = h.site.count("/api/auth/me")
	if w := serve(h.pub, "GET", path, "", bearer("admintoken")); w.Code != 200 {
		t.Fatalf("known admin locked out by flood: %d %s", w.Code, w.Body)
	}
	if h.site.count("/api/auth/me") != before+1 {
		t.Fatal("known admin must still be re-verified")
	}
	// 同じ接続元からの知らないトークンは、管理者のものでも枠が戻るまで待つ
	if w := serve(h.pub, "GET", path, "", bearer("admintoken2")); w.Code != 429 {
		t.Fatalf("unknown token during flood: %d", w.Code)
	}
	h.clock.Advance(time.Second)
	if w := serve(h.pub, "GET", path, "", bearer("admintoken2")); w.Code != 200 {
		t.Fatalf("after refill: %d", w.Code)
	}
}

func TestTokenBucket(t *testing.T) {
	c := &fakeClock{t: time.Unix(1000, 0)}
	b := newTokenBucket(5, 3, c.Now)
	for i := 0; i < 3; i++ {
		if !b.allow() {
			t.Fatalf("burst %d", i)
		}
	}
	if b.allow() {
		t.Fatal("over burst")
	}
	c.Advance(200 * time.Millisecond)
	if !b.allow() || b.allow() {
		t.Fatal("refill 1 per 200ms")
	}
	c.Advance(time.Hour)
	n := 0
	for b.allow() {
		n++
	}
	if n != 3 {
		t.Fatalf("refill capped at burst: %d", n)
	}
}

// ---- サムネイルは丸ごと読まずに流す（5 MiB の画像を重ねて core を OOM で落とさせない） ----

// bigPNG は PNG の先頭と n バイトの埋め草。
func bigPNG(n int) []byte {
	return append(append([]byte{}, pngBytes...), bytes.Repeat([]byte{0}, n)...)
}

// 相手の edge が最後の部分を送り終える前に、core は利用者へ送り始める（バッファに溜めない）。
func TestThumbnailIsStreamed(t *testing.T) {
	release := make(chan struct{})
	body := bigPNG(protocol.MaxThumbnailBytes - len(pngBytes))
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.WriteHeader(200)
			half := len(body) / 2
			w.Write(body[:half])
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			w.Write(body[half:])
		}), nil)
	srv := httptest.NewServer(h.pub)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/aurora/peers/" + nodeA + "/videos/abc0000000/thumbnail")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// edge はまだ半分しか送っていない。それでもヘッダーと先頭が届く
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" ||
		resp.Header.Get("Content-Length") != fmt.Sprint(len(body)) || resp.Header.Get("Content-Security-Policy") != mediaCSP {
		t.Fatalf("headers: %d %v", resp.StatusCode, resp.Header)
	}
	first := make([]byte, 1<<20)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first MiB before edge finished: %v", err)
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(append(first, rest...), body) {
		t.Fatalf("body: %v %d", err, len(first)+len(rest))
	}
}

// 流すときも、種類の食い違い・上限超え・長さの食い違いは通さない（途中なら接続を切る）。
func TestThumbnailStreamChecks(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			switch rest {
			case "videos/abc0000001/thumbnail": // 言う種類と中身が違う
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(pngBytes)
			case "videos/abc0000002/thumbnail": // 長さを言わずに上限を超える
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(200)
				w.Write(bigPNG(protocol.MaxThumbnailBytes))
			case "videos/abc0000003/thumbnail": // 言った長さより短い
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Content-Length", "100000")
				w.WriteHeader(200)
				w.Write(bigPNG(1000))
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			case "videos/abc0000004/thumbnail": // 空
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(200)
			case "videos/abc0000005/thumbnail": // 言った長さが上限を超える
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Content-Length", fmt.Sprint(protocol.MaxThumbnailBytes+1))
				w.WriteHeader(200)
			case "videos/abc0000006/thumbnail": // PNG のマジックの後ろが HTML（edge が通したとしても）
				w.Header().Set("Content-Type", "image/png")
				w.Write([]byte("\x89PNG\r\n\x1a\n<html><script>alert(1)</script>"))
			case "videos/abc0000007/thumbnail": // 先頭は正しい PNG で、後ろに HTML を隠す
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(200)
				w.Write(bigPNG(100000))
				w.Write([]byte("<!DOCTYPE html><script>alert(1)</script>"))
			}
		}), nil)
	srv := httptest.NewServer(h.pub)
	defer srv.Close()
	base := srv.URL + "/api/aurora/peers/" + nodeA + "/videos/"
	for _, id := range []string{"abc0000001", "abc0000004", "abc0000005", "abc0000006"} {
		resp, err := http.Get(base + id + "/thumbnail")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 502 {
			t.Fatalf("%s: want 502 got %d", id, resp.StatusCode)
		}
	}
	for _, id := range []string{"abc0000002", "abc0000003", "abc0000007"} {
		resp, err := http.Get(base + id + "/thumbnail")
		if err != nil {
			continue // 先頭の前に切れた
		}
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: problems found only mid-stream must cut the connection, got %d", id, resp.StatusCode)
		}
		if err == nil {
			t.Fatalf("%s: truncated/oversized thumbnail delivered as complete", id)
		}
	}
}

// 相手向けのサムネイルも流す（この鯖の大きな画像を丸ごと読まない）。
func TestExportThumbnailIsStreamed(t *testing.T) {
	release := make(chan struct{})
	img := bigPNG(3 << 20)
	site := fakeVideoSite(tsBytes(4))
	h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/videos/thumbnails/pub0000001" {
			site(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(img)))
		w.WriteHeader(200)
		w.Write(img[:1<<20])
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		w.Write(img[1<<20:])
	})
	srv := httptest.NewServer(h.exp)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/export/v1/videos/pub0000001/thumbnail", nil)
	for k, v := range exportHdr() {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Content-Length") != fmt.Sprint(len(img)) {
		t.Fatalf("headers: %d %v", resp.StatusCode, resp.Header)
	}
	first := make([]byte, 512<<10)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first bytes before site finished: %v", err)
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(append(first, rest...), img) {
		t.Fatalf("body: %v", err)
	}
}

// ---- 丸ごと読む処理は同時に読む量に上限があり、空かなければ 503 busy ----
// 利用者向け（core が edge から読む）の枠は edge の応答のヘッダーが届いてから取る（相手の遅さで枠を埋めさせない）。
// 相手向け（core がこの鯖のサイトから読む）の枠は、サイトに問い合わせる前に取る。

func TestBufferedReadsAreBounded(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			if strings.HasSuffix(rest, ".m3u8") {
				io.WriteString(w, masterPlaylist)
				return
			}
			writeJ(w, 200, videoListJSON("abc", 2, time.Now(), time.Minute))
		}), fakeVideoSite(tsBytes(4)))
	h.s.bufWait = 20 * time.Millisecond
	// 公開の確かめを覚えさせておく（覚えていれば枠は要らない）
	if w := serve(h.exp, "GET", "/export/v1/videos/pub0000001/thumbnail", "", exportHdr()); w.Code != 200 {
		t.Fatalf("warm-up: %d", w.Code)
	}
	var held []func()
	for _, g := range []*byteGate{h.s.jsonBuf, h.s.plBuf} {
		rel, ok := g.acquire(t.Context(), g.size, 0)
		if !ok {
			t.Fatal("slot")
		}
		held = append(held, rel)
	}
	for i := 0; i < exportBufSlots; i++ {
		rel, ok := h.s.expBuf.acquire(t.Context(), 0)
		if !ok {
			t.Fatal("slot")
		}
		held = append(held, rel)
	}
	siteBefore := len(h.site.list())
	base := "/api/aurora/peers/" + nodeA + "/videos"
	for _, p := range []string{base, base + "/abc0000000", base + "/abc0000000/hls/playlist.m3u8"} {
		w := serve(h.pub, "GET", p, "", nil)
		if w.Code != 503 || !strings.Contains(w.Body.String(), `"busy"`) {
			t.Fatalf("%s: want 503 busy got %d %s", p, w.Code, w.Body)
		}
		if p == base+"/abc0000000/hls/playlist.m3u8" && w.Header().Get("Retry-After") == "" {
			t.Fatal("media busy without Retry-After")
		}
	}
	for _, p := range []string{"/export/v1/videos", "/export/v1/videos/pub0000001", "/export/v1/videos/pub0000001/hls/playlist.m3u8"} {
		w := serve(h.exp, "GET", p, "", exportHdr())
		if w.Code != 503 || !strings.Contains(w.Body.String(), `"busy"`) || w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: want 503 busy got %d %s %v", p, w.Code, w.Body, w.Header())
		}
	}
	if len(h.site.list()) != siteBefore {
		t.Fatal("nothing may be fetched from the site while the export buffers are full")
	}
	// サムネイルと TS は流すので、この枠に関係なく通る（公開の確かめを覚えていれば）
	if w := serve(h.exp, "GET", "/export/v1/videos/pub0000001/thumbnail", "", exportHdr()); w.Code != 200 {
		t.Fatalf("streamed thumbnail must not need a buffer slot: %d", w.Code)
	}
	for _, rel := range held {
		rel()
	}
	if w := serve(h.pub, "GET", base, "", nil); w.Code != 200 {
		t.Fatalf("after release: %d %s", w.Code, w.Body)
	}
	if w := serve(h.exp, "GET", "/export/v1/videos", "", exportHdr()); w.Code != 200 {
		t.Fatalf("export after release: %d %s", w.Code, w.Body)
	}
}

func TestMapEdgeErrorBusy(t *testing.T) {
	if code, msg := mapEdgeError(fmt.Errorf("x: %w", errBusy)); code != 503 || msg != "busy" {
		t.Fatalf("%d %s", code, msg)
	}
	if code, _ := mapEdgeError(errors.New("other")); code != 502 {
		t.Fatalf("other: %d", code)
	}
}

// nginx の auth_request：見てよい相手のときだけ 204。ほかは全部 403（キャッシュの中身も出させない）。
func TestMediaAuth(t *testing.T) {
	uri := func(node string) map[string]string {
		return map[string]string{"X-Original-URI": "/api/aurora/peers/" + node + "/videos/abc0000000/hls/360p/segment001.ts"}
	}
	peers := []tp{
		{nodeA, "ok", true, true, false, true},
		{nodeB, "quarantined", true, true, true, true},
		{nodeC, "view off", true, false, false, true},
		{nodeD, "disabled", false, true, false, true},
		{nodeE, "offline", true, true, false, false}, // 一時的につながらない相手は、キャッシュから見てよい
	}
	cases := []struct {
		name              string
		enabled, isolated bool
		hdr               map[string]string
		want              int
	}{
		{"viewable", true, false, uri(nodeA), 204},
		{"offline but allowed", true, false, uri(nodeE), 204},
		{"thumbnail", true, false, map[string]string{"X-Original-URI": "/api/aurora/peers/" + nodeA + "/videos/abc0000000/thumbnail"}, 204},
		{"quarantined", true, false, uri(nodeB), 403},
		{"allow_view off", true, false, uri(nodeC), 403},
		{"peer disabled", true, false, uri(nodeD), 403},
		{"unknown peer", true, false, uri(nodeF), 403},
		{"aurora disabled", false, false, uri(nodeA), 403},
		{"isolated", true, true, uri(nodeA), 403},
		{"no header", true, false, nil, 403},
		{"other uri", true, false, map[string]string{"X-Original-URI": "/api/aurora/peers/" + nodeA + "/videos"}, 403},
	}
	for _, c := range cases {
		h := newHarness(t, edgeMux(statusJSON(c.enabled, c.isolated, peers...), nil), nil)
		w := serve(h.pub, "GET", "/api/aurora/media-auth", "", c.hdr)
		if w.Code != c.want {
			t.Errorf("%s: want %d got %d", c.name, c.want, w.Code)
		}
	}
	// edge の状態が読めないときも 403（分からなければ出さない）
	h := newHarness(t, nil, nil)
	if w := serve(h.pub, "GET", "/api/aurora/media-auth", "", uri(nodeA)); w.Code != 403 {
		t.Fatalf("edge down: %d", w.Code)
	}
	// 2 つの X-Original-URI は受けない
	h = newHarness(t, edgeMux(statusJSON(true, false, peers...), nil), nil)
	req := httptest.NewRequest("GET", "/api/aurora/media-auth", nil)
	req.Header.Add("X-Original-URI", "/api/aurora/peers/"+nodeB+"/videos/abc0000000/thumbnail")
	req.Header.Add("X-Original-URI", "/api/aurora/peers/"+nodeA+"/videos/abc0000000/thumbnail")
	w := httptest.NewRecorder()
	h.pub.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("duplicate header: %d", w.Code)
	}
}

// ---- 1 つの接続元がごみのトークンを送り続けても、ほかの接続元の管理者は確かめられる ----

func fromIP(ip string, hdr map[string]string) map[string]string {
	out := map[string]string{"X-Real-IP": ip}
	for k, v := range hdr {
		out[k] = v
	}
	return out
}

func TestAdminLookupFloodFromOneIPDoesNotLockOutOthers(t *testing.T) {
	h := newHarness(t, adminEdge, fakeAuthSite)
	path := "/api/aurora/admin/status"
	before := h.site.count("/api/auth/me")
	for i := 0; i < 500; i++ {
		w := serve(h.pub, "GET", path, "", fromIP("203.0.113.66", bearer(fmt.Sprintf("junk%d", i))))
		if w.Code != 401 && w.Code != 429 {
			t.Fatalf("junk %d: %d", i, w.Code)
		}
	}
	if got := h.site.count("/api/auth/me") - before; got > int(adminLookupIPBurst) {
		t.Fatalf("one IP caused %d lookups (per-IP burst %v)", got, adminLookupIPBurst)
	}
	// 新しいトークンの管理者（一度も確かめていない。core の再起動のあとも同じ）は、別の接続元からなら通る
	if w := serve(h.pub, "GET", path, "", fromIP("198.51.100.7", bearer("admintoken2"))); w.Code != 200 {
		t.Fatalf("admin from another IP locked out by one IP's flood: %d %s", w.Code, w.Body)
	}
	// 孤立化（緊急の操作）も通る
	if w := serve(h.pub, "POST", "/api/aurora/admin/isolate", `{"reason":"x"}`, fromIP("198.51.100.8", bearer("admintoken"))); w.Code/100 != 2 {
		t.Fatalf("emergency isolate from another IP: %d %s", w.Code, w.Body)
	}
	// X-Real-IP を 2 つ付けても別の接続元にはならない（TCP の接続元で数える）。nginx は 1 つに上書きする
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Add("X-Real-IP", "192.0.2.200")
	req.Header.Add("X-Real-IP", "192.0.2.201")
	if k := clientKey(req); k != "conn:192.0.2.1" {
		t.Fatalf("duplicate X-Real-IP: %s", k)
	}
	// IPv6 は /64 ごと（同じ回線でアドレスを替えても枠は増えない）
	a := httptest.NewRequest("GET", path, nil)
	a.Header.Set("X-Real-IP", "2001:db8:1:2::1")
	b := httptest.NewRequest("GET", path, nil)
	b.Header.Set("X-Real-IP", "2001:db8:1:2:ffff::9")
	c := httptest.NewRequest("GET", path, nil)
	c.Header.Set("X-Real-IP", "::ffff:198.51.100.7")
	if clientKey(a) != clientKey(b) || clientKey(c) != "ip:198.51.100.7" {
		t.Fatalf("keys: %s %s %s", clientKey(a), clientKey(b), clientKey(c))
	}
}

// 多くの接続元から送られても、全体の回数の上限（core の nginx の枠を守る）は守る。覚える接続元の数も増えすぎない。
func TestAdminLookupGlobalBoundAndIPMapBounded(t *testing.T) {
	h := newHarness(t, adminEdge, fakeAuthSite)
	path := "/api/aurora/admin/status"
	before := h.site.count("/api/auth/me")
	for i := 0; i < 200; i++ {
		ip := fmt.Sprintf("10.0.%d.%d", i/250, i%250+1)
		for j := 0; j < 3; j++ {
			serve(h.pub, "GET", path, "", fromIP(ip, bearer(fmt.Sprintf("junk%d-%d", i, j))))
		}
	}
	if got := h.site.count("/api/auth/me") - before; got > int(adminLookupBurst) {
		t.Fatalf("many IPs caused %d lookups (global burst %v)", got, adminLookupBurst)
	}
	if adminLookupBurst < 3*adminLookupIPBurst || adminLookupRate < 3*adminLookupIPRate {
		t.Fatal("global budget must be comfortably larger than one IP's")
	}

	l := newIPLimiter(adminLookupIPRate, adminLookupIPBurst, 8, h.clock.Now)
	for i := 0; i < 100; i++ {
		l.allow(fmt.Sprint("k", i))
		if l.size() > 8 {
			t.Fatalf("map grew to %d", l.size())
		}
	}
	// 使い切った枠は、満タンに戻るまで（覚えている限り）戻らない
	for l.allow("hot") {
	}
	if l.allow("hot") {
		t.Fatal("drained bucket allowed")
	}
	h.clock.Advance(time.Duration(adminLookupIPBurst / adminLookupIPRate * float64(time.Second)))
	if !l.allow("hot") {
		t.Fatal("bucket did not refill")
	}
}

// ---- バイトで数える枠 ----

func TestByteGate(t *testing.T) {
	g := newByteGate(10)
	r1, ok := g.acquire(t.Context(), 6, 0)
	if !ok {
		t.Fatal("first")
	}
	if _, ok := g.acquire(t.Context(), 5, 0); ok {
		t.Fatal("over size without wait")
	}
	r2, ok := g.acquire(t.Context(), 4, 0)
	if !ok {
		t.Fatal("fits")
	}
	got := make(chan bool, 1)
	go func() {
		rel, ok := g.acquire(context.Background(), 100, time.Second) // 上限に丸める
		if ok {
			rel()
		}
		got <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	r1()
	r1() // 2 回呼んでも 1 回分
	r2()
	if !<-got {
		t.Fatal("waiter not granted after release")
	}
	if _, ok := g.acquire(t.Context(), 10, 0); !ok {
		t.Fatal("gate leaked")
	}
	g2 := newByteGate(10)
	hold, _ := g2.acquire(t.Context(), 10, 0)
	if _, ok := g2.acquire(t.Context(), 1, 20*time.Millisecond); ok {
		t.Fatal("timeout")
	}
	hold()
	if g2.used != 0 || len(g2.waiters) != 0 {
		t.Fatalf("state after timeout: used=%d waiters=%d", g2.used, len(g2.waiters))
	}
	if bufSize(-1, 100) != 100 || bufSize(7, 100) != 7 || bufSize(200, 100) != 100 {
		t.Fatal("bufSize")
	}
}

// ---- 止まった相手と集めた一覧が重なっても、ほかの相手の再生リスト・詳細は止まらない ----

func TestStalledPeerDoesNotBlockPlaylists(t *testing.T) {
	stall := make(chan struct{})
	var stallOnce sync.Once
	unstall := func() { stallOnce.Do(func() { close(stall) }) }
	detail := `{"id":"abc0000000","title":"t","description":"","created_at":"2026-12-01T00:00:00Z","has_thumbnail":false}`
	h := newHarness(t, edgeMux(statusJSON(true, false,
		tp{nodeA, "Stall", true, true, false, true},
		tp{nodeH, "Healthy", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			if node == nodeA {
				select { // ヘッダーを返さずに止まる
				case <-stall:
				case <-r.Context().Done():
				}
				w.WriteHeader(504)
				return
			}
			switch {
			case strings.HasSuffix(rest, ".m3u8"):
				io.WriteString(w, masterPlaylist)
			case rest == "videos":
				writeJ(w, 200, videoListJSON("hhh", 3, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Minute))
			default:
				writeJ(w, 200, detail)
			}
		}), nil)
	t.Cleanup(unstall) // edge の偽物を閉じる前に放す

	// 集めた一覧を、?q= を替えて（まとめられないように）同時に動ける数（aggregateSlots）だけ開く
	const lists = aggregateSlots
	var wg sync.WaitGroup
	for i := 0; i < lists; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			serve(h.pub, "GET", fmt.Sprintf("/api/aurora/videos?q=q%d", i), "", nil)
		}()
	}
	stalled := func() int {
		n := 0
		for _, c := range h.edge.list() {
			if strings.HasPrefix(c.Path, "/internal/v1/fetch/"+nodeA+"/") {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(5 * time.Second)
	for stalled() < lists {
		if time.Now().After(deadline) {
			t.Fatalf("only %d stalled fetches in flight", stalled())
		}
		time.Sleep(5 * time.Millisecond)
	}
	base := "/api/aurora/peers/" + nodeH + "/videos"
	for _, p := range []string{base + "/abc0000000/hls/playlist.m3u8", base + "/abc0000000", base} {
		start := time.Now()
		w := serve(h.pub, "GET", p, "", nil)
		if w.Code != 200 {
			t.Fatalf("%s while a peer stalls: %d %s", p, w.Code, w.Body)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%s waited %v behind the stalled peer", p, d)
		}
	}
	unstall()
	wg.Wait()
}
