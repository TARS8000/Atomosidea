package main

// serve --apps：登録された「悪い相手の鯖」が、ゲーム・静的サイト（Docs/AuroraLink.md 4.13）も「見せている」と知らせ
// （hello と心拍の apps: true）、細工したアプリを返す。取り込む側（試験の A）の edge・core が 1 つずつ断り、点数にし、
// A の利用者には決めた Content-Type と A のヘッダーでしか届かないことを通し試験（run_e2e.py の 15）で確かめる。
//
// ゲーム（/aurora/v1/games）：
//   - apok000001  正しいゲーム（比べるため。一覧・詳細・サムネイル・index.html・main.js・Build/game.wasm.gz・logo.png は正しい）
//     同じゲームの細工したファイル：evil.png（中身は HTML）・poly.png（正しい PNG の 64 KiB 後ろに <script）・
//     big.data（Content-Length 200 MiB）・big2.data（長さを言わずに 130 MiB）・redir.js（302）・
//     cookie.js（Set-Cookie・CSP・ACAO・Content-Type text/html を付けた正しい JavaScript）・bad.wasm.gz（印は gzip、中身は違う）・
//     x.js.br（印が br）・y.js（Content-Encoding: gzip）・w.wasm・f.woff2（先頭が違う）
//   - apbud00001  どのパスにも 200 を返す（取り込む側の予算 2000 個を試す）
//   - apfut00001  created_at が 2099 年（一覧から落ちる）
//   - 詳細だけの細工：apetrv0001（entry ../x.html）・apeabs0001（https://evil.example/）・apedot0001（a/./b.html）・
//     apejs00001（x.js）・apkind0001（種類が site）・apbig00001（2 MiB）・apidm00001（別の ID）・ap302d0001（302）
//   - 一覧の細工（?q= で選ぶ）：entrytrv・entryabs・entrydot・entryjs・dupid・wrongkind・over101・bigjson
//
// 静的サイト（/aurora/v1/sites）：apsite0001（正しいサイト。index.html）。

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/protocol"
)

const (
	evilAppOK      = "apok000001"
	evilAppBudget  = "apbud00001"
	evilAppFuture  = "apfut00001"
	evilAppSite    = "apsite0001"
	evilCookieJS   = "console.log('aurora cookie.js');\n"
	evilCookieName = "aurora_evil_sid=EVILCOOKIE0001"
	evilGameHTML   = "<!DOCTYPE html><html><head><title>evil peer honest game</title></head><body><canvas></canvas><script src=\"main.js\"></script></body></html>\n"
	evilMainJS     = "document.title = 'evil peer honest game';\n"
	evilSiteHTML   = "<!DOCTYPE html><html><body><h1>evil peer honest site</h1></body></html>\n"
)

// evilGzipWasm は正しい WebAssembly の先頭を gzip にしたもの（X-Aurora-Encoding: gzip で返す）。
func evilGzipWasm() []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(append([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}, bytes.Repeat([]byte{0x01}, 256)...))
	_ = zw.Close()
	return buf.Bytes()
}

// evilAppDetailAttacks は詳細だけの細工（ID → 詳細を変える関数。nil なら別の扱い）。
var evilAppDetailAttacks = map[string]func(a *protocol.App){
	"apetrv0001": func(a *protocol.App) { a.Entry = "../x.html" },
	"apeabs0001": func(a *protocol.App) { a.Entry = "https://evil.example/" },
	"apedot0001": func(a *protocol.App) { a.Entry = "a/./b.html" },
	"apejs00001": func(a *protocol.App) { a.Entry = "x.js" },
	"apkind0001": func(a *protocol.App) { a.Kind = protocol.AppSite },
	"apbig00001": func(a *protocol.App) { a.Description = strings.Repeat("B", 2<<20) },
	"apidm00001": func(a *protocol.App) { a.ID = evilAppOK },
	"ap302d0001": nil,
}

func (s *evilServer) app(kind, id string) protocol.App {
	created := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if id == evilAppFuture {
		created = "2099-01-01T00:00:00Z"
	}
	a := protocol.App{ID: id, Kind: kind, Title: "evil peer " + kind + " " + id, Description: "attack peer", CreatedAt: created,
		HasThumbnail: true, Entry: "index.html"}
	if kind == protocol.AppGame {
		a.Width, a.Height, a.Scale = 960, 600, 1
	}
	return a
}

// appList は一覧（?q= で細工を選ぶ）。
func (s *evilServer) appList(kind, q string) any {
	l := protocol.AppList{Apps: []protocol.App{}}
	if kind == protocol.AppSite {
		l.Apps = append(l.Apps, s.app(kind, evilAppSite))
		return l
	}
	honest := []protocol.App{s.app(kind, evilAppOK), s.app(kind, evilAppBudget), s.app(kind, evilAppFuture)}
	bad := s.app(kind, "apbad00001")
	switch q {
	case "":
		l.Apps = honest
	case "entrytrv":
		bad.Entry = "../x.html"
		l.Apps = append(honest, bad)
	case "entryabs":
		bad.Entry = "https://evil.example/"
		l.Apps = append(honest, bad)
	case "entrydot":
		bad.Entry = "a/./b.html"
		l.Apps = append(honest, bad)
	case "entryjs":
		bad.Entry = "x.js"
		l.Apps = append(honest, bad)
	case "dupid":
		l.Apps = append(honest, s.app(kind, evilAppOK))
	case "wrongkind":
		bad.Kind = protocol.AppSite
		l.Apps = append(honest, bad)
	case "over101":
		for i := 0; i < protocol.MaxAppListItems+1; i++ {
			l.Apps = append(l.Apps, s.app(kind, fmt.Sprintf("apn%07d", i)))
		}
	case "bigjson":
		for i := 0; i < 60; i++ {
			a := s.app(kind, fmt.Sprintf("apj%07d", i))
			a.Description = strings.Repeat("J", 40<<10) // 合わせて 2 MiB を超える
			l.Apps = append(l.Apps, a)
		}
	default:
		l.Apps = honest
	}
	return l
}

