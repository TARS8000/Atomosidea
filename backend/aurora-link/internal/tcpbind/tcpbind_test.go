package tcpbind

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

// ---- 試験の道具 ----

type rx struct {
	data []byte
	ep   *Endpoint
}

// receiver は device の代わりに ReceiveFunc を回す。respond が true を返したパケットには、
// 同じ Endpoint へ reply を送り返す（device がハンドシェイクに答えるのと同じ）。
type receiver struct {
	out  chan rx
	errc chan error
}

func startReceiver(t *testing.T, b *Bind, fn conn.ReceiveFunc, reply func(p []byte) []byte) *receiver {
	t.Helper()
	r := &receiver{out: make(chan rx, 1024), errc: make(chan error, 1)}
	go func() {
		const batch = 8
		bufs := make([][]byte, batch)
		for i := range bufs {
			bufs[i] = make([]byte, MaxPacketSize)
		}
		sizes := make([]int, batch)
		eps := make([]conn.Endpoint, batch)
		for {
			n, err := fn(bufs, sizes, eps)
			if err != nil {
				r.errc <- err
				return
			}
			for i := 0; i < n; i++ {
				if sizes[i] == 0 {
					continue
				}
				data := append([]byte(nil), bufs[i][:sizes[i]]...)
				ep := eps[i].(*Endpoint)
				if reply != nil {
					if resp := reply(data); resp != nil {
						_ = b.Send([][]byte{resp}, ep)
					}
				}
				select {
				case r.out <- rx{data: data, ep: ep}:
				default:
				}
			}
		}
	}()
	return r
}

func (r *receiver) next(t *testing.T, d time.Duration) rx {
	t.Helper()
	select {
	case p := <-r.out:
		return p
	case <-time.After(d):
		t.Fatalf("no packet within %v", d)
		return rx{}
	}
}

func openBind(t *testing.T, opts Options) (*Bind, conn.ReceiveFunc, int) {
	t.Helper()
	b := New(opts)
	fns, port, err := b.Open(0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(fns) != 1 {
		t.Fatalf("want 1 receive func, got %d", len(fns))
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, fns[0], int(port)
}

func frame(p []byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(len(p)))
	return append(out, p...)
}

// msg は WireGuard の種類（リトルエンディアン 4 バイト）を頭に付けたパケットを作る。
func msg(typ byte, size int, fill byte) []byte {
	p := bytes.Repeat([]byte{fill}, size)
	p[0], p[1], p[2], p[3] = typ, 0, 0, 0
	return p
}

func dialRaw(t *testing.T, port int) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dialRejected は断られるはずの接続を開き、閉じられるまでのバイト数と時間を返す。断る側は SetLinger(0) で
// RST を返すので、遅い環境（-race）では connect の結果を確かめる前に RST が届き、dial そのものが
// ECONNRESET になることがある。それも「すぐ閉じられた」として扱う。
func dialRejected(t *testing.T, port int, limit time.Duration) (int, time.Duration) {
	t.Helper()
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 2*time.Second)
	if err != nil {
		if errors.Is(err, syscall.ECONNRESET) {
			return 0, 0
		}
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return waitClosed(t, c, limit)
}

// waitClosed は相手が接続を閉じるまで読み、読めたバイト数と閉じるまでの時間を返す。
func waitClosed(t *testing.T, c net.Conn, limit time.Duration) (int, time.Duration) {
	t.Helper()
	start := time.Now()
	_ = c.SetReadDeadline(start.Add(limit))
	n, err := io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("connection not closed within %v", limit)
	}
	return int(n), time.Since(start)
}

// stillOpen は d のあいだ閉じられないことを確かめる。
func stillOpen(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	var b [1]byte
	_, err := c.Read(b[:])
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("connection should still be open, got %v", err)
	}
	_ = c.SetReadDeadline(time.Time{})
}

func readFrame(t *testing.T, c net.Conn, d time.Duration) []byte {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		t.Fatalf("read header: %v", err)
	}
	p := make([]byte, binary.BigEndian.Uint16(hdr[:]))
	if _, err := io.ReadFull(c, p); err != nil {
		t.Fatalf("read body: %v", err)
	}
	_ = c.SetReadDeadline(time.Time{})
	return p
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// replyAuth は種類 1（ハンドシェイクの始まり）に種類 2（応答）を返す。
func replyAuth(p []byte) []byte {
	if len(p) >= 4 && p[0] == 1 {
		return msg(2, 92, 0xbb)
	}
	return nil
}

// ---- 接続先の書き方 ----

