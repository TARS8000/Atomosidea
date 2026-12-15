// Package tcpbind は WireGuard のパケットを TCP で運ぶ conn.Bind（wireguard-go）。
//
// 1 つのパケット＝2 バイト（ビッグエンディアン）の長さ＋本体。長さ 0 と 65535 を超えるものは誤りとして切る。
// 待ち受け側の守り：
//   - 同時の接続数は MaxConns、同じ送信元 IP（IPv6 は /64）からは MaxConnsPerIP まで。超えたら受け付けてすぐ閉じる。
//   - 接続してから AuthTimeout のあいだに WireGuard の device がその接続へ 1 度も送らなければ切る
//     （device が送るのは正しいハンドシェイクを受けたあとだけなので、鍵を知らない相手は何も受け取れずに切られる）。
//   - IdleTimeout のあいだ何も来なければ切る。
//
// つなぎに行く側：Send の宛先が "tcp://host:port" で、その宛先への接続がなければ DialTimeout でつなぐ。
// 切れていたら次の Send でつなぎ直す（WireGuard の keepalive・再送に任せる）。
// つなぐ先は名前を解決したあとのアドレスで確かめる（CheckDestination）。ループバック・未指定・マルチキャスト・
// リンクローカル（169.254.0.0/16 のクラウドのメタデータ、fe80::/10）にはつながない（AllowLoopback は試験だけ）。
//
// 補足：
//   - 待ち受けで受け付けた接続は 1 本ずつ別の Endpoint になる。その Endpoint への Send はその接続にだけ書く。
//   - device の負荷が高いときに mac1 だけで返す cookie reply（種類 3）は、相手の鍵を確かめた印にしない。
//   - Send は待たない（接続ごとの送信の待ち行列に積み、溢れたら捨てる。UDP と同じ扱い）。
//     つなぐのも裏で行うので、device の送信の流れを止めない。
//   - Close で待ち受け・すべての接続・つなぎかけを閉じ、ゴルーチンが全部終わるまで待つ。
package tcpbind

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

// Options は Bind の設定。
type Options struct {
	ListenPort    int           // 0 なら待ち受けない（負なら空いているポートを選ぶ。試験用。開け直しても同じポート）
	MaxConns      int           // 既定 256
	MaxConnsPerIP int           // 既定 8
	AuthTimeout   time.Duration // 既定 10 秒
	IdleTimeout   time.Duration // 既定 180 秒
	DialTimeout   time.Duration // 既定 10 秒
	AllowLoopback bool          // ループバック（127.0.0.0/8・::1）へもつなぐ（試験だけ。AURORA_ALLOW_LOOPBACK_ENDPOINTS）
	Logger        *slog.Logger
}

const (
	// MaxPacketSize は 1 つのフレームの本体の最大（2 バイトの長さで表せる最大）。
	MaxPacketSize = 65535

	// Scheme は接続先の書き方の頭。
	Scheme = "tcp://"

	defaultMaxConns      = 256
	defaultMaxConnsPerIP = 8
	defaultAuthTimeout   = 10 * time.Second
	defaultIdleTimeout   = 180 * time.Second
	defaultDialTimeout   = 10 * time.Second

	headerSize        = 2
	recvQueueLen      = 128              // 全接続で共有する受信の待ち行列（件数）
	sendQueueLen      = 512              // 接続ごとの送信の待ち行列（件数）
	maxSendQueueBytes = 1 << 20          // 接続ごとの送信の待ち行列（バイト）
	maxWriteBatch     = 64               // 1 回の書き込みにまとめる件数
	writeTimeout      = 10 * time.Second // 1 回の書き込みの上限
	frameTimeout      = 30 * time.Second // 長さを読んでから本体を読み切るまでの上限
	readBufferSize    = 16 << 10
	dialBackoff       = time.Second // つなげなかった宛先へは少し待ってからつなぎ直す
	maxDialFailMemory = 1024
	smallBufSize      = 2048
	maxEndpointLen    = 300
	maxHostLen        = 253

	messageCookieReply = 3 // WireGuard の cookie reply（mac1 だけで返るので、認証の印にしない）
)

