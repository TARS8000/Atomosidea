package edge

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tunnel"
)

// 時間と数の上限。
const (
	peerRate        = 50  // 相手ごとの 1 秒あたりの依頼
	peerBurst       = 200 // 相手ごとの溜められる依頼
	peerConcurrency = 16  // 相手ごとの同時の依頼

	keepaliveSeconds = 25

	onlineHandshake = 180 * time.Second
	onlineHeartbeat = 90 * time.Second

	resolveInterval     = 5 * time.Minute  // UDP の接続先（ホスト名）を解決し直す間隔
	maintenanceInterval = 30 * time.Second // 接続先の切り替えなど
	filePollInterval    = 2 * time.Second  // isolate.request / release.request を見る間隔
	applyRetry          = 10 * time.Second

	// 相手の接続先が複数あるとき、ハンドシェイクがこれより古ければ次の接続先を試す。
	failoverStale = 200 * time.Second
	failoverDwell = 90 * time.Second

	reportWindow = 24 * time.Hour

	shutdownTimeout = 5 * time.Second
)

// nodeOptions は Node の部品（Run が実物を、試験が偽物を入れる）。
type nodeOptions struct {
	Config    Config // normalized 済み
	Identity  *identity.Identity
	Store     stateStore
	Monitor   watcher
	Tunnel    tunnelDev
	Limiter   limiter
	Tripwires map[string]tripwire // 有効なもの（internal_auth / core_violation）だけ
	Checker   checker
	Invite    inviteCodec
	Now       func() time.Time
	// SignalLimiter は相手ごとの心拍・孤立の知らせの回数制限（nil なら signalRate・signalBurst の実物）
	SignalLimiter limiter
	// DoorDial は相手の扉に依頼を送る（自動公開モード。nil なら扉につなぎに行けない）
	DoorDial doorDialer
}

// Node は動いている edge。
type Node struct {
	cfg      Config
	log      *slog.Logger
	id       *identity.Identity
	cert     tls.Certificate
	st       stateStore
	mon      watcher
	tun      tunnelDev
	rl       limiter
	trips    map[string]tripwire
	fileTrip bool
	chk      checker
	inv      inviteCodec
	now      func() time.Time
	coreURL  *url.URL
	coreHTTP *http.Client

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	asyncMu sync.Mutex
	closing bool

	// トンネルへの反映
	applyMu sync.Mutex
	kickCh  chan struct{}
	applied appliedState

	// 自分の孤立
	isoMu         sync.Mutex
	relMu         sync.Mutex
	forceIsolated atomic.Bool // 状態を保存できなくても孤立を続けるための印（閉じる側に倒す）

	// 同時の数・回数（limits.go）
	inBuf      *slotPool                      // 相手から受けた依頼の、本文を溜める取り次ぎ（JSON・再生リスト）
	outBuf     *slotPool                      // 相手へ送る依頼の、本文を溜める取り次ぎ
	fetchPool  *slotPool                      // 内部 API の取り次ぎ（相手ごと・全体）
	ctrlSem    chan struct{}                  // 内部 API の管理の依頼
	outInfl    *slotPool                      // 相手ごとの送っている依頼（全体の枠は fetchPool が持つ）
	outRL      *monitor.RateLimiter           // 相手ごとの送る回数（アプリのファイルは appRateReserve 回分を残して使う）
	sigRL      limiter                        // 相手ごとの知らせの回数
	loginRL    map[protocol.LoginKind]limiter // 共通ログインの口ごとの回数（相手ごと。login.go。n.mu）
	mediaPool  *slotPool                      // 相手から受けた動画の依頼（相手ごと）
	outMedia   *slotPool                      // 相手へ送る動画の依頼（相手ごと）
	appPool    *slotPool                      // 相手から受けたアプリのファイルの依頼（相手ごと）
	outApps    *slotPool                      // 相手へ送るアプリのファイルの依頼（相手ごと）
	budget     *apps.Budget                   // 取り込む側の 1 アプリの予算（4.13.5）
	clients4in *clientGuard                   // 内部 API の接続元
	connRL     limiter                        // トンネルの中の接続の作り方（相手のアドレスごと）
	conns      sync.Map                       // net.Conn → *connTrack（読めない依頼を数える）
	quarMu     sync.Mutex                     // 隔離と解除を順に（解除の直後に古い点数で隔離し直さない）

	mu          sync.Mutex
	rt          map[string]*peerRuntime
	clients     map[string]*peerClient
	sems        map[string]chan struct{}
	memQuar     map[string]string // 保存に失敗した隔離（ノード ID → 理由）
	reportedUs  map[string]reportedUs
	usLogged    map[string]time.Time            // 知らせてきた鯖 → reported_us を最後に記録した時刻（知らせが消えても残す）
	seenReports map[string]map[string]time.Time // 知らせてきた鯖 → 対象 → peer_report を記録した時刻
	votes       map[string]map[string]bool      // 知らせてきた鯖 → 今数えている対象（心拍から消えたら取り下げる）
	relGen      map[string]uint64               // 相手ごとの解除の回数（隔離の判断のあとに解除されたかを見る）
	cooldown    map[string]time.Time            // 相手が 429 と Retry-After を返した：この時刻まで送らない
	downAt      map[string]time.Time            // 相手に届かなかった時刻
	pacers      map[string]*bytePacer
	isoHashMem  string // 保存できなかったときの解除コードの SHA-256
	relFails    int
	relLocked   time.Time
	tipCache    map[string]netip.Addr

	// 自動公開モード（public.go。Docs/AuroraLink.md 4.14）
	started      time.Time            // この edge が動き始めた時刻（掃除の「動いてから 24 時間」）
	doorDial     doorDialer           // 相手の扉に依頼を送る
	doorOpen     atomic.Bool          // tunnel に扉の関数を置いているか（applyLocked が applyMu の中で替える）
	doorOpenedAt time.Time            // 最後に扉を開けた時刻（n.mu。掃除・追い出しの時間は扉が閉じていたあいだを数えない）
	card         cardCache            // 自分の公開カード
	pruned       map[string]time.Time // 掃除で消したノード ID → 消した時刻（n.mu。紹介では publicPrunedMemory のあいだ足さない）
	lastExchange atomic.Int64         // 最後に紹介の回りを終えた時刻（Unix 秒）
	seedKick     chan struct{}        // 扉を開けた（起動・ON にした）：種の回りを publicSeedDelay 後に
	pexKick      chan struct{}        // 同じく紹介の回りを publicPEXDelay 後に
}

