// Package monitor は相手ごとの不正の兆候を点数にし、しきい値を超えた相手の隔離を決める。
// あわせて、自分の側の異常（内部 API の鍵の誤り・core からの決まりにない依頼）を数え、
// 自分を孤立させるべきか（トリップワイヤー）を決める。
//
// 点数は半減期（既定 10 分）で減っていく。一度の誤り（壊れた接続など）では隔離されず、
// 続けて・まとめて起きたときだけ隔離される。即時に隔離すべきもの（鍵の食い違い）は大きな重みにする。
//
// どの型もメソッドは並行に呼んでよい。呼び返し（コールバック）はしない。覚える数にはすべて上限がある。
package monitor

import (
	"container/list"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"aurora-link/internal/protocol"
)

// Kind は出来事の種類。
type Kind string

const (
	// 相手からこちらへの依頼の異常
	KindUnknownPath      Kind = "unknown_path"      // 決まりにないパス
	KindBadMethod        Kind = "bad_method"        // 決まりにないメソッド
	KindTraversal        Kind = "traversal"         // "..", "%2e", "\\" などを含むパス
	KindRateLimited      Kind = "rate_limited"      // 回数の上限を超えた
	KindOversizeReq      Kind = "oversize_request"  // 本文・ヘッダーが大きすぎる
	KindMalformedReq     Kind = "malformed_request" // HTTP として読めない依頼（net/http が 400・431・501 で断ったもの）
	KindBadSignal        Kind = "bad_signal"        // signals の形が違う・送り手が違う
	KindIdentityMismatch Kind = "identity_mismatch" // トンネルの相手と mTLS の鍵が食い違う
	// 相手からの応答の異常
	KindInvalidResponse Kind = "invalid_response" // 形が違う（JSON・再生リスト・TS・画像）
	KindOversizeResp    Kind = "oversize_response"
	KindBadStatus       Kind = "bad_status" // 決まりにない HTTP ステータス
	// KindAppBudget は相手の 1 アプリのファイルの数・合計の大きさが予算を超えた（Docs/AuroraLink.md 4.13.5。知らせには載せない）
	KindAppBudget Kind = "app_budget"
	// 他の鯖からの知らせ
	KindPeerReport Kind = "peer_report"
	// 記録だけ（点数 0）
	KindQuarantine       Kind = "quarantine"
	KindRelease          Kind = "release"
	KindIsolation        Kind = "self_isolation"
	KindIsolationRelease Kind = "self_isolation_release"
	KindPeerIsolating    Kind = "peer_isolating"
	KindReportedUs       Kind = "reported_us"
	KindTripwire         Kind = "tripwire"
	KindInfo             Kind = "info"
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：つながりを切る前に、ログインを切った・切れなかった（点数にしない）
	KindLoginEnd       Kind = "login_end"
	KindLoginEndFailed Kind = "login_end_failed"
	// 自動公開モード（Docs/AuroraLink.md 4.14。記録だけ・点数 0・別の記録には残さない）
	KindPublicAdded  Kind = "public_added"  // 扉・紹介・アドレスで繋ぐで自動の相手を足した
	KindPublicPruned Kind = "public_pruned" // 掃除で自動の相手を消した
)

// Weights は種類ごとの点数（既定のしきい値 100）。ここに無い種類は 0 点。
// 起動後に書き換えないこと（並行に読むので）。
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
	KindMalformedReq:     5,
	KindAppBudget:        5,
}

// Spacing は「この間隔より短く続いた同じ種類の出来事は数えない（点数にも記録にもしない）」という種類ごとの間隔。
// 正しい相手でも起こりうる弱い兆候（相手の鯖の不調・混雑）は、これだけでしきい値に届かないようにする
// （1 分に 1 回 5 点なら、半減期 10 分で多くても約 75 点）。起動後に書き換えないこと。
var Spacing = map[Kind]time.Duration{
	KindBadStatus:    time.Minute,
	KindRateLimited:  time.Minute,
	KindMalformedReq: time.Second,
	KindAppBudget:    time.Minute,
}

