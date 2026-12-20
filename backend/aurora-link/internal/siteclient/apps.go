package siteclient

// ゲーム・静的サイト（アプリ。Docs/AuroraLink.md 4.13.6）。動画と同じく、この鯖の nginx の匿名の公開 API だけを読む：
//   - 一覧：GET /api/games?aurora=1&q=・/api/static-sites?aurora=1&q=（匿名なら status='public' かつ team_id IS NULL。
//     aurora=1 で aurora_share の付いたものだけ。各項目の aurora_share もここでもう一度確かめる）
//   - 詳細：GET /api/games/<id>・/api/static-sites/<id>（匿名。公開でない・チームのものは 403・404。aurora_share が
//     true でなければ ErrNotFound）
//   - サムネイル：thumbnail_url（"/games/thumbnails/<名前>"・"/static-sites/thumbnails/<名前>" の形だけ）
//   - ファイル：GET /<path> を Host "<id>.<AURORA_STATIC_SITE_DOMAIN>" で（nginx の server 1。呼び出し側が先に公開を確かめる）

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"aurora-link/internal/protocol"
)

const (
	// AppFileTimeout はアプリのファイル 1 つを読み終えるまでの上限。
	AppFileTimeout = 300 * time.Second
	// MaxAppListJSONBytes はアプリの一覧を読む上限（静的サイトの一覧は件数の上限が無いので、要素を 1 つずつ読み、
	// ここまでで読むのをやめる）。
	MaxAppListJSONBytes = 8 << 20
	// AppEntryGame はゲームの入口（game-worker が置く）。
	AppEntryGame = "index.html"
)

var (
	gameThumbRe = regexp.MustCompile(`^/games/thumbnails/[A-Za-z0-9._-]{1,128}$`)
	siteThumbRe = regexp.MustCompile(`^/static-sites/thumbnails/[A-Za-z0-9._-]{1,128}$`)
)

// ValidAppThumbnailPath は thumbnail_url がその種類のサムネイルの形か（名前が "."・".." でない）。
func ValidAppThumbnailPath(kind, p string) bool {
	var re *regexp.Regexp
	switch kind {
	case protocol.AppGame:
		re = gameThumbRe
	case protocol.AppSite:
		re = siteThumbRe
	default:
		return false
	}
	if !re.MatchString(p) {
		return false
	}
	name := p[strings.LastIndexByte(p, '/')+1:]
	return name != "." && name != ".."
}

// SiteApp はこの鯖のゲーム・静的サイト（API の応答のうち使う項目）。
type SiteApp struct {
	Kind          string
	ID            string
	Title         string
	Description   string
	Status        string
	TeamID        string
	ThumbnailPath string
	Entry         string
	Width         int
	Height        int
	Scale         float64
	OffsetX       int
	OffsetY       int
	CreatedAt     time.Time
	// AuroraShare は投稿者か管理者が「ほかの鯖に見せる」印を付けたか
	AuroraShare bool
}

// IsPublic はほかの鯖に見せてよいものか（公開・チームなし・aurora_share）。
func (a SiteApp) IsPublic() bool { return a.Status == StatusPublic && a.TeamID == "" && a.AuroraShare }

// HasThumbnail は外に出してよい形のサムネイルがあるか。
func (a SiteApp) HasThumbnail() bool { return ValidAppThumbnailPath(a.Kind, a.ThumbnailPath) }

// ToProtocol は外に見せる項目だけの protocol.App にし、Clean する（入口の形が違えば誤り）。
func (a SiteApp) ToProtocol() (protocol.App, error) {
	pa := protocol.App{
		ID:           a.ID,
		Kind:         a.Kind,
		Title:        a.Title,
		Description:  a.Description,
		CreatedAt:    a.CreatedAt.UTC().Format(time.RFC3339),
		HasThumbnail: a.HasThumbnail(),
		Entry:        a.Entry,
	}
	if a.Kind == protocol.AppGame {
		pa.Width, pa.Height, pa.Scale, pa.OffsetX, pa.OffsetY = a.Width, a.Height, a.Scale, a.OffsetX, a.OffsetY
	}
	if err := pa.Clean(a.Kind); err != nil {
		return protocol.App{}, err
	}
	return pa, nil
}

// siteGame は game-upload-api の応答のうち使う項目（game_url・uploader_id・processing_details などは読まない）。
type siteGame struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Description  string    `json:"description"`
	Status       string    `json:"status"`
	ThumbnailURL string    `json:"thumbnail_url"`
	TeamID       string    `json:"team_id"`
	Scale        float64   `json:"scale"`
	OffsetX      int       `json:"offset_x"`
	OffsetY      int       `json:"offset_y"`
	NativeWidth  int       `json:"native_width"`
	NativeHeight int       `json:"native_height"`
	CreatedAt    time.Time `json:"created_at"`
	AuroraShare  bool      `json:"aurora_share"`
}