// peerRuntime は相手ごとの保存しない状態。
type peerRuntime struct {
	lastHBSent    time.Time
	lastHBRecv    time.Time
	remoteStatus  string
	remoteVersion string
	// remoteApps は相手が最後の心拍・hello で「この鯖にアプリを見せている」と知らせてきたか（4.13.1。メモリだけ）
	remoteApps bool
	// remoteTeams は相手が最後の心拍・hello で「この鯖にチームを見せている」と知らせてきたか（4.15.1。メモリだけ）
	remoteTeams bool
	// remotePublic は相手が最後の心拍・hello で「自動公開モードだ」と知らせてきたか（4.14.5。メモリだけ）
	remotePublic bool
	// remoteMusic は相手が最後の心拍・hello で「音楽の口を持ち、この鯖に音楽を見せている」と知らせてきたか（4.16.1。メモリだけ）
	remoteMusic bool
	// remoteLogin は相手が最後の心拍・hello で「この鯖とのログイン共有をオンにしている」と知らせてきたか（表示だけ。メモリだけ）
	remoteLogin bool
	// remoteLoginMove は相手が最後の心拍・hello で「引っ越しの形を知っている」と名乗ったか（Docs/AuroraLoginMove.md 6.6。メモリだけ）。
	// false の相手には引っ越しの項目・口（purpose・to_sub・login/moves）を送らず、応答から新しい項目を落とす
	remoteLoginMove bool
	// remoteLoginClose は相手が最後の心拍・hello で「閉鎖の予告の形を知っている」と名乗ったか（Docs/AuroraLoginMove.md 6.4。メモリだけ）。
	// false の相手には、許可の確かめの応答から closing_at を落とす
	remoteLoginClose bool
	// remoteLoginMultiHome は相手が最後の心拍・hello で「ホームを増やすの形を知っている」と名乗ったか
	// （Docs/AuroraLoginMultiHome.md 7.7。メモリだけ）。false の相手には増やすの項目・口（add_home・login/homes）を送らず、
	// 応答からホームの証明・増やす予約の知らせを落とし、理由 left を revoked にする
	remoteLoginMultiHome bool
	// remoteLoginName は相手が最後の心拍・hello で「許可の確かめの name を知っている」と名乗ったか
	// （Docs/AuroraLoginIdServer.md 1.6。メモリだけ）。false の相手には、許可の確かめの応答から name を落とす
	remoteLoginName bool
	// remoteLoginRedirect は相手が最後の心拍・hello で「ID 鯖のログイン画面へ飛んで戻る形を知っている」と名乗ったか
	// （Docs/AuroraLoginIdServer.md 1.5。メモリだけ）。auth-service に見せるだけで、edge は中継の形を変えない
	remoteLoginRedirect bool
	// card は相手の公開カード（確かめたもの。紹介で相手に渡す。メモリだけ）と、その期限（Unix 秒）
	card    string
	cardExp int64
	// lastOnline はこの edge が最後にこの相手をオンラインと見た時刻（自動の相手の掃除。4.14.7）
	lastOnline time.Time
	epIdx      int
	epSince    time.Time
}

// reportedUs は「この鯖を隔離した」と知らせてきた相手の知らせ。
type reportedUs struct {
	Reason string
	At     int64
	Seen   time.Time
	Logged time.Time // 最後に出来事として記録した時刻（Node.usLogged と同じ。知らせが消えても usLogged に残る）
}

type appliedState struct {
	valid bool
	up    bool
	peers []tunnel.PeerConfig
}

