// Package tunnel は Aurora-Link のトンネル（WireGuard）をユーザー空間だけで動かす。
//
// wireguard-go の device を、gVisor の netstack（golang.zx2c4.com/wireguard/tun/netstack）の上で動かす。
// カーネルの WireGuard・/dev/net/tun・NET_ADMIN は使わないので、コンテナは権限なし（cap_drop: ALL）で動く。
// トンネルの中のアドレスはこのプロセスの中にしかなく、ホストやほかのコンテナの経路には出ない。
//
// 外側の通信路は 2 つを同時に使える（複合 Bind）：
//   - UDP（WireGuard の本来の形）。認証できないパケットには何も返さないので、外からはポートが閉じて見える。
//   - TCP（tcpbind。2 バイトの長さ＋WireGuard のパケット）。UDP を開けられない環境（OpenStack の
//     セキュリティグループが TCP だけ、など）向け。認証できない接続は AuthTimeout で切る。
//
// 接続先の書き方は "udp://host:port" / "tcp://host:port"。
//
// 補足：
//   - SetPeers は差分で当てる（変わらない相手のセッションと、相手からつないできた TCP の接続先を保つ）。
//     結果として device に載る相手は渡した一覧とちょうど同じになる。
//   - 接続先を持つ相手で、今の接続先が設定と違い、ハンドシェイクが 180 秒より古いか、相手から受け付けた
//     TCP の接続がもう切れているときは、30 秒ごとの見直しで設定の接続先に戻す。Up でも全部戻す
//     （Down で受け付けた接続は全部切れているので）。
//   - udp:// のホスト名は裏で IP に解決する（SetPeers は名前解決を待たない。解決できたら device に当てる）。
//     5 分ごとに解決し直し、解決できなかった名前は 30 秒ごとにやり直す。名前解決が遅い・返らない接続先があっても、
//     SetPeers（と、それを呼ぶ edge の反映・孤立化）は止まらない。
//   - 外した相手が使っていた TCP の接続（相手から受け付けたもの・こちらからつないだもの）は SetPeers ですぐ切る
//     （隔離・削除した相手に接続を持たせ続けない）。
//   - 宛先は解決したあとのアドレスで確かめる（tcpbind.CheckDestination）。ループバック・未指定・マルチキャスト・
//     リンクローカル（169.254.0.0/16・fe80::/10）には送らない。UDP は SetPeers と解決し直しのとき、
//     TCP は tcpbind がつなぐたびに確かめる。AllowLoopbackEndpoints はループバックだけを許す（試験だけ）。
package tunnel

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"aurora-link/internal/identity"
	"aurora-link/internal/tcpbind"
)

// Config はトンネルの設定。
type Config struct {
	PrivateKey [32]byte
	LocalIP    netip.Addr // identity.TunnelIPFromWGPub
	UDPPort    int        // 0 なら UDP を使わない
	TCPPort    int        // 0 なら TCP で待ち受けない（TCP の接続先へつなぎに行くことはできる）
	MTU        int        // 既定 1280
	// AllowLoopbackEndpoints は接続先にループバック（127.0.0.0/8・::1）を許す（試験だけ。AURORA_ALLOW_LOOPBACK_ENDPOINTS=1）
	AllowLoopbackEndpoints bool
	Logger                 *slog.Logger
	// WSListen・WSPath・WSTrustProxy は WebSocket（https の入口の後ろ）の待ち受け（tcpbind.Options の同じ名前。
	// WSListen が空なら待ち受けない。wss:// の接続先へつなぎに行くことはいつでもできる）
	WSListen     string
	WSPath       string
	WSTrustProxy func(netip.Addr) bool
}

// PeerConfig は WireGuard に載せる相手。
type PeerConfig struct {
	PublicKey [32]byte
	TunnelIP  netip.Addr // AllowedIPs はこの /128 だけ
	Endpoint  string     // "udp://host:port" / "tcp://host:port" / "wss://host[:port]/path" / ""（相手からつないでくるのを待つ）
	Keepalive int        // 秒（0 で送らない）。Endpoint がある側は 25 にする
}

// PeerStats は相手ごとの状態。
type PeerStats struct {
	PublicKey     [32]byte
	Endpoint      string // 今使っている接続先（"udp://ip:port" / "tcp://ip:port" / ""）
	LastHandshake time.Time
	RxBytes       uint64
	TxBytes       uint64
}

const (
	// MaxPeers は SetPeers に渡せる相手の数の上限。
	MaxPeers = 1024

	defaultMTU     = 1280
	minMTU         = 1280 // IPv6 の最小
	maxMTU         = 9000
	maxKeepalive   = 3600
	resolveTimeout = 5 * time.Second
	resolveWorkers = 8                // 同時に問い合わせる名前の数
	logEvery       = 30 * time.Second // device の同じ種類の誤りは 30 秒に 1 回だけログに出す
	maxLogMsg      = 512
)

