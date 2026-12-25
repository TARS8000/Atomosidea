package tcpbind

// WebSocket（https）で運ぶ道（Docs/AuroraLink.md 4.3.1）。
//
// 相手の鯖が https の入口（Tailscale Funnel・Cloudflare Tunnel・ふつうの逆プロキシ）しか持たず、WireGuard の UDP・TCP の
// ポートを外に開けられないときのための道。中身は TCP の道とまったく同じ（2 バイトの長さ＋WireGuard のメッセージ）で、
// それを WebSocket のバイナリのフレームに入れて運ぶだけ。WebSocket と TLS は「https の入口を通るための包み」で、
// 相手を確かめるのは今までどおり WireGuard の鍵とトンネルの中の mTLS（外側の TLS の証明書が偽物でも、鍵を持たない
// 相手とはハンドシェイクが通らない）。
//
//   - つなぎに行く側：接続先 "wss://host[:port]/path"（ポートの既定は 443）。名前を解決したあとのアドレスを
//     CheckDestination で確かめてから TCP でつなぎ、TLS（証明書はシステムの CA で確かめる。SNI は host）、
//     WebSocket のハンドシェイク（サブプロトコル aurora-link.v1）をしてから、TCP の道と同じ読み書きを始める。
//   - 待ち受け側：Options.WSListen（平文の HTTP。https の入口の後ろに置く）で GET Options.WSPath の Upgrade だけを受け、
//     受け付けたら TCP の道の受け付けた接続と同じ守り（数・回数・未認証の上限・AuthTimeout など）に渡す。
//     送信元は、すぐ前の相手が Options.WSTrustProxy に入るときだけ X-Real-IP を使う（入口の後ろではみな同じ IP に
//     見えるので、送信元ごとの上限が鯖全体の上限にならないように）。
//   - 外側の TLS の証明書は確かめる（入口の取り違え・横取りで、つながらないまま気づかないことを減らすため）。

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// WSScheme は WebSocket の接続先の書き方の頭。
	WSScheme = "wss://"
	// WSSubprotocol は WebSocket のサブプロトコル（Sec-WebSocket-Protocol）。両側でこれを求める。
	WSSubprotocol = "aurora-link.v1"
	// DefaultWSPath は待ち受けのパスの既定。
	DefaultWSPath = "/aurora-link/v1/tunnel"
	// MaxWSPathLen はパスの長さの上限。
	MaxWSPathLen = 128

	wsGUID             = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSFramePayload  = 1 << 20          // 1 つのデータのフレームの上限（こちらが送るのは 1 フレーム 64 KiB ほどまで）
	maxWSHandshakes    = 64               // 待ち受けで、まだ WebSocket になっていない接続の数の上限
	wsHandshakeTimeout = 10 * time.Second // 待ち受けで、依頼の頭を読み切るまで
	maxWSHeaderBytes   = 8 << 10
	maxWSRespHeader    = 16 << 10 // つなぎに行く側で、答えの頭として読む上限

	// 相手を確かめる前（待ち受け側は device が答える前、つなぎに行く側は相手から WireGuard のメッセージを受け取る前）に
	// 受けるデータのフレームの数の上限。正しい相手は 1 つのメッセージを 1 つのフレームで送り、確かめる前に送るのは
	// ハンドシェイクの始まりの数回（と、つなぎ直したあとの今のセッションのデータ数件）だけ（preAuthFrames）
	maxPreAuthWSFrames = 64
	// 相手を確かめたあとの、中身を運ばないフレーム（ping・pong・長さ 0 のデータ）の数の上限（件/秒と続けて受けられる数）。
	// こちらの作りは ping を送らない。入口（Cloudflare など）が送る ping は数十秒に 1 回ほど
	wsCtrlRate  = 5
	wsCtrlBurst = 20
)

var errBadWSFrame = errors.New("tcpbind: bad websocket frame")

