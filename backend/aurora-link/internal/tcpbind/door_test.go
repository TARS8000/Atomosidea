package tcpbind

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- 扉の試験の道具 ----

// doorRaw は src（127.0.0.x）から扉へ body を 1 フレームで送り、相手が閉じるまでに読めたものを全部返す。
func doorRaw(t *testing.T, port int, src string, body []byte) []byte {
	t.Helper()
	out, err := doorRawErr(port, src, body)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// doorRawErr は doorRaw の、ほかのゴルーチンから呼べる形。
func doorRawErr(port int, src string, body []byte) ([]byte, error) {
	d := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(src)}}
	c, err := d.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("dial from %s: %w", src, err)
	}
	defer c.Close()
	if _, err := c.Write(frame(body)); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	out, err := io.ReadAll(c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return nil, fmt.Errorf("door connection not closed (read %d bytes)", len(out))
	}
	return out, nil
}

// replyBody は 1 フレームちょうどの答えの本体を取り出す（ちょうど 1 フレームでなければ失敗）。
func replyBody(t *testing.T, raw []byte) []byte {
	t.Helper()
	if len(raw) < 2 {
		t.Fatalf("no reply frame (%d bytes)", len(raw))
	}
	n := int(binary.BigEndian.Uint16(raw[:2]))
	if len(raw) != 2+n {
		t.Fatalf("reply is not exactly one frame: header %d, total %d", n, len(raw))
	}
	return raw[2:]
}

func doorEndpoint(port int) string { return "tcp://127.0.0.1:" + strconv.Itoa(port) }

const testCard = "auroracard1.eyJ0ZXN0Ijp0cnVlfQ.c2ln"

// ---- 待ち受け側 ----

// 扉の往復：受け入れ・断りがそれぞれ 1 フレームで返り、閉じられる。device には何も渡らず、認証もしない。
func TestDoorRoundTrip(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	r := startReceiver(t, b, fn, replyAuth)
	var gotRemote atomic.Value
	var stateErr atomic.Value
	b.SetDoor(func(_ context.Context, remote netip.AddrPort, card string) []byte {
		gotRemote.Store(remote)
		// 処理中の扉の接続は未認証（Pending）のままで、device から Send で書いても断られ、認証の印も付かない
		if err := checkDoorConnState(b); err != nil {
			stateErr.Store(err.Error())
		}
		if card == testCard {
			return DoorAccept("auroracard1.mine")
		}
		return DoorRefuse(DoorReasonInvalid)
	})
	ctx := context.Background()
	got, err := DoorRequest(ctx, doorEndpoint(port), DoorRequestBody(testCard), true)
	if err != nil || string(got) != "AURAauroracard1.mine" {
		t.Fatalf("accept: %q %v", got, err)
	}
	if ra, _ := gotRemote.Load().(netip.AddrPort); ra.Addr() != netip.MustParseAddr("127.0.0.1") || ra.Port() == 0 {
		t.Fatalf("remote %v", ra)
	}
	got, err = DoorRequest(ctx, doorEndpoint(port), DoorRequestBody("other card"), true)
	if e, _ := stateErr.Load().(string); e != "" {
		t.Fatal(e)
	}
	if err != nil || string(got) != "AURNinvalid" {
		t.Fatalf("refuse: %q %v", got, err)
	}
	waitFor(t, 2*time.Second, "door conns closed", func() bool { return b.Counters().Inbound == 0 })
	c := b.Counters()
	if c.DoorRequests != 2 || c.DoorAccepted != 1 || c.DoorRefused != 1 || c.DoorLimited != 0 || c.BadFrames != 0 {
		t.Fatalf("counters %+v", c)
	}
	if len(r.out) != 0 {
		t.Fatal("door frame reached the device")
	}
}

