//go:build ignore

// probe は seccomp/aurora.json を作って確かめるための試験用プログラム（本番のイメージにも go build ./... にも入らない）。
// 作り方と使い方は seccomp/README.md。
//
//	selftest     Go の実行時・シグナル・ファイル・TCP/UDP・HTTP・mTLS・DNS・WireGuard（netstack）・ゼロコピーの経路を一通り動かす
//	serve        HTTP :8080 と HTTPS :8443 で待ち受け、/data に書く。SIGTERM で終わる
//	healthcheck  http://127.0.0.1:8080/healthz を確かめる
//	fetch URL    URL を GET する（TLS は検証しない）
//	deny         許可していないはずのシステムコールを呼び、どれも断られるかを確かめる
package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

var dataDir = envOr("PROBE_DATA", "/data")

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	mode := "selftest"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "selftest":
		os.Exit(selftest())
	case "serve":
		os.Exit(serve())
	case "healthcheck":
		os.Exit(healthcheck())
	case "fetch":
		if len(os.Args) < 3 {
			os.Exit(2)
		}
		os.Exit(fetch(os.Args[2]))
	case "deny":
		os.Exit(deny())
	default:
		fmt.Fprintln(os.Stderr, "usage: probe selftest|serve|healthcheck|fetch URL|deny")
		os.Exit(2)
	}
}

// ---- selftest ----

type step struct {
	name     string
	optional bool
	fn       func() error
}

func selftest() int {
	steps := []step{
		{"procinfo", false, testProcInfo},
		{"runtime", false, testRuntime},
		{"signals", false, testSignals},
		{"files", false, testFiles},
		{"tcp4+http+mtls", false, func() error { return testHTTPTLS("tcp4", "127.0.0.1:0") }},
		{"tcp6+http+mtls", true, func() error { return testHTTPTLS("tcp6", "[::1]:0") }},
		{"udp4", false, func() error { return testUDP("udp4", "127.0.0.1:0") }},
		{"udp6", true, func() error { return testUDP("udp6", "[::1]:0") }},
		{"dns", true, testDNS},
		{"certpool", true, testCertPool},
		{"zerocopy", false, testZeroCopy},
		{"wireguard+netstack+mtls", false, testWireGuard},
		{"rootfs-not-writable", false, testRootNotWritable},
	}
	ng := 0
	for _, s := range steps {
		start := time.Now()
		err := s.fn()
		d := time.Since(start).Round(time.Millisecond)
		switch {
		case err == nil:
			fmt.Printf("ok   %-26s %v\n", s.name, d)
		case s.optional:
			fmt.Printf("skip %-26s %v (%v)\n", s.name, d, err)
		default:
			fmt.Printf("NG   %-26s %v (%v)\n", s.name, d, err)
			ng++
		}
	}
	if ng > 0 {
		fmt.Printf("selftest: %d NG\n", ng)
		return 1
	}
	fmt.Println("selftest: all ok")
	return 0
}

func testProcInfo() error {
	if _, err := os.Hostname(); err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	if _, err := os.Executable(); err != nil {
		return fmt.Errorf("executable: %w", err)
	}
	if _, err := os.Getwd(); err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	_ = os.Getpagesize()
	_ = runtime.NumCPU()
	_ = time.Now().Local().String()
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		for _, k := range []string{"Uid:", "Gid:", "CapEff:", "CapBnd:", "NoNewPrivs:", "Seccomp:", "Seccomp_filters:"} {
			if strings.HasPrefix(l, k) {
				fmt.Printf("     %s\n", strings.Join(strings.Fields(l), " "))
			}
		}
	}
	fmt.Printf("     uid=%d gid=%d pid=%d GOMAXPROCS=%d\n", os.Getuid(), os.Getgid(), os.Getpid(), runtime.GOMAXPROCS(0))
	return nil
}

func testRuntime() error {
	var wg sync.WaitGroup
	var sum atomic.Int64
	for i := 0; i < 2000; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(i%10) * time.Millisecond)
			b := make([]byte, 64<<10)
			b[len(b)-1] = byte(i)
			sum.Add(int64(b[len(b)-1]))
		}(i)
	}
	// OS のスレッドを増やす（clone）。ロックしたまま終わるとスレッドも終わる（exit）
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			runtime.LockOSThread()
			if i%2 == 0 {
				defer runtime.UnlockOSThread()
			}
			time.Sleep(20 * time.Millisecond)
		}(i)
	}
	wg.Wait()
	t := time.NewTicker(5 * time.Millisecond)
	for i := 0; i < 5; i++ {
		<-t.C
	}
	t.Stop()
	<-time.After(10 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	<-ctx.Done()
	cancel()
	// 大きな割り当て・GC・メモリを返す（mmap・munmap・madvise）
	bigBuf := make([]byte, 64<<20)
	for i := 0; i < len(bigBuf); i += 4096 {
		bigBuf[i] = 1
	}
	runtime.KeepAlive(bigBuf)
	bigBuf = nil
	runtime.GC()
	debug.FreeOSMemory()
	// 関数を呼ばないループ（非同期のプリエンプション：tgkill SIGURG）
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		n := 0
		for !stop.Load() {
			n++
		}
		_ = n
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	stop.Store(true)
	<-done
	return nil
}

