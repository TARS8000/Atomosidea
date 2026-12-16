package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// ゲーム・静的サイトの 4 つの項目（Docs/AuroraLink.md 4.13.1）：古い state.json は全部 false で読め、
// 全部 false のあいだは保存し直しても中身が変わらない（omitempty）。ON にしたものは往復する。
func TestAppsFieldsMigration(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, "peer")
	if err := s.Update(func(st *State) error { st.Peers = append(st.Peers, p); return nil }); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"apps_view_enabled", "apps_share_enabled", "allow_apps_view", "allow_apps_share"} {
		if bytes.Contains(old, []byte(k)) {
			t.Fatalf("%s should be omitted while false: %s", k, old)
		}
	}
	// 古い state.json（項目が無い）を読む
	s2, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	st := s2.Snapshot()
	if st.Settings.AppsViewEnabled || st.Settings.AppsShareEnabled || st.Peers[0].AllowAppsView || st.Peers[0].AllowAppsShare {
		t.Fatalf("old state should read as all false: %+v", st)
	}
	// 保存し直しても中身が同じ
	if err := s2.Update(func(st *State) error { st.Settings.AlertThreshold = st.Settings.AlertThreshold + 0; return nil }); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(dir, FileName))
	var a, b any
	if json.Unmarshal(old, &a) != nil || json.Unmarshal(again, &b) != nil {
		t.Fatal("bad json")
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	if !bytes.Equal(ab, bb) {
		t.Fatalf("resaved state changed:\n%s\n%s", ab, bb)
	}
	// ON にして往復
	if err := s2.Update(func(st *State) error {
		st.Settings.AppsViewEnabled = true
		st.Settings.AppsShareEnabled = true
		st.Peers[0].AllowAppsView = true
		st.Peers[0].AllowAppsShare = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	st = s3.Snapshot()
	if !st.Settings.AppsViewEnabled || !st.Settings.AppsShareEnabled || !st.Peers[0].AllowAppsView || !st.Peers[0].AllowAppsShare {
		t.Fatalf("round trip lost apps fields: %+v", st)
	}
	// 既定は全部 OFF
	d := DefaultState("n")
	if d.Settings.AppsViewEnabled || d.Settings.AppsShareEnabled {
		t.Fatal("default state should have apps off")
	}
	// 動画の項目とは独立
	if st.Peers[0].AllowView != p.AllowView || st.Peers[0].AllowShare != p.AllowShare {
		t.Fatal("video fields changed")
	}
}
