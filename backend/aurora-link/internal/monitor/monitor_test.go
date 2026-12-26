package monitor

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock は並行に読んでよい試験用の時計。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// 試験用のノード ID（^[a-z2-7]{32}$）。
func nid(i int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := []byte(strings.Repeat("a", 32))
	for p := 31; i > 0 && p >= 0; p-- {
		b[p] = alphabet[i%32]
		i /= 32
	}
	return string(b)
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9*math.Max(1, math.Abs(b)) }

func TestDefaults(t *testing.T) {
	m := New(Options{HalfLife: -1, Threshold: math.NaN(), MaxEvents: -5})
	if m.halfLife != DefaultHalfLife || m.threshold != DefaultThreshold || m.maxEvents != DefaultMaxEvents || m.now == nil {
		t.Fatalf("defaults: %+v", m)
	}
	m = New(Options{MaxEvents: 1 << 30})
	if m.maxEvents != MaxMaxEvents {
		t.Fatalf("maxEvents = %d", m.maxEvents)
	}
}

func TestDecay(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	a := nid(1)
	s, tripped := m.Record(a, KindTraversal, "x")
	if s != 50 || tripped {
		t.Fatalf("record = %v %v", s, tripped)
	}
	clk.Add(10 * time.Minute)
	if got := m.Score(a); !near(got, 25) {
		t.Fatalf("after 1 half-life: %v", got)
	}
	clk.Add(10 * time.Minute)
	if got := m.Score(a); !near(got, 12.5) {
		t.Fatalf("after 2 half-lives: %v", got)
	}
	clk.Add(5 * time.Minute)
	want := 50 * math.Pow(0.5, 2.5)
	if got := m.Score(a); !near(got, want) {
		t.Fatalf("after 2.5 half-lives: %v want %v", got, want)
	}
	// 減った値に足す
	s, _ = m.Record(a, KindUnknownPath, "")
	if !near(s, want+10) {
		t.Fatalf("accumulate on decayed: %v", s)
	}
	// 時計が戻っても増えない・減らない
	clk.Add(-time.Hour)
	if got := m.Score(a); !near(got, want+10) {
		t.Fatalf("clock backwards: %v", got)
	}
	clk.Add(time.Hour)
	// とても長い時間で 0 になる
	clk.Add(1000 * time.Hour)
	if got := m.Score(a); got != 0 {
		t.Fatalf("long decay: %v", got)
	}
	// 知らない相手は 0
	if got := m.Score(nid(99)); got != 0 {
		t.Fatalf("unknown: %v", got)
	}
}

func TestCustomHalfLife(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now, HalfLife: time.Minute})
	m.Record(nid(1), KindTraversal, "")
	clk.Add(3 * time.Minute)
	if got := m.Score(nid(1)); !near(got, 50.0/8) {
		t.Fatalf("score = %v", got)
	}
}

func TestThresholdTrip(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	a := nid(1)
	for i := 0; i < 9; i++ {
		if _, tripped := m.Record(a, KindUnknownPath, ""); tripped {
			t.Fatalf("tripped at %d", i)
		}
	}
	s, tripped := m.Record(a, KindUnknownPath, "")
	if s != 100 || !tripped {
		t.Fatalf("10th: %v %v", s, tripped)
	}
	if !m.Tripped(a) {
		t.Fatal("Tripped() false")
	}
	// しきい値の直前まで減ると false
	clk.Add(time.Second)
	if m.Tripped(a) {
		t.Fatal("decayed below threshold must not be tripped")
	}
	// 鍵の食い違いは 1 回で
	b := nid(2)
	if _, tripped := m.Record(b, KindIdentityMismatch, ""); !tripped {
		t.Fatal("identity mismatch must trip immediately")
	}
	// 別の相手には影響しない
	if m.Score(nid(3)) != 0 {
		t.Fatal("other peer affected")
	}
	// 点数 0 の種類
	c := nid(4)
	for _, k := range []Kind{KindQuarantine, KindInfo, KindPeerReport, KindPublicAdded, KindPublicPruned, Kind("unknown")} {
		if s, tr := m.Record(c, k, ""); s != 0 || tr {
			t.Fatalf("%s: %v %v", k, s, tr)
		}
	}
}

