package tunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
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
	"syscall"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/tcpbind"
)

// ---- 試験の道具 ----

type node struct {
	id  *identity.Identity
	tun *Tunnel
	udp int
	tcp int
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	switch network {
	case "udp":
		c, err := net.ListenPacket("udp4", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	default:
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
}

func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// startNode はトンネルを上げる。udp・tcp が true なら空いているポートで待ち受ける。
func startNode(t *testing.T, udp, tcp bool) *node {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	n := &node{id: id}
	if udp {
		n.udp = freePort(t, "udp")
	}
	if tcp {
		n.tcp = freePort(t, "tcp")
	}
	tun, err := Start(Config{
		PrivateKey:             id.WGPriv,
		LocalIP:                id.TunnelIP,
		UDPPort:                n.udp,
		TCPPort:                n.tcp,
		AllowLoopbackEndpoints: true, // 試験は 127.0.0.1 でつなぐ
		Logger:                 testLogger(t),
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	n.tun = tun
	return n
}

func (n *node) peer(endpoint string, keepalive int) PeerConfig {
	return PeerConfig{PublicKey: n.id.WGPub, TunnelIP: n.id.TunnelIP, Endpoint: endpoint, Keepalive: keepalive}
}

func (n *node) udpEP() string { return "udp://127.0.0.1:" + strconv.Itoa(n.udp) }
func (n *node) tcpEP() string { return "tcp://127.0.0.1:" + strconv.Itoa(n.tcp) }

func setPeers(t *testing.T, n *node, peers ...PeerConfig) {
	t.Helper()
	if err := n.tun.SetPeers(peers); err != nil {
		t.Fatalf("set peers: %v", err)
	}
}

// serve はトンネルの中の自分のアドレスの :80 で HTTP を返す。
func serve(t *testing.T, n *node) {
	t.Helper()
	ln, err := n.tun.Listen(80)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "hello from %s", n.id.NodeID)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func client(n *node, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				ap, err := netip.ParseAddrPort(addr)
				if err != nil {
					return nil, err
				}
				return n.tun.DialContext(ctx, ap)
			},
		},
	}
}

func get(from, to *node, timeout time.Duration) (string, error) {
	url := "http://" + netip.AddrPortFrom(to.id.TunnelIP, 80).String() + "/"
	resp, err := client(from, timeout).Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return string(b), err
}

// mustGet は届くまで繰り返す（ハンドシェイクを待つ）。
func mustGet(t *testing.T, from, to *node, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	want := "hello from " + to.id.NodeID
	var lastErr error
	for time.Now().Before(deadline) {
		body, err := get(from, to, 3*time.Second)
		if err == nil && body == want {
			return
		}
		lastErr = err
		if err == nil {
			lastErr = fmt.Errorf("body %q", body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("GET %s -> %s failed: %v", from.id.NodeID[:6], to.id.NodeID[:6], lastErr)
}

func mustNotGet(t *testing.T, from, to *node, timeout time.Duration) {
	t.Helper()
	if body, err := get(from, to, timeout); err == nil {
		t.Fatalf("request should fail, got %q", body)
	}
}

func statsFor(t *testing.T, n *node, pub [32]byte) (PeerStats, bool) {
	t.Helper()
	list, err := n.tun.Stats()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.PublicKey == pub {
			return s, true
		}
	}
	return PeerStats{}, false
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitResolved は裏の名前解決（ep）が 1 度終わるまで待つ。
func waitResolved(t *testing.T, tun *Tunnel, ep string) {
	t.Helper()
	waitFor(t, 10*time.Second, "resolve "+ep, func() bool {
		tun.mu.Lock()
		defer tun.mu.Unlock()
		ns := tun.names[ep]
		return ns != nil && !ns.busy && !ns.at.IsZero()
	})
}

// setLookup は名前解決を差し替える。
func setLookup(t *testing.T, f func(ctx context.Context, network, host string) ([]netip.Addr, error)) {
	t.Helper()
	old := lookupNetIP
	lookupNetIP = f
	t.Cleanup(func() { lookupNetIP = old })
}

func setTCPOptions(t *testing.T, f func(*tcpbind.Options)) {
	t.Helper()
	testTCPOptions = f
	t.Cleanup(func() { testTCPOptions = nil })
}

// ---- 試験 ----

// (1) UDP でつながり、トンネルの中の HTTP が届く。
func TestUDPPeering(t *testing.T) {
	a := startNode(t, true, false)
	b := startNode(t, true, false)
	setPeers(t, a, b.peer(b.udpEP(), 25))
	setPeers(t, b, a.peer(a.udpEP(), 25))
	serve(t, a)
	serve(t, b)
	mustGet(t, b, a, 20*time.Second)
	mustGet(t, a, b, 20*time.Second)

	st, ok := statsFor(t, a, b.id.WGPub)
	if !ok {
		t.Fatal("peer missing in stats")
	}
	if st.LastHandshake.IsZero() || time.Since(st.LastHandshake) > time.Minute || st.RxBytes == 0 || st.TxBytes == 0 {
		t.Fatalf("bad stats %+v", st)
	}
	if st.Endpoint != b.udpEP() {
		t.Fatalf("endpoint %q, want %q", st.Endpoint, b.udpEP())
	}
	if !a.tun.IsUp() {
		t.Fatal("must be up")
	}
	if u, tc := a.tun.Ports(); u != a.udp || tc != 0 {
		t.Fatalf("ports %d %d", u, tc)
	}
}

// (2) TCP でつながる。A は B の接続先を知らないが、B がつないできた同じ接続で A→B も届く。
func TestTCPPeeringReverse(t *testing.T) {
	a := startNode(t, false, true)
	b := startNode(t, false, false) // 待ち受けない（つなぎに行くだけ）
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer(a.tcpEP(), 25))
	serve(t, a)
	serve(t, b)
	mustGet(t, b, a, 20*time.Second)
	mustGet(t, a, b, 20*time.Second)

	st, _ := statsFor(t, b, a.id.WGPub)
	if st.Endpoint != a.tcpEP() {
		t.Fatalf("b's endpoint for a: %q", st.Endpoint)
	}
	st, _ = statsFor(t, a, b.id.WGPub)
	if !strings.HasPrefix(st.Endpoint, "tcp://127.0.0.1:") || st.Endpoint == a.tcpEP() {
		t.Fatalf("a's endpoint for b should be b's inbound connection, got %q", st.Endpoint)
	}
	if c := a.tun.TCPCounters(); c.Inbound != 1 || c.AuthTimeouts != 0 {
		t.Fatalf("a tcp counters %+v", c)
	}
	if c := b.tun.TCPCounters(); c.Outbound != 1 {
		t.Fatalf("b tcp counters %+v", c)
	}
}

// (3) 鍵を知らない TCP の接続（黙っている・ごみを送る）は AuthTimeout で切られ、1 バイトも受け取らない。
func TestTCPUnauthenticatedConnectionsClosed(t *testing.T) {
	const auth = 500 * time.Millisecond
	setTCPOptions(t, func(o *tcpbind.Options) { o.AuthTimeout = auth })
	a := startNode(t, false, true)
	b := startNode(t, false, false)
	setPeers(t, a, b.peer("", 0))

	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	readAll := func(c net.Conn) (int, time.Duration) {
		start := time.Now()
		_ = c.SetReadDeadline(start.Add(5 * time.Second))
		n, err := io.Copy(io.Discard, c)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("connection not closed")
		}
		return int(n), time.Since(start)
	}

	silent := dial()
	garbage := dial()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			// WireGuard の形をまねたごみ（種類 1 の 148 バイト・種類 4・巨大なフレーム）
			var p []byte
			switch i % 3 {
			case 0:
				p = make([]byte, 148)
				p[0] = 1
			case 1:
				p = make([]byte, 64)
				p[0] = 4
			default:
				p = bytes.Repeat([]byte{0xee}, 60000)
			}
			fr := binary.BigEndian.AppendUint16(nil, uint16(len(p)))
			if _, err := garbage.Write(append(fr, p...)); err != nil {
				return
			}
		}
	}()
	for name, c := range map[string]net.Conn{"silent": silent, "garbage": garbage} {
		n, took := readAll(c)
		if n != 0 {
			t.Fatalf("%s: received %d bytes", name, n)
		}
		if took > auth+3*time.Second {
			t.Fatalf("%s: closed after %v", name, took)
		}
	}
	// 黙っている接続は AuthTimeout で、形の誤ったフレーム（巨大なごみ）を送った接続はその場で切られる
	waitFor(t, 2*time.Second, "auth timeout and bad frame", func() bool {
		c := a.tun.TCPCounters()
		return c.AuthTimeouts >= 1 && c.BadFrames >= 1
	})
}