// critical は、相手の出来事に押し出されないよう別の記録に残す種類（数は相手の数で抑えられる）。
var critical = map[Kind]bool{
	KindQuarantine:       true,
	KindRelease:          true,
	KindIsolation:        true,
	KindIsolationRelease: true,
	KindTripwire:         true,
	KindPeerIsolating:    true,
	KindIdentityMismatch: true,
}

// IsCritical は kind が別の記録に残す種類か。
func IsCritical(k Kind) bool { return critical[k] }

// 既定値と上限。
const (
	DefaultHalfLife  = 10 * time.Minute
	DefaultThreshold = 100.0
	DefaultMaxEvents = 500
	MaxMaxEvents     = 100000 // Options.MaxEvents の上限
	// DefaultCriticalEvents は隔離・孤立化などの記録の数（ほかの出来事とは別に覚える）。
	DefaultCriticalEvents = 200
	// DefaultEventBudget は 1 つの相手（と自分）について 1 分に記録する出来事の数（隔離などは数えない）。
	// 超えた分は数だけ覚え、次に記録するときに「N 件を省いた」を残す。
	DefaultEventBudget = 30

	MaxTrackedPeers       = 4096           // 点数を覚える相手の数
	ReportTTL             = 24 * time.Hour // 知らせを覚えておく長さ
	MaxReportTargets      = 1024           // 知らせの対象の数
	MaxReportersPerTarget = 256            // 1 つの対象についての知らせ手の数

	DefaultRateLimiterKeys = 4096 // RateLimiter が覚えるキーの数
	MaxKeyBytes            = 256  // RateLimiter のキーの長さ（超えた分は切る）
	MaxTripwireCount       = 10000

	maxIDRunes   = 64
	maxKindRunes = 64
	maxScore     = 1e12 // 点数の上限（溢れ・無限大を避ける）
	minScore     = 1e-9 // これより小さい点数は 0 とみなして捨てる
)

// Event は記録した出来事。
type Event struct {
	Seq    uint64  `json:"seq"`               // 記録した順の番号（1 から。再起動で数え直す）
	Time   int64   `json:"time"`              // Unix 秒
	NodeID string  `json:"node_id,omitempty"` // 自分の出来事なら空
	Kind   Kind    `json:"kind"`
	Detail string  `json:"detail"`
	Score  float64 `json:"score"` // 記録した直後のその相手の点数
}

// Report は 1 件の知らせ（Reports の詳しい形）。
type Report struct {
	By     string `json:"by"`
	Reason string `json:"reason"`
	At     int64  `json:"at"` // こちらが受け取った時刻（Unix 秒）
}

// Options は Monitor の設定。
type Options struct {
	HalfLife  time.Duration // 既定 10 分
	Threshold float64       // 既定 100
	MaxEvents int           // 既定 500（古いものから捨てる）
	// EventBudget は相手ごとに 1 分に記録する出来事の数（既定 DefaultEventBudget、負なら制限なし）
	EventBudget int
	Now         func() time.Time
}

type peerScore struct {
	score float64
	at    time.Time          // score を計算した時刻
	last  map[Kind]time.Time // Spacing のある種類を最後に数えた時刻
}

// eventRing は出来事のリングバッファ。
type eventRing struct {
	events []Event
	head   int // 次に書く位置
	count  int // 入っている数
	max    int
}

func (r *eventRing) add(e Event) {
	if len(r.events) < r.max {
		r.events = append(r.events, e)
		r.head = len(r.events) % r.max
		r.count = len(r.events)
		return
	}
	r.events[r.head] = e
	r.head = (r.head + 1) % r.max
	r.count = r.max
}

// at は新しいほうから i 番目（0 がいちばん新しい）。
func (r *eventRing) at(i int) Event {
	idx := r.head - 1 - i
	for idx < 0 {
		idx += len(r.events)
	}
	return r.events[idx]
}

// budget は出来事の記録の数の上限（トークンバケット、1 分に n 回）。
type budget struct {
	tokens     float64
	last       time.Time
	suppressed int
}

type reportEntry struct {
	reason string
	at     time.Time
}