// 見直しの間隔（試験で短くする）。
var (
	maintainEvery = 30 * time.Second
	resolveEvery  = 5 * time.Minute
	resolveRetry  = 30 * time.Second // 解決できなかった名前をやり直すまで
	staleAfter    = 180 * time.Second

	// lookupNetIP は名前解決（試験で差し替える）。
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, network, host)
	}
)

// testTCPOptions は試験で tcpbind の設定（AuthTimeout など）を変えるためのもの。
var testTCPOptions func(*tcpbind.Options)

// Tunnel は動いているトンネル。
type Tunnel struct {
	cfg  Config
	log  *slog.Logger
	pub  [32]byte
	dev  *device.Device
	tnet *netstack.Net
	tcp  *tcpbind.Bind

	mu    sync.Mutex // peers・names と device の相手の設定
	peers map[[32]byte]*peerState
	dirty bool // device の相手の設定が分からなくなった（次の SetPeers で丸ごと入れ替える）
	// names は udp:// のホスト名の接続先（設定の書き方のまま）ごとの解決の状態。今の相手が使うものだけ持つ
	names      map[string]*nameState
	resolveSem chan struct{}

	upMu sync.Mutex
	up   bool

	closed    atomic.Bool
	closeOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

type peerState struct {
	cfg      PeerConfig
	resolved string // device に渡した接続先（"udp://ip:port" / "tcp://host:port" / ""）
	ka       int    // device に渡した keepalive（接続先の名前を初めて解決しているあいだは 0）
}

// nameState は udp:// のホスト名の接続先 1 つの解決の状態。
type nameState struct {
	res  string    // 最後に解決できた結果（"udp://ip:port"。まだなければ ""）
	at   time.Time // 最後に解決を終えた時刻（まだなら zero）
	ok   bool      // 最後の解決が成功したか
	busy bool      // 裏で解決している
}

// due は解決し直す時か。
func (ns *nameState) due(now time.Time) bool {
	switch {
	case ns.busy:
		return false
	case ns.at.IsZero():
		return true
	case ns.ok:
		return now.Sub(ns.at) >= resolveEvery
	default:
		return now.Sub(ns.at) >= resolveRetry
	}
}

// Start はトンネルを作って上げる（相手はまだいない）。
func Start(cfg Config) (*Tunnel, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if !cfg.LocalIP.IsValid() || cfg.LocalIP.Zone() != "" || cfg.LocalIP.IsUnspecified() {
		return nil, errors.New("tunnel: bad local ip")
	}
	cfg.LocalIP = cfg.LocalIP.Unmap()
	if cfg.UDPPort < 0 || cfg.UDPPort > 65535 || cfg.TCPPort < 0 || cfg.TCPPort > 65535 {
		return nil, errors.New("tunnel: bad port")
	}
	if cfg.MTU == 0 {
		cfg.MTU = defaultMTU
	}
	if cfg.MTU < minMTU || cfg.MTU > maxMTU {
		return nil, fmt.Errorf("tunnel: mtu must be %d..%d", minMTU, maxMTU)
	}
	if cfg.PrivateKey == ([32]byte{}) {
		return nil, errors.New("tunnel: empty private key")
	}
	pub, err := identity.WGPublicKey(cfg.PrivateKey)
	if err != nil {
		return nil, err
	}

	tunDev, tnet, err := netstack.CreateNetTUN([]netip.Addr{cfg.LocalIP}, nil, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("tunnel: netstack: %w", err)
	}
	tcpOpts := tcpbind.Options{ListenPort: cfg.TCPPort, AllowLoopback: cfg.AllowLoopbackEndpoints, Logger: cfg.Logger.With("component", "tcpbind"),
		WSListen: cfg.WSListen, WSPath: cfg.WSPath, WSTrustProxy: cfg.WSTrustProxy}
	if testTCPOptions != nil {
		testTCPOptions(&tcpOpts)
	}
	tb := tcpbind.New(tcpOpts)
	cb := &compositeBind{tcp: tb, allowLoopback: cfg.AllowLoopbackEndpoints}
	if cfg.UDPPort > 0 {
		cb.udp = conn.NewStdNetBind()
		cb.udpPort = uint16(cfg.UDPPort)
	}
	// netstack は作ったときに「上がった」を知らせ、device が勝手に Up する。上げ下げはこちらで決めたいので黙らせる。
	qt := &quietTUN{Device: tunDev, events: make(chan tun.Event)}
	dev := device.NewDevice(qt, cb, newDeviceLogger(cfg.Logger))

	var uapi strings.Builder
	uapi.WriteString("private_key=")
	uapi.WriteString(hex.EncodeToString(cfg.PrivateKey[:]))
	uapi.WriteByte('\n')
	if p := listenPort(cfg); p > 0 {
		fmt.Fprintf(&uapi, "listen_port=%d\n", p)
	}
	if err := dev.IpcSet(uapi.String()); err != nil {
		dev.Close()
		return nil, errors.New("tunnel: failed to configure device")
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("tunnel: up: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{
		cfg:    cfg,
		log:    cfg.Logger,
		pub:    pub,
		dev:    dev,
		tnet:   tnet,
		tcp:    tb,
		peers:  make(map[[32]byte]*peerState),
		names:  make(map[string]*nameState),
		up:     true,
		ctx:    ctx,
		cancel: cancel,

		resolveSem: make(chan struct{}, resolveWorkers),
	}
	t.wg.Add(1)
	go t.maintain()
	return t, nil
}

func listenPort(cfg Config) int {
	if cfg.UDPPort > 0 {
		return cfg.UDPPort
	}
	return cfg.TCPPort
}

// SetPeers は相手を丸ごと入れ替える（replace_peers）。名前解決は待たない：udp:// のホスト名は前に解決できた
// 結果があればそれを使い、なければ接続先なしで載せて、裏で解決できたら device に当てる。TCP はホスト名のまま
// 渡す（tcpbind がつなぐたびに解決する）。使えない接続先はその相手の Endpoint を空にして続ける（エラーにしない、ログに出す）。
// 外した相手が今使っている TCP の接続は切る。
//
// 形の誤った相手（鍵が空・自分の鍵・重複・トンネルのアドレスの誤りや重複・接続先の書き方の誤り）は
// 載せずに飛ばし、ほかの相手は当てたうえでエラーを返す。
func (t *Tunnel) SetPeers(peers []PeerConfig) error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	if len(peers) > MaxPeers {
		return fmt.Errorf("tunnel: too many peers (%d > %d)", len(peers), MaxPeers)
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	var errs []error
	desired := make(map[[32]byte]*peerState, len(peers))
	order := make([][32]byte, 0, len(peers))
	usedIP := map[netip.Addr]bool{t.cfg.LocalIP: true}
	for i, p := range peers {
		if err := t.checkPeer(p, desired, usedIP); err != nil {
			errs = append(errs, fmt.Errorf("tunnel: peer %d: %w", i, err))
			continue
		}
		p.TunnelIP = p.TunnelIP.Unmap()
		desired[p.PublicKey] = &peerState{cfg: p}
		usedIP[p.TunnelIP] = true
		order = append(order, p.PublicKey)
	}

	// 接続先を決める（名前解決は待たない）
	now := time.Now()
	for _, k := range order {
		ps := desired[k]
		ep := ps.cfg.Endpoint
		if ep == "" {
			continue
		}
		if t.cfg.UDPPort != 0 && isHostnameUDP(ep) {
			ns := t.names[ep]
			if ns == nil {
				ns = &nameState{}
				t.names[ep] = ns
			}
			ps.resolved = ns.res
			if ns.due(now) {
				t.startResolveLocked(ep, ns)
			}
			continue
		}
		// IP の UDP と TCP は名前解決なしで決まる
		if old := t.peers[k]; old != nil && old.cfg.Endpoint == ep && old.resolved != "" {
			ps.resolved = old.resolved
			continue
		}
		if r, err := t.resolveEndpoint(t.ctx, ep); err == nil {
			ps.resolved = r
		} else {
			t.log.Warn("tunnel endpoint not usable", "endpoint", ep, "err", err)
		}
	}
	t.pruneNamesLocked(desired)

	// 外す相手が今使っている TCP の接続先（device から外したあとで切る）
	var removed []string
	for k := range t.peers {
		if _, ok := desired[k]; !ok {
			removed = append(removed, hex.EncodeToString(k[:]))
		}
	}
	var cut []string
	if len(removed) > 0 {
		cut = t.tcpEndpointsToCutLocked(desired)
	}

	// device に当てる
	var b strings.Builder
	full := t.dirty
	if full {
		b.WriteString("replace_peers=true\n")
	} else {
		for _, k := range removed {
			fmt.Fprintf(&b, "public_key=%s\nremove=true\n", k)
		}
	}
	for _, k := range order {
		ps := desired[k]
		old := t.peers[k]
		fresh := full || old == nil
		newEndpoint := ps.resolved != "" && (fresh || ps.resolved != old.resolved)
		if !fresh && ps.resolved == "" && old.resolved != "" {
			// 接続先は UAPI では消せないので、前の接続先のまま（相手からつないでくれば移る）
			ps.resolved = old.resolved
		}
		ps.ka = t.deviceKeepaliveLocked(ps)
		if fresh {
			fmt.Fprintf(&b, "public_key=%s\n", hex.EncodeToString(k[:]))
			fmt.Fprintf(&b, "replace_allowed_ips=true\nallowed_ip=%s\n", hostPrefix(ps.cfg.TunnelIP))
			fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", ps.ka)
			if newEndpoint {
				fmt.Fprintf(&b, "endpoint=%s\n", ps.resolved)
			}
			continue
		}
		var lines strings.Builder
		if old.cfg.TunnelIP != ps.cfg.TunnelIP {
			fmt.Fprintf(&lines, "replace_allowed_ips=true\nallowed_ip=%s\n", hostPrefix(ps.cfg.TunnelIP))
		}
		if old.ka != ps.ka {
			fmt.Fprintf(&lines, "persistent_keepalive_interval=%d\n", ps.ka)
		}
		if newEndpoint {
			fmt.Fprintf(&lines, "endpoint=%s\n", ps.resolved)
		}
		if lines.Len() > 0 {
			fmt.Fprintf(&b, "public_key=%s\nupdate_only=true\n", hex.EncodeToString(k[:]))
			b.WriteString(lines.String())
		}
	}
	defer t.cutTCP(cut) // 外すのに失敗しても（次の SetPeers で丸ごと入れ替える）接続は切る
	if b.Len() > 0 {
		if err := t.dev.IpcSet(b.String()); err != nil {
			t.dirty = true
			t.peers = desired
			errs = append(errs, fmt.Errorf("tunnel: configure peers: %w", err))
			return errors.Join(errs...)
		}
	}
	t.dirty = false
	t.peers = desired
	return errors.Join(errs...)
}

// tcpEndpointsToCutLocked は、外す相手（t.peers にいて desired にいない）が device で今使っている TCP の接続先のうち、
// 残る相手が使っていないもの。t.mu を持って呼ぶ。
func (t *Tunnel) tcpEndpointsToCutLocked(desired map[[32]byte]*peerState) []string {
	s, err := t.dev.IpcGet()
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	var cand []string
	for _, st := range parseStats(s) {
		if _, ok := desired[st.PublicKey]; ok {
			keep[st.Endpoint] = true
			continue
		}
		if _, ok := t.peers[st.PublicKey]; ok && tcpbind.IsEndpoint(st.Endpoint) {
			cand = append(cand, st.Endpoint)
		}
	}
	for _, ps := range desired {
		keep[ps.resolved] = true
	}
	var out []string
	for _, ep := range cand {
		if !keep[ep] {
			out = append(out, ep)
		}
	}
	return out
}

// cutTCP は TCP の接続先の接続を切る。
func (t *Tunnel) cutTCP(eps []string) {
	for _, ep := range eps {
		if n := t.tcp.Disconnect(ep); n > 0 {
			t.log.Info("tunnel: closed tcp connection of removed peer", "endpoint", ep)
		}
	}
}

// deviceKeepaliveLocked は device に渡す keepalive。接続先の名前を初めて解決しているあいだは 0 にしておき、
// 解決が終わったら設定の値にする（接続先のないまま keepalive を入れると device が送ろうとして失敗し、
// ハンドシェイクの再送の 5 秒を待つことになる。0 から変わると device はすぐ送る）。
func (t *Tunnel) deviceKeepaliveLocked(ps *peerState) int {
	if ps.resolved == "" && ps.cfg.Endpoint != "" {
		if ns := t.names[ps.cfg.Endpoint]; ns != nil && ns.busy {
			return 0
		}
	}
	return ps.cfg.Keepalive
}

// isHostnameUDP は udp:// のホスト名の接続先か（裏で名前解決するもの）。
func isHostnameUDP(ep string) bool {
	scheme, host, _, err := ParseEndpoint(ep)
	if err != nil || scheme != "udp" {
		return false
	}
	_, err = netip.ParseAddr(host)
	return err != nil
}

// pruneNamesLocked は今の相手が使わない名前の状態を消す（裏で解決中のものは終わったときに消す）。
func (t *Tunnel) pruneNamesLocked(peers map[[32]byte]*peerState) {
	used := make(map[string]bool, len(t.names))
	for _, ps := range peers {
		used[ps.cfg.Endpoint] = true
	}
	for ep, ns := range t.names {
		if !used[ep] && !ns.busy {
			delete(t.names, ep)
		}
	}
}

// startResolveLocked は名前を裏で解決し始める（t.mu を持って呼ぶ）。同時に問い合わせるのは resolveWorkers まで、
// 1 つの名前は resolveTimeout まで。終わったら finishResolve が結果を当てる。
func (t *Tunnel) startResolveLocked(ep string, ns *nameState) {
	if t.closed.Load() {
		return // Close が t.wg を待ち始めたあとに数を増やさない（Close は t.mu を取ってから closed にする）
	}
	ns.busy = true
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		select {
		case t.resolveSem <- struct{}{}:
		case <-t.ctx.Done():
			t.finishResolve(ep, ns, "", t.ctx.Err())
			return
		}
		r, err := t.resolveEndpoint(t.ctx, ep)
		<-t.resolveSem
		t.finishResolve(ep, ns, r, err)
	}()
}

// finishResolve は裏の名前解決の結果を覚え、その接続先を使う相手の接続先が変われば device に当てる。
func (t *Tunnel) finishResolve(ep string, ns *nameState, r string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ns.busy = false
	ns.at = time.Now()
	ns.ok = err == nil
	if err == nil {
		ns.res = r
	}
	if t.closed.Load() || t.ctx.Err() != nil {
		return
	}
	if err != nil {
		t.log.Warn("tunnel endpoint not usable", "endpoint", ep, "err", err)
	}
	if t.names[ep] != ns {
		return
	}
	var b strings.Builder
	used := false
	for k, ps := range t.peers {
		if ps.cfg.Endpoint != ep {
			continue
		}
		used = true
		if t.dirty {
			continue // 次の SetPeers で丸ごと入れ替える（そのとき ns.res を使う）
		}
		var lines strings.Builder
		if err == nil && ps.resolved != r {
			ps.resolved = r
			fmt.Fprintf(&lines, "endpoint=%s\n", r)
		}
		if ka := t.deviceKeepaliveLocked(ps); ka != ps.ka {
			// 初めての解決が終わった。keepalive が 0 から設定の値に変わるので、device がすぐハンドシェイクを始める
			ps.ka = ka
			fmt.Fprintf(&lines, "persistent_keepalive_interval=%d\n", ka)
		}
		if lines.Len() > 0 {
			fmt.Fprintf(&b, "public_key=%s\nupdate_only=true\n", hex.EncodeToString(k[:]))
			b.WriteString(lines.String())
		}
	}
	if !used {
		delete(t.names, ep)
		return
	}
	if b.Len() > 0 {
		if err := t.dev.IpcSet(b.String()); err != nil {
			t.dirty = true
			t.log.Warn("tunnel endpoint update failed", "err", err)
		}
	}
}

func (t *Tunnel) checkPeer(p PeerConfig, desired map[[32]byte]*peerState, usedIP map[netip.Addr]bool) error {
	if p.PublicKey == ([32]byte{}) {
		return errors.New("empty public key")
	}
	if p.PublicKey == t.pub {
		return errors.New("own public key")
	}
	if _, dup := desired[p.PublicKey]; dup {
		return errors.New("duplicate public key")
	}
	if !p.TunnelIP.IsValid() || p.TunnelIP.Zone() != "" || p.TunnelIP.IsUnspecified() || p.TunnelIP.IsMulticast() {
		return errors.New("bad tunnel ip")
	}
	if usedIP[p.TunnelIP.Unmap()] {
		return errors.New("tunnel ip collides with self or another peer")
	}
	if p.Keepalive < 0 || p.Keepalive > maxKeepalive {
		return errors.New("bad keepalive")
	}
	if p.Endpoint != "" {
		if _, _, _, err := ParseEndpoint(p.Endpoint); err != nil {
			return err
		}
	}
	return nil
}

func hostPrefix(ip netip.Addr) string {
	return netip.PrefixFrom(ip, ip.BitLen()).String()
}

// resolveEndpoint は設定の接続先を device に渡す形にする（udp:// は IP に解決する）。
func (t *Tunnel) resolveEndpoint(ctx context.Context, ep string) (string, error) {
	scheme, host, port, err := ParseEndpoint(ep)
	if err != nil {
		return "", err
	}
	allow := t.cfg.AllowLoopbackEndpoints
	if scheme == "wss" {
		// IP で書いた接続先はここで断る（ホスト名は tcpbind がつなぐたびに解決したアドレスで確かめる）
		if ip, err := netip.ParseAddr(host); err == nil {
			if err := tcpbind.CheckDestination(ip, allow); err != nil {
				return "", err
			}
		}
		e, err := tcpbind.ParseEndpoint(ep)
		if err != nil {
			return "", err
		}
		return e.DstToString(), nil
	}
	if scheme == "tcp" {
		// IP で書いた接続先はここで断る（ホスト名は tcpbind がつなぐたびに解決したアドレスで確かめる）
		if ip, err := netip.ParseAddr(host); err == nil {
			if err := tcpbind.CheckDestination(ip, allow); err != nil {
				return "", err
			}
		}
		return tcpbind.Scheme + net.JoinHostPort(host, strconv.Itoa(int(port))), nil
	}
	if t.cfg.UDPPort == 0 {
		return "", errors.New("udp is disabled on this node")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if err := tcpbind.CheckDestination(ip, allow); err != nil {
			return "", err
		}
		return "udp://" + netip.AddrPortFrom(ip, port).String(), nil
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addrs, err := lookupNetIP(ctx, "ip", host)
	if err != nil {
		return "", errors.New("name resolution failed")
	}
	var pick netip.Addr
	refused := false
	for _, a := range addrs {
		a = a.Unmap()
		if !a.IsValid() || a.Zone() != "" {
			continue
		}
		if tcpbind.CheckDestination(a, allow) != nil {
			refused = true
			continue
		}
		if a.Is4() {
			pick = a // IPv4 を先に使う（コンテナでは IPv6 の外向きがないことが多い）
			break
		}
		if !pick.IsValid() {
			pick = a
		}
	}
	if !pick.IsValid() {
		if refused {
			return "", tcpbind.ErrDestinationNotAllowed
		}
		return "", errors.New("no usable address")
	}
	return "udp://" + netip.AddrPortFrom(pick, port).String(), nil
}

// maintain は 30 秒ごとに接続先を見直す。
func (t *Tunnel) maintain() {
	defer t.wg.Done()
	tick := time.NewTicker(maintainEvery)
	defer tick.Stop()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-tick.C:
			t.refresh()
		}
	}
}

