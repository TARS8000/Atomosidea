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
package tunnel

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"time"
)

// Config はトンネルの設定。
type Config struct {
	PrivateKey [32]byte
	LocalIP    netip.Addr // identity.TunnelIPFromWGPub
	UDPPort    int        // 0 なら UDP を使わない
	TCPPort    int        // 0 なら TCP で待ち受けない（TCP の接続先へつなぎに行くことはできる）
	MTU        int        // 既定 1280
	Logger     *slog.Logger
}

// PeerConfig は WireGuard に載せる相手。
type PeerConfig struct {
	PublicKey [32]byte
	TunnelIP  netip.Addr // AllowedIPs はこの /128 だけ
	Endpoint  string     // "udp://host:port" / "tcp://host:port" / ""（相手からつないでくるのを待つ）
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

// Tunnel は動いているトンネル。
type Tunnel struct {
	// 実装が決める
}

// Start はトンネルを作って上げる（相手はまだいない）。
func Start(cfg Config) (*Tunnel, error) { panic("TODO") }

// SetPeers は相手を丸ごと入れ替える（replace_peers）。ホスト名の接続先はここで名前解決する
// （UDP は IP にしてから渡す。TCP はホスト名のまま持っておき、つなぐたびに解決してよい）。
// 解決できない接続先はその相手の Endpoint を空にして続ける（エラーにしない、ログに出す）。
func (t *Tunnel) SetPeers(peers []PeerConfig) error { panic("TODO") }

// Down は外側のポート（UDP・TCP）を閉じ、つながっている TCP の接続も切る。相手の設定は残る。
func (t *Tunnel) Down() error { panic("TODO") }

// Up は Down で閉じたポートを開け直す。
func (t *Tunnel) Up() error { panic("TODO") }

// IsUp は外側のポートが開いているか。
func (t *Tunnel) IsUp() bool { panic("TODO") }

// Listen はトンネルの中の自分のアドレスで TCP を待ち受ける。
func (t *Tunnel) Listen(port int) (net.Listener, error) { panic("TODO") }

// DialContext はトンネルの中の相手のアドレスへ TCP でつなぐ。
func (t *Tunnel) DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error) { panic("TODO") }

// Stats は相手ごとの状態を返す（wireguard-go の IpcGet から読む）。
func (t *Tunnel) Stats() ([]PeerStats, error) { panic("TODO") }

// Close はトンネルを止める。
func (t *Tunnel) Close() error { panic("TODO") }

// ParseEndpoint は "udp://host:port" / "tcp://host:port" を (scheme, host, port) に分ける。
func ParseEndpoint(ep string) (scheme, host string, port uint16, err error) { panic("TODO") }
