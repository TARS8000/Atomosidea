package edge

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"aurora-link/internal/hls"
	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// 試験用の偽物（store・monitor・トンネル・時計）と、2 つ以上のノードをつなぐ道具。

const testKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testLogger() *slog.Logger {
	if os.Getenv("EDGE_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// ---- 時計 ----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- store ----

type fakeStore struct {
	mu   sync.Mutex
	st   store.State
	fail bool // Update をすべて失敗させる
}

func newFakeStore(name string) *fakeStore {
	return &fakeStore{st: store.State{
		Version: 1,
		Settings: store.Settings{
			Enabled: true, ShareEnabled: true, NodeName: name,
			AlertPolicy: store.AlertAuto, AlertThreshold: 2, QuarantineThreshold: 100,
		},
		Peers: []store.Peer{},
	}}
}

func cloneState(s store.State) store.State {
	out := s
	out.Peers = make([]store.Peer, len(s.Peers))
	for i, p := range s.Peers {
		p.Endpoints = append([]string(nil), p.Endpoints...)
		out.Peers[i] = p
	}
	if s.PublicBlocked != nil {
		out.PublicBlocked = append([]store.BlockedNode(nil), s.PublicBlocked...)
	}
	return out
}

func (f *fakeStore) Snapshot() store.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneState(f.st)
}

func (f *fakeStore) Update(fn func(*store.State) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("fake store: write failed")
	}
	c := cloneState(f.st)
	if err := fn(&c); err != nil {
		return err
	}
	f.st = c
	return nil
}

func (f *fakeStore) Peer(nodeID string) (store.Peer, bool) {
	s := f.Snapshot()
	return findPeer(s, nodeID)
}

func (f *fakeStore) setFail(b bool) {
	f.mu.Lock()
	f.fail = b
	f.mu.Unlock()
}

// ---- monitor ----

type fakeMonitor struct {
	mu        sync.Mutex
	threshold float64
	scores    map[string]float64
	events    []monitor.Event
	reports   map[string]map[string]string
}

func newFakeMonitor(threshold float64) *fakeMonitor {
	return &fakeMonitor{threshold: threshold, scores: map[string]float64{}, reports: map[string]map[string]string{}}
}

func (m *fakeMonitor) SetThreshold(t float64) { m.mu.Lock(); m.threshold = t; m.mu.Unlock() }

func (m *fakeMonitor) Record(nodeID string, kind monitor.Kind, detail string) (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scores[nodeID] += monitor.Weights[kind]
	s := m.scores[nodeID]
	m.events = append(m.events, monitor.Event{Seq: uint64(len(m.events) + 1), NodeID: nodeID, Kind: kind, Detail: detail, Score: s})
	return s, s >= m.threshold
}

func (m *fakeMonitor) Log(nodeID string, kind monitor.Kind, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, monitor.Event{Seq: uint64(len(m.events) + 1), NodeID: nodeID, Kind: kind, Detail: detail})
}

func (m *fakeMonitor) Score(nodeID string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scores[nodeID]
}

func (m *fakeMonitor) Reset(nodeID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.scores, nodeID)
	delete(m.reports, nodeID)
}

func (m *fakeMonitor) Events(limit int) []monitor.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []monitor.Event{}
	for i := len(m.events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, m.events[i])
	}
	return out
}

func (m *fakeMonitor) AddReport(reporter, target, reason string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reports[target] == nil {
		m.reports[target] = map[string]string{}
	}
	m.reports[target][reporter] = reason
	return len(m.reports[target])
}

func (m *fakeMonitor) EventsSince(since uint64, limit int) []monitor.Event {
	all := m.Events(1 << 30)
	out := []monitor.Event{}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Seq > since && (limit <= 0 || len(out) < limit) {
			out = append(out, all[i])
		}
	}
	return out
}

func (m *fakeMonitor) RetractReport(reporter, target string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.reports[target], reporter)
}