// refresh は udp:// のホスト名の解決し直しを裏で始め（5 分ごと、解決できなかったものは 30 秒ごと）、
// ハンドシェイクが古い相手・受け付けた TCP の接続が切れた相手を設定の接続先に戻す。名前解決は待たない。
func (t *Tunnel) refresh() {
	if !t.IsUp() || t.closed.Load() {
		return
	}
	stats, err := t.Stats()
	if err != nil {
		return
	}
	current := make(map[[32]byte]PeerStats, len(stats))
	for _, s := range stats {
		current[s.PublicKey] = s
	}

	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dirty {
		return
	}
	for ep, ns := range t.names {
		if ns.due(now) {
			t.startResolveLocked(ep, ns)
		}
	}
	var b strings.Builder
	for k, ps := range t.peers {
		if ps.resolved == "" {
			continue
		}
		st, ok := current[k]
		stale := !ok || st.LastHandshake.IsZero() || now.Sub(st.LastHandshake) > staleAfter
		if !stale && st.Endpoint != ps.resolved && tcpbind.IsEndpoint(st.Endpoint) {
			stale = !t.tcp.HasInbound(st.Endpoint) // 相手から受け付けた接続が切れたまま
		}
		if stale && st.Endpoint != ps.resolved {
			fmt.Fprintf(&b, "public_key=%s\nupdate_only=true\nendpoint=%s\n", hex.EncodeToString(k[:]), ps.resolved)
		}
	}
	if b.Len() > 0 {
		if err := t.dev.IpcSet(b.String()); err != nil {
			t.dirty = true
			t.log.Warn("tunnel endpoint refresh failed", "err", err)
		}
	}
}

