// Command aurora-attack は Aurora-Link の通し試験で使う確認用の道具（本番のイメージには入れない）。
//
// 役割は 3 つ。
//   - 鍵ファイルを使い、登録済みの相手としてトンネルの中へ依頼を流して、相手の検査（決まりにないパス・
//     メソッド・回数・mTLS の鍵の食い違い）が効いているかを確かめる。
//   - 登録済みの悪い相手の鯖として待ち受け（serve）、細工した応答を相手の edge が断るかを確かめる。
//   - 鍵を知らないまま外側のポート（UDP・TCP）を叩いて、「鍵を知らない相手には何も返さない」ことを確かめる。
//
// 結果は 1 行の JSON で標準出力に出す（試験のスクリプトが読む）。ログは標準エラー
// （AURORA_ATTACK_LOG=debug|info|warn、既定 warn）。入力はすべて上限で区切り、際限なく読み書きしない。
//
//	identity    --dir D                     鍵を読む（無ければ作る）。JSON を出す
//	invite      --dir D --name N [--endpoint E]... [--ttl 24h]
//	request     --dir D --peer-wg K --peer-ed K --endpoint E
//	            [--method M] [--path P] [--body-size N] [--count N] [--concurrency N]
//	            [--header "K: V"]... [--wrong-tls-key] [--udp-port P] [--tcp-port P]
//	            [--dial-timeout D] [--req-timeout D] [--settle D]
//	serve       --dir D --peer-wg K --peer-ed K --endpoint E [--udp-port P] [--heartbeat D] [--duration D] [--apps]
//	            [--list-flood N] [--list-delay D] [--report NODE]...
//	            登録された悪い相手の鯖になり、細工した応答を返す（serve.go）
//	door        --endpoint tcp://host:port (--dir D [--name N] [--card-endpoint E]... | --card S | --garbage N | --raw-hex H)
//	            [--raw] [--allow-loopback] [--timeout D]
//	            自動公開モードの扉に依頼を 1 つ送り、答え（AURA・AURN・何も返さずに切る）を出す（door.go）
//	tcp-garbage --addr host:port [--send-bytes N] [--frame-len N] [--timeout D]
//	tcp-flood   --addr host:port [--conns N] [--frame none|tiny|valid4|malformed] [--duration D]
//	            [--reconnect-delay D] [--once]   鍵なしで接続を開き続ける（flood.go）
//	udp-probe   --addr host:port [--count N] [--wait D]
//	idle                                    何もしないで待つ（compose の attacker の既定）
//	selfcheck                               コンテナの守りを中から確かめる（書けてよいのは /data だけ）
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/protocol"
	"aurora-link/internal/selfcheck"
	"aurora-link/internal/tunnel"
)

const version = "aurora-attack/1"

// 上限（確認用の道具でも、相手の言いなりに際限なく読み書きしない）。
const (
	maxCount       = 100000
	maxConcurrency = 64
	maxBodySize    = 8 << 20
	maxReadBytes   = 80 << 20 // 細工した 70 MiB のセグメントも数えきれる大きさ
	maxSendGarbage = 1 << 20
	maxProbeCount  = 1000
	captureBytes   = 512
)

var errUsage = errors.New("usage")

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if code, ok := selfcheck.ChildMain(os.Args[1:]); ok {
		os.Exit(code)
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log := newLogger()
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "identity":
		err = cmdIdentity(args)
	case "invite":
		err = cmdInvite(args)
	case "request":
		err = cmdRequest(ctx, args, log)
	case "serve":
		err = cmdServe(ctx, args, log)
	case "door":
		err = cmdDoor(ctx, args)
	case "tcp-garbage":
		err = cmdTCPGarbage(ctx, args)
	case "tcp-flood":
		err = cmdTCPFlood(ctx, args)
	case "udp-probe":
		err = cmdUDPProbe(ctx, args)
	case "idle":
		<-ctx.Done()
	case "selfcheck":
		r := selfcheck.Run(selfcheck.Options{Writable: []string{"/data"}})
		emit(r)
		if !r.OK {
			os.Exit(1)
		}
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, errUsage) || errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "aurora-attack:", err)
			os.Exit(2)
		}
		emit(map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: aurora-attack identity|invite|request|serve|door|tcp-garbage|tcp-flood|udp-probe|idle|selfcheck [flags]")
}

