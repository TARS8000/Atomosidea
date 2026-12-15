// Package edge は aurora-edge（外に開いた唯一のコンテナ）の本体。
//
// 持つもの：ノードの鍵、設定と状態（store）、トンネル、相手ごとの監視（monitor）。
// 持たないもの：DB・MinIO・Redis・JWT の鍵、Docker、ほかのサービスへの経路（aurora-core にだけ届く）。
//
// 待ち受け：
//   - トンネルの中 [自分のトンネル IP]:443（mTLS、相手のノードだけ）：/aurora/v1/...（protocol の決まり）
//   - aurora-internal ネットワークの :8080（X-Aurora-Key が要る、core だけ）：/internal/v1/...（設定・状態・相手への取り次ぎ）
// 詳しくは Docs/AuroraLink.md。
package edge

import (
	"context"
	"log/slog"
	"time"
)

// Config は edge の設定（cmd/aurora-edge が環境変数から作る）。
type Config struct {
	DataDir           string   // AURORA_DATA_DIR（既定 /data）
	NodeName          string   // AURORA_NODE_NAME（最初の状態の名前）
	UDPPort           int      // AURORA_UDP_PORT（既定 51820、0 で使わない）
	TCPPort           int      // AURORA_TCP_PORT（既定 7443、0 で待ち受けない）
	PublicEndpoints   []string // AURORA_PUBLIC_ENDPOINTS（招待に載せる接続先、カンマ区切り）
	InternalListen    string   // AURORA_INTERNAL_LISTEN（既定 ":8080"）
	InternalKey       string   // AURORA_LINK_KEY（32 文字以上）
	CoreExportURL     string   // AURORA_CORE_EXPORT_URL（既定 "http://aurora-core:8081"）
	HeartbeatInterval time.Duration // AURORA_HEARTBEAT（既定 30s）
	Tripwires         []string // AURORA_TRIPWIRES（既定 "internal_auth,core_violation,file"）
	MTU               int      // AURORA_MTU（既定 1280）
	Version           string
	Logger            *slog.Logger
}

// Run は ctx が終わるまで edge を動かす。
func Run(ctx context.Context, cfg Config) error { panic("TODO") }
