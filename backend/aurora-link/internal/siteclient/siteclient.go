// Package siteclient は、この鯖の Atomosidea の「誰でも見られる」API だけを使って、公開動画を読む。
//
// aurora-core は DB・MinIO・Redis の鍵を持たない。frontend（nginx）の公開 API に匿名で問い合わせるので、
// Aurora-Link で外に出せるのは「ログインしていない人に見えるもの」のうち、投稿者か管理者が「ほかの鯖に見せる」印
// （aurora_share）を付けたものだけになる（Docs/AuroraLink.md 4.17）。
//   - 一覧：GET /api/videos?aurora=1&q=（video-worker が status='public' かつ team_id IS NULL かつ aurora_share だけを返す。
//     各項目の aurora_share もここでもう一度確かめる）
//   - 詳細：GET /api/videos/<id>      （匿名なら public かつチームなしだけ。違えば 404。aurora_share が true でなければ ErrNotFound）
//   - HLS ：GET /api/videos/<id>/stream/<path>（nginx → MinIO。ID を知っていれば読めてしまうので、必ず先に詳細で公開を確かめる）
//   - サムネイル：thumbnail_path（"/videos/thumbnails/<id>" の形だけ）
//   - 管理者の確認：GET /api/auth/me（利用者の Authorization ヘッダーをそのまま付ける）
//
// 守ること：Host ヘッダーは固定、Cookie は送らない・覚えない、Authorization は Me だけ、
// リダイレクトは追わない、200 以外は誤り、時間（JSON 10 秒・ファイル 60 秒）と大きさに上限。
package siteclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"aurora-link/internal/protocol"
)

// ErrNotFound は公開されていない・無い動画。
var ErrNotFound = errors.New("siteclient: not found")

// ErrUnauthorized は /api/auth/me がトークンを受け付けなかった（401・403・404、ヘッダーの形が違う）。
var ErrUnauthorized = errors.New("siteclient: unauthorized")

// ErrTooLarge は応答が上限を超えた。
var ErrTooLarge = errors.New("siteclient: response too large")

// StatusError は 200 以外の応答。
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("siteclient: unexpected status %d", e.Code) }

const (
	// JSONTimeout は JSON の問い合わせ 1 回の上限。
	JSONTimeout = 10 * time.Second
	// StreamTimeout は HLS・サムネイルを読み終えるまでの上限。
	StreamTimeout = 60 * time.Second
	// MaxSiteJSONBytes はこの鯖から読む JSON の上限。
	MaxSiteJSONBytes = 2 << 20
	// MaxMeJSONBytes は /api/auth/me の応答の上限。
	MaxMeJSONBytes = 64 << 10
	// MaxAuthorizationBytes は Authorization ヘッダーの上限。
	MaxAuthorizationBytes = 4096
	// StatusPublic は video-worker の公開の状態。
	StatusPublic = "public"

	thumbnailPrefix = "/videos/thumbnails/"
	userAgent       = "aurora-core"
)

var thumbnailPathRe = regexp.MustCompile(`^/videos/thumbnails/[A-Za-z0-9._-]{1,128}$`)

// ValidThumbnailPath は thumbnail_path が "/videos/thumbnails/<名前>" の形か（"." と ".." は不可）。
func ValidThumbnailPath(p string) bool {
	if !thumbnailPathRe.MatchString(p) {
		return false
	}
	name := p[len(thumbnailPrefix):]
	return name != "." && name != ".."
}