// Down は外側のポート（UDP・TCP）を閉じ、つながっている TCP の接続も切る。相手の設定は残る。
func (t *Tunnel) Down() error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	t.upMu.Lock()
	defer t.upMu.Unlock()
	if !t.up {
		return nil
	}
	err := t.dev.Down()
	t.up = false
	return err
}

// Up は Down で閉じたポートを開け直す。
func (t *Tunnel) Up() error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	t.upMu.Lock()
	defer t.upMu.Unlock()
	if t.up {
		return nil
	}
	// Down で受け付けた TCP の接続は全部切れている。上げる前に設定の接続先へ戻しておくと、
	// keepalive のある相手へはすぐにハンドシェイクを始められる。
	t.restoreEndpoints()
	if err := t.dev.Up(); err != nil {
		return fmt.Errorf("tunnel: up: %w", err)
	}
	t.up = true
	return nil
}

// restoreEndpoints は接続先を持つ相手全員の接続先を設定のものに戻す。
func (t *Tunnel) restoreEndpoints() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dirty {
		return // 次の SetPeers で丸ごと入れ替わる
	}
	var b strings.Builder
	for k, ps := range t.peers {
		if ps.resolved != "" {
			fmt.Fprintf(&b, "public_key=%s\nupdate_only=true\nendpoint=%s\n", hex.EncodeToString(k[:]), ps.resolved)
		}
	}
	if b.Len() == 0 {
		return
	}
	if err := t.dev.IpcSet(b.String()); err != nil {
		t.dirty = true
		t.log.Warn("tunnel endpoint restore failed", "err", err)
	}
}