func (g siteGame) app() SiteApp {
	return SiteApp{
		Kind: protocol.AppGame, ID: g.ID, Title: g.Title, Description: g.Description, Status: g.Status,
		TeamID: g.TeamID, ThumbnailPath: g.ThumbnailURL, Entry: AppEntryGame,
		Width: g.NativeWidth, Height: g.NativeHeight, Scale: g.Scale, OffsetX: g.OffsetX, OffsetY: g.OffsetY,
		CreatedAt: g.CreatedAt, AuroraShare: g.AuroraShare,
	}
}

// siteSite は static-site-upload-api の応答のうち使う項目（user_id・minio_path などは読まない）。
type siteSite struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	Description    string    `json:"description"`
	Status         string    `json:"status"`
	TeamID         string    `json:"team_id"`
	EntryPointPath string    `json:"entry_point_path"`
	ThumbnailURL   *string   `json:"thumbnail_url"`
	CreatedAt      time.Time `json:"created_at"`
	AuroraShare    bool      `json:"aurora_share"`
}

func (s siteSite) app() SiteApp {
	thumb := ""
	if s.ThumbnailURL != nil {
		thumb = *s.ThumbnailURL
	}
	return SiteApp{
		Kind: protocol.AppSite, ID: s.ID, Title: s.Title, Description: s.Description, Status: s.Status,
		TeamID: s.TeamID, ThumbnailPath: thumb, Entry: s.EntryPointPath, CreatedAt: s.CreatedAt, AuroraShare: s.AuroraShare,
	}
}

func appAPIPath(kind string) (string, bool) {
	switch kind {
	case protocol.AppGame:
		return "/api/games", true
	case protocol.AppSite:
		return "/api/static-sites", true
	}
	return "", false
}

// ListApps は公開のゲーム・静的サイトの一覧（protocol.App に詰め直し、status と team_id をもう一度確かめる。
// 入口の形が違う項目・重複は落とす。100 件そろったら読むのをやめる）。
func (c *Client) ListApps(ctx context.Context, kind, q string) ([]protocol.App, error) {
	p, ok := appAPIPath(kind)
	if !ok {
		return nil, errors.New("siteclient: bad app kind")
	}
	if len(q) > protocol.MaxQueryRunes*4 || utf8.RuneCountInString(q) > protocol.MaxQueryRunes {
		return nil, errors.New("siteclient: query too long")
	}
	vals := url.Values{"aurora": {"1"}}
	if q != "" {
		vals.Set("q", q)
	}
	out := make([]protocol.App, 0, 16)
	seen := map[string]bool{}
	keep := func(a SiteApp) bool {
		if !a.IsPublic() || seen[a.ID] {
			return true
		}
		pa, err := a.ToProtocol()
		if err != nil || seen[pa.ID] {
			return true
		}
		seen[pa.ID] = true
		out = append(out, pa)
		return len(out) < protocol.MaxAppListItems
	}
	var err error
	if kind == protocol.AppGame {
		err = c.streamArray(ctx, p, vals, MaxAppListJSONBytes, func(dec *json.Decoder) (bool, error) {
			var g siteGame
			if err := dec.Decode(&g); err != nil {
				return false, err
			}
			return keep(g.app()), nil
		})
	} else {
		err = c.streamArray(ctx, p, vals, MaxAppListJSONBytes, func(dec *json.Decoder) (bool, error) {
			var s siteSite
			if err := dec.Decode(&s); err != nil {
				return false, err
			}
			return keep(s.app()), nil
		})
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// isTypeError は 1 つの要素の型が違った誤りか（その要素だけ落とす）。
func isTypeError(err error) bool {
	var te *json.UnmarshalTypeError
	return errors.As(err, &te)
}

// streamArray は JSON の配列（null は空）を 1 要素ずつ each に読ませる。each が false を返したら読むのをやめる。
// 本文は max バイトまで：超えたらそこで読むのをやめ、それまでの要素を使う（新しい順の一覧の後ろを落とす）。
// 型の違う要素は落とす。ほかの形の誤りは全体の誤り。
func (c *Client) streamArray(ctx context.Context, p string, q url.Values, max int64, each func(*json.Decoder) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, JSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, p, q, "application/json", "")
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
	cr := &CapReader{R: resp.Body, N: max}
	dec := json.NewDecoder(cr)
	t, err := dec.Token()
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return ErrTooLarge
		}
		return errors.New("siteclient: bad json")
	}
	if t == nil {
		return nil
	}
	if t != json.Delim('[') {
		return errors.New("siteclient: list is not an array")
	}
	for dec.More() {
		more, err := each(dec)
		switch {
		case err == nil:
			if !more {
				return nil
			}
		case isTypeError(err):
			// その要素だけ落とす（Decode は要素を最後まで読んでいる）
		case errors.Is(err, ErrTooLarge) || cr.N <= 0:
			return nil
		default:
			// 構文の誤りのあとも More は真のままなので、必ずここで抜ける
			return errors.New("siteclient: bad json")
		}
	}
	if _, err := dec.Token(); err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil
		}
		return errors.New("siteclient: bad json")
	}
	return nil
}