func TestSplitHostPort(t *testing.T) {
	good := map[string]string{
		"1.2.3.4:51820":      "1.2.3.4:51820",
		"[::1]:7443":         "::1:7443",
		"[::ffff:1.2.3.4]:1": "1.2.3.4:1",
		"Example.COM:443":    "example.com:443",
		"edge-a:7443":        "edge-a:7443",
		"aurora_e2e-a.x:1":   "aurora_e2e-a.x:1",
		"host.:65535":        "host.:65535",
	}
	for in, want := range good {
		h, p, err := SplitHostPort(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if got := h + ":" + strconv.Itoa(int(p)); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	bad := []string{
		"", "host", "host:", "host:0", "host:65536", "host:+1", "host:-1", "host:1x", "host:000001",
		":80", "[::1%eth0]:80", "[fe80::1%25eth0]:80", "0.0.0.0:80", "[::]:80", "224.0.0.1:80",
		"a/b:80", "a b:80", "user@host:80", "-a:80", "a-:80", "a..b:80", "[host]:80", "ho\nst:80",
		"host:80\n", "h?x:1", "h#x:1", "h%41:1",
		strings.Repeat("a", 64) + ".com:1",
		strings.Repeat("a.", 130) + "com:1",
	}
	for _, in := range bad {
		if h, p, err := SplitHostPort(in); err == nil {
			t.Errorf("%q: want error, got %q %d", in, h, p)
		}
	}
}

func TestParseEndpoint(t *testing.T) {
	ep, err := ParseEndpoint("tcp://1.2.3.4:5")
	if err != nil {
		t.Fatal(err)
	}
	if ep.DstToString() != "tcp://1.2.3.4:5" || ep.DstIP().String() != "1.2.3.4" || ep.Inbound() {
		t.Fatalf("bad endpoint %q %v", ep.DstToString(), ep.DstIP())
	}
	if len(ep.DstToBytes()) == 0 || ep.SrcToString() != "" || ep.SrcIP().IsValid() {
		t.Fatal("bad endpoint bytes/src")
	}
	ep, err = ParseEndpoint("tcp://Edge-A:7443")
	if err != nil {
		t.Fatal(err)
	}
	if ep.DstToString() != "tcp://edge-a:7443" || ep.DstIP().IsValid() || len(ep.DstToBytes()) == 0 {
		t.Fatalf("bad hostname endpoint %q", ep.DstToString())
	}
	ep, err = ParseEndpoint("tcp://[::1]:9")
	if err != nil || ep.DstToString() != "tcp://[::1]:9" {
		t.Fatalf("v6: %v %v", ep, err)
	}
	for _, s := range []string{"udp://1.2.3.4:5", "1.2.3.4:5", "tcp://", "TCP://1.2.3.4:5", "tcp://1.2.3.4:5/x", "tcp://" + strings.Repeat("a", 300) + ":1"} {
		if _, err := ParseEndpoint(s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
	b := New(Options{})
	if _, err := b.ParseEndpoint("udp://1.2.3.4:5"); err == nil {
		t.Error("bind.ParseEndpoint: want error for udp")
	}
}

// ---- 受け付けた接続 ----

func TestFramesAndPerConnectionEndpoints(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	if port == 0 || b.Port() != port {
		t.Fatalf("port %d / %d", port, b.Port())
	}
	r := startReceiver(t, b, fn, nil)
	c1 := dialRaw(t, port)
	c2 := dialRaw(t, port)
	p1 := msg(4, 100, 0x11)
	p2 := msg(4, 3000, 0x22) // 小さいバッファに収まらない大きさ
	// 2 つのフレームを 1 回で書き、さらに 1 バイトずつ分けて書く
	if _, err := c1.Write(append(frame(p1), frame(p1)...)); err != nil {
		t.Fatal(err)
	}
	for _, by := range frame(p2) {
		if _, err := c2.Write([]byte{by}); err != nil {
			t.Fatal(err)
		}
	}
	got := map[*Endpoint][][]byte{}
	for i := 0; i < 3; i++ {
		p := r.next(t, 3*time.Second)
		got[p.ep] = append(got[p.ep], p.data)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 distinct endpoints, got %d", len(got))
	}
	var ep1 *Endpoint
	for ep, list := range got {
		if !ep.Inbound() || !strings.HasPrefix(ep.DstToString(), "tcp://127.0.0.1:") || !ep.DstIP().IsValid() {
			t.Fatalf("bad inbound endpoint %q", ep.DstToString())
		}
		switch len(list) {
		case 2:
			ep1 = ep
			if !bytes.Equal(list[0], p1) || !bytes.Equal(list[1], p1) {
				t.Fatal("conn1 payload mismatch")
			}
		case 1:
			if !bytes.Equal(list[0], p2) {
				t.Fatal("conn2 payload mismatch")
			}
		}
	}
	// その接続にだけ送り返せる
	resp := msg(4, 200, 0x33)
	if err := b.Send([][]byte{resp, resp}, ep1); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFrame(t, c1, 2*time.Second), resp) || !bytes.Equal(readFrame(t, c1, 2*time.Second), resp) {
		t.Fatal("response mismatch")
	}
	stillOpen(t, c2, 100*time.Millisecond)
	if c := b.Counters(); c.Inbound != 2 || c.Accepted != 2 {
		t.Fatalf("counters %+v", c)
	}
}

func TestUnauthenticatedSilentConnClosed(t *testing.T) {
	const auth = 300 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth})
	startReceiver(t, b, fn, nil)
	c := dialRaw(t, port)
	n, took := waitClosed(t, c, 5*time.Second)
	if n != 0 {
		t.Fatalf("received %d bytes", n)
	}
	if took < auth/2 || took > auth+2*time.Second {
		t.Fatalf("closed after %v (auth timeout %v)", took, auth)
	}
	waitFor(t, 2*time.Second, "counters", func() bool {
		c := b.Counters()
		return c.AuthTimeouts == 1 && c.Inbound == 0
	})
}

// WireGuard の形をしたごみ（鍵を知らない相手）は device へ渡るが、AuthTimeout で 0 バイトのまま切られる。
func TestUnauthenticatedGarbageConnClosed(t *testing.T) {
	const auth = 400 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth})
	r := startReceiver(t, b, fn, nil) // device は形だけのパケットに何も返さない
	c := dialRaw(t, port)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		sizes := map[byte]int{1: 148, 2: 92, 3: 64, 4: 1000}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			typ := byte(1 + i%4)
			if _, err := c.Write(frame(msg(typ, sizes[typ], byte(i)))); err != nil {
				return
			}
		}
	}()
	n, took := waitClosed(t, c, 5*time.Second)
	if n != 0 {
		t.Fatalf("received %d bytes", n)
	}
	if took > auth+2*time.Second {
		t.Fatalf("closed after %v", took)
	}
	if len(r.out) == 0 {
		t.Fatal("well-formed frames should reach the device (which drops them)")
	}
}

