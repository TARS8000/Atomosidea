// Package store は edge の設定と状態（相手の一覧・隔離・自分の孤立）を DataDir/state.json に保存する。
//
// 書き込みは一時ファイル → fsync → rename（identity.WriteFileAtomic）。読み込みに失敗したら起動しない
// （壊れた設定で黙って全部つなぐより、止まるほうが安全）。
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/protocol"
)

const FileName = "state.json"

// 上限。
const (
	StateVersion        = 1       // state.json の版
	MaxPeers            = 256     // 登録できる相手の数
	MaxFileBytes        = 4 << 20 // state.json の大きさ（相手 256 件でも十分に収まる）
	MaxSourceRunes      = 64      // Isolation.Source の長さ
	MinAlertThreshold   = 1       // Settings.AlertThreshold の範囲
	MaxAlertThreshold   = 10
	MinQuarantineThresh = 10.0 // Settings.QuarantineThreshold の範囲
	MaxQuarantineThresh = 10000.0
	DefaultNodeName     = "Atomosidea"
	MaxBlocked          = 256 // State.PublicBlocked の件数（超えたら古いものから落とす）
)

// OriginPublic は自動公開モードで自動で足した相手（Peer.Origin。空は招待で足した相手。Docs/AuroraLink.md 4.14）。
const OriginPublic = "public"

// アラート方針（他の鯖から「このノードを隔離した」と知らされたとき）。
const (
	AlertOff  = "off"  // 記録しない
	AlertWarn = "warn" // 記録して画面に出すだけ
	AlertAuto = "auto" // AlertThreshold 以上の別々の鯖が同じ相手を知らせたら、こちらでも隔離する
)

// Settings は管理者が画面で変えられる設定。
type Settings struct {
	Enabled             bool    `json:"enabled"`              // false なら Aurora-Link 全体を止める（ポートも閉じる）
	ShareEnabled        bool    `json:"share_enabled"`        // false ならどの相手にも自分の動画を見せない（音楽は MusicShared）
	NodeName            string  `json:"node_name"`            // 相手に見せる名前（64 文字まで）
	AlertPolicy         string  `json:"alert_policy"`         // AlertOff / AlertWarn / AlertAuto
	AlertThreshold      int     `json:"alert_threshold"`      // 1〜10
	QuarantineThreshold float64 `json:"quarantine_threshold"` // monitor のスコアがこれ以上で隔離（10〜10000）
	// ゲーム・静的サイト（アプリ。Docs/AuroraLink.md 4.13.1）。既定は OFF。omitempty なので、OFF のあいだは
	// 保存する中身が前の版と同じ（前の版の edge に戻せる。ON にしたまま戻すと知らない項目で起動しない）
	AppsViewEnabled  bool `json:"apps_view_enabled,omitempty"`  // この鯖の利用者が、ほかの鯖のアプリを見る（全体）
	AppsShareEnabled bool `json:"apps_share_enabled,omitempty"` // この鯖のゲームを相手に見せる（全体。静的サイトは SitesShared）
	// チーム（team-service。4.15.1）。既定は OFF。omitempty なので OFF のあいだは前の版と同じ中身
	TeamsViewEnabled  bool `json:"teams_view_enabled,omitempty"`  // この鯖の利用者が、ほかの鯖のチームを見る（全体）
	TeamsShareEnabled bool `json:"teams_share_enabled,omitempty"` // この鯖のチームを相手に見せる（全体）
	// PublicMode は自動公開モード（4.14）。既定は OFF。omitempty なので OFF のあいだは前の版と同じ中身
	PublicMode bool `json:"public_mode,omitempty"`
	// 公開するコンテンツのジャンル（4.17）。ShareEnabled は動画、AppsShareEnabled はゲーム、TeamsShareEnabled はチーム。
	// 音楽と静的サイトは、前の版ではそれぞれ動画・ゲームと 1 つの切り替えだった。nil（前の版の state.json・まだ別に決めていない）の
	// あいだは動画・ゲームの値に従う（MusicShared・SitesShared。前の版の画面・API で動画・ゲームを変えると一緒に変わる）。
	// 設定の API で値を送ったら、それからは別々（画面は保存のたびに 2 つとも送る）。
	MusicShareEnabled *bool `json:"music_share_enabled,omitempty"` // この鯖の音楽を相手に見せる（全体）
	SitesShareEnabled *bool `json:"sites_share_enabled,omitempty"` // この鯖の静的サイトを相手に見せる（全体）
}