func TestSetThreshold(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now, Threshold: 30})
	a := nid(1)
	if _, tr := m.Record(a, KindBadSignal, ""); tr {
		t.Fatal("20 < 30")
	}
	m.SetThreshold(20)
	if m.Threshold() != 20 || !m.Tripped(a) {
		t.Fatal("threshold not applied")
	}
	for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		m.SetThreshold(bad)
		if m.Threshold() != 20 {
			t.Fatalf("SetThreshold(%v) changed threshold", bad)
		}
	}
}

func TestReset(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	a, r1, r2 := nid(1), nid(2), nid(3)
	m.Record(a, KindIdentityMismatch, "")
	m.AddReport(r1, a, "x")
	m.AddReport(r2, a, "y")
	m.AddReport(a, r1, "a reports r1")
	m.Reset(a)
	if m.Score(a) != 0 || m.Tripped(a) {
		t.Fatal("score not reset")
	}
	if len(m.Reports(a)) != 0 || m.ReportCount(a) != 0 {
		t.Fatal("reports not reset")
	}
	// Reset はその相手が送った知らせは消さない
	if m.ReportCount(r1) != 1 {
		t.Fatal("Reset removed reports made by the peer")
	}
	// 出来事は残る
	if len(m.Events(0)) != 1 {
		t.Fatal("events must stay")
	}
	// Reset の後はまた 0 から
	if s, tr := m.Record(a, KindBadStatus, ""); s != 5 || tr {
		t.Fatalf("after reset: %v %v", s, tr)
	}
	// Forget はその相手が送った知らせも消す
	m.Forget(a)
	if m.ReportCount(r1) != 0 || m.Score(a) != 0 {
		t.Fatal("Forget incomplete")
	}
	if _, ok := m.reports[r1]; ok {
		t.Fatal("empty target map must be removed")
	}
}

func TestEventsOrderAndLimit(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now, MaxEvents: 5})
	if got := m.Events(10); len(got) != 0 || got == nil {
		t.Fatalf("empty events = %#v", got)
	}
	for i := 0; i < 3; i++ {
		m.Record(nid(1), KindUnknownPath, fmt.Sprint("e", i))
		clk.Add(time.Second)
	}
	m.Log("", KindIsolation, "self")
	ev := m.Events(0)
	if len(ev) != 4 {
		t.Fatalf("len = %d", len(ev))
	}
	if ev[0].Kind != KindIsolation || ev[0].NodeID != "" || ev[0].Score != 0 || ev[1].Detail != "e2" || ev[3].Detail != "e0" {
		t.Fatalf("order: %+v", ev)
	}
	if ev[3].Time != clk.Now().Unix()-3 || ev[3].NodeID != nid(1) || ev[3].Score != 10 {
		t.Fatalf("first event: %+v", ev[3])
	}
	if got := m.Events(2); len(got) != 2 || got[0].Kind != KindIsolation || got[1].Detail != "e2" {
		t.Fatalf("limit 2: %+v", got)
	}
	if got := m.Events(100); len(got) != 4 {
		t.Fatalf("limit 100: %d", len(got))
	}
	if got := m.Events(-1); len(got) != 4 {
		t.Fatalf("limit -1: %d", len(got))
	}
	// 返した中身を変えても記録は変わらない
	ev[0].Detail = "changed"
	if m.Events(1)[0].Detail != "self" {
		t.Fatal("Events aliases buffer")
	}
}