// checkDoorConnState は、受け付けた接続がちょうど 1 本の扉の接続で、未認証（pending）のままであり、
// その Endpoint への Send が断られて認証の印も付かないことを確かめる（扉の関数の中から呼ぶ）。
func checkDoorConnState(b *Bind) error {
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	s.mu.Lock()
	var doors []*tcpConn
	for c := range s.inbound {
		if c.door.Load() {
			doors = append(doors, c)
		}
	}
	pending := false
	if len(doors) == 1 {
		_, pending = s.pending[doors[0]]
	}
	s.mu.Unlock()
	if len(doors) != 1 {
		return fmt.Errorf("want 1 door conn, got %d", len(doors))
	}
	c := doors[0]
	if !pending || c.authed.Load() {
		return fmt.Errorf("door conn pending=%v authed=%v", pending, c.authed.Load())
	}
	if err := b.Send([][]byte{msg(2, 92, 0)}, c.ep); !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("send to door conn: %v", err)
	}
	if c.authed.Load() || len(c.sendq) != 0 {
		return fmt.Errorf("door conn authed=%v queued=%d after send", c.authed.Load(), len(c.sendq))
	}
	return nil
}

// 処理中の扉の接続は未認証の接続として数え、未認証の枠が溢れたら追い出される。追い出すと扉の関数の ctx が終わり、
// 同時の数の枠が戻る。
func TestDoorConnEvictedAsPending(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second, MaxPendingConns: 2})
	startReceiver(t, b, fn, nil)
	entered := make(chan struct{}, 1)
	ctxErr := make(chan error, 1)
	b.SetDoor(func(ctx context.Context, _ netip.AddrPort, _ string) []byte {
		entered <- struct{}{}
		<-ctx.Done()
		ctxErr <- ctx.Err()
		return DoorAccept("late")
	})
	done := make(chan []byte, 1)
	go func() {
		raw, err := doorRawErr(port, "127.0.0.2", DoorRequestBody(testCard))
		if err != nil {
			raw = []byte(err.Error())
		}
		done <- raw
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("door handler not called")
	}
	if c := b.Counters(); c.Pending != 1 || c.Inbound != 1 {
		t.Fatalf("door conn not pending: %+v", c)
	}
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	if len(s.doorSem) != 1 {
		t.Fatalf("door slots in use %d", len(s.doorSem))
	}
	// 未認証の接続をあと 2 本：2 本目で枠（2）が溢れ、いちばん古い扉の接続が追い出される
	_ = dialRaw(t, port)
	waitFor(t, 2*time.Second, "2 pending", func() bool { return b.Counters().Pending == 2 })
	_ = dialRaw(t, port)
	select {
	case raw := <-done:
		if len(raw) != 0 {
			t.Fatalf("evicted door conn got %q", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("door conn not evicted")
	}
	select {
	case err := <-ctxErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler ctx: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler ctx not canceled by eviction")
	}
	waitFor(t, 2*time.Second, "door slot returned", func() bool { return len(s.doorSem) == 0 })
	if c := b.Counters(); c.Evicted != 1 || c.DoorAccepted != 0 || c.Pending != 2 {
		t.Fatalf("counters %+v", c)
	}
}

// 扉が無いときは、今までと同じく形の誤りとして 0 バイトで切る。SetDoor(nil) で途中から閉じられる。
func TestDoorClosedWithoutHandler(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	r := startReceiver(t, b, fn, nil)
	if raw := doorRaw(t, port, "127.0.0.1", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("no door: got %d bytes", len(raw))
	}
	if _, err := DoorRequest(context.Background(), doorEndpoint(port), DoorRequestBody(testCard), true); !errors.Is(err, ErrDoorClosed) {
		t.Fatalf("no door: want ErrDoorClosed, got %v", err)
	}
	if c := b.Counters(); c.BadFrames != 2 || c.DoorRequests != 0 {
		t.Fatalf("counters %+v", c)
	}

	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { return DoorAccept("x") })
	if got, err := DoorRequest(context.Background(), doorEndpoint(port), DoorRequestBody(testCard), true); err != nil || string(got) != "AURAx" {
		t.Fatalf("open door: %q %v", got, err)
	}
	b.SetDoor(nil)
	if raw := doorRaw(t, port, "127.0.0.1", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("closed door: got %d bytes", len(raw))
	}
	if c := b.Counters(); c.BadFrames != 3 || c.DoorRequests != 1 {
		t.Fatalf("counters %+v", c)
	}
	if len(r.out) != 0 {
		t.Fatal("door frame reached the device")
	}
}

