package tcpbind

// 扉（自動公開モード。Docs/AuroraLink.md 4.14.2）。
//
// 待ち受け側：SetDoor で扉の関数を置いているときだけ、受け付けた接続の最初のフレームが WireGuard の形でなく、
// 本体が `AURJ` ＋ カード（表示できる ASCII 0x20〜0x7e を 1 文字以上、本体 MaxDoorBody バイトまで）なら扉の依頼として扱う。
//   - 送信元（IPv4 はアドレス、IPv6 は /64）ごとに 10 秒に 1 回・続けて 3 回まで、全体で 1 秒 5 回・続けて 20 回まで。
//     超えたら何も返さずに切る（DoorLimited）。覚える送信元は maxDoorEntries まで。
//   - 同時に処理するのは maxDoorConcurrent 本まで。超えたら `AURN busy` を返す。
//   - 扉の関数の処理は 5 秒まで。過ぎたら何も返さずに切る（関数は ctx が終わったらすぐ戻ること。戻るまでは
//     同時の数の枠を 1 つ使ったままになり、Close もその関数が戻るのを待つ）。
//   - 関数の答えは本体まるごと（`AURA`・`AURN` で始まり MaxDoorBody バイトまで）。それ以外の答え（nil を含む）なら
//     何も返さずに切る。答えは DoorAccept・DoorRefuse で作る。
//   - 答えは 1 フレームだけを接続の writeLoop が書き、書き終えたら送る側を閉じてから接続を閉じる
//     （書くのは writeLoop だけ。扉の接続へは Send が書かないので、答えの前後にほかのフレームは出ない）。
//   - 扉の接続は認証の印を付けず（AuthTimeout・未認証の枠など待ち受けのほかの守りはそのまま効く）、device へは何も渡さない。
// 扉が無いとき・形の違う依頼（長すぎる・ASCII でない・カードが空）・2 つ目以降のフレームの `AURJ` は、今までと同じく
// 形の誤り（BadFrames）として何も返さずに切る。
//
// つなぎに行く側：DoorRequest。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// DoorFunc は扉の依頼に答える関数。remote は依頼してきた接続の送信元、card は `AURJ` のあとの本体（表示できる ASCII）。
// 返すのは答えの本体まるごと（DoorAccept・DoorRefuse で作る）。答えない（何も返さずに切る）なら nil。
// ctx は 5 秒（と Close）で終わる。終わったらすぐ戻ること。いくつも同時に呼ばれる（maxDoorConcurrent 本まで）。
type DoorFunc func(ctx context.Context, remote netip.AddrPort, card string) (reply []byte)

const (
	// DoorRequestPrefix は扉の依頼の本体の頭（そのあとにカード）。
	DoorRequestPrefix = "AURJ"
	// DoorAcceptPrefix は受け入れた答えの頭（そのあとにこちらのカード）。
	DoorAcceptPrefix = "AURA"
	// DoorRefusePrefix は断った答えの頭（そのあとに理由）。
	DoorRefusePrefix = "AURN"
	// MaxDoorBody は扉の依頼・答えの本体の最大（バイト）。
	MaxDoorBody = 4100

	// 断る理由（DoorRefuse に渡す）
	DoorReasonInvalid = "invalid" // カードの誤り・自分のカード
	DoorReasonFull    = "full"    // 相手の枠が埋まっている
	DoorReasonRefused = "refused" // ブロック・隔離中・無効・確かめの誤り
	DoorReasonBusy    = "busy"    // 同時の数の上限（tcpbind が返す）

	doorSourceRate     = 0.1 // 送信元ごとの扉の回数（件/秒。10 秒に 1 回）
	doorSourceBurst    = 3
	doorGlobalRate     = 5 // 全体の扉の回数（件/秒）
	doorGlobalBurst    = 20
	maxDoorEntries     = 4096 // 扉の回数を覚える送信元の数
	maxDoorConcurrent  = 8
	doorHandlerTimeout = 5 * time.Second
	doorClientTimeout  = 10 * time.Second
)

var (
	// ErrDoorClosed は相手が答えずに切った（扉が閉じている・回数を超えた・形の誤りで切られたなど）。
	ErrDoorClosed = errors.New("tcpbind: door closed without reply")
	// ErrDoorTimeout は時間内に答えが来なかった（全体 10 秒か ctx の期限）。
	ErrDoorTimeout = errors.New("tcpbind: door request timed out")
	// ErrDoorBadReply は答えの形の誤り（長さ 0・MaxDoorBody 超え・頭が AURA・AURN でない）。
	ErrDoorBadReply = errors.New("tcpbind: bad door reply")
)

