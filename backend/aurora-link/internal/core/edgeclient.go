package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sync"
	"time"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const (
	headerInternalKey = protocol.HeaderInternalKey
	headerPeer        = protocol.HeaderPeer

	edgeJSONTimeout   = 15 * time.Second
	edgeAdminTimeout  = 20 * time.Second // 孤立化は相手全員へ知らせる（各 3 秒）ので少し長め
	edgeStatusTimeout = 5 * time.Second
	maxEdgeJSONBytes  = 2 << 20
	maxStatusPeers    = 256
	statusCacheTTL    = 3 * time.Second
	statusErrorTTL    = 2 * time.Second
)

// edgeClient は edge の内部 API（/internal/v1/...）の利用者。
type edgeClient struct {
	base string // "http://aurora-edge:8080"（末尾の / なし）
	key  string
	hc   *http.Client
}

func newEdgeClient(raw, key string) (*edgeClient, error) {
	u, err := parseServiceURL(raw)
	if err != nil {
		return nil, fmt.Errorf("core: AURORA_EDGE_URL: %w", err)
	}
	return &edgeClient{
		base: u.String(),
		key:  key,
		hc: &http.Client{
			Transport:     siteclient.NewTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// edgeHTTPError は edge が 200 番台以外を返した。Busy は edge（か相手）が「混んでいる」と答えた 503。
type edgeHTTPError struct {
	Code int
	Busy bool
}

// newEdgeHTTPError は 200 以外の応答を誤りにする（本文は少しだけ読んで捨てる）。
func newEdgeHTTPError(resp *http.Response) *edgeHTTPError {
	return &edgeHTTPError{Code: resp.StatusCode, Busy: edgeSaysBusy(resp)}
}

// edgeSaysBusy は 503 の本文が {"error":"busy"} か（相手の鯖・この鯖の edge が混んでいるだけ）。
// 本文は 1 KiB までしか読まない。ほかの応答も読み捨てて接続を使い回せるようにする。
func edgeSaysBusy(resp *http.Response) bool {
	if resp.StatusCode != http.StatusServiceUnavailable {
		drain(resp.Body)
		return false
	}
	data, err := siteclient.ReadCapped(resp.Body, 1<<10)
	if err != nil {
		return false
	}
	var e struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(data, &e) == nil && e.Error == "busy"
}

func (e *edgeHTTPError) Error() string { return fmt.Sprintf("edge returned status %d", e.Code) }

// request は edge に依頼を送る（path は検証済みの "/internal/v1/..."）。利用者のヘッダーは何も渡さない。
func (e *edgeClient) request(ctx context.Context, method, path string, q url.Values, body []byte) (*http.Response, error) {
	target := e.base + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, errors.New("bad edge request")
	}
	req.Header.Set(headerInternalKey, e.key)
	req.Header.Set("User-Agent", "aurora-core")
	req.Header.Set("Accept", "*/*")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return nil, stripURLError(err)
	}
	return resp, nil
}

// getJSON は edge の JSON を読む（200 以外は *edgeHTTPError）。
func (e *edgeClient) getJSON(ctx context.Context, path string, q url.Values, max int64, dst any) error {
	resp, err := e.request(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return newEdgeHTTPError(resp)
	}
	data, err := siteclient.ReadCappedLen(resp.Body, max, resp.ContentLength)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errors.New("bad json from edge")
	}
	return nil
}

// fetchPath は相手への取り次ぎのパス（node と route は検証済み）。
func fetchPath(node string, route protocol.Route) string {
	return "/internal/v1/fetch/" + node + "/" + route.Rest()
}

// fetch は edge の取り次ぎを呼ぶ。q は一覧のときだけ（整えたもの）。
func (e *edgeClient) fetch(ctx context.Context, node string, route protocol.Route, q string) (*http.Response, error) {
	var vals url.Values
	if (route.Kind == protocol.KindVideoList || route.Kind == protocol.KindAppList || route.Kind == protocol.KindTeamList ||
		route.Kind == protocol.KindMusicList) && q != "" {
		vals = url.Values{"q": {q}}
	}
	return e.request(ctx, http.MethodGet, fetchPath(node, route), vals, nil)
}

// edgeStatus は GET /internal/v1/status のうち core が使う項目。
type edgeStatus struct {
	NodeID   string `json:"node_id"`
	Name     string `json:"name"`
	Settings struct {
		Enabled         bool `json:"enabled"`
		ShareEnabled    bool `json:"share_enabled"`
		AppsViewEnabled bool `json:"apps_view_enabled"`
		// TeamsViewEnabled はこの鯖の利用者がほかの鯖のチームを見るか（4.15.1）
		TeamsViewEnabled bool `json:"teams_view_enabled"`
	} `json:"settings"`
	Isolation struct {
		Isolated bool `json:"isolated"`
	} `json:"isolation"`
	Peers []edgePeer `json:"peers"`
}

