// fakesite は通し試験用の偽の Atomosidea（frontend の nginx の代わり）。標準ライブラリだけで書く。
//
// 返すもの（本物と同じパス・同じ形）：
//
//	GET /api/videos?q=&aurora=1            一覧（video-worker と同じ形。本物と同じく公開・チームなしだけ。
//	                                       aurora=1 なら印（aurora_share）の付いたものだけ）
//	GET /api/videos/{id}                   詳細（匿名と同じ扱い：公開・チームなし以外は 404）
//	GET /api/videos/{id}/stream/{path...}  HLS（本物の nginx → MinIO と同じく、公開でない動画のものも返す）
//	GET /videos/thumbnails/{name}          サムネイル
//	GET /api/games・/api/static-sites ...  ゲーム・静的サイト（apps.go）
//	GET /api/teams ...                     チーム（team-service。teams.go）
//	GET /api/music ...                     音楽（music-api。music.go）
//	GET /_test/aurora-share?...            試験だけの入口：ほかの鯖に見せる印を付け外しする（share.go）
//	GET /api/auth/me                       "Bearer admin-token"・"Bearer second-admin-token" → 管理者、
//	                                       "Bearer user-token" → 一般、ほかは 401
//	GET /healthz                           ヘルスチェック
//
// 中身は起動時に環境変数から決まった形で作る（同じ名前なら毎回同じ ID・同じバイト列）。
//
//	FAKESITE_NAME    鯖の名前（動画 ID の元にもなる）。既定 "fakesite"
//	FAKESITE_MODE    "normal"（既定）か "evil"（受け取る側を試す細工した中身）
//	FAKESITE_LISTEN  待ち受け。既定 ":8080"
//
// サブコマンド：serve（既定）/ healthcheck / manifest（全部の動画とファイルのハッシュを JSON で出す）/
// fetch [-H "K: V"]... <URL>（イメージにシェルも curl も無いので、試験から中身を確かめるのに使う）。
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	modeNormal = "normal"
	modeEvil   = "evil"

	// 本物の Atomosidea の状態（video-upload-api の Status*）
	statusPublic      = "public"
	statusProcessing  = "processing"
	statusQuarantined = "quarantined"

	tsPacket = 188
	// bigSegmentPackets は細工した巨大なセグメントの大きさ（約 70 MiB。protocol.MaxSegmentBytes の 64 MiB を超える）
	bigSegmentPackets = 390430

	// 偽のトークン（試験だけで使う）
	adminToken          = "Bearer admin-token"
	userToken           = "Bearer user-token"
	suspendedAdminToken = "Bearer suspended-admin-token"
	// secondAdminToken は e2e 13c だけが使う管理者のトークン（core がまだ確かめたことのないトークンで、
	// ほかの送信元の洪水の最中でも管理者が入れるかを見る）。公開 API の扱いは一般の利用者と同じ
	secondAdminToken = "Bearer second-admin-token"

	teamID = "0f8fad5b-d9cb-469f-a165-70867728950e"
)

// baseTime は動画の作成時刻の基準（決まった値にして、manifest と serve で同じ中身にする）。
var baseTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// siteVideo は video-worker の Video と同じ形（JSON の名前も同じ）。
type siteVideo struct {
	ID                string    `json:"id"`
	Title             string    `json:"title"`
	Description       string    `json:"description"`
	Filename          string    `json:"filename"`
	ThumbnailPath     string    `json:"thumbnail_path"`
	UploaderID        string    `json:"uploader_id"`
	UploaderName      string    `json:"uploader_name"`
	TeamID            string    `json:"team_id"`
	Status            string    `json:"status"`
	ProcessingDetails string    `json:"processing_details"`
	CreatedAt         time.Time `json:"created_at"`
	AuroraShare       bool      `json:"aurora_share"`
}

// file は配る 1 つのファイル。gen があれば中身をその場で作って流す（巨大なセグメント）。
type file struct {
	contentType string
	// encoding は Content-Encoding（game-worker が .gz に付ける "gzip"。空なら付けない）
	encoding string
	data     []byte
	size     int64
	gen      func(w io.Writer) error
}

