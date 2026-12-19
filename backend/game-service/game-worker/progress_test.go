package main

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/atmosidea/shared/progress"
	"go.uber.org/zap"
)

func TestByteProgressCounts(t *testing.T) {
	bp := newByteProgress(context.Background(), progress.NewTracker(nil, progress.KindGame, "g"), 100)
	bp.Write(make([]byte, 30))
	bp.Read(make([]byte, 20))
	bp.Add(0)
	bp.Add(-5)
	if got := bp.Done(); got != 50 {
		t.Fatalf("done = %d, want 50", got)
	}
	// total を超えても数え続ける（Tracker へは total で止める）
	bp.Add(80)
	if got := bp.Done(); got != 130 {
		t.Fatalf("done = %d, want 130", got)
	}
}

func TestByteProgressConcurrent(t *testing.T) {
	bp := newByteProgress(context.Background(), nil, 1000)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				bp.Read(make([]byte, 1))
			}
		}()
	}
	wg.Wait()
	if got := bp.Done(); got != 1000 {
		t.Fatalf("done = %d, want 1000", got)
	}
}

func TestNilByteProgressIsNoop(t *testing.T) {
	var bp *byteProgress
	bp.Add(10)
}

func TestDirFileBytes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), make([]byte, 10), 0o644)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "b"), make([]byte, 25), 0o644)
	got, err := dirFileBytes(dir)
	if err != nil || got != 35 {
		t.Fatalf("dirFileBytes = %d, %v; want 35", got, err)
	}
}

func TestUnzipReportsDeclaredTotalAndBytes(t *testing.T) {
	logger = zap.NewNop().Sugar()
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "g.zip")
	f, _ := os.Create(zipPath)
	zw := zip.NewWriter(f)
	for name, size := range map[string]int{"index.html": 100, "Build/game.data": 5000, "Build/": 0} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(make([]byte, size))
	}
	zw.Close()
	f.Close()

	var bp *byteProgress
	err := unzip(zipPath, filepath.Join(dir, "out"), func(total int64) *byteProgress {
		bp = newByteProgress(context.Background(), nil, total)
		return bp
	})
	if err != nil {
		t.Fatal(err)
	}
	if bp == nil || bp.total != 5100 || bp.Done() != 5100 {
		t.Fatalf("progress = %+v, done %d; want total 5100 and done 5100", bp, bp.Done())
	}
}
