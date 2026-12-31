// Package edge は aurora-edge（外に開いた唯一のコンテナ）の本体。
//
// 持つもの：ノードの鍵、設定と状態（store）、トンネル、相手ごとの監視（monitor）。
// 持たないもの：DB・MinIO・Redis・JWT の鍵、Docker、ほかのサービスへの経路（aurora-core にだけ届く）。
//
// 待ち受け：
//   - トンネルの中 [自分のトンネル IP]:443（mTLS、相手のノードだけ）：/aurora/v1/...（protocol の決まり）
//   - aurora-internal ネットワークの :8080（X-Aurora-Key が要る、core だけ）：/internal/v1/...（設定・状態・相手への取り次ぎ）
//
// 詳しくは Docs/AuroraLink.md。
package edge

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// Config は edge の設定（cmd/aurora-edge が環境変数から作る）。
type Config struct {
	DataDir           string        // AURORA_DATA_DIR（既定 /data）
	NodeName          string        // AURORA_NODE_NAME（最初の状態の名前）
	UDPPort           int           // AURORA_UDP_PORT（既定 51820、0 で使わない）
	TCPPort           int           // AURORA_TCP_PORT（既定 7443、0 で待ち受けない）
	PublicEndpoints   []string      // AURORA_PUBLIC_ENDPOINTS（招待に載せる接続先、カンマ区切り）
	PublicSeeds       []string      // AURORA_PUBLIC_SEEDS（自動公開モードで最初につなぎに行く公開の鯖。tcp:// だけ、8 つまで。4.14.4）
	PublicExchange    time.Duration // AURORA_PUBLIC_EXCHANGE（自動公開モードの紹介の間隔。既定 5 分、10 秒〜1 時間。4.14.5）
	InternalListen    string        // AURORA_INTERNAL_LISTEN（既定 ":8080"）
	InternalKey       string        // AURORA_LINK_KEY（32 文字以上）
	CoreExportURL     string        // AURORA_CORE_EXPORT_URL（既定 "http://aurora-core:8081"）
	HeartbeatInterval time.Duration // AURORA_HEARTBEAT（既定 30s）
	Tripwires         []string      // AURORA_TRIPWIRES（既定 "internal_auth,core_violation,file"）。nil は既定、空のスライスは全部無効
	MTU               int           // AURORA_MTU（既定 1280）
	// AllowLoopbackEndpoints は相手の接続先にループバック（127.0.0.1・::1）を許す（AURORA_ALLOW_LOOPBACK_ENDPOINTS=1、試験だけ）。
	// 既定ではループバック・未指定・マルチキャスト・リンクローカルの宛先には送らない（tunnel・tcpbind が確かめる）
	AllowLoopbackEndpoints bool
	// LoginRedirect はこの鯖が「ID 鯖のログイン画面へ飛んで戻る形」を受ける（AURORA_LOGIN_REDIRECT=1。ID 鯖だけ。
	// Docs/AuroraLoginIdServer.md 1.5.1）。hello で login_redirect を名乗り、作品鯖はそのときだけこの形を使う
	LoginRedirect bool
	// InternalClients は内部 API を使ってよい接続元（AURORA_INTERNAL_CLIENTS、カンマ区切りの IP・CIDR・ホスト名。
	// 空ならどこからでも）。ほかの接続元の依頼は鍵を見ずに 403 で断り、トリップワイヤーにも数えない
	// （aurora-edge-net の側から鍵なしの依頼を 5 回送るだけで孤立させられないように）。compose は aurora-core
	InternalClients []string
	// PeerMaxBytesPerSec は 1 つの相手に送る動画（TS・サムネイル）の 1 秒あたりのバイト数の上限
	// （AURORA_PEER_MAX_BYTES_PER_SEC、既定 8 MiB/s、0 で制限なし。内部では負の値が「なし」）
	PeerMaxBytesPerSec int64
	// WSListen は WebSocket（https の入口の後ろ）の待ち受け（AURORA_WS_LISTEN、例 ":7444"。空なら待ち受けない。
	// Docs/AuroraLink.md 4.3.1）。wss:// の接続先へつなぎに行くことは、これが空でもできる
	WSListen string
	// WSPath は WebSocket の待ち受けのパス（AURORA_WS_PATH、既定 "/aurora-link/v1/tunnel"）
	WSPath string
	// WSTrustedProxies は X-Real-IP を信じてよい、すぐ前の相手（AURORA_WS_TRUSTED_PROXIES、IP・CIDR・ホスト名。
	// compose.id.yml は frontend）。空なら X-Real-IP を使わない
	WSTrustedProxies []string
	Version          string
	Logger           *slog.Logger
}

