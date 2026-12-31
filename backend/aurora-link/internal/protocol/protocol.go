// Package protocol は Aurora-Link のノード同士の約束事（パス・JSON の形・上限・検証）をまとめる。
//
// ノード同士の API はトンネルの中の https://[相手のトンネル IP]:443/aurora/v1/... だけで、
// ここに無いパス・メソッドはすべて拒否する（edge が数えて、繰り返す相手は隔離する）。
package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// ProtocolVersion はノード同士の API の版。
	ProtocolVersion = 1
	// TunnelHTTPSPort はトンネルの中で mTLS の HTTP を待ち受けるポート。
	TunnelHTTPSPort = 443
	// PathPrefix はノード同士の API の接頭辞。
	PathPrefix = "/aurora/v1/"

	// HeaderInternalKey は edge と core のあいだの内部 API の鍵のヘッダー。
	HeaderInternalKey = "X-Aurora-Key"
	// HeaderPeer は edge が core の export API に「どの相手からの依頼か」を伝えるヘッダー（ノード ID）。
	HeaderPeer = "X-Aurora-Peer"

	MaxJSONBytes      = 1 << 20  // 一覧・詳細・hello の JSON
	MaxSignalBytes    = 16 << 10 // signals の本文
	MaxPlaylistBytes  = 256 << 10
	MaxSegmentBytes   = 64 << 20
	MaxThumbnailBytes = 5 << 20 // これより大きいサムネイルは共有しない（export は 404）
	MaxListItems      = 100
	MaxTitleRunes     = 200
	MaxDescRunes      = 5000
	MaxNameRunes      = 64
	MaxQueryRunes     = 100
	MaxReasonRunes    = 200
	MaxReports        = 32
	MaxVersionRunes   = 64

	// MaxPublicPeersBytes は public/peers の応答の大きさの上限（4.14.5）。
	MaxPublicPeersBytes = 256 << 10
	// MaxPublicCards は public/peers の cards の件数の上限。
	MaxPublicCards = 32
	// MaxCardLen は公開カード 1 つの長さの上限（invite.MaxCodeLen と同じ。protocol は invite を読み込めないので別に持つ）。
	MaxCardLen = 4096

	// MaxFutureSkew は動画の created_at が今より先でもよい幅。これより先の日付の項目は一覧から落とし
	// （「すべての鯖」の並びの先頭を取らせない）、詳細では今の時刻に直す。
	MaxFutureSkew = 24 * time.Hour

	StatusOK        = "ok"
	StatusIsolating = "isolating"

	SignalHeartbeat = "heartbeat"
	SignalIsolating = "isolating"
)

var (
	// VideoIDRe は Atomosidea の動画 ID。
	VideoIDRe = regexp.MustCompile(`^[a-z0-9]{10}$`)
	// HLSPathRe は動画 ID の下の HLS のファイル（video-upload-api が作る形だけ）。
	HLSPathRe = regexp.MustCompile(`^(playlist\.m3u8|[0-9]{3,4}p/(playlist\.m3u8|segment[0-9]{3,6}\.ts))$`)
	// NodeIDRe はノード ID（identity.NodeIDFromEdPub）。
	NodeIDRe = regexp.MustCompile(`^[a-z2-7]{32}$`)
)

// Kind はノード同士の API の種類。
type Kind int

const (
	KindInvalid Kind = iota
	KindHello
	KindVideoList
	KindVideoDetail
	KindThumbnail
	KindPlaylist
	KindSegment
	KindSignals
	// ゲーム・静的サイト（アプリ。Docs/AuroraLink.md 4.13）
	KindAppList
	KindAppDetail
	KindAppThumbnail
	KindAppFile
	// 自動公開モードの紹介（Docs/AuroraLink.md 4.14.5。edge が自分で答え、core には取り次がない）
	KindPublicPeers
	// チーム（4.15）
	KindTeamList
	KindTeamDetail
	KindTeamPosts
	// 音楽（4.16。動画の「見せる・見る」に従う）
	KindMusicList
	KindMusicDetail
	KindMusicCover
	KindMusicPlaylist
	KindMusicSegment
)

