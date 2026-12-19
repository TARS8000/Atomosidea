package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 自動公開モードの項目（Docs/AuroraLink.md 4.14.9）が無い前の版の state.json の形（store.go の前の版の型を写したもの）。
type legacySettings struct {
	Enabled             bool    `json:"enabled"`
	ShareEnabled        bool    `json:"share_enabled"`
	NodeName            string  `json:"node_name"`
	AlertPolicy         string  `json:"alert_policy"`
	AlertThreshold      int     `json:"alert_threshold"`
	QuarantineThreshold float64 `json:"quarantine_threshold"`
	AppsViewEnabled     bool    `json:"apps_view_enabled,omitempty"`
	AppsShareEnabled    bool    `json:"apps_share_enabled,omitempty"`
}

type legacyPeer struct {
	NodeID           string   `json:"node_id"`
	Name             string   `json:"name"`
	EdPub            string   `json:"ed"`
	WGPub            string   `json:"wg"`
	Endpoints        []string `json:"endpoints"`
	Enabled          bool     `json:"enabled"`
	AllowView        bool     `json:"allow_view"`
	AllowShare       bool     `json:"allow_share"`
	AllowAppsView    bool     `json:"allow_apps_view,omitempty"`
	AllowAppsShare   bool     `json:"allow_apps_share,omitempty"`
	Quarantined      bool     `json:"quarantined"`
	QuarantineReason string   `json:"quarantine_reason,omitempty"`
	QuarantinedAt    int64    `json:"quarantined_at,omitempty"`
	QuarantineKind   string   `json:"quarantine_kind,omitempty"`
	ReleasedAt       int64    `json:"released_at,omitempty"`
	VerifiedAt       int64    `json:"verified_at,omitempty"`
	AddedAt          int64    `json:"added_at"`
}

type legacyState struct {
	Version   int            `json:"v"`
	Settings  legacySettings `json:"settings"`
	Peers     []legacyPeer   `json:"peers"`
	Isolation Isolation      `json:"isolation"`
}

// 新しい項目が全部 OFF・空のあいだは、前の版と 1 バイトも違わない JSON になる（前の版の edge に戻せる）。
func TestPublicFieldsOffSameAsLegacy(t *testing.T) {
	st := DefaultState("node")
	st.Settings.AppsViewEnabled = true
	p := newPeer(t, "peer")
	p.Endpoints = []string{"udp://203.0.113.1:51820"}
	p.Quarantine("理由", 5)
	p.VerifiedAt = 7
	st.Peers = append(st.Peers, p, newPeer(t, "peer2"))
	st.Isolation = Isolation{Isolated: true, Reason: "r", Source: "admin", Since: 3}
	st.Block("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "x", 1)
	st.Unblock("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") // 空に戻す
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}

	var legacy legacyState
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	// 前の版の型に読むと、知らない項目が無い
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&legacy); err != nil {
		t.Fatalf("legacy decode: %v\n%s", err, b)
	}
	want, _ := json.MarshalIndent(legacy, "", "  ")
	got, _ := json.MarshalIndent(st, "", "  ")
	if !bytes.Equal(got, want) {
		t.Fatalf("differs from legacy format:\n%s\n%s", got, want)
	}
	for _, k := range []string{"public_mode", "origin", "introduced_by", "public_blocked"} {
		if bytes.Contains(got, []byte(k)) {
			t.Fatalf("%s should be omitted: %s", k, got)
		}
	}

	// 保存したファイルも同じ
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(cur *State) error { *cur = st.Clone(); return nil }); err != nil {
		t.Fatal(err)
	}
	file, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !bytes.Equal(file, append(want, '\n')) {
		t.Fatalf("saved file differs from legacy format:\n%s", file)
	}
}