// (4) 登録していない鍵のトンネルからは届かない（UDP・TCP とも）。
func TestUnregisteredKeyCannotReach(t *testing.T) {
	setTCPOptions(t, func(o *tcpbind.Options) { o.AuthTimeout = time.Second })
	a := startNode(t, true, true)
	b := startNode(t, true, false)
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer(a.udpEP(), 25))
	serve(t, a)
	mustGet(t, b, a, 20*time.Second)

	for _, viaTCP := range []bool{false, true} {
		name := "udp"
		if viaTCP {
			name = "tcp"
		}
		t.Run(name, func(t *testing.T) {
			c := startNode(t, !viaTCP, false)
			ep := a.udpEP()
			if viaTCP {
				ep = a.tcpEP()
			}
			setPeers(t, c, a.peer(ep, 25))
			serve(t, c)
			mustNotGet(t, c, a, 3*time.Second)
			st, ok := statsFor(t, c, a.id.WGPub)
			if !ok || !st.LastHandshake.IsZero() || st.RxBytes != 0 {
				t.Fatalf("c must not complete a handshake: %+v", st)
			}
			if _, ok := statsFor(t, a, c.id.WGPub); ok {
				t.Fatal("a must not know c")
			}
			if viaTCP {
				waitFor(t, 5*time.Second, "a closes c's connection", func() bool {
					return a.tun.TCPCounters().AuthTimeouts >= 1
				})
			}
		})
	}
	// 登録した相手はそのまま届く
	mustGet(t, b, a, 10*time.Second)
}