func (m *fakeMonitor) ForgetReporter(reporter string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, by := range m.reports {
		delete(by, reporter)
	}
}

func (m *fakeMonitor) Reports(target string) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range m.reports[target] {
		out[k] = v
	}
	return out
}

// kinds は nodeID の出来事の種類（古い順）。
func (m *fakeMonitor) kinds(nodeID string) []monitor.Kind {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []monitor.Kind
	for _, e := range m.events {
		if e.NodeID == nodeID {
			out = append(out, e.Kind)
		}
	}
	return out
}

func (m *fakeMonitor) has(nodeID string, kind monitor.Kind) bool {
	for _, k := range m.kinds(nodeID) {
		if k == kind {
			return true
		}
	}
	return false
}

func (m *fakeMonitor) count(nodeID string, kind monitor.Kind) int {
	c := 0
	for _, k := range m.kinds(nodeID) {
		if k == kind {
			c++
		}
	}
	return c
}

// ---- 回数制限・トリップワイヤー ----

type fakeLimiter struct {
	mu   sync.Mutex
	deny map[string]bool
}

func (l *fakeLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.deny[key]
}

func (l *fakeLimiter) setDeny(key string, d bool) {
	l.mu.Lock()
	if l.deny == nil {
		l.deny = map[string]bool{}
	}
	l.deny[key] = d
	l.mu.Unlock()
}

type fakeTripwire struct {
	mu    sync.Mutex
	name  string
	limit int
	hits  int
}

func (t *fakeTripwire) Hit() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hits++
	return t.hits >= t.limit
}

func (t *fakeTripwire) Name() string { return t.name }

func (t *fakeTripwire) Reset() { t.mu.Lock(); t.hits = 0; t.mu.Unlock() }

func (t *fakeTripwire) count() int { t.mu.Lock(); defer t.mu.Unlock(); return t.hits }

// ---- トンネル ----

// fakeNet はトンネルのアドレス → ループバックの待ち受けの対応。接続の最初の 16 バイトで送り手のアドレスを伝える
// （本物の netstack の RemoteAddr と同じく、受け手からは送り手のトンネルのアドレスが見える）。
type fakeNet struct {
	mu   sync.Mutex
	ln   map[netip.Addr]string
	tuns map[netip.Addr]*fakeTunnel
}

func newFakeNet() *fakeNet {
	return &fakeNet{ln: map[netip.Addr]string{}, tuns: map[netip.Addr]*fakeTunnel{}}
}

// rawDial は WireGuard の確かめを通さずにつなぐ（攻撃の試験用。src は名乗るトンネルのアドレス）。
func (f *fakeNet) rawDial(ctx context.Context, src, dst netip.Addr) (net.Conn, error) {
	f.mu.Lock()
	addr, ok := f.ln[dst]
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("fakenet: no listener for %s", dst)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	a := src.As16()
	if _, err := c.Write(a[:]); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

type fakeTunnel struct {
	net      *fakeNet
	ip       netip.Addr
	mu       sync.Mutex
	up       bool
	peers    []tunnel.PeerConfig
	setCalls int
	downs    int
	ups      int
	stats    []tunnel.PeerStats
	open     bool // true なら相手の確かめをしない（偽の悪い相手用）
	door     tcpbind.DoorFunc
	doorSets int
}

func newFakeTunnel(fn *fakeNet, ip netip.Addr) *fakeTunnel {
	t := &fakeTunnel{net: fn, ip: ip, up: true}
	fn.mu.Lock()
	fn.tuns[ip] = t
	fn.mu.Unlock()
	return t
}

func (t *fakeTunnel) SetPeers(peers []tunnel.PeerConfig) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.peers = append([]tunnel.PeerConfig(nil), peers...)
	t.setCalls++
	return nil
}

// SetDoor は扉の関数を覚える（試験は doorFn で取り出して直接呼ぶ）。
func (t *fakeTunnel) SetDoor(fn tcpbind.DoorFunc) {
	t.mu.Lock()
	t.door = fn
	t.doorSets++
	t.mu.Unlock()
}