// WireGuard のメッセージの形でないフレーム（1 バイト・種類の誤り・種類と大きさが合わない）は、
// device に渡さずにすぐ切る（鍵を知らない相手が小さなフレームを流して CPU を使わせられないように）。
func TestMalformedMessageClosesConn(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	r := startReceiver(t, b, fn, nil)
	bad := [][]byte{
		{0x01},         // 1 バイト
		msg(4, 31, 0),  // transport の最小（32）より小さい
		msg(1, 147, 0), // 種類 1 は 148 バイトだけ
		msg(2, 148, 0), // 種類 2 は 92 バイトだけ
		msg(3, 92, 0),  // 種類 3 は 64 バイトだけ
		msg(5, 148, 0), // 種類 5 はない
		append([]byte{4, 1, 0, 0}, make([]byte, 28)...), // 種類の上位バイトが 0 でない
	}
	for i, p := range bad {
		c := dialRaw(t, port)
		// 正しいフレームを 1 つ先に送っても、誤ったフレームで切られる
		if _, err := c.Write(append(frame(msg(1, 148, 0)), frame(p)...)); err != nil {
			t.Fatal(err)
		}
		n, took := waitClosed(t, c, 3*time.Second)
		if n != 0 || took > time.Second {
			t.Fatalf("case %d: n=%d took=%v", i, n, took)
		}
		want := uint64(i + 1)
		waitFor(t, time.Second, "bad frame counter", func() bool { return b.Counters().BadFrames == want })
	}
	// 渡ったのは先に送った正しいフレームだけ
	for len(r.out) > 0 {
		if p := <-r.out; len(p.data) != 148 || p.data[0] != 1 {
			t.Fatalf("malformed frame reached the device: %d bytes type %d", len(p.data), p.data[0])
		}
	}
}

func TestValidMessage(t *testing.T) {
	good := [][]byte{msg(1, 148, 0), msg(2, 92, 0), msg(3, 64, 0), msg(4, 32, 0), msg(4, 1500, 0), msg(4, MaxPacketSize, 0)}
	for _, p := range good {
		if !validMessage(p) {
			t.Errorf("type %d size %d: want valid", p[0], len(p))
		}
	}
	bad := [][]byte{nil, {1}, msg(0, 148, 0), msg(1, 92, 0), msg(2, 64, 0), msg(3, 148, 0), msg(4, 31, 0), msg(5, 148, 0), msg(255, 1000, 0)}
	for _, p := range bad {
		if validMessage(p) {
			t.Errorf("%d bytes: want invalid", len(p))
		}
	}
	p := msg(1, 148, 0)
	p[3] = 1
	if validMessage(p) {
		t.Error("non-zero reserved bytes must be invalid")
	}
}

// 鍵を知らない相手が形の正しいフレームを流し続けても、device へ渡るのは preAuthFrames 件まで。
// そのあとは読むのを止め（CPU を使わせない）、AuthTimeout で切る。
func TestPreAuthFrameBudget(t *testing.T) {
	const auth = 1500 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth})
	r := startReceiver(t, b, fn, nil)
	c := dialRaw(t, port)
	var flood []byte
	for i := 0; i < 400; i++ {
		flood = append(flood, frame(msg(4, 32, byte(i)))...)
	}
	go func() { _, _ = c.Write(flood) }()
	waitFor(t, 2*time.Second, "pre-auth hold", func() bool { return b.Counters().PreAuthHeld == 1 })
	time.Sleep(200 * time.Millisecond)
	if got := len(r.out); got != preAuthFrames {
		t.Fatalf("device got %d frames from an unauthenticated connection, want %d", got, preAuthFrames)
	}
	n, took := waitClosed(t, c, 5*time.Second)
	if n != 0 || took > auth+time.Second {
		t.Fatalf("n=%d took=%v", n, took)
	}
	if got := len(r.out); got != preAuthFrames {
		t.Fatalf("device got %d frames, want %d", got, preAuthFrames)
	}
	// 大きなフレームはバイト数の上限で止まる
	c2 := dialRaw(t, port)
	var big []byte
	for i := 0; i < 8; i++ {
		big = append(big, frame(msg(4, 20000, byte(i)))...)
	}
	go func() { _, _ = c2.Write(big) }()
	waitFor(t, 2*time.Second, "pre-auth hold (bytes)", func() bool { return b.Counters().PreAuthHeld == 2 })
	time.Sleep(200 * time.Millisecond)
	if got := len(r.out) - preAuthFrames; got != (preAuthBytes+19999)/20000 {
		t.Fatalf("device got %d large frames", got)
	}
}

// 認証の前に上限まで送っても、device が答えれば（正しい相手）残りもすべて届く。
func TestPreAuthHoldReleasedByAuth(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	r := startReceiver(t, b, fn, replyAuth)
	c := dialRaw(t, port)
	const extra = 100
	data := frame(msg(1, 148, 0))
	for i := 0; i < extra; i++ {
		data = append(data, frame(msg(4, 64, byte(i)))...)
	}
	if _, err := c.Write(data); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1+extra; i++ {
		r.next(t, 3*time.Second)
	}
	if p := readFrame(t, c, 2*time.Second); len(p) != 92 {
		t.Fatalf("bad response %d bytes", len(p))
	}
}