// errWSControl は、相手を確かめる前の ping・pong・長さ 0 のデータのフレームか、確かめたあとでも数の上限を超えたもの。
var errWSControl = errors.New("tcpbind: websocket control frame not allowed")

// IsEndpoint は s が TCP の道（"tcp://" か "wss://"）の接続先か。
func IsEndpoint(s string) bool {
	return strings.HasPrefix(s, Scheme) || strings.HasPrefix(s, WSScheme)
}

// SplitWSEndpoint は "wss://host[:port]/path" を確かめて分ける。host は SplitHostPort と同じ決まり（小文字にする）、
// port の既定は 443、path は ValidWSPath を満たすこと（クエリ・フラグメント・利用者情報は誤り）。
func SplitWSEndpoint(ep string) (host string, port uint16, path string, err error) {
	if len(ep) > maxEndpointLen || !strings.HasPrefix(ep, WSScheme) {
		return "", 0, "", fmt.Errorf("tcpbind: endpoint must be %shost[:port]/path", WSScheme)
	}
	rest := ep[len(WSScheme):]
	i := strings.IndexByte(rest, '/')
	if i <= 0 {
		return "", 0, "", errors.New("endpoint: wss:// needs host and path")
	}
	hostport, path := rest[:i], rest[i:]
	if !ValidWSPath(path) {
		return "", 0, "", errors.New("endpoint: bad wss path")
	}
	if strings.ContainsAny(hostport, "@?#%\\ ") {
		return "", 0, "", errors.New("endpoint: bad wss host")
	}
	switch {
	case strings.HasPrefix(hostport, "["):
		if strings.HasSuffix(hostport, "]") {
			hostport += ":443"
		}
	case strings.Count(hostport, ":") == 0:
		hostport += ":443"
	}
	host, port, err = SplitHostPort(hostport)
	if err != nil {
		return "", 0, "", err
	}
	return host, port, path, nil
}

// ValidWSPath は WebSocket の待ち受けのパスの形（"/" で始まる 128 文字まで、区切りごとに英数字と "-" "." "_" "~"、
// 空の区切り・"."・".." なし、末尾の "/" なし）。
func ValidWSPath(p string) bool {
	if len(p) < 2 || len(p) > MaxWSPathLen || p[0] != '/' {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
			default:
				return false
			}
		}
	}
	return true
}

// canonicalWS は接続先の決まった書き方（ポートを必ず書く）。device の接続先の文字と、tunnel が渡す文字をそろえる。
func canonicalWS(host string, port uint16, path string) string {
	return WSScheme + net.JoinHostPort(host, strconv.Itoa(int(port))) + path
}

// ---- つなぎに行く側 ----

// dialWS は "wss://..." の宛先（key は canonicalWS の形）へつなぎ、WebSocket の接続を返す。
func (s *session) dialWS(ctx context.Context, d *net.Dialer, key string) (net.Conn, error) {
	host, port, path, err := SplitWSEndpoint(key)
	if err != nil {
		return nil, err
	}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, ServerName: host, RootCAs: s.b.opts.WSRootCAs}
	tc := tls.Client(raw, cfg)
	if dl, ok := ctx.Deadline(); ok {
		_ = tc.SetDeadline(dl)
	}
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("tls: %w", err)
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	wsKey := base64.StdEncoding.EncodeToString(nonce[:])
	hostHdr := host
	if strings.IndexByte(host, ':') >= 0 {
		hostHdr = "[" + host + "]"
	}
	if port != 443 {
		hostHdr += ":" + strconv.Itoa(int(port))
	}
	reqText := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + hostHdr + "\r\n" +
		"User-Agent: aurora-edge\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: " + WSSubprotocol + "\r\n\r\n"
	if _, err := io.WriteString(tc, reqText); err != nil {
		_ = tc.Close()
		return nil, err
	}
	// 答えの頭の大きさに上限を置く（悪い入口・相手が大きなヘッダーを流し続けてメモリを食わないように）。
	// 101 を読み終えたら上限を外す（そのあとは WebSocket のフレームで、フレームの大きさの上限がある）
	lr := &liftLimitReader{r: tc, n: maxWSRespHeader}
	br := bufio.NewReaderSize(lr, readBufferSize)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("websocket: %w", err)
	}
	_ = resp.Body.Close()
	lr.lift()
	switch {
	case resp.StatusCode != http.StatusSwitchingProtocols:
		err = fmt.Errorf("websocket: status %d", resp.StatusCode)
	case !headerHasToken(resp.Header, "Upgrade", "websocket"), !headerHasToken(resp.Header, "Connection", "upgrade"):
		err = errors.New("websocket: not upgraded")
	case resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(wsKey):
		err = errors.New("websocket: bad accept")
	case resp.Header.Get("Sec-WebSocket-Protocol") != WSSubprotocol:
		err = errors.New("websocket: subprotocol not accepted")
	}
	if err != nil {
		_ = tc.Close()
		return nil, err
	}
	_ = tc.SetDeadline(time.Time{})
	return &wsConn{Conn: tc, br: br, client: true}, nil
}

