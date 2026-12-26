package tunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/tcpbind"
)

// wsFront は https の入口（Funnel・nginx）の代わり：TLS を解いて、平文を backend（edge の WebSocket の待ち受け）へ流す。
func wsFront(t *testing.T, backend string) (port int, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "front"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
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
	return ln.Addr().(*net.TCPAddr).Port, roots
}

// (WS) ID 鯖の形：A は UDP・TCP のポートを外に開けず、https の入口の後ろの WebSocket だけで待ち受ける。
// B（NAT の後ろ）は wss:// でつなぎに行き、A は B の接続先を知らないまま、同じ接続で両方向に届く。
func TestWSPeeringBehindHTTPSFront(t *testing.T) {
	var roots *x509.CertPool
	setTCPOptions(t, func(o *tcpbind.Options) { o.WSRootCAs = roots })

	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	atun, err := Start(Config{
		PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, AllowLoopbackEndpoints: true, Logger: testLogger(t),
		WSListen: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = atun.Close() })
	a := &node{id: id, tun: atun}
	if u, tc := atun.Ports(); u != 0 || tc != 0 {
		t.Fatalf("a must not open udp/tcp ports: %d %d", u, tc)
	}
	var port int
	port, roots = wsFront(t, atun.tcp.WSAddr())
	b := startNode(t, false, false) // 待ち受けない（NAT の後ろ）

	ep := "wss://localhost:" + strconv.Itoa(port) + "/aurora-link/v1/tunnel"
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer(ep, 25))
	serve(t, a)
	serve(t, b)
	mustGet(t, b, a, 20*time.Second)
	mustGet(t, a, b, 20*time.Second)

	st, _ := statsFor(t, b, a.id.WGPub)
	if st.Endpoint != ep {
		t.Fatalf("b's endpoint for a: %q want %q", st.Endpoint, ep)
	}
	st, _ = statsFor(t, a, b.id.WGPub)
	if !strings.HasPrefix(st.Endpoint, "tcp://127.0.0.1:") {
		t.Fatalf("a's endpoint for b should be b's inbound websocket, got %q", st.Endpoint)
	}
	if c := atun.TCPCounters(); c.WSAccepted < 1 || c.Inbound != 1 || c.AuthTimeouts != 0 {
		t.Fatalf("a counters %+v", c)
	}

	// A が B を外すと、B の WebSocket の接続はすぐ切れる
	setPeers(t, a)
	waitFor(t, 5*time.Second, "a drops b's websocket", func() bool { return atun.TCPCounters().Inbound == 0 })

	// Down で WebSocket の待ち受けも閉じる
	addr := atun.tcp.WSAddr()
	if err := atun.Down(); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("websocket listener open while down")
	}
}
