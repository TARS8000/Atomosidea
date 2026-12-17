package core

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/protocol"
)

// :8082（AURORA_APPS_LISTEN）：相手のゲーム・静的サイトのファイルの配信口（Docs/AuroraLink.md 4.13.8）。
// nginx のアプリのホストの server（frontend/nginx/aurora-apps.conf）だけがここに送る。:8080 の /api/aurora/ は無い。

const (
	// appsCSPBase は :8082 の応答の CSP（'self' はそのアプリのオリジンだけ）。最後に frame-ancestors を足す。
	appsCSPBase = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; " +
		"connect-src 'self' data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; manifest-src 'self'; " +
		"object-src 'none'; base-uri 'self'; form-action 'self'; webrtc 'block'; "
	// appsPermissionsPolicy は :8082 の応答の Permissions-Policy。
	appsPermissionsPolicy = "accelerometer=(), autoplay=(self), bluetooth=(), camera=(), display-capture=(), encrypted-media=(), " +
		"fullscreen=(self), gamepad=(self), geolocation=(), gyroscope=(), hid=(), identity-credentials-get=(), idle-detection=(), " +
		"local-fonts=(), magnetometer=(), microphone=(), midi=(), payment=(), picture-in-picture=(), " +
		"publickey-credentials-create=(), publickey-credentials-get=(), screen-wake-lock=(self), serial=(), usb=(), " +
		"web-share=(), xr-spatial-tracking=(), clipboard-read=(), clipboard-write=(self)"
	// appsConnectionAllowlist は :8082 の応答の Connection-Allowlist（Chrome 152 から。外への接続をこのオリジンだけにし、
	// CSP が止めない WebRTC・dns-prefetch・preconnect・リダイレクト・移動も止める。ほかのブラウザーは無視する。§5）。
	appsConnectionAllowlist = "(response-origin)"
	// appsCacheControl は :8082 の 200 の Cache-Control。
	appsCacheControl = "private, max-age=300"
	// appsAuthPath は nginx の auth_request だけが使うパス。
	appsAuthPath = "/.aurora-auth"
	// appStreamsMax は :8082 で同時に流すファイルの数（core 全体）。
	appStreamsMax = 128
	// appFetchTimeout は :8082 の 1 ファイルの edge への問い合わせの上限。
	appFetchTimeout = 300 * time.Second
	// maxAppHostBytes は :8082 が受ける Host の長さの上限。
	maxAppHostBytes = 300
	appsRobots      = "User-agent: *\nDisallow: /\n"
)

// setAppsHeaders は :8082 のどの応答にも付けるヘッダー（4.13.8 の表）。
func (s *Server) setAppsHeaders(h http.Header) {
	h.Set("Content-Security-Policy", s.apps.csp())
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Origin-Agent-Cluster", "?1")
	h.Set("Permissions-Policy", appsPermissionsPolicy)
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("Connection-Allowlist", appsConnectionAllowlist)
	h.Set("X-DNS-Prefetch-Control", "off")
	// ブラウザーの HTTP キャッシュにある（Service-Worker の無い依頼で読んだ）ものを Service Worker の登録に使わせない
	h.Set("Vary", "Service-Worker")
}

