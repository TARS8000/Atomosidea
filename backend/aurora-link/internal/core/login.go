package core

// 共通ログインの中継（Docs/AuroraLogin.md 2.2）。core は DB も JWT の鍵も署名の鍵も持たず、つなぐだけ。
//
//   - 相手 → この鯖（鯖A として）：edge の export（/export/v1/login/...）→ auth-service の鯖どうし用の待ち受け
//     （AURORA_AUTH_URL の /aurora/v1/peer/login/...、ヘッダー X-Aurora-Auth-Key と X-Aurora-Peer）。
//   - この鯖 → 相手（鯖B として）：auth-service → core の AURORA_AUTH_LISTEN（/auth/v1/login/...、X-Aurora-Auth-Key）
//     → edge の内部 API（/internal/v1/login/...）。
//
// AURORA_AUTH_KEY は AURORA_LINK_KEY と別の値（edge は持たない）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const (
	headerAuthKey      = "X-Aurora-Auth-Key"
	authRelayTimeout   = 10 * time.Second
	maxLoginPeersBytes = 256 << 10
)

// authRelay は auth-service との中継。
type authRelay struct {
	base    string // "http://auth-service:8090"
	key     string
	keyHash [32]byte
	hc      *http.Client
}

func newAuthRelay(raw, key, linkKey string) (*authRelay, error) {
	if len(key) < MinKeyLength || len(key) > 512 || !printable(key) {
		return nil, fmt.Errorf("core: AURORA_AUTH_KEY must be %d-512 printable ASCII characters", MinKeyLength)
	}
	if key == linkKey {
		return nil, errors.New("core: AURORA_AUTH_KEY must differ from AURORA_LINK_KEY")
	}
	u, err := parseServiceURL(raw)
	if err != nil {
		return nil, fmt.Errorf("core: AURORA_AUTH_URL: %w", err)
	}
	return &authRelay{
		base:    u.String(),
		key:     key,
		keyHash: sha256.Sum256([]byte(key)),
		hc: &http.Client{
			Transport:     siteclient.NewTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (a *authRelay) checkKey(r *http.Request) bool {
	vals := r.Header.Values(headerAuthKey)
	if len(vals) != 1 || len(vals[0]) > 1024 {
		return false
	}
	got := sha256.Sum256([]byte(vals[0]))
	return subtle.ConstantTimeCompare(got[:], a.keyHash[:]) == 1
}

// exportLogin は相手（edge が mTLS で確かめた peer）の共通ログインの依頼を auth-service に取り次ぐ。
// edge が形と本文を確かめ済みだが、ここでも確かめる（edge と core の鍵を知るものが直接呼んでも同じ決まり）。
func (s *Server) exportLogin(w http.ResponseWriter, r *http.Request, peer, rest string) {
	route, ok := protocol.ParseLoginPath(rest)
	if !ok {
		notFound(w, r)
		return
	}
	if !route.Allows(r.Method) {
		w.Header().Set("Allow", route.AllowHeader())
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "login_unavailable")
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxLoginBodyBytes))
		if err != nil {
			writeError(w, http.StatusBadRequest, "too_large")
			return
		}
		if _, err := protocol.DecodeLoginRequest(b, s.now()); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request")
			return
		}
		body = b
	}
	ctx, cancel := context.WithTimeout(r.Context(), authRelayTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, s.auth.base+"/aurora/v1/peer/"+route.Rest(), rd)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	req.Header.Set(headerAuthKey, s.auth.key)
	req.Header.Set(headerPeer, peer)
	req.Header.Set("User-Agent", "aurora-core")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.auth.hc.Do(req)
	if err != nil {
		s.log.Warn("auth-service login request failed", "kind", route.Kind.String(), "err", stripURLError(err))
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxLoginRespBytes+1))
	if err != nil || !protocol.LoginStatusOK(resp.StatusCode) {
		if resp.StatusCode != http.StatusServiceUnavailable {
			s.log.Warn("auth-service login returned unexpected status", "kind", route.Kind.String(), "status", resp.StatusCode)
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	clean, err := protocol.CleanLoginResponse(route, r.Method, resp.StatusCode, data)
	if err != nil {
		s.log.Warn("auth-service login response rejected", "kind", route.Kind.String(), "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	writeLoginBody(w, resp.StatusCode, clean)
}

func writeLoginBody(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusNoContent || body == nil {
		w.WriteHeader(status)
		return
	}
	setJSONHeaders(h, len(body))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// AuthHandler は auth-service からの依頼（AURORA_AUTH_LISTEN）：
//
//	GET /auth/v1/login/peers                     → edge GET /internal/v1/login/peers
//	GET|POST|DELETE /auth/v1/login/{node}/{tail} → edge /internal/v1/login/{node}/{tail}
func (s *Server) AuthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if s.auth == nil || !s.auth.checkKey(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !cleanRequestPath(r) || r.URL.RawQuery != "" {
			notFound(w, r)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/auth/v1/login/")
		if !ok {
			notFound(w, r)
			return
		}
		if rest == "peers" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
				return
			}
			s.relayLoginToEdge(w, r, "/internal/v1/login/peers", nil, maxLoginPeersBytes)
			return
		}
		node, tail, ok := strings.Cut(rest, "/")
		if !ok || !protocol.NodeIDRe.MatchString(node) {
			notFound(w, r)
			return
		}
		route, ok := protocol.ParseLoginPath(protocol.LoginPathPrefix + tail)
		if !ok {
			notFound(w, r)
			return
		}
		if !route.Allows(r.Method) {
			w.Header().Set("Allow", route.AllowHeader())
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		var body []byte
		if r.Method == http.MethodPost {
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxLoginBodyBytes))
			if err != nil {
				writeError(w, http.StatusBadRequest, "too_large")
				return
			}
			if _, err := protocol.DecodeLoginRequest(b, s.now()); err != nil {
				writeError(w, http.StatusBadRequest, "bad_request")
				return
			}
			body = b
		}
		s.relayLoginToEdge(w, r, "/internal/v1/login/"+node+"/"+tail, body, protocol.MaxLoginRespBytes+64)
	})
}

// relayLoginToEdge は edge の内部 API に送り、状態と本文をそのまま返す（edge が相手の応答を検査済み）。
func (s *Server) relayLoginToEdge(w http.ResponseWriter, r *http.Request, path string, body []byte, max int64) {
	ctx, cancel := context.WithTimeout(r.Context(), authRelayTimeout)
	defer cancel()
	resp, err := s.edge.request(ctx, r.Method, path, url.Values(nil), body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "edge_unreachable")
		return
	}
	defer resp.Body.Close()
	if resp.ContentLength > max {
		writeError(w, http.StatusBadGateway, "too_large")
		return
	}
	data, err := siteclient.ReadCapped(resp.Body, max)
	if err != nil {
		writeError(w, http.StatusBadGateway, "too_large")
		return
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// core と edge の鍵の食い違い（auth-service のせいではない）
		writeError(w, http.StatusBadGateway, "edge_error")
		return
	}
	if resp.StatusCode == http.StatusNoContent {
		writeLoginBody(w, http.StatusNoContent, nil)
		return
	}
	writeLoginBody(w, resp.StatusCode, data)
}