// 接続ごとのフレームの数の上限：超えたぶんは待たせる（捨てない）。
func TestFrameRateLimit(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second, FrameRate: 200, FrameBurst: 10})
	r := startReceiver(t, b, fn, replyAuth)
	c := dialRaw(t, port)
	if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	r.next(t, 2*time.Second)
	readFrame(t, c, 2*time.Second)
	time.Sleep(100 * time.Millisecond) // バケットを満たす
	const n = 110
	var data []byte
	for i := 0; i < n; i++ {
		data = append(data, frame(msg(4, 32, byte(i)))...)
	}
	start := time.Now()
	if _, err := c.Write(data); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		r.next(t, 3*time.Second)
	}
	// バースト 10 件のあとは 200 件/秒：100 件で 0.5 秒
	if took := time.Since(start); took < 350*time.Millisecond {
		t.Fatalf("%d frames read in %v despite the rate limit", n, took)
	}
	if b.Counters().Throttled == 0 {
		t.Fatal("throttled counter not increased")
	}
}

func TestCookieReplyDoesNotAuthenticate(t *testing.T) {
	const auth = 300 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth})
	startReceiver(t, b, fn, func(p []byte) []byte { return msg(3, 64, 0xcc) })
	c := dialRaw(t, port)
	if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	n, _ := waitClosed(t, c, 5*time.Second)
	if n != 2+64 {
		t.Fatalf("want only the cookie reply (66 bytes), got %d", n)
	}
}

func TestAuthenticatedConnSurvivesAndIdles(t *testing.T) {
	const auth = 200 * time.Millisecond
	const idle = 1200 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth, IdleTimeout: idle})
	startReceiver(t, b, fn, replyAuth)
	c := dialRaw(t, port)
	if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	if p := readFrame(t, c, 2*time.Second); len(p) != 92 || p[0] != 2 {
		t.Fatalf("bad response %d bytes", len(p))
	}
	// AuthTimeout を過ぎても切られない（何か送り続けていれば IdleTimeout にも当たらない）
	for i := 0; i < 4; i++ {
		time.Sleep(auth)
		if _, err := c.Write(frame(msg(4, 32, 0))); err != nil {
			t.Fatal(err)
		}
	}
	stillOpen(t, c, 50*time.Millisecond)
	// 黙ると IdleTimeout で切られる
	_, took := waitClosed(t, c, 5*time.Second)
	if took < idle/2 {
		t.Fatalf("closed too early (%v)", took)
	}
	waitFor(t, 2*time.Second, "idle counter", func() bool { return b.Counters().IdleTimeouts == 1 })
}

func TestBadFrameLengthClosesConn(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	startReceiver(t, b, fn, nil)
	c := dialRaw(t, port)
	if _, err := c.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	n, took := waitClosed(t, c, 3*time.Second)
	if n != 0 || took > time.Second {
		t.Fatalf("n=%d took=%v", n, took)
	}
	waitFor(t, time.Second, "bad frame counter", func() bool { return b.Counters().BadFrames == 1 })
}

// 送信元ごとの数を超えたら、その送信元のいちばん古い未認証の接続を追い出して受け付ける（同じ送信元の未認証だけで
// 枠を埋めて、同じ NAT・入口の後ろの正しい相手を締め出せないように）。認証した接続しかなければ断る。
func TestMaxConnsPerIP(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConnsPerIP: 2, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, replyAuth)
	c1 := dialRaw(t, port)
	if _, err := c1.Write(frame(msg(1, 148, 1))); err != nil {
		t.Fatal(err)
	}
	readFrame(t, c1, 2*time.Second) // 答え＝認証した
	c2 := dialRaw(t, port)          // 未認証のまま
	waitFor(t, 2*time.Second, "2 inbound", func() bool { c := b.Counters(); return c.Inbound == 2 && c.Pending == 1 })
	c3 := dialRaw(t, port) // c2 を追い出して受け付ける
	if n, _ := waitClosed(t, c2, 3*time.Second); n != 0 {
		t.Fatalf("evicted conn got %d bytes", n)
	}
	stillOpen(t, c1, 100*time.Millisecond)
	if _, err := c3.Write(frame(msg(1, 148, 3))); err != nil {
		t.Fatal(err)
	}
	readFrame(t, c3, 2*time.Second)
	if c := b.Counters(); c.Evicted != 1 || c.Rejected != 0 || c.Inbound != 2 || c.Pending != 0 {
		t.Fatalf("counters %+v", c)
	}
	// 2 本とも認証したので、3 本目は断る
	if n, took := dialRejected(t, port, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("third conn: n=%d took=%v", n, took)
	}
	stillOpen(t, c1, 100*time.Millisecond)
	stillOpen(t, c3, 100*time.Millisecond)
	if c := b.Counters(); c.Rejected != 1 || c.Inbound != 2 {
		t.Fatalf("counters %+v", c)
	}
	// 1 本閉じれば、また受け付ける
	_ = c1.Close()
	waitFor(t, 2*time.Second, "slot freed", func() bool { return b.Counters().Inbound == 1 })
	c4 := dialRaw(t, port)
	stillOpen(t, c4, 200*time.Millisecond)
}

