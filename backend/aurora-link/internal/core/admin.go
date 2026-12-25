package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"aurora-link/internal/siteclient"
)

const (
	maxAdminBody       = 64 << 10
	maxAuthHeaderBytes = siteclient.MaxAuthorizationBytes
	defaultEventsLimit = 100
	maxEventsLimit     = 500
)

// adminTarget は管理者の依頼から edge の内部 API のパスとクエリを決める。ok=false なら 404（edge に送らない）。
type adminTarget func(r *http.Request) (path string, q url.Values, ok bool)

func fixed(path string) adminTarget {
	return func(*http.Request) (string, url.Values, bool) { return path, nil, true }
}

// nodeTarget は prefix ＋ {node} ＋ suffix に送る（{node} の形が違えば 404）。
func nodeTarget(prefix, suffix string) adminTarget {
	return func(r *http.Request) (string, url.Values, bool) {
		node, ok := pathNode(r)
		if !ok {
			return "", nil, false
		}
		return prefix + node + suffix, nil, true
	}
}

func peerTarget(suffix string) adminTarget { return nodeTarget("/internal/v1/peers/", suffix) }

func eventsTarget(r *http.Request) (string, url.Values, bool) {
	limit := defaultEventsLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			limit = min(n, maxEventsLimit)
		}
	}
	return "/internal/v1/events", url.Values{"limit": {strconv.Itoa(limit)}}, true
}

func (s *Server) registerAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/aurora/admin/status", s.adminProxy(http.MethodGet, fixed("/internal/v1/status"), false))
	mux.HandleFunc("GET /api/aurora/admin/events", s.adminProxy(http.MethodGet, eventsTarget, false))
	mux.HandleFunc("POST /api/aurora/admin/invite", s.adminProxy(http.MethodPost, fixed("/internal/v1/invite"), true))
	mux.HandleFunc("POST /api/aurora/admin/peers", s.adminProxy(http.MethodPost, fixed("/internal/v1/peers"), true))
	mux.HandleFunc("POST /api/aurora/admin/invite/inspect", s.adminProxy(http.MethodPost, fixed("/internal/v1/invites/inspect"), true))
	mux.HandleFunc("PATCH /api/aurora/admin/peers/{node}", s.adminProxy(http.MethodPatch, peerTarget(""), true))
	mux.HandleFunc("DELETE /api/aurora/admin/peers/{node}", s.adminProxy(http.MethodDelete, peerTarget(""), false))
	mux.HandleFunc("POST /api/aurora/admin/peers/{node}/release", s.adminProxy(http.MethodPost, peerTarget("/release"), false))
	mux.HandleFunc("PUT /api/aurora/admin/settings", s.adminProxy(http.MethodPut, fixed("/internal/v1/settings"), true))
	mux.HandleFunc("POST /api/aurora/admin/isolate", s.adminProxy(http.MethodPost, fixed("/internal/v1/isolate"), true))
	mux.HandleFunc("POST /api/aurora/admin/release-isolation", s.adminProxy(http.MethodPost, fixed("/internal/v1/release-isolation"), true))
	mux.HandleFunc("POST /api/aurora/admin/public/join", s.adminProxy(http.MethodPost, fixed("/internal/v1/public/join"), true))
	mux.HandleFunc("DELETE /api/aurora/admin/public/blocked/{node}", s.adminProxy(http.MethodDelete, nodeTarget("/internal/v1/public/blocked/", ""), false))
}

// authError は管理者の確認に失敗したときの応答。
type authError struct {
	code int
	msg  string
}

// requireAdmin は Authorization: Bearer <JWT> を /api/auth/me で確かめる（管理者で有効なときだけ通す）。
// 通ったトークンは SHA-256 で 30 秒覚える。断ったトークン（401・403）も 30 秒覚えて問い合わせ直さない。
// 覚えていないトークンの問い合わせは接続元（X-Real-IP）ごとに毎秒 adminLookupIPRate 回、core 全体で毎秒
// adminLookupRate 回まで（超えたら 429）。1 つの接続元がごみのトークンを送り続けても、ほかの接続元の管理者は
// 確かめられる。管理者と確かめたことのあるトークン（12 時間）はこの上限に掛けない（攻撃中も管理者は締め出されない）。
func (s *Server) requireAdmin(ctx context.Context, r *http.Request) *authError {
	vals := r.Header.Values("Authorization")
	if len(vals) == 0 {
		return &authError{http.StatusUnauthorized, "unauthorized"}
	}
	h := vals[0]
	if len(vals) != 1 || len(h) > maxAuthHeaderBytes || !strings.HasPrefix(h, "Bearer ") {
		return &authError{http.StatusUnauthorized, "unauthorized"}
	}
	token := h[len("Bearer "):]
	if token == "" || !printable(token) {
		return &authError{http.StatusUnauthorized, "unauthorized"}
	}
	key := sha256.Sum256([]byte(token))
	switch {
	case s.admins.ok(key):
		return nil
	case s.unauth.ok(key):
		return &authError{http.StatusUnauthorized, "unauthorized"}
	case s.denied.ok(key):
		return &authError{http.StatusForbidden, "forbidden"}
	}
	if !s.known.ok(key) && !s.allowLookup(r) {
		return &authError{http.StatusTooManyRequests, "rate_limited"}
	}
	me, err := s.adminMe.Me(ctx, "Bearer "+token)
	switch {
	case errors.Is(err, siteclient.ErrUnauthorized):
		s.unauth.add(key)
		return &authError{http.StatusUnauthorized, "unauthorized"}
	case err != nil:
		// 確かめられないときは通さない（覚えない。サイトが戻ればすぐ通る）
		s.log.Warn("admin check failed", "err", err.Error())
		return &authError{http.StatusServiceUnavailable, "auth_unavailable"}
	}
	if !me.IsAdmin || me.Status != "active" {
		s.denied.add(key)
		return &authError{http.StatusForbidden, "forbidden"}
	}
	s.admins.add(key)
	s.known.add(key)
	return nil
}