func TestEventsRingOverflow(t *testing.T) {
	m := New(Options{Now: newClock().Now, MaxEvents: 3})
	for i := 0; i < 3; i++ {
		m.Log("", KindInfo, fmt.Sprint(i))
	}
	got := m.Events(0)
	if len(got) != 3 || got[0].Detail != "2" || got[2].Detail != "0" {
		t.Fatalf("full: %+v", got)
	}
	for i := 3; i < 11; i++ {
		m.Log("", KindInfo, fmt.Sprint(i))
		got := m.Events(0)
		if len(got) != 3 {
			t.Fatalf("len = %d", len(got))
		}
		for j := 0; j < 3; j++ {
			if want := fmt.Sprint(i - j); got[j].Detail != want {
				t.Fatalf("after %d: got[%d] = %q want %q", i, j, got[j].Detail, want)
			}
		}
	}
	if len(m.events) != 3 {
		t.Fatalf("buffer grew to %d", len(m.events))
	}
}

func TestLogKeepsScore(t *testing.T) {
	m := New(Options{Now: newClock().Now})
	a := nid(1)
	m.Record(a, KindTraversal, "")
	m.Log(a, KindQuarantine, "quarantined")
	if m.Score(a) != 50 {
		t.Fatal("Log changed score")
	}
	ev := m.Events(1)[0]
	if ev.Kind != KindQuarantine || ev.Score != 50 || ev.NodeID != a {
		t.Fatalf("log event: %+v", ev)
	}
	// 点数を覚えていない相手の Log は相手を増やさない
	m.Log(nid(2), KindInfo, "")
	if _, ok := m.scores[nid(2)]; ok {
		t.Fatal("Log created score entry")
	}
}

func TestDetailSanitized(t *testing.T) {
	m := New(Options{Now: newClock().Now})
	m.Record(nid(1), KindBadSignal, "a\x00b‮c\nd\xff"+strings.Repeat("z", 500))
	ev := m.Events(1)[0]
	if strings.ContainsAny(ev.Detail, "\x00‮\n") || !strings.HasPrefix(ev.Detail, "abc d�") {
		t.Fatalf("detail = %q", ev.Detail[:20])
	}
	if n := len([]rune(ev.Detail)); n != 200 {
		t.Fatalf("detail runes = %d", n)
	}
	// 空の nodeID の Record は点数なしで記録だけ
	s, tr := m.Record("", KindTraversal, "self")
	if s != 0 || tr || m.Events(1)[0].NodeID != "" || m.Events(1)[0].Kind != KindTraversal {
		t.Fatal("empty node id")
	}
	// おかしな nodeID は整えてから使う（長さが抑えられる）
	m.Record(strings.Repeat("x", 1000)+"\x00", KindBadStatus, "")
	if n := len(m.Events(1)[0].NodeID); n > maxIDRunes {
		t.Fatalf("node id len = %d", n)
	}
}

func TestTrackedPeersBounded(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now, MaxEvents: 10})
	danger := nid(0)
	m.Record(danger, KindIdentityMismatch, "")
	for i := 1; i <= MaxTrackedPeers+50; i++ {
		m.Record(nid(i), KindRateLimited, "")
	}
	if n := len(m.scores); n > MaxTrackedPeers {
		t.Fatalf("tracked = %d", n)
	}
	if m.Score(danger) < 1000 {
		t.Fatal("high-score peer must not be evicted")
	}
	// 最新の相手も覚えている
	if m.Score(nid(MaxTrackedPeers+50)) == 0 {
		t.Fatal("newest peer evicted")
	}
}