// DoorAccept は受け入れた答えの本体（`AURA` ＋ こちらのカード）を作る。
func DoorAccept(card string) []byte { return append([]byte(DoorAcceptPrefix), card...) }

// DoorRefuse は断った答えの本体（`AURN` ＋ 理由。DoorReason*）を作る。
func DoorRefuse(reason string) []byte { return append([]byte(DoorRefusePrefix), reason...) }

// DoorRequestBody は扉の依頼の本体（`AURJ` ＋ カード）を作る。
func DoorRequestBody(card string) []byte { return append([]byte(DoorRequestPrefix), card...) }

// SetDoor は扉の関数を置く（nil なら扉を閉じる）。通信の途中でいつ呼んでもよい。
// 閉じたあとに来た依頼は形の誤りとして切る（処理中の依頼はそのまま答える）。Open・Close をまたいで残る。
func (b *Bind) SetDoor(fn DoorFunc) {
	if fn == nil {
		b.door.Store(nil)
		return
	}
	b.door.Store(&fn)
}

// doorFor は、最初のフレームの本体 p が扉の依頼で、扉が開いていれば、扉の関数とカードを返す。
func (b *Bind) doorFor(p []byte) (DoorFunc, string, bool) {
	fp := b.door.Load()
	if fp == nil || len(p) <= len(DoorRequestPrefix) || len(p) > MaxDoorBody || string(p[:len(DoorRequestPrefix)]) != DoorRequestPrefix {
		return nil, "", false
	}
	card := p[len(DoorRequestPrefix):]
	if !printableASCII(card) {
		return nil, "", false
	}
	return *fp, string(card), true
}

func printableASCII(p []byte) bool {
	for _, ch := range p {
		if ch < 0x20 || ch > 0x7e {
			return false
		}
	}
	return true
}

// allowDoor は送信元 key から扉の依頼を受けてよいか（送信元ごと、そのあと全体）。
// 送信元ごとに断られた依頼で全体の回数を減らさない（1 つの送信元が全体の枠を使い切れないように）。
// 全体で断ったときは、いま使った送信元ごとの 1 回を返す（ほかの送信元の洪水で、正しい送信元の回数まで減らさないように）。
func (s *session) allowDoor(key netip.Addr, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !allowFrom(s.doorRate, maxDoorEntries, key, now, func() *rateLimiter {
		return &rateLimiter{rate: doorSourceRate, burst: doorSourceBurst, tokens: doorSourceBurst}
	}) {
		return false
	}
	if !s.doorAll.allow(now) {
		if l := s.doorRate[key]; l != nil {
			l.refund()
		}
		return false
	}
	return true
}

// serveDoor は扉の依頼に答える（readLoop から呼ぶ。戻ったら readLoop は接続を閉じる）。
func (c *tcpConn) serveDoor(fn DoorFunc, card string) {
	s := c.s
	b := s.b
	c.door.Store(true)
	b.doorRequests.Add(1)
	if !s.allowDoor(c.ip, time.Now()) {
		b.doorLimited.Add(1)
		b.log.Debug("tcp door request dropped (rate limit)", "remote", c.name())
		return
	}
	var reply []byte
	select {
	case s.doorSem <- struct{}{}:
		reply = c.callDoor(fn, card) // 枠は関数が戻ったときに返す
	default:
		reply = DoorRefuse(DoorReasonBusy)
	}
	switch {
	case len(reply) > MaxDoorBody, len(reply) < len(DoorAcceptPrefix):
		reply = nil
	case string(reply[:len(DoorAcceptPrefix)]) == DoorAcceptPrefix:
		b.doorAccepted.Add(1)
	case string(reply[:len(DoorRefusePrefix)]) == DoorRefusePrefix:
		b.doorRefused.Add(1)
	default:
		reply = nil
	}
	if reply == nil {
		b.log.Debug("tcp door request closed without reply", "remote", c.name())
		return
	}
	frame := binary.BigEndian.AppendUint16(make([]byte, 0, headerSize+len(reply)), uint16(len(reply)))
	frame = append(frame, reply...)
	select {
	case c.final <- frame:
	default:
		return
	}
	// writeLoop が書き終えて閉じるまで待つ（ここで戻ると、書く前に閉じてしまう）。書き込みは writeTimeout まで
	select {
	case <-c.done:
	case <-s.closed:
	}
}