// IsUp は外側のポートが開いているか。
func (t *Tunnel) IsUp() bool {
	if t.closed.Load() {
		return false
	}
	t.upMu.Lock()
	defer t.upMu.Unlock()
	return t.up
}

// Ports は設定した外側の待ち受けのポート（0 は使わない）。
func (t *Tunnel) Ports() (udp, tcp int) { return t.cfg.UDPPort, t.cfg.TCPPort }

// LocalIP はトンネルの中の自分のアドレス。
func (t *Tunnel) LocalIP() netip.Addr { return t.cfg.LocalIP }

// TCPCounters は TCP の守りが働いた回数と今の接続数。
func (t *Tunnel) TCPCounters() tcpbind.Counters { return t.tcp.Counters() }

// SetDoor は TCP の待ち受けの扉（自動公開モード。Docs/AuroraLink.md 4.14.2）の関数を置く（nil で閉じる）。
// tcpbind.Bind.SetDoor をそのまま呼ぶ（Up・Down をまたいで残る）。UDP の待ち受けには扉は無い。
func (t *Tunnel) SetDoor(fn tcpbind.DoorFunc) { t.tcp.SetDoor(fn) }

// Listen はトンネルの中の自分のアドレスで TCP を待ち受ける。
func (t *Tunnel) Listen(port int) (net.Listener, error) {
	if t.closed.Load() {
		return nil, net.ErrClosed
	}
	if port <= 0 || port > 65535 {
		return nil, errors.New("tunnel: bad port")
	}
	ln, err := t.tnet.ListenTCPAddrPort(netip.AddrPortFrom(t.cfg.LocalIP, uint16(port)))
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// DialContext はトンネルの中の相手のアドレスへ TCP でつなぐ。
func (t *Tunnel) DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	if t.closed.Load() {
		return nil, net.ErrClosed
	}
	if !addr.IsValid() || addr.Port() == 0 || addr.Addr().Zone() != "" {
		return nil, errors.New("tunnel: bad address")
	}
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	if addr.Addr().Is4() != t.cfg.LocalIP.Is4() {
		return nil, errors.New("tunnel: address family mismatch")
	}
	c, err := t.tnet.DialContextTCPAddrPort(ctx, addr)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Stats は相手ごとの状態を返す（wireguard-go の IpcGet から読む）。公開鍵の順に並べる。
func (t *Tunnel) Stats() ([]PeerStats, error) {
	if t.closed.Load() {
		return nil, net.ErrClosed
	}
	s, err := t.dev.IpcGet()
	if err != nil {
		return nil, err
	}
	return parseStats(s), nil
}

func parseStats(s string) []PeerStats {
	var out []PeerStats
	var cur *PeerStats
	var sec, nsec int64
	flush := func() {
		if cur == nil {
			return
		}
		if sec != 0 || nsec != 0 {
			cur.LastHandshake = time.Unix(sec, nsec)
		}
		out = append(out, *cur)
		cur = nil
		sec, nsec = 0, 0
	}
	for line := range strings.SplitSeq(s, "\n") {
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if key == "public_key" {
			flush()
			cur = &PeerStats{}
			if b, err := hex.DecodeString(val); err == nil && len(b) == 32 {
				copy(cur.PublicKey[:], b)
			}
			continue
		}
		if cur == nil {
			continue // 自分の設定（private_key など）は読まない
		}
		switch key {
		case "endpoint":
			cur.Endpoint = endpointString(val)
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(val, 10, 64)
		case "last_handshake_time_nsec":
			nsec, _ = strconv.ParseInt(val, 10, 64)
		case "rx_bytes":
			cur.RxBytes, _ = strconv.ParseUint(val, 10, 64)
		case "tx_bytes":
			cur.TxBytes, _ = strconv.ParseUint(val, 10, 64)
		}
	}
	flush()
	slices.SortFunc(out, func(a, b PeerStats) int { return strings.Compare(string(a.PublicKey[:]), string(b.PublicKey[:])) })
	return out
}

// endpointString は device の接続先の表し方に頭を付ける（UDP の Endpoint は "ip:port" だけを返す）。
func endpointString(s string) string {
	if s == "" || tcpbind.IsEndpoint(s) {
		return s
	}
	return "udp://" + s
}

// Close はトンネルを止める。
func (t *Tunnel) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock() // 裏の名前解決を始めている途中（t.wg.Add）と競合しないように
		t.closed.Store(true)
		t.mu.Unlock()
		t.cancel()
		t.wg.Wait()
		t.dev.Close()
	})
	return nil
}

