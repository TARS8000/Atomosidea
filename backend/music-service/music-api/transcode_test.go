package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestSelectMusicProfiles(t *testing.T) {
	cases := []struct {
		src  int64
		want []int
	}{
		{0, []int{64, 128, 256}},       // 分からない → 全部
		{-1, []int{64, 128, 256}},      // 分からない → 全部
		{32000, []int{64}},             // 低くても 64k は作る
		{96000, []int{64}},             // 128k は 96k × 1.05 を超える
		{122000, []int{64, 128}},       // 128000 <= 122000 × 1.05 = 128100
		{121000, []int{64}},            // 128000 > 121000 × 1.05 = 127050
		{128000, []int{64, 128}},       // ちょうど
		{245000, []int{64, 128, 256}},  // 256000 <= 245000 × 1.05 = 257250
		{320000, []int{64, 128, 256}},  // MP3 320k
		{1411200, []int{64, 128, 256}}, // CD の WAV
	}
	for _, c := range cases {
		got := selectMusicProfiles(c.src)
		if len(got) != len(c.want) {
			t.Fatalf("src=%d: got %v want %v", c.src, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("src=%d: got %v want %v", c.src, got, c.want)
			}
		}
	}
	// 返した値を書き換えても元の一覧が変わらないこと
	all := selectMusicProfiles(0)
	all[0] = 1
	if musicProfiles[0] != 64 {
		t.Fatalf("musicProfiles was modified: %v", musicProfiles)
	}
}