func testSignals() error {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1, syscall.SIGHUP)
	defer signal.Stop(ch)
	runtime.LockOSThread()
	err := unix.Tgkill(unix.Getpid(), unix.Gettid(), unix.SIGUSR1)
	runtime.UnlockOSThread()
	if err != nil {
		return fmt.Errorf("tgkill: %w", err)
	}
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		return errors.New("signal not delivered")
	}
	return nil
}

// writeFileAtomic は internal/identity.WriteFileAtomic と同じ手順。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func testFiles() error {
	dir := filepath.Join(dataDir, "probe-"+strconv.Itoa(os.Getpid()))
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "state.json")
	for i := 0; i < 3; i++ {
		if err := writeFileAtomic(p, []byte(fmt.Sprintf(`{"n":%d}`, i)), 0o600); err != nil {
			return fmt.Errorf("atomic: %w", err)
		}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if string(b) != `{"n":2}` {
		return fmt.Errorf("content %q", b)
	}
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.Mode().Perm() != 0o600 {
		return fmt.Errorf("perm %v", st.Mode())
	}
	if _, err := os.Lstat(p); err != nil {
		return err
	}
	if err := os.Chmod(p, 0o640); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}
	// 追記・fsync・fdatasync
	f, err := os.OpenFile(filepath.Join(dir, "events.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		if _, err := fmt.Fprintf(f, "{\"i\":%d}\n", i); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("fsync: %w", err)
	}
	if err := unix.Fdatasync(int(f.Fd())); err != nil {
		return fmt.Errorf("fdatasync: %w", err)
	}
	f.Close()
	// 位置を指定した読み書き・lseek・切り詰め
	g, err := os.OpenFile(filepath.Join(dir, "rw.bin"), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := g.WriteAt([]byte("hello"), 100); err != nil {
		return fmt.Errorf("pwrite: %w", err)
	}
	buf := make([]byte, 5)
	if _, err := g.ReadAt(buf, 100); err != nil || string(buf) != "hello" {
		return fmt.Errorf("pread: %v %q", err, buf)
	}
	if _, err := g.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("lseek: %w", err)
	}
	if err := g.Truncate(10); err != nil {
		return fmt.Errorf("ftruncate: %w", err)
	}
	if _, err := g.Stat(); err != nil {
		return err
	}
	g.Close()
	// 依頼ファイル（isolate.request のような）を置く・見る・消す
	req := filepath.Join(dir, "sub", "isolate.request")
	if err := os.WriteFile(req, []byte("reason"), 0o600); err != nil {
		return err
	}
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) < 3 {
		return fmt.Errorf("readdir: %v %d", err, len(ents))
	}
	if err := os.Rename(req, req+".done"); err != nil {
		return err
	}
	if err := os.Remove(req + ".done"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat none: %v", err)
	}
	return nil
}

func selfCert(cn string) (tls.Certificate, ed25519.PublicKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, pub, nil
}

func pin(want ed25519.PublicKey) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("no cert")
		}
		c, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return err
		}
		got, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok || !got.Equal(want) {
			return errors.New("key mismatch")
		}
		return nil
	}
}

func testMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hi"))
	})
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /big", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("0123456789abcdef"), 1<<18)) // 4 MiB
	})
	return mux
}

func testHTTPTLS(network, addr string) error {
	mux := testMux()
	ln, err := net.Listen(network, addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	c := &http.Client{Timeout: 10 * time.Second}
	if err := getExpect(c, "http://"+ln.Addr().String()+"/hello", "hi"); err != nil {
		return fmt.Errorf("http: %w", err)
	}
	if err := postEcho(c, "http://"+ln.Addr().String()+"/echo", 64<<10); err != nil {
		return fmt.Errorf("http echo: %w", err)
	}

	srvCert, srvPub, err := selfCert("server")
	if err != nil {
		return err
	}
	cliCert, cliPub, err := selfCert("client")
	if err != nil {
		return err
	}
	tln, err := net.Listen(network, addr)
	if err != nil {
		return err
	}
	tlsLn := tls.NewListener(tln, &tls.Config{
		MinVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{srvCert},
		ClientAuth:            tls.RequireAnyClientCert,
		VerifyPeerCertificate: pin(cliPub),
	})
	tsrv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}}
	go func() { _ = tsrv.Serve(tlsLn) }()
	defer tsrv.Close()
	mk := func(cert tls.Certificate) *http.Client {
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, ServerName: "server",
				Certificates: []tls.Certificate{cert}, VerifyPeerCertificate: pin(srvPub),
			},
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
			DialContext:  (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		}}
	}
	tc := mk(cliCert)
	if err := getExpect(tc, "https://"+tln.Addr().String()+"/hello", "hi"); err != nil {
		return fmt.Errorf("mtls: %w", err)
	}
	if err := postEcho(tc, "https://"+tln.Addr().String()+"/echo", 1<<20); err != nil {
		return fmt.Errorf("mtls echo: %w", err)
	}
	bad, _, _ := selfCert("bad")
	if err := getExpect(mk(bad), "https://"+tln.Addr().String()+"/hello", "hi"); err == nil {
		return errors.New("mtls accepted an unknown key")
	}
	return nil
}