// 扉の依頼は最初のフレームだけ。WireGuard のフレームのあとの AURJ は形の誤りとして切る。
func TestDoorOnlyFirstFrame(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	r := startReceiver(t, b, fn, nil) // device は答えない
	var calls atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { calls.Add(1); return DoorAccept("x") })
	c := dialRaw(t, port)
	if _, err := c.Write(append(frame(msg(1, 148, 0)), frame(DoorRequestBody(testCard))...)); err != nil {
		t.Fatal(err)
	}
	if n, _ := waitClosed(t, c, 3*time.Second); n != 0 {
		t.Fatalf("got %d bytes", n)
	}
	if calls.Load() != 0 {
		t.Fatal("door handler called for a second frame")
	}
	if cn := b.Counters(); cn.BadFrames != 1 || cn.DoorRequests != 0 {
		t.Fatalf("counters %+v", cn)
	}
	if p := r.next(t, 2*time.Second); len(p.data) != 148 {
		t.Fatalf("first frame not delivered: %d", len(p.data))
	}
}

// 形の違う扉の依頼（ASCII でない・空のカード・長すぎる）は扉に渡さず、形の誤りとして 0 バイトで切る。
func TestDoorMalformedRequest(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	r := startReceiver(t, b, fn, nil)
	var calls atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { calls.Add(1); return DoorAccept("x") })
	bodies := map[string][]byte{
		"non-ascii": DoorRequestBody("card\xe3\x81\x82"),
		"control":   DoorRequestBody("card\n"),
		"nul":       DoorRequestBody("card\x00"),
		"empty":     []byte(DoorRequestPrefix),
		"oversize":  DoorRequestBody(strings.Repeat("a", MaxDoorBody-len(DoorRequestPrefix)+1)),
		"lowercase": []byte("aurj" + testCard),
	}
	for name, body := range bodies {
		if raw := doorRaw(t, port, "127.0.0.1", body); len(raw) != 0 {
			t.Fatalf("%s: got %d bytes", name, len(raw))
		}
	}
	if calls.Load() != 0 {
		t.Fatal("door handler called for a malformed request")
	}
	if c := b.Counters(); c.BadFrames != uint64(len(bodies)) || c.DoorRequests != 0 {
		t.Fatalf("counters %+v", c)
	}
	// ちょうど MaxDoorBody は通る
	if got, err := DoorRequest(context.Background(), doorEndpoint(port),
		DoorRequestBody(strings.Repeat("a", MaxDoorBody-len(DoorRequestPrefix))), true); err != nil || string(got) != "AURAx" {
		t.Fatalf("max size: %q %v", got, err)
	}
	if len(r.out) != 0 {
		t.Fatal("door frame reached the device")
	}
}

// 扉の関数の答えが形の誤り（nil・頭の誤り・長すぎる）なら、何も返さずに切る。
func TestDoorBadHandlerReply(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	replies := [][]byte{nil, []byte("XXXXcard"), DoorAccept(strings.Repeat("a", MaxDoorBody))}
	var i atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { return replies[i.Add(1)-1] })
	for range replies {
		if raw := doorRaw(t, port, "127.0.0.1", DoorRequestBody(testCard)); len(raw) != 0 {
			t.Fatalf("bad reply %d: got %d bytes", i.Load(), len(raw))
		}
	}
	if c := b.Counters(); c.DoorRequests != 3 || c.DoorAccepted != 0 || c.DoorRefused != 0 {
		t.Fatalf("counters %+v", c)
	}
}

// 送信元ごとに 10 秒に 1 回・続けて 3 回まで。超えたら何も返さずに切る。ほかの送信元は影響を受けない。
func TestDoorSourceLimit(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { return DoorAccept("x") })
	for i := 0; i < doorSourceBurst; i++ {
		if body := replyBody(t, doorRaw(t, port, "127.0.0.2", DoorRequestBody(testCard))); string(body) != "AURAx" {
			t.Fatalf("request %d: %q", i, body)
		}
	}
	if raw := doorRaw(t, port, "127.0.0.2", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("over the source limit: got %d bytes", len(raw))
	}
	if body := replyBody(t, doorRaw(t, port, "127.0.0.3", DoorRequestBody(testCard))); string(body) != "AURAx" {
		t.Fatalf("other source: %q", body)
	}
	if c := b.Counters(); c.DoorRequests != 5 || c.DoorAccepted != 4 || c.DoorLimited != 1 || c.BadFrames != 0 {
		t.Fatalf("counters %+v", c)
	}
}