func (t *fakeTunnel) doorFn() tcpbind.DoorFunc {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.door
}

func (t *fakeTunnel) Down() error { t.mu.Lock(); t.up = false; t.downs++; t.mu.Unlock(); return nil }
func (t *fakeTunnel) Up() error   { t.mu.Lock(); t.up = true; t.ups++; t.mu.Unlock(); return nil }
func (t *fakeTunnel) IsUp() bool  { t.mu.Lock(); defer t.mu.Unlock(); return t.up }
func (t *fakeTunnel) Close() error {
	return nil
}

func (t *fakeTunnel) Stats() ([]tunnel.PeerStats, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]tunnel.PeerStats(nil), t.stats...), nil
}

func (t *fakeTunnel) hasPeer(ip netip.Addr) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open {
		return true
	}
	for _, p := range t.peers {
		if p.TunnelIP == ip {
			return true
		}
	}
	return false
}

func (t *fakeTunnel) peerIPs() []netip.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []netip.Addr
	for _, p := range t.peers {
		out = append(out, p.TunnelIP)
	}
	return out
}

func (t *fakeTunnel) Listen(port int) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	t.net.mu.Lock()
	t.net.ln[t.ip] = ln.Addr().String()
	t.net.mu.Unlock()
	return &preambleListener{Listener: ln, port: port}, nil
}

// DialContext は本物の WireGuard と同じく、自分が上がっていて相手を載せており、相手もこちらを載せているときだけつながる。
func (t *fakeTunnel) DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	if !t.IsUp() || !t.hasPeer(addr.Addr()) {
		return nil, errors.New("faketunnel: no route")
	}
	t.net.mu.Lock()
	dst := t.net.tuns[addr.Addr()]
	t.net.mu.Unlock()
	if dst == nil || !dst.IsUp() || !dst.hasPeer(t.ip) {
		return nil, errors.New("faketunnel: peer drops packets")
	}
	return t.net.rawDial(ctx, t.ip, addr.Addr())
}

type preambleListener struct {
	net.Listener
	port int
}

func (l *preambleListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		var a [16]byte
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(c, a[:]); err != nil {
			c.Close()
			continue
		}
		_ = c.SetReadDeadline(time.Time{})
		return &addrConn{Conn: c, remote: &net.TCPAddr{IP: netip.AddrFrom16(a).AsSlice(), Port: 40000}, local: &net.TCPAddr{IP: net.IPv6loopback, Port: l.port}}, nil
	}
}

type addrConn struct {
	net.Conn
	remote, local net.Addr
}

func (c *addrConn) RemoteAddr() net.Addr { return c.remote }
func (c *addrConn) LocalAddr() net.Addr  { return c.local }

// ---- 中身の検査（hls が使えなければ簡単な代わり） ----

func hlsUsable() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	ts := make([]byte, 188)
	ts[0] = 0x47
	_ = hls.CheckTSPrefix(ts)
	_, _ = hls.SniffImage([]byte{0xff, 0xd8, 0xff, 0xe0})
	_ = hls.KindForPath("playlist.m3u8")
	_, _ = hls.ValidatePlaylist([]byte("#EXTM3U\n"), hls.Master)
	return true
}