// callDoor は扉の関数を別のゴルーチンで呼び、doorTimeout まで待つ。過ぎたら（関数が戻っていなくても）nil。
// 同時の数の枠（s.doorSem）は関数が戻ったときに返す。
func (c *tcpConn) callDoor(fn DoorFunc, card string) []byte {
	s := c.s
	ctx, cancel := context.WithTimeout(s.ctx, s.b.opts.doorTimeout)
	defer cancel()
	res := make(chan []byte, 1)
	remote := c.ep.addr
	s.wg.Add(1) // readLoop のゴルーチンがまだ数に入っているので、Wait と競合しない
	go func() {
		defer s.wg.Done()
		defer func() { <-s.doorSem }()
		var reply []byte
		defer func() {
			if r := recover(); r != nil {
				s.b.log.Error("tcp door handler panicked", "err", fmt.Sprint(r))
				reply = nil
			}
			res <- reply
		}()
		reply = fn(ctx, remote, card)
	}()
	select {
	case reply := <-res:
		if ctx.Err() != nil {
			return nil // 期限を過ぎてからの答えは使わない
		}
		return reply
	case <-ctx.Done():
		s.b.log.Debug("tcp door request timed out", "remote", c.name())
		return nil
	case <-c.done:
		return nil
	}
}

// DoorRequest は endpoint（"tcp://host:port" だけ）の扉に body（`AURJ` ＋ カード。DoorRequestBody）を送り、
// 答えの本体（`AURA`・`AURN` で始まる。頭を含む）を返す。名前を解決したあとの、実際につなぐアドレスを
// CheckDestination で確かめる（allowLoopback はループバックだけを許す。試験だけ）。全体で 10 秒まで（ctx の期限が先ならそれまで）。
// 誤り：宛先がだめなら ErrDestinationNotAllowed、答えずに切られたら ErrDoorClosed、時間切れは ErrDoorTimeout、
// 答えの形の誤りは ErrDoorBadReply、ctx を取り消したら context.Canceled。つなげない（接続を拒まれた・名前を解決できない）
// ときはそれを包んだ誤り。
func DoorRequest(ctx context.Context, endpoint string, body []byte, allowLoopback bool) ([]byte, error) {
	if len(body) <= len(DoorRequestPrefix) || len(body) > MaxDoorBody || string(body[:len(DoorRequestPrefix)]) != DoorRequestPrefix {
		return nil, errors.New("tcpbind: bad door request")
	}
	ep, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, doorClientTimeout)
	defer cancel()
	d := net.Dialer{ControlContext: destinationControl(allowLoopback)}
	nc, err := d.DialContext(ctx, "tcp", ep.key)
	if err != nil {
		if errors.Is(err, ErrDestinationNotAllowed) {
			return nil, ErrDestinationNotAllowed
		}
		if e := doorCtxErr(ctx, err); e != nil {
			return nil, e
		}
		return nil, fmt.Errorf("tcpbind: door dial: %w", err)
	}
	defer nc.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	// ctx が先に取り消されたら、待っている読み書きをすぐ終わらせる
	stop := context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	req := binary.BigEndian.AppendUint16(make([]byte, 0, headerSize+len(body)), uint16(len(body)))
	req = append(req, body...)
	if _, err := nc.Write(req); err != nil {
		return nil, doorIOErr(ctx, err)
	}
	var hdr [headerSize]byte
	if _, err := io.ReadFull(nc, hdr[:]); err != nil {
		return nil, doorIOErr(ctx, err)
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n < len(DoorAcceptPrefix) || n > MaxDoorBody {
		return nil, ErrDoorBadReply
	}
	reply := make([]byte, n)
	if _, err := io.ReadFull(nc, reply); err != nil {
		return nil, doorIOErr(ctx, err)
	}
	if p := string(reply[:len(DoorAcceptPrefix)]); p != DoorAcceptPrefix && p != DoorRefusePrefix {
		return nil, ErrDoorBadReply
	}
	return reply, nil
}

// doorCtxErr は ctx が終わったための誤りなら、時間切れは ErrDoorTimeout、取り消しは ctx の誤りを返す（ほかは nil）。
func doorCtxErr(ctx context.Context, err error) error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return ErrDoorTimeout
	case ctx.Err() != nil:
		return ctx.Err()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrDoorTimeout
	}
	return nil
}

// doorIOErr はつないだあとの読み書きの誤りを分ける（相手が切った → ErrDoorClosed）。
func doorIOErr(ctx context.Context, err error) error {
	if e := doorCtxErr(ctx, err); e != nil {
		return e
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) {
		return ErrDoorClosed
	}
	return fmt.Errorf("tcpbind: door: %w", err)
}