func (k Kind) String() string {
	switch k {
	case KindHello:
		return "hello"
	case KindVideoList:
		return "video_list"
	case KindVideoDetail:
		return "video_detail"
	case KindThumbnail:
		return "thumbnail"
	case KindPlaylist:
		return "playlist"
	case KindSegment:
		return "segment"
	case KindSignals:
		return "signals"
	case KindAppList:
		return "app_list"
	case KindAppDetail:
		return "app_detail"
	case KindAppThumbnail:
		return "app_thumbnail"
	case KindAppFile:
		return "app_file"
	case KindPublicPeers:
		return "public_peers"
	case KindTeamList:
		return "team_list"
	case KindTeamDetail:
		return "team_detail"
	case KindTeamPosts:
		return "team_posts"
	case KindMusicList:
		return "music_list"
	case KindMusicDetail:
		return "music_detail"
	case KindMusicCover:
		return "music_cover"
	case KindMusicPlaylist:
		return "music_playlist"
	case KindMusicSegment:
		return "music_segment"
	}
	return "invalid"
}

// IsApp はゲーム・静的サイト（アプリ）の種類か。
func (k Kind) IsApp() bool {
	return k == KindAppList || k == KindAppDetail || k == KindAppThumbnail || k == KindAppFile
}

// IsTeam はチームの種類か（4.15）。
func (k Kind) IsTeam() bool {
	return k == KindTeamList || k == KindTeamDetail || k == KindTeamPosts
}

// Route は検証済みのノード同士の API の 1 つの依頼先。
type Route struct {
	Kind    Kind
	VideoID string // KindVideoDetail / KindThumbnail / KindPlaylist / KindSegment
	HLSPath string // KindPlaylist / KindSegment（例 "playlist.m3u8", "360p/segment001.ts"）・KindMusicPlaylist / KindMusicSegment（例 "128k/segment001.ts"）
	// MusicID は曲の ID（KindMusicDetail / KindMusicCover / KindMusicPlaylist / KindMusicSegment）
	MusicID string
	// App は AppGame か AppSite（KindApp* のとき）
	App string
	// AppID はアプリの ID（KindAppDetail / KindAppThumbnail / KindAppFile）
	AppID string
	// FilePath はアプリのファイルのパス（KindAppFile。ParseAppPath を通ったもの、例 "Build/game.wasm.gz"）
	FilePath string
	// Encoded は FilePath が "<名前>.<内側>.gz|br" で、内側が圧縮の印を付けてよい種類（KindAppFile）
	Encoded bool
	// TeamToken はチームのトークン（KindTeamDetail / KindTeamPosts。TeamTokenRe）
	TeamToken string
}

// ParsePeerPath は "/aurora/v1/" より後ろ（例 "videos/abc0123456/hls/360p/playlist.m3u8"）を読む。
// 形が少しでも違えば ok=false。"..", "//", "%", "\\", 大文字の ID などはすべて正規表現で落ちる。
func ParsePeerPath(rest string) (Route, bool) {
	if len(rest) > maxAppRestBytes || strings.ContainsAny(rest, "%\\?#") {
		return Route{}, false
	}
	switch rest {
	case "hello":
		return Route{Kind: KindHello}, true
	case "videos":
		return Route{Kind: KindVideoList}, true
	case "signals":
		return Route{Kind: KindSignals}, true
	case "games":
		return Route{Kind: KindAppList, App: AppGame}, true
	case "sites":
		return Route{Kind: KindAppList, App: AppSite}, true
	case "public/peers":
		return Route{Kind: KindPublicPeers}, true
	case "teams":
		return Route{Kind: KindTeamList}, true
	case "music":
		return Route{Kind: KindMusicList}, true
	}
	if r, ok, isApp := parseAppRoute(rest); isApp {
		return r, ok
	}
	// files/ の形（parseAppRoute）のほかは今までどおり 128 バイトまで
	if len(rest) > 128 {
		return Route{}, false
	}
	if r, ok, isTeam := parseTeamRoute(rest); isTeam {
		return r, ok
	}
	if r, ok, isMusic := parseMusicRoute(rest); isMusic {
		return r, ok
	}
	const vp = "videos/"
	if !strings.HasPrefix(rest, vp) {
		return Route{}, false
	}
	tail := rest[len(vp):]
	if len(tail) < 10 {
		return Route{}, false
	}
	id := tail[:10]
	if !VideoIDRe.MatchString(id) {
		return Route{}, false
	}
	tail = tail[10:]
	switch {
	case tail == "":
		return Route{Kind: KindVideoDetail, VideoID: id}, true
	case tail == "/thumbnail":
		return Route{Kind: KindThumbnail, VideoID: id}, true
	case strings.HasPrefix(tail, "/hls/"):
		p := tail[len("/hls/"):]
		if !HLSPathRe.MatchString(p) {
			return Route{}, false
		}
		if strings.HasSuffix(p, ".m3u8") {
			return Route{Kind: KindPlaylist, VideoID: id, HLSPath: p}, true
		}
		return Route{Kind: KindSegment, VideoID: id, HLSPath: p}, true
	}
	return Route{}, false
}

