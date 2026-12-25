package tcpbind

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aurora-link/internal/invite"
)

func TestSplitWSEndpoint(t *testing.T) {
	ok := map[string]string{
		"wss://id.example.ts.net/aurora-link/v1/tunnel": "wss://id.example.ts.net:443/aurora-link/v1/tunnel",
		"wss://ID.Example.TS.net:8443/a":                "wss://id.example.ts.net:8443/a",
		"wss://203.0.113.5/x/y_z~1.2-3":                 "wss://203.0.113.5:443/x/y_z~1.2-3",
		"wss://[2001:db8::1]/t":                         "wss://[2001:db8::1]:443/t",
		"wss://[2001:db8::1]:9443/t":                    "wss://[2001:db8::1]:9443/t",
		"wss://localhost:7444/aurora-link/v1/tunnel":    "wss://localhost:7444/aurora-link/v1/tunnel",
	}
	for in, want := range ok {
		ep, err := ParseEndpoint(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if ep.DstToString() != want {
			t.Errorf("%q: got %q want %q", in, ep.DstToString(), want)
		}
		if !IsEndpoint(ep.DstToString()) {
			t.Errorf("%q: not an endpoint", in)
		}
	}
	bad := []string{
		"wss://host", "wss://host/", "wss:///path", "wss://host/a/", "wss://host/a//b", "wss://host/../x",
		"wss://host/./x", "wss://host/a?b=1", "wss://host/a#f", "wss://u@host/a", "wss://host:0/a",
		"wss://host:99999/a", "wss://2001:db8::1/a", "wss://host/%2e%2e", "wss://host/a b", "wss://ho st/a",
		"wss://host/" + strings.Repeat("a", MaxWSPathLen), "ws://host/a", "https://host/a",
	}
	for _, in := range bad {
		if _, err := ParseEndpoint(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

// testTLS は 127.0.0.1 と localhost の自己署名の証明書（CA を兼ねる）を作る。
func testTLS(t *testing.T) (server *tls.Config, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "aurora test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, pool
}

// tlsFront は https の入口の代わり：TLS を解き、平文の HTTP をそのまま backend へ流す（X-Real-IP は付けない）。
func tlsFront(t *testing.T, cfg *tls.Config, backend string) int {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b, err := net.Dial("tcp", backend)
				if err != nil {
					return
				}
				defer b.Close()
				go func() { _, _ = io.Copy(b, c); _ = b.Close() }()
				_, _ = io.Copy(c, b)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestWSRoundTrip(t *testing.T) {
	stls, ctls := testTLS(t)
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", AuthTimeout: 5 * time.Second})
	sr := startReceiver(t, srv, sfn, replyAuth)
	front := tlsFront(t, stls, srv.WSAddr())
	cli, cfn, _ := openBind(t, Options{AllowLoopback: true, WSRootCAs: ctls})
	cr := startReceiver(t, cli, cfn, nil)

	ep, err := ParseEndpoint("wss://localhost:" + strconv.Itoa(front) + DefaultWSPath)
	if err != nil {
		t.Fatal(err)
	}
	p := msg(1, 148, 0x44)
	if err := cli.Send([][]byte{p}, ep); err != nil {
		t.Fatal(err)
	}
	got := sr.next(t, 5*time.Second)
	if !got.ep.Inbound() || len(got.data) != 148 || got.data[5] != 0x44 {
		t.Fatalf("server got %d bytes inbound=%v", len(got.data), got.ep.Inbound())
	}
	if !strings.HasPrefix(got.ep.DstToString(), "tcp://127.0.0.1:") {
		t.Fatalf("inbound endpoint %q", got.ep.DstToString())
	}
	// 応答（device が送った＝認証）はつないだ側に、その wss の宛先の Endpoint として届く
	back := cr.next(t, 5*time.Second)
	if back.ep.Inbound() || back.ep.DstToString() != ep.DstToString() || len(back.data) != 92 {
		t.Fatalf("reverse: %q inbound=%v len=%d", back.ep.DstToString(), back.ep.Inbound(), len(back.data))
	}
	// 大きいパケット（2 バイトの長さで 126 を超える WebSocket の長さ）と、まとめて送るもの
	big := msg(4, 1400, 0x55)
	if err := cli.Send([][]byte{big, msg(4, 32, 0), big}, ep); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1400, 32, 1400} {
		if q := sr.next(t, 5*time.Second); len(q.data) != want || q.ep != got.ep {
			t.Fatalf("want %d bytes on same conn, got %d", want, len(q.data))
		}
	}
	if c := srv.Counters(); c.WSAccepted != 1 || c.Inbound != 1 {
		t.Fatalf("server counters %+v", c)
	}
	// Disconnect（相手を外した）で、つなぎに行った wss の接続も切れる
	if n := cli.Disconnect(ep.DstToString()); n != 1 {
		t.Fatalf("disconnect: %d", n)
	}
	waitFor(t, 3*time.Second, "server notices close", func() bool { return srv.Counters().Inbound == 0 })
}

func TestWSTLSMustVerify(t *testing.T) {
	stls, _ := testTLS(t)
	srv, _, _ := openBind(t, Options{WSListen: "127.0.0.1:0"})
	front := tlsFront(t, stls, srv.WSAddr())
	// CA を知らない（システムの CA だけ）つなぎに行く側はつながらない
	cli, _, _ := openBind(t, Options{AllowLoopback: true})
	ep, _ := ParseEndpoint("wss://localhost:" + strconv.Itoa(front) + DefaultWSPath)
	_ = cli.Send([][]byte{msg(1, 148, 1)}, ep)
	waitFor(t, 5*time.Second, "dial failure", func() bool { return cli.Counters().DialFailures >= 1 })
	if c := srv.Counters(); c.WSAccepted != 0 {
		t.Fatalf("server accepted %+v", c)
	}
}

func TestWSDialRefusesForbiddenDestination(t *testing.T) {
	cli, _, _ := openBind(t, Options{}) // ループバックを許さない
	ep, _ := ParseEndpoint("wss://localhost:1" + DefaultWSPath)
	_ = cli.Send([][]byte{msg(1, 148, 1)}, ep)
	waitFor(t, 5*time.Second, "refused", func() bool { return cli.Counters().DialRefused >= 1 })
}

// wsHandshake は平文で WebSocket の依頼を送り、答えの状態と、つながったなら読み書きできる接続を返す。
func wsHandshake(t *testing.T, addr string, mutate func(h http.Header), path string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	h := http.Header{}
	h.Set("Upgrade", "websocket")
	h.Set("Connection", "keep-alive, Upgrade")
	h.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	h.Set("Sec-WebSocket-Version", "13")
	h.Set("Sec-WebSocket-Protocol", "chat, "+WSSubprotocol)
	if mutate != nil {
		mutate(h)
	}
	var sb strings.Builder
	sb.WriteString("GET " + path + " HTTP/1.1\r\nHost: x\r\n")
	_ = h.Write(&sb)
	sb.WriteString("\r\n")
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, sb.String()); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if resp.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || resp.Header.Get("Sec-WebSocket-Protocol") != WSSubprotocol {
			t.Fatalf("bad 101 headers %v", resp.Header)
		}
	}
	return resp.StatusCode, c, br
}

func TestWSServerRefusesBadRequests(t *testing.T) {
	srv, _, _ := openBind(t, Options{WSListen: "127.0.0.1:0"})
	addr := srv.WSAddr()
	cases := []struct {
		name   string
		path   string
		mutate func(h http.Header)
		want   int
	}{
		{"wrong path", "/other", nil, 404},
		{"query", DefaultWSPath + "?a=1", nil, 404},
		{"no upgrade", DefaultWSPath, func(h http.Header) { h.Del("Upgrade") }, 400},
		{"bad version", DefaultWSPath, func(h http.Header) { h.Set("Sec-WebSocket-Version", "8") }, 400},
		{"bad key", DefaultWSPath, func(h http.Header) { h.Set("Sec-WebSocket-Key", "abc") }, 400},
		{"no subprotocol", DefaultWSPath, func(h http.Header) { h.Set("Sec-WebSocket-Protocol", "chat") }, 400},
	}
	for _, tc := range cases {
		if got, _, _ := wsHandshake(t, addr, tc.mutate, tc.path); got != tc.want {
			t.Errorf("%s: status %d want %d", tc.name, got, tc.want)
		}
	}
	if c := srv.Counters(); c.WSAccepted != 0 || c.WSRefused != 4 {
		t.Fatalf("counters %+v", c)
	}
}

// 受け付けたあとは TCP の道と同じ守り：WireGuard の形でないフレーム・マスクのないフレームで切る
func TestWSServerFrameChecks(t *testing.T) {
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", AuthTimeout: 5 * time.Second})
	startReceiver(t, srv, sfn, nil)
	addr := srv.WSAddr()

	// マスクのないフレーム（つなぎに行く側はマスクしなければならない）
	st, c, br := wsHandshake(t, addr, nil, DefaultWSPath)
	if st != 101 {
		t.Fatalf("status %d", st)
	}
	server := &wsConn{Conn: c, br: br, client: false} // client=false＝マスクせずに送る
	_, _ = server.Write(frame(msg(1, 148, 1)))
	if _, err := io.ReadAll(c); err != nil && !isClosedErr(err) {
		t.Fatalf("read: %v", err)
	}
	waitFor(t, 3*time.Second, "conn dropped", func() bool { return srv.Counters().Inbound == 0 })

	// 正しくマスクしても、中身が WireGuard の形でなければ切る
	st, c, br = wsHandshake(t, addr, nil, DefaultWSPath)
	if st != 101 {
		t.Fatalf("status %d", st)
	}
	cl := &wsConn{Conn: c, br: br, client: true}
	_, _ = cl.Write(frame([]byte("GET / HTTP/1.1")))
	_, _ = io.ReadAll(c)
	waitFor(t, 3*time.Second, "bad frame counted", func() bool { return srv.Counters().BadFrames >= 1 })
}

func isClosedErr(err error) bool {
	return err == io.EOF || strings.Contains(err.Error(), "reset") || strings.Contains(err.Error(), "closed")
}

// 入口（nginx）を信じるときは X-Real-IP が送信元になり、送信元ごとの上限もその IP で数える。
func TestWSTrustedProxyRealIP(t *testing.T) {
	trust := func(ip netip.Addr) bool { return ip == netip.MustParseAddr("127.0.0.1") }
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", MaxConnsPerIP: 1, WSTrustProxy: trust})
	sr := startReceiver(t, srv, sfn, nil)
	addr := srv.WSAddr()
	send := func(realIP string) {
		st, c, br := wsHandshake(t, addr, func(h http.Header) { h.Set("X-Real-IP", realIP) }, DefaultWSPath)
		if st != 101 {
			t.Fatalf("status %d", st)
		}
		_, _ = (&wsConn{Conn: c, br: br, client: true}).Write(frame(msg(1, 148, 7)))
	}
	send("198.51.100.7")
	got := sr.next(t, 3*time.Second)
	if !strings.HasPrefix(got.ep.DstToString(), "tcp://198.51.100.7:") {
		t.Fatalf("endpoint %q", got.ep.DstToString())
	}
	send("198.51.100.8") // 別の送信元なので MaxConnsPerIP=1 に当たらない
	got = sr.next(t, 3*time.Second)
	if !strings.HasPrefix(got.ep.DstToString(), "tcp://198.51.100.8:") {
		t.Fatalf("endpoint %q", got.ep.DstToString())
	}
	if c := srv.Counters(); c.Inbound != 2 || c.Rejected != 0 {
		t.Fatalf("counters %+v", c)
	}
}

// 信じない相手の X-Real-IP は使わない
func TestWSUntrustedRealIPIgnored(t *testing.T) {
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0"})
	sr := startReceiver(t, srv, sfn, nil)
	st, c, br := wsHandshake(t, srv.WSAddr(), func(h http.Header) { h.Set("X-Real-IP", "198.51.100.7") }, DefaultWSPath)
	if st != 101 {
		t.Fatalf("status %d", st)
	}
	_, _ = (&wsConn{Conn: c, br: br, client: true}).Write(frame(msg(1, 148, 7)))
	got := sr.next(t, 3*time.Second)
	if !strings.HasPrefix(got.ep.DstToString(), "tcp://127.0.0.1:") {
		t.Fatalf("endpoint %q", got.ep.DstToString())
	}
}

// 閉じたら WebSocket の待ち受けも閉じ、開け直せる
func TestWSCloseAndReopen(t *testing.T) {
	b := New(Options{WSListen: "127.0.0.1:0"})
	if _, _, err := b.Open(0); err != nil {
		t.Fatal(err)
	}
	addr := b.WSAddr()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if b.WSAddr() != "" {
		t.Fatal("ws addr after close")
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("ws listener still open after close")
	}
	if _, _, err := b.Open(0); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.WSAddr() == "" {
		t.Fatal("no ws addr after reopen")
	}
}

// Origin の付いた依頼（ブラウザー）は 101 の前に 403 で断る
func TestWSRefusesOrigin(t *testing.T) {
	srv, _, _ := openBind(t, Options{WSListen: "127.0.0.1:0"})
	if st, _, _ := wsHandshake(t, srv.WSAddr(), func(h http.Header) { h.Set("Origin", "https://evil.example") }, DefaultWSPath); st != 403 {
		t.Fatalf("status %d", st)
	}
	if c := srv.Counters(); c.WSAccepted != 0 || c.WSRefused != 1 || c.Inbound != 0 {
		t.Fatalf("counters %+v", c)
	}
}

// wsClient は試験の相手（つなぎに行く側として、マスクして送る。受ける側の決まりは数えない）。
func wsClient(t *testing.T, addr string, realIP string) (*wsConn, net.Conn) {
	t.Helper()
	var mutate func(h http.Header)
	if realIP != "" {
		mutate = func(h http.Header) { h.Set("X-Real-IP", realIP) }
	}
	st, c, br := wsHandshake(t, addr, mutate, DefaultWSPath)
	if st != 101 {
		t.Fatalf("status %d", st)
	}
	_ = c.SetDeadline(time.Time{})
	return &wsConn{Conn: c, br: br, client: true}, c
}

// 相手を確かめる前の ping・pong・長さ 0 のデータのフレームは切る（pong を返さない）
func TestWSPreAuthControlFramesClose(t *testing.T) {
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", AuthTimeout: 5 * time.Second})
	startReceiver(t, srv, sfn, nil)
	for i, send := range []func(w *wsConn) error{
		func(w *wsConn) error { return w.writeFrame(0x9, []byte("hi")) },
		func(w *wsConn) error { return w.writeFrame(0xA, nil) },
		func(w *wsConn) error { return w.writeFrame(0x2, nil) },
	} {
		w, c := wsClient(t, srv.WSAddr(), "")
		if err := send(w); err != nil {
			t.Fatal(err)
		}
		if n, _ := waitClosed(t, c, 3*time.Second); n != 0 {
			t.Fatalf("case %d: got %d bytes (pong?) before close", i, n)
		}
		want := uint64(i + 1)
		waitFor(t, 2*time.Second, "bad frame counted", func() bool { return srv.Counters().WSBadFrames == want })
	}
	waitFor(t, 2*time.Second, "all closed", func() bool { return srv.Counters().Inbound == 0 })
}

// 確かめる前のデータのフレームの数にも上限がある（小さく分けたフレームで読む側を回させない）
func TestWSPreAuthDataFrameLimit(t *testing.T) {
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", AuthTimeout: 5 * time.Second})
	startReceiver(t, srv, sfn, nil)
	w, c := wsClient(t, srv.WSAddr(), "")
	// 1 つのメッセージ（2 バイトの長さ＋148 バイト）を 1 バイトずつのフレームで送る
	p := frame(msg(1, 148, 9))
	go func() {
		for _, b := range p {
			if w.writeFrame(0x2, []byte{b}) != nil {
				return
			}
		}
	}()
	waitClosed(t, c, 3*time.Second)
	waitFor(t, 2*time.Second, "bad frame counted", func() bool { return srv.Counters().WSBadFrames == 1 })
}

// 確かめたあとは ping に pong を返すが、数の上限を超えたら切る
func TestWSPostAuthControlLimit(t *testing.T) {
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", AuthTimeout: 5 * time.Second})
	startReceiver(t, srv, sfn, replyAuth)
	w, c := wsClient(t, srv.WSAddr(), "")
	if _, err := w.Write(frame(msg(1, 148, 1))); err != nil {
		t.Fatal(err)
	}
	r := &wsConn{Conn: c, br: w.br, client: true}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil { // 答え（認証した）
		t.Fatal(err)
	}
	body := make([]byte, int(hdr[0])<<8|int(hdr[1]))
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatal(err)
	}
	// 1 回の ping には pong（フレームの頭を直に読む）
	if err := w.writeFrame(0x9, []byte("x")); err != nil {
		t.Fatal(err)
	}
	var ph [3]byte
	if _, err := io.ReadFull(w.br, ph[:]); err != nil || ph[0] != 0x8A || ph[1] != 1 || ph[2] != 'x' {
		t.Fatalf("pong %x %v", ph, err)
	}
	// 嵐は切る
	go func() {
		for i := 0; i < 200; i++ {
			if w.writeFrame(0x9, nil) != nil {
				return
			}
		}
	}()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.Copy(io.Discard, w.br)
	waitFor(t, 2*time.Second, "bad frame counted", func() bool { return srv.Counters().WSBadFrames == 1 })
	waitFor(t, 2*time.Second, "closed", func() bool { return srv.Counters().Inbound == 0 })
}

// writeLoop が前に置いた書き込みの期限が過ぎたあとでも、pong の書き込みは誤りにならない
func TestWSPongAfterWriteDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	sc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	var ok atomic.Bool
	ok.Store(true)
	server := &wsConn{Conn: sc, br: bufio.NewReader(sc), authed: &ok}
	_ = server.SetWriteDeadline(time.Now().Add(-time.Second))
	client := &wsConn{Conn: cc, br: bufio.NewReader(cc), client: true}
	errc := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := server.Read(b[:])
		errc <- err
	}()
	if err := client.writeFrame(0x9, []byte("p")); err != nil {
		t.Fatal(err)
	}
	_ = cc.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ph [3]byte
	if _, err := io.ReadFull(client.br, ph[:]); err != nil || ph[0] != 0x8A || ph[2] != 'p' {
		t.Fatalf("pong %x %v", ph, err)
	}
	if _, err := client.Write([]byte{7}); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatalf("server read: %v", err)
	}
}

