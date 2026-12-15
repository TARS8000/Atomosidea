// Package monitor は相手ごとの不正の兆候を点数にし、しきい値を超えた相手の隔離を決める。
// あわせて、自分の側の異常（内部 API の鍵の誤り・core からの決まりにない依頼）を数え、
// 自分を孤立させるべきか（トリップワイヤー）を決める。
//
// 点数は半減期（既定 10 分）で減っていく。一度の誤り（壊れた接続など）では隔離されず、
// 続けて・まとめて起きたときだけ隔離される。即時に隔離すべきもの（鍵の食い違い）は大きな重みにする。
package monitor

import (
	"sync"
	"time"
)

// Kind は出来事の種類。
type Kind string

const (
	// 相手からこちらへの依頼の異常
	KindUnknownPath    Kind = "unknown_path"    // 決まりにないパス
	KindBadMethod      Kind = "bad_method"      // 決まりにないメソッド
	KindTraversal      Kind = "traversal"       // "..", "%2e", "\\" などを含むパス
	KindRateLimited    Kind = "rate_limited"    // 回数の上限を超えた
	KindOversizeReq    Kind = "oversize_request" // 本文・ヘッダーが大きすぎる
	KindBadSignal      Kind = "bad_signal"      // signals の形が違う・送り手が違う
	KindIdentityMismatch Kind = "identity_mismatch" // トンネルの相手と mTLS の鍵が食い違う
	// 相手からの応答の異常
	KindInvalidResponse Kind = "invalid_response" // 形が違う（JSON・再生リスト・TS・画像）
	KindOversizeResp    Kind = "oversize_response"
	KindBadStatus       Kind = "bad_status"       // 決まりにない HTTP ステータス
	// 他の鯖からの知らせ
	KindPeerReport Kind = "peer_report"
	// 記録だけ（点数 0）
	KindQuarantine  Kind = "quarantine"
	KindRelease     Kind = "release"
	KindIsolation   Kind = "self_isolation"
	KindIsolationRelease Kind = "self_isolation_release"
	KindPeerIsolating Kind = "peer_isolating"
	KindReportedUs  Kind = "reported_us"
	KindTripwire    Kind = "tripwire"
	KindInfo        Kind = "info"
)

// Weights は種類ごとの点数（既定のしきい値 100）。
var Weights = map[Kind]float64{
	KindUnknownPath:      10,
	KindBadMethod:        10,
	KindTraversal:        50,
	KindRateLimited:      2,
	KindOversizeReq:      20,
	KindBadSignal:        20,
	KindIdentityMismatch: 1000,
	KindInvalidResponse:  25,
	KindOversizeResp:     25,
	KindBadStatus:        5,
}

// Event は記録した出来事。
type Event struct {
	Time   int64   `json:"time"` // Unix 秒
	NodeID string  `json:"node_id,omitempty"` // 自分の出来事なら空
	Kind   Kind    `json:"kind"`
	Detail string  `json:"detail"`
	Score  float64 `json:"score"` // 記録した直後のその相手の点数
}

// Options は Monitor の設定。
type Options struct {
	HalfLife  time.Duration // 既定 10 分
	Threshold float64       // 既定 100
	MaxEvents int           // 既定 500（古いものから捨てる）
	Now       func() time.Time
}

// Monitor は相手ごとの点数と出来事の記録。メソッドは並行に呼んでよい。
type Monitor struct {
	mu sync.Mutex
	// 実装が決める
}

// New は Monitor を作る。
func New(opts Options) *Monitor { panic("TODO") }

// SetThreshold は隔離のしきい値を変える（設定の変更で呼ぶ）。
func (m *Monitor) SetThreshold(t float64) { panic("TODO") }

// Record は相手 nodeID の出来事を記録し、点数を加える。tripped は点数がしきい値以上になったとき true
// （同じ相手について Reset されるまで true を返し続けてよい。隔離するかは呼び出し側が決める）。
// detail は 200 文字までに切る。
func (m *Monitor) Record(nodeID string, kind Kind, detail string) (score float64, tripped bool) { panic("TODO") }

// Log は点数を変えずに出来事だけ記録する（nodeID は空でもよい）。
func (m *Monitor) Log(nodeID string, kind Kind, detail string) { panic("TODO") }

// Score は今の点数（半減期で減らした値）。
func (m *Monitor) Score(nodeID string) float64 { panic("TODO") }

// Reset は相手の点数と知らせを消す（隔離を解いたとき）。
func (m *Monitor) Reset(nodeID string) { panic("TODO") }

// Events は新しい順に最大 limit 件の出来事を返す。
func (m *Monitor) Events(limit int) []Event { panic("TODO") }

// AddReport は reporter から「target を隔離した」と知らされたことを記録し、
// 24 時間以内に target を知らせてきた別々の鯖の数を返す。
func (m *Monitor) AddReport(reporter, target, reason string) (distinctReporters int) { panic("TODO") }

// Reports は target についての知らせ（reporter のノード ID → 理由）。
func (m *Monitor) Reports(target string) map[string]string { panic("TODO") }

// RateLimiter は相手ごとのトークンバケット。
type RateLimiter struct {
	mu sync.Mutex
	// 実装が決める
}

// NewRateLimiter は 1 秒に rate 回・最大 burst 回のバケットを相手ごとに持つ。
func NewRateLimiter(rate float64, burst int) *RateLimiter { panic("TODO") }

// Allow は 1 回分を使えれば true。
func (r *RateLimiter) Allow(key string) bool { panic("TODO") }

// Tripwire は時間窓の中の回数がしきい値に達したかを数える（自分を孤立させる判断に使う）。
type Tripwire struct {
	mu sync.Mutex
	// 実装が決める
}

// NewTripwire は window の中で count 回起きたら発火するトリップワイヤーを作る。
func NewTripwire(name string, count int, window time.Duration, now func() time.Time) *Tripwire { panic("TODO") }

// Hit は 1 回記録し、発火したら true。
func (t *Tripwire) Hit() bool { panic("TODO") }

// Name はトリップワイヤーの名前。
func (t *Tripwire) Name() string { panic("TODO") }
