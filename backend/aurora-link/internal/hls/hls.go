// Package hls は相手から来た（または相手に渡す）HLS の再生リスト・セグメント・サムネイル画像を確かめる。
//
// 再生リストは「video-upload-api が作る形」だけを通し、作り直した（正規化した）ものを返す。
// URI は相対パスで、マスターなら "<数字>p/playlist.m3u8"、メディアなら "segment<数字>.ts" だけ。
// 絶対 URL・".."・EXT-X-KEY・EXT-X-MAP・EXT-X-SESSION-*・EXT-X-MEDIA（URI 付き）などは誤り。
// 知らないタグは誤り（壊れた・細工されたものを黙って通さない）。
package hls

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"aurora-link/internal/protocol"
)

// ErrInvalid は形が違うときの誤り（errors.Is で判定する）。
var ErrInvalid = errors.New("hls: invalid content")

// PlaylistKind は再生リストの種類。
type PlaylistKind int

const (
	Master PlaylistKind = iota + 1 // 動画 ID 直下の playlist.m3u8
	Media                          // "<数字>p/playlist.m3u8"（音楽の "<数字>k/playlist.m3u8" も同じ形）
	// MusicMaster は曲 ID 直下の playlist.m3u8（音質の URI が "<数字>k/playlist.m3u8"。music-api の transcode.go）
	MusicMaster
)

func (k PlaylistKind) String() string {
	switch k {
	case Master:
		return "master"
	case Media:
		return "media"
	case MusicMaster:
		return "music_master"
	}
	return "invalid"
}

const (
	// MaxMasterURIs はマスターの画質の数の上限。
	MaxMasterURIs = 16
	// MaxMediaURIs はメディアのセグメントの数の上限。
	MaxMediaURIs = 20000
	// MaxLineBytes は 1 行の長さの上限（ffmpeg・video-upload-api の行は 100 バイトもない）。
	MaxLineBytes = 1024
	// MaxSegmentSeconds は #EXTINF・#EXT-X-TARGETDURATION の秒数の上限。
	MaxSegmentSeconds = 3600

	tsPacket = 188
)

var (
	masterURIRe = regexp.MustCompile(`^[0-9]{3,4}p/playlist\.m3u8$`)
	// musicMasterURIRe は音楽のマスターの音質の URI（"64k/playlist.m3u8" など）。
	musicMasterURIRe = regexp.MustCompile(`^[0-9]{2,4}k/playlist\.m3u8$`)
	mediaURIRe       = regexp.MustCompile(`^segment[0-9]{3,6}\.ts$`)
	intRe            = regexp.MustCompile(`^[0-9]{1,10}$`)
	// 秒数（ffmpeg は "%f" で "10.000000" と書く）。
	durationRe   = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,9})?$`)
	resolutionRe = regexp.MustCompile(`^[0-9]{1,5}x[0-9]{1,5}$`)
	codecsRe     = regexp.MustCompile(`^[A-Za-z0-9.,+-]{1,100}$`)
	frameRateRe  = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,6})?$`)
)

// KindForPath は HLS のパス（protocol.HLSPathRe に合うもの）から再生リストの種類を返す。
// 再生リストでない（セグメント・形の違う）パスは 0。
func KindForPath(hlsPath string) PlaylistKind {
	if !protocol.HLSPathRe.MatchString(hlsPath) {
		return 0
	}
	if hlsPath == "playlist.m3u8" {
		return Master
	}
	if strings.HasSuffix(hlsPath, "/playlist.m3u8") {
		return Media
	}
	return 0
}

// MusicKindForPath は音楽の HLS のパス（protocol.MusicHLSPathRe に合うもの）から再生リストの種類を返す
// （"playlist.m3u8" は MusicMaster、"<数字>k/playlist.m3u8" は Media）。再生リストでないパスは 0。
func MusicKindForPath(hlsPath string) PlaylistKind {
	if !protocol.MusicHLSPathRe.MatchString(hlsPath) {
		return 0
	}
	if hlsPath == "playlist.m3u8" {
		return MusicMaster
	}
	if strings.HasSuffix(hlsPath, "/playlist.m3u8") {
		return Media
	}
	return 0
}

// isMaster はマスター（画質・音質の一覧）の種類か。
func (k PlaylistKind) isMaster() bool { return k == Master || k == MusicMaster }

