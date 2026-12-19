package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// チームの 4 つの項目（Docs/AuroraLink.md 4.15.1）：古い state.json は全部 false で読め、
// 全部 false のあいだは保存し直しても中身が変わらない（omitempty）。ON にしたものは往復し、ほかの項目とは独立。
func TestTeamsFieldsMigration(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, "peer")
	if err := s.Update(func(st *State) error {
		st.Settings.AppsViewEnabled = true // アプリの項目が ON でもチームの項目は出ない
		st.Peers = append(st.Peers, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"teams_view_enabled", "teams_share_enabled", "allow_teams_view", "allow_teams_share"} {
		if bytes.Contains(old, []byte(k)) {
			t.Fatalf("%s should be omitted while false: %s", k, old)
		}
	}
	// 前の版の型（チームの項目なし）で、知らない項目なしに読める
	var legacy legacyState
	dec := json.NewDecoder(bytes.NewReader(old))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&legacy); err != nil {
		t.Fatalf("legacy decode: %v\n%s", err, old)
	}
	// 古い state.json（項目が無い）を読む
	s2, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	st := s2.Snapshot()
	if st.Settings.TeamsViewEnabled || st.Settings.TeamsShareEnabled || st.Peers[0].AllowTeamsView || st.Peers[0].AllowTeamsShare {
		t.Fatalf("old state should read as all false: %+v", st)
	}
	// 保存し直しても中身が同じ
	if err := s2.Update(func(st *State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !bytes.Equal(old, again) {
		t.Fatalf("resaved state changed:\n%s\n%s", old, again)
	}
	// ON にして往復（知らない項目を断る読み方でも通る）
	if err := s2.Update(func(st *State) error {
		st.Settings.TeamsViewEnabled = true
		st.Settings.TeamsShareEnabled = true
		st.Peers[0].AllowTeamsView = true
		st.Peers[0].AllowTeamsShare = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s3, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	st = s3.Snapshot()
	if !st.Settings.TeamsViewEnabled || !st.Settings.TeamsShareEnabled || !st.Peers[0].AllowTeamsView || !st.Peers[0].AllowTeamsShare {
		t.Fatalf("round trip lost teams fields: %+v", st)
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if _, err := Decode(b); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 動画・アプリの項目とは独立
	if st.Peers[0].AllowView != p.AllowView || st.Peers[0].AllowShare != p.AllowShare ||
		st.Peers[0].AllowAppsView || st.Peers[0].AllowAppsShare || st.Settings.AppsShareEnabled || !st.Settings.AppsViewEnabled {
		t.Fatalf("other fields changed: %+v", st)
	}
	// 既定は全部 OFF
	d := DefaultState("n")
	if d.Settings.TeamsViewEnabled || d.Settings.TeamsShareEnabled {
		t.Fatal("default state should have teams off")
	}
}