// (5) Down で外側のポートが閉じ（TCP は接続を断られ、UDP のポートは空く）、Up で開け直す。
func TestDownUp(t *testing.T) {
	a := startNode(t, true, true)
	b := startNode(t, true, false)
	setPeers(t, a, b.peer(b.udpEP(), 25))
	setPeers(t, b, a.peer(a.tcpEP(), 25))
	serve(t, a)
	mustGet(t, b, a, 20*time.Second)
	if c := b.tun.TCPCounters(); c.Outbound != 1 {
		t.Fatalf("b should use tcp: %+v", c)
	}

	if err := a.tun.Down(); err != nil {
		t.Fatalf("down: %v", err)
	}
	if a.tun.IsUp() {
		t.Fatal("must be down")
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), time.Second); err == nil {
		c.Close()
		t.Fatal("tcp port must be closed")
	}
	pc, err := net.ListenPacket("udp4", ":"+strconv.Itoa(a.udp))
	if err != nil {
		t.Fatalf("udp port must be free after down: %v", err)
	}
	pc.Close()
	waitFor(t, 3*time.Second, "b's tcp connection dropped", func() bool { return b.tun.TCPCounters().Outbound == 0 })
	mustNotGet(t, b, a, 2*time.Second)
	if err := a.tun.Down(); err != nil {
		t.Fatalf("second down: %v", err)
	}

	if err := a.tun.Up(); err != nil {
		t.Fatalf("up: %v", err)
	}
	if !a.tun.IsUp() {
		t.Fatal("must be up")
	}
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), time.Second)
	if err != nil {
		t.Fatalf("tcp port must be open again: %v", err)
	}
	c.Close()
	// Up で設定の接続先（B の UDP）に戻るので、A からすぐにハンドシェイクを始められる
	// （B の受け付けた TCP の接続は Down で切れている）。
	mustGet(t, b, a, 12*time.Second)
}

// (6) 同じ IP からの TCP の接続は MaxConnsPerIP まで。
func TestTCPMaxConnsPerIP(t *testing.T) {
	setTCPOptions(t, func(o *tcpbind.Options) { o.MaxConnsPerIP = 2 })
	a := startNode(t, false, true)
	var conns []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	waitFor(t, 2*time.Second, "2 inbound", func() bool { return a.tun.TCPCounters().Inbound == 2 })
	// 断る側は SetLinger(0) で RST を返すので、遅い環境（-race）では dial そのものが ECONNRESET になることがある
	// （connect の結果を確かめる前に RST が届く）。それも「すぐ閉じられた」として扱う。
	c3, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), time.Second)
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatal(err)
	}
	if err == nil {
		defer c3.Close()
		_ = c3.SetReadDeadline(time.Now().Add(2 * time.Second))
		start := time.Now()
		n, err := io.Copy(io.Discard, c3)
		var ne net.Error
		if (errors.As(err, &ne) && ne.Timeout()) || n != 0 || time.Since(start) > time.Second {
			t.Fatalf("third connection must be closed at once: n=%d err=%v", n, err)
		}
	}
	if c := a.tun.TCPCounters(); c.Rejected != 1 || c.Inbound != 2 {
		t.Fatalf("counters %+v", c)
	}
}

