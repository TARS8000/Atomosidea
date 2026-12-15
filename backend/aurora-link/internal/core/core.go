// Package core は aurora-core（この鯖の中だけにいるコンテナ）の本体。
//
//   - :8080（nginx から /api/aurora/...）：利用者向け（つながっている鯖の動画の一覧・再生）と、管理者向け（設定）。
//     管理者かどうかは利用者のトークンで /api/auth/me を呼んで確かめる（siteclient.Me）。
//   - :8081（edge からだけ、X-Aurora-Key）：/export/v1/...。相手の鯖からの依頼を、この鯖の公開 API
//     （siteclient）で答える。
// core は edge の内部 API（/internal/v1/...）を通してだけ相手とやり取りする。
// 詳しくは Docs/AuroraLink.md。
package core

import (
	"context"
	"log/slog"
)

// Config は core の設定（cmd/aurora-core が環境変数から作る）。
type Config struct {
	Listen         string // AURORA_CORE_LISTEN（既定 ":8080"）
	ExportListen   string // AURORA_EXPORT_LISTEN（既定 ":8081"）
	EdgeURL        string // AURORA_EDGE_URL（既定 "http://aurora-edge:8080"）
	InternalKey    string // AURORA_LINK_KEY
	SiteURL        string // AURORA_SITE_URL（既定 "http://frontend:80"）
	SiteHost       string // AURORA_SITE_HOST（既定 "localhost"）
	DiscordWebhook string // ALERT_DISCORD_WEBHOOK_URL（空なら送らない）
	Version        string
	Logger         *slog.Logger
}

// Run は ctx が終わるまで core を動かす。
func Run(ctx context.Context, cfg Config) error { panic("TODO") }