// 全体の回数を超えたら、ほかの送信元からも何も返さずに切る。
func TestDoorGlobalLimit(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second, doorGlobalRate: 0.001, doorGlobalBurst: 2})
	startReceiver(t, b, fn, nil)
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { return DoorAccept("x") })
	for _, src := range []string{"127.0.0.2", "127.0.0.3"} {
		if body := replyBody(t, doorRaw(t, port, src, DoorRequestBody(testCard))); string(body) != "AURAx" {
			t.Fatalf("%s: %q", src, body)
		}
	}
	if raw := doorRaw(t, port, "127.0.0.4", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("over the global limit: got %d bytes", len(raw))
	}
	if c := b.Counters(); c.DoorLimited != 1 || c.DoorAccepted != 2 {
		t.Fatalf("counters %+v", c)
	}
}

// 回数の決まり（既定の値）を時刻を決めて確かめる。送信元ごとに断られたぶんは全体の回数を減らさない。覚える送信元は上限まで。
func TestDoorLimitsUnit(t *testing.T) {
	b := New(Options{})
	s := &session{b: b, doorRate: map[netip.Addr]*rateLimiter{},
		doorAll: &rateLimiter{rate: b.opts.doorGlobalRate, burst: float64(b.opts.doorGlobalBurst), tokens: float64(b.opts.doorGlobalBurst)}}
	now := time.Now()
	one := netip.MustParseAddr("192.0.2.1")
	for i := 0; i < doorSourceBurst; i++ {
		if !s.allowDoor(one, now) {
			t.Fatalf("source request %d refused", i)
		}
	}
	for i := 0; i < 50; i++ { // 送信元ごとに断られ続けても全体は減らない
		if s.allowDoor(one, now) {
			t.Fatal("source over the burst allowed")
		}
	}
	// 同じ時刻のまま（全体は戻らない）、ほかの送信元から残りの 20 − 3 = 17 回だけ通り、18 回目は断る。
	// 全体を先に減らす作りなら、上の 50 回で全体を使い切ってここで失敗する
	for i := 0; i < doorGlobalBurst-doorSourceBurst; i++ {
		if !s.allowDoor(netip.AddrFrom4([4]byte{198, 18, 0, byte(i)}), now) {
			t.Fatalf("global request %d refused (per-source refusals consumed the global budget)", i)
		}
	}
	if s.allowDoor(netip.MustParseAddr("198.18.1.1"), now) {
		t.Fatal("global over the burst allowed")
	}
	if s.allowDoor(one, now.Add(9*time.Second)) {
		t.Fatal("source refilled before 10 s")
	}
	if !s.allowDoor(one, now.Add(10*time.Second+time.Millisecond)) {
		t.Fatal("source not refilled after 10 s")
	}
	// 全体：続けて 20 回（10 秒たって満タンに戻ったあと、上で 1 回使った）。そのあとは 1 秒 5 回
	at := now.Add(10*time.Second + time.Millisecond)
	for i := 1; i < doorGlobalBurst; i++ {
		ip := netip.AddrFrom4([4]byte{198, 51, 100, byte(i)})
		if !s.allowDoor(ip, at) {
			t.Fatalf("global request %d refused", i)
		}
	}
	if s.allowDoor(netip.MustParseAddr("203.0.113.1"), at) {
		t.Fatal("global over the burst allowed")
	}
	if s.allowDoor(netip.MustParseAddr("203.0.113.2"), at.Add(100*time.Millisecond)) {
		t.Fatal("global refilled before 200 ms")
	}
	if !s.allowDoor(netip.MustParseAddr("203.0.113.3"), at.Add(201*time.Millisecond)) {
		t.Fatal("global not refilled after 200 ms")
	}
	// 全体で断られた依頼は、その送信元の回数を減らさない（全体が戻れば、その送信元は続けて 3 回通る）
	s.doorAll = &rateLimiter{rate: 1, burst: 1, tokens: 0, last: now}
	honest := netip.MustParseAddr("192.0.2.77")
	for i := 0; i < 10; i++ {
		if s.allowDoor(honest, now) {
			t.Fatal("global over the burst allowed")
		}
	}
	s.doorAll = &rateLimiter{rate: 1e9, burst: 1e9, tokens: 1e9}
	for i := 0; i < doorSourceBurst; i++ {
		if !s.allowDoor(honest, now) {
			t.Fatalf("source budget burned by global refusals (request %d refused)", i)
		}
	}
	if s.allowDoor(honest, now) {
		t.Fatal("source over the burst allowed after refunds")
	}
	// 覚える送信元は maxDoorEntries まで
	s.doorAll = &rateLimiter{rate: 1e9, burst: 1e9, tokens: 1e9}
	for i := 0; i < maxDoorEntries+500; i++ {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		if !s.allowDoor(ip, now) {
			t.Fatalf("first door request from %v refused", ip)
		}
		if len(s.doorRate) > maxDoorEntries {
			t.Fatalf("entries %d > %d", len(s.doorRate), maxDoorEntries)
		}
	}
	// IPv6 は /64 で数える
	s.doorRate = map[netip.Addr]*rateLimiter{}
	for i := 0; i < doorSourceBurst; i++ {
		ip := netip.MustParseAddr("2001:db8:1:2::" + strconv.Itoa(i+1))
		if !s.allowDoor(limitKey(ip), now) {
			t.Fatalf("v6 request %d refused", i)
		}
	}
	if s.allowDoor(limitKey(netip.MustParseAddr("2001:db8:1:2:ffff::9")), now) {
		t.Fatal("same /64 over the burst allowed")
	}
}