// 送信元ごとの新しい接続の回数を超えたら、受け付けた直後に（何も割り当てずに）閉じる。時間がたてばまた受け付ける。
// （開いては切られるのを繰り返す洪水で edge を重くさせない。e2e の 12a・12b）
func TestConnRateLimit(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second, MaxConnsPerIP: 64, ConnRate: 4, ConnBurst: 3})
	startReceiver(t, b, fn, nil)
	var open []net.Conn
	for i := 0; i < 3; i++ {
		open = append(open, dialRaw(t, port))
	}
	waitFor(t, 2*time.Second, "3 inbound", func() bool { return b.Counters().Inbound == 3 })
	if n, took := dialRejected(t, port, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("conn over the rate: n=%d took=%v", n, took)
	}
	for _, c := range open {
		stillOpen(t, c, 50*time.Millisecond)
	}
	if c := b.Counters(); c.RateLimited < 1 || c.Accepted != 3 || c.Inbound != 3 {
		t.Fatalf("counters %+v", c)
	}
	// 4 件/秒なので、少し待てばまた受け付ける
	time.Sleep(400 * time.Millisecond)
	again := dialRaw(t, port)
	stillOpen(t, again, 200*time.Millisecond)
	if c := b.Counters(); c.Accepted != 4 {
		t.Fatalf("counters after refill %+v", c)
	}

	// 負なら制限しない
	b2, fn2, port2 := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second, MaxConnsPerIP: 64, ConnRate: -1})
	startReceiver(t, b2, fn2, nil)
	for i := 0; i < 30; i++ {
		_ = dialRaw(t, port2)
	}
	waitFor(t, 3*time.Second, "30 inbound without a rate limit", func() bool { return b2.Counters().Inbound == 30 })
	if c := b2.Counters(); c.RateLimited != 0 {
		t.Fatalf("rate limited with ConnRate<0: %+v", c)
	}
}

// 覚える送信元の数には上限がある（満タンに戻ったものから忘れる）。
func TestConnRateEntriesBounded(t *testing.T) {
	s := &session{b: New(Options{}), connRate: map[netip.Addr]*rateLimiter{}}
	now := time.Now()
	for i := 0; i < maxConnRateEntries+500; i++ {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		if !s.allowConnLocked(ip, now) {
			t.Fatalf("first conn from %v refused", ip)
		}
		if len(s.connRate) > maxConnRateEntries {
			t.Fatalf("entries %d > %d", len(s.connRate), maxConnRateEntries)
		}
	}
}

// 全体の上限に達したら、未認証の接続のいちばん古いものを切って新しい接続を受け付ける。
// 認証した接続しかなければ断る。
func TestMaxConns(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConns: 2, MaxConnsPerIP: 8, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, replyAuth)
	c1 := dialRaw(t, port)
	waitFor(t, 2*time.Second, "1 inbound", func() bool { return b.Counters().Inbound == 1 })
	c2 := dialRaw(t, port)
	waitFor(t, 2*time.Second, "2 inbound", func() bool { return b.Counters().Inbound == 2 })
	c3 := dialRaw(t, port)
	if n, took := waitClosed(t, c1, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("oldest pending conn must be evicted: n=%d took=%v", n, took)
	}
	stillOpen(t, c3, 100*time.Millisecond)
	// c2・c3 を認証させると、全部が認証済みなので次は断る
	for _, c := range []net.Conn{c2, c3} {
		if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
			t.Fatal(err)
		}
		readFrame(t, c, 2*time.Second)
	}
	waitFor(t, 2*time.Second, "authenticated", func() bool { return b.Counters().Pending == 0 })
	if n, took := dialRejected(t, port, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("fourth conn: n=%d took=%v", n, took)
	}
	stillOpen(t, c2, 100*time.Millisecond)
	stillOpen(t, c3, 100*time.Millisecond)
	if c := b.Counters(); c.Evicted != 1 || c.Rejected != 1 || c.Inbound != 2 {
		t.Fatalf("counters %+v", c)
	}
}

// 未認証の接続の枠（MaxPendingConns）が埋まったら、新しい接続を断らずにいちばん古い未認証の接続を切る
// （多くの送信元から未認証の接続を開き続けて、正しい相手の TCP を締め出せないように）。認証した接続は残る。
func TestPendingConnsEvictOldest(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConns: 16, MaxPendingConns: 3, MaxConnsPerIP: 16, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, replyAuth)
	// 正しい相手：認証する
	good := dialRaw(t, port)
	if _, err := good.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	readFrame(t, good, 2*time.Second)
	// 攻撃：未認証の接続を枠より多く開く
	var silent []net.Conn
	for i := 0; i < 8; i++ {
		silent = append(silent, dialRaw(t, port))
		want := min(i+1, 3)
		waitFor(t, 2*time.Second, "pending", func() bool { return b.Counters().Pending == want })
	}
	for i, c := range silent[:5] {
		if n, took := waitClosed(t, c, 3*time.Second); n != 0 || took > time.Second {
			t.Fatalf("silent %d must be evicted: n=%d took=%v", i, n, took)
		}
	}
	for _, c := range silent[5:] {
		stillOpen(t, c, 50*time.Millisecond)
	}
	stillOpen(t, good, 50*time.Millisecond)
	// 枠が埋まっていても、新しい正しい相手はつながって認証できる
	late := dialRaw(t, port)
	if _, err := late.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	if p := readFrame(t, late, 2*time.Second); len(p) != 92 {
		t.Fatalf("late peer response %d bytes", len(p))
	}
	if c := b.Counters(); c.Evicted != 6 || c.Rejected != 0 || c.Inbound != 4 || c.Pending != 2 {
		t.Fatalf("counters %+v", c)
	}
}

