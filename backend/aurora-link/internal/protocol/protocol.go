// Package protocol は Aurora-Link のノード同士の約束事（パス・JSON の形・上限・検証）をまとめる。
//
// ノード同士の API はトンネルの中の https://[相手のトンネル IP]:443/aurora/v1/... だけで、
// ここに無いパス・メソッドはすべて拒否する（edge が数えて、繰り返す相手は隔離する）。
package protocol

import (
	"errors"
	"fmt"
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
	MaxThumbnailBytes = 5 << 20
	MaxListItems      = 100
	MaxTitleRunes     = 200
	MaxDescRunes      = 5000
	MaxNameRunes      = 64
	MaxQueryRunes     = 100
	MaxReasonRunes    = 200
	MaxReports        = 32
	MaxVersionRunes   = 64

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
	}
	return "invalid"
}

// Route は検証済みのノード同士の API の 1 つの依頼先。
type Route struct {
	Kind    Kind
	VideoID string // KindVideoDetail / KindThumbnail / KindPlaylist / KindSegment
	HLSPath string // KindPlaylist / KindSegment（例 "playlist.m3u8", "360p/segment001.ts"）
}

// ParsePeerPath は "/aurora/v1/" より後ろ（例 "videos/abc0123456/hls/360p/playlist.m3u8"）を読む。
// 形が少しでも違えば ok=false。"..", "//", "%", "\\", 大文字の ID などはすべて正規表現で落ちる。
func ParsePeerPath(rest string) (Route, bool) {
	if len(rest) > 128 || strings.ContainsAny(rest, "%\\?#") {
		return Route{}, false
	}
	switch rest {
	case "hello":
		return Route{Kind: KindHello}, true
	case "videos":
		return Route{Kind: KindVideoList}, true
	case "signals":
		return Route{Kind: KindSignals}, true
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
	case KindVideoDetail:
		return "videos/" + r.VideoID
	case KindThumbnail:
		return "videos/" + r.VideoID + "/thumbnail"
	case KindPlaylist, KindSegment:
		return "videos/" + r.VideoID + "/hls/" + r.HLSPath
	}
	return ""
}

// Path は正規の絶対パス（"/aurora/v1/..."）。
func (r Route) Path() string { return PathPrefix + r.Rest() }

// MaxBytes はその種類の応答の大きさの上限。
func (r Route) MaxBytes() int64 {
	switch r.Kind {
	case KindHello, KindVideoList, KindVideoDetail, KindSignals:
		return MaxJSONBytes
	case KindThumbnail:
		return MaxThumbnailBytes
	case KindPlaylist:
		return MaxPlaylistBytes
	case KindSegment:
		return MaxSegmentBytes
	}
	return 0
}

// ContentType はその種類の応答に付ける Content-Type（相手の言い分は使わない）。
// サムネイルは中身を見て決めるので空を返す（hls.SniffImage）。
func (r Route) ContentType() string {
	switch r.Kind {
	case KindHello, KindVideoList, KindVideoDetail, KindSignals:
		return "application/json; charset=utf-8"
	case KindPlaylist:
		return "application/vnd.apple.mpegurl"
	case KindSegment:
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
}

// Report は「送り手がこのノードを隔離した」という知らせ。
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

// Clean は Video を整え（文字列を SanitizeText）、形を確かめる。
func (v *Video) Clean() error {
	if !VideoIDRe.MatchString(v.ID) {
		return errors.New("protocol: bad video id")
	}
	v.Title = SanitizeText(v.Title, MaxTitleRunes, false)
	v.Description = SanitizeText(v.Description, MaxDescRunes, true)
	if v.Title == "" {
		v.Title = "(無題)"
	}
	t, err := time.Parse(time.RFC3339Nano, v.CreatedAt)
	if err != nil {
		return fmt.Errorf("protocol: bad created_at: %w", err)
	}
	v.CreatedAt = t.UTC().Format(time.RFC3339)
	return nil
}

// Clean は一覧の各項目を Clean し、件数の上限と ID の重複を確かめる。
func (l *VideoList) Clean() error {
	if len(l.Videos) > MaxListItems {
		return errors.New("protocol: too many videos")
	}
	seen := make(map[string]bool, len(l.Videos))
	for i := range l.Videos {
		if err := l.Videos[i].Clean(); err != nil {
			return err
		}
		if seen[l.Videos[i].ID] {
			return errors.New("protocol: duplicate video id")
		}
		seen[l.Videos[i].ID] = true
	}
	if l.Videos == nil {
		l.Videos = []Video{}
	}
	return nil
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