// ValidatePlaylist は再生リストを確かめ、正規化したものを返す（上限は protocol.MaxPlaylistBytes）。
// 許すタグ：
//
//	共通：#EXTM3U（1 行目）、#EXT-X-VERSION:<1-10>、#EXT-X-INDEPENDENT-SEGMENTS
//	マスター：#EXT-X-STREAM-INF:<属性>（BANDWIDTH・AVERAGE-BANDWIDTH・RESOLUTION・CODECS・FRAME-RATE だけ、値も形を確かめる）の次の行に URI
//	メディア：#EXT-X-TARGETDURATION、#EXT-X-MEDIA-SEQUENCE、#EXT-X-PLAYLIST-TYPE:VOD|EVENT、#EXTINF:<秒>,[題]、
//	         #EXT-X-DISCONTINUITY、#EXT-X-ENDLIST、#EXT-X-PROGRAM-DATE-TIME は不可
//
// 空行は捨てる。CRLF は LF にする。URI の数はマスター 16・メディア 20000 まで。
//
// 細かい決まり：
//   - 中身は印字できる ASCII（0x20〜0x7E）と改行だけ。BOM・NUL・タブ・UTF-8 の題・CR だけの改行は誤り。
//   - 1 行は MaxLineBytes まで。前後に空白のある行・"#" で始まるタグでない行（コメント）は誤り。
//   - 同じタグを 2 回書く・決まった位置の外に書く（URI の前に無い #EXTINF、ENDLIST の後ろなど）は誤り。
//   - 同じ URI を 2 回書くのは誤り。マスターは 1 画質以上、メディアは 1 セグメント以上、TARGETDURATION は必須。
//   - 出力は「#EXTM3U → 共通のタグ → 種類ごとの先頭のタグ → 各 URI → ENDLIST」の順の LF の文字列で、最後に改行。
//     整数は 10 進の正規の形に、#EXTINF の題は捨て、STREAM-INF の属性は決まった順に並べ直す。
//     出力をもう一度 ValidatePlaylist に通すと同じバイト列になる。
func ValidatePlaylist(data []byte, kind PlaylistKind) ([]byte, error) {
	return validatePlaylist(data, kind, protocol.MaxPlaylistBytes)
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, a...)...)
}

// variant はマスターの 1 画質。
type variant struct {
	attrs string // 正規化した属性
	uri   string
}

// segment はメディアの 1 セグメント。
type segment struct {
	discontinuity bool
	duration      string
	uri           string
}

// playlist は読み取った再生リスト（出力の元）。
type playlist struct {
	kind        PlaylistKind
	version     int // 0 = なし
	independent bool

	// メディア
	targetDuration int // -1 = なし
	mediaSequence  int64
	hasMediaSeq    bool
	playlistType   string
	endList        bool
	segments       []segment

	// マスター
	variants []variant
}