func TestReportsDistinct(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	target, r1, r2, r3 := nid(1), nid(2), nid(3), nid(4)
	if n := m.AddReport(r1, target, "bad"); n != 1 {
		t.Fatalf("n = %d", n)
	}
	if n := m.AddReport(r1, target, "bad again"); n != 1 {
		t.Fatalf("same reporter twice: %d", n)
	}
	if n := m.AddReport(r2, target, "x"); n != 2 {
		t.Fatalf("n = %d", n)
	}
	// 自分で自分を・形の違う ID は数えない
	if n := m.AddReport(target, target, "self"); n != 2 {
		t.Fatalf("self report: %d", n)
	}
	if n := m.AddReport("NOT-A-NODE", target, "x"); n != 2 {
		t.Fatalf("bad reporter: %d", n)
	}
	if n := m.AddReport(r3, "bad target", "x"); n != 0 {
		t.Fatalf("bad target: %d", n)
	}
	if len(m.reports) != 1 {
		t.Fatalf("targets = %d", len(m.reports))
	}
	got := m.Reports(target)
	if len(got) != 2 || got[r1] != "bad again" || got[r2] != "x" {
		t.Fatalf("reports = %v", got)
	}
	got[r3] = "injected"
	if m.ReportCount(target) != 2 {
		t.Fatal("Reports aliases internal map")
	}
	// 理由は整える
	m.AddReport(r3, target, "a‮b\x00"+strings.Repeat("c", 300))
	if r := m.Reports(target)[r3]; len([]rune(r)) != 200 || strings.ContainsAny(r, "‮\x00") {
		t.Fatalf("reason not sanitized: %q", r[:10])
	}
}

func TestReportsExpire(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	target, r1, r2 := nid(1), nid(2), nid(3)
	m.AddReport(r1, target, "a")
	clk.Add(12 * time.Hour)
	if n := m.AddReport(r2, target, "b"); n != 2 {
		t.Fatalf("n = %d", n)
	}
	clk.Add(12 * time.Hour) // r1 はちょうど 24 時間：まだ数える
	if n := m.ReportCount(target); n != 2 {
		t.Fatalf("at 24h: %d", n)
	}
	clk.Add(time.Second) // r1 は 24 時間を超えた
	if n := m.ReportCount(target); n != 1 {
		t.Fatalf("after 24h: %d", n)
	}
	if got := m.Reports(target); len(got) != 1 || got[r2] != "b" {
		t.Fatalf("reports = %v", got)
	}
	if got := m.ReportList(target); len(got) != 1 || got[0].By != r2 {
		t.Fatalf("list = %v", got)
	}
	// 同じ知らせ手がまた知らせると時刻が新しくなる
	if n := m.AddReport(r1, target, "a2"); n != 2 {
		t.Fatalf("refresh: %d", n)
	}
	clk.Add(12 * time.Hour)
	if n := m.ReportCount(target); n != 1 { // r2 は 36 時間前
		t.Fatalf("after 36h: %d", n)
	}
	clk.Add(13 * time.Hour)
	if n := m.ReportCount(target); n != 0 {
		t.Fatalf("all expired: %d", n)
	}
	// 次の AddReport で古いものが掃除される
	m.AddReport(nid(9), nid(8), "z")
	m.AddReport(nid(9), target, "z")
	if n := len(m.reports[target]); n != 1 {
		t.Fatalf("stale entries kept: %d", n)
	}
}

func TestReportList(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	target := nid(1)
	m.AddReport(nid(3), target, "first")
	clk.Add(time.Minute)
	m.AddReport(nid(5), target, "second")
	m.AddReport(nid(4), target, "second-b")
	got := m.ReportList(target)
	if len(got) != 3 || got[0].By != nid(4) || got[1].By != nid(5) || got[2].By != nid(3) || got[2].Reason != "first" {
		t.Fatalf("list = %+v", got)
	}
	if got[0].At != clk.Now().Unix() {
		t.Fatalf("at = %d", got[0].At)
	}
	if got := m.ReportList(nid(99)); got == nil || len(got) != 0 {
		t.Fatalf("empty list = %#v", got)
	}
}