// Monitor は相手ごとの点数と出来事の記録。メソッドは並行に呼んでよい。
type Monitor struct {
	mu        sync.Mutex
	halfLife  time.Duration
	threshold float64
	now       func() time.Time

	scores  map[string]*peerScore
	reports map[string]map[string]reportEntry // 対象 → 知らせ手 → 中身

	events    []Event // ふつうの出来事のリングバッファ（ring.events と同じ。試験が見る）
	ring      eventRing
	crit      eventRing // 隔離・孤立化など
	seq       uint64
	maxEvents int
	budgetN   int
	budgets   map[string]*budget
}

// New は Monitor を作る。
func New(opts Options) *Monitor {
	m := &Monitor{
		halfLife:  opts.HalfLife,
		threshold: opts.Threshold,
		now:       opts.Now,
		maxEvents: opts.MaxEvents,
		scores:    make(map[string]*peerScore),
		reports:   make(map[string]map[string]reportEntry),
		budgetN:   opts.EventBudget,
		budgets:   make(map[string]*budget),
	}
	if m.budgetN == 0 {
		m.budgetN = DefaultEventBudget
	}
	if m.halfLife <= 0 {
		m.halfLife = DefaultHalfLife
	}
	if !validThreshold(m.threshold) {
		m.threshold = DefaultThreshold
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.maxEvents <= 0 {
		m.maxEvents = DefaultMaxEvents
	}
	if m.maxEvents > MaxMaxEvents {
		m.maxEvents = MaxMaxEvents
	}
	m.ring.max = m.maxEvents
	m.crit.max = DefaultCriticalEvents
	return m
}

func validThreshold(t float64) bool {
	return t > 0 && !math.IsInf(t, 0) && !math.IsNaN(t)
}

// SetThreshold は隔離のしきい値を変える（設定の変更で呼ぶ）。0 以下・NaN・無限大は無視する。
func (m *Monitor) SetThreshold(t float64) {
	if !validThreshold(t) {
		return
	}
	m.mu.Lock()
	m.threshold = t
	m.mu.Unlock()
}

// Threshold は今のしきい値。
func (m *Monitor) Threshold() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.threshold
}

// cleanID は相手の ID を整える（正しいノード ID はそのまま。おかしな値でも長さと文字を抑える）。
func cleanID(id string) string { return protocol.SanitizeText(id, maxIDRunes, false) }

func cleanDetail(s string) string { return protocol.SanitizeText(s, protocol.MaxReasonRunes, false) }

func cleanKind(k Kind) Kind { return Kind(protocol.SanitizeText(string(k), maxKindRunes, false)) }

func weightOf(k Kind) float64 {
	w := Weights[k]
	if math.IsNaN(w) || w < 0 {
		return 0
	}
	return math.Min(w, maxScore)
}

// decay は at の時点の score を now の時点に減らす（時計が戻ったときは減らさない）。
func (m *Monitor) decay(score float64, at, now time.Time) float64 {
	dt := now.Sub(at)
	if dt <= 0 || score == 0 {
		return score
	}
	v := score * math.Exp2(-dt.Seconds()/m.halfLife.Seconds())
	if v < minScore {
		return 0
	}
	return v
}

// currentLocked は nodeID の今の点数。
func (m *Monitor) currentLocked(nodeID string, now time.Time) float64 {
	ps := m.scores[nodeID]
	if ps == nil {
		return 0
	}
	return m.decay(ps.score, ps.at, now)
}