// SetPeers は差分で当てる：同じ設定ならセッションを保ち、外した相手は届かなくなり、戻せばまた届く。
func TestSetPeersDiff(t *testing.T) {
	a := startNode(t, true, false)
	b := startNode(t, true, false)
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer(a.udpEP(), 25))
	serve(t, a)
	mustGet(t, b, a, 20*time.Second)
	before, _ := statsFor(t, a, b.id.WGPub)

	// 同じ一覧をもう一度：ハンドシェイクも接続先もそのまま
	setPeers(t, a, b.peer("", 0))
	after, ok := statsFor(t, a, b.id.WGPub)
	if !ok || !after.LastHandshake.Equal(before.LastHandshake) || after.Endpoint != before.Endpoint || after.Endpoint == "" {
		t.Fatalf("session not kept: before %+v after %+v", before, after)
	}
	mustGet(t, b, a, 5*time.Second)

	// 外すと届かない
	setPeers(t, a)
	if _, ok := statsFor(t, a, b.id.WGPub); ok {
		t.Fatal("peer must be removed")
	}
	mustNotGet(t, b, a, 2*time.Second)

	// 戻すとまた届く（B の keepalive と再ハンドシェイクで）
	setPeers(t, a, b.peer(b.udpEP(), 25))
	mustGet(t, b, a, 30*time.Second)
}

func TestSetPeersValidation(t *testing.T) {
	a := startNode(t, true, false)
	b := startNode(t, false, false)
	c := startNode(t, false, false)
	good := b.peer("", 0)
	cases := map[string]PeerConfig{
		"empty key":    {TunnelIP: c.id.TunnelIP},
		"own key":      a.peer("", 0),
		"dup key":      b.peer("", 0),
		"own ip":       {PublicKey: c.id.WGPub, TunnelIP: a.id.TunnelIP},
		"dup ip":       {PublicKey: c.id.WGPub, TunnelIP: b.id.TunnelIP},
		"no ip":        {PublicKey: c.id.WGPub},
		"keepalive":    {PublicKey: c.id.WGPub, TunnelIP: c.id.TunnelIP, Keepalive: -1},
		"bad endpoint": {PublicKey: c.id.WGPub, TunnelIP: c.id.TunnelIP, Endpoint: "http://x:1"},
		"newline":      {PublicKey: c.id.WGPub, TunnelIP: c.id.TunnelIP, Endpoint: "tcp://x:1\nremove=true"},
	}
	for name, bad := range cases {
		err := a.tun.SetPeers([]PeerConfig{good, bad})
		if err == nil {
			t.Errorf("%s: want error", name)
		}
		if _, ok := statsFor(t, a, b.id.WGPub); !ok {
			t.Errorf("%s: valid peer must still be applied", name)
		}
		list, _ := a.tun.Stats()
		if len(list) != 1 {
			t.Errorf("%s: want exactly 1 peer, got %d", name, len(list))
		}
	}
	if err := a.tun.SetPeers(make([]PeerConfig, MaxPeers+1)); err == nil {
		t.Error("too many peers: want error")
	}
}