func TestReportsBounded(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	target := nid(1)
	for i := 0; i < MaxReportersPerTarget+20; i++ {
		clk.Add(time.Millisecond)
		m.AddReport(nid(1000+i), target, "x")
	}
	if n := m.ReportCount(target); n != MaxReportersPerTarget {
		t.Fatalf("reporters = %d", n)
	}
	// いちばん古い知らせ手から捨てる
	if _, ok := m.Reports(target)[nid(1000)]; ok {
		t.Fatal("oldest reporter not evicted")
	}
	if _, ok := m.Reports(target)[nid(1000+MaxReportersPerTarget+19)]; !ok {
		t.Fatal("newest reporter evicted")
	}

	for i := 0; i < MaxReportTargets+20; i++ {
		clk.Add(time.Millisecond)
		m.AddReport(nid(2), nid(5000+i), "x")
	}
	if n := len(m.reports); n > MaxReportTargets {
		t.Fatalf("targets = %d", n)
	}
	if m.ReportCount(nid(5000+MaxReportTargets+19)) != 1 {
		t.Fatal("newest target missing")
	}
}

func TestRateLimiterBurstAndRefill(t *testing.T) {
	clk := newClock()
	r := NewRateLimiterWith(2, 3, RateLimiterOptions{Now: clk.Now})
	for i := 0; i < 3; i++ {
		if !r.Allow("a") {
			t.Fatalf("burst %d denied", i)
		}
	}
	if r.Allow("a") {
		t.Fatal("over burst allowed")
	}
	// 別のキーは別のバケット
	if !r.Allow("b") {
		t.Fatal("other key denied")
	}
	// 0.4 秒では 0.8 回分：まだだめ
	clk.Add(400 * time.Millisecond)
	if r.Allow("a") {
		t.Fatal("allowed before a full token")
	}
	// 合わせて 0.5 秒で 1 回分
	clk.Add(100 * time.Millisecond)
	if !r.Allow("a") {
		t.Fatal("denied after refill")
	}
	if r.Allow("a") {
		t.Fatal("allowed twice after one token refill")
	}
	// 長く空けても burst まで
	clk.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if !r.Allow("a") {
			t.Fatalf("after long idle %d denied", i)
		}
	}
	if r.Allow("a") {
		t.Fatal("refill exceeded burst")
	}
	// 時計が戻っても増えない
	clk.Add(-time.Minute)
	if r.Allow("a") {
		t.Fatal("clock backwards gave tokens")
	}
	clk.Add(time.Minute)
	// last は進めていないので、元の時刻に戻っただけでは増えない
	if r.Allow("a") {
		t.Fatal("tokens appeared at the same instant")
	}
	clk.Add(500 * time.Millisecond)
	if !r.Allow("a") {
		t.Fatal("refill after clock recovered")
	}
}

// AllowAbove は reserve 回分を残す（アプリのファイルが動画・一覧の分を使い切らない。Docs/AuroraLink.md 4.13.5）。
func TestRateLimiterAllowAbove(t *testing.T) {
	clk := newClock()
	r := NewRateLimiterWith(10, 5, RateLimiterOptions{Now: clk.Now})
	// 5 回分のうち、2 回分を残すなら 3 回まで
	for i := 0; i < 3; i++ {
		if !r.AllowAbove("a", 2) {
			t.Fatalf("above %d denied", i)
		}
	}
	if r.AllowAbove("a", 2) {
		t.Fatal("reserve consumed")
	}
	// 残した分はふつうの Allow が使える
	if !r.Allow("a") || !r.Allow("a") || r.Allow("a") {
		t.Fatal("reserve not available to Allow")
	}
	// 戻っても、reserve を超えた分だけ
	clk.Add(300 * time.Millisecond) // 3 回分
	if !r.AllowAbove("a", 2) || r.AllowAbove("a", 2) {
		t.Fatal("refill above reserve")
	}
	// 負・NaN の reserve は 0
	clk.Add(time.Hour)
	for i := 0; i < 5; i++ {
		if !r.AllowAbove("a", math.NaN()) {
			t.Fatalf("NaN reserve %d", i)
		}
	}
	if r.AllowAbove("a", -3) {
		t.Fatal("negative reserve gave extra tokens")
	}
}