func testChecker(t *testing.T) checker {
	if hlsUsable() {
		return defaultChecker()
	}
	t.Log("hls が未実装なので試験用の簡単な検査を使う")
	return checker{
		KindForPath: func(p string) hls.PlaylistKind {
			if p == "playlist.m3u8" {
				return hls.Master
			}
			return hls.Media
		},
		ValidatePlaylist: func(b []byte, _ hls.PlaylistKind) ([]byte, error) {
			s := strings.ReplaceAll(string(b), "\r\n", "\n")
			if !strings.HasPrefix(s, "#EXTM3U\n") || strings.Contains(s, "://") || strings.Contains(s, "..") {
				return nil, hls.ErrInvalid
			}
			var out []string
			for _, l := range strings.Split(s, "\n") {
				if l != "" {
					out = append(out, l)
				}
			}
			return []byte(strings.Join(out, "\n") + "\n"), nil
		},
		CheckTSPrefix: func(b []byte) error {
			if len(b) == 0 || (len(b) < 188*3 && len(b)%188 != 0) {
				return hls.ErrInvalid
			}
			for i := 0; i < len(b); i += 188 {
				if b[i] != 0x47 {
					return hls.ErrInvalid
				}
			}
			return nil
		},
		SniffImage: func(b []byte) (string, bool) {
			switch {
			case strings.HasPrefix(string(b), "\x89PNG\r\n\x1a\n"):
				return "image/png", true
			case len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff:
				return "image/jpeg", true
			}
			return "", false
		},
	}
}

func inviteUsable() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	_ = invite.ValidateEndpoint("udp://127.0.0.1:1")
	return true
}

// testInvite は invite が使えれば実物、使えなければ ValidateEndpoint だけの代わり（Create/Parse は使えない）。
func testInvite() inviteCodec {
	if inviteUsable() {
		return defaultInviteCodec()
	}
	return inviteCodec{
		ValidateEndpoint: func(ep string) error {
			if !strings.HasPrefix(ep, "udp://") && !strings.HasPrefix(ep, "tcp://") {
				return errors.New("bad endpoint")
			}
			return nil
		},
	}
}

// ---- ノード ----

type testNode struct {
	t        *testing.T
	n        *Node
	id       *identity.Identity
	st       stateStore
	fst      *fakeStore // 偽の store のとき
	mon      watcher
	fmon     *fakeMonitor // 偽の monitor のとき
	tun      *fakeTunnel
	lim      *fakeLimiter
	trips    map[string]*fakeTripwire
	clock    *fakeClock
	dir      string
	internal *httptest.Server
	core     *fakeCore
}

type nodeOpt struct {
	name      string
	threshold float64 // 偽の monitor のしきい値（0 なら 100）
	tripwires []string
	tripLimit map[string]int
	realStore bool
	realMon   bool
	// realLimiter なら相手ごとの回数制限に本物（peerRate・peerBurst、実時間）を使う
	realLimiter     bool
	internalClients []string
	allowLoopback   bool
	loginRedirect   bool // AURORA_LOGIN_REDIRECT（ID 鯖）
	peerBytes       int64
	endpoints       []string // AURORA_PUBLIC_ENDPOINTS（nil なら udp://198.51.100.1:51820）
	seeds           []string // AURORA_PUBLIC_SEEDS
}

// fakeCore は core の export API の偽物。
type fakeCore struct {
	srv     *httptest.Server
	mu      sync.Mutex
	handler http.HandlerFunc
	reqs    []*http.Request
}

func newFakeCore(t *testing.T) *fakeCore {
	c := &fakeCore{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.reqs = append(c.reqs, r.Clone(context.Background()))
		h := c.handler
		c.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *fakeCore) set(h http.HandlerFunc) { c.mu.Lock(); c.handler = h; c.mu.Unlock() }

func (c *fakeCore) last() *http.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reqs) == 0 {
		return nil
	}
	return c.reqs[len(c.reqs)-1]
}