var (
	errBadFrame    = errors.New("tcpbind: bad packet size")
	errDialBackoff = errors.New("tcpbind: dial failed recently")

	// ErrDestinationNotAllowed は送ってはいけない宛先（ループバック・リンクローカルなど）。
	ErrDestinationNotAllowed = errors.New("destination address not allowed")
)

// CheckDestination は外側の通信（WireGuard の UDP・TCP）の宛先にしてよいアドレスかを確かめる。
// 招待の接続先は相手が決めるので、名前を解決したあとのアドレスで、コンテナの中（ループバック）・
// クラウドのメタデータ（169.254.169.254 などのリンクローカル）・未指定・マルチキャスト・ブロードキャストを断る。
// プライベートのアドレス（RFC 1918・ULA）は通す（Docker のネットワークや Tailscale の経路で使う）。
// allowLoopback はループバックだけを許す（試験だけ）。
func CheckDestination(ip netip.Addr, allowLoopback bool) error {
	ip = ip.Unmap()
	switch {
	case !ip.IsValid(), ip.IsUnspecified(), ip.IsMulticast(), ip.IsLinkLocalUnicast(),
		ip.IsLinkLocalMulticast(), ip.IsInterfaceLocalMulticast():
		return ErrDestinationNotAllowed
	case ip.Is4() && (ip.As4()[0] == 0 || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255})):
		// 0.0.0.0/8（この網）と制限ブロードキャスト
		return ErrDestinationNotAllowed
	case ip.IsLoopback() && !allowLoopback:
		return ErrDestinationNotAllowed
	}
	return nil
}

// Counters は守りが働いた回数と今の接続数（状態の表示・試験用）。
type Counters struct {
	Accepted     uint64 // 受け付けた接続
	Rejected     uint64 // 数の上限で断った接続
	AuthTimeouts uint64 // AuthTimeout で切った接続
	IdleTimeouts uint64 // IdleTimeout で切った接続
	BadFrames    uint64 // 長さの誤りで切った接続
	DialFailures uint64 // つなげなかった回数
	DialRefused  uint64 // 宛先が CheckDestination で断られた回数（DialFailures にも数える）
	Inbound      int    // 今の受け付けた接続
	Outbound     int    // 今のつなぎに行った接続（つなぎかけを含む）
}

// Bind は TCP の conn.Bind。
type Bind struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	sess     *session // Open から Close まで。閉じていれば nil
	lastPort int      // ListenPort が負のとき、最初に選んだポートを覚えておく

	accepted     atomic.Uint64
	rejected     atomic.Uint64
	authTimeouts atomic.Uint64
	idleTimeouts atomic.Uint64
	badFrames    atomic.Uint64
	dialFailures atomic.Uint64
	dialRefused  atomic.Uint64
}

var _ conn.Bind = (*Bind)(nil)

// New は Bind を作る（Open で待ち受けを始める）。
func New(opts Options) *Bind {
	if opts.MaxConns <= 0 {
		opts.MaxConns = defaultMaxConns
	}
	if opts.MaxConnsPerIP <= 0 {
		opts.MaxConnsPerIP = defaultMaxConnsPerIP
	}
	if opts.AuthTimeout <= 0 {
		opts.AuthTimeout = defaultAuthTimeout
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = defaultDialTimeout
	}
	if opts.ListenPort > 65535 {
		opts.ListenPort = 0
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Bind{opts: opts, log: log}
}

// Open は待ち受けを始める（Options.ListenPort が 0 なら待ち受けず、つなぎに行く側だけ動く）。
// 引数の port は使わない（待ち受けのポートは Options で決める）。返すポートは待ち受けのポート（なければ 0）。
func (b *Bind) Open(_ uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sess != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{
		b:        b,
		closed:   make(chan struct{}),
		recv:     make(chan packet, recvQueueLen),
		ctx:      ctx,
		cancel:   cancel,
		inbound:  make(map[*tcpConn]struct{}),
		perIP:    make(map[netip.Addr]int),
		outbound: make(map[string]*tcpConn),
		dialFail: make(map[string]time.Time),
	}
	if b.opts.ListenPort != 0 {
		port := b.opts.ListenPort
		if port < 0 {
			port = b.lastPort // 0 なら空いているポート
		}
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			cancel()
			return nil, 0, err
		}
		if ta, ok := ln.Addr().(*net.TCPAddr); ok {
			s.port = ta.Port
		}
		if b.opts.ListenPort < 0 {
			b.lastPort = s.port
		}
		s.ln = ln
		s.wg.Add(1)
		go s.acceptLoop()
	}
	b.sess = s
	return []conn.ReceiveFunc{s.receive}, uint16(s.port), nil
}