func TestRateLimiterBadParams(t *testing.T) {
	clk := newClock()
	r := NewRateLimiterWith(math.NaN(), 0, RateLimiterOptions{Now: clk.Now})
	if !r.Allow("a") || r.Allow("a") {
		t.Fatal("burst must be at least 1")
	}
	clk.Add(time.Hour)
	if r.Allow("a") {
		t.Fatal("NaN rate must not refill")
	}
	r = NewRateLimiterWith(math.Inf(1), 1, RateLimiterOptions{Now: clk.Now})
	if !r.Allow("a") {
		t.Fatal("inf rate")
	}
	clk.Add(time.Microsecond)
	if !r.Allow("a") {
		t.Fatal("huge rate must refill")
	}
	// 既定の時計でも動く
	r = NewRateLimiter(50, 200)
	for i := 0; i < 200; i++ {
		if !r.Allow("x") {
			t.Fatalf("default limiter denied at %d", i)
		}
	}
	if r.maxKeys != DefaultRateLimiterKeys {
		t.Fatalf("maxKeys = %d", r.maxKeys)
	}
}

func TestRateLimiterKeyCap(t *testing.T) {
	clk := newClock()
	r := NewRateLimiterWith(0, 1, RateLimiterOptions{MaxKeys: 2, Now: clk.Now})
	if !r.Allow("a") || !r.Allow("b") {
		t.Fatal("first use")
	}
	// a を最近使ったことにする（だめでも LRU は更新される）
	if r.Allow("a") {
		t.Fatal("a has no tokens")
	}
	if !r.Allow("c") { // b（最も長く使われていない）を忘れる
		t.Fatal("c denied")
	}
	if r.Len() != 2 {
		t.Fatalf("len = %d", r.Len())
	}
	if r.Allow("a") {
		t.Fatal("a must still be remembered (empty bucket)")
	}
	if !r.Allow("b") {
		t.Fatal("b must have been evicted and start fresh")
	}
	if r.Len() != 2 {
		t.Fatalf("len = %d", r.Len())
	}

	// 大量のキーでも上限まで
	r = NewRateLimiterWith(1, 1, RateLimiterOptions{MaxKeys: 100, Now: clk.Now})
	for i := 0; i < 10000; i++ {
		r.Allow(fmt.Sprint("k", i))
	}
	if r.Len() != 100 || len(r.buckets) != 100 {
		t.Fatalf("len = %d / %d", r.Len(), len(r.buckets))
	}
	// 長いキーは切る（同じ頭なら同じバケット）
	r = NewRateLimiterWith(0, 1, RateLimiterOptions{Now: clk.Now})
	long := strings.Repeat("k", MaxKeyBytes)
	if !r.Allow(long+"1") || r.Allow(long+"2") {
		t.Fatal("long keys must share a truncated bucket")
	}
	r.Forget(long + "3")
	if !r.Allow(long) || r.Len() != 1 {
		t.Fatal("Forget")
	}
}

