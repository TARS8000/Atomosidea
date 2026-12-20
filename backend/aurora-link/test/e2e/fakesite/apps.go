package main

// ゲーム・静的サイト（Docs/AuroraLink.md 4.13.11）。本物の Atomosidea と同じパス・同じ形で返す：
//
//	GET /api/games?q=&aurora=1              一覧（game-upload-api と同じ形。匿名なので公開・チームなしだけ、50 件まで。
//	                                        aurora=1 なら印（aurora_share）の付いたものだけ）
//	GET /api/games/{id}                     詳細（匿名：チームのものは 403、公開でないものは 404）
//	GET /api/static-sites?q=                一覧（static-site-upload-api と同じ形。件数の上限なし）
//	GET /api/static-sites/{id}              詳細（匿名：公開・チームなし以外は 404）
//	GET /games/thumbnails/{name}            サムネイル
//	GET /static-sites/thumbnails/{name}     サムネイル
//	GET /{path}（Host "<id>.<なにか>"）     ファイル（nginx の server 1 の代わり：ゲームを先に、無ければ静的サイト。
//	                                        本物と同じく公開でないもののファイルも返す。公開かは core が確かめる）
//
// ゲームのファイルは Unity の WebGL のビルドの形（Build/*.gz は game-worker と同じく Content-Encoding: gzip）。

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	appGame = "game"
	appSite = "site"

	statusPrivate = "private"
)

// appHostLabelRe は nginx の server 1 が受ける名前の先頭（<10 文字の ID>.）。
var appHostLabelRe = regexp.MustCompile(`^[a-z0-9]{10}$`)

// siteApp は 1 つのゲームか静的サイトと、そのファイル一式。
type siteApp struct {
	Slot   string
	Kind   string // "game" | "site"
	ID     string
	Title  string
	Desc   string
	Status string
	Team   string
	Thumb  bool
	// Entry は静的サイトの entry_point_path（ゲームは index.html 固定）
	Entry     string
	CreatedAt time.Time
	// ゲームの元の大きさと表示の位置
	NativeW, NativeH int
	Scale            float64
	OffsetX, OffsetY int
	// ExpectPublic は相手の鯖に見えてよいもの（公開・チームなし・起動時の印あり）、ExpectListed は相手の鯖の一覧に出るもの
	// （それに加えて入口の形が正しい）
	ExpectPublic bool
	ExpectListed bool
	Files        map[string]*file
}

// anonymous は匿名に見えるもの（公開・チームなし。印は問わない）。
func (a *siteApp) anonymous() bool { return a.Status == statusPublic && a.Team == "" }

func appID(name, slot string) string { return videoID(name, "app/"+slot) }