// Close は待ち受け・すべての接続・つなぎかけを閉じ、ゴルーチンが終わるまで待つ。
// Open が返した ReceiveFunc はこのあと net.ErrClosed を返す。何度呼んでもよい。
func (b *Bind) Close() error {
	b.mu.Lock()
	s := b.sess
	b.sess = nil
	b.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.shutdown()
}

// SetMark は使わない（SO_MARK は TCP では扱わない）。
func (b *Bind) SetMark(uint32) error { return nil }

// BatchSize は 1 回の受信・送信で扱う最大の数。
func (b *Bind) BatchSize() int { return conn.IdealBatchSize }

// ParseEndpoint は "tcp://host:port" を読む。
func (b *Bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ep, err := ParseEndpoint(s)
	if err != nil {
		return nil, err
	}
	return ep, nil
}

// Send はパケットを宛先へ送る。待たない（送信の待ち行列に積む。溢れたら捨てる）。
// 受け付けた接続の Endpoint ならその接続へ、"tcp://host:port" の Endpoint ならその宛先への接続へ
// （なければ裏でつなぐ）書く。
func (b *Bind) Send(bufs [][]byte, ep conn.Endpoint) error {
	e, ok := ep.(*Endpoint)
	if !ok || e == nil {
		return conn.ErrWrongEndpointType
	}
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if s == nil {
		return net.ErrClosed
	}
	frame, auth, err := encodeFrames(bufs)
	if err != nil {
		return err
	}
	if len(frame) == 0 {
		return nil
	}
	var c *tcpConn
	if e.c != nil {
		c = e.c
		if c.s != s || c.isClosed() {
			return net.ErrClosed
		}
	} else {
		c, err = s.outboundConn(e.key)
		if err != nil {
			return err
		}
	}
	if auth {
		// device がこの接続へ送った＝相手は正しいハンドシェイクを通した
		c.authed.Store(true)
	}
	c.enqueue(frame)
	return nil
}

// Port は今の待ち受けのポート（閉じているか待ち受けていなければ 0）。
func (b *Bind) Port() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sess == nil {
		return 0
	}
	return b.sess.port
}

// HasInbound は、受け付けた接続のうち DstToString が endpoint のものが今もつながっているか。
// （device の相手の接続先が、切れた接続のままになっていないかを確かめるのに使う）
func (b *Bind) HasInbound(endpoint string) bool {
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.inbound {
		if c.ep.str == endpoint && !c.isClosed() {
			return true
		}
	}
	return false
}

// Counters は守りが働いた回数と今の接続数を返す。
func (b *Bind) Counters() Counters {
	c := Counters{
		Accepted:     b.accepted.Load(),
		Rejected:     b.rejected.Load(),
		AuthTimeouts: b.authTimeouts.Load(),
		IdleTimeouts: b.idleTimeouts.Load(),
		BadFrames:    b.badFrames.Load(),
		DialFailures: b.dialFailures.Load(),
		DialRefused:  b.dialRefused.Load(),
	}
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		c.Inbound = len(s.inbound)
		c.Outbound = len(s.outbound)
		s.mu.Unlock()
	}
	return c
}

// encodeFrames はパケットを長さ付きのフレームにつなげる。auth は cookie reply 以外を含むとき true。
func encodeFrames(bufs [][]byte) (frame []byte, auth bool, err error) {
	total := 0
	for _, p := range bufs {
		if len(p) == 0 || len(p) > MaxPacketSize {
			return nil, false, errBadFrame
		}
		total += headerSize + len(p)
	}
	frame = make([]byte, 0, total)
	for _, p := range bufs {
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(p)))
		frame = append(frame, p...)
		if len(p) < 4 || binary.LittleEndian.Uint32(p[:4]) != messageCookieReply {
			auth = true
		}
	}
	return frame, auth, nil
}

// ---- 受信の待ち行列とバッファ ----