func TestTripwireWindow(t *testing.T) {
	clk := newClock()
	tw := NewTripwire("internal_auth", 5, time.Minute, clk.Now)
	if tw.Name() != "internal_auth" {
		t.Fatal(tw.Name())
	}
	for i := 0; i < 4; i++ {
		if tw.Hit() {
			t.Fatalf("fired at %d", i)
		}
		clk.Add(10 * time.Second)
	}
	if !tw.Hit() { // 0,10,20,30,40 秒：40 秒の中に 5 回
		t.Fatal("did not fire")
	}
	if !tw.Hit() { // 窓の中に 5 回以上あるあいだは true
		t.Fatal("must stay fired within window")
	}
	tw.Reset()
	if tw.Hit() {
		t.Fatal("fired right after reset")
	}

	// 間が空くと発火しない
	tw = NewTripwire("x", 5, time.Minute, clk.Now)
	for i := 0; i < 10; i++ {
		if tw.Hit() {
			t.Fatalf("spread hits fired at %d", i)
		}
		clk.Add(20 * time.Second) // 5 回で 80 秒
	}

	// 窓が滑る：0,10,20,30 のあと 65 秒（最古 0 → 65 秒）は発火せず、66 秒（最古 10 → 56 秒）で発火
	tw = NewTripwire("y", 5, time.Minute, clk.Now)
	start := clk.Now()
	at := func(sec int) bool {
		clk.mu.Lock()
		clk.t = start.Add(time.Duration(sec) * time.Second)
		clk.mu.Unlock()
		return tw.Hit()
	}
	for _, s := range []int{0, 10, 20, 30} {
		if at(s) {
			t.Fatalf("fired at %d", s)
		}
	}
	if at(65) {
		t.Fatal("fired with oldest hit outside the window")
	}
	if !at(66) {
		t.Fatal("did not fire when 5 hits fit in the window")
	}
	// ちょうど窓の長さは窓の外
	tw = NewTripwire("z", 2, time.Minute, clk.Now)
	start = clk.Now()
	if at(0) || at(60) {
		t.Fatal("hits exactly one window apart must not fire")
	}
}

func TestTripwireParams(t *testing.T) {
	clk := newClock()
	tw := NewTripwire("one", 0, 0, clk.Now)
	if tw.count != 1 || tw.window != time.Minute {
		t.Fatalf("defaults: %d %v", tw.count, tw.window)
	}
	if !tw.Hit() {
		t.Fatal("count 1 must fire on every hit")
	}
	tw = NewTripwire("big", 1<<30, time.Minute, nil)
	if tw.count != MaxTripwireCount || len(tw.hits) != MaxTripwireCount {
		t.Fatal("count not capped")
	}
	if tw.Hit() {
		t.Fatal("fired")
	}
	if got := NewTripwire("a\x00b‮", 1, time.Second, nil).Name(); got != "ab" {
		t.Fatalf("name = %q", got)
	}
}

func TestConcurrency(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now, MaxEvents: 64})
	rl := NewRateLimiterWith(100, 10, RateLimiterOptions{MaxKeys: 16, Now: clk.Now})
	tw := NewTripwire("c", 50, time.Minute, clk.Now)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				id := nid(i % 20)
				switch i % 12 {
				case 0:
					m.Record(id, KindUnknownPath, "x")
				case 1:
					m.Log(id, KindInfo, "y")
				case 2:
					_ = m.Score(id)
				case 3:
					_ = m.Events(10)
				case 4:
					m.AddReport(nid(g+100), id, "r")
				case 5:
					_ = m.Reports(id)
					_ = m.ReportList(id)
				case 6:
					if i%60 == 6 {
						m.Reset(id)
					}
				case 7:
					m.SetThreshold(float64(50 + i%50))
					_ = m.Tripped(id)
				case 8:
					rl.Allow(fmt.Sprint(i % 40))
				case 9:
					tw.Hit()
				case 10:
					clk.Add(time.Millisecond)
				case 11:
					if i%120 == 11 {
						m.Forget(id)
						rl.Forget("1")
						tw.Reset()
					}
					_ = m.ReportCount(id)
				}
			}
		}(g)
	}
	wg.Wait()
	if n := len(m.Events(0)); n != 64 {
		t.Fatalf("events = %d", n)
	}
	if rl.Len() > 16 {
		t.Fatalf("limiter keys = %d", rl.Len())
	}
}

// 自動公開モードの出来事は記録だけ（点数 0・間隔なし・別の記録に残さない）。
func TestPublicKinds(t *testing.T) {
	if KindPublicAdded != "public_added" || KindPublicPruned != "public_pruned" {
		t.Fatal("kind values")
	}
	for _, k := range []Kind{KindPublicAdded, KindPublicPruned} {
		if Weights[k] != 0 || IsCritical(k) || Spacing[k] != 0 {
			t.Fatalf("%s: weight %v critical %v spacing %v", k, Weights[k], IsCritical(k), Spacing[k])
		}
	}
}