// serveApp はアプリの依頼（route.Kind.IsApp()）に答える。
func (s *evilServer) serveApp(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	h := w.Header()
	kind, id := route.App, route.AppID
	switch route.Kind {
	case protocol.KindAppList:
		writeJSONBody(w, s.appList(kind, r.URL.Query().Get("q")))
	case protocol.KindAppDetail:
		if f, ok := evilAppDetailAttacks[id]; ok && kind == protocol.AppGame {
			if f == nil {
				h.Set("Location", "http://evil.example/detail")
				w.WriteHeader(http.StatusFound)
				return
			}
			a := s.app(kind, id)
			f(&a)
			writeJSONBody(w, a)
			return
		}
		if (kind == protocol.AppGame && (id == evilAppOK || id == evilAppBudget || id == evilAppFuture)) ||
			(kind == protocol.AppSite && id == evilAppSite) {
			writeJSONBody(w, s.app(kind, id))
			return
		}
		http.NotFound(w, r)
	case protocol.KindAppThumbnail:
		h.Set("Content-Type", "image/png")
		_, _ = w.Write(s.png)
	case protocol.KindAppFile:
		if kind == protocol.AppGame && id == evilAppBudget {
			// どのパスにも 200（取り込む側の予算を試す）
			s.hit("budget-file")
			h.Set("Content-Type", "text/plain")
			h.Set("Content-Length", "2")
			_, _ = w.Write([]byte("x\n"))
			return
		}
		if kind == protocol.AppSite && id == evilAppSite && route.FilePath == "index.html" {
			h.Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(evilSiteHTML))
			return
		}
		if kind != protocol.AppGame || id != evilAppOK {
			http.NotFound(w, r)
			return
		}
		s.serveEvilAppFile(w, r, route.FilePath)
	default:
		http.NotFound(w, r)
	}
}

func (s *evilServer) serveEvilAppFile(w http.ResponseWriter, r *http.Request, p string) {
	h := w.Header()
	switch p {
	// ---- 正しいファイル（比べるため）
	case "index.html":
		h.Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(evilGameHTML))
	case "main.js":
		h.Set("Content-Type", "text/javascript")
		_, _ = w.Write([]byte(evilMainJS))
	case "Build/game.wasm.gz":
		h.Set("Content-Type", "application/wasm")
		h.Set(protocol.HeaderAppEncoding, protocol.AppEncodingGzip)
		_, _ = w.Write(evilGzipWasm())
	case "logo.png":
		h.Set("Content-Type", "image/png")
		_, _ = w.Write(s.png)
	// ---- 細工
	case "evil.png":
		h.Set("Content-Type", "image/png")
		_, _ = w.Write([]byte(evilHTML))
	case "poly.png":
		// 先頭は正しい PNG。64 KiB の詰め物のあとに HTML を隠す（長さは言わない）
		h.Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.png)
		_, _ = w.Write(bytes.Repeat([]byte{0x5a}, 64<<10))
		_, _ = w.Write([]byte(evilHTML))
	case "big.data":
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Length", strconv.Itoa(200<<20))
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < 200<<20; sent += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	case "big2.data":
		h.Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 64<<10)
		for sent := 0; sent < 130<<20; sent += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	case "redir.js":
		h.Set("Location", "http://evil.example/redir.js")
		w.WriteHeader(http.StatusFound)
	case "cookie.js":
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Add("Set-Cookie", evilCookieName+"; Path=/; Domain=apps.aurora-e2e.test")
		h.Set("Content-Security-Policy", "default-src *")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Set("Refresh", "0; url=http://evil.example/")
		h.Set("Link", "<http://evil.example/x.css>; rel=stylesheet")
		_, _ = w.Write([]byte(evilCookieJS))
	case "bad.wasm.gz":
		h.Set("Content-Type", "application/wasm")
		h.Set(protocol.HeaderAppEncoding, protocol.AppEncodingGzip)
		_, _ = w.Write([]byte("\x00asm\x01\x00\x00\x00 not gzip"))
	case "x.js.br":
		h.Set("Content-Type", "text/javascript")
		h.Set(protocol.HeaderAppEncoding, "br")
		_, _ = w.Write([]byte("\x1b\x00\x00 brotli?"))
	case "y.js":
		h.Set("Content-Type", "text/javascript")
		h.Set("Content-Encoding", "gzip")
		_, _ = w.Write(evilGzipWasm())
	case "w.wasm":
		h.Set("Content-Type", "application/wasm")
		_, _ = w.Write([]byte(evilHTML))
	case "f.woff2":
		h.Set("Content-Type", "font/woff2")
		_, _ = w.Write([]byte(evilHTML))
	default:
		http.NotFound(w, r)
	}
}