// Method はその依頼に使う HTTP メソッド（signals だけ POST、ほかは GET）。
func (r Route) Method() string {
	if r.Kind == KindSignals {
		return "POST"
	}
	return "GET"
}

// Rest は "/aurora/v1/" より後ろの正規の形（ParsePeerPath の逆）。
func (r Route) Rest() string {
	switch r.Kind {
	case KindHello:
		return "hello"
	case KindVideoList:
		return "videos"
	case KindSignals:
		return "signals"
	case KindPublicPeers:
		return "public/peers"
	case KindVideoDetail:
		return "videos/" + r.VideoID
	case KindThumbnail:
		return "videos/" + r.VideoID + "/thumbnail"
	case KindPlaylist, KindSegment:
		return "videos/" + r.VideoID + "/hls/" + r.HLSPath
	case KindAppList:
		return AppPlural(r.App)
	case KindAppDetail:
		return AppPlural(r.App) + "/" + r.AppID
	case KindAppThumbnail:
		return AppPlural(r.App) + "/" + r.AppID + "/thumbnail"
	case KindAppFile:
		return AppPlural(r.App) + "/" + r.AppID + "/files/" + r.FilePath
	case KindTeamList:
		return "teams"
	case KindTeamDetail:
		return "teams/" + r.TeamToken
	case KindTeamPosts:
		return "teams/" + r.TeamToken + "/posts"
	case KindMusicList:
		return "music"
	case KindMusicDetail:
		return "music/" + r.MusicID
	case KindMusicCover:
		return "music/" + r.MusicID + "/cover"
	case KindMusicPlaylist, KindMusicSegment:
		return "music/" + r.MusicID + "/hls/" + r.HLSPath
	}
	return ""
}

// Path は正規の絶対パス（"/aurora/v1/..."）。
func (r Route) Path() string { return PathPrefix + r.Rest() }

// MaxBytes はその種類の応答の大きさの上限。
func (r Route) MaxBytes() int64 {
	switch r.Kind {
	case KindHello, KindVideoList, KindVideoDetail, KindSignals, KindAppList, KindAppDetail, KindTeamList, KindTeamDetail, KindTeamPosts,
		KindMusicList, KindMusicDetail:
		return MaxJSONBytes
	case KindThumbnail, KindAppThumbnail, KindMusicCover:
		return MaxThumbnailBytes
	case KindAppFile:
		return MaxAppFileBytes
	case KindPlaylist, KindMusicPlaylist:
		return MaxPlaylistBytes
	case KindSegment, KindMusicSegment:
		return MaxSegmentBytes
	case KindPublicPeers:
		return MaxPublicPeersBytes
	}
	return 0
}