func newLogger() *slog.Logger {
	level := slog.LevelWarn
	switch strings.ToLower(os.Getenv("AURORA_ATTACK_LOG")) {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// emit は結果を 1 行の JSON で標準出力に出す（HTML はエスケープしない。細工した題などをそのまま見たい）。
func emit(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%w: unexpected arguments %q", errUsage, fs.Args())
	}
	return nil
}

func loadIdentity(dir string) (*identity.Identity, bool, error) {
	if dir == "" {
		return nil, false, fmt.Errorf("%w: --dir is required", errUsage)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	return identity.LoadOrCreate(dir)
}

// ---- identity / invite ----

func cmdIdentity(args []string) error {
	fs := flag.NewFlagSet("identity", flag.ContinueOnError)
	dir := fs.String("dir", "", "key directory")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	id, created, err := loadIdentity(*dir)
	if err != nil {
		return err
	}
	emit(map[string]any{
		"node_id":         id.NodeID,
		"node_id_display": identity.FormatNodeID(id.NodeID),
		"wg_pub":          identity.EncodeKey(id.WGPub[:]),
		"ed_pub":          identity.EncodeKey(id.EdPub),
		"tunnel_ip":       id.TunnelIP.String(),
		"created":         created,
	})
	return nil
}

func splitEndpoints(eps []string) []string {
	var out []string
	for _, e := range eps {
		for _, p := range strings.Split(e, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func cmdInvite(args []string) error {
	fs := flag.NewFlagSet("invite", flag.ContinueOnError)
	dir := fs.String("dir", "", "key directory")
	name := fs.String("name", "aurora-attack", "node name in the invite")
	ttl := fs.Duration("ttl", 24*time.Hour, "invite lifetime")
	var eps multiFlag
	fs.Var(&eps, "endpoint", "udp://host:port or tcp://host:port (repeatable, comma separated)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	id, _, err := loadIdentity(*dir)
	if err != nil {
		return err
	}
	endpoints := splitEndpoints(eps)
	code, err := invite.Create(id, *name, endpoints, *ttl, time.Now())
	if err != nil {
		return err
	}
	emit(map[string]any{"code": code, "node_id": id.NodeID, "endpoints": endpoints})
	return nil
}

// ---- トンネル越しの依頼 ----

type peerInfo struct {
	wg     [32]byte
	ed     ed25519.PublicKey
	nodeID string
	ip     netip.Addr
}

func parsePeer(wgS, edS string) (peerInfo, error) {
	var p peerInfo
	if wgS == "" || edS == "" {
		return p, fmt.Errorf("%w: --peer-wg and --peer-ed are required", errUsage)
	}
	wg, err := identity.DecodeKey32(wgS)
	if err != nil {
		return p, fmt.Errorf("--peer-wg: %w", err)
	}
	ed, err := identity.DecodeEdPub(edS)
	if err != nil {
		return p, fmt.Errorf("--peer-ed: %w", err)
	}
	return peerInfo{wg: wg, ed: ed, nodeID: identity.NodeIDFromEdPub(ed), ip: identity.TunnelIPFromWGPub(wg)}, nil
}

// clientTLS は相手へつなぐときの TLS。相手の Ed25519 公開鍵をピン留めし、自分の証明書を出す。
// wrongCert が true のときは、別の鍵で作った証明書を出す（相手が mTLS の食い違いで隔離するかを試す）。
func clientTLS(id *identity.Identity, peer peerInfo, wrongCert bool) (*tls.Config, error) {
	certSrc := id
	if wrongCert {
		other, err := identity.Generate()
		if err != nil {
			return nil, err
		}
		certSrc = other
	}
	cert, err := certSrc.TLSCertificate()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // 連鎖ではなく公開鍵の一致で確かめる
		ServerName:         peer.nodeID,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("peer presented no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			got, err := identity.EdPubFromCert(c)
			if err != nil {
				return err
			}
			if !got.Equal(peer.ed) {
				return errors.New("peer ed25519 key mismatch")
			}
			return nil
		},
	}, nil
}

func cmdRequest(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("request", flag.ContinueOnError)
	dir := fs.String("dir", "", "key directory")
	wgS := fs.String("peer-wg", "", "peer WireGuard public key (base64)")
	edS := fs.String("peer-ed", "", "peer Ed25519 public key (base64)")
	endpoint := fs.String("endpoint", "", "peer endpoint udp://host:port or tcp://host:port")
	method := fs.String("method", "GET", "HTTP method")
	path := fs.String("path", "/aurora/v1/hello", "request path")
	bodySize := fs.Int("body-size", 0, "request body size in bytes")
	count := fs.Int("count", 1, "number of requests")
	concurrency := fs.Int("concurrency", 1, "concurrent workers")
	wrongTLS := fs.Bool("wrong-tls-key", false, "present a certificate signed by a different key")
	udpPort := fs.Int("udp-port", 51820, "local UDP port for the tunnel (0 to disable UDP)")
	tcpPort := fs.Int("tcp-port", 0, "local TCP listen port (0 to only dial out)")
	dialTimeout := fs.Duration("dial-timeout", 10*time.Second, "tunnel dial timeout per request")
	reqTimeout := fs.Duration("req-timeout", 20*time.Second, "HTTP timeout per request")
	settle := fs.Duration("settle", 8*time.Second, "time to wait for the handshake before sending")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *count < 1 || *count > maxCount {
		return fmt.Errorf("%w: --count out of range", errUsage)
	}
	if *concurrency < 1 || *concurrency > maxConcurrency {
		return fmt.Errorf("%w: --concurrency out of range", errUsage)
	}
	if *bodySize < 0 || *bodySize > maxBodySize {
		return fmt.Errorf("%w: --body-size out of range", errUsage)
	}
	if !strings.HasPrefix(*path, "/") {
		return fmt.Errorf("%w: --path must start with /", errUsage)
	}
	id, _, err := loadIdentity(*dir)
	if err != nil {
		return err
	}
	peer, err := parsePeer(*wgS, *edS)
	if err != nil {
		return err
	}
	if *endpoint != "" && !strings.HasPrefix(*endpoint, "udp://") && !strings.HasPrefix(*endpoint, "tcp://") {
		return fmt.Errorf("%w: --endpoint must be udp://host:port or tcp://host:port", errUsage)
	}

	t, err := tunnel.Start(tunnel.Config{
		PrivateKey: id.WGPriv,
		LocalIP:    id.TunnelIP,
		UDPPort:    *udpPort,
		TCPPort:    *tcpPort,
		MTU:        1280,
		Logger:     log,
	})
	if err != nil {
		return fmt.Errorf("tunnel start: %w", err)
	}
	defer t.Close()

	keepalive := 0
	if *endpoint != "" {
		keepalive = 25
	}
	if err := t.SetPeers([]tunnel.PeerConfig{{
		PublicKey: peer.wg,
		TunnelIP:  peer.ip,
		Endpoint:  *endpoint,
		Keepalive: keepalive,
	}}); err != nil {
		return fmt.Errorf("tunnel set peers: %w", err)
	}

	tlsCfg, err := clientTLS(id, peer, *wrongTLS)
	if err != nil {
		return err
	}
	target := netip.AddrPortFrom(peer.ip, protocol.TunnelHTTPSPort)
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			d, cancel := context.WithTimeout(dctx, *dialTimeout)
			defer cancel()
			return t.DialContext(d, target)
		},
		TLSClientConfig:       tlsCfg,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/2 は使わない
		MaxIdleConns:          maxConcurrency,
		MaxConnsPerHost:       maxConcurrency,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   *dialTimeout,
		ResponseHeaderTimeout: *reqTimeout,
		DisableKeepAlives:     false,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   *reqTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// ハンドシェイクが落ち着くまで少し待つ（keepalive つきの相手は数秒でつながる）。
	if *settle > 0 {
		select {
		case <-time.After(*settle):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	url := "https://" + target.String() + *path
	var (
		mu       sync.Mutex
		statuses = map[string]int{}
		errs     = map[string]int{}
		firstBad string
		sampled  bool
		sample   string
		done     int
	)
	record := func(status int, body []byte, reqErr error) {
		mu.Lock()
		defer mu.Unlock()
		done++
		if reqErr != nil {
			errs[classifyErr(reqErr)]++
			if firstBad == "" {
				firstBad = reqErr.Error()
			}
			return
		}
		statuses[fmt.Sprint(status)]++
		if !sampled {
			sampled = true
			sample = truncate(string(body), captureBytes)
		}
	}

	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range work {
				status, body, reqErr := doOne(ctx, client, *method, url, *bodySize)
				record(status, body, reqErr)
			}
		}()
	}
	start := time.Now()
feed:
	for i := 0; i < *count; i++ {
		select {
		case work <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	elapsed := time.Since(start)

	stats, _ := t.Stats()
	var handshook bool
	for _, s := range stats {
		if s.PublicKey == peer.wg && !s.LastHandshake.IsZero() {
			handshook = true
		}
	}
	emit(map[string]any{
		"node_id":       id.NodeID,
		"peer":          peer.nodeID,
		"endpoint":      *endpoint,
		"method":        *method,
		"path":          *path,
		"count":         *count,
		"completed":     done,
		"wrong_tls_key": *wrongTLS,
		"handshake":     handshook,
		"status_codes":  statuses,
		"errors":        errs,
		"first_error":   firstBad,
		"sample_body":   sample,
		"elapsed_ms":    elapsed.Milliseconds(),
	})
	return nil
}

func doOne(ctx context.Context, client *http.Client, method, url string, bodySize int) (int, []byte, error) {
	var body io.Reader
	if bodySize > 0 {
		body = io.LimitReader(zeroReader{}, int64(bodySize))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, nil, err
	}
	if bodySize > 0 {
		req.ContentLength = int64(bodySize)
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxReadBytes))
	return resp.StatusCode, b, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'A'
	}
	return len(p), nil
}

func classifyErr(err error) string {
	s := err.Error()
	switch {
	case strings.Contains(s, "mismatch"):
		return "tls_mismatch"
	case strings.Contains(s, "certificate"):
		return "tls"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(s, "timeout") || strings.Contains(s, "deadline"):
		return "timeout"
	case strings.Contains(s, "connection refused"):
		return "refused"
	case strings.Contains(s, "EOF") || strings.Contains(s, "reset"):
		return "closed"
	default:
		return "other"
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---- 鍵を知らないままの攻撃 ----

func cmdTCPGarbage(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("tcp-garbage", flag.ContinueOnError)
	addr := fs.String("addr", "", "host:port of the edge TCP transport")
	sendBytes := fs.Int("send-bytes", 0, "random bytes to send before reading")
	frameLen := fs.Int("frame-len", -1, "if 0..65535, the first 2 bytes sent are this big-endian frame length (the rest stays random)")
	timeout := fs.Duration("timeout", 30*time.Second, "overall timeout")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *addr == "" {
		return fmt.Errorf("%w: --addr is required", errUsage)
	}
	if *sendBytes < 0 || *sendBytes > maxSendGarbage {
		return fmt.Errorf("%w: --send-bytes out of range", errUsage)
	}
	if *frameLen > 65535 || (*frameLen >= 0 && *sendBytes < 2) {
		return fmt.Errorf("%w: --frame-len needs 0..65535 and --send-bytes >= 2", errUsage)
	}
	dctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	start := time.Now()
	var d net.Dialer
	conn, err := d.DialContext(dctx, "tcp", *addr)
	if err != nil {
		emit(map[string]any{
			"addr": *addr, "connected": false, "bytes_received": 0,
			"closed_after_ms": time.Since(start).Milliseconds(), "error": err.Error(),
		})
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(start.Add(*timeout))

	var sent int
	if *sendBytes > 0 {
		buf := make([]byte, *sendBytes)
		_, _ = rand.Read(buf)
		if *frameLen >= 0 {
			buf[0], buf[1] = byte(*frameLen>>8), byte(*frameLen)
		}
		n, _ := conn.Write(buf)
		sent = n
	}
	// 鍵を知らないので、相手は何も返さずに AuthTimeout で切るはず。
	buf := make([]byte, 4096)
	var received int64
	var readErr error
	for {
		n, err := conn.Read(buf)
		received += int64(n)
		if received > maxReadBytes {
			readErr = errors.New("too much data")
			break
		}
		if err != nil {
			readErr = err
			break
		}
	}
	closed := isClosed(readErr)
	msg := ""
	if readErr != nil {
		msg = readErr.Error()
	}
	emit(map[string]any{
		"addr":            *addr,
		"connected":       true,
		"bytes_sent":      sent,
		"bytes_received":  received,
		"closed_by_peer":  closed,
		"closed_after_ms": time.Since(start).Milliseconds(),
		"read_result":     msg,
	})
	return nil
}

func isClosed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "reset") || strings.Contains(s, "closed") || strings.Contains(s, "EOF")
}

func cmdUDPProbe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("udp-probe", flag.ContinueOnError)
	addr := fs.String("addr", "", "host:port of the edge UDP transport")
	count := fs.Int("count", 5, "datagrams to send")
	wait := fs.Duration("wait", 3*time.Second, "time to wait for any reply")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *addr == "" {
		return fmt.Errorf("%w: --addr is required", errUsage)
	}
	if *count < 1 || *count > maxProbeCount {
		return fmt.Errorf("%w: --count out of range", errUsage)
	}
	ua, err := net.ResolveUDPAddr("udp", *addr)
	if err != nil {
		return err
	}
	conn, err := net.DialUDP("udp", nil, ua)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(*wait)
	_ = conn.SetDeadline(deadline)

	// WireGuard の初回ハンドシェイクらしい大きさ（148 バイト）の乱数を送る。
	for i := 0; i < *count; i++ {
		pkt := make([]byte, 148)
		_, _ = rand.Read(pkt)
		pkt[0] = 1 // それらしく見せる（type=1）だけ。鍵が無いので相手は答えない
		if _, err := conn.Write(pkt); err != nil {
			break
		}
	}
	buf := make([]byte, 4096)
	start := time.Now()
	n, _, err := conn.ReadFromUDP(buf)
	replied := err == nil && n > 0
	result := "no reply"
	if err != nil {
		result = err.Error()
	}
	emit(map[string]any{
		"addr":        *addr,
		"sent":        *count,
		"reply":       replied,
		"reply_bytes": n,
		"read_result": result,
		"waited_ms":   time.Since(start).Milliseconds(),
		"tool":        version,
	})
	return nil
}
