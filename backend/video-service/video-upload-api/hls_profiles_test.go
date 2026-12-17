package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func heights(ps []hlsProfile) []int {
	out := make([]int, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.height)
	}
	return out
}

func TestSelectHLSProfiles(t *testing.T) {
	cases := []struct {
		src  int
		want []int
	}{
		{0, []int{360, 480, 720, 1080}}, // 高さが分からない → 全部
		{240, []int{360}},               // 小さくても 360p は作る
		{360, []int{360}},
		{480, []int{360, 480}},
		{718, []int{360, 480, 720}}, // 少しだけ低い 720p
		{720, []int{360, 480, 720}},
		{1076, []int{360, 480, 720, 1080}},
		{2160, []int{360, 480, 720, 1080}}, // 4K でも上限は 1080p
	}
	for _, c := range cases {
		got := heights(selectHLSProfiles(c.src))
		if len(got) != len(c.want) {
			t.Fatalf("src=%d: got %v want %v", c.src, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("src=%d: got %v want %v", c.src, got, c.want)
			}
		}
	}
}

func TestHLSFFmpegArgs(t *testing.T) {
	args := hlsFFmpegArgs("/in.mp4", "/out", selectHLSProfiles(720))
	joined := strings.Join(args, " ")
	if strings.Count(joined, "-i ") != 1 {
		t.Fatalf("input should be read once: %s", joined)
	}
	for _, want := range []string{
		"[0:v]split=3[v0][v1][v2];[v0]scale=-2:360[v0out];[v1]scale=-2:480[v1out];[v2]scale=-2:720[v2out]",
		"-preset veryfast",
		"-map 0:a:0?",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	if strings.Count(joined, "playlist.m3u8") != 3 || strings.Contains(joined, "1080p") {
		t.Fatalf("unexpected outputs: %s", joined)
	}
}

func TestDisplayHeightFromProbe(t *testing.T) {
	cases := []struct {
		name string
		json string
		want int
	}{
		{"landscape", `{"programs":[],"streams":[{"width":1280,"height":720,"tags":{}}]}`, 720},
		{"rotated side data", `{"programs":[],"stream_groups":[],"streams":[{"width":1920,"height":1080,"tags":{},"side_data_list":[{"rotation":90}]}]}`, 1920},
		{"rotated -90", `{"streams":[{"width":1920,"height":1080,"side_data_list":[{"rotation":-90}]}]}`, 1920},
		{"upside down", `{"streams":[{"width":1920,"height":1080,"side_data_list":[{"rotation":180}]}]}`, 1080},
		{"old rotate tag", `{"streams":[{"width":1280,"height":720,"tags":{"rotate":"270"}}]}`, 1280},
		{"no video", `{"streams":[]}`, 0},
		{"broken", `not json`, 0},
	}
	for _, c := range cases {
		if got := displayHeightFromProbe([]byte(c.json)); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

// 先に 360p だけで公開するときのマスタープレイリストは 360p だけを指し、あとで全画質のものに書き換わる。
func TestWriteMasterPlaylist(t *testing.T) {
	dir := t.TempDir()
	profiles := selectHLSProfiles(720)
	read := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "playlist.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if err := writeMasterPlaylist(dir, profiles[:1]); err != nil {
		t.Fatal(err)
	}
	first := read()
	if !strings.HasPrefix(first, "#EXTM3U\n") || strings.Count(first, "#EXT-X-STREAM-INF") != 1 ||
		!strings.Contains(first, "BANDWIDTH=896000,RESOLUTION=640x360\n360p/playlist.m3u8\n") {
		t.Fatalf("first master playlist:\n%s", first)
	}

	if err := writeMasterPlaylist(dir, profiles); err != nil {
		t.Fatal(err)
	}
	all := read()
	if strings.Count(all, "#EXT-X-STREAM-INF") != 3 ||
		strings.Index(all, "360p/") > strings.Index(all, "480p/") || strings.Index(all, "480p/") > strings.Index(all, "720p/") {
		t.Fatalf("full master playlist:\n%s", all)
	}
	if got := profileNames(profiles); got != "360p / 480p / 720p" {
		t.Fatalf("profileNames = %q", got)
	}
}