// 同時に処理するのは 8 本まで。超えたら AURN busy を返す。
func TestDoorBusy(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	release := make(chan struct{})
	var inside atomic.Int32
	b.SetDoor(func(ctx context.Context, _ netip.AddrPort, _ string) []byte {
		inside.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return DoorAccept("x")
	})
	// 送信元ごとの上限（続けて 3 回）に当たらないよう、送信元を分ける
	srcs := []string{"127.0.0.2", "127.0.0.2", "127.0.0.2", "127.0.0.3", "127.0.0.3", "127.0.0.3", "127.0.0.4", "127.0.0.4"}
	var wg sync.WaitGroup
	results := make([][]byte, len(srcs))
	errs := make([]error, len(srcs))
	for i, src := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = doorRawErr(port, src, DoorRequestBody(testCard))
		}()
	}
	waitFor(t, 3*time.Second, "8 handlers running", func() bool { return inside.Load() == maxDoorConcurrent })
	if body := replyBody(t, doorRaw(t, port, "127.0.0.5", DoorRequestBody(testCard))); string(body) != "AURNbusy" {
		t.Fatalf("over the concurrency: %q", body)
	}
	close(release)
	wg.Wait()
	for i, raw := range results {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		if body := replyBody(t, raw); string(body) != "AURAx" {
			t.Fatalf("request %d: %q", i, body)
		}
	}
	if c := b.Counters(); c.DoorRequests != 9 || c.DoorAccepted != 8 || c.DoorRefused != 1 {
		t.Fatalf("counters %+v", c)
	}
	// 枠は戻っている
	if body := replyBody(t, doorRaw(t, port, "127.0.0.5", DoorRequestBody(testCard))); string(body) != "AURAx" {
		t.Fatalf("after release: %q", body)
	}
}

// 扉の関数が時間内に戻らなければ、何も返さずに切る（ctx は終わる）。
func TestDoorHandlerTimeout(t *testing.T) {
	const limit = 200 * time.Millisecond
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second, doorTimeout: limit})
	startReceiver(t, b, fn, nil)
	ctxDone := make(chan struct{}, 1)
	b.SetDoor(func(ctx context.Context, _ netip.AddrPort, _ string) []byte {
		<-ctx.Done()
		ctxDone <- struct{}{}
		return DoorAccept("late")
	})
	start := time.Now()
	if raw := doorRaw(t, port, "127.0.0.1", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("timed out handler: got %d bytes", len(raw))
	}
	if took := time.Since(start); took > limit+2*time.Second {
		t.Fatalf("closed after %v", took)
	}
	select {
	case <-ctxDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler ctx not done")
	}
	if c := b.Counters(); c.DoorRequests != 1 || c.DoorAccepted != 0 {
		t.Fatalf("counters %+v", c)
	}
}

// 扉の関数が panic しても、何も返さずに切って続ける。
func TestDoorHandlerPanic(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	var n atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte {
		if n.Add(1) == 1 {
			panic("boom")
		}
		return DoorAccept("x")
	})
	if raw := doorRaw(t, port, "127.0.0.1", DoorRequestBody(testCard)); len(raw) != 0 {
		t.Fatalf("panicking handler: got %d bytes", len(raw))
	}
	if got, err := DoorRequest(context.Background(), doorEndpoint(port), DoorRequestBody(testCard), true); err != nil || string(got) != "AURAx" {
		t.Fatalf("after panic: %q %v", got, err)
	}
}