func TestSetPeersEndpoints(t *testing.T) {
	a := startNode(t, true, false)
	noUDP := startNode(t, false, false)
	b := startNode(t, false, false)
	c := startNode(t, false, false)
	d := startNode(t, false, false)

	// ホスト名の UDP は裏で IP に解決して渡す（IPv4 を先に使う）
	setPeers(t, a,
		b.peer("udp://localhost:4000", 25),
		c.peer("udp://no-such-host.invalid:4000", 25), // 解決できなければ接続先なしで続ける
		d.peer("tcp://Edge-D:7443", 25),               // TCP はホスト名のまま
	)
	waitFor(t, 10*time.Second, "localhost resolved", func() bool {
		st, _ := statsFor(t, a, b.id.WGPub)
		return st.Endpoint == "udp://127.0.0.1:4000"
	})
	waitResolved(t, a.tun, "udp://no-such-host.invalid:4000")
	if st, ok := statsFor(t, a, c.id.WGPub); !ok || st.Endpoint != "" {
		t.Fatalf("unresolvable endpoint %+v", st)
	}
	if st, _ := statsFor(t, a, d.id.WGPub); st.Endpoint != "tcp://edge-d:7443" {
		t.Fatalf("tcp hostname endpoint %q", st.Endpoint)
	}

	// UDP を使わないノードでは udp:// の接続先は使えない（相手は載せる）
	setPeers(t, noUDP, b.peer("udp://127.0.0.1:4000", 25))
	if st, ok := statsFor(t, noUDP, b.id.WGPub); !ok || st.Endpoint != "" {
		t.Fatalf("udp disabled: %+v", st)
	}
}

// 見直し：ハンドシェイクのない相手の接続先が設定と違えば、設定の接続先に戻す。
func TestRefreshRestoresConfiguredEndpoint(t *testing.T) {
	a := startNode(t, true, false)
	b := startNode(t, false, false)
	setPeers(t, a, b.peer("udp://127.0.0.1:4000", 0))
	// 相手から来た接続へ移った（そして切れた）ことにする
	uapi := fmt.Sprintf("public_key=%s\nupdate_only=true\nendpoint=udp://127.0.0.1:4001\n", hex.EncodeToString(b.id.WGPub[:]))
	if err := a.tun.dev.IpcSet(uapi); err != nil {
		t.Fatal(err)
	}
	if st, _ := statsFor(t, a, b.id.WGPub); st.Endpoint != "udp://127.0.0.1:4001" {
		t.Fatalf("setup: %q", st.Endpoint)
	}
	a.tun.refresh()
	if st, _ := statsFor(t, a, b.id.WGPub); st.Endpoint != "udp://127.0.0.1:4000" {
		t.Fatalf("refresh did not restore endpoint: %q", st.Endpoint)
	}
}

// 見直し：相手から受け付けた TCP の接続へ移ったあと、その接続が切れたら設定の接続先に戻す
// （ハンドシェイクが新しくても待たない）。
func TestRefreshAfterInboundConnectionDrops(t *testing.T) {
	a := startNode(t, false, true)
	b := startNode(t, false, true)
	setPeers(t, a, b.peer(b.tcpEP(), 0)) // A からは始めない
	setPeers(t, b, a.peer(a.tcpEP(), 25))
	serve(t, a)
	mustGet(t, b, a, 20*time.Second)
	st, _ := statsFor(t, a, b.id.WGPub)
	if st.Endpoint == b.tcpEP() || !a.tun.tcp.HasInbound(st.Endpoint) {
		t.Fatalf("a should use b's inbound connection, got %q", st.Endpoint)
	}
	a.tun.refresh() // 生きているので変えない
	if st2, _ := statsFor(t, a, b.id.WGPub); st2.Endpoint != st.Endpoint {
		t.Fatalf("live inbound endpoint replaced: %q", st2.Endpoint)
	}
	_ = b.tun.Close()
	waitFor(t, 3*time.Second, "inbound closed", func() bool { return a.tun.TCPCounters().Inbound == 0 })
	if a.tun.tcp.HasInbound(st.Endpoint) {
		t.Fatal("HasInbound must be false after close")
	}
	a.tun.refresh()
	if st3, _ := statsFor(t, a, b.id.WGPub); st3.Endpoint != b.tcpEP() {
		t.Fatalf("refresh did not restore endpoint: %q", st3.Endpoint)
	}
}