func validatePlaylist(data []byte, kind PlaylistKind, maxBytes int) ([]byte, error) {
	if !kind.isMaster() && kind != Media {
		return nil, invalid("unknown playlist kind %d", int(kind))
	}
	if len(data) == 0 {
		return nil, invalid("empty playlist")
	}
	if len(data) > maxBytes {
		return nil, invalid("playlist too large (%d bytes)", len(data))
	}

	p := &playlist{kind: kind, targetDuration: -1}
	seenURI := make(map[string]struct{})
	maxURIs := MaxMasterURIs
	if kind == Media {
		maxURIs = MaxMediaURIs
	}

	var (
		pendingInf   bool   // #EXTINF / #EXT-X-STREAM-INF の後で URI を待っている
		pendingDisc  bool   // #EXT-X-DISCONTINUITY の後で次のセグメントを待っている
		pendingValue string // 待っている URI に付ける秒数・属性
		started      bool   // 最初の #EXTINF / #EXT-X-STREAM-INF が来た（先頭のタグはもう書けない）
		lineNo       int
		rest         = data
	)

	for len(rest) > 0 {
		var line []byte
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
			// CRLF の CR だけを落とす
			if n := len(line); n > 0 && line[n-1] == '\r' {
				line = line[:n-1]
			}
		} else {
			line, rest = rest, nil
		}
		lineNo++
		if len(line) > MaxLineBytes {
			return nil, invalid("line %d too long", lineNo)
		}
		for _, c := range line {
			if c < 0x20 || c > 0x7e {
				return nil, invalid("line %d: forbidden byte 0x%02x", lineNo, c)
			}
		}
		s := string(line)
		if lineNo == 1 {
			if s != "#EXTM3U" {
				return nil, invalid("first line must be #EXTM3U")
			}
			continue
		}
		if s == "" {
			continue
		}
		if strings.TrimSpace(s) != s {
			return nil, invalid("line %d: leading or trailing space", lineNo)
		}

		if !strings.HasPrefix(s, "#") {
			// URI の行
			if !pendingInf {
				return nil, invalid("line %d: uri without preceding tag", lineNo)
			}
			if kind.isMaster() {
				re := masterURIRe
				if kind == MusicMaster {
					re = musicMasterURIRe
				}
				if !re.MatchString(s) {
					return nil, invalid("line %d: bad variant uri", lineNo)
				}
			} else if !mediaURIRe.MatchString(s) {
				return nil, invalid("line %d: bad segment uri", lineNo)
			}
			if _, dup := seenURI[s]; dup {
				return nil, invalid("line %d: duplicate uri", lineNo)
			}
			if len(seenURI) >= maxURIs {
				return nil, invalid("too many uris (max %d)", maxURIs)
			}
			seenURI[s] = struct{}{}
			if kind.isMaster() {
				p.variants = append(p.variants, variant{attrs: pendingValue, uri: s})
			} else {
				p.segments = append(p.segments, segment{discontinuity: pendingDisc, duration: pendingValue, uri: s})
				pendingDisc = false
			}
			pendingInf = false
			pendingValue = ""
			continue
		}

		name, value, hasValue := strings.Cut(s, ":")
		if pendingInf {
			// #EXTINF / #EXT-X-STREAM-INF の次の行は URI でなければならない
			return nil, invalid("line %d: %.40q between tag and uri", lineNo, name)
		}
		if p.endList {
			return nil, invalid("line %d: %.40q after #EXT-X-ENDLIST", lineNo, name)
		}
		noValue := func() error {
			if hasValue {
				return invalid("line %d: %.40q takes no value", lineNo, name)
			}
			return nil
		}
		needValue := func() error {
			if !hasValue || value == "" {
				return invalid("line %d: %.40q needs a value", lineNo, name)
			}
			return nil
		}
		// 先頭のタグ（最初の #EXTINF / #EXT-X-STREAM-INF より前だけ）
		header := func() error {
			if started {
				return invalid("line %d: %.40q after the first #EXTINF / #EXT-X-STREAM-INF", lineNo, name)
			}
			return nil
		}

		switch {
		case name == "#EXTM3U":
			return nil, invalid("line %d: duplicate #EXTM3U", lineNo)

		case name == "#EXT-X-VERSION":
			if err := firstErr(needValue(), header()); err != nil {
				return nil, err
			}
			if p.version != 0 {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			v, ok := parseInt(value, 1, 10)
			if !ok {
				return nil, invalid("line %d: bad version", lineNo)
			}
			p.version = int(v)

		case name == "#EXT-X-INDEPENDENT-SEGMENTS":
			if err := firstErr(noValue(), header()); err != nil {
				return nil, err
			}
			if p.independent {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			p.independent = true

		case kind.isMaster() && name == "#EXT-X-STREAM-INF":
			if err := needValue(); err != nil {
				return nil, err
			}
			attrs, err := normalizeStreamInf(value)
			if err != nil {
				return nil, invalid("line %d: %v", lineNo, err)
			}
			started = true
			pendingInf = true
			pendingValue = attrs

		case kind == Media && name == "#EXT-X-TARGETDURATION":
			if err := firstErr(needValue(), header()); err != nil {
				return nil, err
			}
			if p.targetDuration >= 0 {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			// ffmpeg はごく短い動画で 0 を書く
			v, ok := parseInt(value, 0, MaxSegmentSeconds)
			if !ok {
				return nil, invalid("line %d: bad target duration", lineNo)
			}
			p.targetDuration = int(v)

		case kind == Media && name == "#EXT-X-MEDIA-SEQUENCE":
			if err := firstErr(needValue(), header()); err != nil {
				return nil, err
			}
			if p.hasMediaSeq {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			v, ok := parseInt(value, 0, 1<<31-1)
			if !ok {
				return nil, invalid("line %d: bad media sequence", lineNo)
			}
			p.mediaSequence = v
			p.hasMediaSeq = true

		case kind == Media && name == "#EXT-X-PLAYLIST-TYPE":
			if err := firstErr(needValue(), header()); err != nil {
				return nil, err
			}
			if p.playlistType != "" {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			if value != "VOD" && value != "EVENT" {
				return nil, invalid("line %d: bad playlist type", lineNo)
			}
			p.playlistType = value

		case kind == Media && name == "#EXT-X-DISCONTINUITY":
			if err := noValue(); err != nil {
				return nil, err
			}
			if pendingDisc {
				return nil, invalid("line %d: duplicate %.40q", lineNo, name)
			}
			pendingDisc = true

		case kind == Media && name == "#EXTINF":
			if err := needValue(); err != nil {
				return nil, err
			}
			// 題（カンマの後ろ）は捨てる。カンマは必須（RFC 8216）。
			dur, _, ok := strings.Cut(value, ",")
			if !ok {
				return nil, invalid("line %d: #EXTINF without comma", lineNo)
			}
			if !validDuration(dur) {
				return nil, invalid("line %d: bad segment duration", lineNo)
			}
			started = true
			pendingInf = true
			pendingValue = dur

		case kind == Media && name == "#EXT-X-ENDLIST":
			if err := noValue(); err != nil {
				return nil, err
			}
			if pendingDisc {
				return nil, invalid("line %d: %.40q after #EXT-X-DISCONTINUITY", lineNo, name)
			}
			p.endList = true

		default:
			// 知らないタグ・その種類で使えないタグ・コメント
			return nil, invalid("line %d: tag not allowed: %.40q", lineNo, name)
		}
	}

	if pendingInf {
		return nil, invalid("tag without uri at end")
	}
	if pendingDisc {
		return nil, invalid("#EXT-X-DISCONTINUITY without segment")
	}
	switch kind {
	case Master, MusicMaster:
		if len(p.variants) == 0 {
			return nil, invalid("master playlist without variants")
		}
	case Media:
		if p.targetDuration < 0 {
			return nil, invalid("media playlist without #EXT-X-TARGETDURATION")
		}
		if len(p.segments) == 0 {
			return nil, invalid("media playlist without segments")
		}
	}

	out := p.render()
	if len(out) > maxBytes {
		return nil, invalid("normalized playlist too large")
	}
	return out, nil
}

// render は正規化した再生リストを書く。
func (p *playlist) render() []byte {
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n")
	if p.version != 0 {
		b.WriteString("#EXT-X-VERSION:" + strconv.Itoa(p.version) + "\n")
	}
	if p.independent {
		b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}
	if p.kind.isMaster() {
		for _, v := range p.variants {
			b.WriteString("#EXT-X-STREAM-INF:" + v.attrs + "\n" + v.uri + "\n")
		}
		return b.Bytes()
	}
	b.WriteString("#EXT-X-TARGETDURATION:" + strconv.Itoa(p.targetDuration) + "\n")
	if p.hasMediaSeq {
		b.WriteString("#EXT-X-MEDIA-SEQUENCE:" + strconv.FormatInt(p.mediaSequence, 10) + "\n")
	}
	if p.playlistType != "" {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:" + p.playlistType + "\n")
	}
	for _, s := range p.segments {
		if s.discontinuity {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		b.WriteString("#EXTINF:" + s.duration + ",\n" + s.uri + "\n")
	}
	if p.endList {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// parseInt は 10 進の整数（10 桁まで）を読み、[min, max] に入るか確かめる。
func parseInt(s string, min, max int64) (int64, bool) {
	if !intRe.MatchString(s) {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < min || v > max {
		return 0, false
	}
	return v, true
}

// validDuration は #EXTINF の秒数（10 進、MaxSegmentSeconds まで）を確かめる。
func validDuration(s string) bool {
	if !durationRe.MatchString(s) {
		return false
	}
	v, err := strconv.ParseFloat(s, 64)
	return err == nil && v >= 0 && v <= MaxSegmentSeconds
}

// streamInfAttrs は出力の属性の順。
var streamInfAttrs = []string{"BANDWIDTH", "AVERAGE-BANDWIDTH", "RESOLUTION", "CODECS", "FRAME-RATE"}

// normalizeStreamInf は #EXT-X-STREAM-INF の属性を確かめ、決まった順に並べ直す。
func normalizeStreamInf(s string) (string, error) {
	vals := make(map[string]string, len(streamInfAttrs))
	for {
		name, rest, ok := strings.Cut(s, "=")
		if !ok {
			return "", errors.New("stream-inf: attribute without value")
		}
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return "", errors.New("stream-inf: unterminated quoted string")
			}
			val, rest = rest[:end+2], rest[end+2:]
		} else if i := strings.IndexByte(rest, ','); i >= 0 {
			val, rest = rest[:i], rest[i:]
		} else {
			val, rest = rest, ""
		}

		if _, dup := vals[name]; dup {
			return "", errors.New("stream-inf: duplicate attribute")
		}
		switch name {
		case "BANDWIDTH", "AVERAGE-BANDWIDTH":
			v, ok := parseInt(val, 0, 9999999999)
			if !ok {
				return "", errors.New("stream-inf: bad bandwidth")
			}
			val = strconv.FormatInt(v, 10)
		case "RESOLUTION":
			if !resolutionRe.MatchString(val) {
				return "", errors.New("stream-inf: bad resolution")
			}
		case "CODECS":
			if len(val) < 2 || val[0] != '"' || val[len(val)-1] != '"' || !codecsRe.MatchString(val[1:len(val)-1]) {
				return "", errors.New("stream-inf: bad codecs")
			}
		case "FRAME-RATE":
			if !frameRateRe.MatchString(val) {
				return "", errors.New("stream-inf: bad frame rate")
			}
		default:
			return "", fmt.Errorf("stream-inf: attribute not allowed: %.40q", name)
		}
		vals[name] = val

		if rest == "" {
			break
		}
		// 次の属性はカンマの後ろ（末尾のカンマ・引用符の直後の文字は誤り）
		if rest[0] != ',' || len(rest) == 1 {
			return "", errors.New("stream-inf: bad attribute separator")
		}
		s = rest[1:]
	}
	if _, ok := vals["BANDWIDTH"]; !ok {
		return "", errors.New("stream-inf: BANDWIDTH is required")
	}
	parts := make([]string, 0, len(vals))
	for _, n := range streamInfAttrs {
		if v, ok := vals[n]; ok {
			parts = append(parts, n+"="+v)
		}
	}
	return strings.Join(parts, ","), nil
}

// CheckTSPrefix は MPEG-TS のセグメントの先頭（同期バイト 0x47 が 188 バイトごと）を確かめる。
// b は先頭の 188*3 バイト以上（ファイルがそれより短いなら全部）。188 の倍数でない短いファイルは誤り。
// b の中にある 188 バイトごとの位置はすべて 0x47 でなければならない。
func CheckTSPrefix(b []byte) error {
	if len(b) == 0 {
		return invalid("empty segment")
	}
	if len(b) < tsPacket*3 && len(b)%tsPacket != 0 {
		return invalid("short segment is not a multiple of %d bytes", tsPacket)
	}
	for i := 0; i < len(b); i += tsPacket {
		if b[i] != 0x47 {
			return invalid("missing ts sync byte at offset %d", i)
		}
	}
	return nil
}

// SniffImage は画像の先頭のバイトから種類を決める（JPEG・PNG・WebP・GIF だけ）。
// SVG・HTML などは ok=false。マジックの後ろの形も見る（PNG は最初のチャンクが IHDR、JPEG は SOI の次が
// マーカー、GIF は論理画面の記述子まで、WebP は VP8 / VP8L / VP8X のチャンク）。先頭に HTML・SVG の印
// （HasMarkup）があれば、画像のマジックで始まっていても通さない（画像と HTML の両方として読める
// 「ポリグロット」）。本文の残りは MarkupScanner・MarkupReader で流しながら確かめる。
func SniffImage(b []byte) (contentType string, ok bool) {
	var ct string
	switch {
	case len(b) >= 4 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF && jpegMarker(b[3]):
		ct = "image/jpeg"
	case len(b) >= 16 && bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) && bytes.Equal(b[8:16], []byte("\x00\x00\x00\x0dIHDR")):
		ct = "image/png"
	case len(b) >= 10 && (bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))):
		ct = "image/gif"
	case len(b) >= 16 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")) &&
		(bytes.Equal(b[12:16], []byte("VP8 ")) || bytes.Equal(b[12:16], []byte("VP8L")) || bytes.Equal(b[12:16], []byte("VP8X"))):
		ct = "image/webp"
	default:
		return "", false
	}
	if HasMarkup(b) {
		return "", false
	}
	return ct, true
}

// jpegMarker は SOI（FF D8）の次の FF の後ろに来てよいマーカーか（APPn・DQT・DHT・SOFn・DRI・COM）。
func jpegMarker(m byte) bool {
	return (m >= 0xE0 && m <= 0xEF) || (m >= 0xC0 && m <= 0xCF && m != 0xC8) || m == 0xDB || m == 0xDD || m == 0xFE
}

// markupTokens は画像の中にあってはならない HTML・SVG・スクリプトの印（大文字・小文字は区別しない）。
// 圧縮された画像のデータに偶然現れにくい長さのものだけ（5 MiB の画像で偶然現れる見込みは 1 万分の 1 程度より小さい）。
var markupTokens = [][]byte{
	[]byte("<script"),
	[]byte("<!doctype"),
	[]byte("<html"),
	[]byte("<iframe"),
	[]byte("<object"),
	[]byte("<embed "),
	[]byte("<svg "),
	[]byte("<svg>"),
	[]byte("<body"),
	[]byte("javascript:"),
}

// maxMarkupToken は markupTokens のいちばん長いものの長さ。
const maxMarkupToken = len("javascript:")

// HasMarkup は b に HTML・SVG・スクリプトの印（markupTokens、大文字・小文字は区別しない）があるか。
func HasMarkup(b []byte) bool {
	for i := range b {
		c := b[i]
		if c != '<' && c != 'j' && c != 'J' {
			continue
		}
		for _, t := range markupTokens {
			if hasFoldPrefix(b[i:], t) {
				return true
			}
		}
	}
	return false
}

// hasFoldPrefix は b が t（小文字）で始まるか（ASCII の大文字・小文字は区別しない）。
func hasFoldPrefix(b, t []byte) bool {
	if len(b) < len(t) {
		return false
	}
	for k, c := range t {
		x := b[k]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if x != c {
			return false
		}
	}
	return true
}

// MarkupScanner は流れてくる画像の本文に HTML・SVG・スクリプトの印（HasMarkup）が無いかを、チャンクの境目を
// またいでも確かめる。ゼロ値で使える（先頭を SniffImage で確かめた本文なら、その先頭も Scan に渡してから残りを渡す）。
type MarkupScanner struct {
	tail []byte // これまでの最後の maxMarkupToken-1 バイト
}

// Scan は p を読み、境目をまたぐものも含めて印があれば true を返す。
func (s *MarkupScanner) Scan(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	if len(s.tail) > 0 {
		// 前の残りと p の先頭をつないだところ（境目をまたぐ印）
		n := min(len(p), maxMarkupToken-1)
		joined := make([]byte, 0, len(s.tail)+n)
		joined = append(append(joined, s.tail...), p[:n]...)
		if HasMarkup(joined) {
			return true
		}
	}
	if HasMarkup(p) {
		return true
	}
	t := append(s.tail, p[max(0, len(p)-(maxMarkupToken-1)):]...)
	if len(t) > maxMarkupToken-1 {
		t = t[len(t)-(maxMarkupToken-1):]
	}
	s.tail = append([]byte(nil), t...)
	return false
}

// ErrMarkup は画像の本文に HTML・SVG・スクリプトの印があったときの誤り（MarkupReader。errors.Is で ErrInvalid でもある）。
var ErrMarkup = fmt.Errorf("%w: markup in image", ErrInvalid)

// MarkupReader は R を読みながら S で確かめる（印があれば ErrMarkup を返し、その分は渡さない）。
type MarkupReader struct {
	R io.Reader
	S MarkupScanner
}

func (m *MarkupReader) Read(p []byte) (int, error) {
	n, err := m.R.Read(p)
	if n > 0 && m.S.Scan(p[:n]) {
		return 0, ErrMarkup
	}
	return n, err
}