// 数の上限は 101 の前に見て、HTTP の 429 で答える。送信元ごとの数を超えたら、その送信元の古い未認証の接続を追い出す。
// 入口の後ろで送信元が別々に見えるとき、1 つの送信元が未認証の接続で枠を埋めても、別の送信元（作品鯖）はつながる。
func TestWSLimitsPerSourceBehindProxy(t *testing.T) {
	trust := func(ip netip.Addr) bool { return ip == netip.MustParseAddr("127.0.0.1") }
	srv, sfn, _ := openBind(t, Options{WSListen: "127.0.0.1:0", MaxConnsPerIP: 8, AuthTimeout: 5 * time.Second, WSTrustProxy: trust})
	sr := startReceiver(t, srv, sfn, replyAuth)
	addr := srv.WSAddr()
	// 悪い送信元が鍵なしで 8 本（枠いっぱい）。9 本目は自分のいちばん古いものを追い出すだけ
	var bad []net.Conn
	for i := 0; i < 9; i++ {
		_, c := wsClient(t, addr, "203.0.113.66")
		bad = append(bad, c)
	}
	if n, _ := waitClosed(t, bad[0], 3*time.Second); n != 0 {
		t.Fatalf("evicted got %d", n)
	}
	waitFor(t, 2*time.Second, "8 pending from bad source", func() bool { c := srv.Counters(); return c.Pending == 8 && c.Evicted == 1 })
	// 別の送信元の作品鯖はつながり、ハンドシェイクが通る
	w, _ := wsClient(t, addr, "198.51.100.10")
	if _, err := w.Write(frame(msg(1, 148, 0x10))); err != nil {
		t.Fatal(err)
	}
	for {
		got := sr.next(t, 3*time.Second)
		if strings.HasPrefix(got.ep.DstToString(), "tcp://198.51.100.10:") {
			break
		}
	}
	waitFor(t, 2*time.Second, "good peer authed", func() bool { c := srv.Counters(); return c.Inbound == 9 && c.Pending == 8 })
	if c := srv.Counters(); c.Rejected != 0 {
		t.Fatalf("counters %+v", c)
	}

	// 送信元ごとの数がすべて認証した接続で埋まっているときは、101 の前に 429
	srv2, sfn2, _ := openBind(t, Options{WSListen: "127.0.0.1:0", MaxConnsPerIP: 1, AuthTimeout: 5 * time.Second, WSTrustProxy: trust})
	sr2 := startReceiver(t, srv2, sfn2, replyAuth)
	w2, _ := wsClient(t, srv2.WSAddr(), "198.51.100.20")
	if _, err := w2.Write(frame(msg(1, 148, 0x20))); err != nil {
		t.Fatal(err)
	}
	sr2.next(t, 3*time.Second)
	waitFor(t, 2*time.Second, "authed", func() bool { return srv2.Counters().Pending == 0 && srv2.Counters().Inbound == 1 })
	if st, _, _ := wsHandshake(t, srv2.WSAddr(), func(h http.Header) { h.Set("X-Real-IP", "198.51.100.20") }, DefaultWSPath); st != 429 {
		t.Fatalf("status %d want 429", st)
	}
	if c := srv2.Counters(); c.Rejected != 1 || c.WSAccepted != 1 {
		t.Fatalf("counters %+v", c)
	}
}

