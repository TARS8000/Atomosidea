package main

import (
	"testing"

	"github.com/atmosidea/shared/progress"
)

func TestVisibleProgress(t *testing.T) {
	cases := []struct {
		status, stage string
		want          bool
	}{
		{"processing", "converting", true},
		{"scanning", "queued", true},
		{StatusPublic, "converting", false}, // 公開済みに残った古いキー
		{StatusPublic, "enhancing", true},
		{StatusPublic, "enhance_uploading", true},
		{"error", "converting", false},
		{"quarantined", "downloading", false},
	}
	for _, c := range cases {
		got := visibleProgress(c.status, &progress.Progress{Stage: c.stage}) != nil
		if got != c.want {
			t.Errorf("status=%s stage=%s: got %v want %v", c.status, c.stage, got, c.want)
		}
	}
	if visibleProgress("processing", nil) != nil {
		t.Error("nil should stay nil")
	}
}