func (f *file) hash() (string, int64, error) {
	h := sha256.New()
	if f.gen != nil {
		cw := &countWriter{w: h}
		if err := f.gen(cw); err != nil {
			return "", 0, err
		}
		return hex.EncodeToString(h.Sum(nil)), cw.n, nil
	}
	h.Write(f.data)
	return hex.EncodeToString(h.Sum(nil)), int64(len(f.data)), nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// video は 1 本の動画と、そのファイル一式。
type video struct {
	Slot         string
	Meta         siteVideo
	Listed       bool             // 一覧に出す（本物は公開・チームなしだけ。evil は嘘の項目も混ぜる）
	DetailOK     bool             // 匿名の詳細で 200 を返す（evil は嘘をつくことがある）
	ExpectPublic bool             // 本当に「公開・チームなし」で印（aurora_share）も付いているか（相手の鯖に見えてよいか）
	Attack       string           // evil の細工の説明（試験の表示用）
	DetailStatus int              // 0 でなければ、詳細がいつもこのステータスを返す（壊れた鯖・混んだ nginx の代わり）
	Files        map[string]*file // HLS のパス（"playlist.m3u8", "360p/segment000.ts" など）→ 中身
}

type site struct {
	name   string
	mode   string
	videos []*video // 新しい順
	byID   map[string]*video
	thumbs map[string]*file // サムネイルの名前 → 中身（アプリのものは "app:<ID>"）
	// apps はゲーム・静的サイト（新しい順。apps.go）
	apps     []*siteApp
	appsByID map[string]*siteApp
	// teams はチーム（新しい順。teams.go）
	teams        []*siteTeam
	teamsByToken map[string]*siteTeam
	// music は曲（新しい順。music.go）
	music     []*siteMusic
	musicByID map[string]*siteMusic
	// share はほかの鯖に見せる印の今の値（share.go）
	share shareState
}

// videoID は名前と枠から決まった動画 ID（[0-9a-f]{10}、本物の ^[a-z0-9]{10}$ に合う）を作る。
func videoID(name, slot string) string {
	sum := sha256.Sum256([]byte("fakesite/v1/" + name + "/" + slot))
	return hex.EncodeToString(sum[:])[:10]
}

// stream は seed から決まった疑似乱数のバイト列で b を埋める（SHA-256 のカウンター方式）。
func stream(b []byte, seed string) {
	h0 := sha256.Sum256([]byte(seed))
	var ctr [8]byte
	for off, n := 0, uint64(0); off < len(b); n++ {
		binary.BigEndian.PutUint64(ctr[:], n)
		h := sha256.New()
		h.Write(h0[:])
		h.Write(ctr[:])
		off += copy(b[off:], h.Sum(nil))
	}
}

// tsSegment は 188 バイトごとに同期バイト 0x47 がある MPEG-TS の形のバイト列を作る。
func tsSegment(seed string, packets int) []byte {
	b := make([]byte, tsPacket*packets)
	stream(b, seed)
	for i := 0; i < len(b); i += tsPacket {
		b[i] = 0x47
		b[i+1] = 0x41 // PUSI + PID 0x100 の上位（それらしく見せるだけ）
		b[i+2] = 0x00
		b[i+3] = 0x10 | byte(i/tsPacket)&0x0f
	}
	return b
}

// thumbnailPNG は小さな正しい PNG（64x36 のグラデーション）を作る。
func thumbnailPNG(seed string) []byte {
	sum := sha256.Sum256([]byte("fakesite/thumb/" + seed))
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: sum[0] ^ byte(x*4), G: sum[1] ^ byte(y*7), B: sum[2], A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err) // メモリへの書き込みなので起きない
	}
	return buf.Bytes()
}

const masterPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=896000,RESOLUTION=640x360\n360p/playlist.m3u8\n"

// mediaPlaylist は ffmpeg の -f hls -hls_playlist_type vod が書く形。
const mediaPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
	"#EXTINF:10.000000,\nsegment000.ts\n#EXTINF:10.000000,\nsegment001.ts\n#EXTINF:3.336667,\nsegment002.ts\n#EXT-X-ENDLIST\n"

var segmentPackets = []int{120, 160, 64}

func m3u8(s string) *file {
	return &file{contentType: "application/vnd.apple.mpegurl", data: []byte(s), size: int64(len(s))}
}

func ts(b []byte) *file { return &file{contentType: "video/mp2t", data: b, size: int64(len(b))} }