// ParseEndpoint は "udp://host:port" / "tcp://host:port" / "wss://host[:port]/path" を (scheme, host, port) に分ける。
// scheme は "udp" / "tcp" / "wss"。host は IP（ゾーンなし、IPv6 は角括弧なし）か小文字のホスト名。port は 1〜65535
// （wss の既定は 443。パスはここでは返さない）。
func ParseEndpoint(ep string) (scheme, host string, port uint16, err error) {
	if strings.HasPrefix(ep, tcpbind.WSScheme) {
		host, port, _, err = tcpbind.SplitWSEndpoint(ep)
		if err != nil {
			return "", "", 0, err
		}
		return "wss", host, port, nil
	}
	switch {
	case strings.HasPrefix(ep, "udp://"):
		scheme = "udp"
	case strings.HasPrefix(ep, tcpbind.Scheme):
		scheme = "tcp"
	default:
		return "", "", 0, errors.New("endpoint: must start with udp://, tcp:// or wss://")
	}
	host, port, err = tcpbind.SplitHostPort(ep[len("udp://"):])
	if err != nil {
		return "", "", 0, err
	}
	return scheme, host, port, nil
}

// ---- 複合 Bind（UDP ＋ TCP） ----

type compositeBind struct {
	udp     conn.Bind // nil なら UDP を使わない
	udpPort uint16
	tcp     *tcpbind.Bind
	// allowLoopback は UDP の宛先にループバックを許す（試験だけ）
	allowLoopback bool

	mu   sync.Mutex
	open bool
}