// ContentType はその種類の応答に付ける Content-Type（相手の言い分は使わない）。
// サムネイルは中身を見て決めるので空を返す（hls.SniffImage）。アプリのファイルは gzip の印が無いときの種類
// （印のあるときは AppFileType(path, true)）。
func (r Route) ContentType() string {
	switch r.Kind {
	case KindHello, KindVideoList, KindVideoDetail, KindSignals, KindAppList, KindAppDetail, KindPublicPeers, KindTeamList, KindTeamDetail, KindTeamPosts,
		KindMusicList, KindMusicDetail:
		return "application/json; charset=utf-8"
	case KindAppFile:
		return AppFileType(r.FilePath, false)
	case KindPlaylist, KindMusicPlaylist:
		return "application/vnd.apple.mpegurl"
	case KindSegment, KindMusicSegment:
		return "video/mp2t"
	}
	return ""
}

// Hello は GET /aurora/v1/hello の応答。
type Hello struct {
	Protocol int    `json:"protocol"`
	NodeID   string `json:"node_id"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Sharing  bool   `json:"sharing"` // いま呼び出し元に動画を見せているか
	Status   string `json:"status"`  // "ok" | "isolating"
	Time     int64  `json:"time"`
	// Apps はいま呼び出し元にゲーム・静的サイトを見せているか（4.13.1。古い版の相手は送らない＝false）
	Apps bool `json:"apps,omitempty"`
	// Teams はいま呼び出し元にチームを見せているか（4.15.1。古い版の相手は送らない＝false）
	Teams bool `json:"teams,omitempty"`
	// Public はこの鯖が自動公開モードか（4.14.5。古い版の相手は送らない＝false）
	Public bool `json:"public,omitempty"`
	// Music はこの鯖が音楽の口（music...）を持ち、いま呼び出し元に音楽を見せているか（4.16.1。古い版の相手は送らない＝false。
	// false の相手には music... を送らない）
	Music bool `json:"music,omitempty"`
	// Login はこの鯖が呼び出し元とのログイン共有をオンにしているか（Docs/AuroraLogin.md。表示だけに使い、守りには使わない）
	Login bool `json:"login,omitempty"`
	// LoginMove はこの鯖が引っ越し（Docs/AuroraLoginMove.md 6.6）の形を知っているか。false の相手には引っ越しの項目・口を送らない
	LoginMove bool `json:"login_move,omitempty"`
	// LoginClose はこの鯖が閉鎖の予告（Docs/AuroraLoginMove.md 6.4。許可の確かめの closing_at）を知っているか。
	// false の相手には closing_at を送らない
	LoginClose bool `json:"login_close,omitempty"`
	// LoginMultiHome はこの鯖がホームを増やす（Docs/AuroraLoginMultiHome.md 7.7）の形を知っているか。
	// false の相手（と login_move を名乗らない相手）には、ホームを増やすの項目・口を送らない
	LoginMultiHome bool `json:"login_multihome,omitempty"`
	// LoginName はこの鯖が許可の確かめの応答の name（ホームでの表示名。Docs/AuroraLoginIdServer.md 1.6）を知っているか。
	// false の相手には name を送らない
	LoginName bool `json:"login_name,omitempty"`
	// LoginRedirect はこの鯖が「ID 鯖のログイン画面へ飛んで戻る」形（Docs/AuroraLoginIdServer.md 1.5。証明の ret）を知っているか。
	// 入る側（鯖B）は、既定のホームがこれを名乗ったときだけその形を使い、名乗らなければコードを打つ形にする
	LoginRedirect bool `json:"login_redirect,omitempty"`
}

// Video は外に見せてよい動画の項目だけ（投稿者 ID・チーム・ファイル名・処理の詳細は出さない）。
type Video struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	CreatedAt    string `json:"created_at"` // RFC3339
	HasThumbnail bool   `json:"has_thumbnail"`
}

// VideoList は GET /aurora/v1/videos の応答。
type VideoList struct {
	Videos []Video `json:"videos"`
}

// Signal は POST /aurora/v1/signals の本文（心拍・自分の隔離の知らせ）。
type Signal struct {
	Type    string   `json:"type"` // "heartbeat" | "isolating"
	NodeID  string   `json:"node_id"`
	Status  string   `json:"status"` // "ok" | "isolating"
	Reason  string   `json:"reason,omitempty"`
	Version string   `json:"version"`
	Time    int64    `json:"time"`
	Reports []Report `json:"reports,omitempty"` // 送り手が最近隔離した相手
	// Apps は送り手がこの受け手にゲーム・静的サイトを見せているか（心拍。4.13.1。古い版の相手は送らない＝false）
	Apps bool `json:"apps,omitempty"`
	// Teams は送り手がこの受け手にチームを見せているか（心拍。4.15.1。古い版の相手は送らない＝false）
	Teams bool `json:"teams,omitempty"`
	// Public は送り手が自動公開モードか（心拍。4.14.5。古い版の相手は送らない＝false）
	Public bool `json:"public,omitempty"`
	// Music は送り手が音楽の口を持ち、この受け手に音楽を見せているか（心拍。4.16.1。古い版の相手は送らない＝false）
	Music bool `json:"music,omitempty"`
	// Login は送り手がこの受け手とのログイン共有をオンにしているか（心拍。Docs/AuroraLogin.md。表示だけ）
	Login bool `json:"login,omitempty"`
	// LoginMove は送り手が引っ越しの形を知っているか（心拍。Docs/AuroraLoginMove.md 6.6）
	LoginMove bool `json:"login_move,omitempty"`
	// LoginClose は送り手が閉鎖の予告の形を知っているか（心拍。Docs/AuroraLoginMove.md 6.4）
	LoginClose bool `json:"login_close,omitempty"`
	// LoginMultiHome は送り手がホームを増やすの形を知っているか（心拍。Docs/AuroraLoginMultiHome.md 7.7）
	LoginMultiHome bool `json:"login_multihome,omitempty"`
	// LoginName は送り手が許可の確かめの name を知っているか（心拍。Docs/AuroraLoginIdServer.md 1.6）
	LoginName bool `json:"login_name,omitempty"`
	// LoginRedirect は送り手が「ID 鯖のログイン画面へ飛んで戻る」形を知っているか（心拍。Docs/AuroraLoginIdServer.md 1.5）
	LoginRedirect bool `json:"login_redirect,omitempty"`
}

// PublicPeers は GET /aurora/v1/public/peers の応答（4.14.5）。Self は答えた鯖の公開カード、
// Cards はその鯖が知っているほかの公開の鯖のカード（MaxPublicCards 件まで）。カードの中身は edge が invite.ParseCard で確かめる。
type PublicPeers struct {
	Self  string   `json:"self"`
	Cards []string `json:"cards"`
}

// reportTagEncoding はノード ID と同じ字（小文字 base32、パディングなし）。
var reportTagEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// ReportTag は心拍の reports に載せる対象の印：HMAC-SHA256(鍵 = 対象のノード ID, "aurora-link/report/v1\n" + 送り手のノード ID)
// の先頭 20 バイトを小文字 base32 にした 32 文字（ノード ID と同じ形）。受け手は自分と自分の相手について
// 同じ印を計算して照らし合わせるので、送り手の相手のうち受け手が知らないノードの ID は伝わらない。
func ReportTag(target, sender string) string {
	mac := hmac.New(sha256.New, []byte(target))
	mac.Write([]byte("aurora-link/report/v1\n" + sender))
	return reportTagEncoding.EncodeToString(mac.Sum(nil)[:20])
}

// Report は「送り手がこのノードを隔離した」という知らせ。NodeID は対象のノード ID か ReportTag の印。
type Report struct {
	NodeID string `json:"node_id"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// SanitizeText は相手から来た文字列を表示用に整える：不正な UTF-8 を置き換え、制御文字
// （description の改行・タブは残す）と書字方向の上書き文字を消し、前後の空白を落とし、maxRunes で切る。
func SanitizeText(s string, maxRunes int, keepNewlines bool) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		switch {
		case r == '\n' || r == '\t':
			if !keepNewlines {
				r = ' '
			}
		case r == '\r':
			continue
		case unicode.IsControl(r):
			continue
		case isBidiControl(r):
			continue
		case r == 0xFEFF || r == 0x200B:
			continue
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func isBidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

// nowFunc は今の時刻（試験で替える）。
var nowFunc = time.Now

// Clean は Video を整え（文字列を SanitizeText）、形を確かめる。created_at が MaxFutureSkew より先なら今の時刻に直す。
func (v *Video) Clean() error {
	_, err := v.clean(nowFunc())
	return err
}

// clean は Clean の中身。future は created_at が now + MaxFutureSkew より先だった（今の時刻に直した）とき true。
func (v *Video) clean(now time.Time) (future bool, err error) {
	if !VideoIDRe.MatchString(v.ID) {
		return false, errors.New("protocol: bad video id")
	}
	v.Title = SanitizeText(v.Title, MaxTitleRunes, false)
	v.Description = SanitizeText(v.Description, MaxDescRunes, true)
	if v.Title == "" {
		v.Title = "(無題)"
	}
	t, err := time.Parse(time.RFC3339Nano, v.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("protocol: bad created_at: %w", err)
	}
	if t.After(now.Add(MaxFutureSkew)) {
		t, future = now, true
	}
	v.CreatedAt = t.UTC().Format(time.RFC3339)
	return future, nil
}

// Clean は一覧の各項目を Clean し、件数の上限と ID の重複を確かめる。
// created_at が MaxFutureSkew より先の項目は落とす（相手が自分の動画を並びの先頭に居座らせないように）。
func (l *VideoList) Clean() error {
	if len(l.Videos) > MaxListItems {
		return errors.New("protocol: too many videos")
	}
	now := nowFunc()
	seen := make(map[string]bool, len(l.Videos))
	out := l.Videos[:0]
	for i := range l.Videos {
		v := l.Videos[i]
		future, err := v.clean(now)
		if err != nil {
			return err
		}
		if seen[v.ID] {
			return errors.New("protocol: duplicate video id")
		}
		seen[v.ID] = true
		if future {
			continue
		}
		out = append(out, v)
	}
	// 落とした分の後ろには Clean する前の文字列が残る（配列は使い回す）：消して、整えた中身だけを持つ
	clear(l.Videos[len(out):])
	l.Videos = out
	if l.Videos == nil {
		l.Videos = []Video{}
	}
	return nil
}

// DecodeVideoList は一覧の JSON を、配列の要素を 1 つずつ読みながら VideoList にする（Clean はしない）。
// 要素がオブジェクトでないもの・MaxListItems を超えるものはその場で誤りにする（{"videos":[0,0,...]} の
// ような本文で、検査の前に大量のメモリを確保させない）。"videos" 以外の項目は読み飛ばす。
func DecodeVideoList(body []byte) (VideoList, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return VideoList{}, errors.New("protocol: video list is not an object")
	}
	var l VideoList
	found := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return VideoList{}, errors.New("protocol: bad json")
		}
		k, _ := t.(string)
		if k != "videos" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return VideoList{}, errors.New("protocol: bad json")
			}
			continue
		}
		if found {
			return VideoList{}, errors.New("protocol: duplicate videos")
		}
		found = true
		vs, err := decodeObjects[Video](dec, MaxListItems, "videos")
		if err != nil {
			return VideoList{}, err
		}
		l.Videos = vs
	}
	if err := endObject(dec); err != nil {
		return VideoList{}, err
	}
	if l.Videos == nil {
		l.Videos = []Video{}
	}
	return l, nil
}