// LogValue は鍵を伏せてログに出す（Config をそのままログに渡しても鍵が漏れないように）。
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("data_dir", c.DataDir),
		slog.String("node_name", c.NodeName),
		slog.Int("udp_port", c.UDPPort),
		slog.Int("tcp_port", c.TCPPort),
		slog.Any("public_endpoints", c.PublicEndpoints),
		slog.Any("public_seeds", c.PublicSeeds),
		slog.Duration("public_exchange", c.PublicExchange),
		slog.String("internal_listen", c.InternalListen),
		slog.String("core_export_url", c.CoreExportURL),
		slog.Duration("heartbeat", c.HeartbeatInterval),
		slog.Any("tripwires", c.Tripwires),
		slog.Int("mtu", c.MTU),
		slog.Bool("allow_loopback_endpoints", c.AllowLoopbackEndpoints),
		slog.Bool("login_redirect", c.LoginRedirect),
		slog.Any("internal_clients", c.InternalClients),
		slog.Int64("peer_max_bytes_per_sec", c.PeerMaxBytesPerSec),
		slog.String("ws_listen", c.WSListen),
		slog.String("ws_path", c.WSPath),
		slog.Any("ws_trusted_proxies", c.WSTrustedProxies),
		slog.String("version", c.Version),
	)
}

// 既定値・ファイル名・上限。
const (
	DefaultDataDir        = "/data"
	DefaultNodeName       = "Atomosidea"
	DefaultUDPPort        = 51820
	DefaultTCPPort        = 7443
	DefaultInternalListen = ":8080"
	DefaultCoreExportURL  = "http://aurora-core:8081"
	DefaultHeartbeat      = 30 * time.Second
	DefaultMTU            = 1280
	DefaultPublicExchange = 5 * time.Minute

	// MinKeyLen は AURORA_LINK_KEY の最短の長さ。
	MinKeyLen = 32
	// MaxKeyLen は AURORA_LINK_KEY の最長の長さ（ヘッダーに載せるので上限を置く）。
	MaxKeyLen = 512

	// IsolateRequestFile は CLI（aurora-edge isolate）が書く孤立の要求（DataDir の中）。
	IsolateRequestFile = "isolate.request"
	// ReleaseRequestFile は CLI（aurora-edge release）が書く孤立の解除の要求。
	ReleaseRequestFile = "release.request"
	// ReleaseCodeFile は孤立中の解除コード（0600）。
	ReleaseCodeFile = "release-code.txt"

	TripwireInternalAuth  = "internal_auth"
	TripwireCoreViolation = "core_violation"
	TripwireFile          = "file"

	// MaxPeers は登録できる相手の数の上限。
	MaxPeers = 64
	// MaxPublicPeers は自動の相手（隔離中を除く）の数の上限（4.14.3）。
	MaxPublicPeers = 32
	// MaxPublicSeeds は AURORA_PUBLIC_SEEDS の数の上限。
	MaxPublicSeeds = 8

	// DefaultPeerMaxBytesPerSec は AURORA_PEER_MAX_BYTES_PER_SEC の既定（1 つの相手へ 8 MiB/s）。
	DefaultPeerMaxBytesPerSec = 8 << 20
	minPeerBytesPerSec        = 64 << 10
	maxInternalClients        = 16
)