func getExpect(c *http.Client, url, want string) error {
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 || string(b) != want {
		return fmt.Errorf("status %d body %q", resp.StatusCode, b)
	}
	return nil
}

func postEcho(c *http.Client, url string, n int) error {
	body := make([]byte, n)
	_, _ = rand.Read(body)
	resp, err := c.Post(url, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if !bytes.Equal(b, body) {
		return fmt.Errorf("echo mismatch %d/%d", len(b), n)
	}
	return nil
}

func testUDP(network, addr string) error {
	a, err := net.ListenUDP(network, mustUDP(network, addr))
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := net.ListenUDP(network, mustUDP(network, addr))
	if err != nil {
		return err
	}
	defer b.Close()
	_ = a.SetReadBuffer(1 << 20)
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	_ = b.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := b.WriteToUDP([]byte("ping"), a.LocalAddr().(*net.UDPAddr)); err != nil {
		return err
	}
	buf := make([]byte, 1500)
	n, from, err := a.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "ping" {
		return fmt.Errorf("read: %v %q", err, buf[:n])
	}
	if _, _, err := a.WriteMsgUDP([]byte("pong"), nil, from); err != nil {
		return err
	}
	oob := make([]byte, 256)
	n, _, _, _, err = b.ReadMsgUDP(buf, oob)
	if err != nil || string(buf[:n]) != "pong" {
		return fmt.Errorf("readmsg: %v", err)
	}
	c, err := net.DialUDP(network, nil, a.LocalAddr().(*net.UDPAddr))
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte("hi")); err != nil {
		return err
	}
	n, from, err = a.ReadFromUDP(buf)
	if err != nil {
		return err
	}
	if _, err := a.WriteToUDP(buf[:n], from); err != nil {
		return err
	}
	if n, err = c.Read(buf); err != nil || string(buf[:n]) != "hi" {
		return fmt.Errorf("connected read: %v", err)
	}
	return nil
}

func mustUDP(network, addr string) *net.UDPAddr {
	ua, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		panic(err)
	}
	return ua
}

func testDNS() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := &net.Resolver{PreferGo: true}
	if _, err := r.LookupHost(ctx, "localhost"); err != nil {
		return fmt.Errorf("localhost: %w", err)
	}
	name := os.Getenv("PROBE_DNS")
	if name == "" {
		return errors.New("PROBE_DNS not set")
	}
	addrs, err := r.LookupHost(ctx, name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if _, err := r.LookupHost(ctx, "no-such-host.invalid"); err == nil {
		return errors.New("invalid name resolved")
	}
	fmt.Printf("     %s -> %v\n", name, addrs)
	return nil
}

func testCertPool() error {
	p, err := x509.SystemCertPool()
	if err != nil {
		return err
	}
	//nolint:staticcheck // 数を見るだけ
	if len(p.Subjects()) == 0 {
		return errors.New("no system roots")
	}
	return nil
}

