package protocol

// ゲーム・静的サイト（まとめて「アプリ」。Docs/AuroraLink.md 4.13）の約束事：パス・ファイルの種類・JSON・上限。
//
// アプリは相手の鯖の利用者が作った HTML・JavaScript・WebAssembly で、中身の安全は確かめきれない。
// ここで決めるのは「どの名前のファイルを、どの Content-Type で渡すか」だけで、相手の言い分（Content-Type・
// ほかのヘッダー）は使わない。中身の先頭の確かめは internal/apps、閉じ込めは core の配信口（別のサイト・CSP）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	// AppGame・AppSite は App.Kind と Route.App の値。
	AppGame = "game"
	AppSite = "site"

	// MaxAppFileBytes はアプリの 1 ファイルの上限。
	MaxAppFileBytes = 128 << 20
	// MaxAppFiles・MaxAppBytes は取り込む側の 1 アプリの予算（200 を返したファイル、24 時間。edge の appBudget）。
	MaxAppFiles = 2000
	MaxAppBytes = 1 << 30
	// MaxAppListItems は一覧の件数の上限。
	MaxAppListItems = 100
	// MaxAppPathBytes・MaxAppPathSegments・MaxAppSegmentBytes はファイルのパスの上限。
	MaxAppPathBytes    = 512
	MaxAppPathSegments = 16
	MaxAppSegmentBytes = 100
	// maxAppRestBytes は相手向けのパス（"/aurora/v1/" の後ろ）の上限（files/ の形だけ。ほかは 128 バイト）。
	maxAppRestBytes = 640

	// MaxAppDimension はゲームの元の大きさ（width・height）の上限。範囲の外は 0（分からない）。
	MaxAppDimension = 8192
	// MaxAppOffset はゲームの表示のずらし（offset_x・offset_y）の絶対値の上限。
	MaxAppOffset = 4096

	// HeaderAppEncoding はファイルが gzip のまま（ブラウザーが展開する）ことの印。値は "gzip" だけ。
	// 相手・core が付け、edge・core が確かめる（相手の Content-Encoding は使わない）。
	HeaderAppEncoding = "X-Aurora-Encoding"
	// AppEncodingGzip は HeaderAppEncoding の唯一の値。
	AppEncodingGzip = "gzip"
)

