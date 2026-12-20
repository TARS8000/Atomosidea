package edge

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/hls"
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

	// core の一覧を読む上限（説明 5000 文字がすべて 6 バイトに逃がされても 100 件が収まる大きさ）。
	// 相手には MaxJSONBytes に収めて（後ろの項目を落として）渡す
	coreListMaxBytes = 4 << 20

	userAgent = "aurora-link"
)

// expect は応答に期待する値（hello のノード ID、詳細の動画 ID）。
type expect struct {
	nodeID  string
	videoID string
	// maxBytes は読む本文の上限（0 なら route.MaxBytes()）。core の一覧は大きめに読んで、相手には収めて渡す
	maxBytes int64
	// pace は動画（TS・サムネイル）を書く前に呼ぶ帯域の上限（nil なら制限なし。false なら打ち切る）
	pace func(n int) bool
	// budget はアプリのファイルの予算を取る（取り込む側だけ。size は Content-Length、分からなければ負）。
	// 誤り（apps.ErrBudget）なら 403 "app too large" を返して overBudget を呼ぶ。nil なら予算を見ない（core の応答）
	budget     func(size int64) (*apps.Ticket, error)
	overBudget func(detail string)
}

// hasQuery は検索語（?q=）を受ける一覧か（動画・ゲーム・静的サイト・チーム・音楽）。
func hasQuery(k protocol.Kind) bool {
	return k == protocol.KindVideoList || k == protocol.KindAppList || k == protocol.KindTeamList || k == protocol.KindMusicList
}

// bufferedJSON は本文を溜めて検査する JSON・プレイリストの種類か（溜める枠 inBuf・outBuf を使う）。
func bufferedJSON(k protocol.Kind) bool {
	switch k {
	case protocol.KindHello, protocol.KindVideoList, protocol.KindVideoDetail, protocol.KindPlaylist,
		protocol.KindAppList, protocol.KindAppDetail, protocol.KindTeamList, protocol.KindTeamDetail, protocol.KindTeamPosts,
		protocol.KindMusicList, protocol.KindMusicDetail, protocol.KindMusicPlaylist:
		return true
	}
	return false
}

// reportFunc は中身の誤りを知らせる（相手なら点数、core なら記録だけ）。
type reportFunc func(kind monitor.Kind, detail string)

// cacheControlFor は応答の Cache-Control を決める。
// 動画のマスタープレイリスト（画質の一覧）は覚えさせない（no-cache）。相手の鯖は動画を先に 360p だけで公開し、
// あとで高い画質を足してマスターを差し替えるため、覚えると高い画質がしばらく選べない。
func cacheControlFor(route protocol.Route) string {
	if (route.Kind == protocol.KindPlaylist || route.Kind == protocol.KindMusicPlaylist) && route.HLSPath == "playlist.m3u8" {
		return "no-cache"
	}
	switch route.Kind {
	case protocol.KindThumbnail, protocol.KindPlaylist, protocol.KindSegment, protocol.KindAppThumbnail, protocol.KindAppFile,
		protocol.KindMusicCover, protocol.KindMusicPlaylist, protocol.KindMusicSegment:
		return "private, max-age=300"
	}
	return "no-store"
}