func newNode(ctx context.Context, o nodeOptions) (*Node, error) {
	if o.Identity == nil || o.Store == nil || o.Monitor == nil || o.Tunnel == nil || o.Limiter == nil {
		return nil, errors.New("edge: missing component")
	}
	cert, err := o.Identity.TLSCertificate()
	if err != nil {
		return nil, fmt.Errorf("edge: tls certificate: %w", err)
	}
	coreURL, err := parseCoreURL(o.Config.CoreExportURL)
	if err != nil {
		return nil, err
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	log := o.Config.Logger
	if log == nil {
		log = slog.Default()
	}
	nctx, cancel := context.WithCancel(ctx)
	n := &Node{
		cfg:         o.Config,
		log:         log,
		id:          o.Identity,
		cert:        cert,
		st:          o.Store,
		mon:         o.Monitor,
		tun:         o.Tunnel,
		rl:          o.Limiter,
		trips:       o.Tripwires,
		fileTrip:    slices.Contains(o.Config.Tripwires, TripwireFile),
		chk:         o.Checker,
		inv:         o.Invite,
		now:         now,
		coreURL:     coreURL,
		coreHTTP:    newCoreClient(),
		ctx:         nctx,
		cancel:      cancel,
		kickCh:      make(chan struct{}, 1),
		inBuf:       newSlotPool(maxBufferedRelays, maxBufferedPerPeer),
		outBuf:      newSlotPool(maxBufferedRelays, maxBufferedPerPeer),
		fetchPool:   newSlotPool(maxInternalInflight, maxFetchPerPeer),
		ctrlSem:     make(chan struct{}, maxControlInflight),
		outInfl:     newSlotPool(maxInternalInflight, outInflight),
		outRL:       monitor.NewRateLimiter(outRate, outBurst),
		sigRL:       o.SignalLimiter,
		mediaPool:   newSlotPool(maxInternalInflight, peerMediaConcurrency),
		outMedia:    newSlotPool(maxInternalInflight, outMediaInflight),
		appPool:     newSlotPool(maxInternalInflight, peerAppConcurrency),
		outApps:     newSlotPool(maxInternalInflight, outAppsInflight),
		budget:      apps.NewBudget(apps.BudgetOptions{Now: now}),
		clients4in:  newClientGuard(o.Config.InternalClients),
		connRL:      monitor.NewRateLimiter(connRate, connBurst),
		rt:          map[string]*peerRuntime{},
		clients:     map[string]*peerClient{},
		sems:        map[string]chan struct{}{},
		memQuar:     map[string]string{},
		reportedUs:  map[string]reportedUs{},
		usLogged:    map[string]time.Time{},
		seenReports: map[string]map[string]time.Time{},
		votes:       map[string]map[string]bool{},
		relGen:      map[string]uint64{},
		cooldown:    map[string]time.Time{},
		downAt:      map[string]time.Time{},
		pacers:      map[string]*bytePacer{},
		tipCache:    map[string]netip.Addr{},
		started:     now(),
		doorDial:    o.DoorDial,
		pruned:      map[string]time.Time{},
		seedKick:    make(chan struct{}, 1),
		pexKick:     make(chan struct{}, 1),
	}
	if n.sigRL == nil {
		n.sigRL = monitor.NewRateLimiter(signalRate, signalBurst)
	}
	if n.trips == nil {
		n.trips = map[string]tripwire{}
	}
	return n, nil
}

// serve は待ち受けと定期の仕事を始め、ctx が終わるか待ち受けが止まるまで待つ。
func (n *Node) serve(peerLn, intLn net.Listener) error {
	n.logStartup()
	if err := n.applyNow(true); err != nil {
		snap := n.st.Snapshot()
		if !snap.Settings.Enabled || n.isIsolated(snap) {
			// 止めておくべきトンネルを止められないなら、動き続けない（閉じる側に倒す）
			peerLn.Close()
			intLn.Close()
			n.stopAsync()
			return fmt.Errorf("edge: could not bring tunnel down: %w", err)
		}
		n.log.Error("tunnel apply failed", "err", err)
		n.kick()
	}
	n.remindIsolation()

	peerSrv := n.newPeerServer()
	intSrv := n.newInternalServer()
	errCh := make(chan error, 2)
	go func() {
		errCh <- serveErr("peer", peerSrv.Serve(tls.NewListener(n.peerListener(peerLn), n.serverTLSConfig())))
	}()
	go func() { errCh <- serveErr("internal", intSrv.Serve(intLn)) }()
	n.startLoops()

	var err error
	select {
	case <-n.ctx.Done():
	case err = <-errCh:
		n.log.Error("listener stopped", "err", err)
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	_ = peerSrv.Shutdown(sctx)
	_ = intSrv.Shutdown(sctx)
	n.stopAsync()
	n.dropAllClients()
	n.log.Info("aurora-edge stopped")
	return err
}

// stopAsync は ctx を終わらせ、goAsync で始めた仕事をすべて待つ。
func (n *Node) stopAsync() {
	n.asyncMu.Lock()
	n.closing = true
	n.asyncMu.Unlock()
	n.cancel()
	n.wg.Wait()
}

func serveErr(name string, err error) error {
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("edge: %s server: %w", name, err)
}

func (n *Node) logStartup() {
	snap := n.st.Snapshot()
	n.log.Info("aurora-edge starting",
		"version", n.cfg.Version,
		"node_id", identity.FormatNodeID(n.id.NodeID),
		"node_name", snap.Settings.NodeName,
		"tunnel_ip", n.id.TunnelIP.String(),
		"wg_public_key", identity.EncodeKey(n.id.WGPub[:]),
		"endpoints", n.cfg.PublicEndpoints,
		"udp_port", n.cfg.UDPPort,
		"tcp_port", n.cfg.TCPPort,
		"login_redirect", n.cfg.LoginRedirect,
		"internal_listen", n.cfg.InternalListen,
		"tripwires", n.cfg.Tripwires,
		"enabled", snap.Settings.Enabled,
		"isolated", n.isIsolated(snap),
		"peers", len(snap.Peers),
	)
	if n.cfg.UDPPort == 0 && n.cfg.TCPPort == 0 {
		n.log.Warn("both UDP and TCP ports are 0: other nodes cannot connect to this node (outgoing tcp:// only)")
	}
	if n.cfg.AllowLoopbackEndpoints {
		n.log.Warn("AURORA_ALLOW_LOOPBACK_ENDPOINTS=1: peer endpoints may point at loopback addresses (tests only; do not use in production)")
	}
	if len(n.cfg.InternalClients) == 0 {
		n.log.Warn("AURORA_INTERNAL_CLIENTS is empty: any host that reaches the internal API can count toward the internal_auth tripwire (set it to aurora-core)")
	}
	if n.cfg.WSListen != "" && len(n.cfg.WSTrustedProxies) == 0 {
		n.log.Warn("AURORA_WS_LISTEN is set but AURORA_WS_TRUSTED_PROXIES is empty: behind a proxy every peer shares one source address for the per-address connection limits (set it to the proxy, e.g. frontend)")
	}
}

// goAsync は ctx に結びついた仕事を別の goroutine で動かす（serve の終わりで待つ）。止め始めたあとは動かさない。
func (n *Node) goAsync(fn func(ctx context.Context)) {
	n.asyncMu.Lock()
	defer n.asyncMu.Unlock()
	if n.closing || n.ctx.Err() != nil {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		fn(n.ctx)
	}()
}

func (n *Node) startLoops() {
	n.goAsync(n.applyLoop)
	n.goAsync(n.heartbeatLoop)
	n.goAsync(n.filePollLoop)
	n.goAsync(n.maintenanceLoop)
	n.goAsync(n.seedLoop)
	n.goAsync(n.exchangeLoop)
}

// kick はトンネルへの反映を頼む（待たない）。
func (n *Node) kick() {
	select {
	case n.kickCh <- struct{}{}:
	default:
	}
}

func (n *Node) applyLoop(ctx context.Context) {
	resolve := time.NewTicker(resolveInterval)
	defer resolve.Stop()
	retry := time.NewTimer(time.Hour)
	retry.Stop()
	defer retry.Stop()
	backoff := applyRetry
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-n.kickCh:
			err = n.applyNow(false)
		case <-resolve.C:
			err = n.applyNow(n.needsResolve())
		case <-retry.C:
			err = n.applyNow(true)
		}
		if err == nil {
			backoff = applyRetry
			continue
		}
		n.log.Error("tunnel apply failed", "err", err, "retry_in", backoff.String())
		retry.Reset(backoff)
		backoff = min(backoff*2, resolveInterval)
	}
}

