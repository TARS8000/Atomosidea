package edge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
)

// 中身の検査と流し方の決まり。
const (
	tsPacket       = 188
	tsSync         = 0x47
	tsPrefixLen    = tsPacket * 3
	imagePrefixLen = 512
	copyChunk      = 32 << 10

	// 本文を溜める取り次ぎ（JSON・再生リスト）の同時の数（メモリの上限のため）
	maxBufferedRelays = 16
	bufWait           = 5 * time.Second

	userAgent = "aurora-link"
)

// expect は応答に期待する値（hello のノード ID、詳細の動画 ID）。
type expect struct {
	nodeID  string
	videoID string
}

// reportFunc は中身の誤りを知らせる（相手なら点数、core なら記録だけ）。
type reportFunc func(kind monitor.Kind, detail string)

// acquireBuf は本文を溜める枠を取る（bufWait まで待つ）。
func (n *Node) acquireBuf(ctx context.Context) (release func(), ok bool) {
	t := time.NewTimer(bufWait)
	defer t.Stop()
	select {
	case n.bufSem <- struct{}{}:
		return func() { <-n.bufSem }, true
	case <-ctx.Done():
		return nil, false
	case <-t.C:
		return nil, false
	}
}

func cacheControlFor(k protocol.Kind) string {
	switch k {
	case protocol.KindThumbnail, protocol.KindPlaylist, protocol.KindSegment:
		return "private, max-age=300"
	}
	return "no-store"
}