func newTestNode(t *testing.T, fn *fakeNet, o nodeOpt) *testNode {
	t.Helper()
	if o.name == "" {
		o.name = "node"
	}
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	core := newFakeCore(t)
	cfg := Config{
		DataDir:         dir,
		NodeName:        o.name,
		UDPPort:         51820,
		TCPPort:         7443,
		PublicEndpoints: []string{"udp://198.51.100.1:51820"},
		InternalKey:     testKey,
		CoreExportURL:   core.srv.URL,
		Version:         "test-1",
		Logger:          testLogger().With("node", o.name),
		Tripwires:       o.tripwires,

		InternalClients:        o.internalClients,
		AllowLoopbackEndpoints: o.allowLoopback,
		LoginRedirect:          o.loginRedirect,
		PeerMaxBytesPerSec:     o.peerBytes,
	}
	if o.endpoints != nil {
		cfg.PublicEndpoints = o.endpoints
	}
	cfg.PublicSeeds = o.seeds
	cfg, err = cfg.normalized()
	if err != nil {
		t.Fatal(err)
	}
	tn := &testNode{t: t, id: id, dir: dir, core: core, clock: newFakeClock(), lim: &fakeLimiter{}, trips: map[string]*fakeTripwire{}}
	if o.realStore {
		st, err := store.Open(dir, o.name)
		if err != nil {
			t.Fatal(err)
		}
		tn.st = st
	} else {
		tn.fst = newFakeStore(o.name)
		tn.st = tn.fst
	}
	if o.realMon {
		tn.mon = monitor.New(monitor.Options{Threshold: 100, Now: tn.clock.Now})
	} else {
		th := o.threshold
		if th == 0 {
			th = 100
		}
		tn.fmon = newFakeMonitor(th)
		tn.mon = tn.fmon
	}
	tn.tun = newFakeTunnel(fn, id.TunnelIP)
	trips := map[string]tripwire{}
	for _, name := range cfg.Tripwires {
		limit := map[string]int{TripwireInternalAuth: 5, TripwireCoreViolation: 3}[name]
		if l, ok := o.tripLimit[name]; ok {
			limit = l
		}
		if limit == 0 {
			continue
		}
		ft := &fakeTripwire{name: name, limit: limit}
		tn.trips[name] = ft
		trips[name] = ft
	}
	var lim limiter = tn.lim
	if o.realLimiter {
		lim = monitor.NewRateLimiter(peerRate, peerBurst)
	}
	n, err := newNode(t.Context(), nodeOptions{
		Config: cfg, Identity: id, Store: tn.st, Monitor: tn.mon, Tunnel: tn.tun, Limiter: lim,
		Tripwires: trips, Checker: testChecker(t), Invite: testInvite(), Now: tn.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	tn.n = n
	ln, err := tn.tun.Listen(443)
	if err != nil {
		t.Fatal(err)
	}
	srv := n.newPeerServer()
	go func() { _ = srv.Serve(tls.NewListener(n.peerListener(ln), n.serverTLSConfig())) }()
	n.goAsync(n.applyLoop)
	tn.internal = httptest.NewServer(http.HandlerFunc(n.serveInternal))
	t.Cleanup(func() {
		tn.internal.Close()
		_ = srv.Close()
		n.stopAsync()
		n.dropAllClients()
	})
	if err := n.applyNow(true); err != nil {
		t.Fatal(err)
	}
	return tn
}

// peerRecord は id を store に入れる形にする。
func peerRecord(id *identity.Identity, name string, eps ...string) store.Peer {
	return store.Peer{
		NodeID: id.NodeID, Name: name,
		EdPub: identity.EncodeKey(id.EdPub), WGPub: identity.EncodeKey(id.WGPub[:]),
		Endpoints: eps, Enabled: true, AllowView: true, AllowShare: true, AddedAt: 1,
	}
}

func (tn *testNode) addPeer(p store.Peer) {
	tn.t.Helper()
	if err := tn.st.Update(func(s *store.State) error {
		s.Peers = append(s.Peers, p)
		return nil
	}); err != nil {
		tn.t.Fatal(err)
	}
	if err := tn.n.applyNow(false); err != nil {
		tn.t.Fatal(err)
	}
}

func (tn *testNode) updatePeer(nodeID string, fn func(*store.Peer)) {
	tn.t.Helper()
	if err := tn.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID == nodeID {
				fn(&s.Peers[i])
			}
		}
		return nil
	}); err != nil {
		tn.t.Fatal(err)
	}
	if err := tn.n.applyNow(false); err != nil {
		tn.t.Fatal(err)
	}
}