// 扉を開いていても、WireGuard の接続は今までどおり（ハンドシェイクが通り、device が答える）。
func TestDoorWireGuardUnaffected(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	r := startReceiver(t, b, fn, replyAuth)
	var calls atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { calls.Add(1); return DoorAccept("x") })
	c := dialRaw(t, port)
	if _, err := c.Write(frame(msg(1, 148, 7))); err != nil {
		t.Fatal(err)
	}
	if p := readFrame(t, c, 3*time.Second); len(p) != 92 || p[0] != 2 {
		t.Fatalf("handshake reply %d bytes", len(p))
	}
	if p := r.next(t, 2*time.Second); len(p.data) != 148 {
		t.Fatalf("delivered %d", len(p.data))
	}
	// 認証したあとの AURJ も形の誤り
	if _, err := c.Write(frame(DoorRequestBody(testCard))); err != nil {
		t.Fatal(err)
	}
	if n, _ := waitClosed(t, c, 3*time.Second); n != 0 {
		t.Fatalf("got %d bytes", n)
	}
	if calls.Load() != 0 {
		t.Fatal("door handler called")
	}
	if cn := b.Counters(); cn.BadFrames != 1 || cn.DoorRequests != 0 {
		t.Fatalf("counters %+v", cn)
	}
}

// Close は処理中の扉の関数の ctx を終わらせ、戻るのを待つ。
func TestDoorCloseCancelsHandler(t *testing.T) {
	b := New(Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	fns, port, err := b.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	r := startReceiver(t, b, fns[0], nil)
	entered := make(chan struct{})
	var returned atomic.Bool
	b.SetDoor(func(ctx context.Context, _ netip.AddrPort, _ string) []byte {
		close(entered)
		<-ctx.Done()
		returned.Store(true)
		return nil
	})
	done := make(chan []byte, 1)
	go func() {
		raw, err := doorRawErr(int(port), "127.0.0.1", DoorRequestBody(testCard))
		if err != nil {
			raw = []byte(err.Error())
		}
		done <- raw
	}()
	<-entered
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if !returned.Load() {
		t.Fatal("Close returned before the door handler")
	}
	<-r.errc
	if raw := <-done; len(raw) != 0 {
		t.Fatalf("got %d bytes", len(raw))
	}
}

// ---- つなぎに行く側 ----

// DoorRequest は宛先を名前の解決のあとに確かめる（ループバックは allowLoopback のときだけ）。
func TestDoorRequestDestination(t *testing.T) {
	b, fn, port := openBind(t, Options{ListenPort: -1, AuthTimeout: 10 * time.Second})
	startReceiver(t, b, fn, nil)
	var calls atomic.Int32
	b.SetDoor(func(context.Context, netip.AddrPort, string) []byte { calls.Add(1); return DoorAccept("x") })
	ctx := context.Background()
	body := DoorRequestBody(testCard)
	for _, ep := range []string{
		doorEndpoint(port),
		"tcp://localhost:" + strconv.Itoa(port),
		"tcp://[::1]:" + strconv.Itoa(port),
		"tcp://169.254.169.254:80",
		"tcp://[fe80::1]:80",
		"tcp://0.0.0.1:80",
	} {
		if _, err := DoorRequest(ctx, ep, body, false); !errors.Is(err, ErrDestinationNotAllowed) {
			t.Fatalf("%s: want ErrDestinationNotAllowed, got %v", ep, err)
		}
	}
	if calls.Load() != 0 || b.Counters().Accepted != 0 {
		t.Fatal("refused destination was connected")
	}
	// ループバックを許せばつながる（localhost は解決したアドレスで）
	if got, err := DoorRequest(ctx, "tcp://localhost:"+strconv.Itoa(port), body, true); err != nil || string(got) != "AURAx" {
		t.Fatalf("allowLoopback: %q %v", got, err)
	}
	// tcp:// でない・形の誤り・依頼の本体の誤り
	for _, ep := range []string{"udp://127.0.0.1:" + strconv.Itoa(port), "127.0.0.1:1", "tcp://bad host:1", "tcp://127.0.0.1:0"} {
		if _, err := DoorRequest(ctx, ep, body, true); err == nil {
			t.Fatalf("%s: want an error", ep)
		}
	}
	for _, bad := range [][]byte{nil, []byte("AURJ"), []byte("AURAcard"), DoorRequestBody(strings.Repeat("a", MaxDoorBody))} {
		if _, err := DoorRequest(ctx, doorEndpoint(port), bad, true); err == nil {
			t.Fatalf("body %q: want an error", bad)
		}
	}
}

// fakeDoor は 1 本ずつ受け付けて handle に渡す待ち受け（DoorRequest の誤りの試験）。
func fakeDoor(t *testing.T, handle func(c net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				handle(c)
			}()
		}
	}()
	return "tcp://" + ln.Addr().String()
}

