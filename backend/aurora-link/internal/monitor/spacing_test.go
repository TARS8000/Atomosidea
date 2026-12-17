package monitor

import (
	"fmt"
	"testing"
	"time"
)

// 正しい相手でも起こる弱い兆候（相手の鯖の不調の 5xx・混雑の 429）は、どれだけ続いても
// それだけでは隔離のしきい値に届かない（1 分に 1 回しか数えない）。
func TestSpacedKindsCannotReachThresholdAlone(t *testing.T) {
	for _, k := range []Kind{KindBadStatus, KindRateLimited} {
		clk := newClock()
		m := New(Options{Now: clk.Now})
		a := nid(1)
		for i := 0; i < 24*60*20; i++ { // 1 日、3 秒ごと
			if _, tripped := m.Record(a, k, "x"); tripped {
				t.Fatalf("%s: tripped after %d events (score %.1f)", k, i, m.Score(a))
			}
			clk.Add(3 * time.Second)
		}
		if s := m.Score(a); s >= DefaultThreshold*0.8 {
			t.Fatalf("%s: steady score %.1f too close to threshold", k, s)
		}
		// 数えなかった出来事は記録にも残さない（出来事の記録を埋めない）
		if n := len(m.Events(0)); n > 24*60+1 {
			t.Fatalf("%s: %d events logged", k, n)
		}
	}
	// 強い兆候は間隔なしで数える
	m := New(Options{Now: newClock().Now})
	for i := 0; i < 4; i++ {
		m.Record(nid(2), KindInvalidResponse, "")
	}
	if !m.Tripped(nid(2)) {
		t.Fatal("invalid_response must still trip")
	}
	// 読めない依頼は 1 秒に 1 回まで（続ければ隔離される）
	clk := newClock()
	m = New(Options{Now: clk.Now})
	tripped := false
	for i := 0; i < 100 && !tripped; i++ {
		_, tripped = m.Record(nid(3), KindMalformedReq, "")
		_, _ = m.Record(nid(3), KindMalformedReq, "same second")
		clk.Add(time.Second)
	}
	if !tripped {
		t.Fatal("sustained malformed requests must trip")
	}
}

// 1 つの相手の出来事が多くても、隔離などの記録は押し出されず、相手ごとの記録は 1 分に決まった数まで。
func TestCriticalEventsSurviveFlood(t *testing.T) {
	clk := newClock()
	m := New(Options{Now: clk.Now})
	x, spammer := nid(1), nid(2)
	m.Log(x, KindQuarantine, "quarantined X")
	for i := 0; i < 10000; i++ {
		m.Log(spammer, KindReportedUs, fmt.Sprint("r", i))
		if i%100 == 0 {
			clk.Add(time.Second)
		}
	}
	found := false
	for _, e := range m.Events(DefaultMaxEvents) {
		if e.Kind == KindQuarantine && e.NodeID == x {
			found = true
		}
	}
	if !found {
		t.Fatal("quarantine event evicted by flood")
	}
	n := 0
	suppressed := false
	for _, e := range m.Events(0) {
		if e.NodeID == spammer {
			n++
			if e.Kind == KindInfo {
				suppressed = true
			}
		}
	}
	// 100 秒ほどで 30 件 + 1 分あたり 30 件 + 省いた知らせ
	if n > 150 || !suppressed {
		t.Fatalf("spammer logged %d events (suppressed note %v)", n, suppressed)
	}
	// Seq は増え続け、EventsSince で読み落とさない
	all := m.Events(0)
	for i := 1; i < len(all); i++ {
		if all[i-1].Seq <= all[i].Seq {
			t.Fatalf("events not newest-first by seq: %d then %d", all[i-1].Seq, all[i].Seq)
		}
	}
	since := m.EventsSince(0, 0)
	if len(since) != len(all) || since[0].Kind != KindQuarantine {
		t.Fatalf("EventsSince(0): %d events, first %+v", len(since), since[0])
	}
	last := all[0].Seq
	m.Log(x, KindRelease, "released")
	if got := m.EventsSince(last, 10); len(got) != 1 || got[0].Kind != KindRelease {
		t.Fatalf("EventsSince(last): %+v", got)
	}
}

func TestRetractAndForgetReporter(t *testing.T) {
	m := New(Options{Now: newClock().Now})
	t1, t2, r1, r2 := nid(1), nid(2), nid(3), nid(4)
	m.AddReport(r1, t1, "a")
	m.AddReport(r2, t1, "b")
	m.AddReport(r1, t2, "c")
	m.RetractReport(r1, t1)
	if m.ReportCount(t1) != 1 || m.Reports(t1)[r2] != "b" {
		t.Fatalf("retract: %v", m.Reports(t1))
	}
	m.ForgetReporter(r1)
	if m.ReportCount(t2) != 0 || m.ReportCount(t1) != 1 {
		t.Fatalf("forget reporter: t1=%v t2=%v", m.Reports(t1), m.Reports(t2))
	}
	if _, ok := m.reports[t2]; ok {
		t.Fatal("empty target kept")
	}
}