func (tn *testNode) peer(nodeID string) store.Peer {
	tn.t.Helper()
	p, ok := tn.st.Peer(nodeID)
	if !ok {
		tn.t.Fatalf("peer %s not found", nodeID)
	}
	return p
}

// link は 2 つのノードを互いに登録する。
func link(a, b *testNode) {
	a.addPeer(peerRecord(b.id, b.n.cfg.NodeName))
	b.addPeer(peerRecord(a.id, a.n.cfg.NodeName))
}

// call は内部 API を呼ぶ。
func (tn *testNode) call(method, path, body string, key string) (*http.Response, []byte) {
	tn.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, tn.internal.URL+path, rd)
	if err != nil {
		tn.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("X-Aurora-Key", key)
	}
	resp, err := tn.internal.Client().Do(req)
	if err != nil {
		tn.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// rawInternal は内部 API に生の依頼を送る（パスをそのまま）。
func (tn *testNode) rawInternal(reqLine string, key string) int {
	tn.t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(tn.internal.URL, "http://"))
	if err != nil {
		tn.t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "%s HTTP/1.1\r\nHost: x\r\nX-Aurora-Key: %s\r\nConnection: close\r\n\r\n", reqLine, key)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		tn.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// peerRaw はトンネルの中の相手として（src のアドレス・cert の鍵で）to に生の依頼を送る。
func peerRaw(t *testing.T, fn *fakeNet, src netip.Addr, cert tls.Certificate, to *testNode, raw string) (*http.Response, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := fn.rawDial(ctx, src, to.id.TunnelIP)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	tc := tls.Client(c, &tls.Config{
		InsecureSkipVerify: true, Certificates: []tls.Certificate{cert},
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := io.WriteString(tc, raw); err != nil {
		return nil, nil, err
	}
	method, _, _ := strings.Cut(raw, " ")
	resp, err := http.ReadResponse(bufio.NewReader(tc), &http.Request{Method: method})
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp, b, err
}

func certOf(t *testing.T, id *identity.Identity) tls.Certificate {
	t.Helper()
	c, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// eventually は cond が真になるまで待つ（最大 5 秒）。
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sortedKinds(ks []monitor.Kind) string {
	s := make([]string, len(ks))
	for i, k := range ks {
		s[i] = string(k)
	}
	sort.Strings(s)
	return strings.Join(s, ",")
}

// evilPeer はこちらが登録した相手のふりをする偽のサーバー（任意の応答を返す）。
type evilPeer struct {
	id      *identity.Identity
	tun     *fakeTunnel
	srv     *http.Server
	mu      sync.Mutex
	handler http.HandlerFunc
	hits    map[string]int
}

func newEvilPeer(t *testing.T, fn *fakeNet, certID *identity.Identity) *evilPeer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if certID == nil {
		certID = id
	}
	e := &evilPeer{id: id, hits: map[string]int{}}
	e.tun = newFakeTunnel(fn, id.TunnelIP)
	e.tun.open = true
	ln, err := e.tun.Listen(443)
	if err != nil {
		t.Fatal(err)
	}
	cert := certOf(t, certID)
	e.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			e.mu.Lock()
			e.hits[r.URL.Path]++
			h := e.handler
			e.mu.Unlock()
			if h == nil {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}),
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     slog.NewLogLogger(testLogger().Handler(), slog.LevelDebug),
	}
	go func() {
		_ = e.srv.Serve(tls.NewListener(ln, &tls.Config{
			Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
			ClientAuth: tls.RequireAnyClientCert, NextProtos: []string{"http/1.1"},
		}))
	}()
	t.Cleanup(func() { _ = e.srv.Close() })
	return e
}

func (e *evilPeer) set(h http.HandlerFunc) { e.mu.Lock(); e.handler = h; e.mu.Unlock() }

func (e *evilPeer) hitCount(path string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hits[path]
}