// 新しい項目は保存して読み戻せる（知らない項目を断る読み方でも通る）。
func TestPublicFieldsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "n")
	if err != nil {
		t.Fatal(err)
	}
	intro := newPeer(t, "intro")
	p := newPeer(t, "auto")
	p.Origin = OriginPublic
	p.IntroducedBy = intro.NodeID
	blocked := newPeer(t, "blocked")
	if err := s.Update(func(st *State) error {
		st.Settings.PublicMode = true
		st.Peers = append(st.Peers, intro, p)
		st.Block(blocked.NodeID, "管理者が削除\x00\u202e", 123)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir, "n")
	if err != nil {
		t.Fatal(err)
	}
	st := s2.Snapshot()
	got := st.FindPeer(p.NodeID)
	if !st.Settings.PublicMode || got == nil || !got.IsPublic() || got.IntroducedBy != intro.NodeID {
		t.Fatalf("round trip: %+v", st)
	}
	if st.FindPeer(intro.NodeID).IsPublic() {
		t.Fatal("invite peer reported as public")
	}
	if len(st.PublicBlocked) != 1 || st.PublicBlocked[0] != (BlockedNode{NodeID: blocked.NodeID, Reason: "管理者が削除", At: 123}) {
		t.Fatalf("blocked: %+v", st.PublicBlocked)
	}
	if !st.IsBlocked(blocked.NodeID) || st.IsBlocked(p.NodeID) {
		t.Fatal("IsBlocked")
	}
	// Snapshot は深い複製
	st.PublicBlocked[0].Reason = "changed"
	if s2.Snapshot().PublicBlocked[0].Reason != "管理者が削除" {
		t.Fatal("snapshot shares blocked slice")
	}
	// 外すと項目ごと消える
	if err := s2.Update(func(st *State) error {
		if !st.Unblock(blocked.NodeID) || st.Unblock(blocked.NodeID) {
			t.Error("Unblock result")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	file, _ := os.ReadFile(filepath.Join(dir, FileName))
	if bytes.Contains(file, []byte("public_blocked")) {
		t.Fatalf("empty blocked list should be omitted: %s", file)
	}
}

func TestBlockDedupeAndCap(t *testing.T) {
	id := func(i int) string {
		s := fmt.Sprintf("%032d", i)
		return strings.Map(func(r rune) rune { return 'a' + (r - '0') }, s) // 0-9 → a-j
	}
	var st State
	st.Block(id(1), "a", 10)
	st.Block(id(2), "b", 20)
	st.Block(id(1), "c", 30) // 同じノードは新しくして末尾へ
	if len(st.PublicBlocked) != 2 || st.PublicBlocked[0].NodeID != id(2) ||
		st.PublicBlocked[1] != (BlockedNode{NodeID: id(1), Reason: "c", At: 30}) {
		t.Fatalf("dedupe: %+v", st.PublicBlocked)
	}
	st.Block(id(3), "", -5)
	if st.PublicBlocked[2].At != 0 {
		t.Fatal("negative time kept")
	}
	st = State{}
	for i := 0; i < MaxBlocked+10; i++ {
		st.Block(id(i), "r", int64(i))
	}
	if len(st.PublicBlocked) != MaxBlocked || st.PublicBlocked[0].NodeID != id(10) || st.PublicBlocked[MaxBlocked-1].NodeID != id(MaxBlocked+9) {
		t.Fatalf("cap: %d %+v", len(st.PublicBlocked), st.PublicBlocked[0])
	}
	if st.IsBlocked(id(9)) || !st.IsBlocked(id(10)) {
		t.Fatal("oldest not dropped")
	}
	full := DefaultState("n")
	full.PublicBlocked = st.PublicBlocked
	if err := full.Validate(); err != nil {
		t.Fatalf("full list: %v", err)
	}
}

func TestPublicFieldsValidate(t *testing.T) {
	good := "abcdefghijklmnopqrstuvwxyz234567"
	other := newPeer(t, "o")
	for name, mod := range map[string]func(*State){
		"bad origin":           func(st *State) { st.Peers[0].Origin = "invite" },
		"upper origin":         func(st *State) { st.Peers[0].Origin = "Public" },
		"bad introduced_by":    func(st *State) { st.Peers[0].IntroducedBy = "ABC" },
		"short introduced_by":  func(st *State) { st.Peers[0].IntroducedBy = good[:31] },
		"self introduced_by":   func(st *State) { st.Peers[0].IntroducedBy = st.Peers[0].NodeID },
		"blocked bad id":       func(st *State) { st.PublicBlocked = []BlockedNode{{NodeID: "x", At: 1}} },
		"blocked empty id":     func(st *State) { st.PublicBlocked = []BlockedNode{{At: 1}} },
		"blocked duplicate":    func(st *State) { st.PublicBlocked = []BlockedNode{{NodeID: good}, {NodeID: good}} },
		"blocked negative":     func(st *State) { st.PublicBlocked = []BlockedNode{{NodeID: good, At: -1}} },
		"blocked dirty reason": func(st *State) { st.PublicBlocked = []BlockedNode{{NodeID: good, Reason: " x\u202e"}} },
		"blocked long reason":  func(st *State) { st.PublicBlocked = []BlockedNode{{NodeID: good, Reason: strings.Repeat("r", 201)}} },
		"blocked too many": func(st *State) {
			st.PublicBlocked = nil
			for i := 0; i <= MaxBlocked; i++ {
				id := []byte(good)
				id[0], id[1] = 'a'+byte(i%26), 'a'+byte(i/26)
				st.PublicBlocked = append(st.PublicBlocked, BlockedNode{NodeID: string(id)})
			}
		},
	} {
		st := DefaultState("n")
		st.Peers = []Peer{newPeer(t, "p")}
		mod(&st)
		if err := st.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	st := DefaultState("n")
	p := newPeer(t, "p")
	p.Origin = OriginPublic
	p.IntroducedBy = other.NodeID
	st.Peers = []Peer{p}
	st.PublicBlocked = []BlockedNode{{NodeID: good, Reason: "ok", At: 1}, {NodeID: other.NodeID}}
	if err := st.Validate(); err != nil {
		t.Fatalf("valid state rejected: %v", err)
	}
	// 知らない項目を断る読み方でも新しい項目は通り、知らない項目は今までどおり断る
	b, _ := json.Marshal(st)
	if _, err := Decode(b); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Decode(bytes.Replace(b, []byte(`"public_blocked"`), []byte(`"public_blockd"`), 1)); err == nil {
		t.Fatal("unknown field accepted")
	}
}
