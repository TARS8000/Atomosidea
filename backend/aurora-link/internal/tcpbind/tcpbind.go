// Package tcpbind は WireGuard のパケットを TCP で運ぶ conn.Bind（wireguard-go）。
//
// 1 つのパケット＝2 バイト（ビッグエンディアン）の長さ＋本体。長さ 0 と 65535 を超えるもの、WireGuard の
// メッセージの形（種類 1〜4 と、その種類の大きさ）でないものは誤りとして切る。
// 待ち受け側の守り：
//   - 同時の接続数は MaxConns、同じ送信元 IP（IPv6 は /64）からは MaxConnsPerIP まで。超えたら受け付けてすぐ閉じる。
//   - まだ認証していない接続（device が 1 度も送っていない接続）は MaxPendingConns まで。それを超えるか MaxConns に
//     達したら、新しい接続を断るのではなく、いちばん古い未認証の接続を切って空ける（未認証の接続で枠を埋めて、
//     正しい相手の TCP を締め出せないように）。認証した接続は追い出さない。
//   - 接続してから AuthTimeout のあいだに WireGuard の device がその接続へ 1 度も送らなければ切る
//     （device が送るのは正しいハンドシェイクを受けたあとだけなので、鍵を知らない相手は何も受け取れずに切られる）。
//   - 未認証の接続から device へ渡すのは preAuthFrames 件・preAuthBytes バイトまで。それを超えたら、認証するか
//     切られるまで読むのを止める（TCP の流れの制御で相手の送信も止まる）。鍵を知らない相手は小さなフレームを
//     流し続けても CPU を使わせられない。
//   - 接続ごとに FrameRate 件/秒（FrameBurst まで溜められる）を超えて読まない（超えたら待つ）。
//   - IdleTimeout のあいだ何も来なければ切る。
//   - 認証したあとも、SendIdleTimeout のあいだ device がその接続へ送らなければ切る（受け取るだけでは延びない。
//     相手を WireGuard から外したり隔離したりしたあと、相手が送り続けて接続を持ち続けられないように）。
//     Disconnect でその接続先の接続をすぐ切ることもできる（tunnel が相手を外すときに使う）。
//
// つなぎに行く側：Send の宛先が "tcp://host:port" で、その宛先への接続がなければ DialTimeout でつなぐ。
// 切れていたら次の Send でつなぎ直す（WireGuard の keepalive・再送に任せる）。
// つなぐ先は名前を解決したあとのアドレスで確かめる（CheckDestination）。ループバック・未指定・マルチキャスト・
// リンクローカル（169.254.0.0/16 のクラウドのメタデータ、fe80::/10）にはつながない（AllowLoopback は試験だけ）。
//
// 扉（自動公開モード。Docs/AuroraLink.md 4.14.2）：SetDoor で扉の関数を置いているときだけ、受け付けた接続の
// 最初のフレームが WireGuard の形でなく `AURJ` ＋ カード（表示できる ASCII、本体 MaxDoorBody バイトまで）なら、
// その関数に渡して答えを 1 フレームだけ書いて閉じる（door.go）。扉の接続は認証せず、device には何も渡さない。
// 扉が無いとき・2 つ目以降のフレームでは、今までと同じく形の誤りとして何も返さずに切る。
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
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
	// MaxPendingConns は未認証の受け付けた接続の上限（既定 64、MaxConns まで）。超えたらいちばん古いものを切る
	MaxPendingConns int
	// SendIdleTimeout は device がその接続へ送らないまま持っておく長さ（既定 300 秒）。鍵の更新（約 2 分ごと）より長くする
	SendIdleTimeout time.Duration
	FrameRate       int // 接続ごとに読むフレームの数の上限（件/秒、既定 20000）
	FrameBurst      int // FrameRate を超えて続けて読める数（既定 2048）
	// ConnRate は送信元（IPv4 のアドレス・IPv6 の /64）ごとに受け付ける新しい接続の数（件/秒、既定 5。負なら制限なし）。
	// 超えた接続は受け付けた直後に（読み書きを始めず、何も割り当てずに）閉じる。正しい相手がつなぎ直すのは
	// 数十秒に 1 回ほどなので当たらない。鍵を持たない相手が接続を開いては切られるのを繰り返す洪水の重さを抑える
	ConnRate int
	// ConnBurst は ConnRate を超えて続けて受け付けられる数（既定 20）
	ConnBurst     int
	AllowLoopback bool // ループバック（127.0.0.0/8・::1）へもつなぐ（試験だけ。AURORA_ALLOW_LOOPBACK_ENDPOINTS）
	Logger        *slog.Logger

	// WSListen は WebSocket（https の入口の後ろ）の待ち受けのアドレス（例 ":7444"。空なら待ち受けない。ws.go）
	WSListen string
	// WSPath は WebSocket の待ち受けのパス（既定 DefaultWSPath）
	WSPath string
	// WSTrustProxy は、すぐ前の相手がこのアドレスなら X-Real-IP を送信元として使ってよいか（nil なら使わない）
	WSTrustProxy func(netip.Addr) bool
	// WSRootCAs はつなぎに行く側が外側の TLS の証明書を確かめる CA（試験だけ。nil ならシステムの CA）
	WSRootCAs *x509.CertPool

	// 扉の試験だけで変える（0 なら既定。外からは変えられない）
	doorTimeout     time.Duration // 扉の関数の処理の上限（既定 doorHandlerTimeout）
	doorGlobalRate  float64       // 全体の扉の回数（件/秒、既定 doorGlobalRate）
	doorGlobalBurst int           // 全体で続けて受けられる数（既定 doorGlobalBurst）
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
	defaultMaxPending    = 64
	defaultSendIdle      = 300 * time.Second
	defaultFrameRate     = 20000
	defaultFrameBurst    = 2048
	defaultConnRate      = 5
	defaultConnBurst     = 20
	maxConnRateEntries   = 4096 // 新しい接続の回数を覚える送信元の数

	// 未認証の接続から device へ渡す上限。正しい相手が認証の前に送るのはハンドシェイクの始まり（148 バイト）を
	// 数回（cookie のやり直しを含む）か、つなぎ直したあとの今のセッションのデータ数件で、device はその最初の 1 件に答える。
	preAuthFrames = 16
	preAuthBytes  = 32 << 10

	headerSize        = 2
	recvQueueLen      = 128              // 全接続で共有する受信の待ち行列（件数）
	sendQueueLen      = 512              // 接続ごとの送信の待ち行列（件数）
	maxSendQueueBytes = 1 << 20          // 接続ごとの送信の待ち行列（バイト）
	maxWriteBatch     = 64               // 1 回の書き込みにまとめる件数
	writeTimeout      = 10 * time.Second // 1 回の書き込みの上限
	frameTimeout      = 30 * time.Second // 長さを読んでから本体を読み切るまでの上限
	readBufferSize    = 16 << 10
	dialBackoff       = time.Second // つなげなかった宛先へは少し待ってからつなぎ直す
	maxWSDialBackoff  = time.Minute // wss:// の宛先の待ちの上限（失敗が続くと 1 秒から倍ずつ伸ばす）
	maxDialFailMemory = 1024
	smallBufSize      = 2048
	maxEndpointLen    = 300
	maxHostLen        = 253

	// WireGuard のメッセージの種類と大きさ（golang.zx2c4.com/wireguard/device の noise-protocol.go と同じ）
	messageInitiation     = 1
	messageResponse       = 2
	messageCookieReply    = 3 // mac1 だけで返るので、認証の印にしない
	messageTransport      = 4
	messageInitiationSize = 148
	messageResponseSize   = 92
	messageCookieSize     = 64
	messageTransportMin   = 32 // 中身のない transport（keepalive）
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
	Evicted      uint64 // 未認証の枠を空けるために切った接続
	PreAuthHeld  uint64 // 未認証のまま上限まで送ってきて、読むのを止めた接続
	Throttled    uint64 // FrameRate を超えて待たせた回数
	SendIdle     uint64 // 認証のあと SendIdleTimeout のあいだ device が送らずに切った接続
	Disconnected uint64 // Disconnect で切った接続
	RateLimited  uint64 // 送信元ごとの新しい接続の回数（ConnRate）を超えて閉じた接続
	DoorRequests uint64 // 扉の形の依頼（扉があるときの、最初のフレームの AURJ ＋ ASCII のカード）
	DoorAccepted uint64 // 扉で AURA を返した数
	DoorRefused  uint64 // 扉で AURN を返した数（同時の数を超えた busy を含む）
	DoorLimited  uint64 // 扉の回数（送信元ごと・全体）を超えて、何も返さずに切った数
	WSAccepted   uint64 // WebSocket の待ち受けで、ハンドシェイクを終えて受け付けに回した接続
	WSRefused    uint64 // WebSocket の待ち受けで、形の違う依頼（Upgrade・鍵・サブプロトコル）・Origin の付いた依頼を断った数
	WSBadFrames  uint64 // WebSocket で、相手を確かめる前の ping・pong・空のフレーム、多すぎる制御のフレームで切った数
	Inbound      int    // 今の受け付けた接続
	Pending      int    // そのうち未認証のもの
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
	evicted      atomic.Uint64
	preAuthHeld  atomic.Uint64
	throttled    atomic.Uint64
	sendIdle     atomic.Uint64
	disconnected atomic.Uint64
	rateLimited  atomic.Uint64
	doorRequests atomic.Uint64
	doorAccepted atomic.Uint64
	doorRefused  atomic.Uint64
	doorLimited  atomic.Uint64
	wsAccepted   atomic.Uint64
	wsRefused    atomic.Uint64
	wsBadFrames  atomic.Uint64

	door atomic.Pointer[DoorFunc] // 扉の関数（nil なら扉は閉じている）。SetDoor で替える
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
	if opts.MaxPendingConns <= 0 {
		opts.MaxPendingConns = defaultMaxPending
	}
	opts.MaxPendingConns = min(opts.MaxPendingConns, opts.MaxConns)
	if opts.SendIdleTimeout <= 0 {
		opts.SendIdleTimeout = defaultSendIdle
	}
	if opts.FrameRate <= 0 {
		opts.FrameRate = defaultFrameRate
	}
	if opts.FrameBurst <= 0 {
		opts.FrameBurst = defaultFrameBurst
	}
	if opts.ConnRate == 0 {
		opts.ConnRate = defaultConnRate
	}
	if opts.ConnBurst <= 0 {
		opts.ConnBurst = defaultConnBurst
	}
	if opts.ListenPort > 65535 {
		opts.ListenPort = 0
	}
	if opts.WSPath == "" {
		opts.WSPath = DefaultWSPath
	}
	if opts.doorTimeout <= 0 {
		opts.doorTimeout = doorHandlerTimeout
	}
	if opts.doorGlobalRate <= 0 {
		opts.doorGlobalRate = doorGlobalRate
	}
	if opts.doorGlobalBurst <= 0 {
		opts.doorGlobalBurst = doorGlobalBurst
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
		pending:  make(map[*tcpConn]struct{}),
		perIP:    make(map[netip.Addr]int),
		connRate: make(map[netip.Addr]*rateLimiter),
		outbound: make(map[string]*tcpConn),
		dialFail: make(map[string]dialFailure),
		doorRate: make(map[netip.Addr]*rateLimiter),
		doorAll:  &rateLimiter{rate: b.opts.doorGlobalRate, burst: float64(b.opts.doorGlobalBurst), tokens: float64(b.opts.doorGlobalBurst)},
		doorSem:  make(chan struct{}, maxDoorConcurrent),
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
	if b.opts.WSListen != "" {
		if err := s.startWS(b.opts.WSListen); err != nil {
			if s.ln != nil {
				_ = s.ln.Close()
			}
			cancel()
			s.wg.Wait()
			return nil, 0, fmt.Errorf("websocket listen: %w", err)
		}
	}
	s.wg.Add(1)
	go s.reapLoop()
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
		if c.s != s || c.isClosed() || c.door.Load() {
			// 扉の接続には device から書かせない（扉の答えだけを書いて閉じる。Endpoint は外に出ないので起きないが確かめる）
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
		c.lastSend.Store(time.Now().UnixNano())
		c.markAuthed()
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

// Disconnect は DstToString が endpoint の接続（受け付けた接続と、その宛先へつなぎに行った接続）をすぐ切る。
// 切った数を返す。相手を WireGuard から外したときに、その相手が持っている接続を残さないために使う。
func (b *Bind) Disconnect(endpoint string) int {
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if s == nil || !IsEndpoint(endpoint) {
		return 0
	}
	key := endpoint
	if strings.HasPrefix(endpoint, Scheme) {
		key = endpoint[len(Scheme):]
	}
	var list []*tcpConn
	s.mu.Lock()
	for c := range s.inbound {
		if c.ep.str == endpoint {
			list = append(list, c)
		}
	}
	if c := s.outbound[key]; c != nil {
		list = append(list, c)
	}
	s.mu.Unlock()
	for _, c := range list {
		if !c.isClosed() {
			b.disconnected.Add(1)
			b.log.Debug("tcp connection closed (peer removed)", "endpoint", endpoint)
		}
		c.close()
	}
	return len(list)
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
		Evicted:      b.evicted.Load(),
		PreAuthHeld:  b.preAuthHeld.Load(),
		Throttled:    b.throttled.Load(),
		SendIdle:     b.sendIdle.Load(),
		Disconnected: b.disconnected.Load(),
		RateLimited:  b.rateLimited.Load(),
		DoorRequests: b.doorRequests.Load(),
		DoorAccepted: b.doorAccepted.Load(),
		DoorRefused:  b.doorRefused.Load(),
		DoorLimited:  b.doorLimited.Load(),
		WSAccepted:   b.wsAccepted.Load(),
		WSRefused:    b.wsRefused.Load(),
		WSBadFrames:  b.wsBadFrames.Load(),
	}
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		c.Inbound = len(s.inbound)
		c.Pending = len(s.pending)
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

// validMessage は WireGuard のメッセージの形か（種類は 4 バイトのリトルエンディアンで 1〜4、大きさはその種類のもの）。
// device はこれ以外を読み捨てるだけなので、正しい相手がこれ以外を送ることはない。
func validMessage(p []byte) bool {
	if len(p) < messageTransportMin || p[1] != 0 || p[2] != 0 || p[3] != 0 {
		return false
	}
	switch p[0] {
	case messageInitiation:
		return len(p) == messageInitiationSize
	case messageResponse:
		return len(p) == messageResponseSize
	case messageCookieReply:
		return len(p) == messageCookieSize
	case messageTransport:
		return true
	}
	return false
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
	wsLn   *capListener // WebSocket の待ち受け（Options.WSListen。なければ nil）
	wsSrv  *http.Server

	mu       sync.Mutex
	closing  bool
	seq      uint64 // 受け付けた順の番号（古い未認証の接続を選ぶ）
	inbound  map[*tcpConn]struct{}
	pending  map[*tcpConn]struct{} // inbound のうち未認証のもの
	perIP    map[netip.Addr]int
	connRate map[netip.Addr]*rateLimiter // 送信元ごとの新しい接続の回数（Options.ConnRate）
	outbound map[string]*tcpConn
	dialFail map[string]dialFailure      // つなげなかった宛先（wss:// は続けて失敗するほど待ちを伸ばす）
	doorRate map[netip.Addr]*rateLimiter // 送信元ごとの扉の回数
	doorAll  *rateLimiter                // 全体の扉の回数

	doorSem chan struct{} // 同時に処理する扉の依頼（maxDoorConcurrent まで）。s.mu の外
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
	if s.wsSrv != nil {
		_ = s.wsSrv.Close() // 待ち受けと、まだ WebSocket になっていない接続を閉じる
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

// admitResult は reserveInbound の結果。
type admitResult int

const (
	admitOK          admitResult = iota
	admitRateLimited             // 送信元ごとの新しい接続の回数を超えた
	admitPerIP                   // 送信元ごとの数を超え、追い出せる未認証の接続も無い
	admitFull                    // 全体が埋まり、追い出せる未認証の接続も無い（か閉じている）
)

// admit は受け付けた接続を数の上限で確かめ、読み書きを始める。
func (s *session) admit(nc net.Conn) {
	ap, ok := addrPortOf(nc.RemoteAddr())
	if !ok {
		reject(nc)
		return
	}
	c, res := s.reserveInbound(ap)
	if res != admitOK {
		reject(nc)
		return
	}
	s.startInbound(c, nc)
}

// reserveInbound は送信元 ap からの新しい接続の枠を取る（表に入れるが、まだ読み書きはしない）。
// 送信元ごとの数（MaxConnsPerIP）を超えるなら、その送信元のいちばん古い未認証の接続を追い出して空ける
// （同じ送信元の未認証の接続だけで枠を埋めて、同じ NAT・入口の後ろの正しい相手を締め出せないように）。
// 未認証の接続の枠（MaxPendingConns）か全体（MaxConns）が埋まっているなら、全体でいちばん古い未認証の接続を追い出す。
// WebSocket の待ち受けは 101 を返す前にこれを呼び、断るときは HTTP の 429/503 で答える。
func (s *session) reserveInbound(ap netip.AddrPort) (*tcpConn, admitResult) {
	ip := ap.Addr().Unmap()
	ap = netip.AddrPortFrom(ip, ap.Port())
	opts := &s.b.opts
	key := limitKey(ip)

	s.mu.Lock()
	// 送信元ごとの新しい接続の回数（超えたら何も割り当てずに閉じる）
	if opts.ConnRate > 0 && !s.allowConnLocked(key, time.Now()) {
		s.mu.Unlock()
		s.b.rateLimited.Add(1)
		return nil, admitRateLimited
	}
	if s.closing {
		s.mu.Unlock()
		s.b.rejected.Add(1)
		return nil, admitFull
	}
	var victims []*tcpConn
	if s.perIP[key] >= opts.MaxConnsPerIP {
		v := s.oldestPendingLocked(key, true)
		if v == nil {
			s.mu.Unlock()
			s.b.rejected.Add(1)
			s.b.log.Debug("tcp connection rejected (per-source limit)", "remote", ip.String())
			return nil, admitPerIP
		}
		s.dropInboundLocked(v)
		victims = append(victims, v)
	}
	if len(s.pending) >= opts.MaxPendingConns || len(s.inbound) >= opts.MaxConns {
		// 未認証の接続の枠か全体が埋まっている。いちばん古い未認証の接続を切って空ける
		// （認証した接続しかなければ断る）
		v := s.oldestPendingLocked(netip.Addr{}, false)
		if v == nil {
			s.mu.Unlock()
			for _, v := range victims { // 上で外したものは戻さない（未認証のまま枠を埋めていたもの）
				v.close()
			}
			s.b.rejected.Add(1)
			s.b.log.Debug("tcp connection rejected (limit)", "remote", ip.String())
			return nil, admitFull
		}
		s.dropInboundLocked(v)
		victims = append(victims, v)
	}
	c := newConn(s, true, "")
	c.ip = key
	c.ep = &Endpoint{c: c, addr: ap, str: Scheme + ap.String()}
	c.seq = s.seq
	s.seq++
	s.inbound[c] = struct{}{}
	s.pending[c] = struct{}{}
	s.perIP[c.ip]++
	s.mu.Unlock()
	s.b.accepted.Add(1)
	for _, v := range victims {
		s.b.evicted.Add(1)
		s.b.log.Debug("tcp connection evicted (pending limit)", "remote", v.ep.str)
		v.close()
	}
	return c, admitOK
}

// startInbound は reserveInbound で枠を取った接続の読み書きを始める（そのあいだに追い出された・閉じたなら nc を閉じる）。
func (s *session) startInbound(c *tcpConn, nc net.Conn) {
	opts := &s.b.opts
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	if ws, ok := nc.(*wsConn); ok {
		ws.authed = &c.authed
	}
	c.mu.Lock()
	if c.isClosed() {
		c.mu.Unlock()
		reject(nc)
		return
	}
	c.nc = nc
	c.mu.Unlock()
	s.mu.Lock()
	if _, ok := s.inbound[c]; !ok || s.closing {
		s.mu.Unlock()
		c.close()
		return
	}
	s.wg.Add(2)
	s.mu.Unlock()
	ipStr := c.ep.addr.Addr().String()
	c.mu.Lock()
	c.authTimer = time.AfterFunc(opts.AuthTimeout, func() {
		if !c.authed.Load() && !c.isClosed() {
			s.b.authTimeouts.Add(1)
			s.b.log.Debug("tcp connection closed (no handshake)", "remote", ipStr)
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
	if f, ok := s.dialFail[key]; ok {
		if time.Since(f.at) < f.wait {
			return nil, errDialBackoff
		}
	}
	c := newConn(s, false, key)
	s.outbound[key] = c
	s.wg.Add(1)
	go c.runOutbound()
	return c, nil
}

// dialFailure は、つなげなかった宛先の最後の失敗の時刻・続けて失敗した数・次につなぐまでの待ち。
type dialFailure struct {
	at    time.Time
	fails int
	wait  time.Duration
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
	s.noteDialFailLocked(c.key)
}

// noteDialFailLocked は宛先 key の失敗を覚える（s.mu を持って呼ぶ）。"tcp://" はいつも dialBackoff だけ待つ。
// "wss://" は続けて失敗するほど待ちを倍にする（maxWSDialBackoff まで）。https の入口の後ろの相手は、断る（429）・
// 相手を登録していない（101 のあと AuthTimeout で切る）ときも WireGuard の再送ごとに TLS と HTTP をやり直すことになり、
// 入口の回数の上限（ほかの鯖と共有）を食うため。
func (s *session) noteDialFailLocked(key string) {
	now := time.Now()
	if _, ok := s.dialFail[key]; !ok && len(s.dialFail) >= maxDialFailMemory {
		for k, f := range s.dialFail {
			if now.Sub(f.at) >= f.wait {
				delete(s.dialFail, k)
			}
		}
		if len(s.dialFail) >= maxDialFailMemory {
			clear(s.dialFail)
		}
	}
	f := s.dialFail[key]
	f.fails++
	f.at = now
	f.wait = dialBackoff
	if strings.HasPrefix(key, WSScheme) {
		f.wait = min(dialBackoff<<min(f.fails-1, 10), maxWSDialBackoff)
	}
	s.dialFail[key] = f
}

// outboundFailed は、つながったが相手から WireGuard のメッセージを 1 つも受け取らないまま切れた接続を失敗として覚える
// （wss:// の待ちを伸ばすため。"tcp://" の待ちは今までどおり。表からは close が外している）。
func (s *session) outboundFailed(c *tcpConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closing {
		s.noteDialFailLocked(c.key)
	}
}

// outboundOK は、つなぎに行った接続で相手からメッセージを受け取った（つながっている）印。失敗の数を忘れる。
func (s *session) outboundOK(key string) {
	s.mu.Lock()
	delete(s.dialFail, key)
	s.mu.Unlock()
}

func (s *session) remove(c *tcpConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.inbound {
		s.dropInboundLocked(c)
		return
	}
	if s.outbound[c.key] == c {
		delete(s.outbound, c.key)
	}
}

// dropInboundLocked は受け付けた接続を表から外す（s.mu を持って呼ぶ。外したあとの close は表に触らない）。
func (s *session) dropInboundLocked(c *tcpConn) {
	if _, ok := s.inbound[c]; !ok {
		return
	}
	delete(s.inbound, c)
	delete(s.pending, c)
	if n := s.perIP[c.ip] - 1; n > 0 {
		s.perIP[c.ip] = n
	} else {
		delete(s.perIP, c.ip)
	}
}

// allowConnLocked は送信元 key の新しい接続を受け付けてよいか（Options.ConnRate のトークンバケット）。s.mu を持って呼ぶ。
// 覚える送信元が maxConnRateEntries を超えるなら、満タンに戻った（しばらく来ていない）ものから忘れる。
func (s *session) allowConnLocked(key netip.Addr, now time.Time) bool {
	opts := &s.b.opts
	return allowFrom(s.connRate, maxConnRateEntries, key, now, func() *rateLimiter {
		return newRateLimiter(opts.ConnRate, opts.ConnBurst)
	})
}

// allowFrom は送信元 key のトークンバケット（なければ mk で作る）から 1 件ぶん使えるか。
// 覚える送信元が limit を超えるなら、満タンに戻った（しばらく来ていない）ものから忘れ、それでも多ければ適当に忘れる。
func allowFrom(m map[netip.Addr]*rateLimiter, limit int, key netip.Addr, now time.Time, mk func() *rateLimiter) bool {
	l := m[key]
	if l == nil {
		if len(m) >= limit {
			for k, v := range m {
				if v.tokens+now.Sub(v.last).Seconds()*v.rate >= v.burst {
					delete(m, k)
				}
			}
			for k := range m {
				if len(m) < limit {
					break
				}
				delete(m, k)
			}
		}
		l = mk()
		m[key] = l
	}
	return l.allow(now)
}

// oldestPendingLocked は追い出す未認証の受け付けた接続（なければ nil）。byIP なら送信元 key のものだけから選ぶ。
// ハンドシェイクの始まり（種類 1）をまだ 1 つも送ってきていない接続のうち、いちばん古いものを先に選ぶ。
// 無ければ、いちばん古い未認証の接続（PR #58 見直し 2 のあとで 4：正しい相手は 101 のあとすぐ種類 1 を送るので、
// device が負荷の高いときに cookie で答えて未認証のままでも、黙っている接続より後に回す）。s.mu を持って呼ぶ。
func (s *session) oldestPendingLocked(key netip.Addr, byIP bool) *tcpConn {
	var silent, old *tcpConn
	for c := range s.pending {
		if byIP && c.ip != key {
			continue
		}
		if old == nil || c.seq < old.seq {
			old = c
		}
		if !c.gotInit.Load() && (silent == nil || c.seq < silent.seq) {
			silent = c
		}
	}
	if silent != nil {
		return silent
	}
	return old
}

// markPendingDone は認証した接続を未認証の表から外す。
func (s *session) markPendingDone(c *tcpConn) {
	s.mu.Lock()
	delete(s.pending, c)
	s.mu.Unlock()
}

// reapLoop は、device が SendIdleTimeout のあいだ送っていない接続を切る（受け取るだけの接続を残さない）。
// 未認証の受け付けた接続は AuthTimeout に任せる。
func (s *session) reapLoop() {
	defer s.wg.Done()
	limit := s.b.opts.SendIdleTimeout
	every := min(max(limit/4, 50*time.Millisecond), 30*time.Second)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-s.closed:
			return
		case <-tick.C:
		}
		cutoff := time.Now().Add(-limit).UnixNano()
		var stale []*tcpConn
		s.mu.Lock()
		for c := range s.inbound {
			if c.authed.Load() && c.lastSend.Load() < cutoff {
				stale = append(stale, c)
			}
		}
		for _, c := range s.outbound {
			if c.lastSend.Load() < cutoff {
				stale = append(stale, c)
			}
		}
		s.mu.Unlock()
		for _, c := range stale {
			if !c.isClosed() {
				s.b.sendIdle.Add(1)
				s.b.log.Debug("tcp connection closed (device stopped sending)", "endpoint", c.name())
			}
			c.close()
		}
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

	seq    uint64 // 受け付けた順（未認証の接続を追い出す順）
	sendq  chan []byte
	queued atomic.Int64
	authed atomic.Bool
	authCh chan struct{} // 認証したら閉じる（未認証の上限で止めた読み取りを再開する）
	// lastSend は device が最後にこの接続へ（cookie reply 以外を）送った時刻（UnixNano）。作ったときの時刻から始める
	lastSend atomic.Int64
	done     chan struct{}
	once     sync.Once
	// gotMsg はつなぎに行った接続で、相手から WireGuard のメッセージを 1 つでも受け取った印
	gotMsg atomic.Bool
	// gotInit は受け付けた接続で、相手からハンドシェイクの始まり（種類 1）を 1 つでも受け取った印（未認証の接続を追い出す順に使う）
	gotInit atomic.Bool
	// door は扉の接続の印（最初のフレームが扉の依頼だった。Send はこの接続へ書かない）
	door atomic.Bool
	// final は扉の答え（2 バイトの長さ＋本体）。writeLoop がこれを書いたら閉じる。受け付けた接続だけ（つなぎに行く側は nil）
	final chan []byte

	mu        sync.Mutex
	nc        net.Conn // つなぎに行く側はつながるまで nil
	authTimer *time.Timer
}

func newConn(s *session, inbound bool, key string) *tcpConn {
	c := &tcpConn{
		s:       s,
		inbound: inbound,
		key:     key,
		sendq:   make(chan []byte, sendQueueLen),
		authCh:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	if inbound {
		c.final = make(chan []byte, 1)
	}
	c.lastSend.Store(time.Now().UnixNano())
	return c
}

// name はログ用の接続先（c.ep はつなぎに行く側ではつながってから決まるので、ほかのゴルーチンからは読まない）。
func (c *tcpConn) name() string {
	if c.inbound {
		return c.ep.str
	}
	return keyString(c.key)
}

// keyString はつなぎに行く宛先の表から接続先の書き方に戻す（"tcp://" は宛先の表では頭を外して持つ。"wss://" はそのまま）。
func keyString(key string) string {
	if strings.HasPrefix(key, WSScheme) {
		return key
	}
	return Scheme + key
}

// markAuthed は device がこの接続へ送った印を付ける（1 度だけ）。
func (c *tcpConn) markAuthed() {
	if c.authed.Load() || !c.authed.CompareAndSwap(false, true) {
		return
	}
	close(c.authCh)
	if c.inbound {
		c.s.markPendingDone(c)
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
		case f := <-c.final:
			// 扉の答え：これだけを書き、書き終えたら送る側を閉じ（FIN は答えのあとに出る）、接続を閉じる。
			// 扉の接続へは Send が書かないので、送信の待ち行列は空のまま。書くのはこのゴルーチンだけ
			_ = nc.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := nc.Write(f); err == nil {
				if tc, ok := nc.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}
			return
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
	var preFrames, preBytes int
	first := c.inbound // 扉の依頼を受けるのは、受け付けた接続の最初のフレームだけ
	lim := newRateLimiter(opts.FrameRate, opts.FrameBurst)
	for {
		// 未認証のまま上限まで渡したら、認証するか切られるまで読まない
		if !c.authed.Load() && (preFrames >= preAuthFrames || preBytes >= preAuthBytes) {
			c.s.b.preAuthHeld.Add(1)
			c.s.b.log.Debug("tcp connection held (pre-auth limit)", "remote", c.name())
			select {
			case <-c.authCh:
			case <-c.done:
				return
			case <-c.s.closed:
				return
			}
		}
		if wait := lim.take(time.Now()); wait > 0 {
			c.s.b.throttled.Add(1)
			t := time.NewTimer(wait)
			select {
			case <-t.C:
			case <-c.done:
				t.Stop()
				return
			case <-c.s.closed:
				t.Stop()
				return
			}
		}
		_ = nc.SetReadDeadline(time.Now().Add(opts.IdleTimeout))
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			c.noteReadErr(err)
			return
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n == 0 || n > MaxPacketSize {
			c.s.b.badFrames.Add(1)
			c.s.b.log.Debug("tcp connection closed (bad frame)", "remote", c.name())
			return
		}
		_ = nc.SetReadDeadline(time.Now().Add(payloadTimeout))
		buf := getBuf(n)
		if _, err := io.ReadFull(br, (*buf)[:n]); err != nil {
			putBuf(buf)
			c.noteReadErr(err)
			return
		}
		if !validMessage((*buf)[:n]) {
			if first {
				if fn, card, ok := c.s.b.doorFor((*buf)[:n]); ok {
					putBuf(buf)
					c.serveDoor(fn, card)
					return
				}
			}
			putBuf(buf)
			c.s.b.badFrames.Add(1)
			c.s.b.log.Debug("tcp connection closed (not a wireguard message)", "remote", c.name())
			return
		}
		first = false
		if !c.inbound && !c.gotMsg.Load() && c.gotMsg.CompareAndSwap(false, true) {
			c.s.outboundOK(c.key)
		}
		if !c.authed.Load() {
			preFrames++
			preBytes += n
			if c.inbound && (*buf)[0] == messageInitiation {
				c.gotInit.Store(true)
			}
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
		c.s.b.log.Debug("tcp connection closed (idle)", "remote", c.name())
	}
}

// runOutbound は宛先へつなぎ、つながったら読み書きを始める。
func (c *tcpConn) runOutbound() {
	s := c.s
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, s.b.opts.DialTimeout)
	d := net.Dialer{ControlContext: destinationControl(s.b.opts.AllowLoopback)}
	var nc net.Conn
	var err error
	if strings.HasPrefix(c.key, WSScheme) {
		nc, err = s.dialWS(ctx, &d, c.key)
	} else {
		nc, err = d.DialContext(ctx, "tcp", c.key)
	}
	cancel()
	if err != nil {
		if !c.isClosed() {
			s.dialFailed(c)
			if errors.Is(err, ErrDestinationNotAllowed) {
				s.b.dialRefused.Add(1)
				s.b.log.Warn("tcp endpoint refused: destination address not allowed", "endpoint", keyString(c.key))
			} else {
				s.b.log.Debug("tcp dial failed", "endpoint", keyString(c.key), "err", err)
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
	if ws, ok := nc.(*wsConn); ok {
		ws.authed = &c.gotMsg // つなぎに行く側では、相手からメッセージを受け取るまでを「確かめる前」とする
	}
	c.nc = nc
	c.ep = &Endpoint{key: c.key, addr: ap, str: keyString(c.key)}
	c.mu.Unlock()

	s.wg.Add(1) // このゴルーチンがまだ数に入っているので、Wait と競合しない
	go func() {
		defer s.wg.Done()
		c.readLoop(nc)
	}()
	c.writeLoop(nc)
	if strings.HasPrefix(c.key, WSScheme) && !c.gotMsg.Load() {
		s.outboundFailed(c)
	}
}

// destinationControl は net.Dialer.ControlContext に置く宛先の確かめ。名前を解決したあとの、実際につなぐアドレスで
// 確かめる（解決し直しで行き先を替えられないように）。複数のアドレスがあれば、断ったものを飛ばして次を試す。
func destinationControl(allowLoopback bool) func(context.Context, string, string, syscall.RawConn) error {
	return func(_ context.Context, _, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return ErrDestinationNotAllowed
		}
		return CheckDestination(ap.Addr(), allowLoopback)
	}
}

// ---- フレームの数の上限（トークンバケット） ----

type rateLimiter struct {
	rate   float64 // 1 秒に増える数
	burst  float64
	tokens float64
	last   time.Time
}

func newRateLimiter(rate, burst int) *rateLimiter {
	return &rateLimiter{rate: float64(rate), burst: float64(burst), tokens: float64(burst)}
}

// allow は 1 件ぶんあれば使って true、なければ使わずに false（待たない）。
func (l *rateLimiter) allow(now time.Time) bool {
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// refund は allow で使った 1 件ぶんを返す（burst を超えない）。
func (l *rateLimiter) refund() {
	l.tokens = min(l.burst, l.tokens+1)
}

// take は 1 件ぶん使う。足りなければ、足りるまでの待ち時間を返す（そのぶんは先に使ったことにする）。
func (l *rateLimiter) take(now time.Time) time.Duration {
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	l.tokens--
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

// ---- Endpoint ----

// Endpoint は TCP の接続先。受け付けた接続（その接続だけに送る）か、つなぎに行く宛先 "host:port"・"wss://..."。
type Endpoint struct {
	c    *tcpConn       // 受け付けた接続（nil ならつなぎに行く宛先）
	key  string         // つなぎに行く宛先 "host:port"（WebSocket は "wss://host:port/path"）
	addr netip.AddrPort // 相手のアドレス（ホスト名でまだつないでいなければ空）
	str  string         // "tcp://..."
}

var _ conn.Endpoint = (*Endpoint)(nil)

// ParseEndpoint は "tcp://host:port" と "wss://host[:port]/path" を読む（ホスト名はつなぐたびに解決する）。
// wss の書き方はポートを必ず書いた形にそろえる（canonicalWS）。
func ParseEndpoint(s string) (*Endpoint, error) {
	if strings.HasPrefix(s, WSScheme) {
		host, port, path, err := SplitWSEndpoint(s)
		if err != nil {
			return nil, err
		}
		key := canonicalWS(host, port, path)
		ep := &Endpoint{key: key, str: key}
		if ip, err := netip.ParseAddr(host); err == nil {
			ep.addr = netip.AddrPortFrom(ip, port)
		}
		return ep, nil
	}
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