// appsError は :8082 の誤り（text/plain の 1 行 "Aurora-Link: <コード>"、Cache-Control: no-store）。
func appsError(w http.ResponseWriter, r *http.Request, status int, code string) {
	body := "Aurora-Link: " + code + "\n"
	h := w.Header()
	h.Del("Content-Encoding")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// AppsHandler は :8082 の handler。
func (s *Server) AppsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.setAppsHeaders(w.Header())
		// 1. GET・HEAD だけ
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			appsError(w, r, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		// 1b. Service Worker は登録させない（登録・更新の依頼には Service-Worker: script が付く。nginx も断る）。
		// HTTPS のオリジンでは、登録した Service Worker がキャッシュから答え続け、隔離などのあとも nginx の auth_request を通らない
		if r.Header.Get("Service-Worker") != "" {
			appsError(w, r, http.StatusForbidden, "service_worker_refused")
			return
		}
		// 2. Host は AURORA_APPS_ORIGIN の形とバイトまで同じ（Go の http.Server は Host が 2 つあれば 400 にする）
		var (
			app, id, node string
			hostOK        bool
		)
		if s.apps != nil && len(r.Host) <= maxAppHostBytes {
			app, id, node, hostOK = s.apps.parseHost(r.Host)
		}
		// 3. nginx の auth_request（204・403 だけ。auth_request はほかを 500 にする）
		if r.URL.Path == appsAuthPath {
			if r.Method == http.MethodGet && hostOK && s.appViewableNode(r.Context(), node) {
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			appsError(w, r, http.StatusForbidden, "forbidden")
			return
		}
		if !hostOK {
			appsError(w, r, http.StatusNotFound, "not_found")
			return
		}
		// 4. robots.txt は自分で答える
		if r.URL.Path == "/robots.txt" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", appsCacheControl)
			w.Header().Set("Content-Length", strconv.Itoa(len(appsRobots)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, appsRobots)
			}
			return
		}
		// 5. パスはそのままの形だけ（クエリは見ない）。"/" で終われば index.html
		if !cleanRequestPath(r) || r.URL.RawPath != "" {
			appsError(w, r, http.StatusNotFound, "not_found")
			return
		}
		p := r.URL.Path
		if strings.HasSuffix(p, "/") {
			p += "index.html"
		}
		ap, ok := protocol.ParseAppPath(p[1:])
		if !ok {
			appsError(w, r, http.StatusNotFound, "not_found")
			return
		}
		// 6. 「見る」条件
		if !s.appViewableNode(r.Context(), node) {
			appsError(w, r, http.StatusForbidden, "forbidden")
			return
		}
		s.serveAppFile(w, r, node, protocol.Route{Kind: protocol.KindAppFile, App: app, AppID: id, FilePath: ap.Path, Encoded: ap.Encoded}, ap)
	})
}

// appViewableNode はこの鯖の利用者が相手 node のアプリを見てよいか（edge の状態が読めなければ false）。
func (s *Server) appViewableNode(ctx context.Context, node string) bool {
	if s.apps == nil {
		return false
	}
	st, err := s.status.get(ctx)
	if err != nil {
		return false
	}
	p, ok := st.peer(node)
	return ok && s.appsViewable(st, p)
}

// serveAppFile は edge の取り次ぎでファイルを読み、確かめ直して流す（7〜9）。
func (s *Server) serveAppFile(w http.ResponseWriter, r *http.Request, node string, route protocol.Route, ap protocol.AppPath) {
	release, ok := s.appStreams.acquire(r.Context(), 0)
	if !ok {
		w.Header().Set("Retry-After", "2")
		appsError(w, r, http.StatusServiceUnavailable, "busy")
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), appFetchTimeout)
	defer cancel()
	resp, err := s.edge.fetch(ctx, node, route, "")
	if err != nil {
		code, msg := mapEdgeError(err)
		appsError(w, r, code, msg)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		he := newEdgeHTTPError(resp)
		code, msg := mapEdgeStatus(he.Code, he.Busy)
		appsError(w, r, code, msg)
		return
	}
	// 8. 確かめ直し（edge が確かめたものでも信じない）
	gz := false
	switch enc := resp.Header.Values(protocol.HeaderAppEncoding); {
	case len(enc) == 0:
	case len(enc) == 1 && enc[0] == protocol.AppEncodingGzip && ap.Encoded:
		gz = true
	default:
		appsError(w, r, http.StatusBadGateway, "bad_response")
		return
	}
	ct := ap.ContentType(gz)
	if got := resp.Header.Get("Content-Type"); !sameMediaType(got, ct) {
		appsError(w, r, http.StatusBadGateway, "bad_response")
		return
	}
	if resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > protocol.MaxAppFileBytes {
		appsError(w, r, http.StatusBadGateway, "bad_response")
		return
	}
	prefix, ok := readMediaPrefix(resp.Body, apps.PrefixLen)
	if !ok || apps.CheckPrefix(ap, gz, prefix) != nil {
		appsError(w, r, http.StatusBadGateway, "bad_response")
		return
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", appsCacheControl)
	if gz {
		h.Set("Content-Encoding", "gzip")
	}
	if resp.ContentLength >= 0 {
		h.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	var rest io.Reader = resp.Body
	if apps.ScanMarkup(ap, gz) {
		rest = markupGuard(prefix, resp.Body)
	}
	streamBody(w, prefix, rest, protocol.MaxAppFileBytes, resp.ContentLength)
}

// sameMediaType は edge の Content-Type が want と同じ種類・同じ引数か（大文字・小文字と空白の違いは問わない）。
func sameMediaType(got, want string) bool {
	gm, gp, err := mime.ParseMediaType(got)
	if err != nil {
		return false
	}
	wm, wp, err := mime.ParseMediaType(want)
	if err != nil || gm != wm || len(gp) != len(wp) {
		return false
	}
	for k, v := range wp {
		if !strings.EqualFold(gp[k], v) {
			return false
		}
	}
	return true
}