func (n *Node) heartbeatLoop(ctx context.Context) {
	first := time.NewTimer(3 * time.Second)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	n.sendHeartbeats(ctx)
	t := time.NewTicker(n.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.sendHeartbeats(ctx)
		}
	}
}

func (n *Node) filePollLoop(ctx context.Context) {
	t := time.NewTicker(filePollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.pollRequestFiles()
		}
	}
}

func (n *Node) maintenanceLoop(ctx context.Context) {
	t := time.NewTicker(maintenanceInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.maintain()
		}
	}
}

// isIsolated は自分が孤立中か（保存した状態か、保存に失敗したときの印）。
func (n *Node) isIsolated(snap store.State) bool {
	return snap.Isolation.Isolated || n.forceIsolated.Load()
}

// peerActive は相手が有効・未隔離か（保存に失敗した隔離も見る）。自動の相手（4.14）は自動公開モードが ON の
// あいだだけ（OFF にすると WireGuard から外し、依頼にも答えず、こちらからも送らない。消さないので ON に戻せばまた載る）。
// 相手とやりとりしてよいか（WireGuard に載せる・mTLS を受ける・心拍・取り次ぎ・知らせの票）はすべてこれで決める。
func (n *Node) peerActive(snap store.State, p store.Peer) bool {
	if !p.Active() {
		return false
	}
	if p.IsPublic() && !snap.Settings.PublicMode {
		return false
	}
	n.mu.Lock()
	_, q := n.memQuar[p.NodeID]
	n.mu.Unlock()
	return !q
}

// appShared は相手 p にこの鯖のゲーム（app=game）・静的サイト（app=site）を見せるか（4.13.1・4.17）：全体が有効・
// 孤立していない・相手が有効で未隔離・そのジャンルを公開している（apps_share_enabled・sites_share_enabled）・
// その相手の「アプリを見せる」（allow_apps_share）。
func (n *Node) appShared(snap store.State, p store.Peer, app string) bool {
	genre := snap.Settings.AppsShareEnabled
	if app == protocol.AppSite {
		genre = snap.Settings.SitesShared()
	}
	return genre && snap.Settings.Enabled && !n.isIsolated(snap) && n.peerActive(snap, p) && p.AllowAppsShare
}