// writeBody は検査済みの本文を書く（Content-Type はこちらで決めたものだけ）。
func writeBody(w http.ResponseWriter, contentType string, k protocol.Kind, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", cacheControlFor(k))
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// relay は上流（相手か core）の 200 の応答を検査して w に書く。
// 中身の誤りは report に渡す。ok=false なら何も書いていないので、呼び出し側が 502 を書く。
// 流し始めたあとの誤りは report してから接続を切る（panic(http.ErrAbortHandler)。途中で切れた応答は完全に見えない）。
func (n *Node) relay(w http.ResponseWriter, resp *http.Response, route protocol.Route, exp expect, report reportFunc) (hello *protocol.Hello, ok bool) {
	max := route.MaxBytes()
	if max <= 0 {
		return nil, false
	}
	if resp.ContentLength > max {
		report(monitor.KindOversizeResp, fmt.Sprintf("%s: content-length %d > %d", route.Kind, resp.ContentLength, max))
		return nil, false
	}
	switch route.Kind {
	case protocol.KindHello, protocol.KindVideoList, protocol.KindVideoDetail:
		body, ok := readCapped(resp.Body, max, route, report)
		if !ok {
			return nil, false
		}
		out, h, err := cleanJSON(route, body, exp)
		if err != nil {
			report(monitor.KindInvalidResponse, err.Error())
			return nil, false
		}
		writeBody(w, route.ContentType(), route.Kind, out)
		return h, true
	case protocol.KindPlaylist:
		body, ok := readCapped(resp.Body, max, route, report)
		if !ok {
			return nil, false
		}
		out, err := n.chk.ValidatePlaylist(body, n.chk.KindForPath(route.HLSPath))
		if err != nil || len(out) == 0 || int64(len(out)) > max {
			report(monitor.KindInvalidResponse, "playlist rejected")
			return nil, false
		}
		writeBody(w, route.ContentType(), route.Kind, out)
		return nil, true
	case protocol.KindSegment:
		return nil, n.streamSegment(w, resp, route, report)
	case protocol.KindThumbnail:
		return nil, n.streamThumbnail(w, resp, route, report)
	}
	return nil, false
}

// readCapped は本文を max バイトまで読む（超えたら KindOversizeResp）。通信の誤りは点数にしない。
func readCapped(body io.Reader, max int64, route protocol.Route, report reportFunc) ([]byte, bool) {
	b, err := io.ReadAll(io.LimitReader(body, max+1))
	if err != nil {
		return nil, false
	}
	if int64(len(b)) > max {
		report(monitor.KindOversizeResp, fmt.Sprintf("%s: body > %d", route.Kind, max))
		return nil, false
	}
	return b, true
}

// cleanJSON は JSON を決まりの型に読み、Clean して作り直す（知らない項目は落ちる）。
func cleanJSON(route protocol.Route, body []byte, exp expect) ([]byte, *protocol.Hello, error) {
	switch route.Kind {
	case protocol.KindHello:
		var h protocol.Hello
		if err := json.Unmarshal(body, &h); err != nil {
			return nil, nil, errors.New("hello: bad json")
		}
		if err := h.Clean(); err != nil {
			return nil, nil, fmt.Errorf("hello: %w", err)
		}
		if exp.nodeID != "" && h.NodeID != exp.nodeID {
			return nil, nil, errors.New("hello: node id differs from peer")
		}
		out, err := json.Marshal(h)
		return out, &h, err
	case protocol.KindVideoList:
		var l protocol.VideoList
		if err := json.Unmarshal(body, &l); err != nil {
			return nil, nil, errors.New("video list: bad json")
		}
		if err := l.Clean(); err != nil {
			return nil, nil, fmt.Errorf("video list: %w", err)
		}
		out, err := json.Marshal(l)
		return out, nil, err
	case protocol.KindVideoDetail:
		var v protocol.Video
		if err := json.Unmarshal(body, &v); err != nil {
			return nil, nil, errors.New("video: bad json")
		}
		if err := v.Clean(); err != nil {
			return nil, nil, fmt.Errorf("video: %w", err)
		}
		if exp.videoID != "" && v.ID != exp.videoID {
			return nil, nil, errors.New("video: id differs from request")
		}
		out, err := json.Marshal(v)
		return out, nil, err
	}
	return nil, nil, errors.New("not json")
}

// abort は流し始めた応答を途中で切る。
func abort() { panic(http.ErrAbortHandler) }

// readPrefix は先頭の size バイト（短いファイルならその全部）を読む。complete は本文がそこで終わったか。
func readPrefix(body io.Reader, size int, contentLength int64) (prefix []byte, complete bool, ok bool) {
	buf := make([]byte, size)
	nr, err := io.ReadFull(body, buf)
	switch {
	case err == nil:
		return buf, contentLength == int64(size), true
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		// 長さが分かっていて足りないなら、通信が切れた
		if contentLength >= 0 && int64(nr) != contentLength {
			return nil, false, false
		}
		return buf[:nr], true, true
	default:
		return nil, false, false
	}
}

// streamSegment は TS のセグメントを、先頭を確かめてから流す。流しながら 188 バイトごとの同期バイトと大きさも確かめる。
func (n *Node) streamSegment(w http.ResponseWriter, resp *http.Response, route protocol.Route, report reportFunc) bool {
	max := route.MaxBytes()
	cl := resp.ContentLength
	if cl == 0 || (cl > 0 && cl%tsPacket != 0) {
		report(monitor.KindInvalidResponse, fmt.Sprintf("segment: length %d is not a multiple of 188", cl))
		return false
	}
	prefix, complete, ok := readPrefix(resp.Body, tsPrefixLen, cl)
	if !ok {
		return false
	}
	if len(prefix) == 0 || n.chk.CheckTSPrefix(prefix) != nil || syncMismatch(prefix, 0) {
		report(monitor.KindInvalidResponse, "segment: not MPEG-TS")
		return false
	}
	if complete && len(prefix)%tsPacket != 0 {
		report(monitor.KindInvalidResponse, "segment: partial packet")
		return false
	}
	h := w.Header()
	h.Set("Content-Type", route.ContentType())
	h.Set("Cache-Control", cacheControlFor(route.Kind))
	h.Set("X-Content-Type-Options", "nosniff")
	if cl > 0 {
		h.Set("Content-Length", strconv.FormatInt(cl, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(prefix); err != nil || complete {
		return true
	}
	total := int64(len(prefix))
	buf := make([]byte, copyChunk)
	for {
		m, err := resp.Body.Read(buf)
		if m > 0 {
			if total+int64(m) > max {
				report(monitor.KindOversizeResp, fmt.Sprintf("segment: body > %d", max))
				abort()
			}
			if syncMismatch(buf[:m], total) {
				report(monitor.KindInvalidResponse, "segment: lost MPEG-TS sync")
				abort()
			}
			if _, werr := w.Write(buf[:m]); werr != nil {
				return true // 受け手が切った
			}
			total += int64(m)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			abort() // 上流が途中で切れた
		}
	}
	if total%tsPacket != 0 {
		report(monitor.KindInvalidResponse, "segment: partial packet")
		abort()
	}
	return true
}

// syncMismatch は b（本文の off バイト目から）の中の 188 バイトごとの同期バイトが崩れているか。
func syncMismatch(b []byte, off int64) bool {
	first := (tsPacket - int(off%tsPacket)) % tsPacket
	for i := first; i < len(b); i += tsPacket {
		if b[i] != tsSync {
			return true
		}
	}
	return false
}

// streamThumbnail は画像の先頭で種類を決め（JPEG・PNG・WebP・GIF だけ）、大きさの上限まで流す。
func (n *Node) streamThumbnail(w http.ResponseWriter, resp *http.Response, route protocol.Route, report reportFunc) bool {
	max := route.MaxBytes()
	cl := resp.ContentLength
	prefix, complete, ok := readPrefix(resp.Body, imagePrefixLen, cl)
	if !ok {
		return false
	}
	ct, ok := n.chk.SniffImage(prefix)
	if !ok || len(prefix) == 0 {
		report(monitor.KindInvalidResponse, "thumbnail: not an allowed image")
		return false
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", cacheControlFor(route.Kind))
	h.Set("X-Content-Type-Options", "nosniff")
	if cl >= 0 {
		h.Set("Content-Length", strconv.FormatInt(cl, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(prefix); err != nil || complete {
		return true
	}
	total := int64(len(prefix))
	buf := make([]byte, copyChunk)
	for {
		m, err := resp.Body.Read(buf)
		if m > 0 {
			if total+int64(m) > max {
				report(monitor.KindOversizeResp, fmt.Sprintf("thumbnail: body > %d", max))
				abort()
			}
			if _, werr := w.Write(buf[:m]); werr != nil {
				return true
			}
			total += int64(m)
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			abort()
		}
	}
}

// newCoreClient は core の export API の利用者（プロキシなし・リダイレクトしない・圧縮しない）。
func newCoreClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DisableCompression:     true,
			MaxIdleConns:           32,
			MaxIdleConnsPerHost:    32,
			MaxConnsPerHost:        128,
			IdleConnTimeout:        60 * time.Second,
			ResponseHeaderTimeout:  15 * time.Second,
			MaxResponseHeaderBytes: 16 << 10,
			ForceAttemptHTTP2:      false,
			TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