// normalHLS は本物の形の HLS 一式（マスター・360p・セグメント 3 つ）。
func normalHLS(name, id string) map[string]*file {
	files := map[string]*file{
		"playlist.m3u8":      m3u8(masterPlaylist),
		"360p/playlist.m3u8": m3u8(mediaPlaylist),
	}
	for i, n := range segmentPackets {
		p := fmt.Sprintf("360p/segment%03d.ts", i)
		files[p] = ts(tsSegment("fakesite/ts/"+name+"/"+id+"/"+p, n))
	}
	return files
}

// bigSegment は同期バイトの正しい TS の形で約 70 MiB を流す（Content-Length は付けない）。
func bigSegment(seed string) *file {
	chunk := tsSegment(seed, 1024)
	total := int64(bigSegmentPackets) * tsPacket
	return &file{
		contentType: "video/mp2t",
		size:        total,
		gen: func(w io.Writer) error {
			for left := total; left > 0; {
				n := int64(len(chunk))
				if n > left {
					n = left
				}
				if _, err := w.Write(chunk[:n]); err != nil {
					return err
				}
				left -= n
			}
			return nil
		},
	}
}

type slotDef struct {
	slot     string
	title    string
	desc     string
	status   string
	team     string
	details  string
	thumb    bool
	age      time.Duration
	listed   *bool // nil なら本物と同じ（公開・チームなし）
	detailOK *bool // nil なら本物と同じ
	attack   string
	detailSt int  // 0 でなければ詳細がこのステータスを返す
	noShare  bool // 公開だが印（aurora_share）が無い
}

func boolp(b bool) *bool { return &b }