// MusicShared はこの鯖の音楽を見せるか（決めていなければ動画と同じ）。
func (s Settings) MusicShared() bool {
	if s.MusicShareEnabled != nil {
		return *s.MusicShareEnabled
	}
	return s.ShareEnabled
}

// SitesShared はこの鯖の静的サイトを見せるか（決めていなければゲームと同じ）。
func (s Settings) SitesShared() bool {
	if s.SitesShareEnabled != nil {
		return *s.SitesShareEnabled
	}
	return s.AppsShareEnabled
}

// Peer は登録した相手。
type Peer struct {
	NodeID     string   `json:"node_id"`
	Name       string   `json:"name"`
	EdPub      string   `json:"ed"`
	WGPub      string   `json:"wg"`
	Endpoints  []string `json:"endpoints"`   // 招待にあった接続先（空なら相手からつないでくるのを待つ）
	Enabled    bool     `json:"enabled"`     // 管理者が「つなぐ」にしているか
	AllowView  bool     `json:"allow_view"`  // こちらの利用者が相手の動画を見るか
	AllowShare bool     `json:"allow_share"` // 相手にこちらの動画を見せるか
	// AllowAppsView はこちらの利用者が相手のゲーム・静的サイトを見るか（既定 OFF。4.13.1）
	AllowAppsView bool `json:"allow_apps_view,omitempty"`
	// AllowAppsShare は相手にこちらのゲーム・静的サイトを見せるか（既定 OFF。4.13.1）
	AllowAppsShare bool `json:"allow_apps_share,omitempty"`
	// AllowTeamsView はこちらの利用者が相手の公開チームを見るか（既定 OFF。4.15.1）
	AllowTeamsView bool `json:"allow_teams_view,omitempty"`
	// AllowTeamsShare は相手にこちらの公開チームを見せるか（既定 OFF。4.15.1）
	AllowTeamsShare  bool   `json:"allow_teams_share,omitempty"`
	Quarantined      bool   `json:"quarantined"`
	QuarantineReason string `json:"quarantine_reason,omitempty"`
	QuarantinedAt    int64  `json:"quarantined_at,omitempty"`
	// QuarantineKind は隔離のきっかけの種類（monitor.Kind の値か "report"・"isolating"）。心拍の reports に
	// 載せる（ほかの鯖に知らせる）かを決める。古い state.json では空（理由の文から判断する）
	QuarantineKind string `json:"quarantine_kind,omitempty"`
	// ReleasedAt は管理者が最後に隔離を解いた時刻（＋時計のずれの幅）。これ以前の時刻の「隔離した」という
	// 知らせでは、また隔離しない（管理者の判断を、同じ古い知らせで覆さない）
	ReleasedAt int64 `json:"released_at,omitempty"`
	// VerifiedAt は、この相手と鍵のピン留めの mTLS が初めて通った時刻（0 ならまだ一度も通っていない）
	VerifiedAt int64 `json:"verified_at,omitempty"`
	AddedAt    int64 `json:"added_at"`
	// Origin は相手を足した方法（空＝招待、OriginPublic＝自動公開モードで自動で足した。4.14）
	Origin string `json:"origin,omitempty"`
	// IntroducedBy はこの相手のカードを教えてくれた相手のノード ID（紹介で足したとき。扉・アドレスで繋いだときは空）
	IntroducedBy string `json:"introduced_by,omitempty"`
	// AllowLogin は相手とのログイン共有（Docs/AuroraLogin.md）をこちらでオンにしているか（既定 OFF。招待の相手だけ）。
	// 相手の利用者がこの鯖に入ること・この鯖の利用者が相手に入ることの両方に要る（相手の側でもオンが要る）
	AllowLogin bool `json:"allow_login,omitempty"`
}

// IsPublic は自動公開モードで自動で足した相手（自動の相手）か。
func (p *Peer) IsPublic() bool { return p.Origin == OriginPublic }

// Active は WireGuard に載せてよい相手か（有効・未隔離）。自分の孤立・全体停止は呼び出し側が別に見る。
func (p *Peer) Active() bool { return p.Enabled && !p.Quarantined }