func (a *siteApp) thumbnailURL() string {
	if !a.Thumb {
		return ""
	}
	if a.Kind == appGame {
		return "/games/thumbnails/" + a.ID + ".png"
	}
	return "/static-sites/thumbnails/" + a.ID + ".png"
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// gameJSON は game-upload-api の Game と同じ形（外に出してはいけない項目も入れる：core が落とすかを見る）。
type gameJSON struct {
	ID                string    `json:"id"`
	Title             string    `json:"title"`
	Description       string    `json:"description"`
	UploaderID        string    `json:"uploader_id"`
	GameURL           string    `json:"game_url"`
	ThumbnailURL      string    `json:"thumbnail_url"`
	Status            string    `json:"status"`
	ProcessingDetails string    `json:"processing_details"`
	TeamID            *string   `json:"team_id"`
	Scale             float64   `json:"scale"`
	OffsetX           int       `json:"offset_x"`
	OffsetY           int       `json:"offset_y"`
	NativeWidth       int       `json:"native_width"`
	NativeHeight      int       `json:"native_height"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	AuroraShare       bool      `json:"aurora_share"`
}

// staticSiteJSON は static-site-upload-api の StaticSite と同じ形。
type staticSiteJSON struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	Title          string    `json:"title"`
	Description    string    `json:"description"`
	MinioPath      string    `json:"minio_path"`
	EntryPointPath string    `json:"entry_point_path"`
	ThumbnailURL   *string   `json:"thumbnail_url"`
	Status         string    `json:"status"`
	TeamID         *string   `json:"team_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	AuroraShare    bool      `json:"aurora_share"`
}

func (a *siteApp) json(share bool) any {
	if a.Kind == appGame {
		return gameJSON{
			ID: a.ID, Title: a.Title, Description: a.Desc, UploaderID: "00000000-0000-4000-8000-000000000001",
			GameURL: "/games/" + a.ID + "/index.html", ThumbnailURL: a.thumbnailURL(), Status: a.Status,
			ProcessingDetails: "internal: minio games/" + a.ID, TeamID: strp(a.Team), Scale: a.Scale,
			OffsetX: a.OffsetX, OffsetY: a.OffsetY, NativeWidth: a.NativeW, NativeHeight: a.NativeH,
			CreatedAt: a.CreatedAt, UpdatedAt: a.CreatedAt, AuroraShare: share,
		}
	}
	return staticSiteJSON{
		ID: a.ID, UserID: "00000000-0000-4000-8000-000000000001", Title: a.Title, Description: a.Desc,
		MinioPath: "static-sites/" + a.ID + "/", EntryPointPath: a.Entry, ThumbnailURL: strp(a.thumbnailURL()),
		Status: a.Status, TeamID: strp(a.Team), CreatedAt: a.CreatedAt, UpdatedAt: a.CreatedAt, AuroraShare: share,
	}
}

func rawFile(contentType string, b []byte) *file {
	return &file{contentType: contentType, data: b, size: int64(len(b))}
}

// gzFile は game-worker が置く圧縮したファイル（Content-Encoding: gzip）。gzip は決まったバイト列にする。
func gzFile(contentType string, plain []byte) *file {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		panic(err)
	}
	_, _ = zw.Write(plain)
	if err := zw.Close(); err != nil {
		panic(err) // メモリへの書き込みなので起きない
	}
	f := rawFile(contentType, buf.Bytes())
	f.encoding = "gzip"
	return f
}

func randBytes(seed string, n int) []byte {
	b := make([]byte, n)
	stream(b, seed)
	return b
}