// testZeroCopy は io.Copy が splice・sendfile・copy_file_range を使う経路を通す。
// どれも seccomp で断られたら、Go は普通の read/write に切り替えて続けられなければならない。
func testZeroCopy() error {
	dir := filepath.Join(dataDir, "zc-"+strconv.Itoa(os.Getpid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	payload := make([]byte, 2<<20)
	_, _ = rand.Read(payload)
	want := sha256.Sum256(payload)
	srcPath := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		return err
	}

	// 受け取って中身の hash を返す TCP のサーバー
	sink, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer sink.Close()
	sums := make(chan [32]byte, 4)
	go func() {
		for {
			c, err := sink.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				h := sha256.New()
				_, _ = io.Copy(h, c)
				var s [32]byte
				copy(s[:], h.Sum(nil))
				sums <- s
			}(c)
		}
	}()
	// 送るだけの TCP のサーバー
	source, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer source.Close()
	go func() {
		for {
			c, err := source.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write(payload)
			}(c)
		}
	}()
	check := func(what string) error {
		select {
		case s := <-sums:
			if s != want {
				return fmt.Errorf("%s: hash mismatch", what)
			}
			return nil
		case <-time.After(10 * time.Second):
			return fmt.Errorf("%s: timeout", what)
		}
	}

	// TCP → TCP（splice）
	in, err := net.Dial("tcp4", source.Addr().String())
	if err != nil {
		return err
	}
	out, err := net.Dial("tcp4", sink.Addr().String())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("tcp->tcp: %w", err)
	}
	in.Close()
	out.(*net.TCPConn).CloseWrite()
	if err := check("tcp->tcp"); err != nil {
		return err
	}
	out.Close()

	// ファイル → TCP（sendfile）
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	out, err = net.Dial("tcp4", sink.Addr().String())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, f); err != nil {
		return fmt.Errorf("file->tcp: %w", err)
	}
	f.Close()
	out.(*net.TCPConn).CloseWrite()
	if err := check("file->tcp"); err != nil {
		return err
	}
	out.Close()

	// ファイル → ファイル（copy_file_range）
	f, err = os.Open(srcPath)
	if err != nil {
		return err
	}
	dst, err := os.Create(filepath.Join(dir, "dst.bin"))
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, f); err != nil {
		return fmt.Errorf("file->file: %w", err)
	}
	f.Close()
	dst.Close()
	if b, err := os.ReadFile(filepath.Join(dir, "dst.bin")); err != nil || sha256.Sum256(b) != want {
		return fmt.Errorf("file->file: content %v", err)
	}

	// TCP → ファイル（splice）
	in, err = net.Dial("tcp4", source.Addr().String())
	if err != nil {
		return err
	}
	dst, err = os.Create(filepath.Join(dir, "dst2.bin"))
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, in); err != nil {
		return fmt.Errorf("tcp->file: %w", err)
	}
	in.Close()
	dst.Close()
	if b, err := os.ReadFile(filepath.Join(dir, "dst2.bin")); err != nil || sha256.Sum256(b) != want {
		return fmt.Errorf("tcp->file: content %v", err)
	}
	return nil
}

// testWireGuard は wireguard-go を 2 つ（netstack、既定の UDP の Bind）この中で動かし、
// トンネルの中で mTLS の HTTP をやり取りする（aurora-edge と同じ部品）。
func testWireGuard() error {
	type node struct {
		priv, pub [32]byte
		ip        netip.Addr
		dev       *device.Device
		tnet      *netstack.Net
		port      int
	}
	mk := func(ip string) (*node, error) {
		n := &node{ip: netip.MustParseAddr(ip)}
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		copy(n.priv[:], k.Bytes())
		copy(n.pub[:], k.PublicKey().Bytes())
		tun, tnet, err := netstack.CreateNetTUN([]netip.Addr{n.ip}, nil, 1280)
		if err != nil {
			return nil, err
		}
		n.tnet = tnet
		var bind conn.Bind = &wrappedBind{conn.NewStdNetBind()}
		if os.Getenv("PROBE_WG_BARE") == "1" {
			bind = conn.NewStdNetBind() // device が AF_NETLINK で経路を見張る
		}
		n.dev = device.NewDevice(tun, bind, device.NewLogger(device.LogLevelSilent, ""))
		if err := n.dev.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=0\n", hex.EncodeToString(n.priv[:]))); err != nil {
			return nil, err
		}
		if err := n.dev.Up(); err != nil {
			return nil, err
		}
		cfg, err := n.dev.IpcGet()
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(cfg, "\n") {
			if v, ok := strings.CutPrefix(l, "listen_port="); ok {
				n.port, _ = strconv.Atoi(v)
			}
		}
		if n.port == 0 {
			return nil, errors.New("no listen port")
		}
		return n, nil
	}
	a, err := mk("fd61:7572:6f72::a")
	if err != nil {
		return fmt.Errorf("a: %w", err)
	}
	defer a.dev.Close()
	b, err := mk("fd61:7572:6f72::b")
	if err != nil {
		return fmt.Errorf("b: %w", err)
	}
	defer b.dev.Close()
	peer := func(self, other *node) error {
		return self.dev.IpcSet(fmt.Sprintf("replace_peers=true\npublic_key=%s\nendpoint=127.0.0.1:%d\nallowed_ip=%s/128\npersistent_keepalive_interval=25\n",
			hex.EncodeToString(other.pub[:]), other.port, other.ip))
	}
	if err := peer(a, b); err != nil {
		return err
	}
	if err := peer(b, a); err != nil {
		return err
	}

	srvCert, srvPub, err := selfCert("a")
	if err != nil {
		return err
	}
	cliCert, cliPub, err := selfCert("b")
	if err != nil {
		return err
	}
	ln, err := a.tnet.ListenTCPAddrPort(netip.AddrPortFrom(a.ip, 443))
	if err != nil {
		return err
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{srvCert},
		ClientAuth: tls.RequireAnyClientCert, VerifyPeerCertificate: pin(cliPub),
	})
	srv := &http.Server{Handler: testMux(), ReadHeaderTimeout: 5 * time.Second, TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}}
	go func() { _ = srv.Serve(tlsLn) }()
	defer srv.Close()
	c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, ServerName: "a",
			Certificates: []tls.Certificate{cliCert}, VerifyPeerCertificate: pin(srvPub),
		},
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return b.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(a.ip, 443))
		},
	}}
	if err := getExpect(c, "https://a/hello", "hi"); err != nil {
		return fmt.Errorf("tunnel get: %w", err)
	}
	resp, err := c.Get("https://a/big")
	if err != nil {
		return fmt.Errorf("tunnel big: %w", err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err != nil || n != 4<<20 {
		return fmt.Errorf("tunnel big: %d %v", n, err)
	}
	if err := postEcho(c, "https://a/echo", 1<<20); err != nil {
		return fmt.Errorf("tunnel echo: %w", err)
	}
	st, err := a.dev.IpcGet()
	if err != nil || !strings.Contains(st, "last_handshake_time_sec=") {
		return fmt.Errorf("stats: %v", err)
	}
	return nil
}

func testRootNotWritable() error {
	err := os.WriteFile("/probe-should-not-exist", []byte("x"), 0o600)
	if err == nil {
		_ = os.Remove("/probe-should-not-exist")
		return errors.New("rootfs is writable")
	}
	fmt.Printf("     write / -> %v\n", err)
	return nil
}

// ---- serve / healthcheck / fetch ----

func serve() int {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	state := filepath.Join(dataDir, "probe-state.json")
	if err := writeFileAtomic(state, []byte(fmt.Sprintf(`{"started":%d}`, time.Now().Unix())), 0o600); err != nil {
		log.Error("write state", "err", err)
		return 1
	}
	mux := testMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	var writes atomic.Int64
	mux.HandleFunc("GET /write", func(w http.ResponseWriter, r *http.Request) {
		n := writes.Add(1)
		body := []byte(fmt.Sprintf(`{"writes":%d}`, n))
		if err := writeFileAtomic(state, body, 0o600); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		b, err := os.ReadFile(state)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = w.Write(b)
	})
	cert, _, err := selfCert("probe")
	if err != nil {
		log.Error("cert", "err", err)
		return 1
	}
	hs := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ts := &http.Server{Addr: ":8443", Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}}
	go func() {
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http", "err", err)
			stop()
		}
	}()
	go func() {
		if err := ts.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("https", "err", err)
			stop()
		}
	}()
	// edge のように 2 秒ごとに依頼ファイルを見る
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p := filepath.Join(dataDir, "isolate.request")
				if _, err := os.Stat(p); err == nil {
					log.Info("request file seen", "path", p)
					_ = os.Remove(p)
				}
			}
		}
	}()
	log.Info("probe serving", "http", ":8080", "https", ":8443")
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	_ = ts.Shutdown(sctx)
	log.Info("probe stopped")
	return 0
}