// appsShared は相手 p にゲームか静的サイトのどちらかを見せるか（hello・心拍の apps）。
func (n *Node) appsShared(snap store.State, p store.Peer) bool {
	return n.appShared(snap, p, protocol.AppGame) || n.appShared(snap, p, protocol.AppSite)
}

// appsViewable はこの鯖の利用者が相手 p のゲーム・静的サイトを見てよいか（edge の側の条件。4.13.1）：全体が有効・
// 孤立していない・相手が有効で未隔離・全体の「見る」（apps_view_enabled）・その相手の「アプリを見る」（allow_apps_view）・
// 相手が見せていると知らせてきた（remote_apps）。AURORA_APPS_ORIGIN があることは core が見る。
func (n *Node) appsViewable(snap store.State, p store.Peer) bool {
	if !snap.Settings.Enabled || n.isIsolated(snap) || !n.peerActive(snap, p) || !snap.Settings.AppsViewEnabled || !p.AllowAppsView {
		return false
	}
	return n.remoteApps(p.NodeID)
}

// remoteApps は相手が最後に「この鯖にアプリを見せている」と知らせてきたか。
func (n *Node) remoteApps(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteApps
}

// setRemoteApps は相手の remote_apps を置き換える（心拍・hello を受けたとき、隔離・無効にしたとき）。
func (n *Node) setRemoteApps(nodeID string, v bool) {
	n.mu.Lock()
	n.rtLocked(nodeID).remoteApps = v
	n.mu.Unlock()
}

// teamsShared は相手 p にこの鯖の公開チームを見せるか（4.15.1）：全体が有効・孤立していない・相手が有効で未隔離・
// 全体の「見せる」（teams_share_enabled）・その相手の「チームを見せる」（allow_teams_share）。動画・アプリとは独立。
func (n *Node) teamsShared(snap store.State, p store.Peer) bool {
	return snap.Settings.Enabled && !n.isIsolated(snap) && n.peerActive(snap, p) &&
		snap.Settings.TeamsShareEnabled && p.AllowTeamsShare
}

// teamsViewable はこの鯖の利用者が相手 p の公開チームを見てよいか（edge の側の条件。4.15.1）：全体が有効・
// 孤立していない・相手が有効で未隔離・全体の「見る」（teams_view_enabled）・その相手の「チームを見る」（allow_teams_view）・
// 相手が見せていると知らせてきた（remote_teams）。
func (n *Node) teamsViewable(snap store.State, p store.Peer) bool {
	if !snap.Settings.Enabled || n.isIsolated(snap) || !n.peerActive(snap, p) || !snap.Settings.TeamsViewEnabled || !p.AllowTeamsView {
		return false
	}
	return n.remoteTeams(p.NodeID)
}

// remoteTeams は相手が最後に「この鯖にチームを見せている」と知らせてきたか。
func (n *Node) remoteTeams(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteTeams
}

// setRemoteTeams は相手の remote_teams を置き換える。
func (n *Node) setRemoteTeams(nodeID string, v bool) {
	n.mu.Lock()
	n.rtLocked(nodeID).remoteTeams = v
	n.mu.Unlock()
}

// forgetRemoteShares は相手の「見せている」（remote_apps・remote_teams・remote_music）を忘れる（隔離・無効にしたとき。
// つなぎ直したら次の心拍・hello で知る）。
func (n *Node) forgetRemoteShares(nodeID string) {
	n.mu.Lock()
	r := n.rtLocked(nodeID)
	r.remoteApps, r.remoteTeams, r.remoteMusic, r.remoteLogin, r.remoteLoginMove, r.remoteLoginClose = false, false, false, false, false, false
	r.remoteLoginMultiHome, r.remoteLoginName, r.remoteLoginRedirect = false, false, false
	// 版も忘れる（次の hello・心拍までは「版を知らない」として、ログインの結果・許可の確かめを 503 にする。
	// 版だけ残ると、login_move・login_close を名乗らない古い版として項目を落とした答えを返してしまう。M5 の見直し M-1）
	r.remoteVersion = ""
	n.mu.Unlock()
}

// remoteLoginState は、相手から hello・心拍をもう聞いたか（heard）と、そこで login を名乗ったか（on）。
func (n *Node) remoteLoginState(nodeID string) (heard, on bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	if r == nil {
		return false, false
	}
	return r.remoteVersion != "", r.remoteLogin
}

// loginShared は相手 p とのログイン共有をこちらでオンにしているか（Docs/AuroraLogin.md）：全体が有効・孤立していない・
// 相手が有効で未隔離・招待の相手・その相手の「ログイン共有」（allow_login）。相手の側のオンは相手の edge が見る。
func (n *Node) loginShared(snap store.State, p store.Peer) bool {
	return snap.Settings.Enabled && !n.isIsolated(snap) && n.peerActive(snap, p) && !p.IsPublic() && p.AllowLogin
}