type packet struct {
	buf *[]byte
	n   int
	ep  *Endpoint
}

var (
	smallPool = sync.Pool{New: func() any { b := make([]byte, smallBufSize); return &b }}
	largePool = sync.Pool{New: func() any { b := make([]byte, MaxPacketSize); return &b }}
)

func getBuf(n int) *[]byte {
	if n <= smallBufSize {
		return smallPool.Get().(*[]byte)
	}
	return largePool.Get().(*[]byte)
}

func putBuf(b *[]byte) {
	if b == nil {
		return
	}
	if cap(*b) == smallBufSize {
		smallPool.Put(b)
	} else {
		largePool.Put(b)
	}
}

// ---- session：Open から Close までの状態 ----

type session struct {
	b      *Bind
	closed chan struct{}
	recv   chan packet
	ctx    context.Context
	cancel context.CancelFunc
	ln     net.Listener
	port   int
	wg     sync.WaitGroup

	mu       sync.Mutex
	closing  bool
	inbound  map[*tcpConn]struct{}
	perIP    map[netip.Addr]int
	outbound map[string]*tcpConn
	dialFail map[string]time.Time
}

// receive は device の受信の流れが呼ぶ。1 件来るまで待ち、続けて来ているぶんもまとめて返す。
func (s *session) receive(packets [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
	select {
	case <-s.closed:
		return 0, net.ErrClosed
	default:
	}
	var p packet
	select {
	case p = <-s.recv:
	case <-s.closed:
		return 0, net.ErrClosed
	}
	n := 0
	for {
		deliver(p, packets[n], &sizes[n], &eps[n])
		n++
		if n >= len(packets) || n >= len(sizes) || n >= len(eps) {
			return n, nil
		}
		select {
		case p = <-s.recv:
		default:
			return n, nil
		}
	}
}

func deliver(p packet, dst []byte, size *int, ep *conn.Endpoint) {
	if len(dst) < p.n {
		*size = 0
	} else {
		*size = copy(dst, (*p.buf)[:p.n])
	}
	*ep = p.ep
	putBuf(p.buf)
}

func (s *session) shutdown() error {
	s.mu.Lock()
	s.closing = true
	conns := make([]*tcpConn, 0, len(s.inbound)+len(s.outbound))
	for c := range s.inbound {
		conns = append(conns, c)
	}
	for _, c := range s.outbound {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	close(s.closed)
	s.cancel()
	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	for _, c := range conns {
		c.close()
	}
	s.wg.Wait()
	// 残ったパケットのバッファを返す
	for {
		select {
		case p := <-s.recv:
			putBuf(p.buf)
		default:
			return err
		}
	}
}

func (s *session) acceptLoop() {
	defer s.wg.Done()
	var backoff time.Duration
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 一時的な誤り（ファイル記述子が足りないなど）は少し待って続ける
			if backoff == 0 {
				backoff = 5 * time.Millisecond
			} else if backoff *= 2; backoff > time.Second {
				backoff = time.Second
			}
			s.b.log.Warn("tcp accept failed", "err", err)
			t := time.NewTimer(backoff)
			select {
			case <-t.C:
			case <-s.closed:
				t.Stop()
				return
			}
			continue
		}
		backoff = 0
		s.admit(nc)
	}
}

// admit は受け付けた接続を数の上限で確かめ、読み書きを始める。
func (s *session) admit(nc net.Conn) {
	ap, ok := addrPortOf(nc.RemoteAddr())
	if !ok {
		reject(nc)
		return
	}
	ip := ap.Addr().Unmap()
	ap = netip.AddrPortFrom(ip, ap.Port())
	opts := &s.b.opts

	c := newConn(s, true, "")
	c.ip = limitKey(ip)
	c.nc = nc
	c.ep = &Endpoint{c: c, addr: ap, str: Scheme + ap.String()}

	s.mu.Lock()
	if s.closing || len(s.inbound) >= opts.MaxConns || s.perIP[c.ip] >= opts.MaxConnsPerIP {
		s.mu.Unlock()
		s.b.rejected.Add(1)
		s.b.log.Debug("tcp connection rejected (limit)", "remote", ip.String())
		reject(nc)
		return
	}
	s.inbound[c] = struct{}{}
	s.perIP[c.ip]++
	s.wg.Add(2)
	s.mu.Unlock()
	s.b.accepted.Add(1)

	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	c.mu.Lock()
	c.authTimer = time.AfterFunc(opts.AuthTimeout, func() {
		if !c.authed.Load() && !c.isClosed() {
			s.b.authTimeouts.Add(1)
			s.b.log.Debug("tcp connection closed (no handshake)", "remote", ip.String())
			c.close()
		}
	})
	c.mu.Unlock()
	go func() {
		defer s.wg.Done()
		c.readLoop(nc)
	}()
	go func() {
		defer s.wg.Done()
		c.writeLoop(nc)
	}()
}