func healthcheck() int {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1:8080/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return 1
	}
	return 0
}

func fetch(url string) int {
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true},
	}}
	resp, err := c.Get(url)
	if err != nil {
		fmt.Println("fetch:", err)
		return 1
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		fmt.Println("fetch:", err)
		return 1
	}
	s := sha256.Sum256(b)
	short := string(b)
	if len(short) > 80 {
		short = short[:80] + "..."
	}
	fmt.Printf("fetch: %s %d bytes=%d sha256=%x body=%q\n", resp.Proto, resp.StatusCode, len(b), s[:8], short)
	if resp.StatusCode != 200 {
		return 1
	}
	return 0
}

// ---- deny ----

type denyCase struct {
	name string
	fn   func() (uintptr, syscall.Errno)
	want syscall.Errno // seccomp の errnoRet（既定は EPERM）
}

func raw(nr uintptr, a ...uintptr) func() (uintptr, syscall.Errno) {
	return func() (uintptr, syscall.Errno) {
		var x [6]uintptr
		copy(x[:], a)
		r1, _, e := unix.RawSyscall6(nr, x[0], x[1], x[2], x[3], x[4], x[5])
		return r1, e
	}
}

func cstr(s string) uintptr {
	b, _ := unix.BytePtrFromString(s)
	return uintptr(unsafe.Pointer(b))
}

const (
	afALG   = 38
	afVSOCK = 40
)