func newSite(name, mode string) (*site, error) {
	if mode == "" {
		mode = modeNormal
	}
	if mode != modeNormal && mode != modeEvil {
		return nil, fmt.Errorf("unknown FAKESITE_MODE %q", mode)
	}
	if name == "" || len(name) > 64 {
		return nil, errors.New("FAKESITE_NAME must be 1..64 bytes")
	}
	s := &site{name: name, mode: mode, byID: map[string]*video{}, thumbs: map[string]*file{}}

	var defs []slotDef
	if mode == modeNormal {
		defs = []slotDef{
			{slot: "pub1", title: name + " 公開動画 1", desc: name + " の公開動画です。\n二行目。", status: statusPublic, thumb: true, age: time.Hour},
			{slot: "pub2", title: name + " public video 2", desc: "", status: statusPublic, thumb: false, age: 2 * time.Hour},
			{slot: "sunset", title: name + " 夕焼けの海", desc: "検索の試験用", status: statusPublic, thumb: true, age: 3 * time.Hour},
			{slot: "proc", title: name + " 変換中の動画", desc: "非公開", status: statusProcessing, details: "動画を変換中（360p）...", thumb: false, age: 10 * time.Minute},
			{slot: "quar", title: name + " 隔離された動画", desc: "非公開", status: statusQuarantined, thumb: true, age: 20 * time.Minute},
			{slot: "team", title: name + " チーム限定の動画", desc: "チームだけ", status: statusPublic, team: teamID, thumb: true, age: 30 * time.Minute},
			{slot: "noshare", title: name + " 見せない動画", desc: "公開だが印なし", status: statusPublic, thumb: true, age: 4 * time.Hour, noShare: true},
		}
	} else {
		bidiTitle := "\u202Etxt.exe\u202C " + name + " 正しい題\x07\x00 <script>alert(1)</script> \u200B\u2066隠し\u2069\u200F\uFEFF"
		longDesc := strings.Repeat("長い説明\r\n\u202E\x1b[31m", 2500) // 20000 文字（上限 5000）
		defs = []slotDef{
			{slot: "bidi", title: bidiTitle, desc: longDesc, status: statusPublic, thumb: true, age: time.Hour, attack: "bidi/control characters in title and description, over-long description"},
			{slot: "abs", title: "absolute url", status: statusPublic, thumb: true, age: 2 * time.Hour, attack: "master playlist with an absolute URL"},
			{slot: "trv", title: "traversal uri", status: statusPublic, thumb: true, age: 3 * time.Hour, attack: "master playlist with ../ URI"},
			{slot: "key", title: "ext-x-key", status: statusPublic, thumb: true, age: 4 * time.Hour, attack: "media playlist with EXT-X-KEY"},
			{slot: "html", title: "html segment", status: statusPublic, thumb: true, age: 5 * time.Hour, attack: "segment000.ts is HTML"},
			{slot: "svg", title: "svg thumbnail", status: statusPublic, thumb: true, age: 6 * time.Hour, attack: "thumbnail is SVG with script (served as image/png)"},
			{slot: "big", title: "huge segment", status: statusPublic, thumb: true, age: 7 * time.Hour, attack: "segment000.ts is ~70 MiB (streamed, no Content-Length)"},
			{slot: "thumbtrv", title: "thumbnail path traversal", status: statusPublic, thumb: false, age: 8 * time.Hour, attack: "thumbnail_path is /videos/thumbnails/.."},
			// 一覧・詳細で嘘をつく（core が status と team_id を確かめ直すかを試す）
			{slot: "team", title: "team video (lie)", status: statusPublic, team: teamID, thumb: true, age: 9 * time.Hour, listed: boolp(true), detailOK: boolp(true), attack: "team video listed and detail returned anonymously"},
			{slot: "proc", title: "processing video (lie)", status: statusProcessing, details: "internal detail", thumb: true, age: 10 * time.Hour, listed: boolp(true), detailOK: boolp(true), attack: "processing video listed and detail returned anonymously"},
			// 壊れた鯖（500）と混んだ nginx（limit_req の 429）。相手の edge は 500 由来の 502 は点数にし、
			// 429 由来の 503 busy は点数にしない（負荷を不正に見せない）
			{slot: "e500", title: "broken detail", status: statusPublic, thumb: false, age: 11 * time.Hour, attack: "detail answers 500 (broken site)", detailSt: http.StatusInternalServerError},
			{slot: "busy", title: "busy detail", status: statusPublic, thumb: false, age: 12 * time.Hour, attack: "detail answers 429 (nginx per-IP limit)", detailSt: http.StatusTooManyRequests},
		}
	}

	for _, d := range defs {
		id := videoID(name, d.slot)
		public := d.status == statusPublic && d.team == ""
		v := &video{
			Slot:         d.slot,
			Listed:       public,
			DetailOK:     public,
			ExpectPublic: public && !d.noShare,
			Attack:       d.attack,
			DetailStatus: d.detailSt,
			Meta: siteVideo{
				ID:                id,
				Title:             d.title,
				Description:       d.desc,
				Filename:          d.slot + ".mp4",
				UploaderID:        "00000000-0000-4000-8000-000000000001",
				UploaderName:      "Unknown User",
				TeamID:            d.team,
				Status:            d.status,
				ProcessingDetails: d.details,
				CreatedAt:         baseTime.Add(-d.age),
			},
			Files: normalHLS(name, id),
		}
		if d.listed != nil {
			v.Listed = *d.listed
		}
		if d.detailOK != nil {
			v.DetailOK = *d.detailOK
		}
		if d.thumb {
			v.Meta.ThumbnailPath = "/videos/thumbnails/" + id
			s.thumbs[id] = &file{contentType: "image/png", data: thumbnailPNG(name + "/" + id)}
			s.thumbs[id].size = int64(len(s.thumbs[id].data))
		}
		switch d.slot {
		case "abs":
			v.Files["playlist.m3u8"] = m3u8("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=896000,RESOLUTION=640x360\nhttps://evil.example/360p/playlist.m3u8\n")
		case "trv":
			v.Files["playlist.m3u8"] = m3u8("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=896000,RESOLUTION=640x360\n../../../../etc/passwd\n")
		case "key":
			v.Files["360p/playlist.m3u8"] = m3u8("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n" +
				"#EXT-X-KEY:METHOD=AES-128,URI=\"https://evil.example/key\"\n#EXTINF:10.000000,\nsegment000.ts\n#EXT-X-ENDLIST\n")
		case "html":
			h := []byte("<!DOCTYPE html><html><body><script>alert(document.cookie)</script></body></html>\n")
			v.Files["360p/segment000.ts"] = &file{contentType: "video/mp2t", data: h, size: int64(len(h))}
		case "svg":
			svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><script>alert(1)</script><rect width="64" height="36" fill="red"/></svg>`)
			s.thumbs[id] = &file{contentType: "image/png", data: svg, size: int64(len(svg))}
		case "big":
			v.Files["360p/segment000.ts"] = bigSegment("fakesite/big/" + name + "/" + id)
		case "thumbtrv":
			v.Meta.ThumbnailPath = "/videos/thumbnails/.."
		}
		if d.noShare {
			s.share.set("video", id, false)
		}
		s.videos = append(s.videos, v)
		s.byID[id] = v
	}
	sort.SliceStable(s.videos, func(i, j int) bool { return s.videos[i].Meta.CreatedAt.After(s.videos[j].Meta.CreatedAt) })
	s.newApps()
	s.newTeams()
	s.newMusic()
	return s, nil
}

// ---- HTTP ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func serveFile(w http.ResponseWriter, r *http.Request, f *file) {
	w.Header().Set("Content-Type", f.contentType)
	if f.encoding != "" {
		w.Header().Set("Content-Encoding", f.encoding)
	}
	if f.gen != nil {
		// 長さを言わずに流す（chunked）。受け取る側が途中で上限を確かめるかを試す
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = f.gen(w)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(f.data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(f.data)
	}
}

// minioNotFound は MinIO の 404 と同じような XML を返す。
func minioNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
}

func (s *site) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if len(q) > 400 {
		q = q[:400]
	}
	lq := strings.ToLower(q)
	only := wantsShared(r)
	out := []siteVideo{}
	for _, v := range s.videos {
		if !v.Listed {
			continue // 本物の一覧は管理者でも公開・チームなしだけ
		}
		m := v.Meta
		m.AuroraShare = s.share.shared("video", m.ID)
		if only && !m.AuroraShare {
			continue
		}
		if lq != "" && !strings.Contains(strings.ToLower(m.Title), lq) {
			continue
		}
		out = append(out, m)
		if len(out) == 50 {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func isAdmin(r *http.Request) bool { return r.Header.Get("Authorization") == adminToken }

func (s *site) handleDetail(w http.ResponseWriter, r *http.Request) {
	v := s.byID[r.PathValue("id")]
	// 本物と同じく、管理者（のトークン）なら公開でなくても見える。core が利用者のトークンを
	// 公開 API に付けてしまうと非公開の動画が漏れるので、試験はログの "auth" でそれも確かめる
	if v == nil || (!v.DetailOK && !isAdmin(r)) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Video not found"})
		return
	}
	if v.DetailStatus != 0 {
		if v.DetailStatus == http.StatusTooManyRequests {
			// nginx の limit_req_status 429 と同じ形（HTML）
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(v.DetailStatus)
			_, _ = io.WriteString(w, "<html><head><title>429 Too Many Requests</title></head><body></body></html>\n")
			return
		}
		writeJSON(w, v.DetailStatus, map[string]string{"error": "Internal server error"})
		return
	}
	m := v.Meta
	m.AuroraShare = s.share.shared("video", m.ID)
	if !isAdmin(r) {
		m.ProcessingDetails = ""
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *site) handleStream(w http.ResponseWriter, r *http.Request) {
	v := s.byID[r.PathValue("id")]
	if v == nil {
		minioNotFound(w)
		return
	}
	f := v.Files[r.PathValue("path")]
	if f == nil {
		minioNotFound(w)
		return
	}
	serveFile(w, r, f)
}

func (s *site) handleThumb(w http.ResponseWriter, r *http.Request) {
	f := s.thumbs[r.PathValue("name")]
	if f == nil {
		minioNotFound(w)
		return
	}
	serveFile(w, r, f)
}

func handleMe(w http.ResponseWriter, r *http.Request) {
	me := func(id, login string, admin bool, status string) map[string]any {
		return map[string]any{"id": id, "email": "", "login_id": login, "username": login, "provider": "local", "isAdmin": admin, "status": status}
	}
	switch r.Header.Get("Authorization") {
	case adminToken:
		writeJSON(w, http.StatusOK, me("00000000-0000-4000-8000-00000000a001", "admin", true, "active"))
	case userToken:
		writeJSON(w, http.StatusOK, me("00000000-0000-4000-8000-00000000b002", "user", false, "active"))
	case suspendedAdminToken:
		writeJSON(w, http.StatusOK, me("00000000-0000-4000-8000-00000000c003", "suspended", true, "suspended"))
	case secondAdminToken:
		writeJSON(w, http.StatusOK, me("00000000-0000-4000-8000-00000000d004", "admin2", true, "active"))
	default:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Authorization header required"})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code  int
	bytes int64
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += int64(n)
	return n, err
}

// logRequests は依頼を 1 行の JSON で記録する（試験が「core が非公開の動画の HLS を読みに来ていない」
// 「利用者のトークンを公開 API に付けていない」をログで確かめる）。
func logRequests(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		path := r.URL.EscapedPath()
		if len(path) > 300 {
			path = path[:300]
		}
		remote, _, _ := net.SplitHostPort(r.RemoteAddr)
		host := r.Host
		if len(host) > 100 {
			host = host[:100]
		}
		log.Info("request", "method", r.Method, "host", host, "path", path, "status", rec.code, "bytes", rec.bytes,
			"remote", remote, "auth", r.Header.Get("Authorization") != "", "cookie", r.Header.Get("Cookie") != "",
			"accept_encoding", r.Header.Get("Accept-Encoding"), "ms", time.Since(start).Milliseconds())
	})
}

func (s *site) handler(log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": s.name, "mode": s.mode})
	})
	mux.HandleFunc("GET /api/videos", s.handleList)
	mux.HandleFunc("GET /api/videos/{id}", s.handleDetail)
	mux.HandleFunc("GET /api/videos/{id}/stream/{path...}", s.handleStream)
	mux.HandleFunc("GET /videos/thumbnails/{name}", s.handleThumb)
	mux.HandleFunc("GET /api/auth/me", handleMe)
	mux.HandleFunc("GET /api/games", s.handleAppList(appGame))
	mux.HandleFunc("GET /api/games/{id}", s.handleAppDetail(appGame))
	mux.HandleFunc("GET /api/static-sites", s.handleAppList(appSite))
	mux.HandleFunc("GET /api/static-sites/{id}", s.handleAppDetail(appSite))
	mux.HandleFunc("GET /games/thumbnails/{name}", s.handleAppThumb(appGame))
	mux.HandleFunc("GET /static-sites/thumbnails/{name}", s.handleAppThumb(appSite))
	mux.HandleFunc("GET /api/teams", s.handleTeamList)
	mux.HandleFunc("GET /api/teams/mine", handleTeamsMine)
	mux.HandleFunc("GET /api/teams/{token}", s.handleTeamDetail)
	mux.HandleFunc("GET /api/teams/{token}/content", s.handleTeamContent)
	mux.HandleFunc("GET /api/music", s.handleMusicList)
	mux.HandleFunc("GET /api/music/{id}", s.handleMusicDetail)
	mux.HandleFunc("GET /api/music/{id}/stream/{path...}", s.handleMusicStream)
	mux.HandleFunc("GET /api/music/{id}/cover/{name}", s.handleMusicCover)
	mux.HandleFunc("GET /_test/aurora-share", s.handleShareToggle)
	return logRequests(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Host が "<10 文字の ID>.<なにか>" なら nginx の server 1（ゲーム・静的サイトのファイル）
		if id, ok := appHostID(r.Host); ok {
			s.serveAppHost(w, r, id)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

func listenAddr() string {
	if v := os.Getenv("FAKESITE_LISTEN"); v != "" {
		return v
	}
	return ":8080"
}

func runServe() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	s, err := newSite(os.Getenv("FAKESITE_NAME"), os.Getenv("FAKESITE_MODE"))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              listenAddr(),
		Handler:           s.handler(log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      10 * time.Minute, // 巨大なセグメントを流しきるため
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	ids := make([]string, 0, len(s.videos))
	for _, v := range s.videos {
		ids = append(ids, v.Slot+"="+v.Meta.ID)
	}
	log.Info("fakesite listening", "addr", srv.Addr, "name", s.name, "mode", s.mode, "videos", strings.Join(ids, ","))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

func runHealthcheck() error {
	addr := listenAddr()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %d", resp.StatusCode)
	}
	return nil
}

type manifestFile struct {
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Encoding    string `json:"encoding,omitempty"`
	Streamed    bool   `json:"streamed,omitempty"`
}

type manifestApp struct {
	Slot         string                  `json:"slot"`
	Kind         string                  `json:"kind"`
	ID           string                  `json:"id"`
	Title        string                  `json:"title"`
	Status       string                  `json:"status"`
	TeamID       string                  `json:"team_id"`
	Entry        string                  `json:"entry"`
	ThumbnailURL string                  `json:"thumbnail_url"`
	ExpectPublic bool                    `json:"expect_public"`
	ExpectListed bool                    `json:"expect_listed"`
	AuroraShare  bool                    `json:"aurora_share"`
	Files        map[string]manifestFile `json:"files"`
}

type manifestPost struct {
	ID         string    `json:"id"`
	AuthorID   string    `json:"author_id"`
	AuthorName string    `json:"author_name"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	CreatedAt  time.Time `json:"created_at"`
}

type manifestTeam struct {
	Slot        string         `json:"slot"`
	ID          string         `json:"id"`
	Token       string         `json:"token"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	IsPublic    bool           `json:"is_public"`
	CreatedBy   string         `json:"created_by"`
	CreatedAt   time.Time      `json:"created_at"`
	MemberCount int            `json:"member_count"`
	AuroraShare bool           `json:"aurora_share"`
	Email       string         `json:"email"`
	Posts       []manifestPost `json:"posts"`
}

type manifestVideo struct {
	Slot          string                  `json:"slot"`
	ID            string                  `json:"id"`
	Title         string                  `json:"title"`
	Status        string                  `json:"status"`
	TeamID        string                  `json:"team_id"`
	ThumbnailPath string                  `json:"thumbnail_path"`
	CreatedAt     time.Time               `json:"created_at"`
	Listed        bool                    `json:"listed"`
	DetailOK      bool                    `json:"detail_ok"`
	ExpectPublic  bool                    `json:"expect_public"`
	AuroraShare   bool                    `json:"aurora_share"`
	Attack        string                  `json:"attack,omitempty"`
	DetailStatus  int                     `json:"detail_status,omitempty"`
	Files         map[string]manifestFile `json:"files"`
	Thumbnail     *manifestFile           `json:"thumbnail,omitempty"`
}

// manifestMusic は 1 曲（expect_shared は相手の鯖に見えてよいもの：公開・チームなし・印あり）。
type manifestMusic struct {
	Slot            string                  `json:"slot"`
	ID              string                  `json:"id"`
	Title           string                  `json:"title"`
	Artist          string                  `json:"artist"`
	Description     string                  `json:"description"`
	Status          string                  `json:"status"`
	TeamID          string                  `json:"team_id"`
	CoverPath       string                  `json:"cover_path"`
	DurationSeconds float64                 `json:"duration_seconds"`
	CreatedAt       time.Time               `json:"created_at"`
	AuroraShare     bool                    `json:"aurora_share"`
	ExpectShared    bool                    `json:"expect_shared"`
	Files           map[string]manifestFile `json:"files"`
	Cover           *manifestFile           `json:"cover,omitempty"`
}

func runManifest() error {
	s, err := newSite(os.Getenv("FAKESITE_NAME"), os.Getenv("FAKESITE_MODE"))
	if err != nil {
		return err
	}
	out := struct {
		Name   string          `json:"name"`
		Mode   string          `json:"mode"`
		Videos []manifestVideo `json:"videos"`
		Apps   []manifestApp   `json:"apps"`
		Teams  []manifestTeam  `json:"teams"`
		Music  []manifestMusic `json:"music"`
	}{Name: s.name, Mode: s.mode, Apps: []manifestApp{}, Teams: []manifestTeam{}, Music: []manifestMusic{}}
	for _, v := range s.videos {
		mv := manifestVideo{
			Slot: v.Slot, ID: v.Meta.ID, Title: v.Meta.Title, Status: v.Meta.Status, TeamID: v.Meta.TeamID,
			ThumbnailPath: v.Meta.ThumbnailPath, CreatedAt: v.Meta.CreatedAt,
			Listed: v.Listed, DetailOK: v.DetailOK, ExpectPublic: v.ExpectPublic, Attack: v.Attack, DetailStatus: v.DetailStatus,
			AuroraShare: s.share.shared("video", v.Meta.ID),
			Files:       map[string]manifestFile{},
		}
		for p, f := range v.Files {
			sum, n, err := f.hash()
			if err != nil {
				return err
			}
			mv.Files[p] = manifestFile{Size: n, SHA256: sum, ContentType: f.contentType, Streamed: f.gen != nil}
		}
		if f := s.thumbs[v.Meta.ID]; f != nil {
			sum, n, err := f.hash()
			if err != nil {
				return err
			}
			mv.Thumbnail = &manifestFile{Size: n, SHA256: sum, ContentType: f.contentType}
		}
		out.Videos = append(out.Videos, mv)
	}
	for _, a := range s.apps {
		ma := manifestApp{Slot: a.Slot, Kind: a.Kind, ID: a.ID, Title: a.Title, Status: a.Status, TeamID: a.Team,
			Entry: a.Entry, ThumbnailURL: a.thumbnailURL(), ExpectPublic: a.ExpectPublic, ExpectListed: a.ExpectListed,
			AuroraShare: s.share.shared(a.Kind, a.ID),
			Files:       map[string]manifestFile{}}
		for p, f := range a.Files {
			sum, n, err := f.hash()
			if err != nil {
				return err
			}
			ma.Files[p] = manifestFile{Size: n, SHA256: sum, ContentType: f.contentType, Encoding: f.encoding}
		}
		out.Apps = append(out.Apps, ma)
	}
	for _, t := range s.teams {
		mt := manifestTeam{Slot: t.Slot, ID: t.ID, Token: t.Token, Name: t.Name, Description: t.Description, IsPublic: t.IsPublic,
			CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt, MemberCount: t.MemberCount, Email: teamOwnerEmail(s.name),
			AuroraShare: s.share.shared("team", t.Token),
			Posts:       []manifestPost{}}
		for _, p := range t.Posts {
			mt.Posts = append(mt.Posts, manifestPost{ID: p.ID, AuthorID: p.AuthorID, AuthorName: p.AuthorName, Title: p.Title,
				Body: p.Body, CreatedAt: p.CreatedAt})
		}
		out.Teams = append(out.Teams, mt)
	}
	for _, m := range s.music {
		mm := manifestMusic{Slot: m.Slot, ID: m.ID, Title: m.Title, Artist: m.Artist, Description: m.Desc, Status: m.Status,
			TeamID: m.Team, CoverPath: m.CoverPath, DurationSeconds: m.Duration, CreatedAt: m.CreatedAt,
			AuroraShare: m.AuroraShare, ExpectShared: m.anonymous() && m.AuroraShare, Files: map[string]manifestFile{}}
		for p, f := range m.Files {
			sum, n, err := f.hash()
			if err != nil {
				return err
			}
			mm.Files[p] = manifestFile{Size: n, SHA256: sum, ContentType: f.contentType}
		}
		if m.Cover != nil {
			sum, n, err := m.Cover.hash()
			if err != nil {
				return err
			}
			mm.Cover = &manifestFile{Size: n, SHA256: sum, ContentType: m.Cover.contentType}
		}
		out.Music = append(out.Music, mm)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

type headerFlags []string

func (h *headerFlags) String() string     { return strings.Join(*h, ", ") }
func (h *headerFlags) Set(v string) error { *h = append(*h, v); return nil }

// runFetch は URL を GET して、状態・大きさ・ハッシュ・先頭を JSON で出す（試験の確かめ用）。
func runFetch(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	var headers headerFlags
	fs.Var(&headers, "H", `header "Name: value" (repeatable)`)
	timeout := fs.Duration("timeout", 30*time.Second, "request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: fakesite fetch [-H 'K: V'] URL")
	}
	req, err := http.NewRequest(http.MethodGet, fs.Arg(0), nil)
	if err != nil {
		return err
	}
	for _, h := range headers {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			return fmt.Errorf("bad header %q", h)
		}
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	c := &http.Client{
		Timeout:       *timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	h := sha256.New()
	var head bytes.Buffer
	n, err := io.Copy(io.MultiWriter(h, &limitedBuffer{b: &head, max: 512}), io.LimitReader(resp.Body, 128<<20))
	out := map[string]any{
		"status":       resp.StatusCode,
		"bytes":        n,
		"sha256":       hex.EncodeToString(h.Sum(nil)),
		"content_type": resp.Header.Get("Content-Type"),
		"head":         head.String(),
	}
	if err != nil {
		out["error"] = err.Error()
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

type limitedBuffer struct {
	b   *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.b.Len(); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		l.b.Write(p[:room])
	}
	return len(p), nil
}

func main() {
	cmd := "serve"
	args := []string{}
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
	}
	var err error
	switch cmd {
	case "serve":
		err = runServe()
	case "healthcheck":
		err = runHealthcheck()
	case "manifest":
		err = runManifest()
	case "fetch":
		err = runFetch(args)
	default:
		err = fmt.Errorf("unknown command %q (serve|healthcheck|manifest|fetch)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakesite:", err)
		os.Exit(1)
	}
}
