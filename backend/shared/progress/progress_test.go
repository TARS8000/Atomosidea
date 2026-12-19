package progress

import (
	"context"
	"testing"
	"time"
)

func TestBuild(t *testing.T) {
	p := Build("converting", "変換中", 45, 100, 270*time.Second)
	if p.Percent == nil || *p.Percent != 45 {
		t.Fatalf("percent = %v", p.Percent)
	}
	// 270 秒で 45% → 残り 55% は 330 秒
	if p.EtaSeconds == nil || *p.EtaSeconds != 330 {
		t.Fatalf("eta = %v", p.EtaSeconds)
	}
}

func TestBuildNoEtaAtStart(t *testing.T) {
	if p := Build("s", "", 50, 100, time.Second); p.EtaSeconds != nil {
		t.Fatalf("eta should be omitted before 3s, got %d", *p.EtaSeconds)
	}
	if p := Build("s", "", 0, 100, time.Minute); p.EtaSeconds != nil {
		t.Fatalf("eta should be omitted at 0%%, got %d", *p.EtaSeconds)
	}
}

func TestBuildClamps(t *testing.T) {
	p := Build("s", "", 150, 100, time.Minute)
	if *p.Percent != 100 || p.Done != 100 || *p.EtaSeconds != 0 {
		t.Fatalf("got %+v", p)
	}
	if p := Build("s", "", 1, 0, time.Minute); p.Percent != nil {
		t.Fatal("total 0 should not have percent")
	}
}

func TestNilTrackerIsNoop(t *testing.T) {
	var tr *Tracker
	tr.Stage(context.Background(), "a", "b")
	tr.Update(context.Background(), 1, 2)
	tr.Clear(context.Background())
	NewTracker(nil, KindVideo, "x").Update(context.Background(), 1, 2)
}