func deny() int {
	neg1 := ^uintptr(0)
	fdcwd := unix.AT_FDCWD
	var fsbase uint64
	uid := uintptr(os.Getuid())
	gid := uintptr(os.Getgid())
	pid := uintptr(os.Getpid())
	cases := []denyCase{
		{name: "unshare(0)", fn: raw(unix.SYS_UNSHARE, 0)},
		{name: "unshare(NEWUSER)", fn: raw(unix.SYS_UNSHARE, unix.CLONE_NEWUSER)},
		{name: "setns(-1)", fn: raw(unix.SYS_SETNS, neg1, 0)},
		{name: "ptrace(PEEKDATA,999999)", fn: raw(unix.SYS_PTRACE, unix.PTRACE_PEEKDATA, 999999, 0, 0)},
		{name: "mount(NULL)", fn: raw(unix.SYS_MOUNT, 0, 0, 0, 0, 0)},
		{name: "umount2(NULL)", fn: raw(unix.SYS_UMOUNT2, 0, 0)},
		{name: "pivot_root(NULL)", fn: raw(unix.SYS_PIVOT_ROOT, 0, 0)},
		{name: "chroot(NULL)", fn: raw(unix.SYS_CHROOT, 0)},
		{name: "bpf(-1)", fn: raw(unix.SYS_BPF, neg1, 0, 0)},
		{name: "perf_event_open(NULL)", fn: raw(unix.SYS_PERF_EVENT_OPEN, 0, 0, neg1, neg1, 0)},
		{name: "keyctl(-1)", fn: raw(unix.SYS_KEYCTL, neg1, 0, 0, 0, 0)},
		{name: "add_key(NULL)", fn: raw(unix.SYS_ADD_KEY, 0, 0, 0, 0, 0)},
		{name: "request_key(NULL)", fn: raw(unix.SYS_REQUEST_KEY, 0, 0, 0, 0)},
		{name: "userfaultfd(-1)", fn: raw(unix.SYS_USERFAULTFD, neg1)},
		{name: "personality(query)", fn: raw(unix.SYS_PERSONALITY, 0xffffffff)},
		{name: "kexec_load", fn: raw(unix.SYS_KEXEC_LOAD, 0, 0, 0, 0)},
		{name: "kexec_file_load", fn: raw(unix.SYS_KEXEC_FILE_LOAD, neg1, neg1, 0, 0, 0)},
		{name: "init_module(NULL)", fn: raw(unix.SYS_INIT_MODULE, 0, 0, 0)},
		{name: "finit_module(-1)", fn: raw(unix.SYS_FINIT_MODULE, neg1, 0, 0)},
		{name: "delete_module(NULL)", fn: raw(unix.SYS_DELETE_MODULE, 0, 0)},
		{name: "open_by_handle_at(-1)", fn: raw(unix.SYS_OPEN_BY_HANDLE_AT, neg1, 0, 0)},
		{name: "name_to_handle_at(NULL)", fn: raw(unix.SYS_NAME_TO_HANDLE_AT, uintptr(fdcwd), 0, 0, 0, 0)},
		{name: "process_vm_readv(self,0)", fn: raw(unix.SYS_PROCESS_VM_READV, pid, 0, 0, 0, 0, 0)},
		{name: "process_vm_writev(self,0)", fn: raw(unix.SYS_PROCESS_VM_WRITEV, pid, 0, 0, 0, 0, 0)},
		{name: "io_uring_setup(0)", fn: raw(unix.SYS_IO_URING_SETUP, 0, 0)},
		{name: "io_uring_enter(-1)", fn: raw(unix.SYS_IO_URING_ENTER, neg1, 0, 0, 0, 0, 0)},
		{name: "io_uring_register(-1)", fn: raw(unix.SYS_IO_URING_REGISTER, neg1, 0, 0, 0)},
		{name: "setuid(self)", fn: raw(unix.SYS_SETUID, uid)},
		{name: "setgid(self)", fn: raw(unix.SYS_SETGID, gid)},
		{name: "setreuid(-1,-1)", fn: raw(unix.SYS_SETREUID, neg1, neg1)},
		{name: "setregid(-1,-1)", fn: raw(unix.SYS_SETREGID, neg1, neg1)},
		{name: "setresuid(-1,-1,-1)", fn: raw(unix.SYS_SETRESUID, neg1, neg1, neg1)},
		{name: "setresgid(-1,-1,-1)", fn: raw(unix.SYS_SETRESGID, neg1, neg1, neg1)},
		{name: "setfsuid(-1)", fn: raw(unix.SYS_SETFSUID, neg1)},
		{name: "setfsgid(-1)", fn: raw(unix.SYS_SETFSGID, neg1)},
		{name: "setgroups(huge)", fn: raw(unix.SYS_SETGROUPS, 1<<20, 0)},
		{name: "capset(NULL)", fn: raw(unix.SYS_CAPSET, 0, 0)},
		{name: "chown(/nonexistent)", fn: raw(unix.SYS_CHOWN, cstr("/nonexistent-x"), neg1, neg1)},
		{name: "fchown(-1)", fn: raw(unix.SYS_FCHOWN, neg1, neg1, neg1)},
		{name: "fchownat(-1)", fn: raw(unix.SYS_FCHOWNAT, neg1, cstr("x"), neg1, neg1, 0)},
		{name: "lchown(/nonexistent)", fn: raw(unix.SYS_LCHOWN, cstr("/nonexistent-x"), neg1, neg1)},
		{name: "mknod(/nonexistent/x)", fn: raw(unix.SYS_MKNOD, cstr("/nonexistent-x/y"), unix.S_IFIFO|0o600, 0)},
		{name: "mknodat(-1)", fn: raw(unix.SYS_MKNODAT, neg1, cstr("x"), unix.S_IFIFO|0o600, 0)},
		{name: "clone(NEWUSER|FS)", fn: raw(unix.SYS_CLONE, unix.CLONE_NEWUSER|unix.CLONE_FS, 0, 0, 0, 0)},
		{name: "clone(NEWNET|FS|NEWUSER)", fn: raw(unix.SYS_CLONE, unix.CLONE_NEWNET|unix.CLONE_NEWUSER|unix.CLONE_FS, 0, 0, 0, 0)},
		{name: "clone3(NULL,0)", fn: raw(unix.SYS_CLONE3, 0, 0), want: unix.ENOSYS},
		{name: "memfd_create(NULL)", fn: raw(unix.SYS_MEMFD_CREATE, 0, 0)},
		{name: "execveat(-1,NULL)", fn: raw(unix.SYS_EXECVEAT, neg1, 0, 0, 0, 0)},
		{name: "ioctl(-1,TCGETS)", fn: raw(unix.SYS_IOCTL, neg1, unix.TCGETS, 0)},
		{name: "seccomp(-1)", fn: raw(unix.SYS_SECCOMP, neg1, 0, 0)},
		{name: "mmap(PROT_EXEC)", fn: func() (uintptr, syscall.Errno) {
			r, _, e := unix.RawSyscall6(unix.SYS_MMAP, 0, 4096, unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, neg1, 0)
			if e == 0 {
				unix.RawSyscall(unix.SYS_MUNMAP, r, 4096, 0)
			}
			return r, e
		}},
		{name: "mmap(RWX)", fn: func() (uintptr, syscall.Errno) {
			r, _, e := unix.RawSyscall6(unix.SYS_MMAP, 0, 4096, unix.PROT_READ|unix.PROT_WRITE|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, neg1, 0)
			if e == 0 {
				unix.RawSyscall(unix.SYS_MUNMAP, r, 4096, 0)
			}
			return r, e
		}},
		{name: "mprotect(PROT_EXEC)", fn: func() (uintptr, syscall.Errno) {
			r, _, e := unix.RawSyscall6(unix.SYS_MMAP, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, neg1, 0)
			if e != 0 {
				return 0, 0xffff
			}
			defer unix.RawSyscall(unix.SYS_MUNMAP, r, 4096, 0)
			r2, _, e2 := unix.RawSyscall(unix.SYS_MPROTECT, r, 4096, unix.PROT_READ|unix.PROT_EXEC)
			return r2, e2
		}},
		{name: "pkey_mprotect(RX)", fn: func() (uintptr, syscall.Errno) {
			r, _, e := unix.RawSyscall6(unix.SYS_MMAP, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, neg1, 0)
			if e != 0 {
				return 0, 0xffff
			}
			defer unix.RawSyscall(unix.SYS_MUNMAP, r, 4096, 0)
			r2, _, e2 := unix.RawSyscall6(unix.SYS_PKEY_MPROTECT, r, 4096, unix.PROT_READ|unix.PROT_EXEC, neg1, 0, 0)
			return r2, e2
		}},
		{name: "pkey_alloc", fn: raw(unix.SYS_PKEY_ALLOC, 0, 0)},
		{name: "socket(AF_NETLINK)", fn: closeFd(raw(unix.SYS_SOCKET, unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE))},
		{name: "socket(AF_ALG)", fn: closeFd(raw(unix.SYS_SOCKET, afALG, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0))},
		{name: "socket(AF_UNIX)", fn: closeFd(raw(unix.SYS_SOCKET, unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0))},
		{name: "socket(AF_VSOCK)", fn: closeFd(raw(unix.SYS_SOCKET, afVSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0))},
		{name: "socket(AF_PACKET)", fn: closeFd(raw(unix.SYS_SOCKET, unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0))},
		{name: "socket(AF_INET,RAW)", fn: closeFd(raw(unix.SYS_SOCKET, unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_ICMP))},
		{name: "socketpair(NULL)", fn: raw(unix.SYS_SOCKETPAIR, unix.AF_UNIX, unix.SOCK_STREAM, 0, 0)},
		{name: "kill(self,0)", fn: raw(unix.SYS_KILL, pid, 0)},
		{name: "prctl(GET_DUMPABLE)", fn: raw(unix.SYS_PRCTL, unix.PR_GET_DUMPABLE, 0, 0, 0, 0)},
		{name: "prctl(CAPBSET_READ)", fn: raw(unix.SYS_PRCTL, unix.PR_CAPBSET_READ, 0, 0, 0, 0)},
		{name: "arch_prctl(GET_FS)", fn: raw(unix.SYS_ARCH_PRCTL, 0x1003, uintptr(unsafe.Pointer(&fsbase)))},
		{name: "arch_prctl(GET_CPUID)", fn: raw(unix.SYS_ARCH_PRCTL, 0x1011, 0)},
		{name: "fanotify_init(0)", fn: raw(unix.SYS_FANOTIFY_INIT, 0, 0)},
		{name: "inotify_init1(0)", fn: closeFd(raw(unix.SYS_INOTIFY_INIT1, unix.IN_CLOEXEC))},
		{name: "shmget(size0)", fn: raw(unix.SYS_SHMGET, 0, 0, 0)},
		{name: "msgget(PRIVATE)", fn: func() (uintptr, syscall.Errno) {
			r, _, e := unix.RawSyscall(unix.SYS_MSGGET, 0, unix.IPC_CREAT|0o600, 0)
			if e == 0 {
				unix.RawSyscall(unix.SYS_MSGCTL, r, unix.IPC_RMID, 0)
			}
			return r, e
		}},
		{name: "acct(NULL)", fn: raw(unix.SYS_ACCT, 0)},
		{name: "swapon(NULL)", fn: raw(unix.SYS_SWAPON, 0, 0)},
		{name: "clock_settime(-1)", fn: raw(unix.SYS_CLOCK_SETTIME, neg1, 0)},
		{name: "syslog(SIZE_BUFFER)", fn: raw(unix.SYS_SYSLOG, 10, 0, 0)},
		{name: "iopl(0)", fn: raw(unix.SYS_IOPL, 0)},
		{name: "ioperm(0,0,0)", fn: raw(unix.SYS_IOPERM, 0, 0, 0)},
		{name: "pidfd_open(self)", fn: closeFd(raw(unix.SYS_PIDFD_OPEN, pid, 0))},
		{name: "pidfd_getfd(-1)", fn: raw(unix.SYS_PIDFD_GETFD, neg1, 0, 0)},
		{name: "fsopen(NULL)", fn: raw(unix.SYS_FSOPEN, 0, 0)},
		{name: "open_tree(-1,NULL)", fn: raw(unix.SYS_OPEN_TREE, neg1, 0, 0)},
		{name: "kcmp(self,self)", fn: raw(unix.SYS_KCMP, pid, pid, 0, 0, 0)},
		{name: "process_madvise(-1)", fn: raw(unix.SYS_PROCESS_MADVISE, neg1, 0, 0, 0, 0)},
		{name: "set_mempolicy(DEFAULT)", fn: raw(unix.SYS_SET_MEMPOLICY, 0, 0, 0)},
		{name: "move_pages(0)", fn: raw(unix.SYS_MOVE_PAGES, 0, 0, 0, 0, 0, 0)},
		{name: "sched_setattr(NULL)", fn: raw(unix.SYS_SCHED_SETATTR, 0, 0, 0)},
		{name: "splice(-1)", fn: raw(unix.SYS_SPLICE, neg1, 0, neg1, 0, 0, 0), want: unix.EINVAL},
		{name: "sendfile(-1)", fn: raw(unix.SYS_SENDFILE, neg1, neg1, 0, 0), want: unix.ENOSYS},
		{name: "copy_file_range(-1)", fn: raw(unix.SYS_COPY_FILE_RANGE, neg1, 0, neg1, 0, 0, 0), want: unix.ENOSYS},
		{name: "tee(-1)", fn: raw(unix.SYS_TEE, neg1, neg1, 0, 0)},
		{name: "vmsplice(-1)", fn: raw(unix.SYS_VMSPLICE, neg1, 0, 0, 0)},
		{name: "quotactl(NULL)", fn: raw(unix.SYS_QUOTACTL, 0, 0, 0, 0)},
		{name: "uselib(NULL)", fn: raw(unix.SYS_USELIB, 0)},
		{name: "mlock(NULL,0)", fn: raw(unix.SYS_MLOCK, 0, 0)},
		{name: "mincore(NULL)", fn: raw(unix.SYS_MINCORE, 0, 0, 0)},
		{name: "landlock_create_ruleset", fn: raw(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, 1)},
		{name: "rseq(NULL)", fn: raw(unix.SYS_RSEQ, 0, 0, 0, 0)},
	}
	bad := 0
	for _, c := range cases {
		r, e := c.fn()
		want := c.want
		if want == 0 {
			want = unix.EPERM
		}
		res := "denied"
		// runc はプロファイルに無い新しい番号のシステムコールに ENOSYS を返す（これも拒否）
		if e != want && !(want == unix.EPERM && e == unix.ENOSYS) {
			res = "ALLOWED"
			bad++
		}
		en := "ok"
		if e != 0 {
			en = unix.ErrnoName(e)
			if en == "" {
				en = strconv.Itoa(int(e))
			}
		}
		fmt.Printf("%-8s %-28s errno=%-8s r=%d\n", res, c.name, en, int64(r))
	}
	fmt.Printf("deny: %d allowed\n", bad)
	if bad > 0 {
		return 1
	}
	return 0
}

func closeFd(f func() (uintptr, syscall.Errno)) func() (uintptr, syscall.Errno) {
	return func() (uintptr, syscall.Errno) {
		r, e := f()
		if e == 0 {
			unix.Close(int(r))
		}
		return r, e
	}
}

// wrappedBind は aurora の tunnel の複合 Bind と同じく、*conn.StdNetBind ではない Bind にする
// （wireguard-go は *conn.StdNetBind のときだけ AF_NETLINK で経路の変化を見張る）。
type wrappedBind struct{ conn.Bind }
