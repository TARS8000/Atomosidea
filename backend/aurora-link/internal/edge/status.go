package edge

import (
	"math"
	"sort"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// Status は GET /internal/v1/status の応答（Docs/AuroraLink.md §4.7）。
type Status struct {
	NodeID        string          `json:"node_id"`
	NodeIDDisplay string          `json:"node_id_display"`
	Name          string          `json:"name"`
	Version       string          `json:"version"`
	TunnelIP      string          `json:"tunnel_ip"`
	Endpoints     []string        `json:"endpoints"`
	Listening     Listening       `json:"listening"`
	Settings      SettingsStatus  `json:"settings"`
	Isolation     IsolationStatus `json:"isolation"`
	ReportedUs    []ReportedUs    `json:"reported_us"`
	Peers         []PeerStatus    `json:"peers"`
	// TCP は TCP の待ち受けの守りが働いた回数と今の接続数（トンネルが数えられないときは無い）
	TCP *TCPStatus `json:"tcp,omitempty"`
	// Public は自動公開モード（4.14.9）
	Public PublicStatus `json:"public"`
}

// PublicStatus は自動公開モードの状態。Enabled は公開モードが ON で扉が開いている（全体が有効・孤立していない）。
// Peers は枠に数える自動の相手（隔離中も数える）の数。
type PublicStatus struct {
	Enabled      bool            `json:"enabled"`
	Peers        int             `json:"peers"`
	MaxPeers     int             `json:"max_peers"`
	Seeds        []string        `json:"seeds"`
	Blocked      []BlockedStatus `json:"blocked"`
	LastExchange int64           `json:"last_exchange"`
}

// BlockedStatus はブロックの一覧の 1 件（4.14.6）。
type BlockedStatus struct {
	NodeID        string `json:"node_id"`
	NodeIDDisplay string `json:"node_id_display"`
	Reason        string `json:"reason"`
	At            int64  `json:"at"`
}

// TCPStatus は tcpbind.Counters（管理者が攻撃を見るため。相手には出さない）。
type TCPStatus struct {
	Accepted     uint64 `json:"accepted"`
	Rejected     uint64 `json:"rejected"`
	AuthTimeouts uint64 `json:"auth_timeouts"`
	IdleTimeouts uint64 `json:"idle_timeouts"`
	BadFrames    uint64 `json:"bad_frames"`
	DialFailures uint64 `json:"dial_failures"`
	DialRefused  uint64 `json:"dial_refused"`
	Evicted      uint64 `json:"evicted"`
	PreAuthHeld  uint64 `json:"pre_auth_held"`
	Throttled    uint64 `json:"throttled"`
	SendIdle     uint64 `json:"send_idle"`
	Disconnected uint64 `json:"disconnected"`
	RateLimited  uint64 `json:"rate_limited"`
	// 扉（自動公開モード。4.14.2）
	DoorRequests uint64 `json:"door_requests"`
	DoorAccepted uint64 `json:"door_accepted"`
	DoorRefused  uint64 `json:"door_refused"`
	DoorLimited  uint64 `json:"door_limited"`
	// WebSocket の道（4.3.1）
	WSAccepted  uint64 `json:"ws_accepted"`
	WSRefused   uint64 `json:"ws_refused"`
	WSBadFrames uint64 `json:"ws_bad_frames"`
	Inbound     int    `json:"inbound"`
	Pending     int    `json:"pending"`
	Outbound    int    `json:"outbound"`
}

// tcpCounters はトンネルが TCP の数を出せるとき（本物の *tunnel.Tunnel）だけ使う。
type tcpCounters interface {
	TCPCounters() tcpbind.Counters
}

func tcpStatus(c tcpbind.Counters) *TCPStatus {
	return &TCPStatus{
		Accepted: c.Accepted, Rejected: c.Rejected, AuthTimeouts: c.AuthTimeouts, IdleTimeouts: c.IdleTimeouts,
		BadFrames: c.BadFrames, DialFailures: c.DialFailures, DialRefused: c.DialRefused, Evicted: c.Evicted,
		PreAuthHeld: c.PreAuthHeld, Throttled: c.Throttled, SendIdle: c.SendIdle, Disconnected: c.Disconnected, RateLimited: c.RateLimited,
		DoorRequests: c.DoorRequests, DoorAccepted: c.DoorAccepted, DoorRefused: c.DoorRefused, DoorLimited: c.DoorLimited,
		WSAccepted: c.WSAccepted, WSRefused: c.WSRefused, WSBadFrames: c.WSBadFrames,
		Inbound: c.Inbound, Pending: c.Pending, Outbound: c.Outbound,
	}
}

// Listening は外側のポート。
type Listening struct {
	UDP int  `json:"udp"`
	TCP int  `json:"tcp"`
	Up  bool `json:"up"`
}

// IsolationStatus は自分の孤立（解除コードのハッシュは出さない）。
type IsolationStatus struct {
	Isolated bool   `json:"isolated"`
	Reason   string `json:"reason"`
	Source   string `json:"source"`
	Since    int64  `json:"since"`
}

// ReportedUs は「この鯖を隔離した」と知らせてきた相手。
type ReportedUs struct {
	By     string `json:"by"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// SettingsStatus は状態に載せる設定。state.json では省く（omitempty）アプリ・チームの 2 つずつの設定も、ここでは必ず載せる
// （浅い方のフィールドが勝つ）。
type SettingsStatus struct {
	store.Settings
	AppsViewEnabled   bool `json:"apps_view_enabled"`
	AppsShareEnabled  bool `json:"apps_share_enabled"`
	TeamsViewEnabled  bool `json:"teams_view_enabled"`
	TeamsShareEnabled bool `json:"teams_share_enabled"`
	// 音楽・静的サイト（4.17）。決めていなければ動画・ゲームと同じ値
	MusicShareEnabled bool `json:"music_share_enabled"`
	SitesShareEnabled bool `json:"sites_share_enabled"`
}

// PeerStatus は相手 1 件の状態。
type PeerStatus struct {
	NodeID        string   `json:"node_id"`
	NodeIDDisplay string   `json:"node_id_display"`
	Name          string   `json:"name"`
	Endpoints     []string `json:"endpoints"`
	Enabled       bool     `json:"enabled"`
	// Active は今やりとりしてよい相手か（有効・未隔離。自動の相手は公開モードが ON のときだけ。edge の peerActive）。
	// core はこれが偽の相手を利用者に見せない（無い＝前の版の edge なら見ない）
	Active         bool `json:"active"`
	AllowView      bool `json:"allow_view"`
	AllowShare     bool `json:"allow_share"`
	AllowAppsView  bool `json:"allow_apps_view"`
	AllowAppsShare bool `json:"allow_apps_share"`
	// RemoteApps は相手が最後の心拍・hello で「この鯖にアプリを見せている」と知らせてきたか（メモリだけ）
	RemoteApps      bool `json:"remote_apps"`
	AllowTeamsView  bool `json:"allow_teams_view"`
	AllowTeamsShare bool `json:"allow_teams_share"`
	// RemoteTeams は相手が最後の心拍・hello で「この鯖にチームを見せている」と知らせてきたか（メモリだけ。4.15.1）
	RemoteTeams bool `json:"remote_teams"`
	// RemoteMusic は相手が最後の心拍・hello で「この鯖に音楽を見せている」と知らせてきたか（メモリだけ。4.16.1）
	RemoteMusic bool `json:"remote_music"`
	// AllowLogin はこの相手とのログイン共有をこちらでオンにしているか、RemoteLogin は相手もオンと知らせてきたか（メモリだけ。
	// Docs/AuroraLogin.md）
	AllowLogin       bool         `json:"allow_login"`
	RemoteLogin      bool         `json:"remote_login"`
	Quarantined      bool         `json:"quarantined"`
	QuarantineReason string       `json:"quarantine_reason"`
	QuarantinedAt    int64        `json:"quarantined_at"`
	Online           bool         `json:"online"`
	Endpoint         string       `json:"endpoint"`
	LastHandshake    int64        `json:"last_handshake"`
	LastHeartbeat    int64        `json:"last_heartbeat"`
	RemoteStatus     string       `json:"remote_status"`
	RemoteVersion    string       `json:"remote_version"`
	RxBytes          uint64       `json:"rx_bytes"`
	TxBytes          uint64       `json:"tx_bytes"`
	Score            float64      `json:"score"`
	Reports          []PeerReport `json:"reports"`
	AddedAt          int64        `json:"added_at"`
	// VerifiedAt は鍵のピン留めの mTLS が初めて通った時刻（0 ならまだ一度もつながっていない）
	VerifiedAt int64 `json:"verified_at"`
	// 自動公開モード（4.14.9）：Origin は "invite"（招待で足した）か "public"（自動で足した）、
	// IntroducedBy は紹介で足したときに教えてくれた相手のノード ID、RemotePublic は相手が公開モードと知らせてきたか（メモリだけ）
	Origin       string `json:"origin"`
	IntroducedBy string `json:"introduced_by"`
	RemotePublic bool   `json:"remote_public"`
}

// PeerReport はほかの鯖からの「この相手を隔離した」という知らせ。
type PeerReport struct {
	By     string `json:"by"`
	Reason string `json:"reason"`
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func finite(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// status は今の状態をまとめる。
func (n *Node) status() Status {
	snap := n.st.Snapshot()
	stats := n.statsByKey()
	now := n.now()
	st := Status{
		NodeID:        n.id.NodeID,
		NodeIDDisplay: identity.FormatNodeID(n.id.NodeID),
		Name:          snap.Settings.NodeName,
		Version:       n.cfg.Version,
		TunnelIP:      n.id.TunnelIP.String(),
		Endpoints:     append([]string{}, n.cfg.PublicEndpoints...),
		Listening:     Listening{UDP: n.cfg.UDPPort, TCP: n.cfg.TCPPort, Up: n.tun.IsUp()},
		Settings: SettingsStatus{Settings: snap.Settings, AppsViewEnabled: snap.Settings.AppsViewEnabled, AppsShareEnabled: snap.Settings.AppsShareEnabled,
			TeamsViewEnabled: snap.Settings.TeamsViewEnabled, TeamsShareEnabled: snap.Settings.TeamsShareEnabled,
			MusicShareEnabled: snap.Settings.MusicShared(), SitesShareEnabled: snap.Settings.SitesShared()},
		Isolation: IsolationStatus{
			Isolated: n.isIsolated(snap),
			Reason:   snap.Isolation.Reason,
			Source:   snap.Isolation.Source,
			Since:    snap.Isolation.Since,
		},
		ReportedUs: []ReportedUs{},
		Peers:      []PeerStatus{},
		Public: PublicStatus{
			Enabled:      n.doorOpen.Load() && n.publicOpen(snap),
			MaxPeers:     MaxPublicPeers,
			Seeds:        append([]string{}, n.cfg.PublicSeeds...),
			Blocked:      []BlockedStatus{},
			LastExchange: n.lastExchange.Load(),
		},
	}
	st.Public.Peers = countPublic(&snap)
	for _, b := range snap.PublicBlocked {
		st.Public.Blocked = append(st.Public.Blocked, BlockedStatus{
			NodeID: b.NodeID, NodeIDDisplay: identity.FormatNodeID(b.NodeID), Reason: b.Reason, At: b.At,
		})
	}
	n.mu.Lock()
	for by, r := range n.reportedUs {
		st.ReportedUs = append(st.ReportedUs, ReportedUs{By: by, Reason: r.Reason, At: r.At})
	}
	n.mu.Unlock()
	sort.Slice(st.ReportedUs, func(i, j int) bool { return st.ReportedUs[i].At > st.ReportedUs[j].At })
	for _, p := range snap.Peers {
		st.Peers = append(st.Peers, n.peerStatus(snap, p, stats, now))
	}
	if tc, ok := n.tun.(tcpCounters); ok {
		st.TCP = tcpStatus(tc.TCPCounters())
	}
	return st
}

// peerStatus は相手 1 件の状態をまとめる。
func (n *Node) peerStatus(snap store.State, p store.Peer, stats map[[32]byte]tunnel.PeerStats, now time.Time) PeerStatus {
	ps := PeerStatus{
		NodeID:           p.NodeID,
		NodeIDDisplay:    identity.FormatNodeID(p.NodeID),
		Name:             p.Name,
		Endpoints:        append([]string{}, p.Endpoints...),
		Enabled:          p.Enabled,
		Active:           n.peerActive(snap, p),
		AllowView:        p.AllowView,
		AllowShare:       p.AllowShare,
		AllowAppsView:    p.AllowAppsView,
		AllowAppsShare:   p.AllowAppsShare,
		AllowTeamsView:   p.AllowTeamsView,
		AllowTeamsShare:  p.AllowTeamsShare,
		AllowLogin:       p.AllowLogin,
		Quarantined:      p.Quarantined,
		QuarantineReason: p.QuarantineReason,
		QuarantinedAt:    p.QuarantinedAt,
		VerifiedAt:       p.VerifiedAt,
		Score:            finite(n.mon.Score(p.NodeID)),
		Reports:          []PeerReport{},
		AddedAt:          p.AddedAt,
		Origin:           originInvite,
		IntroducedBy:     p.IntroducedBy,
	}
	if p.IsPublic() {
		ps.Origin = store.OriginPublic
	}
	n.mu.Lock()
	if reason, ok := n.memQuar[p.NodeID]; ok && !p.Quarantined {
		ps.Quarantined = true
		ps.QuarantineReason = reason
	}
	var hb time.Time
	if r := n.rt[p.NodeID]; r != nil {
		hb = r.lastHBRecv
		if r.lastHBSent.After(hb) {
			hb = r.lastHBSent
		}
		ps.RemoteStatus = r.remoteStatus
		ps.RemoteVersion = r.remoteVersion
		ps.RemoteApps = r.remoteApps
		ps.RemoteTeams = r.remoteTeams
		ps.RemoteMusic = r.remoteMusic
		ps.RemotePublic = r.remotePublic
		ps.RemoteLogin = r.remoteLogin
	}
	n.mu.Unlock()
	ps.LastHeartbeat = unixOrZero(hb)
	if _, key, ok := n.tunnelIPOf(p.WGPub); ok {
		if s, ok := stats[key]; ok {
			ps.Endpoint = s.Endpoint
			ps.LastHandshake = unixOrZero(s.LastHandshake)
			ps.RxBytes = s.RxBytes
			ps.TxBytes = s.TxBytes
		}
	}
	// 心拍の間隔を長くしている（AURORA_HEARTBEAT）ときは、その 3 倍までをオンラインとみなす。
	// 公開モードを OFF にした自動の相手はオンラインでない（peerActive）
	ps.Online = n.peerOnline(snap, p, stats, now)
	for by, reason := range n.mon.Reports(p.NodeID) {
		ps.Reports = append(ps.Reports, PeerReport{By: by, Reason: reason})
	}
	sort.Slice(ps.Reports, func(i, j int) bool { return ps.Reports[i].By < ps.Reports[j].By })
	return ps
}