// DecodeSignal は signals の本文を読む（reports は 1 つずつ読み、MaxReports を超えたらその場で誤り）。
func DecodeSignal(body []byte) (Signal, error) {
	var raw struct {
		Type       string          `json:"type"`
		NodeID     string          `json:"node_id"`
		Status     string          `json:"status"`
		Reason     string          `json:"reason"`
		Version    string          `json:"version"`
		Time       int64           `json:"time"`
		Reports    json.RawMessage `json:"reports"`
		Apps       bool            `json:"apps"`
		Teams      bool            `json:"teams"`
		Public     bool            `json:"public"`
		Music      bool            `json:"music"`
		Login      bool            `json:"login"`
		LoginMove  bool            `json:"login_move"`
		LoginClose bool            `json:"login_close"`
		LoginMulti bool            `json:"login_multihome"`
		LoginName  bool            `json:"login_name"`
		LoginRedir bool            `json:"login_redirect"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Signal{}, errors.New("protocol: bad json")
	}
	s := Signal{Type: raw.Type, NodeID: raw.NodeID, Status: raw.Status, Reason: raw.Reason, Version: raw.Version, Time: raw.Time, Apps: raw.Apps, Teams: raw.Teams, Public: raw.Public, Music: raw.Music, Login: raw.Login, LoginMove: raw.LoginMove, LoginClose: raw.LoginClose, LoginMultiHome: raw.LoginMulti, LoginName: raw.LoginName, LoginRedirect: raw.LoginRedir}
	if r := bytes.TrimSpace(raw.Reports); len(r) > 0 && !bytes.Equal(r, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(r))
		reps, err := decodeObjects[Report](dec, MaxReports, "reports")
		if err != nil {
			return Signal{}, err
		}
		if _, err := dec.Token(); err != io.EOF {
			return Signal{}, errors.New("protocol: bad json")
		}
		s.Reports = reps
	}
	return s, nil
}

// DecodePublicPeers は public/peers の応答を読む（cards は 1 つずつ読み、MaxPublicCards を超えるか、
// 文字列でない・MaxCardLen バイトを超える要素があればその場で誤り）。self は空でない MaxCardLen バイトまでの文字列。
// "self"・"cards" 以外の項目は読み飛ばし、同じ項目が 2 度あれば誤り。cards が無い・null なら空。
func DecodePublicPeers(body []byte) (PublicPeers, error) {
	if len(body) > MaxPublicPeersBytes {
		return PublicPeers{}, errors.New("protocol: public peers too large")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return PublicPeers{}, errors.New("protocol: public peers is not an object")
	}
	var p PublicPeers
	var haveSelf, haveCards bool
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return PublicPeers{}, errors.New("protocol: bad json")
		}
		k, _ := t.(string)
		switch k {
		case "self":
			if haveSelf {
				return PublicPeers{}, errors.New("protocol: duplicate self")
			}
			haveSelf = true
			t, err := dec.Token()
			if err != nil {
				return PublicPeers{}, errors.New("protocol: bad json")
			}
			v, ok := t.(string)
			if !ok || v == "" || len(v) > MaxCardLen {
				return PublicPeers{}, errors.New("protocol: bad self")
			}
			p.Self = v
		case "cards":
			if haveCards {
				return PublicPeers{}, errors.New("protocol: duplicate cards")
			}
			haveCards = true
			cs, err := decodeStrings(dec, MaxPublicCards, MaxCardLen, "cards")
			if err != nil {
				return PublicPeers{}, err
			}
			p.Cards = cs
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return PublicPeers{}, errors.New("protocol: bad json")
			}
		}
	}
	if err := endObject(dec); err != nil {
		return PublicPeers{}, err
	}
	if !haveSelf {
		return PublicPeers{}, errors.New("protocol: missing self")
	}
	if p.Cards == nil {
		p.Cards = []string{}
	}
	return p, nil
}

// decodeStrings は dec の次の値（文字列の配列か null）を 1 つずつ読む。max 件を超えるか、文字列でない・
// maxLen バイトを超える要素があればその場で誤り。
func decodeStrings(dec *json.Decoder, max, maxLen int, what string) ([]string, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, errors.New("protocol: bad json")
	}
	if t == nil {
		return nil, nil
	}
	if t != json.Delim('[') {
		return nil, fmt.Errorf("protocol: %s is not an array", what)
	}
	out := []string{}
	for dec.More() {
		if len(out) >= max {
			return nil, fmt.Errorf("protocol: too many %s", what)
		}
		t, err := dec.Token()
		if err != nil {
			return nil, errors.New("protocol: bad json")
		}
		v, ok := t.(string)
		if !ok {
			return nil, fmt.Errorf("protocol: %s item is not a string", what)
		}
		if len(v) > maxLen {
			return nil, fmt.Errorf("protocol: %s item too long", what)
		}
		out = append(out, v)
	}
	if t, err := dec.Token(); err != nil || t != json.Delim(']') {
		return nil, errors.New("protocol: bad json")
	}
	return out, nil
}

// decodeObjects は dec の次の値（オブジェクトの配列）を 1 つずつ読む。max を超えるか、オブジェクトでない
// 要素があればその場で誤り。
func decodeObjects[T any](dec *json.Decoder, max int, what string) ([]T, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, errors.New("protocol: bad json")
	}
	if t == nil {
		return nil, nil
	}
	if t != json.Delim('[') {
		return nil, fmt.Errorf("protocol: %s is not an array", what)
	}
	out := []T{}
	for dec.More() {
		if len(out) >= max {
			return nil, fmt.Errorf("protocol: too many %s", what)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, errors.New("protocol: bad json")
		}
		if len(raw) == 0 || raw[0] != '{' {
			return nil, fmt.Errorf("protocol: %s item is not an object", what)
		}
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, errors.New("protocol: bad json")
		}
		out = append(out, v)
	}
	if t, err := dec.Token(); err != nil || t != json.Delim(']') {
		return nil, errors.New("protocol: bad json")
	}
	return out, nil
}

// endObject はオブジェクトの終わりと、その後ろに何もないことを確かめる。
func endObject(dec *json.Decoder) error {
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return errors.New("protocol: bad json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("protocol: trailing data")
	}
	return nil
}

// MarshalVideoList は一覧を JSON にし、max バイトを超えるなら後ろの項目から落として収める
// （json.Marshal と同じ形。説明に "&" "<" ">" が多いと 1 文字が 6 バイトになり、100 件で 1 MiB を超えうる）。
// dropped は落とした件数。
func MarshalVideoList(l VideoList, max int) (out []byte, dropped int, err error) {
	const head, tail = `{"videos":[`, `]}`
	items := make([][]byte, 0, len(l.Videos))
	size := len(head) + len(tail)
	for i := range l.Videos {
		b, err := json.Marshal(l.Videos[i])
		if err != nil {
			return nil, 0, err
		}
		add := len(b)
		if len(items) > 0 {
			add++ // ","
		}
		if size+add > max {
			dropped = len(l.Videos) - i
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

// Clean は Hello を整え、形を確かめる。
func (h *Hello) Clean() error {
	if h.Protocol != ProtocolVersion {
		return fmt.Errorf("protocol: unsupported protocol %d", h.Protocol)
	}
	if !NodeIDRe.MatchString(h.NodeID) {
		return errors.New("protocol: bad node id")
	}
	if h.Status != StatusOK && h.Status != StatusIsolating {
		return errors.New("protocol: bad status")
	}
	h.Name = SanitizeText(h.Name, MaxNameRunes, false)
	h.Version = SanitizeText(h.Version, MaxVersionRunes, false)
	return nil
}

// Clean は Signal を整え、形を確かめる（送り手の確認は edge が mTLS の相手と NodeID を比べて行う）。
func (s *Signal) Clean() error {
	if s.Type != SignalHeartbeat && s.Type != SignalIsolating {
		return errors.New("protocol: bad signal type")
	}
	if !NodeIDRe.MatchString(s.NodeID) {
		return errors.New("protocol: bad node id")
	}
	if s.Status != StatusOK && s.Status != StatusIsolating {
		return errors.New("protocol: bad status")
	}
	if s.Type == SignalIsolating && s.Status != StatusIsolating {
		return errors.New("protocol: isolating signal must have isolating status")
	}
	if len(s.Reports) > MaxReports {
		return errors.New("protocol: too many reports")
	}
	s.Reason = SanitizeText(s.Reason, MaxReasonRunes, false)
	s.Version = SanitizeText(s.Version, MaxVersionRunes, false)
	for i := range s.Reports {
		if !NodeIDRe.MatchString(s.Reports[i].NodeID) {
			return errors.New("protocol: bad report node id")
		}
		s.Reports[i].Reason = SanitizeText(s.Reports[i].Reason, MaxReasonRunes, false)
	}
	return nil
}

// CleanQuery は一覧の検索語（?q=）を整える。長すぎれば ok=false。
func CleanQuery(q string) (string, bool) {
	if utf8.RuneCountInString(q) > MaxQueryRunes || len(q) > MaxQueryRunes*4 {
		return "", false
	}
	return SanitizeText(q, MaxQueryRunes, false), true
}