// tlsRaw は TLS の入口の代わりに、どの依頼にも resp をそのまま返す（応答の頭を読み終えるまで待ってから）。
func tlsRaw(t *testing.T, cfg *tls.Config, resp string) int {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				br := bufio.NewReader(c)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				_, _ = io.WriteString(c, resp)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// wss の宛先は、断られる（429）たびに待ちを倍にする。答えの頭が大きすぎるときも失敗にする
func TestWSDialBackoffGrows(t *testing.T) {
	stls, roots := testTLS(t)
	port := tlsRaw(t, stls, "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\n\r\n")
	cli, _, _ := openBind(t, Options{AllowLoopback: true, WSRootCAs: roots})
	ep, _ := ParseEndpoint("wss://localhost:" + strconv.Itoa(port) + DefaultWSPath)
	wait := func() time.Duration {
		cli.mu.Lock()
		s := cli.sess
		cli.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.dialFail[ep.key].wait
	}
	_ = cli.Send([][]byte{msg(1, 148, 1)}, ep)
	waitFor(t, 5*time.Second, "1st failure", func() bool { return cli.Counters().DialFailures == 1 })
	if w := wait(); w != dialBackoff {
		t.Fatalf("wait %v", w)
	}
	if err := cli.Send([][]byte{msg(1, 148, 1)}, ep); !errors.Is(err, errDialBackoff) {
		t.Fatalf("want backoff, got %v", err)
	}
	time.Sleep(dialBackoff + 50*time.Millisecond)
	_ = cli.Send([][]byte{msg(1, 148, 1)}, ep)
	waitFor(t, 5*time.Second, "2nd failure", func() bool { return cli.Counters().DialFailures == 2 })
	if w := wait(); w != 2*dialBackoff {
		t.Fatalf("wait %v", w)
	}

	big := tlsRaw(t, stls, "HTTP/1.1 101 Switching Protocols\r\nX-Big: "+strings.Repeat("a", 20<<10)+"\r\n\r\n")
	ep2, _ := ParseEndpoint("wss://localhost:" + strconv.Itoa(big) + DefaultWSPath)
	_ = cli.Send([][]byte{msg(1, 148, 1)}, ep2)
	waitFor(t, 5*time.Second, "big header failure", func() bool { return cli.Counters().DialFailures == 3 })
}

// 招待の確かめ（invite.ValidateEndpoint）と tcpbind のパスの決まりは同じ（写しがずれないように同じ表を流す）
func TestWSPathRulesMatchInvite(t *testing.T) {
	paths := []string{
		"/a", "/aurora-link/v1/tunnel", "/x/y_z~1.2-3", "/A/B", "/" + strings.Repeat("a", MaxWSPathLen-1),
		"/", "", "a", "/a/", "//a", "/a//b", "/.", "/..", "/a/./b", "/a/../b", "/a b", "/a%2e", "/a?b", "/a#b",
		"/é", "/a+b", "/a:b", "/a@b", "/" + strings.Repeat("a", MaxWSPathLen), "/a\x00",
	}
	for _, p := range paths {
		want := ValidWSPath(p)
		got := invite.ValidateEndpoint("wss://h.example"+p) == nil
		if got != want {
			t.Errorf("%q: invite=%v tcpbind=%v", p, got, want)
		}
		if _, _, _, err := SplitWSEndpoint("wss://h.example" + p); (err == nil) != want {
			t.Errorf("%q: SplitWSEndpoint err=%v want ok=%v", p, err, want)
		}
	}
}
