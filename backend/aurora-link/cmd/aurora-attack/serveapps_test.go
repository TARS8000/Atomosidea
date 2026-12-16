package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aurora-link/internal/apps"
	"aurora-link/internal/protocol"
)

func evilAppsServer(t *testing.T) *httptest.Server {
	t.Helper()
	es := &evilServer{selfID: strings.Repeat("a", 32), name: "evil", png: evilPNG(), apps: true, hits: map[string]int{}}
	srv := httptest.NewServer(es)
	t.Cleanup(srv.Close)
	return srv
}

func evilGet(t *testing.T, srv *httptest.Server, rest string) (*http.Response, []byte) {
	t.Helper()
	c := &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Get(srv.URL + protocol.PathPrefix + rest)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp, b
}

// 比べるための正しい中身は決まりに合い、細工したものはどれも決まりのどれかに外れる（e2e 15 の前提）。
func TestEvilAppsServe(t *testing.T) {
	srv := evilAppsServer(t)

	// 一覧：?q= なしは正しい（2099 年の項目は Clean で落ちる）、細工した ?q= は誤り
	resp, b := evilGet(t, srv, "games")
	l, err := protocol.DecodeAppList(b)
	if resp.StatusCode != 200 || err != nil || l.Clean(protocol.AppGame) != nil {
		t.Fatalf("honest list: %d %v", resp.StatusCode, err)
	}
	ids := map[string]bool{}
	for _, a := range l.Apps {
		ids[a.ID] = true
	}
	if !ids[evilAppOK] || !ids[evilAppBudget] || ids[evilAppFuture] {
		t.Fatalf("honest list ids %v", ids)
	}
	for _, q := range []string{"entrytrv", "entryabs", "entrydot", "entryjs", "dupid", "wrongkind", "over101"} {
		_, b := evilGet(t, srv, "games?q="+q)
		l, err := protocol.DecodeAppList(b)
		if err == nil {
			err = l.Clean(protocol.AppGame)
		}
		if err == nil {
			t.Fatalf("list %s accepted", q)
		}
	}
	if _, b := evilGet(t, srv, "games?q=bigjson"); len(b) <= 1<<20 {
		t.Fatalf("bigjson only %d bytes", len(b))
	}
	_, b = evilGet(t, srv, "sites")
	if l, err := protocol.DecodeAppList(b); err != nil || l.Clean(protocol.AppSite) != nil || len(l.Apps) != 1 {
		t.Fatalf("site list: %v", err)
	}

	// 詳細の細工
	for id, f := range evilAppDetailAttacks {
		resp, b := evilGet(t, srv, "games/"+id)
		if f == nil {
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("%s: %d", id, resp.StatusCode)
			}
			continue
		}
		var a protocol.App
		err := json.Unmarshal(b, &a)
		if err == nil && len(b) <= 1<<20 {
			err = a.Clean(protocol.AppGame)
			if err == nil && a.ID == id {
				t.Fatalf("%s detail accepted", id)
			}
		}
	}

	// ファイル：正しいものは先頭が合う、細工したものは決まりに外れる
	honest := map[string]bool{"index.html": true, "main.js": true, "Build/game.wasm.gz": true, "logo.png": true, "cookie.js": true}
	for _, p := range []string{"index.html", "main.js", "Build/game.wasm.gz", "logo.png", "cookie.js", "evil.png", "poly.png",
		"redir.js", "bad.wasm.gz", "x.js.br", "y.js", "w.wasm", "f.woff2"} {
		ap, ok := protocol.ParseAppPath(p)
		if !ok {
			t.Fatalf("%s: not a valid path", p)
		}
		resp, b := evilGet(t, srv, "games/"+evilAppOK+"/files/"+p)
		gz := resp.Header.Get(protocol.HeaderAppEncoding) == protocol.AppEncodingGzip && ap.Encoded
		bad := resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "" ||
			(resp.Header.Get(protocol.HeaderAppEncoding) != "" && !gz) ||
			apps.CheckPrefix(ap, gz, b[:min(len(b), apps.PrefixLen)]) != nil ||
			(apps.ScanMarkup(ap, gz) && strings.Contains(string(b), "<script"))
		if bad == honest[p] {
			t.Fatalf("%s: bad=%v status=%d", p, bad, resp.StatusCode)
		}
	}
	// cookie.js は正しい JavaScript に悪いヘッダーを付ける
	resp, _ = evilGet(t, srv, "games/"+evilAppOK+"/files/cookie.js")
	if resp.Header.Get("Set-Cookie") == "" || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("cookie.js headers")
	}
	// 予算のゲームはどのパスにも 200
	if resp, _ := evilGet(t, srv, "games/"+evilAppBudget+"/files/f/1234.txt"); resp.StatusCode != 200 {
		t.Fatalf("budget: %d", resp.StatusCode)
	}
	// --apps なしではアプリの依頼に答えない
	es := &evilServer{selfID: strings.Repeat("a", 32), png: evilPNG(), hits: map[string]int{}}
	plain := httptest.NewServer(es)
	defer plain.Close()
	if resp, _ := evilGet(t, plain, "games"); resp.StatusCode != 404 {
		t.Fatalf("without --apps: %d", resp.StatusCode)
	}
}
