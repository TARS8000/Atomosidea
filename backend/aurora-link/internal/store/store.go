// Package store は edge の設定と状態（相手の一覧・隔離・自分の孤立）を DataDir/state.json に保存する。
//
// 書き込みは一時ファイル → fsync → rename（identity.WriteFileAtomic）。読み込みに失敗したら起動しない
// （壊れた設定で黙って全部つなぐより、止まるほうが安全）。
package store

import "sync"

const FileName = "state.json"

// アラート方針（他の鯖から「このノードを隔離した」と知らされたとき）。
const (
	AlertOff  = "off"  // 記録しない
	AlertWarn = "warn" // 記録して画面に出すだけ
	AlertAuto = "auto" // AlertThreshold 以上の別々の鯖が同じ相手を知らせたら、こちらでも隔離する
)

// Settings は管理者が画面で変えられる設定。
type Settings struct {
	Enabled             bool    `json:"enabled"`              // false なら Aurora-Link 全体を止める（ポートも閉じる）
	ShareEnabled        bool    `json:"share_enabled"`        // false ならどの相手にも自分の動画を見せない
	NodeName            string  `json:"node_name"`            // 相手に見せる名前（64 文字まで）
	AlertPolicy         string  `json:"alert_policy"`         // AlertOff / AlertWarn / AlertAuto
	AlertThreshold      int     `json:"alert_threshold"`      // 1〜10
	QuarantineThreshold float64 `json:"quarantine_threshold"` // monitor のスコアがこれ以上で隔離（10〜10000）
}

// Peer は登録した相手。
type Peer struct {
	NodeID     string   `json:"node_id"`
	Name       string   `json:"name"`
	EdPub      string   `json:"ed"`
	WGPub      string   `json:"wg"`
	Endpoints  []string `json:"endpoints"` // 招待にあった接続先（空なら相手からつないでくるのを待つ）
	Enabled    bool     `json:"enabled"`     // 管理者が「つなぐ」にしているか
	AllowView  bool     `json:"allow_view"`  // こちらの利用者が相手の動画を見るか
	AllowShare bool     `json:"allow_share"` // 相手にこちらの動画を見せるか
	Quarantined      bool   `json:"quarantined"`
	QuarantineReason string `json:"quarantine_reason,omitempty"`
	QuarantinedAt    int64  `json:"quarantined_at,omitempty"`
	AddedAt          int64  `json:"added_at"`
}

// Active は WireGuard に載せてよい相手か（有効・未隔離）。自分の孤立・全体停止は呼び出し側が別に見る。
func (p *Peer) Active() bool { return p.Enabled && !p.Quarantined }

// Isolation は自分の孤立（感染の疑いなどで全部の相手と切った状態）。
type Isolation struct {
	Isolated        bool   `json:"isolated"`
	Reason          string `json:"reason,omitempty"`
	Source          string `json:"source,omitempty"` // "admin" / "cli" / "tripwire:<名前>" など
	Since           int64  `json:"since,omitempty"`
	ReleaseCodeHash string `json:"release_code_hash,omitempty"` // 解除コードの SHA-256（16 進）
}

// State は state.json の中身。
type State struct {
	Version   int       `json:"v"` // 1
	Settings  Settings  `json:"settings"`
	Peers     []Peer    `json:"peers"`
	Isolation Isolation `json:"isolation"`
}

// DefaultState は最初の状態（全体は有効・共有は有効・相手なし・方針 auto・しきい値 2・隔離スコア 100）。
func DefaultState(nodeName string) State {
	panic("TODO")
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
	panic("TODO")
}

// Snapshot は今の状態の複製（スライスも複製する）を返す。
func (s *Store) Snapshot() State {
	panic("TODO")
}

// Update は複製に fn を当て、Validate してから保存し、成功したときだけ置き換える。
// fn か Validate か保存が失敗したら、元の状態のまま err を返す。
func (s *Store) Update(fn func(*State) error) error {
	panic("TODO")
}

// Peer は nodeID の相手の複製を返す。
func (s *Store) Peer(nodeID string) (Peer, bool) {
	panic("TODO")
}

// Validate は状態の形を確かめる（ノード ID の形と重複、鍵の長さ、接続先の形（invite.ValidateEndpoint）、
// 設定の範囲、名前の長さなど）。
func (st *State) Validate() error {
	panic("TODO")
}