func TestParseEndpoint(t *testing.T) {
	good := map[string][3]string{
		"udp://1.2.3.4:51820":   {"udp", "1.2.3.4", "51820"},
		"tcp://[fd00::1]:7443":  {"tcp", "fd00::1", "7443"},
		"tcp://Example.org:443": {"tcp", "example.org", "443"},
		"udp://host-1:1":        {"udp", "host-1", "1"},
	}
	for in, want := range good {
		s, h, p, err := ParseEndpoint(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if s != want[0] || h != want[1] || strconv.Itoa(int(p)) != want[2] {
			t.Errorf("%q: got %s %s %d", in, s, h, p)
		}
	}
	for _, in := range []string{"", "1.2.3.4:1", "http://h:1", "udp://", "udp://h", "udp://h:0", "tcp://h:99999",
		"UDP://h:1", "udp://h:1/x", "udp://u@h:1", "udp://[::1%lo]:1", "udp://0.0.0.0:1", "tcp://h:1\n"} {
		if _, _, _, err := ParseEndpoint(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestParseStats(t *testing.T) {
	k1 := bytes.Repeat([]byte{1}, 32)
	k2 := bytes.Repeat([]byte{2}, 32)
	in := "private_key=" + hex.EncodeToString(bytes.Repeat([]byte{9}, 32)) + "\nlisten_port=51820\n" +
		"public_key=" + hex.EncodeToString(k2) + "\nendpoint=tcp://10.0.0.1:7443\nlast_handshake_time_sec=0\nlast_handshake_time_nsec=0\ntx_bytes=1\nrx_bytes=2\n" +
		"public_key=" + hex.EncodeToString(k1) + "\nendpoint=1.2.3.4:51820\nlast_handshake_time_sec=1700000000\nlast_handshake_time_nsec=5\ntx_bytes=10\nrx_bytes=20\n"
	out := parseStats(in)
	if len(out) != 2 {
		t.Fatalf("want 2, got %d", len(out))
	}
	if !bytes.Equal(out[0].PublicKey[:], k1) || out[0].Endpoint != "udp://1.2.3.4:51820" ||
		!out[0].LastHandshake.Equal(time.Unix(1700000000, 5)) || out[0].TxBytes != 10 || out[0].RxBytes != 20 {
		t.Fatalf("peer 1: %+v", out[0])
	}
	if out[1].Endpoint != "tcp://10.0.0.1:7443" || !out[1].LastHandshake.IsZero() || out[1].RxBytes != 2 {
		t.Fatalf("peer 2: %+v", out[1])
	}
}

func TestStartValidation(t *testing.T) {
	id, _ := identity.Generate()
	bad := []Config{
		{PrivateKey: id.WGPriv},                                            // アドレスなし
		{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, MTU: 1000},           // MTU が小さい
		{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, MTU: 100000},         // MTU が大きい
		{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, UDPPort: 70000},      // ポート
		{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, TCPPort: -1},         // ポート
		{LocalIP: id.TunnelIP},                                             // 鍵なし
		{PrivateKey: id.WGPriv, LocalIP: netip.MustParseAddr("::")},        // 未指定のアドレス
		{PrivateKey: id.WGPriv, LocalIP: netip.MustParseAddr("fe80::1%x")}, // ゾーン
	}
	for i, cfg := range bad {
		if tun, err := Start(cfg); err == nil {
			tun.Close()
			t.Errorf("case %d: want error", i)
		}
	}
	// 待ち受けるポートが使われていれば失敗する
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if tun, err := Start(Config{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, TCPPort: l.Addr().(*net.TCPAddr).Port}); err == nil {
		tun.Close()
		t.Error("port in use: want error")
	}
}

func TestClosed(t *testing.T) {
	a := startNode(t, false, true)
	if err := a.tun.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.tun.Close(); err != nil {
		t.Fatal(err)
	}
	if a.tun.IsUp() {
		t.Fatal("closed tunnel must not be up")
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(a.tcp), time.Second); err == nil {
		c.Close()
		t.Fatal("tcp port must be closed after Close")
	}
	if err := a.tun.SetPeers(nil); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("set peers: %v", err)
	}
	if _, err := a.tun.Stats(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("stats: %v", err)
	}
	if err := a.tun.Up(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("up: %v", err)
	}
	if _, err := a.tun.Listen(80); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("listen: %v", err)
	}
	if _, err := a.tun.DialContext(context.Background(), netip.MustParseAddrPort("[fd61:7572:6f72::1]:80")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial: %v", err)
	}
}

// 宛先の決まり：既定（AllowLoopbackEndpoints なし）では、ループバック・リンクローカル（クラウドのメタデータ）・
// それに解決される名前を接続先にしない。プライベートのアドレスは使う。
func TestEndpointDestinationPolicy(t *testing.T) {
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	strict, err := Start(Config{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, UDPPort: freePort(t, "udp"), Logger: testLogger(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = strict.Close() })
	a := &node{id: id, tun: strict}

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
	lport := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	refused := []string{
		"udp://127.0.0.1:4000",
		"udp://localhost:4000",
		"udp://169.254.169.254:80",
		"udp://[fe80::1]:4000",
		"udp://[::1]:4000",
		"udp://255.255.255.255:4000",
		"tcp://127.0.0.1:" + lport,
		"tcp://169.254.169.254:80",
	}
	var peers []PeerConfig
	for _, ep := range refused {
		peers = append(peers, startNode(t, false, false).peer(ep, 25))
	}
	ok := startNode(t, false, false)
	host := startNode(t, false, false)
	peers = append(peers, ok.peer("udp://10.255.255.1:4000", 25), host.peer("tcp://localhost:"+lport, 1))
	setPeers(t, a, peers...)
	waitResolved(t, strict, "udp://localhost:4000")

	for i, ep := range refused {
		st, found := statsFor(t, a, peers[i].PublicKey)
		if !found || st.Endpoint != "" {
			t.Errorf("%s: endpoint must not be used, got %+v", ep, st)
		}
	}
	if st, _ := statsFor(t, a, ok.id.WGPub); st.Endpoint != "udp://10.255.255.1:4000" {
		t.Errorf("private address must be allowed: %q", st.Endpoint)
	}
	// ホスト名の TCP は持っておき、つなぐときに解決したアドレス（127.0.0.1）で断る
	if st, _ := statsFor(t, a, host.id.WGPub); st.Endpoint != "tcp://localhost:"+lport {
		t.Errorf("tcp host name endpoint: %q", st.Endpoint)
	}
	deadline := time.Now().Add(5 * time.Second)
	for strict.TCPCounters().DialRefused == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("tcp dial to localhost was not refused: %+v", strict.TCPCounters())
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case <-accepted:
		t.Fatal("refused destination was connected to")
	case <-time.After(300 * time.Millisecond):
	}

	// device に直接渡そうとしても（UAPI）断る
	uapi := fmt.Sprintf("public_key=%s\nupdate_only=true\nendpoint=udp://169.254.169.254:80\n", hex.EncodeToString(ok.id.WGPub[:]))
	if err := strict.dev.IpcSet(uapi); err == nil {
		t.Error("uapi endpoint to link-local must be refused")
	}
}

// SetPeers は名前解決を待たない：返らない DNS の名前を 64 件載せても、SetPeers（と、edge がそのあとに呼ぶ
// 孤立化の SetPeers(nil)・Down）はすぐ返る。外した相手の解決の結果はあとから当たらない。
func TestSetPeersDoesNotWaitForDNS(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	setLookup(t, func(ctx context.Context, _, host string) ([]netip.Addr, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		select {
		case <-release:
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	a := startNode(t, true, false)
	var peers []PeerConfig
	for i := 0; i < 64; i++ {
		peers = append(peers, startNode(t, false, false).peer(fmt.Sprintf("udp://slow-%d.example:4000", i), 25))
	}
	start := time.Now()
	setPeers(t, a, peers...)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("SetPeers waited %v for name resolution", took)
	}
	list, _ := a.tun.Stats()
	if len(list) != 64 {
		t.Fatalf("all peers must be applied (without endpoint), got %d", len(list))
	}
	// 同じ一覧をもう一度：解決中の名前を重ねて問い合わせない
	setPeers(t, a, peers...)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if calls > resolveWorkers {
		mu.Unlock()
		t.Fatalf("%d lookups in flight, want at most %d", calls, resolveWorkers)
	}
	mu.Unlock()

	// 孤立化と同じ：相手を全部外してポートを閉じる。名前解決が終わっていなくてもすぐ済む
	start = time.Now()
	if err := a.tun.SetPeers(nil); err != nil {
		t.Fatal(err)
	}
	if err := a.tun.Down(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("SetPeers(nil)+Down took %v", took)
	}
	close(release)
	time.Sleep(300 * time.Millisecond)
	if list, _ := a.tun.Stats(); len(list) != 0 {
		t.Fatalf("late resolution must not bring peers back: %d", len(list))
	}
	a.tun.mu.Lock()
	n := len(a.tun.names)
	a.tun.mu.Unlock()
	if n != 0 {
		t.Fatalf("names of removed peers kept: %d", n)
	}
}

// Close は返らない名前解決を待たない。
func TestCloseDoesNotWaitForDNS(t *testing.T) {
	setLookup(t, func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	a := startNode(t, true, false)
	b := startNode(t, false, false)
	setPeers(t, a, b.peer("udp://hang.example:4000", 25))
	start := time.Now()
	_ = a.tun.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %v", took)
	}
}

// 名前で書いた UDP の接続先は、裏で解決できたらすぐハンドシェイクを始める（keepalive の再送を待たない）。
func TestHostnameEndpointHandshakesPromptly(t *testing.T) {
	setLookup(t, func(ctx context.Context, _, host string) ([]netip.Addr, error) {
		if host != "peer-a.example" {
			return nil, errors.New("unknown")
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})
	a := startNode(t, true, false)
	b := startNode(t, true, false)
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer("udp://peer-a.example:"+strconv.Itoa(a.udp), 25))
	waitFor(t, 3*time.Second, "handshake after resolution", func() bool {
		st, ok := statsFor(t, b, a.id.WGPub)
		return ok && !st.LastHandshake.IsZero()
	})
	if st, _ := statsFor(t, b, a.id.WGPub); st.Endpoint != a.udpEP() {
		t.Fatalf("endpoint %q", st.Endpoint)
	}
}

// 解決できなかった名前は resolveRetry ごとにやり直し、解決できたら当てる。
func TestFailedNameRetried(t *testing.T) {
	old := resolveRetry
	resolveRetry = 100 * time.Millisecond
	t.Cleanup(func() { resolveRetry = old })
	var mu sync.Mutex
	ok := false
	setLookup(t, func(context.Context, string, string) ([]netip.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		if !ok {
			return nil, errors.New("not yet")
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})
	a := startNode(t, true, false)
	b := startNode(t, false, false)
	ep := "udp://later.example:4000"
	setPeers(t, a, b.peer(ep, 25))
	waitResolved(t, a.tun, ep)
	if st, _ := statsFor(t, a, b.id.WGPub); st.Endpoint != "" {
		t.Fatalf("endpoint %q", st.Endpoint)
	}
	mu.Lock()
	ok = true
	mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	a.tun.refresh()
	waitFor(t, 3*time.Second, "retried", func() bool {
		st, _ := statsFor(t, a, b.id.WGPub)
		return st.Endpoint == "udp://127.0.0.1:4000"
	})
}

// 相手を外す（隔離・削除）と、その相手が使っていた TCP の接続はすぐ切れる。相手がつなぎ直しても
// 認証できないので、AuthTimeout で切られ、トンネルの中には届かない。
func TestRemovedPeerTCPConnectionClosed(t *testing.T) {
	setTCPOptions(t, func(o *tcpbind.Options) { o.AuthTimeout = time.Second })
	a := startNode(t, false, true)
	b := startNode(t, false, false)
	c := startNode(t, false, false)
	setPeers(t, a, b.peer("", 0), c.peer("", 0))
	setPeers(t, b, a.peer(a.tcpEP(), 25))
	setPeers(t, c, a.peer(a.tcpEP(), 25))
	serve(t, a)
	mustGet(t, b, a, 20*time.Second)
	mustGet(t, c, a, 20*time.Second)
	stB, _ := statsFor(t, a, b.id.WGPub)
	stC, _ := statsFor(t, a, c.id.WGPub)
	if !a.tun.tcp.HasInbound(stB.Endpoint) || !a.tun.tcp.HasInbound(stC.Endpoint) {
		t.Fatalf("a should use inbound connections: %q %q", stB.Endpoint, stC.Endpoint)
	}

	// b を外す（edge の隔離・削除と同じ）
	setPeers(t, a, c.peer("", 0))
	if a.tun.tcp.HasInbound(stB.Endpoint) {
		t.Fatal("removed peer's tcp connection must be closed at once")
	}
	if !a.tun.tcp.HasInbound(stC.Endpoint) {
		t.Fatal("remaining peer's tcp connection must be kept")
	}
	if got := a.tun.TCPCounters().Disconnected; got != 1 {
		t.Fatalf("disconnected %d", got)
	}
	mustNotGet(t, b, a, 3*time.Second)
	mustGet(t, c, a, 5*time.Second)
	// b がつなぎ直した接続は認証されないので、残らない
	waitFor(t, 5*time.Second, "b's reconnects cut", func() bool {
		cnt := a.tun.TCPCounters()
		return cnt.Pending == 0 && cnt.Inbound == 1
	})
}