func TestHLSFFmpegArgs(t *testing.T) {
	args := hlsFFmpegArgs("/work/input", "mov", "/work/hls", []int{64, 128})
	joined := strings.Join(args, " ")
	if strings.Count(joined, "-i ") != 1 {
		t.Fatalf("input should be read once: %s", joined)
	}
	if !strings.HasPrefix(joined, "-protocol_whitelist file -f mov -i /work/input ") {
		t.Fatalf("unexpected input options: %s", joined)
	}
	for _, want := range []string{
		"-map 0:a:0 -vn -map_metadata -1 -c:a aac -profile:a aac_low -ac 2 -ar 44100 -b:a 64k -f hls -hls_time 6 -hls_playlist_type vod -hls_segment_filename /work/hls/64k/segment%03d.ts /work/hls/64k/playlist.m3u8",
		"-b:a 128k -f hls -hls_time 6 -hls_playlist_type vod -hls_segment_filename /work/hls/128k/segment%03d.ts /work/hls/128k/playlist.m3u8",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	if strings.Contains(joined, "256k") {
		t.Fatalf("unexpected 256k output: %s", joined)
	}

	// 入力形式が分からなければ -f を付けない
	if joined := strings.Join(hlsFFmpegArgs("/in", "", "/out", []int{64}), " "); !strings.HasPrefix(joined, "-protocol_whitelist file -i /in ") {
		t.Fatalf("unexpected input options without format: %s", joined)
	}
}

func TestMasterPlaylist(t *testing.T) {
	got := masterPlaylist([]int{64, 128, 256})
	want := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\n64k/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\n128k/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS=\"mp4a.40.2\"\n256k/playlist.m3u8\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCoverFFmpegArgs(t *testing.T) {
	joined := strings.Join(coverFFmpegArgs("/w/input", "mp3", "0:2", "/w/cover.jpg"), " ")
	want := "-protocol_whitelist file -max_pixels 40000000 -f mp3 -i /w/input -map 0:2 -map_metadata -1 -frames:v 1 -vf scale=w='min(512,iw)':h='min(512,ih)':force_original_aspect_ratio=decrease -q:v 3 -update 1 /w/cover.jpg"
	if joined != want {
		t.Fatalf("got  %s\nwant %s", joined, want)
	}
}

func TestParseProbe(t *testing.T) {
	cases := []struct {
		name string
		json string
		want probeResult
	}{
		{
			name: "mp3 with cover and tags",
			json: `{"streams":[
				{"index":0,"codec_type":"audio","codec_name":"mp3","bit_rate":"320000","disposition":{"default":0,"attached_pic":0}},
				{"index":1,"codec_type":"video","codec_name":"mjpeg","disposition":{"default":0,"attached_pic":1},"tags":{"comment":"Cover (front)"}}],
				"format":{"format_name":"mp3","duration":"215.300000","bit_rate":"330000","tags":{"title":"曲","artist":"  歌手 "}}}`,
			want: probeResult{FormatName: "mp3", InputFormat: "mp3", HasAudio: true, Duration: 215.3, BitRate: 320000, Artist: "歌手", CoverStream: 1},
		},
		{
			name: "ogg vorbis comment in stream tags, no stream bitrate",
			json: `{"streams":[{"index":0,"codec_type":"audio","codec_name":"vorbis","tags":{"ARTIST":"Band"}}],
				"format":{"format_name":"ogg","duration":"60.0","bit_rate":"160000"}}`,
			want: probeResult{FormatName: "ogg", InputFormat: "ogg", HasAudio: true, Duration: 60, BitRate: 160000, Artist: "Band", CoverStream: -1},
		},
		{
			name: "m4a",
			json: `{"streams":[{"index":0,"codec_type":"audio","bit_rate":"256000","tags":{"handler_name":"SoundHandler"}}],
				"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"N/A"}}`,
			want: probeResult{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", InputFormat: "mov", HasAudio: true, BitRate: 256000, CoverStream: -1},
		},
		{
			name: "video without audio (normal video stream is not a cover)",
			json: `{"streams":[{"index":0,"codec_type":"video","disposition":{"attached_pic":0}}],"format":{"format_name":"matroska,webm","duration":"10.0"}}`,
			want: probeResult{FormatName: "matroska,webm", InputFormat: "matroska", Duration: 10, CoverStream: -1},
		},
	}
	for _, c := range cases {
		got, err := parseProbe([]byte(c.json))
		if err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got  %+v\n want %+v", c.name, got, c.want)
		}
	}

	if _, err := parseProbe([]byte("not json")); err == nil {
		t.Errorf("broken JSON should be an error")
	}
}

func TestAllowedAudioFormats(t *testing.T) {
	for _, name := range []string{"mp3", "aac", "flac", "ogg", "wav", "aiff", "mov", "matroska"} {
		if !allowedAudioFormats[name] {
			t.Errorf("%s should be allowed", name)
		}
	}
	for _, name := range []string{"hls", "concat", "image2", "lavfi", "tty", ""} {
		if allowedAudioFormats[name] {
			t.Errorf("%s should not be allowed", name)
		}
	}
}

func TestContentTypeFor(t *testing.T) {
	cases := map[string]string{
		"/x/playlist.m3u8":   "application/vnd.apple.mpegurl",
		"/x/64k/segment0.ts": "video/mp2t",
		"/x/cover.jpg":       "image/jpeg",
		"/x/other":           "application/octet-stream",
	}
	for in, want := range cases {
		if got := contentTypeFor(in); got != want {
			t.Errorf("contentTypeFor(%q) = %q want %q", in, got, want)
		}
	}
}

func TestCoverObjectKey(t *testing.T) {
	cases := []struct {
		id, path string
		want     string
		ok       bool
	}{
		{"0123456789", "/api/music/0123456789/cover/0123456789abcdef.jpg", "0123456789/cover/0123456789abcdef.jpg", true},
		{"0123456789", "/api/music/abcdefabcd/cover/0123456789abcdef.jpg", "", false}, // 別の曲
		{"0123456789", "/api/music/0123456789/stream/playlist.m3u8", "", false},       // ジャケットではない
		{"0123456789", "/api/music/0123456789/cover/../stream/x.ts", "", false},
		{"0123456789", "/api/music/0123456789/cover/", "", false},
		{"0123456789", "", "", false},
		{"", "/api/music//cover/x.jpg", "", false},
	}
	for _, c := range cases {
		got, ok := coverObjectKey(c.id, c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("coverObjectKey(%q, %q) = %q, %v want %q, %v", c.id, c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestIsExistingCleanFile(t *testing.T) {
	if !isExistingCleanFile(http.StatusOK, &SfspUploadResponse{Status: "clean"}) {
		t.Errorf("200 + clean should be an existing clean file")
	}
	if isExistingCleanFile(http.StatusAccepted, &SfspUploadResponse{Status: "queued"}) {
		t.Errorf("202 + queued is a new scan")
	}
	if isExistingCleanFile(http.StatusOK, nil) {
		t.Errorf("nil response")
	}
}