// Quarantine は相手を隔離した印を付ける（理由は CleanReason で整える）。
func (p *Peer) Quarantine(reason string, at int64) {
	p.Quarantined = true
	p.QuarantineReason = CleanReason(reason)
	if at < 0 {
		at = 0
	}
	p.QuarantinedAt = at
}

// Unquarantine は隔離の印を消す。
func (p *Peer) Unquarantine() {
	p.Quarantined = false
	p.QuarantineReason = ""
	p.QuarantinedAt = 0
	p.QuarantineKind = ""
}

// TunnelIP は相手のトンネルのアドレス（WGPub が読めなければ ok=false）。
func (p *Peer) TunnelIP() (netip.Addr, bool) {
	k, err := identity.DecodeKey32(p.WGPub)
	if err != nil {
		return netip.Addr{}, false
	}
	return identity.TunnelIPFromWGPub(k), true
}

// Isolation は自分の孤立（感染の疑いなどで全部の相手と切った状態）。
type Isolation struct {
	Isolated        bool   `json:"isolated"`
	Reason          string `json:"reason,omitempty"`
	Source          string `json:"source,omitempty"` // "admin" / "cli" / "tripwire:<名前>" など
	Since           int64  `json:"since,omitempty"`
	ReleaseCodeHash string `json:"release_code_hash,omitempty"` // 解除コードの SHA-256（16 進）
}

// BlockedNode は自動公開モードのブロックの一覧の 1 件（扉でも紹介でも足さない鯖。4.14.6）。
type BlockedNode struct {
	NodeID string `json:"node_id"`
	Reason string `json:"reason,omitempty"`
	At     int64  `json:"at"`
}

// State は state.json の中身。
type State struct {
	Version   int       `json:"v"` // 1
	Settings  Settings  `json:"settings"`
	Peers     []Peer    `json:"peers"`
	Isolation Isolation `json:"isolation"`
	// PublicBlocked は自動公開モードのブロックの一覧（足した順。MaxBlocked 件まで。空のあいだは保存しない）
	PublicBlocked []BlockedNode `json:"public_blocked,omitempty"`
}

// Block は nodeID をブロックの一覧に入れる（理由は CleanReason で整える）。すでにあれば理由と時刻を
// 新しくして末尾に移す。MaxBlocked を超えたら古いもの（先頭）から落とす。
func (st *State) Block(nodeID, reason string, at int64) {
	if at < 0 {
		at = 0
	}
	b := BlockedNode{NodeID: nodeID, Reason: CleanReason(reason), At: at}
	st.Unblock(nodeID)
	st.PublicBlocked = append(st.PublicBlocked, b)
	if n := len(st.PublicBlocked) - MaxBlocked; n > 0 {
		st.PublicBlocked = append(st.PublicBlocked[:0:0], st.PublicBlocked[n:]...)
	}
}

// Unblock は nodeID をブロックの一覧から外す。無ければ false。
func (st *State) Unblock(nodeID string) bool {
	for i := range st.PublicBlocked {
		if st.PublicBlocked[i].NodeID == nodeID {
			st.PublicBlocked = append(st.PublicBlocked[:i:i], st.PublicBlocked[i+1:]...)
			if len(st.PublicBlocked) == 0 {
				st.PublicBlocked = nil
			}
			return true
		}
	}
	return false
}

// IsBlocked は nodeID がブロックの一覧にあるか。
func (st *State) IsBlocked(nodeID string) bool {
	for i := range st.PublicBlocked {
		if st.PublicBlocked[i].NodeID == nodeID {
			return true
		}
	}
	return false
}

// FindPeer は nodeID の相手へのポインタ（State の中を直接指す）を返す。Update の fn の中で使う。
func (st *State) FindPeer(nodeID string) *Peer {
	for i := range st.Peers {
		if st.Peers[i].NodeID == nodeID {
			return &st.Peers[i]
		}
	}
	return nil
}

// RemovePeer は nodeID の相手を消す。いなければ false。
func (st *State) RemovePeer(nodeID string) bool {
	for i := range st.Peers {
		if st.Peers[i].NodeID == nodeID {
			st.Peers = append(st.Peers[:i:i], st.Peers[i+1:]...)
			return true
		}
	}
	return false
}

// CleanName は名前（ノード名・相手の名前）を保存できる形に整える。
func CleanName(s string) string { return protocol.SanitizeText(s, protocol.MaxNameRunes, false) }