var (
	// AppIDRe はゲーム・静的サイトの ID（Atomosidea の 10 文字）。
	AppIDRe = regexp.MustCompile(`^[a-z0-9]{10}$`)
	// AppLabelRe はアプリのオリジンのホストの先頭のラベル：<g|s>-<ID 10 文字>-<ノード ID 32 文字>（45 文字）。
	AppLabelRe = regexp.MustCompile(`^([gs])-([a-z0-9]{10})-([a-z2-7]{32})$`)
	// appSegmentRe はパスの 1 段（"." で始まらない。"..・末尾の ." は別に見る）。
	appSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_@+-][A-Za-z0-9._@+-]*$`)
)

// appType はファイルの拡張子ごとの決まり。
type appType struct {
	contentType string
	// encodable は "<名前>.<この拡張子>.gz|br" を許すか（Unity の圧縮したビルド）
	encodable bool
}

// appTypes は拡張子（小文字）→ Content-Type の表（4.13.2）。charset は付けない（文書の meta に任せる）。
// html・htm・js・mjs・css・svg・xml は動く中身で、別のサイト（AURORA_APPS_ORIGIN）と CSP で閉じ込める。
var appTypes = map[string]appType{
	"html":     {"text/html", false},
	"htm":      {"text/html", false},
	"js":       {"text/javascript", true},
	"mjs":      {"text/javascript", false},
	"css":      {"text/css", false},
	"json":     {"application/json", true},
	"wasm":     {"application/wasm", true},
	"data":     {"application/octet-stream", true},
	"bin":      {"application/octet-stream", true},
	"mem":      {"application/octet-stream", true},
	"unityweb": {"application/octet-stream", true},
	"png":      {"image/png", false},
	"jpg":      {"image/jpeg", false},
	"jpeg":     {"image/jpeg", false},
	"gif":      {"image/gif", false},
	"webp":     {"image/webp", false},
	"ico":      {"image/x-icon", false},
	"svg":      {"image/svg+xml", false},
	"woff":     {"font/woff", false},
	"woff2":    {"font/woff2", false},
	"ttf":      {"font/ttf", false},
	"otf":      {"font/otf", false},
	"mp3":      {"audio/mpeg", false},
	"ogg":      {"audio/ogg", false},
	"wav":      {"audio/wav", false},
	"mp4":      {"video/mp4", false},
	"webm":     {"video/webm", false},
	"txt":      {"text/plain", false},
	"xml":      {"application/xml", false},
}

// octetStream は gzip の印の無い "<名前>.<内側>.gz|br" の種類（Unity の decompressionFallback が展開する）。
const octetStream = "application/octet-stream"

// AppPath は ParseAppPath を通ったファイルのパス。
type AppPath struct {
	// Path はそのままの形（大文字・小文字もそのまま）
	Path string
	// Ext は種類を決める拡張子（小文字）。Encoded なら内側（"game.wasm.gz" なら "wasm"）
	Ext string
	// Encoded は "<名前>.<内側>.gz|br" の形（gzip の印を付けてよい）
	Encoded bool
}

// ContentType はこのファイルに付ける Content-Type。gzipped は gzip の印（X-Aurora-Encoding: gzip）があるか
// （Encoded のときだけ意味がある。印の無い Encoded のファイルは application/octet-stream）。
func (p AppPath) ContentType(gzipped bool) string {
	if p.Encoded && !gzipped {
		return octetStream
	}
	return appTypes[p.Ext].contentType
}

// ParseAppPath はアプリのファイルのパス（"/files/" の後ろ）を確かめる（4.13.2）：
//   - 1〜MaxAppPathBytes バイト、"/" で区切った 1〜MaxAppPathSegments 段
//   - 各段は 1〜MaxAppSegmentBytes バイトで [A-Za-z0-9._@+-]、"." で始まらない・終わらない、".." を含まない
//     （"%"・"\"・"?"・"#"・空白・ASCII 以外・空の段（"//"・末尾の "/"）は書けない）
//   - 最後の段の拡張子（小文字にして見る）が表にある。"<名前>.<内側>.gz|br" は内側が圧縮の印を付けてよい種類のときだけ
func ParseAppPath(p string) (AppPath, bool) {
	if len(p) == 0 || len(p) > MaxAppPathBytes {
		return AppPath{}, false
	}
	segs := strings.Split(p, "/")
	if len(segs) > MaxAppPathSegments {
		return AppPath{}, false
	}
	for _, s := range segs {
		if len(s) == 0 || len(s) > MaxAppSegmentBytes || !appSegmentRe.MatchString(s) ||
			strings.Contains(s, "..") || strings.HasSuffix(s, ".") {
			return AppPath{}, false
		}
	}
	parts := strings.Split(segs[len(segs)-1], ".")
	if len(parts) < 2 {
		return AppPath{}, false
	}
	ext := strings.ToLower(parts[len(parts)-1])
	if ext == "gz" || ext == "br" {
		if len(parts) < 3 {
			return AppPath{}, false
		}
		inner := strings.ToLower(parts[len(parts)-2])
		if t, ok := appTypes[inner]; !ok || !t.encodable {
			return AppPath{}, false
		}
		return AppPath{Path: p, Ext: inner, Encoded: true}, true
	}
	if _, ok := appTypes[ext]; !ok {
		return AppPath{}, false
	}
	return AppPath{Path: p, Ext: ext}, true
}

// AppFileType はパス p のファイルに付ける Content-Type（形が違えば空）。
func AppFileType(p string, gzipped bool) string {
	ap, ok := ParseAppPath(p)
	if !ok {
		return ""
	}
	return ap.ContentType(gzipped)
}

// AppPlural は App の種類のパスの形（"game" → "games"、"site" → "sites"。ほかは空）。
func AppPlural(app string) string {
	switch app {
	case AppGame:
		return "games"
	case AppSite:
		return "sites"
	}
	return ""
}

// AppLabelLetter は種類のラベルの 1 文字目（"game" → "g"、"site" → "s"。ほかは空）。
func AppLabelLetter(app string) string {
	switch app {
	case AppGame:
		return "g"
	case AppSite:
		return "s"
	}
	return ""
}

// AppLabel はアプリのオリジンのホストの先頭のラベル（<g|s>-<ID>-<ノード ID>。形が違えば空）。
func AppLabel(app, id, node string) string {
	l := AppLabelLetter(app) + "-" + id + "-" + node
	if !AppLabelRe.MatchString(l) {
		return ""
	}
	return l
}

// ParseAppLabel は AppLabel の逆（種類・ID・ノード ID）。
func ParseAppLabel(label string) (app, id, node string, ok bool) {
	m := AppLabelRe.FindStringSubmatch(label)
	if m == nil {
		return "", "", "", false
	}
	app = AppGame
	if m[1] == "s" {
		app = AppSite
	}
	return app, m[2], m[3], true
}

// parseAppRoute は "games/..." "sites/..." の形を読む（isApp は、アプリの形として読むべきパスだったか）。
func parseAppRoute(rest string) (r Route, ok bool, isApp bool) {
	var app string
	switch {
	case strings.HasPrefix(rest, "games/"):
		app = AppGame
	case strings.HasPrefix(rest, "sites/"):
		app = AppSite
	default:
		return Route{}, false, false
	}
	tail := rest[len("games/"):]
	if len(tail) < 10 || !AppIDRe.MatchString(tail[:10]) {
		return Route{}, false, true
	}
	id := tail[:10]
	tail = tail[10:]
	switch {
	case tail == "":
		return Route{Kind: KindAppDetail, App: app, AppID: id}, true, true
	case tail == "/thumbnail":
		return Route{Kind: KindAppThumbnail, App: app, AppID: id}, true, true
	case strings.HasPrefix(tail, "/files/"):
		p, ok := ParseAppPath(tail[len("/files/"):])
		if !ok {
			return Route{}, false, true
		}
		return Route{Kind: KindAppFile, App: app, AppID: id, FilePath: p.Path, Encoded: p.Encoded}, true, true
	}
	return Route{}, false, true
}

// AppPath はこの依頼のファイルのパス（KindAppFile のとき。ParsePeerPath を通ったものなら ok は true）。
func (r Route) AppPath() (AppPath, bool) {
	if r.Kind != KindAppFile {
		return AppPath{}, false
	}
	return ParseAppPath(r.FilePath)
}

// App は外に見せてよいゲーム・静的サイトの項目だけ（投稿者・チーム・MinIO のパス・処理の詳細は出さない）。
// width・height・scale・offset_x・offset_y はゲームだけ（サイトでは 0 にして省く）。
type App struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"` // "game" | "site"
	Title        string  `json:"title"`
	Description  string  `json:"description"`
	CreatedAt    string  `json:"created_at"` // RFC3339
	HasThumbnail bool    `json:"has_thumbnail"`
	Entry        string  `json:"entry"` // 入口の HTML（ParseAppPath を通り、html・htm で圧縮の印なし）
	Width        int     `json:"width,omitempty"`
	Height       int     `json:"height,omitempty"`
	Scale        float64 `json:"scale,omitempty"`
	OffsetX      int     `json:"offset_x,omitempty"`
	OffsetY      int     `json:"offset_y,omitempty"`
}