// PublicApp はほかの鯖に見せてよいゲーム・静的サイト 1 つ（公開でない・チームのもの・印が無い・無いものは ErrNotFound）。
func (c *Client) PublicApp(ctx context.Context, kind, id string) (SiteApp, error) {
	p, ok := appAPIPath(kind)
	if !ok || !protocol.AppIDRe.MatchString(id) {
		return SiteApp{}, ErrNotFound
	}
	var a SiteApp
	var err error
	if kind == protocol.AppGame {
		var g siteGame
		err = c.getJSON(ctx, p+"/"+id, nil, "", MaxSiteJSONBytes, &g)
		a = g.app()
	} else {
		var s siteSite
		err = c.getJSON(ctx, p+"/"+id, nil, "", MaxSiteJSONBytes, &s)
		a = s.app()
	}
	var se *StatusError
	// 匿名の依頼に、ゲームはチームのものを 403、サイトは 404 で答える
	if errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusForbidden) {
		return SiteApp{}, ErrNotFound
	}
	if err != nil {
		return SiteApp{}, err
	}
	if a.ID != id || !a.IsPublic() {
		return SiteApp{}, ErrNotFound
	}
	return a, nil
}

// OpenAppThumbnail はゲーム・静的サイトのサムネイルを開く（形の違うパスは ErrNotFound）。
func (c *Client) OpenAppThumbnail(ctx context.Context, kind, thumbnailPath string) (io.ReadCloser, int64, error) {
	if !ValidAppThumbnailPath(kind, thumbnailPath) {
		return nil, 0, ErrNotFound
	}
	return c.openStream(ctx, thumbnailPath, protocol.MaxThumbnailBytes)
}

// OpenAppFile はゲーム・静的サイトのファイルを開く（呼び出し側が先に PublicApp で公開を確かめること）。
// GET /<path> を Host "<id>.<AppDomain>" で送る（nginx の server 1。Cookie・Authorization・Accept-Encoding は送らない）。
// 200 だけ（404・403 は ErrNotFound、ほかは *StatusError）。Content-Length が上限を超えれば ErrTooLarge。
// gzipped は Content-Encoding: gzip で、パスが Encoded のとき（ほかの Content-Encoding は ErrNotFound）。
// size は分からなければ -1。本文は上限を超えて読むと ErrTooLarge になる。
func (c *Client) OpenAppFile(ctx context.Context, id string, p protocol.AppPath) (body io.ReadCloser, size int64, gzipped bool, err error) {
	ap, ok := protocol.ParseAppPath(p.Path)
	if !ok || !protocol.AppIDRe.MatchString(id) || c.AppDomain == "" || !validHostHeader(c.AppDomain) ||
		strings.Contains(c.AppDomain, ":") {
		return nil, 0, false, ErrNotFound
	}
	target, err := c.endpoint("/"+ap.Path, nil)
	if err != nil {
		return nil, 0, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, AppFileTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		return nil, 0, false, errors.New("siteclient: bad request")
	}
	req.Host = id + "." + c.AppDomain
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := c.client().Do(req)
	if err != nil {
		cancel()
		return nil, 0, false, StripURLError(err)
	}
	fail := func(err error) (io.ReadCloser, int64, bool, error) {
		drain(resp.Body)
		resp.Body.Close()
		cancel()
		return nil, 0, false, err
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			return fail(ErrNotFound)
		}
		return fail(&StatusError{Code: resp.StatusCode})
	}
	// 呼び出し側が圧縮しない Transport を差し替えていても、展開したものは使わない（印と中身が合わなくなる）
	if resp.Uncompressed {
		return fail(ErrNotFound)
	}
	switch ce := resp.Header.Values("Content-Encoding"); {
	case len(ce) == 0:
	case len(ce) == 1 && ce[0] == protocol.AppEncodingGzip && ap.Encoded:
		gzipped = true
	default:
		return fail(ErrNotFound)
	}
	if resp.ContentLength > protocol.MaxAppFileBytes {
		return fail(ErrTooLarge)
	}
	size = resp.ContentLength
	if size < 0 {
		size = -1
	}
	return &streamBody{r: &CapReader{R: resp.Body, N: protocol.MaxAppFileBytes}, body: resp.Body, cancel: cancel}, size, gzipped, nil
}