// CleanReason は隔離・孤立の理由を保存できる形に整える。
func CleanReason(s string) string { return protocol.SanitizeText(s, protocol.MaxReasonRunes, false) }

// CleanSource は孤立の入口（Isolation.Source）を保存できる形に整える。
func CleanSource(s string) string { return protocol.SanitizeText(s, MaxSourceRunes, false) }

// DefaultState は最初の状態（全体は有効・共有は有効・相手なし・方針 auto・しきい値 2・隔離スコア 100）。
func DefaultState(nodeName string) State {
	name := CleanName(nodeName)
	if name == "" {
		name = DefaultNodeName
	}
	return State{
		Version: StateVersion,
		Settings: Settings{
			Enabled:             true,
			ShareEnabled:        true,
			NodeName:            name,
			AlertPolicy:         AlertAuto,
			AlertThreshold:      2,
			QuarantineThreshold: 100,
		},
		Peers: []Peer{},
	}
}

// Store は state.json の読み書き。メソッドは並行に呼んでよい。
type Store struct {
	mu    sync.Mutex
	path  string
	state State
}

// Open は dir/state.json を読む。無ければ DefaultState(defaultName) で作る。
// 読めた中身は Validate で確かめ、誤りがあれば err を返す。
func Open(dir string, defaultName string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("store: empty data dir")
	}
	path := filepath.Join(dir, FileName)
	removeStaleTemps(dir)

	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		st := DefaultState(defaultName)
		if err := st.Validate(); err != nil {
			return nil, err
		}
		s := &Store{path: path, state: st}
		if err := s.save(st); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: stat %s: %w", FileName, err)
	}
	// シンボリックリンク・ディレクトリなどは読まない
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("store: %s is not a regular file", FileName)
	}
	if fi.Size() > MaxFileBytes {
		return nil, fmt.Errorf("store: %s is too large", FileName)
	}
	b, err := readLimited(path, MaxFileBytes)
	if err != nil {
		return nil, err
	}
	st, err := Decode(b)
	if err != nil {
		return nil, err
	}
	return &Store{path: path, state: st}, nil
}

// Decode は state.json の中身を読み（知らない項目・後ろのごみは誤り）、Validate で確かめる。
func Decode(b []byte) (State, error) {
	var st State
	if len(b) > MaxFileBytes {
		return State{}, errors.New("store: state too large")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return State{}, fmt.Errorf("store: parse %s: %w", FileName, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return State{}, fmt.Errorf("store: parse %s: trailing data", FileName)
	}
	if err := st.Validate(); err != nil {
		return State{}, err
	}
	if st.Peers == nil {
		st.Peers = []Peer{}
	}
	return st, nil
}

func readLimited(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", FileName, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fmt.Errorf("store: read %s: %w", FileName, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("store: %s is too large", FileName)
	}
	return b, nil
}

// removeStaleTemps は書きかけで残った一時ファイル（落ちたときのもの）を消す。
func removeStaleTemps(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, ".tmp-"+FileName+"-*"))
	if err != nil {
		return
	}
	for _, m := range matches {
		if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() {
			_ = os.Remove(m)
		}
	}
}

func (s *Store) save(st State) error {
	if st.Peers == nil {
		st.Peers = []Peer{}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("store: encode: %w", err)
	}
	b = append(b, '\n')
	if len(b) > MaxFileBytes {
		return errors.New("store: state too large")
	}
	if err := identity.WriteFileAtomic(s.path, b, 0o600); err != nil {
		return fmt.Errorf("store: write %s: %w", FileName, err)
	}
	return nil
}

// Path は state.json の場所。
func (s *Store) Path() string { return s.path }

// Snapshot は今の状態の複製（スライスも複製する）を返す。
func (s *Store) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Clone()
}