// SiteVideo は video-worker の応答のうち使う項目。
type SiteVideo struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	ThumbnailPath string    `json:"thumbnail_path"`
	TeamID        string    `json:"team_id"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	// AuroraShare は投稿者か管理者が「ほかの鯖に見せる」印を付けたか（無い版の video-worker なら false ＝出さない）
	AuroraShare bool `json:"aurora_share"`
}

// IsPublic はほかの鯖に見せてよい動画か（公開・チームなし・aurora_share）。
func (v SiteVideo) IsPublic() bool {
	return v.Status == StatusPublic && v.TeamID == "" && v.AuroraShare
}

// HasThumbnail は外に出してよい形のサムネイルがあるか。
func (v SiteVideo) HasThumbnail() bool { return ValidThumbnailPath(v.ThumbnailPath) }

// ToProtocol は外に見せる項目だけの protocol.Video にし、Clean する。
func (v SiteVideo) ToProtocol() (protocol.Video, error) {
	pv := protocol.Video{
		ID:           v.ID,
		Title:        v.Title,
		Description:  v.Description,
		CreatedAt:    v.CreatedAt.UTC().Format(time.RFC3339),
		HasThumbnail: v.HasThumbnail(),
	}
	if err := pv.Clean(); err != nil {
		return protocol.Video{}, err
	}
	return pv, nil
}

// Me は /api/auth/me の応答のうち使う項目。
type Me struct {
	ID      string `json:"id"`
	IsAdmin bool   `json:"isAdmin"`
	Status  string `json:"status"`
}

// Client はこの鯖の公開 API の利用者。
type Client struct {
	BaseURL string // 例 "http://frontend:80"
	Host    string // Host ヘッダー（nginx の default_server に当たる名前。既定 "localhost"）
	HTTP    *http.Client
	// AppDomain はこの鯖の利用者のゲーム・静的サイトのドメイン（AURORA_STATIC_SITE_DOMAIN。OpenAppFile が
	// Host "<id>.<AppDomain>" で読む。空ならアプリのファイルは読まない）
	AppDomain string
}

// New は Client を作る。
func New(baseURL, host string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Host:    host,
		HTTP:    &http.Client{Transport: NewTransport()},
	}
}

// NewTransport は内部の HTTP 用の Transport（プロキシを使わない・圧縮しない・HTTP/1.1・待ち時間に上限）。
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      false,
		MaxIdleConns:           64,
		MaxIdleConnsPerHost:    32,
		IdleConnTimeout:        60 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

// CheckConfig は BaseURL と Host の形を確かめる（起動時に呼ぶ）。
func (c *Client) CheckConfig() error {
	if _, err := c.endpoint("/", nil); err != nil {
		return err
	}
	if c.Host != "" && !validHostHeader(c.Host) {
		return errors.New("siteclient: bad host header")
	}
	return nil
}

func validHostHeader(h string) bool {
	if len(h) > 255 {
		return false
	}
	for i := 0; i < len(h); i++ {
		b := h[i]
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			b == '.' || b == '-' || b == ':' || b == '[' || b == ']' || b == '_'
		if !ok {
			return false
		}
	}
	return true
}

// ListPublic はほかの鯖に見せてよい動画の一覧（?aurora=1 で読み、protocol.Video に詰め直し、status・team_id・
// aurora_share をもう一度確かめる）。
func (c *Client) ListPublic(ctx context.Context, q string) ([]protocol.Video, error) {
	if len(q) > protocol.MaxQueryRunes*4 || utf8.RuneCountInString(q) > protocol.MaxQueryRunes {
		return nil, errors.New("siteclient: query too long")
	}
	vals := url.Values{"aurora": {"1"}}
	if q != "" {
		vals.Set("q", q)
	}
	var raw []SiteVideo
	if err := c.getJSON(ctx, "/api/videos", vals, "", MaxSiteJSONBytes, &raw); err != nil {
		return nil, err
	}
	out := make([]protocol.Video, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, sv := range raw {
		if !sv.IsPublic() {
			continue
		}
		v, err := sv.ToProtocol()
		if err != nil || seen[v.ID] {
			continue
		}
		seen[v.ID] = true
		out = append(out, v)
		if len(out) >= protocol.MaxListItems {
			break
		}
	}
	return out, nil
}

// PublicVideo はほかの鯖に見せてよい動画 1 本（公開でない・印が無ければ ErrNotFound）。
func (c *Client) PublicVideo(ctx context.Context, id string) (SiteVideo, error) {
	if !protocol.VideoIDRe.MatchString(id) {
		return SiteVideo{}, ErrNotFound
	}
	var v SiteVideo
	err := c.getJSON(ctx, "/api/videos/"+id, nil, "", MaxSiteJSONBytes, &v)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return SiteVideo{}, ErrNotFound
	}
	if err != nil {
		return SiteVideo{}, err
	}
	if v.ID != id || !v.IsPublic() {
		return SiteVideo{}, ErrNotFound
	}
	return v, nil
}

// OpenHLS は HLS のファイルを開く（呼び出し側が先に PublicVideo で確かめること）。size は分からなければ -1。
// 本文は上限（再生リスト 256 KiB・TS 64 MiB）を超えて読むと ErrTooLarge になる。
func (c *Client) OpenHLS(ctx context.Context, id, hlsPath string) (body io.ReadCloser, size int64, err error) {
	if !protocol.VideoIDRe.MatchString(id) || !protocol.HLSPathRe.MatchString(hlsPath) {
		return nil, 0, ErrNotFound
	}
	max := int64(protocol.MaxSegmentBytes)
	if strings.HasSuffix(hlsPath, ".m3u8") {
		max = protocol.MaxPlaylistBytes
	}
	return c.openStream(ctx, "/api/videos/"+id+"/stream/"+hlsPath, max)
}

// OpenThumbnail はサムネイルを開く（thumbnailPath は "/videos/thumbnails/..." の形だけ）。
func (c *Client) OpenThumbnail(ctx context.Context, thumbnailPath string) (body io.ReadCloser, size int64, err error) {
	if !ValidThumbnailPath(thumbnailPath) {
		return nil, 0, ErrNotFound
	}
	return c.openStream(ctx, thumbnailPath, protocol.MaxThumbnailBytes)
}

// Me は利用者の Authorization ヘッダーで /api/auth/me を呼ぶ（401 なら ErrNotFound 以外の誤り）。
// トークンが受け付けられなければ ErrUnauthorized。
func (c *Client) Me(ctx context.Context, authorization string) (Me, error) {
	if authorization == "" || len(authorization) > MaxAuthorizationBytes || !printableASCII(authorization) {
		return Me{}, ErrUnauthorized
	}
	var m Me
	err := c.getJSON(ctx, "/api/auth/me", nil, authorization, MaxMeJSONBytes, &m)
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return Me{}, ErrUnauthorized
		}
	}
	if err != nil {
		return Me{}, err
	}
	return m, nil
}

// printableASCII は空白以外の見える ASCII と空白だけか（ヘッダーに入れてよい値か）。
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// endpoint は BaseURL に p（検証済みの絶対パス）と q を付けた URL を作る。
func (c *Client) endpoint(p string, q url.Values) (string, error) {
	base, err := url.Parse(c.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" ||
		base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Opaque != "" {
		return "", errors.New("siteclient: bad base url")
	}
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + p
	u.RawPath = ""
	u.RawQuery = ""
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// client はリダイレクトを追わず Cookie を持たない http.Client（呼び出し側が HTTP を差し替えても守る）。
func (c *Client) client() *http.Client {
	var hc http.Client
	if c.HTTP != nil {
		hc = *c.HTTP
	} else {
		hc.Transport = NewTransport()
	}
	hc.Jar = nil
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &hc
}

func (c *Client) do(ctx context.Context, p string, q url.Values, accept, authorization string) (*http.Response, error) {
	target, err := c.endpoint(p, q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("siteclient: bad request")
	}
	if c.Host != "" {
		req.Host = c.Host
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", accept)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, StripURLError(err)
	}
	return resp, nil
}

// StripURLError は *url.Error から URL を落とす（ログに問い合わせ先の URL を出さない）。
func StripURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("siteclient: request failed: %w", ue.Err)
	}
	return err
}

func (c *Client) getJSON(ctx context.Context, p string, q url.Values, authorization string, max int64, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, JSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, p, q, "application/json", authorization)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		drain(resp.Body)
		return &StatusError{Code: resp.StatusCode}
	}
	if !isJSONType(resp.Header.Get("Content-Type")) {
		return errors.New("siteclient: response is not json")
	}
	if resp.ContentLength > max {
		return ErrTooLarge
	}
	data, err := ReadCappedLen(resp.Body, max, resp.ContentLength)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errors.New("siteclient: bad json")
	}
	return nil
}

func (c *Client) openStream(ctx context.Context, p string, max int64) (io.ReadCloser, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, StreamTimeout)
	resp, err := c.do(ctx, p, nil, "*/*", "")
	if err != nil {
		cancel()
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		drain(resp.Body)
		resp.Body.Close()
		cancel()
		// MinIO は無いオブジェクトに 403 を返すことがある
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			return nil, 0, ErrNotFound
		}
		return nil, 0, &StatusError{Code: resp.StatusCode}
	}
	if resp.ContentLength > max {
		resp.Body.Close()
		cancel()
		return nil, 0, ErrTooLarge
	}
	size := resp.ContentLength
	if size < 0 {
		size = -1
	}
	return &streamBody{r: &CapReader{R: resp.Body, N: max}, body: resp.Body, cancel: cancel}, size, nil
}

func isJSONType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && mt == "application/json"
}

// drain は接続を使い回せるよう、少しだけ読み捨てる。
func drain(r io.Reader) { _, _ = io.Copy(io.Discard, io.LimitReader(r, 4<<10)) }

// ReadCapped は r を最後まで読む。max を超えたら ErrTooLarge。
func ReadCapped(r io.Reader, max int64) ([]byte, error) {
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if n > max {
		return nil, ErrTooLarge
	}
	return buf.Bytes(), nil
}

// ReadCappedLen は ReadCapped と同じだが、長さ（Content-Length。分からなければ -1）が分かっていれば
// その大きさの領域を 1 回だけ取る（倍々に伸ばして、古い領域をごみとして残さない）。
func ReadCappedLen(r io.Reader, max, length int64) ([]byte, error) {
	if length > max {
		return nil, ErrTooLarge
	}
	if length < 0 {
		return ReadCapped(r, max)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	// 言った長さより多く来たら誤り（http の Body は Content-Length で切るので、普通は起きない）
	var one [1]byte
	if n, _ := io.ReadFull(r, one[:]); n > 0 {
		return nil, ErrTooLarge
	}
	return buf, nil
}

// CapReader は N バイトまで読み、その先にまだ中身があれば ErrTooLarge を返す（黙って切らない）。
type CapReader struct {
	R io.Reader
	N int64
}

func (c *CapReader) Read(p []byte) (int, error) {
	if c.N <= 0 {
		var one [1]byte
		n, err := c.R.Read(one[:])
		if n > 0 {
			return 0, ErrTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > c.N {
		p = p[:c.N]
	}
	n, err := c.R.Read(p)
	c.N -= int64(n)
	return n, err
}

// streamBody は閉じたときに時間の上限の context も片付ける。
type streamBody struct {
	r      io.Reader
	body   io.Closer
	cancel context.CancelFunc
}

func (s *streamBody) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *streamBody) Close() error {
	err := s.body.Close()
	s.cancel()
	return err
}
