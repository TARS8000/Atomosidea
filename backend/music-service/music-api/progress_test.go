package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/atmosidea/shared/progress"
	"go.uber.org/zap"
)

func TestFFmpegOutTimeUs(t *testing.T) {
	cases := []struct {
		line string
		want int64
		ok   bool
	}{
		{"out_time_us=1500000", 1500000, true},
		{"out_time_ms=2500000", 2500000, true}, // 名前と違い中身はマイクロ秒
		{"  out_time_us=42 \r", 42, true},
		{"out_time_us=N/A", 0, false},
		{"out_time_us=-5", 0, false},
		{"out_time=00:00:01.500000", 0, false},
		{"progress=continue", 0, false},
		{"garbage", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, ok := ffmpegOutTimeUs(c.line)
		if got != c.want || ok != c.ok {
			t.Errorf("ffmpegOutTimeUs(%q) = %d, %v; want %d, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

func TestScanFFmpegProgress(t *testing.T) {
	in := "frame=0\nout_time_us=1000000\nout_time_ms=2000000\nout_time_us=N/A\nprogress=continue\nout_time_us=3000000\nprogress=end\n"
	var got []int64
	scanFFmpegProgress(strings.NewReader(in), func(us int64) { got = append(got, us) })
	want := []int64{1000000, 2000000, 3000000}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	// 長すぎる行があっても止まらずに読み切る
	long := strings.Repeat("x", 100*1024) + "\nout_time_us=5\n"
	scanFFmpegProgress(strings.NewReader(long), func(int64) {})
}

func TestDurationMs(t *testing.T) {
	if got := durationMs(215.3); got != 215300 {
		t.Fatalf("durationMs(215.3) = %d", got)
	}
	for _, sec := range []float64{0, -1} {
		if got := durationMs(sec); got != 0 {
			t.Fatalf("durationMs(%v) = %d", sec, got)
		}
	}
}

func TestFFmpegProgressFuncWithoutDuration(t *testing.T) {
	// 長さが分からなければ -progress を付けない（nil）
	if f := ffmpegProgressFunc(context.Background(), nil, 0); f != nil {
		t.Fatal("want nil for unknown duration")
	}
	// Redis の無い Tracker でも落ちない
	f := ffmpegProgressFunc(context.Background(), progress.NewTracker(nil, progress.KindMusic, "x"), 1000)
	if f == nil {
		t.Fatal("want func for known duration")
	}
	f(500000)
}

func TestProgressReader(t *testing.T) {
	var seen []int64
	pr := &progressReader{r: strings.NewReader("hello world"), onRead: func(n int64) { seen = append(seen, n) }}
	buf := make([]byte, 4)
	for {
		if _, err := pr.Read(buf); err != nil {
			break
		}
	}
	if pr.n != 11 || len(seen) == 0 || seen[len(seen)-1] != 11 {
		t.Fatalf("n = %d, seen = %v", pr.n, seen)
	}
}

func TestProgressForStatus(t *testing.T) {
	now := time.UnixMilli(1734567890123)
	stored := &progress.Progress{Stage: stageConverting, Label: labelConverting, UpdatedAt: 1}

	// スキャン中で Redis に無ければ status から組み立てる
	p := progressForStatus(StatusScanning, nil, now)
	if p == nil || p.Stage != stageScanning || p.Label != labelScanning || p.Percent != nil || p.UpdatedAt != now.UnixMilli() {
		t.Fatalf("scanning = %+v", p)
	}
	if p := progressForStatus(StatusScanning, stored, now); p != stored {
		t.Fatalf("scanning with stored = %+v", p)
	}
	if p := progressForStatus(StatusProcessing, stored, now); p != stored {
		t.Fatalf("processing = %+v", p)
	}
	if p := progressForStatus(StatusProcessing, nil, now); p != nil {
		t.Fatalf("processing without stored = %+v", p)
	}
	// 終わったもの・失敗したものには、消し忘れたキーがあっても出さない
	for _, s := range []string{StatusPublic, StatusError, StatusQuarantined, "failed", ""} {
		if p := progressForStatus(s, stored, now); p != nil {
			t.Fatalf("%q = %+v", s, p)
		}
	}
}

func TestDetailProgressRedisErrorFallsBack(t *testing.T) {
	logger = zap.NewNop().Sugar()
	// RedisClient が nil（= 読めない）でも詳細 API を失敗させない
	if p := detailProgress(context.Background(), "abc", StatusScanning); p == nil || p.Stage != stageScanning {
		t.Fatalf("scanning = %+v", p)
	}
	if p := detailProgress(context.Background(), "abc", StatusProcessing); p != nil {
		t.Fatalf("processing = %+v", p)
	}
	if p := detailProgress(context.Background(), "abc", StatusPublic); p != nil {
		t.Fatalf("public = %+v", p)
	}
	// Redis の無い Tracker は何もしない（処理を止めない）
	tr := newMusicTracker("abc")
	tr.Stage(context.Background(), stageQueued, labelQueued)
	tr.Update(context.Background(), 1, 2)
	tr.Clear(context.Background())
}

func TestMusicProgressOmittedWhenNil(t *testing.T) {
	b, err := json.Marshal(Music{ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"progress"`) {
		t.Fatalf("progress should be omitted: %s", b)
	}
	pct := 50.0
	b, _ = json.Marshal(Music{ID: "x", Progress: &progress.Progress{Stage: stageUploading, Label: labelUploading, Percent: &pct}})
	if !strings.Contains(string(b), `"progress":{"stage":"uploading"`) {
		t.Fatalf("progress missing: %s", b)
	}
}