// Update は複製に fn を当て、Validate してから保存し、成功したときだけ置き換える。
// fn か Validate か保存が失敗したら、元の状態のまま err を返す。
func (s *Store) Update(fn func(*State) error) error {
	if fn == nil {
		return errors.New("store: nil update func")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	if err := s.save(next); err != nil {
		return err
	}
	// fn が next のスライスを持ち出していても中身が変わらないよう、もう一度複製して持つ
	s.state = next.Clone()
	if s.state.Peers == nil {
		s.state.Peers = []Peer{}
	}
	return nil
}

// Peer は nodeID の相手の複製を返す。
func (s *Store) Peer(nodeID string) (Peer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Peers {
		if s.state.Peers[i].NodeID == nodeID {
			return s.state.Peers[i].Clone(), true
		}
	}
	return Peer{}, false
}

// Clone は深い複製（スライスも複製する）。
func (st State) Clone() State {
	out := st
	if st.Peers != nil {
		out.Peers = make([]Peer, len(st.Peers))
		for i := range st.Peers {
			out.Peers[i] = st.Peers[i].Clone()
		}
	}
	if st.PublicBlocked != nil {
		out.PublicBlocked = append(make([]BlockedNode, 0, len(st.PublicBlocked)), st.PublicBlocked...)
	}
	return out
}

// Clone は深い複製。
func (p Peer) Clone() Peer {
	out := p
	if p.Endpoints != nil {
		out.Endpoints = append(make([]string, 0, len(p.Endpoints)), p.Endpoints...)
	}
	return out
}

// Validate は状態の形を確かめる（ノード ID の形と重複、鍵の長さ、接続先の形（invite.ValidateEndpoint）、
// 設定の範囲、名前の長さなど）。
func (st *State) Validate() error {
	if st.Version != StateVersion {
		return fmt.Errorf("store: unsupported version %d", st.Version)
	}
	if err := st.Settings.Validate(); err != nil {
		return err
	}
	if len(st.Peers) > MaxPeers {
		return fmt.Errorf("store: too many peers (max %d)", MaxPeers)
	}
	nodeIDs := make(map[string]bool, len(st.Peers))
	wgKeys := make(map[[32]byte]bool, len(st.Peers))
	tunnelIPs := make(map[netip.Addr]bool, len(st.Peers))
	for i := range st.Peers {
		p := &st.Peers[i]
		wg, err := p.validate()
		if err != nil {
			return fmt.Errorf("store: peer %d: %w", i, err)
		}
		if nodeIDs[p.NodeID] {
			return fmt.Errorf("store: peer %d: duplicate node id %s", i, p.NodeID)
		}
		nodeIDs[p.NodeID] = true
		if wgKeys[wg] {
			return fmt.Errorf("store: peer %s: duplicate wireguard key", p.NodeID)
		}
		wgKeys[wg] = true
		ip := identity.TunnelIPFromWGPub(wg)
		if tunnelIPs[ip] {
			return fmt.Errorf("store: peer %s: duplicate tunnel address", p.NodeID)
		}
		tunnelIPs[ip] = true
	}
	if err := validateBlocked(st.PublicBlocked); err != nil {
		return err
	}
	return st.Isolation.Validate()
}

// validateBlocked はブロックの一覧を確かめる（件数・ノード ID の形と重複・理由・時刻）。
func validateBlocked(bs []BlockedNode) error {
	if len(bs) > MaxBlocked {
		return fmt.Errorf("store: too many public_blocked (max %d)", MaxBlocked)
	}
	seen := make(map[string]bool, len(bs))
	for i := range bs {
		b := &bs[i]
		if !protocol.NodeIDRe.MatchString(b.NodeID) {
			return fmt.Errorf("store: public_blocked %d: bad node id", i)
		}
		if seen[b.NodeID] {
			return fmt.Errorf("store: public_blocked %d: duplicate node id %s", i, b.NodeID)
		}
		seen[b.NodeID] = true
		if b.Reason != CleanReason(b.Reason) {
			return fmt.Errorf("store: public_blocked %s: bad reason", b.NodeID)
		}
		if b.At < 0 {
			return fmt.Errorf("store: public_blocked %s: negative time", b.NodeID)
		}
	}
	return nil
}

// Validate は設定の範囲を確かめる。
func (s *Settings) Validate() error {
	switch s.AlertPolicy {
	case AlertOff, AlertWarn, AlertAuto:
	default:
		return errors.New("store: bad alert_policy")
	}
	if s.AlertThreshold < MinAlertThreshold || s.AlertThreshold > MaxAlertThreshold {
		return fmt.Errorf("store: alert_threshold must be %d..%d", MinAlertThreshold, MaxAlertThreshold)
	}
	// NaN もここで落ちる
	if !(s.QuarantineThreshold >= MinQuarantineThresh && s.QuarantineThreshold <= MaxQuarantineThresh) || math.IsInf(s.QuarantineThreshold, 0) {
		return fmt.Errorf("store: quarantine_threshold must be %g..%g", MinQuarantineThresh, MaxQuarantineThresh)
	}
	if s.NodeName == "" || s.NodeName != CleanName(s.NodeName) {
		return fmt.Errorf("store: node_name must be 1..%d printable characters without surrounding spaces", protocol.MaxNameRunes)
	}
	return nil
}

// validate は 1 件の相手を確かめ、WireGuard の公開鍵を返す。
func (p *Peer) validate() ([32]byte, error) {
	var zero [32]byte
	if !identity.ValidNodeID(p.NodeID) {
		return zero, errors.New("bad node id")
	}
	ed, err := identity.DecodeEdPub(p.EdPub)
	if err != nil {
		return zero, fmt.Errorf("%s: bad ed25519 key", p.NodeID)
	}
	// 表記がひと通りになるよう、標準 base64 の正規の形だけ受け付ける
	if identity.EncodeKey(ed) != p.EdPub {
		return zero, fmt.Errorf("%s: non-canonical ed25519 key", p.NodeID)
	}
	if identity.NodeIDFromEdPub(ed) != p.NodeID {
		return zero, fmt.Errorf("%s: node id does not match ed25519 key", p.NodeID)
	}
	wg, err := identity.DecodeKey32(p.WGPub)
	if err != nil {
		return zero, fmt.Errorf("%s: bad wireguard key", p.NodeID)
	}
	if identity.EncodeKey(wg[:]) != p.WGPub {
		return zero, fmt.Errorf("%s: non-canonical wireguard key", p.NodeID)
	}
	if wg == zero {
		return zero, fmt.Errorf("%s: zero wireguard key", p.NodeID)
	}
	if p.Name != CleanName(p.Name) {
		return zero, fmt.Errorf("%s: bad name", p.NodeID)
	}
	if len(p.Endpoints) > invite.MaxEndpoints {
		return zero, fmt.Errorf("%s: too many endpoints (max %d)", p.NodeID, invite.MaxEndpoints)
	}
	for j, ep := range p.Endpoints {
		if err := invite.ValidateEndpoint(ep); err != nil {
			return zero, fmt.Errorf("%s: endpoint %d: %w", p.NodeID, j, err)
		}
	}
	if !validText(p.QuarantineReason, protocol.MaxReasonRunes) {
		return zero, fmt.Errorf("%s: quarantine_reason too long or not utf-8", p.NodeID)
	}
	if !validText(p.QuarantineKind, MaxSourceRunes) {
		return zero, fmt.Errorf("%s: quarantine_kind too long or not utf-8", p.NodeID)
	}
	if p.QuarantinedAt < 0 || p.AddedAt < 0 || p.ReleasedAt < 0 || p.VerifiedAt < 0 {
		return zero, fmt.Errorf("%s: negative time", p.NodeID)
	}
	if p.Origin != "" && p.Origin != OriginPublic {
		return zero, fmt.Errorf("%s: bad origin", p.NodeID)
	}
	if p.IntroducedBy != "" && (!protocol.NodeIDRe.MatchString(p.IntroducedBy) || p.IntroducedBy == p.NodeID) {
		return zero, fmt.Errorf("%s: bad introduced_by", p.NodeID)
	}
	if p.AllowLogin && p.Origin != "" {
		return zero, fmt.Errorf("%s: login sharing requires an invited peer", p.NodeID)
	}
	return wg, nil
}

// Validate は自分の孤立の形を確かめる。
func (iso *Isolation) Validate() error {
	if !validText(iso.Reason, protocol.MaxReasonRunes) {
		return errors.New("store: isolation reason too long or not utf-8")
	}
	if !validText(iso.Source, MaxSourceRunes) {
		return errors.New("store: isolation source too long or not utf-8")
	}
	if iso.Since < 0 {
		return errors.New("store: negative isolation time")
	}
	if iso.ReleaseCodeHash != "" && !isLowerHex64(iso.ReleaseCodeHash) {
		return errors.New("store: release_code_hash must be 64 lowercase hex characters")
	}
	return nil
}

func validText(s string, maxRunes int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxRunes && !strings.ContainsRune(s, 0)
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