// outboundConn は宛先への接続を返す。なければ作って裏でつなぎ始める。
func (s *session) outboundConn(key string) (*tcpConn, error) {
	if key == "" {
		return nil, conn.ErrWrongEndpointType
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, net.ErrClosed
	}
	if c := s.outbound[key]; c != nil {
		return c, nil
	}
	if t, ok := s.dialFail[key]; ok {
		if time.Since(t) < dialBackoff {
			return nil, errDialBackoff
		}
		delete(s.dialFail, key)
	}
	c := newConn(s, false, key)
	s.outbound[key] = c
	s.wg.Add(1)
	go c.runOutbound()
	return c, nil
}

// dialFailed はつなげなかった宛先を覚え、その接続を宛先の表から外す（同時に行うので、
// 次の Send は必ず待ちの誤りになる）。
func (s *session) dialFailed(c *tcpConn) {
	defer s.b.dialFailures.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outbound[c.key] == c {
		delete(s.outbound, c.key)
	}
	if len(s.dialFail) >= maxDialFailMemory {
		now := time.Now()
		for k, t := range s.dialFail {
			if now.Sub(t) >= dialBackoff {
				delete(s.dialFail, k)
			}
		}
		if len(s.dialFail) >= maxDialFailMemory {
			clear(s.dialFail)
		}
	}
	s.dialFail[c.key] = time.Now()
}

func (s *session) remove(c *tcpConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.inbound {
		if _, ok := s.inbound[c]; ok {
			delete(s.inbound, c)
			if n := s.perIP[c.ip] - 1; n > 0 {
				s.perIP[c.ip] = n
			} else {
				delete(s.perIP, c.ip)
			}
		}
		return
	}
	if s.outbound[c.key] == c {
		delete(s.outbound, c.key)
	}
}

// limitKey は MaxConnsPerIP の数え方の単位。IPv4 はアドレスごと、IPv6 は /64 ごと
// （1 台が /64 を丸ごと持つことが多く、アドレスを変えて上限を逃れられないように）。
func limitKey(ip netip.Addr) netip.Addr {
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return ip
}

func reject(nc net.Conn) {
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetLinger(0) // TIME_WAIT を残さない
	}
	_ = nc.Close()
}

func addrPortOf(a net.Addr) (netip.AddrPort, bool) {
	if ta, ok := a.(*net.TCPAddr); ok {
		ap := ta.AddrPort()
		return ap, ap.IsValid()
	}
	if a == nil {
		return netip.AddrPort{}, false
	}
	ap, err := netip.ParseAddrPort(a.String())
	return ap, err == nil
}

// ---- tcpConn：1 本の TCP 接続 ----

type tcpConn struct {
	s       *session
	inbound bool
	key     string     // つなぎに行く宛先 "host:port"（受け付けた接続では空）
	ip      netip.Addr // 受け付けた接続の送信元（perIP の数え方）
	ep      *Endpoint  // 受信したパケットに付ける Endpoint（読み始める前に決める）

	sendq  chan []byte
	queued atomic.Int64
	authed atomic.Bool
	done   chan struct{}
	once   sync.Once

	mu        sync.Mutex
	nc        net.Conn // つなぎに行く側はつながるまで nil
	authTimer *time.Timer
}

func newConn(s *session, inbound bool, key string) *tcpConn {
	return &tcpConn{
		s:       s,
		inbound: inbound,
		key:     key,
		sendq:   make(chan []byte, sendQueueLen),
		done:    make(chan struct{}),
	}
}