// allowLookup は覚えていないトークンを /api/auth/me で確かめてよいか（接続元ごと、次に core 全体の回数）。
// 接続元の枠で断ったときは全体の枠を減らさない（1 つの接続元が全体の枠を使い切れない）。
func (s *Server) allowLookup(r *http.Request) bool {
	if !s.ipLook.allow(clientKey(r)) {
		return false
	}
	return s.lookups.allow()
}

// readAdminBody は本文（64 KiB まで、JSON のオブジェクトだけ、空なら {}）を読んで詰めた形にする。
func readAdminBody(w http.ResponseWriter, r *http.Request) ([]byte, *authError) {
	if r.ContentLength > maxAdminBody {
		return nil, &authError{http.StatusRequestEntityTooLarge, "body_too_large"}
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAdminBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, &authError{http.StatusRequestEntityTooLarge, "body_too_large"}
		}
		return nil, &authError{http.StatusBadRequest, "bad_body"}
	}
	t := bytes.TrimSpace(data)
	if len(t) == 0 {
		return []byte("{}"), nil
	}
	if t[0] != '{' || !json.Valid(t) {
		return nil, &authError{http.StatusBadRequest, "body_must_be_json_object"}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, t); err != nil {
		return nil, &authError{http.StatusBadRequest, "body_must_be_json_object"}
	}
	return buf.Bytes(), nil
}

// adminProxy は管理者を確かめ、本文を確かめてから edge の内部 API に送る。
// edge の 2xx・4xx はそのまま、それ以外は 502。
func (s *Server) adminProxy(method string, target adminTarget, withBody bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path, q, ok := target(r)
		if !ok {
			notFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), edgeAdminTimeout)
		defer cancel()
		if ae := s.requireAdmin(ctx, r); ae != nil {
			if ae.code == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			writeError(w, ae.code, ae.msg)
			return
		}
		var body []byte
		if withBody {
			b, ae := readAdminBody(w, r)
			if ae != nil {
				writeError(w, ae.code, ae.msg)
				return
			}
			body = b
		}
		resp, err := s.edge.request(ctx, method, path, q, body)
		if err != nil {
			code, msg := mapEdgeError(err)
			if code != http.StatusGatewayTimeout {
				code = http.StatusBadGateway
			}
			writeError(w, code, msg)
			return
		}
		defer resp.Body.Close()
		code := resp.StatusCode
		// 401 は core と edge の鍵の食い違い（利用者のせいではない）なので 502 にする
		if code == http.StatusBadGateway || code == http.StatusServiceUnavailable {
			// edge が自分で決めた理由（アドレスで繋ぐの「応答なし」・孤立中など）だけは、画面が言い分けられるように渡す
			if msg, ok := knownEdge5xx(resp.Body); ok {
				writeError(w, code, msg)
				return
			}
			writeError(w, http.StatusBadGateway, "edge_error")
			return
		}
		if code < 200 || code >= 500 || (code >= 300 && code < 400) || code == http.StatusUnauthorized {
			drain(resp.Body)
			writeError(w, http.StatusBadGateway, "edge_error")
			return
		}
		if code == http.StatusNoContent {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if resp.ContentLength > maxEdgeJSONBytes {
			writeError(w, http.StatusBadGateway, "too_large")
			return
		}
		data, err := siteclient.ReadCapped(resp.Body, maxEdgeJSONBytes)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		if !json.Valid(data) {
			if code >= 400 {
				writeError(w, code, "edge_error")
				return
			}
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		writeRawJSON(w, code, data)
	}
}

// edgeKnown5xx は edge の 502・503 の理由のうち、そのまま利用者（管理者）に返してよいもの（Docs/AuroraLink.md 4.8・4.14.4）。
// edge の本文はこの一覧と同じ文字列のときだけ渡す（ほかは今までどおり edge_error）。
var edgeKnown5xx = map[string]bool{
	"no answer (the peer may not be in public mode)": true,
	"invalid card": true,
	"isolated":     true,
	"disabled":     true,
}

// knownEdge5xx は edge の 502・503 の本文を 4 KiB まで読み、edgeKnown5xx の理由ならそれを返す。
func knownEdge5xx(body io.Reader) (string, bool) {
	data, err := siteclient.ReadCapped(body, 4<<10)
	drain(body)
	if err != nil {
		return "", false
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil || !edgeKnown5xx[e.Error] {
		return "", false
	}
	return e.Error, true
}