// Record は相手 nodeID の出来事を記録し、点数を加える。tripped は点数がしきい値以上になったとき true
// （同じ相手について Reset されるまで true を返し続けてよい。隔離するかは呼び出し側が決める）。
// detail は 200 文字までに切る。nodeID が空なら点数は付けず、出来事だけ記録する。
func (m *Monitor) Record(nodeID string, kind Kind, detail string) (score float64, tripped bool) {
	nodeID = cleanID(nodeID)
	kind = cleanKind(kind)
	detail = cleanDetail(detail)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if nodeID == "" {
		m.appendEventLocked(Event{Time: now.Unix(), Kind: kind, Detail: detail})
		return 0, false
	}
	ps := m.scores[nodeID]
	if ps == nil {
		m.makeRoomLocked(now)
		ps = &peerScore{at: now}
		m.scores[nodeID] = ps
	}
	if gap := Spacing[kind]; gap > 0 {
		if last, ok := ps.last[kind]; ok && now.Sub(last) < gap && !now.Before(last) {
			// 間隔の中の同じ種類は数えない
			cur := m.decay(ps.score, ps.at, now)
			return cur, cur >= m.threshold
		}
		if ps.last == nil {
			ps.last = make(map[Kind]time.Time)
		}
		ps.last[kind] = now
	}
	s := m.decay(ps.score, ps.at, now) + weightOf(kind)
	if s > maxScore {
		s = maxScore
	}
	ps.score = s
	if now.After(ps.at) {
		ps.at = now
	}
	m.appendEventLocked(Event{Time: now.Unix(), NodeID: nodeID, Kind: kind, Detail: detail, Score: s})
	return s, s >= m.threshold
}

// makeRoomLocked は覚える相手が上限に達していたら、点数のいちばん低い相手を忘れる
// （点数の高い＝危ない相手を覚えておくため）。
func (m *Monitor) makeRoomLocked(now time.Time) {
	if len(m.scores) < MaxTrackedPeers {
		return
	}
	victim := ""
	low := math.Inf(1)
	for id, ps := range m.scores {
		v := m.decay(ps.score, ps.at, now)
		if v == 0 {
			delete(m.scores, id)
			continue
		}
		if v < low {
			low, victim = v, id
		}
	}
	if len(m.scores) >= MaxTrackedPeers && victim != "" {
		delete(m.scores, victim)
	}
}

// appendEventLocked は出来事を記録する。隔離などは別の記録に、ほかは相手ごとの数の上限の中で記録する。
func (m *Monitor) appendEventLocked(e Event) {
	if critical[e.Kind] {
		m.seq++
		e.Seq = m.seq
		m.crit.add(e)
		return
	}
	if m.budgetN > 0 {
		b := m.budgetLocked(e.NodeID, e.Time)
		if b.tokens < 1 {
			b.suppressed++
			return
		}
		b.tokens--
		if b.suppressed > 0 {
			m.seq++
			m.ring.add(Event{Seq: m.seq, Time: e.Time, NodeID: e.NodeID, Kind: KindInfo,
				Detail: fmt.Sprintf("%d events suppressed (too many)", b.suppressed), Score: e.Score})
			b.suppressed = 0
		}
	}
	m.seq++
	e.Seq = m.seq
	m.ring.add(e)
	m.events = m.ring.events
}

// budgetLocked は nodeID の記録の数の上限（1 分に budgetN 回まで戻る）。
func (m *Monitor) budgetLocked(nodeID string, unix int64) *budget {
	now := time.Unix(unix, 0)
	b := m.budgets[nodeID]
	if b == nil {
		if len(m.budgets) >= MaxTrackedPeers {
			for k, old := range m.budgets {
				if old.suppressed == 0 {
					delete(m.budgets, k)
				}
				if len(m.budgets) < MaxTrackedPeers {
					break
				}
			}
			if len(m.budgets) >= MaxTrackedPeers {
				clear(m.budgets)
			}
		}
		b = &budget{tokens: float64(m.budgetN), last: now}
		m.budgets[nodeID] = b
		return b
	}
	if dt := now.Sub(b.last); dt > 0 {
		b.tokens = math.Min(float64(m.budgetN), b.tokens+dt.Minutes()*float64(m.budgetN))
		b.last = now
	}
	return b
}

// Log は点数を変えずに出来事だけ記録する（nodeID は空でもよい）。
func (m *Monitor) Log(nodeID string, kind Kind, detail string) {
	nodeID = cleanID(nodeID)
	kind = cleanKind(kind)
	detail = cleanDetail(detail)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := Event{Time: now.Unix(), NodeID: nodeID, Kind: kind, Detail: detail}
	if nodeID != "" {
		e.Score = m.currentLocked(nodeID, now)
	}
	m.appendEventLocked(e)
}