// remoteLoginMove は相手が最後の hello・心拍で login_move（引っ越しの形を知っている）を名乗ったか。
func (n *Node) remoteLoginMove(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLoginMove
}

// remoteLoginClose は相手が最後の hello・心拍で login_close（閉鎖の予告の形を知っている）を名乗ったか。
func (n *Node) remoteLoginClose(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLoginClose
}

// remoteLoginName は相手が最後の hello・心拍で login_name（許可の確かめの name を知っている）を名乗ったか。
func (n *Node) remoteLoginName(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLoginName
}

// remoteLoginRedirect は相手が最後の hello・心拍で login_redirect（ID 鯖のログイン画面へ飛んで戻る形を知っている）を名乗ったか。
func (n *Node) remoteLoginRedirect(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLoginRedirect
}

// remoteLoginMultiHome は相手が最後の hello・心拍で login_multihome（ホームを増やすの形を知っている）を名乗ったか。
// login_multihome は login_move を前提にする（login_move を名乗らない相手は、名乗っても知らないものとして扱う。7.7）。
func (n *Node) remoteLoginMultiHome(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLoginMove && r.remoteLoginMultiHome
}

// remoteLogin は相手が最後に「この鯖とのログイン共有をオンにしている」と知らせてきたか。
func (n *Node) remoteLogin(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remoteLogin
}

// musicShared は相手 p にこの鯖の音楽を見せるか（4.16.1・4.17）：全体が有効・孤立していない・相手が有効で未隔離・
// 音楽を公開している（music_share_enabled。決めていなければ share_enabled）・その相手の「見せる」（allow_share）。
// hello・心拍の music はこれ（音楽の口を持つ印も兼ねる）。
func (n *Node) musicShared(snap store.State, p store.Peer) bool {
	return snap.Settings.Enabled && !n.isIsolated(snap) && n.peerActive(snap, p) &&
		snap.Settings.MusicShared() && p.AllowShare
}

// musicViewable はこの鯖の利用者が相手 p の音楽を見てよいか（4.16.1）：全体が有効・孤立していない・相手が有効で未隔離・
// その相手の「見る」（allow_view）・相手が音楽を見せていると知らせてきた（remote_music。音楽を知らない古い版の相手は
// 知らせてこないので、music... を送らない＝unknown_path の点数にされない）。
func (n *Node) musicViewable(snap store.State, p store.Peer) bool {
	if !snap.Settings.Enabled || n.isIsolated(snap) || !n.peerActive(snap, p) || !p.AllowView {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[p.NodeID]
	return r != nil && r.remoteMusic
}

func (n *Node) peerQuarantined(p store.Peer) bool {
	if p.Quarantined {
		return true
	}
	n.mu.Lock()
	_, q := n.memQuar[p.NodeID]
	n.mu.Unlock()
	return q
}

// tunnelIPOf は相手の WireGuard の公開鍵（base64）からトンネルのアドレスを求める（覚えておく）。
func (n *Node) tunnelIPOf(wgPub string) (netip.Addr, [32]byte, bool) {
	k, err := identity.DecodeKey32(wgPub)
	if err != nil {
		return netip.Addr{}, k, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if a, ok := n.tipCache[wgPub]; ok {
		return a, k, true
	}
	a := identity.TunnelIPFromWGPub(k)
	if len(n.tipCache) > 4*MaxPeers {
		clear(n.tipCache)
	}
	n.tipCache[wgPub] = a
	return a, k, true
}

// peerByTunnelIP はトンネルのアドレスから登録済みの相手を引く。
func (n *Node) peerByTunnelIP(snap store.State, ip netip.Addr) (store.Peer, bool) {
	for _, p := range snap.Peers {
		if a, _, ok := n.tunnelIPOf(p.WGPub); ok && a == ip {
			return p, true
		}
	}
	return store.Peer{}, false
}

func findPeer(snap store.State, nodeID string) (store.Peer, bool) {
	for _, p := range snap.Peers {
		if p.NodeID == nodeID {
			return p, true
		}
	}
	return store.Peer{}, false
}

// netAddrToTunnelIP は接続の相手のアドレスからトンネルの中のアドレスを取り出す（範囲の外なら ok=false）。
func netAddrToTunnelIP(a net.Addr) (netip.Addr, bool) {
	if a == nil {
		return netip.Addr{}, false
	}
	var ip netip.Addr
	if t, ok := a.(*net.TCPAddr); ok {
		x, ok := netip.AddrFromSlice(t.IP)
		if !ok {
			return netip.Addr{}, false
		}
		ip = x.Unmap()
	} else {
		ap, err := netip.ParseAddrPort(a.String())
		if err != nil {
			return netip.Addr{}, false
		}
		ip = ap.Addr().Unmap()
	}
	return ip, identity.TunnelPrefix.Contains(ip)
}

func remoteStringToTunnelIP(s string) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return netip.Addr{}, false
	}
	ip := ap.Addr().Unmap()
	return ip, identity.TunnelPrefix.Contains(ip)
}

// rtLocked は相手の保存しない状態（n.mu を持って呼ぶ）。
func (n *Node) rtLocked(nodeID string) *peerRuntime {
	r := n.rt[nodeID]
	if r == nil {
		r = &peerRuntime{}
		n.rt[nodeID] = r
	}
	return r
}