type edgePeer struct {
	NodeID  string `json:"node_id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Active は edge が今やりとりしてよい相手か（有効・未隔離。自動の相手は公開モードが ON のときだけ。4.7）。
	// 無ければ（前の版の edge）見ない
	Active      *bool `json:"active"`
	AllowView   bool  `json:"allow_view"`
	Quarantined bool  `json:"quarantined"`
	Online      bool  `json:"online"`
	// ゲーム・静的サイト（4.13.1）
	AllowAppsView bool `json:"allow_apps_view"`
	RemoteApps    bool `json:"remote_apps"`
	// チーム（4.15.1）
	AllowTeamsView bool `json:"allow_teams_view"`
	RemoteTeams    bool `json:"remote_teams"`
	// 音楽（4.16.1）：相手が音楽の口を持ち、この鯖に音楽を見せていると知らせてきたか（無い版の edge なら false）
	RemoteMusic bool `json:"remote_music"`
}

// active は edge が今やりとりしてよい相手か（active の無い前の版の edge なら真）。
func (p edgePeer) active() bool { return p.Active == nil || *p.Active }

// viewable はこちらの利用者が見てよい相手か（有効・見る・未隔離・active。公開モードを OFF にした自動の相手は見せない）。
func (p edgePeer) viewable() bool { return p.Enabled && p.AllowView && !p.Quarantined && p.active() }

// appsEnabled はこの鯖の利用者がほかの鯖のアプリを見られるか（4.13.7 の status.apps.enabled）：AURORA_APPS_ORIGIN が
// ある ∧ 全体が有効 ∧ 孤立していない ∧ apps_view_enabled。
func (s *Server) appsEnabled(st *edgeStatus) bool {
	return s.apps != nil && st.Settings.Enabled && !st.Isolation.Isolated && st.Settings.AppsViewEnabled
}

// appsViewable はこの鯖の利用者が相手 p のアプリを見てよいか（4.13.1 の「見る」条件。オンラインかは問わない）。
func (s *Server) appsViewable(st *edgeStatus, p edgePeer) bool {
	return s.appsEnabled(st) && p.Enabled && !p.Quarantined && p.active() && p.AllowAppsView && p.RemoteApps
}

// clean は edge から来た状態を整える（形の違う相手は捨てる）。
func (st *edgeStatus) clean() {
	st.Name = protocol.SanitizeText(st.Name, protocol.MaxNameRunes, false)
	out := st.Peers[:0]
	seen := make(map[string]bool, len(st.Peers))
	for _, p := range st.Peers {
		if !protocol.NodeIDRe.MatchString(p.NodeID) || seen[p.NodeID] {
			continue
		}
		seen[p.NodeID] = true
		p.Name = protocol.SanitizeText(p.Name, protocol.MaxNameRunes, false)
		out = append(out, p)
		if len(out) >= maxStatusPeers {
			break
		}
	}
	st.Peers = out
}

func (st *edgeStatus) peer(node string) (edgePeer, bool) {
	for _, p := range st.Peers {
		if p.NodeID == node {
			return p, true
		}
	}
	return edgePeer{}, false
}

// statusCache は利用者向けの API で使う edge の状態を少しだけ覚える（edge への問い合わせを減らす）。
type statusCache struct {
	edge *edgeClient
	now  func() time.Time

	mu  sync.Mutex
	val *edgeStatus
	err error
	at  time.Time
}

// get は覚えている状態か、古ければ edge に問い合わせた状態を返す（返した値は書き換えないこと）。
func (c *statusCache) get(ctx context.Context) (*edgeStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.val != nil && now.Sub(c.at) < statusCacheTTL {
		return c.val, nil
	}
	if c.err != nil && now.Sub(c.at) < statusErrorTTL {
		return nil, c.err
	}
	ctx, cancel := context.WithTimeout(ctx, edgeStatusTimeout)
	defer cancel()
	var st edgeStatus
	err := c.edge.getJSON(ctx, "/internal/v1/status", nil, maxEdgeJSONBytes, &st)
	c.at = c.now()
	if err != nil {
		c.val, c.err = nil, err
		return nil, err
	}
	st.clean()
	c.val, c.err = &st, nil
	return c.val, nil
}

// mapEdgeStatus は edge の取り次ぎの応答のステータスを利用者に返すステータスと短い理由にする。
// busy は edge が 503 {"error":"busy"} と答えた（相手の鯖かこの鯖の edge が混んでいる）。
func mapEdgeStatus(code int, busy bool) (int, string) {
	if code == http.StatusServiceUnavailable && busy {
		return http.StatusServiceUnavailable, "busy"
	}
	switch code {
	case http.StatusBadRequest, http.StatusNotFound:
		return http.StatusNotFound, "not_found"
	case http.StatusForbidden:
		return http.StatusForbidden, "forbidden"
	case http.StatusTooManyRequests:
		return http.StatusTooManyRequests, "rate_limited"
	case http.StatusServiceUnavailable:
		return http.StatusServiceUnavailable, "unavailable"
	}
	return http.StatusBadGateway, "bad_gateway"
}

// mapEdgeError は edge への問い合わせの誤りを利用者に返すステータスと短い理由にする。
func mapEdgeError(err error) (int, string) {
	var he *edgeHTTPError
	switch {
	case errors.As(err, &he):
		return mapEdgeStatus(he.Code, he.Busy)
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, errBusy):
		return http.StatusServiceUnavailable, "busy"
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, "canceled"
	case errors.Is(err, siteclient.ErrTooLarge):
		return http.StatusBadGateway, "too_large"
	case errors.Is(err, errBadJSON):
		return http.StatusBadGateway, "bad_response"
	}
	return http.StatusBadGateway, "edge_unavailable"
}

// allowedImageType は edge が付けた Content-Type が許す画像ならその種類（引数なし）を返す。
func allowedImageType(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return ""
	}
	switch mt {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return mt
	}
	return ""
}
