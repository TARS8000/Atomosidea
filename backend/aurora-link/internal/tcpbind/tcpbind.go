// Package tcpbind は WireGuard のパケットを TCP で運ぶ conn.Bind（wireguard-go）。
//
// 1 つのパケット＝2 バイト（ビッグエンディアン）の長さ＋本体。長さ 0 と 65535 を超えるものは誤りとして切る。
// 待ち受け側の守り：
//   - 同時の接続数は MaxConns、同じ送信元 IP からは MaxConnsPerIP まで。超えたら受け付けてすぐ閉じる。
//   - 接続してから AuthTimeout のあいだに WireGuard の device がその接続へ 1 度も送らなければ切る
//     （device が送るのは正しいハンドシェイクを受けたあとだけなので、鍵を知らない相手は何も受け取れずに切られる）。
//   - IdleTimeout のあいだ何も来なければ切る。
// つなぎに行く側：Send の宛先が "tcp://host:port" で、その宛先への接続がなければ DialTimeout でつなぐ。
// 切れていたら次の Send でつなぎ直す（WireGuard の keepalive・再送に任せる）。
package tcpbind

import (
	"log/slog"
	"time"
)

// Options は Bind の設定。
type Options struct {
	ListenPort    int // 0 なら待ち受けない
	MaxConns      int // 既定 256
	MaxConnsPerIP int // 既定 8
	AuthTimeout   time.Duration // 既定 10 秒
	IdleTimeout   time.Duration // 既定 180 秒
	DialTimeout   time.Duration // 既定 10 秒
	Logger        *slog.Logger
}

// Bind は TCP の conn.Bind。
type Bind struct {
	// 実装が決める
}

// New は Bind を作る（Open で待ち受けを始める）。
func New(opts Options) *Bind { panic("TODO") }
