package store

import (
	"strings"
	"testing"

	"aurora-link/internal/identity"
)

// 新しい項目（quarantine_kind・released_at・verified_at）は保存して読み戻せ、範囲の外は誤り。
// 小さな位数の Ed25519 鍵の相手は state.json に入れられない。
func TestPeerReleaseVerifyFieldsAndWeakKey(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "n")
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, "p")
	p.Quarantine("点数 100（traversal）", 10)
	p.QuarantineKind = "traversal"
	p.ReleasedAt = 20
	p.VerifiedAt = 30
	if err := s.Update(func(st *State) error { st.Peers = append(st.Peers, p); return nil }); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir, "n")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s2.Peer(p.NodeID)
	if got.QuarantineKind != "traversal" || got.ReleasedAt != 20 || got.VerifiedAt != 30 {
		t.Fatalf("round trip: %+v", got)
	}
	got.Unquarantine()
	if got.QuarantineKind != "" || got.Quarantined {
		t.Fatalf("unquarantine: %+v", got)
	}
	for name, mod := range map[string]func(*Peer){
		"negative released": func(q *Peer) { q.ReleasedAt = -1 },
		"negative verified": func(q *Peer) { q.VerifiedAt = -1 },
		"long kind":         func(q *Peer) { q.QuarantineKind = strings.Repeat("k", MaxSourceRunes+1) },
		"weak ed key": func(q *Peer) {
			weak := make([]byte, 32)
			weak[0] = 1
			q.EdPub = identity.EncodeKey(weak)
			q.NodeID = identity.NodeIDFromEdPub(weak)
		},
	} {
		st := DefaultState("n")
		q := newPeer(t, "q")
		mod(&q)
		st.Peers = []Peer{q}
		if err := st.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
