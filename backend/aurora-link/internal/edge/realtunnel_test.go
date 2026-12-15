package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/tunnel"
)

func tunnelUsable(t *testing.T) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	id, _ := identity.Generate()
	tun, err := tunnel.Start(tunnel.Config{PrivateKey: id.WGPriv, LocalIP: id.TunnelIP, MTU: 1280, Logger: testLogger()})
	if err != nil {
		t.Logf("tunnel.Start: %v", err)
		return false
	}
	_ = tun.Close()
	return true
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type runNode struct {
	base string
	done chan error
}

func startRun(t *testing.T, ctx context.Context, name, coreURL, transport string) *runNode {
	t.Helper()
	udp, tcp := 0, 0
	ep := ""
	if transport == "udp" {
		udp = freePort(t, "udp")
		ep = fmt.Sprintf("udp://127.0.0.1:%d", udp)
	} else {
		tcp = freePort(t, "tcp")
		ep = fmt.Sprintf("tcp://127.0.0.1:%d", tcp)
	}
	intPort := freePort(t, "tcp")
	cfg := Config{
		DataDir:           t.TempDir(),
		NodeName:          name,
		UDPPort:           udp,
		TCPPort:           tcp,
		PublicEndpoints:   []string{ep},
		InternalListen:    fmt.Sprintf("127.0.0.1:%d", intPort),
		InternalKey:       testKey,
		CoreExportURL:     coreURL,
		HeartbeatInterval: 5 * time.Second,
		Version:           "run-test",
		Logger:            testLogger().With("node", name),
		// 試験は 127.0.0.1 でつなぐ（本番の既定ではループバックの接続先には送らない）
		AllowLoopbackEndpoints: true,
	}
	rn := &runNode{base: fmt.Sprintf("http://127.0.0.1:%d", intPort), done: make(chan error, 1)}
	go func() { rn.done <- Run(ctx, cfg) }()
	eventually(t, name+" healthz", func() bool {
		resp, err := http.Get(rn.base + "/internal/v1/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	return rn
}

func (rn *runNode) call(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, rn.base+path, rd)
	req.Header.Set("X-Aurora-Key", testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestRunTwoNodesOverRealTunnel は Run を 2 つ（本物の WireGuard + netstack、ループバックの UDP）で動かし、
// 招待の交換 → hello と一覧の取り次ぎ → オンライン → 孤立の知らせ → 停止 を通す。
func TestRunTwoNodesOverRealTunnel(t *testing.T) {
	for _, transport := range []string{"udp", "tcp"} {
		t.Run(transport, func(t *testing.T) { runTwoNodes(t, transport) })
	}
}

func runTwoNodes(t *testing.T, transport string) {
	if testing.Short() {
		t.Skip("short")
	}
	requireReal(t)
	if !tunnelUsable(t) {
		t.Skip("tunnel が使えない")
	}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/export/v1/videos" && r.Header.Get("X-Aurora-Key") == testKey {
			fmt.Fprint(w, `{"videos":[{"id":"abc0123456","title":"over the tunnel","description":"","created_at":"2026-01-02T03:04:05Z","has_thumbnail":false}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer core.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := startRun(t, ctx, "A", core.URL, transport)
	b := startRun(t, ctx, "B", core.URL, transport)

	var ida, idb struct {
		Code   string `json:"code"`
		NodeID string `json:"node_id"`
	}
	st, body := a.call(t, "POST", "/internal/v1/invite", `{}`)
	if st != 200 || json.Unmarshal(body, &ida) != nil {
		t.Fatalf("A invite: %d %s", st, body)
	}
	st, body = b.call(t, "POST", "/internal/v1/invite", `{}`)
	if st != 200 || json.Unmarshal(body, &idb) != nil {
		t.Fatalf("B invite: %d %s", st, body)
	}
	if st, body := b.call(t, "POST", "/internal/v1/peers", `{"invite":"`+ida.Code+`"}`); st != 200 {
		t.Fatalf("B adds A: %d %s", st, body)
	}
	if st, body := a.call(t, "POST", "/internal/v1/peers", `{"invite":"`+idb.Code+`"}`); st != 200 {
		t.Fatalf("A adds B: %d %s", st, body)
	}

	waitFor(t, "hello over the tunnel", 30*time.Second, func() bool {
		st, _ := a.call(t, "GET", "/internal/v1/fetch/"+idb.NodeID+"/hello", "")
		return st == 200
	})
	st, body = a.call(t, "GET", "/internal/v1/fetch/"+idb.NodeID+"/videos", "")
	if st != 200 || !strings.Contains(string(body), "over the tunnel") {
		t.Fatalf("videos over the tunnel: %d %s", st, body)
	}
	waitFor(t, "A sees B online", 30*time.Second, func() bool {
		_, body := a.call(t, "GET", "/internal/v1/status", "")
		var s Status
		return json.Unmarshal(body, &s) == nil && len(s.Peers) == 1 && s.Peers[0].Online
	})

	// B が孤立 → A は B を隔離する
	if st, body := b.call(t, "POST", "/internal/v1/isolate", `{"reason":"real tunnel test"}`); st != 200 {
		t.Fatalf("isolate: %d %s", st, body)
	}
	_, body = a.call(t, "GET", "/internal/v1/status", "")
	var s Status
	if json.Unmarshal(body, &s) != nil || len(s.Peers) != 1 || !s.Peers[0].Quarantined ||
		!strings.Contains(s.Peers[0].QuarantineReason, "real tunnel test") {
		t.Fatalf("A did not quarantine B: %s", body)
	}

	cancel()
	for _, rn := range []*runNode{a, b} {
		select {
		case err := <-rn.done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("Run did not stop")
		}
	}
}
