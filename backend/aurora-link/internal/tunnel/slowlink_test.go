package tunnel

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// 遅くて遠い回線（往復 200 ms・数 Mbps。2026-12-16 にノート PC と Deskmini の間で測った値）の上で、
// TCP のトンネルの中の TCP がどれだけ運べるかを測る。普段の go test では動かさない
// （AURORA_SLOWLINK=1 のときだけ。時間がかかる）。
//
// 回線は TCP の中継で真似る：読んだぶんを帯域の上限で通し、片道の遅延だけ遅らせて書く。
// 中継の中の行き先が詰まると読むのを止める（外側の TCP の送信側に押し戻す）。
type slowLink struct {
	rate  float64       // バイト/秒
	delay time.Duration // 片道
}

func (l slowLink) pipe(dst, src net.Conn) {
	type chunk struct {
		b  []byte
		at time.Time
	}
	q := make(chan chunk, 64)
	go func() {
		defer close(q)
		next := time.Now()
		for {
			buf := make([]byte, 4096)
			n, err := src.Read(buf)
			if n > 0 {
				// 帯域：この塊を送り終える時刻まで待つ
				now := time.Now()
				if next.Before(now) {
					next = now
				}
				next = next.Add(time.Duration(float64(n) / l.rate * float64(time.Second)))
				time.Sleep(time.Until(next))
				q <- chunk{buf[:n], time.Now().Add(l.delay)}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range q {
		time.Sleep(time.Until(c.at))
		if _, err := dst.Write(c.b); err != nil {
			break
		}
	}
	_ = dst.Close()
	_ = src.Close()
}

// proxy は 127.0.0.1 の空いているポートで受け、to へ遅い回線でつなぐ。
func (l slowLink) proxy(t *testing.T, to string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
			u, err := net.Dial("tcp", to)
			if err != nil {
				_ = c.Close()
				continue
			}
			go l.pipe(u, c)
			go l.pipe(c, u)
		}
	}()
	return ln.Addr().String()
}

func envFloat(name string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil && v > 0 {
		return v
	}
	return def
}

func TestSlowLinkThroughput(t *testing.T) {
	if os.Getenv("AURORA_SLOWLINK") != "1" {
		t.Skip("AURORA_SLOWLINK=1 のときだけ")
	}
	link := slowLink{
		rate:  envFloat("SLOWLINK_RATE", 400<<10),
		delay: time.Duration(envFloat("SLOWLINK_DELAY_MS", 100)) * time.Millisecond,
	}
	size := int(envFloat("SLOWLINK_BYTES", 4<<20))
	body := make([]byte, size)

	// 直の TCP（中継だけ）で比べる相手
	{
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write(body)
			_ = c.Close()
		}()
		c, err := net.Dial("tcp", link.proxy(t, ln.Addr().String()))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		n, _ := io.Copy(io.Discard, c)
		d := time.Since(start)
		t.Logf("raw TCP over link: %d bytes in %v = %.0f KB/s", n, d.Round(time.Millisecond), float64(n)/d.Seconds()/1024)
	}

	// トンネル：b（ノート PC）が a（VM）へ遅い回線でつなぎに行き、a から b へ body を送る
	a := startNode(t, false, true)
	b := startNode(t, false, false)
	ep := "tcp://" + link.proxy(t, "127.0.0.1:"+strconv.Itoa(a.tcp))
	setPeers(t, a, b.peer("", 0))
	setPeers(t, b, a.peer(ep, 25))
	serve(t, a)
	mustGet(t, b, a, 30*time.Second)

	ln, err := a.tun.Listen(81)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	var wg sync.WaitGroup
	streams := int(envFloat("SLOWLINK_STREAMS", 1))
	start := time.Now()
	var mu sync.Mutex
	var total int64
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return b.tun.DialContext(ctx, netip.MustParseAddrPort(addr))
				},
			}}
			resp, err := c.Get("http://" + netip.AddrPortFrom(a.id.TunnelIP, 81).String() + "/")
			if err != nil {
				t.Error(err)
				return
			}
			n, err := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	d := time.Since(start)
	st, _ := statsFor(t, a, b.id.WGPub)
	t.Logf("tunnel over link (%d streams): %d bytes in %v = %.0f KB/s; a tx %d bytes (%.2fx of payload)",
		streams, total, d.Round(time.Millisecond), float64(total)/d.Seconds()/1024, st.TxBytes, float64(st.TxBytes)/float64(max(total, 1)))
}