// 未認証の枠が埋まったときは、ハンドシェイクの始まり（種類 1）をまだ送っていない接続から先に追い出す
// （device が負荷の高いときに cookie で答えて未認証のままの正しい相手を、黙っている接続より後に回す）。
// 黙っている接続が無くなれば、種類 1 を送った接続でもいちばん古いものを追い出す。
func TestPendingEvictsSilentFirst(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConns: 16, MaxPendingConns: 3, MaxConnsPerIP: 16, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil) // device は答えない（未認証のまま）
	hello := dialRaw(t, port)
	if _, err := hello.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "pending", func() bool { return b.Counters().Pending == 1 })
	time.Sleep(100 * time.Millisecond) // 種類 1 を読み終えるまで
	var silent []net.Conn
	for i := 0; i < 4; i++ {
		silent = append(silent, dialRaw(t, port))
		want := min(i+2, 3)
		waitFor(t, 2*time.Second, "pending", func() bool { return b.Counters().Pending == want })
	}
	// 黙っている 4 本のうち古い 2 本が追い出され、種類 1 を送った hello は残る
	for i, c := range silent[:2] {
		if n, took := waitClosed(t, c, 3*time.Second); n != 0 || took > time.Second {
			t.Fatalf("silent %d must be evicted: n=%d took=%v", i, n, took)
		}
	}
	stillOpen(t, hello, 50*time.Millisecond)
	for _, c := range silent[2:] {
		stillOpen(t, c, 50*time.Millisecond)
	}
	// 残りの黙っている接続も種類 1 を送れば、いちばん古い hello から追い出される
	for _, c := range silent[2:] {
		if _, err := c.Write(frame(msg(1, 148, 1))); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	last := dialRaw(t, port)
	if n, took := waitClosed(t, hello, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("hello must be evicted when no silent conn is left: n=%d took=%v", n, took)
	}
	for _, c := range silent[2:] {
		stillOpen(t, c, 50*time.Millisecond)
	}
	stillOpen(t, last, 50*time.Millisecond)
	if c := b.Counters(); c.Evicted != 3 || c.Pending != 3 {
		t.Fatalf("counters %+v", c)
	}
}

// 認証したあとでも、device が SendIdleTimeout のあいだ送らなければ切る（相手が送り続けても延びない）。
// device が送り続けている接続は残る。
func TestSendIdleClosesAuthenticatedConn(t *testing.T) {
	const sendIdle = 500 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, SendIdleTimeout: sendIdle})
	startReceiver(t, b, fn, replyAuth) // 種類 1 にだけ答える
	quiet := dialRaw(t, port)          // 認証のあとは種類 4 だけ送る（device は答えない）
	live := dialRaw(t, port)           // 種類 1 を送り続ける（device が答え続ける）
	for _, c := range []net.Conn{quiet, live} {
		if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
			t.Fatal(err)
		}
		readFrame(t, c, 2*time.Second)
	}
	go func() { _, _ = io.Copy(io.Discard, live) }()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			_, _ = quiet.Write(frame(msg(4, 32, byte(i))))
			if i%2 == 0 {
				_, _ = live.Write(frame(msg(1, 148, byte(i))))
			}
		}
	}()
	start := time.Now()
	_, took := waitClosed(t, quiet, 5*time.Second)
	if took > sendIdle+time.Second || time.Since(start) < sendIdle/2 {
		t.Fatalf("quiet conn closed after %v (send idle %v)", took, sendIdle)
	}
	time.Sleep(sendIdle)
	if c := b.Counters(); c.SendIdle != 1 || c.Inbound != 1 {
		t.Fatalf("counters %+v", c)
	}
}

// Disconnect はその接続先の接続（受け付けたもの・つなぎに行ったもの）をすぐ切る。
func TestDisconnect(t *testing.T) {
	srv, sfn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	sr := startReceiver(t, srv, sfn, replyAuth)
	cli, cfn, _ := openBind(t, Options{AllowLoopback: true})
	startReceiver(t, cli, cfn, nil)
	ep, _ := ParseEndpoint("tcp://127.0.0.1:" + strconv.Itoa(port))
	if err := cli.Send([][]byte{msg(1, 148, 0)}, ep); err != nil {
		t.Fatal(err)
	}
	in := sr.next(t, 3*time.Second).ep
	if srv.Disconnect("tcp://127.0.0.1:1") != 0 || srv.Disconnect("udp://"+in.DstToString()[len(Scheme):]) != 0 {
		t.Fatal("unrelated endpoint must not be closed")
	}
	if n := srv.Disconnect(in.DstToString()); n != 1 {
		t.Fatalf("disconnect inbound: %d", n)
	}
	if srv.HasInbound(in.DstToString()) {
		t.Fatal("inbound must be closed")
	}
	waitFor(t, 2*time.Second, "client notices", func() bool { return cli.Counters().Outbound == 0 })
	if err := srv.Send([][]byte{msg(4, 32, 0)}, in); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("send to disconnected endpoint: %v", err)
	}
	// つなぎに行った接続も切れる
	if err := cli.Send([][]byte{msg(1, 148, 0)}, ep); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "outbound", func() bool { return cli.Counters().Outbound == 1 })
	if n := cli.Disconnect(ep.DstToString()); n != 1 {
		t.Fatalf("disconnect outbound: %d", n)
	}
	if c := cli.Counters(); c.Outbound != 0 || c.Disconnected != 1 {
		t.Fatalf("client counters %+v", c)
	}
	if c := srv.Counters(); c.Disconnected != 1 {
		t.Fatalf("server counters %+v", c)
	}
}