var _ conn.Bind = (*compositeBind)(nil)

// Open は UDP（あれば）と TCP を開く。待ち受けのポートは設定で決まるので引数は使わない。
func (b *compositeBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	var fns []conn.ReceiveFunc
	var port uint16
	if b.udp != nil {
		f, p, err := b.udp.Open(b.udpPort)
		if err != nil {
			return nil, 0, fmt.Errorf("udp: %w", err)
		}
		fns = append(fns, f...)
		port = p
	}
	f, p, err := b.tcp.Open(0)
	if err != nil {
		if b.udp != nil {
			_ = b.udp.Close()
		}
		return nil, 0, fmt.Errorf("tcp: %w", err)
	}
	fns = append(fns, f...)
	if port == 0 {
		port = p
	}
	b.open = true
	return fns, port, nil
}

func (b *compositeBind) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open = false
	var errU error
	if b.udp != nil {
		errU = b.udp.Close()
	}
	errT := b.tcp.Close()
	return errors.Join(errU, errT)
}

func (b *compositeBind) SetMark(mark uint32) error {
	if b.udp != nil {
		return b.udp.SetMark(mark)
	}
	return nil
}

func (b *compositeBind) Send(bufs [][]byte, ep conn.Endpoint) error {
	if te, ok := ep.(*tcpbind.Endpoint); ok {
		return b.tcp.Send(bufs, te)
	}
	if b.udp == nil {
		return conn.ErrWrongEndpointType
	}
	return b.udp.Send(bufs, ep)
}