// Score は今の点数（半減期で減らした値）。
func (m *Monitor) Score(nodeID string) float64 {
	nodeID = cleanID(nodeID)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentLocked(nodeID, m.now())
}

// Tripped は今の点数がしきい値以上か。
func (m *Monitor) Tripped(nodeID string) bool {
	nodeID = cleanID(nodeID)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentLocked(nodeID, m.now()) >= m.threshold
}

// Reset は相手の点数と知らせを消す（隔離を解いたとき）。
func (m *Monitor) Reset(nodeID string) {
	nodeID = cleanID(nodeID)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.scores, nodeID)
	delete(m.reports, nodeID)
}

// Forget は相手を消したときに呼ぶ。Reset に加えて、その相手が送ってきた知らせも消す。
func (m *Monitor) Forget(nodeID string) {
	nodeID = cleanID(nodeID)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.scores, nodeID)
	delete(m.reports, nodeID)
	for target, byReporter := range m.reports {
		delete(byReporter, nodeID)
		if len(byReporter) == 0 {
			delete(m.reports, target)
		}
	}
}

// ForgetReporter は reporter が送ってきた知らせ（票）をすべて消す（reporter を隔離・無効にしたとき）。
// reporter 自身の点数と、reporter についての知らせは残す。
func (m *Monitor) ForgetReporter(reporter string) {
	reporter = cleanID(reporter)
	m.mu.Lock()
	defer m.mu.Unlock()
	for target, byReporter := range m.reports {
		delete(byReporter, reporter)
		if len(byReporter) == 0 {
			delete(m.reports, target)
		}
	}
}

// RetractReport は reporter の target についての知らせを消す（reporter の心拍から target が消えたとき）。
func (m *Monitor) RetractReport(reporter, target string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if byReporter := m.reports[target]; byReporter != nil {
		delete(byReporter, reporter)
		if len(byReporter) == 0 {
			delete(m.reports, target)
		}
	}
}

// Events は新しい順に最大 limit 件の出来事を返す（limit が 0 以下なら全部）。
// ふつうの出来事と隔離などの記録を、記録した順（Seq）に合わせて返す。
func (m *Monitor) Events(limit int) []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.ring.count + m.crit.count
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Event, 0, n)
	i, j := 0, 0
	for len(out) < n {
		switch {
		case i < m.ring.count && (j >= m.crit.count || m.ring.at(i).Seq > m.crit.at(j).Seq):
			out = append(out, m.ring.at(i))
			i++
		default:
			out = append(out, m.crit.at(j))
			j++
		}
	}
	return out
}