// forgetPeer は削除した相手の覚えているものを消す。
func (n *Node) forgetPeer(nodeID string) {
	n.dropClient(nodeID)
	n.mu.Lock()
	delete(n.rt, nodeID)
	delete(n.sems, nodeID)
	delete(n.memQuar, nodeID)
	delete(n.reportedUs, nodeID)
	delete(n.usLogged, nodeID)
	delete(n.seenReports, nodeID)
	delete(n.votes, nodeID)
	delete(n.relGen, nodeID)
	delete(n.cooldown, nodeID)
	delete(n.downAt, nodeID)
	delete(n.pacers, nodeID)
	n.mu.Unlock()
	for _, p := range []*slotPool{n.inBuf, n.outBuf, n.fetchPool, n.outInfl, n.mediaPool, n.outMedia, n.appPool, n.outApps} {
		p.forget(nodeID)
	}
	n.budget.ForgetPrefix(nodeID + "/")
	for _, l := range []limiter{n.outRL, n.sigRL} {
		if f, ok := l.(interface{ Forget(string) }); ok {
			f.Forget(nodeID)
		}
	}
	// 実物の monitor にある後片付け（無ければ Reset で足りる）
	if f, ok := n.mon.(interface{ Forget(string) }); ok {
		f.Forget(nodeID)
	} else {
		n.mon.Reset(nodeID)
	}
	if f, ok := n.rl.(interface{ Forget(string) }); ok {
		f.Forget(nodeID)
	}
}

// acquirePeerSlot は相手ごとの同時の依頼の枠を取る（空きがなければ ok=false）。
func (n *Node) acquirePeerSlot(nodeID string) (release func(), ok bool) {
	n.mu.Lock()
	ch := n.sems[nodeID]
	if ch == nil {
		ch = make(chan struct{}, peerConcurrency)
		n.sems[nodeID] = ch
	}
	n.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, true
	default:
		return nil, false
	}
}

// ---- トンネルへの反映 ----

// applyNow は状態をトンネルに反映する。force なら同じ相手でも SetPeers し直す（名前の解決し直し）。
func (n *Node) applyNow(force bool) error {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	return n.applyLocked(force)
}

// applyLocked は applyMu を持って呼ぶ。
// 全体が無効か孤立中なら相手を全部外してポートを閉じる。そうでなければ有効・未隔離の相手を載せてポートを開ける。
func (n *Node) applyLocked(force bool) error {
	snap := n.st.Snapshot()
	// 扉（4.14.2）は相手を外す・ポートを閉じるより先に閉じる（閉じる側に倒す）
	n.setDoorLocked(snap)
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		var errs []error
		if force || !n.applied.valid || len(n.applied.peers) > 0 {
			if err := n.tun.SetPeers(nil); err != nil {
				errs = append(errs, err)
			}
		}
		if n.tun.IsUp() {
			if err := n.tun.Down(); err != nil {
				errs = append(errs, err)
			}
		}
		n.applied = appliedState{valid: len(errs) == 0}
		return errors.Join(errs...)
	}
	peers := n.desiredPeers(snap)
	var errs []error
	if force || !n.applied.valid || !samePeers(n.applied.peers, peers) {
		// tunnel は形の誤った相手だけ飛ばして残りを当て、誤りを返す。ポートは開けてよい
		if err := n.tun.SetPeers(peers); err != nil {
			errs = append(errs, err)
		}
	}
	if !n.tun.IsUp() {
		if err := n.tun.Up(); err != nil {
			errs = append(errs, err)
		}
	}
	n.applied = appliedState{valid: len(errs) == 0, up: n.tun.IsUp(), peers: peers}
	return errors.Join(errs...)
}

// desiredPeers は WireGuard に載せる相手（有効・未隔離、アドレスが自分やほかの相手と重ならないもの）。
func (n *Node) desiredPeers(snap store.State) []tunnel.PeerConfig {
	out := []tunnel.PeerConfig{}
	seen := map[netip.Addr]bool{n.id.TunnelIP: true}
	for _, p := range snap.Peers {
		if !n.peerActive(snap, p) {
			continue
		}
		ip, key, ok := n.tunnelIPOf(p.WGPub)
		if !ok || key == n.id.WGPub {
			n.log.Error("skipping peer with bad key", "peer", p.NodeID)
			continue
		}
		if seen[ip] {
			n.log.Error("skipping peer with colliding tunnel address", "peer", p.NodeID)
			continue
		}
		seen[ip] = true
		ep := n.chooseEndpoint(p)
		ka := 0
		if ep != "" {
			ka = keepaliveSeconds
		}
		out = append(out, tunnel.PeerConfig{PublicKey: key, TunnelIP: ip, Endpoint: ep, Keepalive: ka})
	}
	return out
}

// chooseEndpoint は相手の接続先のうち今使うもの（つながらなければ maintain が次に替える）。
func (n *Node) chooseEndpoint(p store.Peer) string {
	if len(p.Endpoints) == 0 {
		return ""
	}
	n.mu.Lock()
	idx := n.rtLocked(p.NodeID).epIdx
	n.mu.Unlock()
	return p.Endpoints[idx%len(p.Endpoints)]
}

