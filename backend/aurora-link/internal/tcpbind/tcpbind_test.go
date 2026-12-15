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

func TestUnauthenticatedGarbageConnClosed(t *testing.T) {
	const auth = 400 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: auth})
	r := startReceiver(t, b, fn, nil) // device は形の誤ったパケットに何も返さない
	c := dialRaw(t, port)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			p := msg(byte(1+i%4), 148, byte(i))
			if i%7 == 0 {
				p = bytes.Repeat([]byte{0xff}, MaxPacketSize)
			}
			if _, err := c.Write(frame(p)); err != nil {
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
		t.Fatal("garbage frames should still reach the device (which drops them)")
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

func TestMaxConnsPerIP(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConnsPerIP: 2, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	c1 := dialRaw(t, port)
	c2 := dialRaw(t, port)
	waitFor(t, 2*time.Second, "2 inbound", func() bool { return b.Counters().Inbound == 2 })
	c3 := dialRaw(t, port)
	if n, took := waitClosed(t, c3, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("third conn: n=%d took=%v", n, took)
	}
	stillOpen(t, c1, 100*time.Millisecond)
	stillOpen(t, c2, 100*time.Millisecond)
	if c := b.Counters(); c.Rejected != 1 || c.Inbound != 2 {
		t.Fatalf("counters %+v", c)
	}
	// 1 本閉じれば、また受け付ける
	_ = c1.Close()
	waitFor(t, 2*time.Second, "slot freed", func() bool { return b.Counters().Inbound == 1 })
	c4 := dialRaw(t, port)
	stillOpen(t, c4, 200*time.Millisecond)
}

func TestMaxConns(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, MaxConns: 2, MaxConnsPerIP: 8, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	dialRaw(t, port)
	dialRaw(t, port)
	waitFor(t, 2*time.Second, "2 inbound", func() bool { return b.Counters().Inbound == 2 })
	c3 := dialRaw(t, port)
	if n, took := waitClosed(t, c3, 3*time.Second); n != 0 || took > time.Second {
		t.Fatalf("third conn: n=%d took=%v", n, took)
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