// EventsSince は Seq が since より大きい出来事を古い順に最大 limit 件返す（limit が 0 以下なら全部）。
// 読んだ最後の Seq を次の since にすれば、間に多くの出来事があっても隔離などを読み落とさない
// （ふつうの出来事はリングから押し出されたものは返せない）。
func (m *Monitor) EventsSince(since uint64, limit int) []Event {
	all := m.Events(0)
	out := make([]Event, 0, len(all))
	for k := len(all) - 1; k >= 0; k-- {
		if all[k].Seq > since {
			out = append(out, all[k])
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out
}

// AddReport は reporter から「target を隔離した」と知らされたことを記録し、
// 24 時間以内に target を知らせてきた別々の鯖の数を返す。
// ノード ID の形でないもの・自分で自分を知らせたものは数えない。同じ知らせ手の知らせは時刻と理由を更新する。
func (m *Monitor) AddReport(reporter, target, reason string) (distinctReporters int) {
	reason = cleanDetail(reason)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if !protocol.NodeIDRe.MatchString(target) {
		return 0
	}
	byReporter := m.reports[target]
	if byReporter != nil {
		m.pruneTargetLocked(target, byReporter, now)
		byReporter = m.reports[target]
	}
	if !protocol.NodeIDRe.MatchString(reporter) || reporter == target {
		return len(byReporter)
	}
	if byReporter == nil {
		m.makeReportRoomLocked(now)
		byReporter = make(map[string]reportEntry)
		m.reports[target] = byReporter
	}
	if _, ok := byReporter[reporter]; !ok && len(byReporter) >= MaxReportersPerTarget {
		// いちばん古い知らせを捨てる
		oldest := ""
		var oldestAt time.Time
		for r, e := range byReporter {
			if oldest == "" || e.at.Before(oldestAt) {
				oldest, oldestAt = r, e.at
			}
		}
		delete(byReporter, oldest)
	}
	byReporter[reporter] = reportEntry{reason: reason, at: now}
	return len(byReporter)
}

func expired(at, now time.Time) bool { return now.Sub(at) > ReportTTL }

// pruneTargetLocked は target の古い知らせを捨てる（空になれば対象ごと消す）。
func (m *Monitor) pruneTargetLocked(target string, byReporter map[string]reportEntry, now time.Time) {
	for r, e := range byReporter {
		if expired(e.at, now) {
			delete(byReporter, r)
		}
	}
	if len(byReporter) == 0 {
		delete(m.reports, target)
	}
}

// makeReportRoomLocked は対象の数が上限なら、古い知らせを捨て、それでも多ければ最後の知らせがいちばん古い対象を忘れる。
func (m *Monitor) makeReportRoomLocked(now time.Time) {
	if len(m.reports) < MaxReportTargets {
		return
	}
	for t, byReporter := range m.reports {
		m.pruneTargetLocked(t, byReporter, now)
	}
	if len(m.reports) < MaxReportTargets {
		return
	}
	victim := ""
	var victimAt time.Time
	for t, byReporter := range m.reports {
		var latest time.Time
		for _, e := range byReporter {
			if e.at.After(latest) {
				latest = e.at
			}
		}
		if victim == "" || latest.Before(victimAt) {
			victim, victimAt = t, latest
		}
	}
	delete(m.reports, victim)
}

// Reports は target についての知らせ（reporter のノード ID → 理由）。24 時間より古いものは含めない。
func (m *Monitor) Reports(target string) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make(map[string]string)
	for r, e := range m.reports[target] {
		if !expired(e.at, now) {
			out[r] = e.reason
		}
	}
	return out
}

// ReportList は target についての知らせを新しい順（同じ時刻はノード ID 順）に返す。24 時間より古いものは含めない。
func (m *Monitor) ReportList(target string) []Report {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make([]Report, 0, len(m.reports[target]))
	for r, e := range m.reports[target] {
		if !expired(e.at, now) {
			out = append(out, Report{By: r, Reason: e.reason, At: e.at.Unix()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].At != out[j].At {
			return out[i].At > out[j].At
		}
		return out[i].By < out[j].By
	})
	return out
}

// ReportCount は 24 時間以内に target を知らせてきた別々の鯖の数。
func (m *Monitor) ReportCount(target string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	n := 0
	for _, e := range m.reports[target] {
		if !expired(e.at, now) {
			n++
		}
	}
	return n
}

// RateLimiterOptions は RateLimiter の細かい設定。
type RateLimiterOptions struct {
	MaxKeys int              // 覚えるキーの数（既定 4096。超えたら最も長く使われていないキーを忘れる）
	Now     func() time.Time // 試験用
}

type bucket struct {
	key    string
	tokens float64
	last   time.Time
}

// RateLimiter は相手ごとのトークンバケット。
type RateLimiter struct {
	mu      sync.Mutex
	rate    float64 // 1 秒あたりに戻る回数
	burst   float64
	maxKeys int
	now     func() time.Time
	buckets map[string]*list.Element // 値は *bucket
	lru     *list.List               // 前ほど最近使った
}

// NewRateLimiter は 1 秒に rate 回・最大 burst 回のバケットを相手ごとに持つ。
func NewRateLimiter(rate float64, burst int) *RateLimiter {
	return NewRateLimiterWith(rate, burst, RateLimiterOptions{})
}

// NewRateLimiterWith は NewRateLimiter に覚えるキーの数と時計を指定できるもの。
// rate が負・NaN なら 0（戻らない）、burst が 1 未満なら 1。
func NewRateLimiterWith(rate float64, burst int, opts RateLimiterOptions) *RateLimiter {
	if math.IsNaN(rate) || rate < 0 {
		rate = 0
	}
	if rate > 1e9 {
		rate = 1e9
	}
	if burst < 1 {
		burst = 1
	}
	r := &RateLimiter{
		rate:    rate,
		burst:   float64(burst),
		maxKeys: opts.MaxKeys,
		now:     opts.Now,
		buckets: make(map[string]*list.Element),
		lru:     list.New(),
	}
	if r.maxKeys <= 0 {
		r.maxKeys = DefaultRateLimiterKeys
	}
	if r.now == nil {
		r.now = time.Now
	}
	return r
}

// Allow は 1 回分を使えれば true。
func (r *RateLimiter) Allow(key string) bool {
	return r.AllowAbove(key, 0)
}

// AllowAbove は 1 回分を使っても reserve 回分が残るときだけ使って true（残りを優先するほかの依頼のために取っておく）。
// reserve が負・NaN なら 0。
func (r *RateLimiter) AllowAbove(key string, reserve float64) bool {
	if math.IsNaN(reserve) || reserve < 0 {
		reserve = 0
	}
	if len(key) > MaxKeyBytes {
		key = key[:MaxKeyBytes]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	var b *bucket
	if el, ok := r.buckets[key]; ok {
		b = el.Value.(*bucket)
		r.lru.MoveToFront(el)
		if dt := now.Sub(b.last); dt > 0 {
			b.tokens = math.Min(r.burst, b.tokens+dt.Seconds()*r.rate)
			b.last = now
		}
	} else {
		for r.lru.Len() >= r.maxKeys {
			back := r.lru.Back()
			r.lru.Remove(back)
			delete(r.buckets, back.Value.(*bucket).key)
		}
		b = &bucket{key: key, tokens: r.burst, last: now}
		r.buckets[key] = r.lru.PushFront(b)
	}
	if b.tokens >= 1+reserve {
		b.tokens--
		return true
	}
	return false
}

// Forget は key のバケットを消す（相手を消したとき）。
func (r *RateLimiter) Forget(key string) {
	if len(key) > MaxKeyBytes {
		key = key[:MaxKeyBytes]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.buckets[key]; ok {
		r.lru.Remove(el)
		delete(r.buckets, key)
	}
}

// Len は覚えているキーの数。
func (r *RateLimiter) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lru.Len()
}

// Tripwire は時間窓の中の回数がしきい値に達したかを数える（自分を孤立させる判断に使う）。
type Tripwire struct {
	mu     sync.Mutex
	name   string
	count  int
	window time.Duration
	now    func() time.Time
	hits   []time.Time // 直近 count 回の時刻（リングバッファ）
	pos    int         // 次に書く位置（＝いちばん古い時刻の位置）
	filled int
}

// NewTripwire は window の中で count 回起きたら発火するトリップワイヤーを作る。
// count が 1 未満なら 1、window が 0 以下なら 1 分。now が nil なら time.Now。
func NewTripwire(name string, count int, window time.Duration, now func() time.Time) *Tripwire {
	if count < 1 {
		count = 1
	}
	if count > MaxTripwireCount {
		count = MaxTripwireCount
	}
	if window <= 0 {
		window = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &Tripwire{
		name:   protocol.SanitizeText(name, maxKindRunes, false),
		count:  count,
		window: window,
		now:    now,
		hits:   make([]time.Time, count),
	}
}

// Hit は 1 回記録し、発火したら true（窓の中に count 回以上あるあいだは true を返し続ける）。
func (t *Tripwire) Hit() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.hits[t.pos] = now
	t.pos = (t.pos + 1) % t.count
	if t.filled < t.count {
		t.filled++
	}
	if t.filled < t.count {
		return false
	}
	// pos はいま、直近 count 回のうちいちばん古い時刻を指す
	return now.Sub(t.hits[t.pos]) < t.window
}

// Reset は数えた回数を消す（孤立を解いたとき）。
func (t *Tripwire) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.hits {
		t.hits[i] = time.Time{}
	}
	t.pos = 0
	t.filled = 0
}

// Name はトリップワイヤーの名前。
func (t *Tripwire) Name() string { return t.name }
