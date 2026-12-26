package main

import (
	"context"
	"testing"
	"time"

	"github.com/atmosidea/shared/progress"
	"go.uber.org/zap"
)

func TestProgressForStatus(t *testing.T) {
	now := time.UnixMilli(1734567890123)
	stored := &progress.Progress{Stage: "placing", Label: "配置中", UpdatedAt: 1}

	// スキャン中で Redis に無ければ status から組み立てる
	p := progressForStatus("scanning", nil, now)
	if p == nil || p.Stage != "scanning" || p.Label != labelScanning || p.Percent != nil || p.UpdatedAt != now.UnixMilli() {
		t.Fatalf("scanning = %+v", p)
	}
	// Redis にあればそれを返す
	if p := progressForStatus("scanning", stored, now); p != stored {
		t.Fatalf("scanning with stored = %+v", p)
	}
	if p := progressForStatus("processing", stored, now); p != stored {
		t.Fatalf("processing = %+v", p)
	}
	if p := progressForStatus("processing", nil, now); p != nil {
		t.Fatalf("processing without stored = %+v", p)
	}
	// 終わったもの・失敗したものには、消し忘れたキーがあっても出さない
	for _, s := range []string{"public", "failed", "quarantined", "invalid", "error", ""} {
		if p := progressForStatus(s, stored, now); p != nil {
			t.Fatalf("%q = %+v", s, p)
		}
	}
}

func TestDetailProgressRedisErrorFallsBack(t *testing.T) {
	logger = zap.NewNop().Sugar()
	// RedisClient が nil（= 読めない）でも詳細 API を失敗させない
	if p := detailProgress(context.Background(), progress.KindStaticSite, "abc", "scanning"); p == nil || p.Stage != "scanning" {
		t.Fatalf("scanning = %+v", p)
	}
	if p := detailProgress(context.Background(), progress.KindStaticSite, "abc", "processing"); p != nil {
		t.Fatalf("processing = %+v", p)
	}
	if p := detailProgress(context.Background(), progress.KindStaticSite, "abc", "public"); p != nil {
		t.Fatalf("public = %+v", p)
	}
}