func samePeers(a, b []tunnel.PeerConfig) bool {
	return slices.Equal(a, b)
}

// needsResolve は名前の解決し直しが要る相手（UDP の接続先がホスト名）がいるか。
func (n *Node) needsResolve() bool {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	for _, p := range n.applied.peers {
		rest, ok := strings.CutPrefix(p.Endpoint, "udp://")
		if !ok {
			continue
		}
		if _, err := netip.ParseAddrPort(rest); err != nil {
			return true
		}
	}
	return false
}

// maintain は定期の手入れ：つながらない相手の接続先を替える、古い知らせを消す。
func (n *Node) maintain() {
	snap := n.st.Snapshot()
	now := n.now()
	n.mu.Lock()
	for by, r := range n.reportedUs {
		if now.Sub(r.Seen) > reportWindow {
			delete(n.reportedUs, by)
		}
	}
	// 間隔が過ぎた記録の時刻はもう効かない（登録した相手の数までしか増えないが、ここでも片付ける）
	for by, t := range n.usLogged {
		if now.Sub(t) >= reportedUsLogGap {
			delete(n.usLogged, by)
		}
	}
	for id, t := range n.pruned {
		if now.Sub(t) >= publicPrunedMemory || now.Before(t) {
			delete(n.pruned, id)
		}
	}
	n.mu.Unlock()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		return
	}
	stats := n.statsByKey()
	// 自動の相手の掃除（4.14.7。公開モードが ON のときだけ）
	if n.prunePublic(snap, stats, now) {
		snap = n.st.Snapshot() // 消した相手の覚えるもの（rt）を下で作り直さない
	}
	changed := false
	for _, p := range snap.Peers {
		if len(p.Endpoints) < 2 || !n.peerActive(snap, p) {
			continue
		}
		_, key, ok := n.tunnelIPOf(p.WGPub)
		if !ok {
			continue
		}
		hs := stats[key].LastHandshake
		n.mu.Lock()
		r := n.rtLocked(p.NodeID)
		switch {
		case r.epSince.IsZero():
			r.epSince = now
		case (hs.IsZero() || now.Sub(hs) > failoverStale) && now.Sub(r.epSince) >= failoverDwell:
			r.epIdx = (r.epIdx + 1) % len(p.Endpoints)
			r.epSince = now
			changed = true
			n.log.Info("trying next endpoint", "peer", p.NodeID, "endpoint", p.Endpoints[r.epIdx])
		}
		n.mu.Unlock()
	}
	if changed {
		n.kick()
	}
}

// statsByKey はトンネルの相手ごとの状態（WireGuard の公開鍵で引く）。
func (n *Node) statsByKey() map[[32]byte]tunnel.PeerStats {
	out := map[[32]byte]tunnel.PeerStats{}
	stats, err := n.tun.Stats()
	if err != nil {
		n.log.Debug("tunnel stats failed", "err", err)
		return out
	}
	for _, s := range stats {
		out[s.PublicKey] = s
	}
	return out
}

// newConnLimiter はトンネルの中の接続の数を相手のアドレスごとと全体で抑える。
func newConnLimiter(ln net.Listener) net.Listener {
	return &connLimiter{Listener: ln, perIP: map[netip.Addr]int{}}
}

// peerListener は相手向けの待ち受け：接続の数と、相手のアドレスごとの接続の作り方の回数を抑える
// （TLS のハンドシェイクを次々に作らせて CPU を使わせない）。回数を超えた接続は TLS の前に閉じ、
// 相手の点数にする（rate_limited。1 分に 1 回しか数えないので、これだけでは隔離されない）。
func (n *Node) peerListener(ln net.Listener) net.Listener {
	return &connLimiter{Listener: ln, perIP: map[netip.Addr]int{}, rate: n.connRL, onRate: func(ip netip.Addr) {
		snap := n.st.Snapshot()
		if p, ok := n.peerByTunnelIP(snap, ip); ok {
			n.score(p.NodeID, monitor.KindRateLimited, "too many new connections")
		}
	}}
}

const (
	maxPeerConnsPerIP = 32
	maxPeerConnsTotal = 512
)

type connLimiter struct {
	net.Listener
	mu     sync.Mutex
	perIP  map[netip.Addr]int
	total  int
	rate   limiter             // nil なら回数は見ない
	onRate func(ip netip.Addr) // 回数を超えたとき
}

func (l *connLimiter) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip, ok := netAddrToTunnelIP(c.RemoteAddr())
		if !ok {
			c.Close()
			continue
		}
		if l.rate != nil && !l.rate.Allow(ip.String()) {
			c.Close()
			if l.onRate != nil {
				l.onRate(ip)
			}
			continue
		}
		l.mu.Lock()
		if l.total >= maxPeerConnsTotal || l.perIP[ip] >= maxPeerConnsPerIP {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.total++
		l.perIP[ip]++
		l.mu.Unlock()
		lc := &limitedConn{Conn: c}
		lc.release = func() {
			l.mu.Lock()
			l.total--
			if l.perIP[ip]--; l.perIP[ip] <= 0 {
				delete(l.perIP, ip)
			}
			l.mu.Unlock()
		}
		return lc, nil
	}
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
