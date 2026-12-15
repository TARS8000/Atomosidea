// Package hls は相手から来た（または相手に渡す）HLS の再生リスト・セグメント・サムネイル画像を確かめる。
//
// 再生リストは「video-upload-api が作る形」だけを通し、作り直した（正規化した）ものを返す。
// URI は相対パスで、マスターなら "<数字>p/playlist.m3u8"、メディアなら "segment<数字>.ts" だけ。
// 絶対 URL・".."・EXT-X-KEY・EXT-X-MAP・EXT-X-SESSION-*・EXT-X-MEDIA（URI 付き）などは誤り。
// 知らないタグは誤り（壊れた・細工されたものを黙って通さない）。
package hls

import "errors"

// ErrInvalid は形が違うときの誤り（errors.Is で判定する）。
var ErrInvalid = errors.New("hls: invalid content")

// PlaylistKind は再生リストの種類。
type PlaylistKind int

const (
	Master PlaylistKind = iota + 1 // 動画 ID 直下の playlist.m3u8
	Media                          // "<数字>p/playlist.m3u8"
)

// KindForPath は HLS のパス（protocol.HLSPathRe に合うもの）から再生リストの種類を返す。
func KindForPath(hlsPath string) PlaylistKind {
	panic("TODO")
}

// ValidatePlaylist は再生リストを確かめ、正規化したものを返す（上限は protocol.MaxPlaylistBytes）。
// 許すタグ：
//   共通：#EXTM3U（1 行目）、#EXT-X-VERSION:<1-10>、#EXT-X-INDEPENDENT-SEGMENTS
//   マスター：#EXT-X-STREAM-INF:<属性>（BANDWIDTH・AVERAGE-BANDWIDTH・RESOLUTION・CODECS・FRAME-RATE だけ、値も形を確かめる）の次の行に URI
//   メディア：#EXT-X-TARGETDURATION、#EXT-X-MEDIA-SEQUENCE、#EXT-X-PLAYLIST-TYPE:VOD|EVENT、#EXTINF:<秒>,[題]、
//            #EXT-X-DISCONTINUITY、#EXT-X-ENDLIST、#EXT-X-PROGRAM-DATE-TIME は不可
// 空行は捨てる。CRLF は LF にする。URI の数はマスター 16・メディア 20000 まで。
func ValidatePlaylist(data []byte, kind PlaylistKind) ([]byte, error) {
	panic("TODO")
}

// CheckTSPrefix は MPEG-TS のセグメントの先頭（同期バイト 0x47 が 188 バイトごと）を確かめる。
// b は先頭の 188*3 バイト以上（ファイルがそれより短いなら全部）。188 の倍数でない短いファイルは誤り。
func CheckTSPrefix(b []byte) error {
	panic("TODO")
}

// SniffImage は画像の先頭のバイトから種類を決める（JPEG・PNG・WebP・GIF だけ）。
// SVG・HTML などは ok=false。
func SniffImage(b []byte) (contentType string, ok bool) {
	panic("TODO")
}
