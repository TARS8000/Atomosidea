package edge

import (
	"context"
	"net"
	"net/netip"
	"time"

	"aurora-link/internal/hls"
	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// edge が使うほかの部品の形。本番は各パッケージの実物、試験では偽物を入れる。

// tunnelDev はトンネル（*tunnel.Tunnel）。
type tunnelDev interface {
	SetPeers(peers []tunnel.PeerConfig) error
	Down() error
	Up() error
	IsUp() bool
	Listen(port int) (net.Listener, error)
	DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error)
	Stats() ([]tunnel.PeerStats, error)
	// SetDoor は TCP の待ち受けの扉（自動公開モード。4.14.2）の関数を置く（nil で閉じる）
	SetDoor(fn tcpbind.DoorFunc)
	Close() error
}

// stateStore は設定と状態（*store.Store）。
type stateStore interface {
	Snapshot() store.State
	Update(fn func(*store.State) error) error
	Peer(nodeID string) (store.Peer, bool)
}

// watcher は点数と出来事（*monitor.Monitor）。
type watcher interface {
	SetThreshold(t float64)
	Record(nodeID string, kind monitor.Kind, detail string) (score float64, tripped bool)
	Log(nodeID string, kind monitor.Kind, detail string)
	Score(nodeID string) float64
	Reset(nodeID string)
	Events(limit int) []monitor.Event
	EventsSince(since uint64, limit int) []monitor.Event
	AddReport(reporter, target, reason string) (distinctReporters int)
	Reports(target string) map[string]string
	RetractReport(reporter, target string)
	ForgetReporter(reporter string)
}

// limiter は相手ごとの回数制限（*monitor.RateLimiter）。
type limiter interface {
	Allow(key string) bool
}

// tripwire は自分の孤立のきっかけ（*monitor.Tripwire）。
type tripwire interface {
	Hit() bool
	Name() string
}

var (
	_ tunnelDev  = (*tunnel.Tunnel)(nil)
	_ stateStore = (*store.Store)(nil)
	_ watcher    = (*monitor.Monitor)(nil)
	_ limiter    = (*monitor.RateLimiter)(nil)
	_ tripwire   = (*monitor.Tripwire)(nil)
)

// checker は相手（と core）から来た中身の検査（既定は hls）。
type checker struct {
	KindForPath      func(hlsPath string) hls.PlaylistKind
	ValidatePlaylist func(data []byte, kind hls.PlaylistKind) ([]byte, error)
	CheckTSPrefix    func(b []byte) error
	SniffImage       func(b []byte) (string, bool)
}

func defaultChecker() checker {
	return checker{
		KindForPath:      hls.KindForPath,
		ValidatePlaylist: hls.ValidatePlaylist,
		CheckTSPrefix:    hls.CheckTSPrefix,
		SniffImage:       hls.SniffImage,
	}
}

// inviteCodec は招待コードと公開カード（既定は invite）。
type inviteCodec struct {
	Create           func(id *identity.Identity, name string, endpoints []string, ttl time.Duration, now time.Time) (string, error)
	Parse            func(code string, now time.Time) (*invite.Invite, error)
	ValidateEndpoint func(ep string) error
	// 公開カード（自動公開モード。4.14.1）
	CreateCard func(id *identity.Identity, name string, endpoints []string, now time.Time) (string, error)
	ParseCard  func(code string, now time.Time) (*invite.Invite, error)
}

func defaultInviteCodec() inviteCodec {
	return inviteCodec{
		Create:           invite.Create,
		Parse:            invite.Parse,
		ValidateEndpoint: invite.ValidateEndpoint,
		CreateCard:       invite.CreateCard,
		ParseCard:        invite.ParseCard,
	}
}

// doorDialer は相手の扉に依頼を送る（既定は tcpbind.DoorRequest。試験では偽物）。
// body は tcpbind.DoorRequestBody の形、答えは頭（AURA・AURN）を含む本体。
type doorDialer func(ctx context.Context, endpoint string, body []byte) ([]byte, error)