func (b *compositeBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	scheme, host, port, err := ParseEndpoint(s)
	if err != nil {
		return nil, err
	}
	if scheme == "tcp" || scheme == "wss" {
		ep, err := tcpbind.ParseEndpoint(s)
		if err != nil {
			return nil, err
		}
		return ep, nil
	}
	if b.udp == nil {
		return nil, errors.New("udp is disabled")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil, errors.New("udp endpoint must be an ip address")
	}
	// device に渡る直前でももう一度確かめる（resolveEndpoint を通らない経路を作らない）
	if err := tcpbind.CheckDestination(ip, b.allowLoopback); err != nil {
		return nil, err
	}
	return b.udp.ParseEndpoint(netip.AddrPortFrom(ip.Unmap(), port).String())
}

func (b *compositeBind) BatchSize() int {
	n := b.tcp.BatchSize()
	if b.udp != nil {
		n = max(n, b.udp.BatchSize())
	}
	return n
}

// ---- netstack の TUN（上げ下げの知らせを止める） ----

type quietTUN struct {
	tun.Device
	events chan tun.Event
	once   sync.Once
}

func (q *quietTUN) Events() <-chan tun.Event { return q.events }

func (q *quietTUN) Close() error {
	err := q.Device.Close()
	q.once.Do(func() { close(q.events) })
	return err
}

// ---- device のログ（誤りだけ、同じ種類は間引く） ----

type deviceLog struct {
	l          *slog.Logger
	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int
}

func newDeviceLogger(l *slog.Logger) *device.Logger {
	d := &deviceLog{l: l.With("component", "wireguard"), last: map[string]time.Time{}, suppressed: map[string]int{}}
	return &device.Logger{Verbosef: device.DiscardLogf, Errorf: d.errorf}
}

func (d *deviceLog) errorf(format string, args ...any) {
	now := time.Now()
	d.mu.Lock()
	if t, ok := d.last[format]; ok && now.Sub(t) < logEvery {
		d.suppressed[format]++
		d.mu.Unlock()
		return
	}
	if len(d.last) >= 256 {
		clear(d.last)
		clear(d.suppressed)
	}
	d.last[format] = now
	n := d.suppressed[format]
	delete(d.suppressed, format)
	d.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	if len(msg) > maxLogMsg {
		msg = msg[:maxLogMsg]
	}
	d.l.Error("wireguard error", "detail", msg, "suppressed", n)
}
