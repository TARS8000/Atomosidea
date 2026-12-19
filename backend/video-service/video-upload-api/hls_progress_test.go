package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestFFmpegOutTimeUs(t *testing.T) {
	cases := []struct {
		line string
		want int64
		ok   bool
	}{
		{"out_time_us=1234567", 1234567, true},
		{"out_time_ms=1234567", 1234567, true}, // 名前と違い、中身はマイクロ秒
		{"  out_time_us=42\r", 42, true},
		{"out_time_us=N/A", 0, false},
		{"out_time_us=-5", 0, false},
		{"out_time=00:00:01.234567", 0, false},
		{"progress=continue", 0, false},
		{"frame=10", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, ok := ffmpegOutTimeUs(c.line)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: got (%d,%v) want (%d,%v)", c.line, got, ok, c.want, c.ok)
		}
	}
}

func TestScanFFmpegProgress(t *testing.T) {
	in := "frame=1\nout_time_us=N/A\nout_time_ms=500000\nout_time_us=500000\nprogress=continue\n" +
		"out_time_ms=1500000\nout_time_us=1500000\nprogress=end\n"
	var got []int64
	scanFFmpegProgress(strings.NewReader(in), func(us int64) { got = append(got, us) })
	want := []int64{500000, 500000, 1500000, 1500000}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestDurationMsFromProbe(t *testing.T) {
	cases := []struct {
		json string
		want int64
	}{
		{`{"streams":[{"width":1280,"height":720}],"format":{"duration":"20.000000"}}`, 20000},
		{`{"format":{"duration":"1.2345"}}`, 1235},
		{`{"format":{"duration":"N/A"}}`, 0},
		{`{"format":{}}`, 0},
		{`{"streams":[]}`, 0},
		{`{"format":{"duration":"-1"}}`, 0},
		{`not json`, 0},
	}
	for _, c := range cases {
		if got := durationMsFromProbe([]byte(c.json)); got != c.want {
			t.Errorf("%s: got %d want %d", c.json, got, c.want)
		}
	}
	// 高さの読み取りは duration が増えても変わらない
	if h := displayHeightFromProbe([]byte(`{"streams":[{"width":1280,"height":720}],"format":{"duration":"20.0"}}`)); h != 720 {
		t.Fatalf("height = %d", h)
	}
}

func TestFFmpegProgressFuncUnknownDuration(t *testing.T) {
	if f := ffmpegProgressFunc(context.Background(), nil, 0); f != nil {
		t.Fatal("unknown duration should give nil (no -progress)")
	}
	// Tracker が nil でも落ちない
	if f := ffmpegProgressFunc(context.Background(), nil, 1000); f == nil {
		t.Fatal("known duration should give a func")
	} else {
		f(500000)
	}
}

func TestMasterPlaylist(t *testing.T) {
	ps := selectHLSProfiles(720)
	got := masterPlaylist(ps)
	want := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=896000,RESOLUTION=640x360\n360p/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1328000,RESOLUTION=853x480\n480p/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2128000,RESOLUTION=1280x720\n720p/playlist.m3u8\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if n := profileNames(ps); n != "360p / 480p / 720p" {
		t.Fatalf("profileNames = %q", n)
	}
}

func TestHLSFFmpegArgsSingleProfile(t *testing.T) {
	joined := strings.Join(hlsFFmpegArgs("/in.mp4", "/out", selectHLSProfiles(360)), " ")
	if !strings.Contains(joined, "[0:v]split=1[v0];[v0]scale=-2:360[v0out]") || strings.Count(joined, "playlist.m3u8") != 1 {
		t.Fatalf("unexpected args: %s", joined)
	}
}

func TestHLSUploadFilesOrder(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, n int) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, bytes.Repeat([]byte("x"), n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("360p/segment000.ts", 10)
	write("360p/playlist.m3u8", 3)
	write("480p/segment000.ts", 20)
	write("480p/playlist.m3u8", 4)
	write("playlist.m3u8", 5)

	files, total, err := hlsUploadFiles(dir, selectHLSProfiles(480))
	if err != nil {
		t.Fatal(err)
	}
	if total != 42 || len(files) != 5 {
		t.Fatalf("total=%d files=%v", total, files)
	}
	// マスターは最後
	if files[len(files)-1] != filepath.Join(dir, "playlist.m3u8") {
		t.Fatalf("master should be last: %v", files)
	}
	// 選んでいない画質は含めない
	files, total, err = hlsUploadFiles(dir, selectHLSProfiles(360))
	if err != nil || total != 18 || len(files) != 3 {
		t.Fatalf("360 only: total=%d files=%v err=%v", total, files, err)
	}
}

func TestProgressReader(t *testing.T) {
	var last int64
	calls := 0
	pr := &progressReader{r: strings.NewReader(strings.Repeat("a", 10000)), onRead: func(n int64) { last = n; calls++ }}
	n, err := io.Copy(io.Discard, pr)
	if err != nil || n != 10000 || last != 10000 || calls == 0 {
		t.Fatalf("n=%d last=%d calls=%d err=%v", n, last, calls, err)
	}
}

// TestFFmpegProgressIntegration は ffmpeg が入った環境（video-upload-api の実行イメージ相当）だけで動く。
// 20 秒の試験動画を作り、ffprobe で長さを取り、-progress を読みながら 2 回に分けて変換する
// （先に 360p、そのあと残りの画質。画質の組ごとに呼び直せることも確かめる）。
func TestFFmpegProgressIntegration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	logger = zap.NewNop().Sugar()
	dir := t.TempDir()
	input := filepath.Join(dir, "in.mp4")
	ctx := context.Background()
	if err := runFFmpeg(ctx, "-f", "lavfi", "-i", "testsrc=duration=20:size=1280x720:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", input); err != nil {
		t.Fatalf("make test video: %v", err)
	}

	src := probeSource(ctx, input)
	if src.height != 720 || src.durationMs < 19500 || src.durationMs > 20500 {
		t.Fatalf("probe = %+v", src)
	}
	profiles := selectHLSProfiles(src.height)
	hls := filepath.Join(dir, "hls")

	for _, group := range [][]hlsProfile{profiles[:1], profiles[1:]} {
		for _, p := range group {
			if err := os.MkdirAll(filepath.Join(hls, fmt.Sprintf("%dp", p.height)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		var seen []int64
		if err := runFFmpegWithProgress(ctx, func(us int64) { seen = append(seen, us) }, hlsFFmpegArgs(input, hls, group)...); err != nil {
			t.Fatalf("%s: %v", profileNames(group), err)
		}
		if len(seen) == 0 {
			t.Fatalf("%s: no progress lines", profileNames(group))
		}
		lastMs := seen[len(seen)-1] / 1000
		if lastMs < src.durationMs*9/10 || lastMs > src.durationMs+1000 {
			t.Fatalf("%s: last out_time %dms (duration %dms)", profileNames(group), lastMs, src.durationMs)
		}
		for i := 1; i < len(seen); i++ {
			if seen[i] < seen[i-1] {
				t.Fatalf("%s: progress went backwards: %v", profileNames(group), seen)
			}
		}
		t.Logf("%s: %d progress values, last=%dms", profileNames(group), len(seen), lastMs)
	}
	for _, p := range profiles {
		b, err := os.ReadFile(filepath.Join(hls, fmt.Sprintf("%dp", p.height), "playlist.m3u8"))
		if err != nil || !strings.Contains(string(b), "#EXT-X-ENDLIST") || !strings.Contains(string(b), "segment000.ts") {
			t.Fatalf("%dp playlist: %v\n%s", p.height, err, b)
		}
	}
	if err := writeMasterPlaylist(hls, profiles); err != nil {
		t.Fatal(err)
	}
	files, total, err := hlsUploadFiles(hls, profiles)
	if err != nil || total == 0 || files[len(files)-1] != filepath.Join(hls, "playlist.m3u8") {
		t.Fatalf("upload list: total=%d err=%v", total, err)
	}
}