func photoJPEG(seed string) []byte {
	sum := randBytes("fakesite/jpeg/"+seed, 3)
	img := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 48; x++ {
			img.Set(x, y, color.RGBA{R: sum[0] ^ byte(x*5), G: sum[1] ^ byte(y*8), B: sum[2], A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// unityFiles は Unity の WebGL のビルドの形のファイル一式。
func unityFiles(name, id string) map[string]*file {
	seed := "fakesite/app/" + name + "/" + id + "/"
	wasm := append([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}, randBytes(seed+"wasm", 4096)...)
	html := fmt.Sprintf(`<!DOCTYPE html>
<html lang="ja"><head><meta charset="utf-8"><title>%s game</title>
<link rel="stylesheet" href="style.css"></head>
<body><canvas id="unity-canvas" width="960" height="600"></canvas>
<script src="Build/game.loader.js"></script><script src="main.js"></script></body></html>
`, name)
	return map[string]*file{
		"index.html":                 rawFile("text/html", []byte(html)),
		"main.js":                    rawFile("application/javascript", []byte("createUnityInstance(document.querySelector('#unity-canvas'), {dataUrl: 'Build/game.data.gz', frameworkUrl: 'Build/game.framework.js.gz', codeUrl: 'Build/game.wasm.gz'});\n")),
		"style.css":                  rawFile("text/css", []byte("body{margin:0;background:#000}canvas{width:100%;height:100%}\n")),
		"Build/game.loader.js":       rawFile("application/javascript", []byte("function createUnityInstance(c, cfg){ return fetch(cfg.codeUrl).then(r => r.arrayBuffer()); }\n")),
		"Build/game.framework.js.gz": gzFile("application/javascript", []byte("var unityFramework = function(Module){ Module.ready = true; };\n")),
		"Build/game.wasm.gz":         gzFile("application/wasm", wasm),
		"Build/game.data.gz":         gzFile("application/octet-stream", randBytes(seed+"data.gz", 32<<10)),
		"Build/game.data":            rawFile("application/octet-stream", randBytes(seed+"data", 64<<10)),
		"TemplateData/logo.png":      rawFile("image/png", thumbnailPNG(name+"/logo/"+id)),
		"sound.ogg":                  rawFile("audio/ogg", append([]byte("OggS\x00\x02"), randBytes(seed+"ogg", 2048)...)),
	}
}

// staticFiles は静的サイトのファイル一式（fake.png は中身が HTML：外に出してはいけない）。
func staticFiles(name, id string) map[string]*file {
	seed := "fakesite/app/" + name + "/" + id + "/"
	return map[string]*file{
		"index.html":     rawFile("text/html", []byte("<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>"+name+" site</title></head><body><h1>"+name+"</h1><a href=\"docs/page.html\">docs</a><img src=\"img/photo.jpg\"></body></html>\n")),
		"docs/page.html": rawFile("text/html", []byte("<!DOCTYPE html><html><body><p>page of "+name+"</p><a href=\"../index.html\">top</a></body></html>\n")),
		"img/photo.jpg":  rawFile("image/jpeg", photoJPEG(seed)),
		"font.woff2":     rawFile("font/woff2", append([]byte("wOF2\x00\x01\x00\x00"), randBytes(seed+"woff2", 1024)...)),
		"data.json":      rawFile("application/json", []byte(`{"site":"`+name+`","items":[1,2,3]}`+"\n")),
		"readme.txt":     rawFile("text/plain", []byte("readme of "+name+"\n")),
		"fake.png":       rawFile("image/png", []byte("<!DOCTYPE html><html><body><script>alert(document.domain)</script></body></html>\n")),
	}
}

type appDef struct {
	slot, kind, title, desc, status, team, entry string
	thumb                                        bool
	noShare                                      bool // 公開だが印（aurora_share）が無い
	age                                          time.Duration
}

// newApps は FAKESITE_MODE が normal の鯖のゲーム・静的サイト（evil の鯖は持たない）。
func (s *site) newApps() {
	s.appsByID = map[string]*siteApp{}
	if s.mode != modeNormal {
		return
	}
	n := s.name
	defs := []appDef{
		{slot: "gpub", kind: appGame, title: n + " 公開ゲーム", desc: n + " の Unity のゲームです。", status: statusPublic, thumb: true, age: time.Hour},
		{slot: "gpriv", kind: appGame, title: n + " 非公開のゲーム", desc: "非公開", status: statusPrivate, thumb: true, age: 2 * time.Hour},
		{slot: "gteam", kind: appGame, title: n + " チームのゲーム", desc: "チームだけ", status: statusPublic, team: teamID, thumb: true, age: 3 * time.Hour},
		{slot: "spub", kind: appSite, title: n + " 公開サイト", desc: n + " の静的サイトです。", status: statusPublic, entry: "index.html", thumb: true, age: 90 * time.Minute},
		{slot: "spriv", kind: appSite, title: n + " 非公開のサイト", desc: "非公開", status: statusPrivate, entry: "index.html", age: 4 * time.Hour},
		{slot: "steam", kind: appSite, title: n + " チームのサイト", desc: "チームだけ", status: statusPublic, team: teamID, entry: "index.html", age: 5 * time.Hour},
		// 公開だが入口が外に出せない形（core の export が一覧から落とす）
		{slot: "sbadentry", kind: appSite, title: n + " 入口が php のサイト", desc: "", status: statusPublic, entry: "start.php", age: 6 * time.Hour},
		// 公開だが印が無い（相手の鯖には出ない）
		{slot: "gnoshare", kind: appGame, title: n + " 見せないゲーム", desc: "印なし", status: statusPublic, thumb: true, age: 7 * time.Hour, noShare: true},
		{slot: "snoshare", kind: appSite, title: n + " 見せないサイト", desc: "印なし", status: statusPublic, entry: "index.html", thumb: true, age: 8 * time.Hour, noShare: true},
	}
	for _, d := range defs {
		a := &siteApp{
			Slot: d.slot, Kind: d.kind, ID: appID(n, d.slot), Title: d.title, Desc: d.desc, Status: d.status,
			Team: d.team, Thumb: d.thumb, Entry: d.entry, CreatedAt: baseTime.Add(-d.age),
		}
		a.ExpectPublic = a.anonymous() && !d.noShare
		if d.noShare {
			s.share.set(a.Kind, a.ID, false)
		}
		a.ExpectListed = a.ExpectPublic && d.entry != "start.php"
		if a.Kind == appGame {
			a.Entry = "index.html"
			a.NativeW, a.NativeH, a.Scale, a.OffsetX, a.OffsetY = 960, 600, 0.8, -12, 4
			a.Files = unityFiles(n, a.ID)
		} else {
			a.Files = staticFiles(n, a.ID)
		}
		if a.Thumb {
			s.thumbs["app:"+a.ID] = rawFile("image/png", thumbnailPNG(n+"/app/"+a.ID))
		}
		s.apps = append(s.apps, a)
		s.appsByID[a.ID] = a
	}
	sort.SliceStable(s.apps, func(i, j int) bool { return s.apps[i].CreatedAt.After(s.apps[j].CreatedAt) })
}

func (s *site) handleAppList(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lq := strings.ToLower(r.URL.Query().Get("q"))
		only := wantsShared(r)
		out := []any{}
		for _, a := range s.apps {
			// 本物の一覧（匿名）は公開・チームなしだけ。ゲームは 50 件まで、サイトは上限なし
			if a.Kind != kind || !a.anonymous() {
				continue
			}
			share := s.share.shared(a.Kind, a.ID)
			if only && !share {
				continue
			}
			if lq != "" && !strings.Contains(strings.ToLower(a.Title), lq) {
				continue
			}
			out = append(out, a.json(share))
			if kind == appGame && len(out) == 50 {
				break
			}
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *site) handleAppDetail(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := s.appsByID[r.PathValue("id")]
		if a == nil || a.Kind != kind {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if !isAdmin(r) {
			// 本物と同じ：ゲームはチームのものを 403、ほかの公開でないものは 404
			if kind == appGame && a.Team != "" {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			if !a.anonymous() {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
		}
		writeJSON(w, http.StatusOK, a.json(s.share.shared(a.Kind, a.ID)))
	}
}

func (s *site) handleAppThumb(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(r.PathValue("name"), ".png")
		a := s.appsByID[id]
		f := s.thumbs["app:"+id]
		if !ok || a == nil || a.Kind != kind || f == nil {
			minioNotFound(w)
			return
		}
		serveFile(w, r, f)
	}
}

// appHostID は Host が "<10 文字の ID>.<なにか>" ならその ID（nginx の server 1 に当たる名前）。
func appHostID(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, rest, ok := strings.Cut(host, ".")
	if !ok || rest == "" || !appHostLabelRe.MatchString(label) {
		return "", false
	}
	return label, true
}

// serveAppHost は nginx の server 1 の代わり（MinIO の games/<id>/ を先に、無ければ static-sites/<id>/）。
func (s *site) serveAppHost(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" || strings.HasSuffix(p, "/") {
		p += "index.html"
	}
	a := s.appsByID[id]
	if a == nil {
		minioNotFound(w)
		return
	}
	f := a.Files[p]
	if f == nil {
		minioNotFound(w)
		return
	}
	serveFile(w, r, f)
}