// AppList は GET /aurora/v1/games・sites の応答。
type AppList struct {
	Apps []App `json:"apps"`
}

// ValidAppEntry は入口のパスとして使えるか（ParseAppPath を通り、html・htm で圧縮の印なし）。
func ValidAppEntry(p string) bool {
	ap, ok := ParseAppPath(p)
	return ok && !ap.Encoded && (ap.Ext == "html" || ap.Ext == "htm")
}

// Clean は App を整え（文字列を SanitizeText）、形を確かめる。kind は依頼の種類（"game"・"site"）。
// created_at が MaxFutureSkew より先なら今の時刻に直す。
func (a *App) Clean(kind string) error {
	_, err := a.clean(kind, nowFunc())
	return err
}

func (a *App) clean(kind string, now time.Time) (future bool, err error) {
	if kind != AppGame && kind != AppSite {
		return false, errors.New("protocol: bad app kind")
	}
	if a.Kind != kind {
		return false, errors.New("protocol: app kind differs from request")
	}
	if !AppIDRe.MatchString(a.ID) {
		return false, errors.New("protocol: bad app id")
	}
	if !ValidAppEntry(a.Entry) {
		return false, errors.New("protocol: bad app entry")
	}
	a.Title = SanitizeText(a.Title, MaxTitleRunes, false)
	a.Description = SanitizeText(a.Description, MaxDescRunes, true)
	if a.Title == "" {
		a.Title = "(無題)"
	}
	t, err := time.Parse(time.RFC3339Nano, a.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("protocol: bad created_at: %w", err)
	}
	if t.After(now.Add(MaxFutureSkew)) {
		t, future = now, true
	}
	a.CreatedAt = t.UTC().Format(time.RFC3339)
	if kind == AppSite {
		a.Width, a.Height, a.Scale, a.OffsetX, a.OffsetY = 0, 0, 0, 0, 0
		return future, nil
	}
	if a.Width < 1 || a.Width > MaxAppDimension {
		a.Width = 0
	}
	if a.Height < 1 || a.Height > MaxAppDimension {
		a.Height = 0
	}
	if math.IsNaN(a.Scale) || a.Scale < 0.1 || a.Scale > 10 {
		a.Scale = 1
	}
	a.OffsetX = min(max(a.OffsetX, -MaxAppOffset), MaxAppOffset)
	a.OffsetY = min(max(a.OffsetY, -MaxAppOffset), MaxAppOffset)
	return future, nil
}

