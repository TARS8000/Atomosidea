package worker

import (
	"testing"
	"time"
)

func TestCleanupAction(t *testing.T) {
	const fresh, old, day = time.Minute, 2 * time.Hour, 25 * time.Hour
	cases := []struct {
		name     string
		target   string
		rowFound bool
		status   string
		ago      time.Duration
		want     bool
	}{
		{"public は今すぐ", "stream", true, "public", fresh, true},
		{"変換中は消さない", "stream", true, "processing", old, false},
		{"検査中は消さない", "game", true, "scanning", day, false},
		{"行が無い・猶予内", "stream", false, "", fresh, false},
		{"行が無い・猶予後（公開前に削除）", "stream", false, "", old, true},
		{"error・猶予内", "static-site", true, "error", fresh, false},
		{"error・猶予後", "static-site", true, "error", old, true},
		{"failed・猶予後", "game", true, "failed", old, true},
		{"quarantined・猶予後", "stream", true, "quarantined", old, true},
		{"差し替え済みサムネイル・猶予後", "video-thumbnail", false, "", old, true},
		{"music・public は今すぐ", "music", true, "public", fresh, true},
		{"music・変換中は消さない", "music", true, "processing", old, false},
		{"music・行が無い・猶予内", "music", false, "", fresh, false},
		{"music・error・猶予後", "music", true, "error", old, true},
		{"music-cover・検査中は消さない", "music-cover", true, "scanning", day, false},
		// cleanupTableQuery は取り込み前の行を 'processing' として返す（公開済みの曲のジャケット差し替え）
		{"music-cover・取り込み前は消さない", "music-cover", true, "processing", day, false},
		{"music-cover・取り込み済み・猶予内", "music-cover", false, "", fresh, false},
		{"music-cover・取り込み済み・猶予後", "music-cover", false, "", old, true},
		{"profile・1 日以内", "profile", false, "", old, false},
		{"profile・1 日後", "profile", false, "", day, true},
		{"知らない target", "something", false, "", day, false},
	}
	for _, c := range cases {
		if got := cleanupAction(c.target, c.rowFound, c.status, c.ago); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