// DefaultTripwires は AURORA_TRIPWIRES の既定。
var DefaultTripwires = []string{TripwireInternalAuth, TripwireCoreViolation, TripwireFile}

// Run は ctx が終わるまで edge を動かす。
func Run(ctx context.Context, cfg Config) error {
	cfg, err := cfg.normalized()
	if err != nil {
		return err
	}
	inv := defaultInviteCodec()
	for _, ep := range cfg.PublicEndpoints {
		if err := inv.ValidateEndpoint(ep); err != nil {
			return fmt.Errorf("edge: AURORA_PUBLIC_ENDPOINTS %q: %w", ep, err)
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("edge: data dir: %w", err)
	}
	id, created, err := identity.LoadOrCreate(cfg.DataDir)
	if err != nil {
		return err
	}
	if created {
		cfg.Logger.Info("created new node identity", "node_id", identity.FormatNodeID(id.NodeID))
	}
	st, err := store.Open(cfg.DataDir, cfg.NodeName)
	if err != nil {
		return fmt.Errorf("edge: state: %w", err)
	}
	snap := st.Snapshot()
	mon := monitor.New(monitor.Options{Threshold: snap.Settings.QuarantineThreshold})

	trips := map[string]tripwire{}
	for _, name := range cfg.Tripwires {
		switch name {
		case TripwireInternalAuth:
			trips[name] = monitor.NewTripwire(name, 5, time.Minute, time.Now)
		case TripwireCoreViolation:
			trips[name] = monitor.NewTripwire(name, 3, time.Minute, time.Now)
		}
	}

	tun, err := tunnel.Start(tunnel.Config{
		PrivateKey:             id.WGPriv,
		LocalIP:                id.TunnelIP,
		UDPPort:                cfg.UDPPort,
		TCPPort:                cfg.TCPPort,
		MTU:                    cfg.MTU,
		AllowLoopbackEndpoints: cfg.AllowLoopbackEndpoints,
		Logger:                 cfg.Logger.With("part", "tunnel"),
		WSListen:               cfg.WSListen,
		WSPath:                 cfg.WSPath,
		WSTrustProxy:           wsTrustFunc(cfg.WSTrustedProxies),
	})
	if err != nil {
		return fmt.Errorf("edge: tunnel: %w", err)
	}
	defer tun.Close()

	n, err := newNode(ctx, nodeOptions{
		Config:    cfg,
		Identity:  id,
		Store:     st,
		Monitor:   mon,
		Tunnel:    tun,
		Limiter:   monitor.NewRateLimiter(peerRate, peerBurst),
		Tripwires: trips,
		Checker:   defaultChecker(),
		Invite:    inv,
		Now:       time.Now,
		DoorDial: func(ctx context.Context, endpoint string, body []byte) ([]byte, error) {
			return tcpbind.DoorRequest(ctx, endpoint, body, cfg.AllowLoopbackEndpoints)
		},
	})
	if err != nil {
		return err
	}
	peerLn, err := tun.Listen(protocol.TunnelHTTPSPort)
	if err != nil {
		return fmt.Errorf("edge: tunnel listen: %w", err)
	}
	intLn, err := net.Listen("tcp", cfg.InternalListen)
	if err != nil {
		peerLn.Close()
		return fmt.Errorf("edge: internal listen: %w", err)
	}
	return n.serve(peerLn, intLn)
}

// wsTrustFunc は AURORA_WS_TRUSTED_PROXIES から「X-Real-IP を信じてよい、すぐ前の相手か」を作る（空なら nil＝信じない）。
// ホスト名は内部 API の接続元と同じく、解決したアドレスを 30 秒覚える。
func wsTrustFunc(list []string) func(netip.Addr) bool {
	if len(list) == 0 {
		return nil
	}
	g := newClientGuard(list)
	return func(ip netip.Addr) bool {
		ctx, cancel := context.WithTimeout(context.Background(), clientResolveTO)
		defer cancel()
		return g.allowed(ctx, netip.AddrPortFrom(ip, 0).String())
	}
}