func (c *tcpConn) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *tcpConn) close() {
	c.once.Do(func() {
		close(c.done)
		c.mu.Lock()
		if c.nc != nil {
			_ = c.nc.Close()
		}
		if c.authTimer != nil {
			c.authTimer.Stop()
		}
		c.mu.Unlock()
		c.s.remove(c)
	})
}

// enqueue は送信の待ち行列に積む。溢れたら捨てる。
func (c *tcpConn) enqueue(frame []byte) bool {
	n := int64(len(frame))
	if c.queued.Add(n) > maxSendQueueBytes {
		c.queued.Add(-n)
		return false
	}
	select {
	case c.sendq <- frame:
		return true
	default:
		c.queued.Add(-n)
		return false
	}
}

func (c *tcpConn) writeLoop(nc net.Conn) {
	defer c.close()
	batch := make([][]byte, 0, maxWriteBatch)
	for {
		var first []byte
		select {
		case <-c.done:
			return
		case first = <-c.sendq:
		}
		batch = append(batch[:0], first)
		total := int64(len(first))
	more:
		for len(batch) < maxWriteBatch {
			select {
			case f := <-c.sendq:
				batch = append(batch, f)
				total += int64(len(f))
			default:
				break more
			}
		}
		c.queued.Add(-total)
		_ = nc.SetWriteDeadline(time.Now().Add(writeTimeout))
		bufs := net.Buffers(batch)
		if _, err := bufs.WriteTo(nc); err != nil {
			return
		}
		clear(batch)
	}
}

func (c *tcpConn) readLoop(nc net.Conn) {
	defer c.close()
	opts := &c.s.b.opts
	br := bufio.NewReaderSize(nc, readBufferSize)
	payloadTimeout := min(opts.IdleTimeout, frameTimeout)
	var hdr [headerSize]byte
	for {
		_ = nc.SetReadDeadline(time.Now().Add(opts.IdleTimeout))
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			c.noteReadErr(err)
			return
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n == 0 || n > MaxPacketSize {
			c.s.b.badFrames.Add(1)
			c.s.b.log.Debug("tcp connection closed (bad frame)", "remote", c.ep.str)
			return
		}
		_ = nc.SetReadDeadline(time.Now().Add(payloadTimeout))
		buf := getBuf(n)
		if _, err := io.ReadFull(br, (*buf)[:n]); err != nil {
			putBuf(buf)
			c.noteReadErr(err)
			return
		}
		select {
		case c.s.recv <- packet{buf: buf, n: n, ep: c.ep}:
		case <-c.done:
			putBuf(buf)
			return
		case <-c.s.closed:
			putBuf(buf)
			return
		}
	}
}

func (c *tcpConn) noteReadErr(err error) {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() && !c.isClosed() {
		c.s.b.idleTimeouts.Add(1)
		c.s.b.log.Debug("tcp connection closed (idle)", "remote", c.ep.str)
	}
}

// runOutbound は宛先へつなぎ、つながったら読み書きを始める。
func (c *tcpConn) runOutbound() {
	s := c.s
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, s.b.opts.DialTimeout)
	allowLoopback := s.b.opts.AllowLoopback
	d := net.Dialer{
		// 名前を解決したあとの、実際につなぐアドレスで確かめる（解決し直しで行き先を替えられないように）。
		// 複数のアドレスがあれば、断ったものを飛ばして次を試す
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return ErrDestinationNotAllowed
			}
			return CheckDestination(ap.Addr(), allowLoopback)
		},
	}
	nc, err := d.DialContext(ctx, "tcp", c.key)
	cancel()
	if err != nil {
		if !c.isClosed() {
			s.dialFailed(c)
			if errors.Is(err, ErrDestinationNotAllowed) {
				s.b.dialRefused.Add(1)
				s.b.log.Warn("tcp endpoint refused: destination address not allowed", "endpoint", Scheme+c.key)
			} else {
				s.b.log.Debug("tcp dial failed", "endpoint", Scheme+c.key, "err", err)
			}
		}
		c.close()
		return
	}
	ap, _ := addrPortOf(nc.RemoteAddr())
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	c.mu.Lock()
	if c.isClosed() {
		c.mu.Unlock()
		_ = nc.Close()
		return
	}
	c.nc = nc
	c.ep = &Endpoint{key: c.key, addr: ap, str: Scheme + c.key}
	c.mu.Unlock()

	s.wg.Add(1) // このゴルーチンがまだ数に入っているので、Wait と競合しない
	go func() {
		defer s.wg.Done()
		c.readLoop(nc)
	}()
	c.writeLoop(nc)
}