// ---- つなぎに行く側 ----

func TestOutboundDialReuseAndReverse(t *testing.T) {
	srv, sfn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	sr := startReceiver(t, srv, sfn, replyAuth)
	cli, cfn, cport := openBind(t, Options{AllowLoopback: true}) // 待ち受けない
	if cport != 0 || cli.Port() != 0 {
		t.Fatal("client must not listen")
	}
	cr := startReceiver(t, cli, cfn, nil)

	ep, err := ParseEndpoint("tcp://127.0.0.1:" + strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	p := msg(1, 148, 0x44)
	for i := 0; i < 2; i++ {
		if err := cli.Send([][]byte{p}, ep); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	a, b := sr.next(t, 3*time.Second), sr.next(t, 3*time.Second)
	if a.ep != b.ep || !a.ep.Inbound() {
		t.Fatal("both packets must arrive on the same inbound connection")
	}
	if c := srv.Counters(); c.Inbound != 1 {
		t.Fatalf("server counters %+v", c)
	}
	if c := cli.Counters(); c.Outbound != 1 {
		t.Fatalf("client counters %+v", c)
	}
	// 待ち受け側の応答は、つないだ側にその宛先の Endpoint として届く
	got := cr.next(t, 3*time.Second)
	if got.ep.Inbound() || got.ep.DstToString() != ep.DstToString() || len(got.data) != 92 {
		t.Fatalf("reverse packet: %q inbound=%v len=%d", got.ep.DstToString(), got.ep.Inbound(), len(got.data))
	}
	// 届いた Endpoint へ送っても同じ接続を使う
	if err := cli.Send([][]byte{msg(4, 64, 0)}, got.ep); err != nil {
		t.Fatal(err)
	}
	if q := sr.next(t, 3*time.Second); q.ep != a.ep {
		t.Fatal("send to received endpoint must reuse the connection")
	}

	// 待ち受け側が閉じて開け直したら、つなぎ直す
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-sr.errc; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("server receive after close: %v", err)
	}
	fns, _, err := srv.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	sr = startReceiver(t, srv, fns[0], replyAuth)
	waitFor(t, 3*time.Second, "client notices close", func() bool { return cli.Counters().Outbound == 0 })
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = cli.Send([][]byte{p}, ep)
		select {
		case <-sr.out:
			return
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("client did not reconnect")
		}
	}
}

func TestDialFailureBackoff(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close() // 誰も待ち受けていないポート
	cli, _, _ := openBind(t, Options{DialTimeout: time.Second, AllowLoopback: true})
	ep, _ := ParseEndpoint("tcp://127.0.0.1:" + strconv.Itoa(port))
	if err := cli.Send([][]byte{msg(1, 148, 0)}, ep); err != nil {
		t.Fatalf("first send must not block or fail: %v", err)
	}
	waitFor(t, 3*time.Second, "dial failure", func() bool { return cli.Counters().DialFailures == 1 })
	if err := cli.Send([][]byte{msg(1, 148, 0)}, ep); !errors.Is(err, errDialBackoff) {
		t.Fatalf("want backoff error, got %v", err)
	}
}

// ---- 閉じる・開け直す ----

func TestCloseAndReopen(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 5 * time.Second})
	if _, _, err := b.Open(0); !errors.Is(err, conn.ErrBindAlreadyOpen) {
		t.Fatalf("double open: %v", err)
	}
	r := startReceiver(t, b, fn, replyAuth)
	c := dialRaw(t, port)
	if _, err := c.Write(frame(msg(1, 148, 0))); err != nil {
		t.Fatal(err)
	}
	stale := r.next(t, 3*time.Second).ep
	readFrame(t, c, 2*time.Second)

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	select {
	case err := <-r.errc:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("receive: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("receive func did not return after close")
	}
	if _, err := fn(make([][]byte, 1), make([]int, 1), make([]conn.Endpoint, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("receive after close: %v", err)
	}
	if n, _ := waitClosed(t, c, 2*time.Second); n != 0 {
		t.Fatal("unexpected bytes")
	}
	if _, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second); err == nil {
		t.Fatal("listener must be closed")
	}
	if err := b.Send([][]byte{msg(4, 32, 0)}, stale); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("send while closed: %v", err)
	}

	fns, port2, err := b.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if int(port2) != port {
		t.Fatalf("reopen must reuse port %d, got %d", port, port2)
	}
	startReceiver(t, b, fns[0], nil)
	if err := b.Send([][]byte{msg(4, 32, 0)}, stale); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("send to endpoint of old session: %v", err)
	}
	dialRaw(t, port)
}

func TestSendValidation(t *testing.T) {
	b, _, _ := openBind(t, Options{})
	ep, _ := ParseEndpoint("tcp://127.0.0.1:9")
	if err := b.Send([][]byte{{}}, ep); !errors.Is(err, errBadFrame) {
		t.Fatalf("empty: %v", err)
	}
	if err := b.Send([][]byte{make([]byte, MaxPacketSize+1)}, ep); !errors.Is(err, errBadFrame) {
		t.Fatalf("too large: %v", err)
	}
	if err := b.Send([][]byte{{1}}, nil); !errors.Is(err, conn.ErrWrongEndpointType) {
		t.Fatalf("nil endpoint: %v", err)
	}
	if err := b.Send(nil, ep); err != nil {
		t.Fatalf("no packets: %v", err)
	}
}