// Clean は一覧の各項目を Clean し、件数の上限・種類（すべて kind）・ID の重複を確かめる。
// どれかが誤りなら一覧全体が誤り。created_at が MaxFutureSkew より先の項目は落とす。
func (l *AppList) Clean(kind string) error {
	if len(l.Apps) > MaxAppListItems {
		return errors.New("protocol: too many apps")
	}
	now := nowFunc()
	seen := make(map[string]bool, len(l.Apps))
	out := l.Apps[:0]
	for i := range l.Apps {
		a := l.Apps[i]
		future, err := a.clean(kind, now)
		if err != nil {
			return err
		}
		if seen[a.ID] {
			return errors.New("protocol: duplicate app id")
		}
		seen[a.ID] = true
		if future {
			continue
		}
		out = append(out, a)
	}
	clear(l.Apps[len(out):])
	l.Apps = out
	if l.Apps == nil {
		l.Apps = []App{}
	}
	return nil
}

// DecodeAppList は一覧の JSON を、配列の要素を 1 つずつ読みながら AppList にする（Clean はしない）。
// 要素がオブジェクトでないもの・MaxAppListItems を超えるものはその場で誤り。"apps" 以外の項目は読み飛ばす。
func DecodeAppList(body []byte) (AppList, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return AppList{}, errors.New("protocol: app list is not an object")
	}
	var l AppList
	found := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return AppList{}, errors.New("protocol: bad json")
		}
		k, _ := t.(string)
		if k != "apps" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return AppList{}, errors.New("protocol: bad json")
			}
			continue
		}
		if found {
			return AppList{}, errors.New("protocol: duplicate apps")
		}
		found = true
		as, err := decodeObjects[App](dec, MaxAppListItems, "apps")
		if err != nil {
			return AppList{}, err
		}
		l.Apps = as
	}
	if err := endObject(dec); err != nil {
		return AppList{}, err
	}
	if l.Apps == nil {
		l.Apps = []App{}
	}
	return l, nil
}

// MarshalAppList は一覧を JSON にし、max バイトを超えるなら後ろの項目から落として収める（MarshalVideoList と同じ）。
func MarshalAppList(l AppList, max int) (out []byte, dropped int, err error) {
	const head, tail = `{"apps":[`, `]}`
	items := make([][]byte, 0, len(l.Apps))
	size := len(head) + len(tail)
	for i := range l.Apps {
		b, err := json.Marshal(l.Apps[i])
		if err != nil {
			return nil, 0, err
		}
		add := len(b)
		if len(items) > 0 {
			add++
		}
		if size+add > max {
			dropped = len(l.Apps) - i
			break
		}
		size += add
		items = append(items, b)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, head...)
	for i, b := range items {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, b...)
	}
	buf = append(buf, tail...)
	return buf, dropped, nil
}