// ---- Endpoint ----

// Endpoint は TCP の接続先。受け付けた接続（その接続だけに送る）か、つなぎに行く宛先 "host:port"。
type Endpoint struct {
	c    *tcpConn       // 受け付けた接続（nil ならつなぎに行く宛先）
	key  string         // つなぎに行く宛先 "host:port"
	addr netip.AddrPort // 相手のアドレス（ホスト名でまだつないでいなければ空）
	str  string         // "tcp://..."
}

var _ conn.Endpoint = (*Endpoint)(nil)

// ParseEndpoint は "tcp://host:port" を読む（ホスト名はつなぐたびに解決する）。
func ParseEndpoint(s string) (*Endpoint, error) {
	if len(s) > maxEndpointLen || !strings.HasPrefix(s, Scheme) {
		return nil, fmt.Errorf("tcpbind: endpoint must be %shost:port", Scheme)
	}
	host, port, err := SplitHostPort(s[len(Scheme):])
	if err != nil {
		return nil, err
	}
	key := net.JoinHostPort(host, strconv.Itoa(int(port)))
	ep := &Endpoint{key: key, str: Scheme + key}
	if ip, err := netip.ParseAddr(host); err == nil {
		ep.addr = netip.AddrPortFrom(ip, port)
	}
	return ep, nil
}

// Inbound は受け付けた接続の Endpoint か（その接続が切れたら、相手がつなぎ直すまで送れない）。
func (e *Endpoint) Inbound() bool { return e.c != nil }

func (e *Endpoint) ClearSrc()           {}
func (e *Endpoint) SrcToString() string { return "" }
func (e *Endpoint) SrcIP() netip.Addr   { return netip.Addr{} }

// DstToString は "tcp://host:port"（受け付けた接続では相手の "tcp://ip:port"）。
func (e *Endpoint) DstToString() string { return e.str }

// DstIP は相手の IP（ホスト名でまだ分からなければ空）。
func (e *Endpoint) DstIP() netip.Addr { return e.addr.Addr() }

// DstToBytes は cookie（mac2）の計算に使う相手の表し方。
func (e *Endpoint) DstToBytes() []byte {
	if e.addr.IsValid() {
		b, _ := e.addr.MarshalBinary()
		return b
	}
	return []byte(e.str)
}

// ---- 接続先の書き方 ----

// SplitHostPort は "host:port" / "[v6]:port" を確かめて分ける。host は IP（ゾーンなし）か
// ホスト名（英数字・"-"・"_"・"." の 253 文字まで、各ラベル 63 文字まで）。ホスト名は小文字にして返す。
// port は 1〜65535。
func SplitHostPort(hostport string) (host string, port uint16, err error) {
	if len(hostport) > maxEndpointLen {
		return "", 0, errors.New("endpoint: too long")
	}
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", 0, fmt.Errorf("endpoint: %w", err)
	}
	if p == "" || len(p) > 5 {
		return "", 0, errors.New("endpoint: bad port")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return "", 0, errors.New("endpoint: bad port")
		}
	}
	pn, err := strconv.ParseUint(p, 10, 16)
	if err != nil || pn == 0 {
		return "", 0, errors.New("endpoint: bad port")
	}
	if h == "" {
		return "", 0, errors.New("endpoint: empty host")
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		if ip.Zone() != "" {
			return "", 0, errors.New("endpoint: zone not allowed")
		}
		ip = ip.Unmap()
		if ip.IsUnspecified() || ip.IsMulticast() {
			return "", 0, errors.New("endpoint: bad address")
		}
		return ip.String(), uint16(pn), nil
	}
	if strings.Contains(hostport, "[") {
		return "", 0, errors.New("endpoint: bad address")
	}
	h = strings.ToLower(h)
	if !validHostname(h) {
		return "", 0, errors.New("endpoint: bad host name")
	}
	return h, uint16(pn), nil
}

func validHostname(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > maxHostLen {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			switch {
			case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
			default:
				return false
			}
		}
	}
	return true
}