// writeBody は検査済みの本文を書く（Content-Type はこちらで決めたものだけ）。
func writeBody(w http.ResponseWriter, route protocol.Route, body []byte) {
	h := w.Header()
	h.Set("Content-Type", route.ContentType())
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", cacheControlFor(route))
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// relay は上流（相手か core）の 200 の応答を検査して w に書く。
// 中身の誤りは report に渡す。ok=false なら何も書いていないので、呼び出し側が 502 を書く。
// 流し始めたあとの誤りは report してから接続を切る（panic(http.ErrAbortHandler)。途中で切れた応答は完全に見えない）。
func (n *Node) relay(w http.ResponseWriter, resp *http.Response, route protocol.Route, exp expect, report reportFunc) (hello *protocol.Hello, ok bool) {
	max := route.MaxBytes()
	if exp.maxBytes > 0 {
		max = exp.maxBytes
	}
	if max <= 0 {
		return nil, false
	}
	// アプリのファイルは streamAppFile が決まった順（4.13.5）で確かめる
	if route.Kind != protocol.KindAppFile && resp.ContentLength > max {
		report(monitor.KindOversizeResp, fmt.Sprintf("%s: content-length %d > %d", route.Kind, resp.ContentLength, max))
		return nil, false
	}
	switch route.Kind {
	case protocol.KindHello, protocol.KindVideoList, protocol.KindVideoDetail, protocol.KindAppList, protocol.KindAppDetail,
		protocol.KindTeamList, protocol.KindTeamDetail, protocol.KindTeamPosts, protocol.KindMusicList, protocol.KindMusicDetail:
		body, ok := readCapped(resp.Body, max, route, report)
		if !ok {
			return nil, false
		}
		out, h, err := cleanJSON(route, body, exp)
		if err != nil {
			report(monitor.KindInvalidResponse, err.Error())
			return nil, false
		}
		writeBody(w, route, out)
		return h, true
	case protocol.KindPlaylist, protocol.KindMusicPlaylist:
		body, ok := readCapped(resp.Body, max, route, report)
		if !ok {
			return nil, false
		}
		kind := n.chk.KindForPath(route.HLSPath)
		if route.Kind == protocol.KindMusicPlaylist {
			kind = hls.MusicKindForPath(route.HLSPath)
		}
		out, err := n.chk.ValidatePlaylist(body, kind)
		if err != nil || len(out) == 0 || int64(len(out)) > max {
			report(monitor.KindInvalidResponse, "playlist rejected")
			return nil, false
		}
		writeBody(w, route, out)
		return nil, true
	case protocol.KindSegment, protocol.KindMusicSegment:
		return nil, n.streamSegment(w, resp, route, report, exp.pace)
	case protocol.KindThumbnail, protocol.KindAppThumbnail, protocol.KindMusicCover:
		return nil, n.streamThumbnail(w, resp, route, report, exp.pace)
	case protocol.KindAppFile:
		return nil, n.streamAppFile(w, resp, route, report, exp)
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
		// 要素を 1 つずつ読む（{"videos":[0,0,...]} で検査の前に大量のメモリを使わせない）
		l, err := protocol.DecodeVideoList(body)
		if err != nil {
			return nil, nil, fmt.Errorf("video list: %w", err)
		}
		if err := l.Clean(); err != nil {
			return nil, nil, fmt.Errorf("video list: %w", err)
		}
		// 作り直した JSON が上限を超えるなら（"&" などは 6 バイトになる）後ろの項目を落とす
		out, _, err := protocol.MarshalVideoList(l, protocol.MaxJSONBytes)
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
	case protocol.KindAppList:
		l, err := protocol.DecodeAppList(body)
		if err != nil {
			return nil, nil, fmt.Errorf("app list: %w", err)
		}
		if err := l.Clean(route.App); err != nil {
			return nil, nil, fmt.Errorf("app list: %w", err)
		}
		out, _, err := protocol.MarshalAppList(l, protocol.MaxJSONBytes)
		return out, nil, err
	case protocol.KindAppDetail:
		var a protocol.App
		if err := json.Unmarshal(body, &a); err != nil {
			return nil, nil, errors.New("app: bad json")
		}
		if err := a.Clean(route.App); err != nil {
			return nil, nil, fmt.Errorf("app: %w", err)
		}
		if a.ID != route.AppID {
			return nil, nil, errors.New("app: id differs from request")
		}
		out, err := json.Marshal(a)
		return out, nil, err
	case protocol.KindTeamList:
		// 要素を 1 つずつ読む（4.15.2）
		l, err := protocol.DecodeTeamList(body)
		if err != nil {
			return nil, nil, fmt.Errorf("team list: %w", err)
		}
		if err := l.Clean(); err != nil {
			return nil, nil, fmt.Errorf("team list: %w", err)
		}
		out, _, err := protocol.MarshalTeamList(l, protocol.MaxJSONBytes)
		return out, nil, err
	case protocol.KindTeamDetail:
		var t protocol.Team
		if err := json.Unmarshal(body, &t); err != nil {
			return nil, nil, errors.New("team: bad json")
		}
		if err := t.Clean(); err != nil {
			return nil, nil, fmt.Errorf("team: %w", err)
		}
		if t.Token != route.TeamToken {
			return nil, nil, errors.New("team: token differs from request")
		}
		out, err := json.Marshal(t)
		return out, nil, err
	case protocol.KindTeamPosts:
		l, err := protocol.DecodeTeamPostList(body)
		if err != nil {
			return nil, nil, fmt.Errorf("team posts: %w", err)
		}
		if err := l.Clean(); err != nil {
			return nil, nil, fmt.Errorf("team posts: %w", err)
		}
		// 本文が長いと 1 MiB を超えうる。収まらなければ後ろ（古い投稿）を落とす
		out, _, err := protocol.MarshalTeamPostList(l, protocol.MaxJSONBytes)
		return out, nil, err
	case protocol.KindMusicList:
		// 要素を 1 つずつ読む（4.16.2）
		l, err := protocol.DecodeMusicList(body)
		if err != nil {
			return nil, nil, fmt.Errorf("music list: %w", err)
		}
		if err := l.Clean(); err != nil {
			return nil, nil, fmt.Errorf("music list: %w", err)
		}
		out, _, err := protocol.MarshalMusicList(l, protocol.MaxJSONBytes)
		return out, nil, err
	case protocol.KindMusicDetail:
		var m protocol.Music
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, nil, errors.New("music: bad json")
		}
		if err := m.Clean(); err != nil {
			return nil, nil, fmt.Errorf("music: %w", err)
		}
		if m.ID != route.MusicID {
			return nil, nil, errors.New("music: id differs from request")
		}
		out, err := json.Marshal(m)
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
func (n *Node) streamSegment(w http.ResponseWriter, resp *http.Response, route protocol.Route, report reportFunc, pace func(int) bool) bool {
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
	h.Set("Cache-Control", cacheControlFor(route))
	h.Set("X-Content-Type-Options", "nosniff")
	if cl > 0 {
		h.Set("Content-Length", strconv.FormatInt(cl, 10))
	}
	w.WriteHeader(http.StatusOK)
	if pace != nil && !pace(len(prefix)) {
		abort()
	}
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
			if pace != nil && !pace(m) {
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
func (n *Node) streamThumbnail(w http.ResponseWriter, resp *http.Response, route protocol.Route, report reportFunc, pace func(int) bool) bool {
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
	// 本文の残りにも HTML・SVG の印が無いか（画像と HTML の両方として読めるものを渡さない）
	var markup hls.MarkupScanner
	markup.Scan(prefix)
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", cacheControlFor(route))
	h.Set("X-Content-Type-Options", "nosniff")
	if cl >= 0 {
		h.Set("Content-Length", strconv.FormatInt(cl, 10))
	}
	w.WriteHeader(http.StatusOK)
	if pace != nil && !pace(len(prefix)) {
		abort()
	}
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
			if markup.Scan(buf[:m]) {
				report(monitor.KindInvalidResponse, "thumbnail: markup in image")
				abort()
			}
			if pace != nil && !pace(m) {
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

// streamAppFile はゲーム・静的サイトのファイルを、決まった順（Docs/AuroraLink.md 4.13.5）で確かめてから流す。
//  1. Content-Encoding（値を問わない）があれば invalid_response（決まりどおりの edge・core は付けない）
//  2. X-Aurora-Encoding は無いか、ちょうど "gzip" の 1 つで、パスが Encoded のときだけ。ほかは invalid_response
//  3. Content-Length が MaxAppFileBytes を超えれば oversize_response
//  4. 予算（exp.budget。取り込む側だけ）。超えれば 403 "app too large" と exp.overBudget
//  5. 先頭（apps.CheckPrefix）。だめなら invalid_response
//  6. 流しながら：上限（oversize_response）・画像の残りの印（invalid_response）・予算・帯域。上流が途中で切れたのは点数にしない
//  7. 相手のほかのヘッダーは読まない・渡さない。返すのは決めた Content-Type・Content-Length・X-Aurora-Encoding・
//     Cache-Control・nosniff だけ
//
// 戻り値は w に何か書いたか（false なら呼び出し側が 502 などを書く）。流し始めたあとの誤りは接続を切る。
func (n *Node) streamAppFile(w http.ResponseWriter, resp *http.Response, route protocol.Route, report reportFunc, exp expect) bool {
	ap, ok := route.AppPath()
	if !ok {
		return false
	}
	if len(resp.Header.Values("Content-Encoding")) > 0 {
		report(monitor.KindInvalidResponse, "app file: content-encoding")
		return false
	}
	gzipped := false
	switch vals := resp.Header.Values(protocol.HeaderAppEncoding); {
	case len(vals) == 0:
	case len(vals) == 1 && vals[0] == protocol.AppEncodingGzip && ap.Encoded:
		gzipped = true
	default:
		report(monitor.KindInvalidResponse, "app file: bad "+protocol.HeaderAppEncoding)
		return false
	}
	max := route.MaxBytes()
	cl := resp.ContentLength
	if cl > max {
		report(monitor.KindOversizeResp, fmt.Sprintf("app file: content-length %d > %d", cl, max))
		return false
	}
	var ticket *apps.Ticket
	overBudget := func(detail string) {
		if exp.overBudget != nil {
			exp.overBudget(detail)
		}
	}
	if exp.budget != nil {
		t, err := exp.budget(cl)
		if err != nil {
			overBudget("app file: budget exceeded")
			writeError(w, http.StatusForbidden, "app too large")
			return true
		}
		ticket = t
	}
	prefix, complete, ok := readPrefix(resp.Body, apps.PrefixLen, cl)
	if !ok {
		return false
	}
	if apps.CheckPrefix(ap, gzipped, prefix) != nil {
		report(monitor.KindInvalidResponse, "app file: content does not match ."+ap.Ext)
		return false
	}
	if ticket.Add(int64(len(prefix))) != nil {
		overBudget("app file: budget exceeded")
		writeError(w, http.StatusForbidden, "app too large")
		return true
	}
	scan := apps.ScanMarkup(ap, gzipped)
	var markup hls.MarkupScanner
	if scan {
		markup.Scan(prefix)
	}
	h := w.Header()
	h.Set("Content-Type", ap.ContentType(gzipped))
	h.Set("Cache-Control", cacheControlFor(route))
	h.Set("X-Content-Type-Options", "nosniff")
	if gzipped {
		h.Set(protocol.HeaderAppEncoding, protocol.AppEncodingGzip)
	}
	if cl >= 0 {
		h.Set("Content-Length", strconv.FormatInt(cl, 10))
	}
	w.WriteHeader(http.StatusOK)
	if exp.pace != nil && !exp.pace(len(prefix)) {
		abort()
	}
	if _, err := w.Write(prefix); err != nil || complete {
		return true
	}
	total := int64(len(prefix))
	buf := make([]byte, copyChunk)
	for {
		m, err := resp.Body.Read(buf)
		if m > 0 {
			if total+int64(m) > max {
				report(monitor.KindOversizeResp, fmt.Sprintf("app file: body > %d", max))
				abort()
			}
			if scan && markup.Scan(buf[:m]) {
				report(monitor.KindInvalidResponse, "app file: markup in image")
				abort()
			}
			if ticket.Add(int64(m)) != nil {
				overBudget("app file: budget exceeded while streaming")
				abort()
			}
			if exp.pace != nil && !exp.pace(m) {
				abort()
			}
			if _, werr := w.Write(buf[:m]); werr != nil {
				return true // 受け手が切った
			}
			total += int64(m)
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			abort() // 上流が途中で切れた（点数にしない）
		}
	}
}
