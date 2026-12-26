package core

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"aurora-link/internal/hls"
)

const (
	// mediaCSP は HLS・画像の応答に付ける CSP（nginx の MinIO の配信と同じ）。
	mediaCSP = "default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox"
	// mediaCacheControl は HLS・画像の Cache-Control。
	mediaCacheControl = "private, max-age=300"
	// masterPlaylistCacheControl は動画のマスタープレイリスト（画質の一覧）の Cache-Control。
	// 動画は先に 360p だけで公開し、あとで高い画質を足してマスターを差し替えるので、覚えさせない。
	masterPlaylistCacheControl = "no-cache"
	jsonContentType            = "application/json; charset=utf-8"
)

// writeJSON は JSON を返す（Cache-Control: no-store）。
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"internal"}`)
	}
	writeRawJSON(w, status, b)
}

func writeRawJSON(w http.ResponseWriter, status int, b []byte) {
	setJSONHeaders(w.Header(), len(b))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// setJSONHeaders は JSON の応答のヘッダーを付ける（n は本文のバイト数）。
func setJSONHeaders(h http.Header, n int) {
	h.Set("Content-Type", jsonContentType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(n))
}

// writeError は {"error":"<短い理由>"} を返す。
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not_found")
}

// setMediaHeaders は HLS・画像の応答のヘッダーを付ける（相手・この鯖の言い分は使わない）。
func setMediaHeaders(h http.Header, contentType string, size int64) {
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", mediaCacheControl)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", mediaCSP)
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
}

// errHLSUnavailable は hls の関数が使えない（まだ実装されていない・内部で落ちた）とき。安全側で失敗にする。
var errHLSUnavailable = errors.New("hls check unavailable")

// validatePlaylist は hls.ValidatePlaylist を呼ぶ（落ちたら誤りにする）。
func validatePlaylist(data []byte, hlsPath string) (out []byte, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, errHLSUnavailable
		}
	}()
	return hls.ValidatePlaylist(data, hls.KindForPath(hlsPath))
}

// validateMusicPlaylist は曲の再生リストを hls.ValidatePlaylist で確かめる（落ちたら誤りにする）。
func validateMusicPlaylist(data []byte, hlsPath string) (out []byte, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, errHLSUnavailable
		}
	}()
	return hls.ValidatePlaylist(data, hls.MusicKindForPath(hlsPath))
}

// checkTSPrefix は hls.CheckTSPrefix を呼ぶ（落ちたら誤りにする）。
func checkTSPrefix(b []byte) (err error) {
	defer func() {
		if recover() != nil {
			err = errHLSUnavailable
		}
	}()
	return hls.CheckTSPrefix(b)
}

// sniffImage は hls.SniffImage を呼ぶ（落ちたら画像でないことにする）。
func sniffImage(b []byte) (ct string, ok bool) {
	defer func() {
		if recover() != nil {
			ct, ok = "", false
		}
	}()
	return hls.SniffImage(b)
}

// markupGuard は画像の残りの本文を、HTML・SVG の印（hls.HasMarkup）が無いか確かめながら読む io.Reader
// （印があれば hls.ErrMarkup。streamBody が接続を切る）。prefix は確かめ済みの先頭（境目をまたぐ印のため）。
func markupGuard(prefix []byte, rest io.Reader) io.Reader {
	g := &hls.MarkupReader{R: rest}
	g.S.Scan(prefix)
	return g
}

// tsPrefixLen は TS の先頭を確かめるのに読む長さ。
const tsPrefixLen = 188 * 3

// imageSniffLen は画像の種類を確かめるのに読む長さ（edge と同じ）。
const imageSniffLen = 512