// liftLimitReader は lift するまで n バイトまでしか読ませない（超えたら誤り）。読むのは 1 つのゴルーチンだけ。
type liftLimitReader struct {
	r      io.Reader
	n      int64
	lifted bool
}

func (l *liftLimitReader) Read(p []byte) (int, error) {
	if l.lifted {
		return l.r.Read(p)
	}
	if l.n <= 0 {
		return 0, errors.New("websocket: response header too large")
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

func (l *liftLimitReader) lift() { l.lifted = true }

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// headerHasToken はカンマ区切りのヘッダーに token があるか（大文字・小文字を問わない）。
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// ---- 待ち受け側 ----

// startWS は WebSocket の待ち受けを始める（s.mu の外、Open の中から）。
func (s *session) startWS(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.wsLn = &capListener{Listener: ln, max: int64(s.b.opts.MaxConns + maxWSHandshakes), b: s.b}
	s.wsSrv = &http.Server{
		Handler:           http.HandlerFunc(s.serveWS),
		ReadHeaderTimeout: wsHandshakeTimeout,
		ReadTimeout:       wsHandshakeTimeout,
		WriteTimeout:      wsHandshakeTimeout,
		IdleTimeout:       wsHandshakeTimeout,
		MaxHeaderBytes:    maxWSHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.wsSrv.Serve(s.wsLn)
	}()
	return nil
}

// WSAddr は WebSocket の待ち受けのアドレス（試験用。待ち受けていなければ空）。
func (b *Bind) WSAddr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sess == nil || b.sess.wsLn == nil {
		return ""
	}
	return b.sess.wsLn.Addr().String()
}

func (s *session) serveWS(w http.ResponseWriter, r *http.Request) {
	opts := &s.b.opts
	if r.URL.Path != opts.WSPath || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if !headerHasToken(r.Header, "Upgrade", "websocket") || !headerHasToken(r.Header, "Connection", "upgrade") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || !validWSKey(key) ||
		!headerHasToken(r.Header, "Sec-WebSocket-Protocol", WSSubprotocol) {
		s.b.wsRefused.Add(1)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// aurora-edge は Origin を送らない。Origin の付いた依頼はブラウザー（悪いページを見た人のブラウザーで
	// 未認証の枠を埋めさせない。Cookie・Authorization は入口の nginx が消すので、もともと情報は渡らない）
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-WebSocket-Origin") != "" {
		s.b.wsRefused.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ap, ok := addrPortOf(stringAddr(r.RemoteAddr))
	if !ok {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ip := ap.Addr().Unmap()
	if opts.WSTrustProxy != nil && opts.WSTrustProxy(ip) {
		// 入口（nginx）が書いた本当の送信元。ポートは入口からの接続のもの（同じ NAT の後ろの 2 台を別の接続先にする）
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
			if a, err := netip.ParseAddr(v); err == nil && a.Zone() == "" {
				ip = a.Unmap()
			}
		}
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// 数の上限（送信元ごとの回数・数、未認証の枠、全体）は 101 を返す前に見て、断るなら HTTP で答える
	// （つなぎに行く側が「101 のあとすぐ閉じる」と区別できるように。つなぎに行く側は失敗として待ちを伸ばす）
	c, res := s.reserveInbound(netip.AddrPortFrom(ip, ap.Port()))
	switch res {
	case admitOK:
	case admitRateLimited, admitPerIP:
		w.Header().Set("Retry-After", "10")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	default:
		w.Header().Set("Retry-After", "30")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	nc, brw, err := hj.Hijack()
	if err != nil {
		c.close()
		return
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAccept(key) + "\r\n" +
		"Sec-WebSocket-Protocol: " + WSSubprotocol + "\r\n\r\n"
	_ = nc.SetDeadline(time.Now().Add(writeTimeout))
	if _, err := io.WriteString(nc, resp); err != nil {
		_ = nc.Close()
		c.close()
		return
	}
	_ = nc.SetDeadline(time.Time{})
	s.b.wsAccepted.Add(1)
	s.startInbound(c, &wsConn{Conn: nc, br: brw.Reader, remote: &net.TCPAddr{IP: ip.AsSlice(), Port: int(ap.Port())}, bad: &s.b.wsBadFrames})
}

func validWSKey(k string) bool {
	b, err := base64.StdEncoding.DecodeString(k)
	return err == nil && len(b) == 16
}

type stringAddr string

func (a stringAddr) Network() string { return "tcp" }
func (a stringAddr) String() string  { return string(a) }

// capListener は同時に開いている接続を max までにする（超えたら受け付けてすぐ閉じる）。
type capListener struct {
	net.Listener
	max int64
	n   atomic.Int64
	b   *Bind
}

func (l *capListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.n.Add(1) > l.max {
			l.n.Add(-1)
			l.b.rejected.Add(1)
			reject(c)
			continue
		}
		return &countedConn{Conn: c, l: l}, nil
	}
}

type countedConn struct {
	net.Conn
	l    *capListener
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.l.n.Add(-1) })
	return c.Conn.Close()
}

// ---- WebSocket の接続（バイナリのフレームの中身を続けて読む・書く） ----

// wsConn は WebSocket のバイナリのフレームの中身をひと続きのバイトとして読み書きする net.Conn。
// つなぎに行く側（client）は送るフレームをマスクし、受けるフレームはマスクなしを求める。待ち受け側は逆。
type wsConn struct {
	net.Conn
	br     *bufio.Reader
	client bool
	remote net.Addr // 待ち受け側で、X-Real-IP を使ったときの送信元
	// authed は相手を確かめたか（待ち受け側は tcpConn.authed、つなぎに行く側は tcpConn.gotMsg）。nil なら数えない（試験の道具）
	authed *atomic.Bool
	bad    *atomic.Uint64 // 制御のフレームの決まりで切った数（Counters.WSBadFrames。nil なら数えない）

	// 読む側（読むのは readLoop の 1 つのゴルーチンだけ）
	remain  int64
	masked  bool
	mask    [4]byte
	maskPos int
	preData int          // 相手を確かめる前に受けたデータのフレームの数
	ctrl    *rateLimiter // 確かめたあとの、中身を運ばないフレームの数

	wmu sync.Mutex
}

func (c *wsConn) RemoteAddr() net.Addr {
	if c.remote != nil {
		return c.remote
	}
	return c.Conn.RemoteAddr()
}

func (c *wsConn) Read(p []byte) (int, error) {
	for c.remain == 0 {
		if err := c.nextFrame(); err != nil {
			return 0, err
		}
	}
	if int64(len(p)) > c.remain {
		p = p[:c.remain]
	}
	n, err := c.br.Read(p)
	if c.masked {
		for i := 0; i < n; i++ {
			p[i] ^= c.mask[c.maskPos&3]
			c.maskPos++
		}
	}
	c.remain -= int64(n)
	return n, err
}

// noteIdle は中身を運ばないフレーム（ping・pong・長さ 0 のデータ）を数える。相手を確かめる前なら切る
// （こちらの作りは ping を送らず、正しい相手が確かめる前にこれらを送ることはない）。確かめたあとは数の上限を超えたら切る。
func (c *wsConn) noteIdle() error {
	if c.authed == nil {
		return nil
	}
	if !c.authed.Load() {
		return c.refuse()
	}
	if c.ctrl == nil {
		c.ctrl = newRateLimiter(wsCtrlRate, wsCtrlBurst)
	}
	if !c.ctrl.allow(time.Now()) {
		return c.refuse()
	}
	return nil
}

func (c *wsConn) refuse() error {
	if c.bad != nil {
		c.bad.Add(1)
	}
	return errWSControl
}

// nextFrame は次のフレームの頭を読む。データ（バイナリ・続き）なら c.remain に中身の長さを置く。
// 制御のフレームはここで済ませる（ping には pong、close なら io.EOF）。
func (c *wsConn) nextFrame() error {
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return err
	}
	fin := h[0]&0x80 != 0
	if h[0]&0x70 != 0 { // 拡張は使わない
		return errBadWSFrame
	}
	op := h[0] & 0x0f
	masked := h[1]&0x80 != 0
	if masked == c.client { // 待ち受け側へはマスクあり、つなぎに行く側へはマスクなし（RFC 6455 5.1）
		return errBadWSFrame
	}
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return err
		}
		n = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return err
		}
		u := binary.BigEndian.Uint64(b[:])
		if u > maxWSFramePayload {
			return errBadWSFrame
		}
		n = int64(u)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return err
		}
	}
	switch op {
	case 0x0, 0x2: // 続き・バイナリ
		if n > maxWSFramePayload {
			return errBadWSFrame
		}
		if n == 0 {
			return c.noteIdle()
		}
		if c.authed != nil && !c.authed.Load() {
			if c.preData++; c.preData > maxPreAuthWSFrames {
				return c.refuse()
			}
		}
		c.remain, c.masked, c.mask, c.maskPos = n, masked, mask, 0
		return nil
	case 0x8, 0x9, 0xA: // close・ping・pong
		if !fin || n > 125 {
			return errBadWSFrame
		}
		if op != 0x8 {
			if err := c.noteIdle(); err != nil {
				return err
			}
		}
		var buf [125]byte
		body := buf[:n]
		if _, err := io.ReadFull(c.br, body); err != nil {
			return err
		}
		if masked {
			for i := range body {
				body[i] ^= mask[i&3]
			}
		}
		switch op {
		case 0x8:
			_ = c.writeFrame(0x8, nil)
			return io.EOF
		case 0x9:
			if err := c.writeFrame(0xA, body); err != nil {
				return err
			}
		}
		return nil
	default: // テキスト・知らない種類
		return errBadWSFrame
	}
}

// Write は p を 1 つのバイナリのフレームで送る。
func (c *wsConn) Write(p []byte) (int, error) {
	if err := c.writeFrame(0x2, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) writeFrame(op byte, p []byte) error {
	hdr := make([]byte, 0, 14+len(p))
	hdr = append(hdr, 0x80|op)
	var mbit byte
	if c.client {
		mbit = 0x80
	}
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, mbit|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, mbit|126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(n))
	default:
		hdr = append(hdr, mbit|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	if c.client {
		var m [4]byte
		_, _ = rand.Read(m[:])
		hdr = append(hdr, m[:]...)
		start := len(hdr)
		hdr = append(hdr, p...)
		for i := range p {
			hdr[start+i] ^= m[i&3]
		}
	} else {
		hdr = append(hdr, p...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	// 書くたびに期限を置き直す（pong・close は読む側から書くので、writeLoop が前に置いた期限が過ぎていても
	// 誤りにならないように。相手が読まないときは writeTimeout で諦める）
	_ = c.Conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.Conn.Write(hdr)
	return err
}