func TestSendQueueBounded(t *testing.T) {
	s := &session{b: New(Options{}), inbound: map[*tcpConn]struct{}{}, perIP: map[netip.Addr]int{}, outbound: map[string]*tcpConn{}}
	c := newConn(s, false, "x:1")
	f := make([]byte, 4000)
	n := 0
	for c.enqueue(f) {
		n++
		if n > 10000 {
			t.Fatal("queue is not bounded")
		}
	}
	if c.queued.Load() > maxSendQueueBytes || n > sendQueueLen {
		t.Fatalf("queued %d bytes in %d frames", c.queued.Load(), n)
	}
	small := 0
	c2 := newConn(s, false, "y:1")
	for c2.enqueue([]byte{1, 2, 3}) {
		small++
	}
	if small != sendQueueLen {
		t.Fatalf("count bound: %d", small)
	}
}

func TestNoGoroutineLeakOnClose(t *testing.T) {
	// 相手役の待ち受け（受け付けて黙って持つ）
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := peer.Accept()
			if err != nil {
				close(held)
				return
			}
			held <- c
		}
	}()
	defer func() {
		_ = peer.Close()
		for c := range held {
			_ = c.Close()
		}
	}()

	before := runtime.NumGoroutine()
	b := New(Options{ListenPort: -1, AuthTimeout: 10 * time.Second, AllowLoopback: true})
	fns, port, err := b.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	r := startReceiver(t, b, fns[0], replyAuth)
	for i := 0; i < 3; i++ {
		c := dialRaw(t, int(port))
		if i == 0 {
			_, _ = c.Write(frame(msg(1, 148, 0)))
		}
	}
	ep, _ := ParseEndpoint("tcp://" + peer.Addr().String())
	_ = b.Send([][]byte{msg(1, 148, 0)}, ep)
	waitFor(t, 3*time.Second, "connections", func() bool {
		c := b.Counters()
		return c.Inbound == 3 && c.Outbound == 1
	})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	<-r.errc
	waitFor(t, 5*time.Second, "goroutines to exit", func() bool { return runtime.NumGoroutine() <= before })
}

func TestLimitKey(t *testing.T) {
	cases := map[string]string{
		"1.2.3.4":              "1.2.3.4",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::",
		"2001:db8:1:3::1":      "2001:db8:1:3::",
	}
	for in, want := range cases {
		if got := limitKey(netip.MustParseAddr(in)).String(); got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}

// ---- 宛先の決まり ----

func TestCheckDestination(t *testing.T) {
	cases := []struct {
		ip            string
		strict, loose bool // 許すか（AllowLoopback なし / あり）
	}{
		{"127.0.0.1", false, true},
		{"127.255.0.9", false, true},
		{"::1", false, true},
		{"::ffff:127.0.0.1", false, true},
		{"0.0.0.0", false, false},
		{"0.1.2.3", false, false},
		{"::", false, false},
		{"169.254.169.254", false, false},
		{"::ffff:169.254.169.254", false, false},
		{"fe80::1", false, false},
		{"224.0.0.1", false, false},
		{"239.1.2.3", false, false},
		{"255.255.255.255", false, false},
		{"ff02::1", false, false},
		{"ff05::2", false, false},
		{"10.0.0.1", true, true},
		{"172.16.2.109", true, true},
		{"192.168.1.10", true, true},
		{"100.124.167.100", true, true},
		{"fd61:7572:6f72::1", true, true},
		{"203.0.113.5", true, true},
		{"2001:db8::1", true, true},
	}
	for _, c := range cases {
		ip := netip.MustParseAddr(c.ip)
		if got := CheckDestination(ip, false) == nil; got != c.strict {
			t.Errorf("%s strict: allowed=%v want %v", c.ip, got, c.strict)
		}
		if got := CheckDestination(ip, true) == nil; got != c.loose {
			t.Errorf("%s allow-loopback: allowed=%v want %v", c.ip, got, c.loose)
		}
	}
	if CheckDestination(netip.Addr{}, true) == nil {
		t.Error("invalid address must be refused")
	}
}

// 既定では、名前を解決したあとのアドレスがループバックならつながない（localhost も IP も）。
func TestDialRefusesForbiddenDestination(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	cli, _, _ := openBind(t, Options{DialTimeout: time.Second})
	for i, target := range []string{"tcp://127.0.0.1:" + port, "tcp://localhost:" + port} {
		ep, err := ParseEndpoint(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := cli.Send([][]byte{msg(1, 148, 0)}, ep); err != nil {
			t.Fatalf("%s: first send must not fail: %v", target, err)
		}
		want := uint64(i + 1)
		waitFor(t, 3*time.Second, "refused dial", func() bool { return cli.Counters().DialRefused == want })
	}
	if c := cli.Counters(); c.DialFailures != 2 || c.Outbound != 0 {
		t.Fatalf("counters %+v", c)
	}
	select {
	case <-accepted:
		t.Fatal("a refused destination must not be connected to")
	case <-time.After(300 * time.Millisecond):
	}

	// AllowLoopback（試験だけ）ならつながる
	loose, _, _ := openBind(t, Options{DialTimeout: time.Second, AllowLoopback: true})
	ep, _ := ParseEndpoint("tcp://127.0.0.1:" + port)
	if err := loose.Send([][]byte{msg(1, 148, 0)}, ep); err != nil {
		t.Fatal(err)
	}
	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("AllowLoopback must allow 127.0.0.1")
	}
	if c := loose.Counters(); c.DialRefused != 0 {
		t.Fatalf("loose counters %+v", c)
	}
}