// readRequest は依頼のフレームを 1 つ読む。
func readRequest(c net.Conn) []byte {
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return nil
	}
	p := make([]byte, binary.BigEndian.Uint16(hdr[:]))
	if _, err := io.ReadFull(c, p); err != nil {
		return nil
	}
	return p
}

func TestDoorRequestErrors(t *testing.T) {
	body := DoorRequestBody(testCard)
	bg := context.Background()

	// 読んで黙って閉じる → ErrDoorClosed
	silent := fakeDoor(t, func(c net.Conn) { readRequest(c) })
	if _, err := DoorRequest(bg, silent, body, true); !errors.Is(err, ErrDoorClosed) {
		t.Fatalf("silent close: %v", err)
	}
	// 本体の途中で閉じる → ErrDoorClosed
	partial := fakeDoor(t, func(c net.Conn) {
		readRequest(c)
		_, _ = c.Write([]byte{0, 10, 'A', 'U', 'R'})
	})
	if _, err := DoorRequest(bg, partial, body, true); !errors.Is(err, ErrDoorClosed) {
		t.Fatalf("partial reply: %v", err)
	}
	// 答えない → 期限で ErrDoorTimeout
	hold := make(chan struct{})
	defer close(hold) // fakeDoor の後始末（待ち受けのゴルーチンを待つ）より先に放す
	stuck := fakeDoor(t, func(c net.Conn) { readRequest(c); <-hold })
	ctx, cancel := context.WithTimeout(bg, 300*time.Millisecond)
	start := time.Now()
	_, err := DoorRequest(ctx, stuck, body, true)
	cancel()
	if !errors.Is(err, ErrDoorTimeout) || time.Since(start) > 2*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
	// 取り消し → context.Canceled
	ctx, cancel = context.WithCancel(bg)
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := DoorRequest(ctx, stuck, body, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	// 頭の誤り・長さ 0・長すぎる → ErrDoorBadReply
	for name, reply := range map[string][]byte{
		"prefix": frame([]byte("XXXXcard")),
		"zero":   {0, 0},
		"short":  frame([]byte("AUR")),
		"long":   frame(bytes.Repeat([]byte("A"), MaxDoorBody+1)),
	} {
		ep := fakeDoor(t, func(c net.Conn) { readRequest(c); _, _ = c.Write(reply) })
		if _, err := DoorRequest(bg, ep, body, true); !errors.Is(err, ErrDoorBadReply) {
			t.Fatalf("%s: want ErrDoorBadReply, got %v", name, err)
		}
	}
	// 正しい答えは本体を返し、依頼はそのまま届く
	var gotReq atomic.Value
	ok := fakeDoor(t, func(c net.Conn) {
		gotReq.Store(readRequest(c))
		_, _ = c.Write(frame(DoorRefuse(DoorReasonFull)))
	})
	if got, err := DoorRequest(bg, ok, body, true); err != nil || string(got) != "AURNfull" {
		t.Fatalf("refuse: %q %v", got, err)
	}
	if r, _ := gotReq.Load().([]byte); !bytes.Equal(r, body) {
		t.Fatalf("request body %q", r)
	}
	// つながらない（待ち受けが無い）→ 包んだ誤り（ErrDoorClosed ではない）
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	if _, err := DoorRequest(bg, "tcp://"+addr, body, true); err == nil || errors.Is(err, ErrDoorClosed) || errors.Is(err, ErrDoorTimeout) {
		t.Fatalf("refused connection: %v", err)
	}
}
