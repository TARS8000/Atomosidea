package store

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"aurora-link/internal/identity"
)

// newPeer は本物の鍵から正しい相手を作る。
func newPeer(t *testing.T, name string) Peer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return Peer{
		NodeID:     id.NodeID,
		Name:       name,
		EdPub:      identity.EncodeKey(id.EdPub),
		WGPub:      identity.EncodeKey(id.WGPub[:]),
		Enabled:    true,
		AllowView:  true,
		AllowShare: true,
		AddedAt:    1700000000,
	}
}

// callInvite は invite.ValidateEndpoint がまだ実装中（panic("TODO")）なら試験を飛ばす。
func callInvite(t *testing.T, fn func() error) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Skipf("invite.ValidateEndpoint is not implemented yet: %v", r)
		}
	}()
	return fn()
}

func readState(t *testing.T, dir string) State {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	st, err := Decode(b)
	if err != nil {
		t.Fatalf("decode saved state: %v", err)
	}
	return st
}

func writeRaw(t *testing.T, dir string, v any) {
	t.Helper()
	var b []byte
	switch x := v.(type) {
	case string:
		b = []byte(x)
	case []byte:
		b = x
	default:
		var err error
		b, err = json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultState(t *testing.T) {
	st := DefaultState("My Node")
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	s := st.Settings
	if st.Version != 1 || !s.Enabled || !s.ShareEnabled || s.NodeName != "My Node" || s.AlertPolicy != AlertAuto ||
		s.AlertThreshold != 2 || s.QuarantineThreshold != 100 || len(st.Peers) != 0 || st.Peers == nil || st.Isolation.Isolated {
		t.Fatalf("unexpected default: %+v", st)
	}
	for _, in := range []string{"", "   ", "\x00‮"} {
		if got := DefaultState(in).Settings.NodeName; got != DefaultNodeName {
			t.Errorf("DefaultState(%q).NodeName = %q", in, got)
		}
	}
	long := strings.Repeat("あ", 100)
	for _, in := range []string{long, "  ‮" + long + "\n", " a\tb ", "x\xff\xfe"} {
		st = DefaultState(in)
		if err := st.Validate(); err != nil {
			t.Fatalf("sanitized default %q must validate: %v", in, err)
		}
		if got := []rune(st.Settings.NodeName); len(got) == 0 || len(got) > 64 {
			t.Fatalf("name not truncated: %d runes", len(got))
		}
	}
	if got := DefaultState(long).Settings.NodeName; got != strings.Repeat("あ", 64) {
		t.Fatalf("truncated name = %q", got)
	}
}

func TestOpenCreatesDefault(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "First")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %v, want 0600", fi.Mode().Perm())
	}
	if got := readState(t, dir); got.Settings.NodeName != "First" {
		t.Fatalf("saved name = %q", got.Settings.NodeName)
	}
	if got := s.Snapshot(); got.Settings.NodeName != "First" || got.Peers == nil {
		t.Fatalf("snapshot = %+v", got)
	}
	if s.Path() != filepath.Join(dir, FileName) {
		t.Fatalf("path = %q", s.Path())
	}
	// 2 回目は読むだけ（既定名は使わない）
	s2, err := Open(dir, "Second")
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Snapshot().Settings.NodeName; got != "First" {
		t.Fatalf("reopen name = %q", got)
	}
}

func TestOpenMissingDir(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "nope"), "x"); err == nil {
		t.Fatal("want error for missing dir")
	}
	if _, err := Open("", "x"); err == nil {
		t.Fatal("want error for empty dir")
	}
}

func TestOpenRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	p1 := newPeer(t, "peer one")
	p2 := newPeer(t, "")
	p2.Quarantine("too many \x00errors‮", 1700000100)
	err = s.Update(func(st *State) error {
		st.Peers = append(st.Peers, p1, p2)
		st.Settings.AlertPolicy = AlertWarn
		st.Settings.QuarantineThreshold = 250.5
		st.Isolation = Isolation{Isolated: true, Reason: "admin", Source: "admin", Since: 5, ReleaseCodeHash: strings.Repeat("ab", 32)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := s.Snapshot()
	s2, err := Open(dir, "other")
	if err != nil {
		t.Fatal(err)
	}
	got := s2.Snapshot()
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("round trip mismatch:\n got %s\nwant %s", gb, wb)
	}
	if got.Peers[1].QuarantineReason != "too many errors" {
		t.Fatalf("reason not sanitized: %q", got.Peers[1].QuarantineReason)
	}
	if p, ok := s2.Peer(p1.NodeID); !ok || p.Name != "peer one" {
		t.Fatalf("Peer() = %+v, %v", p, ok)
	}
	if _, ok := s2.Peer("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); ok {
		t.Fatal("unknown peer found")
	}
}

func TestOpenRejectsBadFiles(t *testing.T) {
	good := DefaultState("node")
	goodJSON, _ := json.Marshal(good)

	cases := map[string]any{
		"empty":         "",
		"not json":      "{",
		"null":          "null",
		"array":         "[]",
		"trailing data": string(goodJSON) + "{}",
		"trailing junk": string(goodJSON) + "x",
		"unknown top":   strings.Replace(string(goodJSON), `"v":1`, `"v":1,"extra":true`, 1),
		"unknown nest":  strings.Replace(string(goodJSON), `"enabled":true`, `"enabled":true,"backdoor":1`, 1),
		"version 2":     strings.Replace(string(goodJSON), `"v":1`, `"v":2`, 1),
		"version 0":     strings.Replace(string(goodJSON), `"v":1`, `"v":0`, 1),
		"bad policy":    strings.Replace(string(goodJSON), `"auto"`, `"yolo"`, 1),
		"wrong type":    strings.Replace(string(goodJSON), `"alert_threshold":2`, `"alert_threshold":"2"`, 1),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, content)
			if _, err := Open(dir, "x"); err == nil {
				t.Fatal("want error")
			}
			// 壊れたファイルを既定で上書きしていないこと
			b, _ := os.ReadFile(filepath.Join(dir, FileName))
			if s, ok := content.(string); ok && string(b) != s {
				t.Fatal("broken file was overwritten")
			}
		})
	}
}

func TestOpenRejectsTooLarge(t *testing.T) {
	dir := t.TempDir()
	big := make([]byte, MaxFileBytes+1)
	for i := range big {
		big[i] = ' '
	}
	writeRaw(t, dir, big)
	if _, err := Open(dir, "x"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenRejectsNonRegular(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, FileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, "x"); err == nil {
		t.Fatal("want error for directory")
	}

	if runtime.GOOS == "windows" {
		return
	}
	dir2 := t.TempDir()
	target := filepath.Join(dir2, "real.json")
	b, _ := json.Marshal(DefaultState("x"))
	if err := os.WriteFile(target, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir2, FileName)); err != nil {
		t.Skip("symlink not supported:", err)
	}
	if _, err := Open(dir2, "x"); err == nil {
		t.Fatal("want error for symlink")
	}
}

func TestOpenRemovesStaleTemps(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, ".tmp-"+FileName+"-123")
	other := filepath.Join(dir, "identity.json")
	for _, p := range []string{stale, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(dir, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale temp not removed")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("other file must stay")
	}
}

func TestValidateSettings(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Settings)
		ok   bool
	}{
		{"default", func(*Settings) {}, true},
		{"policy off", func(s *Settings) { s.AlertPolicy = AlertOff }, true},
		{"policy warn", func(s *Settings) { s.AlertPolicy = AlertWarn }, true},
		{"policy empty", func(s *Settings) { s.AlertPolicy = "" }, false},
		{"policy upper", func(s *Settings) { s.AlertPolicy = "AUTO" }, false},
		{"alert 1", func(s *Settings) { s.AlertThreshold = 1 }, true},
		{"alert 10", func(s *Settings) { s.AlertThreshold = 10 }, true},
		{"alert 0", func(s *Settings) { s.AlertThreshold = 0 }, false},
		{"alert 11", func(s *Settings) { s.AlertThreshold = 11 }, false},
		{"alert -1", func(s *Settings) { s.AlertThreshold = -1 }, false},
		{"quarantine 10", func(s *Settings) { s.QuarantineThreshold = 10 }, true},
		{"quarantine 10000", func(s *Settings) { s.QuarantineThreshold = 10000 }, true},
		{"quarantine 9.99", func(s *Settings) { s.QuarantineThreshold = 9.99 }, false},
		{"quarantine 10000.1", func(s *Settings) { s.QuarantineThreshold = 10000.1 }, false},
		{"quarantine NaN", func(s *Settings) { s.QuarantineThreshold = math.NaN() }, false},
		{"quarantine Inf", func(s *Settings) { s.QuarantineThreshold = math.Inf(1) }, false},
		{"name 64", func(s *Settings) { s.NodeName = strings.Repeat("名", 64) }, true},
		{"name 65", func(s *Settings) { s.NodeName = strings.Repeat("名", 65) }, false},
		{"name empty", func(s *Settings) { s.NodeName = "" }, false},
		{"name spaces", func(s *Settings) { s.NodeName = " a " }, false},
		{"name newline", func(s *Settings) { s.NodeName = "a\nb" }, false},
		{"name control", func(s *Settings) { s.NodeName = "a\x07b" }, false},
		{"name bidi", func(s *Settings) { s.NodeName = "a‮b" }, false},
		{"name bad utf8", func(s *Settings) { s.NodeName = "a\xffb" }, false},
	}
	for _, c := range cases {
		st := DefaultState("node")
		c.mod(&st.Settings)
		err := st.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestValidatePeers(t *testing.T) {
	base := newPeer(t, "base")
	other := newPeer(t, "other")
	cases := []struct {
		name string
		mod  func(st *State)
		ok   bool
	}{
		{"ok", func(st *State) {}, true},
		{"two peers", func(st *State) { st.Peers = append(st.Peers, other) }, true},
		{"nil endpoints", func(st *State) { st.Peers[0].Endpoints = nil }, true},
		{"empty endpoints", func(st *State) { st.Peers[0].Endpoints = []string{} }, true},
		{"empty name", func(st *State) { st.Peers[0].Name = "" }, true},
		{"node id upper", func(st *State) { st.Peers[0].NodeID = strings.ToUpper(st.Peers[0].NodeID) }, false},
		{"node id short", func(st *State) { st.Peers[0].NodeID = st.Peers[0].NodeID[:31] }, false},
		{"node id of other key", func(st *State) { st.Peers[0].NodeID = other.NodeID }, false},
		{"duplicate node", func(st *State) { st.Peers = append(st.Peers, st.Peers[0]) }, false},
		{"ed not base64", func(st *State) { st.Peers[0].EdPub = "!!!" }, false},
		{"ed short", func(st *State) { st.Peers[0].EdPub = base64.StdEncoding.EncodeToString(make([]byte, 31)) }, false},
		{"ed non-canonical", func(st *State) { st.Peers[0].EdPub = nonCanonical(st.Peers[0].EdPub) }, false},
		{"wg not base64", func(st *State) { st.Peers[0].WGPub = "@@" }, false},
		{"wg short", func(st *State) { st.Peers[0].WGPub = base64.StdEncoding.EncodeToString(make([]byte, 31)) }, false},
		{"wg long", func(st *State) { st.Peers[0].WGPub = base64.StdEncoding.EncodeToString(make([]byte, 33)) }, false},
		{"wg zero", func(st *State) { st.Peers[0].WGPub = base64.StdEncoding.EncodeToString(make([]byte, 32)) }, false},
		{"wg non-canonical", func(st *State) { st.Peers[0].WGPub = nonCanonical(st.Peers[0].WGPub) }, false},
		{"duplicate wg", func(st *State) {
			o := other
			o.WGPub = st.Peers[0].WGPub
			st.Peers = append(st.Peers, o)
		}, false},
		{"name control", func(st *State) { st.Peers[0].Name = "x\x1by" }, false},
		{"name too long", func(st *State) { st.Peers[0].Name = strings.Repeat("x", 65) }, false},
		{"name padded", func(st *State) { st.Peers[0].Name = " x" }, false},
		{"5 endpoints", func(st *State) {
			st.Peers[0].Endpoints = []string{"udp://a:1", "udp://b:1", "udp://c:1", "udp://d:1", "udp://e:1"}
		}, false},
		{"reason 200", func(st *State) { st.Peers[0].QuarantineReason = strings.Repeat("理", 200) }, true},
		{"reason 201", func(st *State) { st.Peers[0].QuarantineReason = strings.Repeat("理", 201) }, false},
		{"reason bad utf8", func(st *State) { st.Peers[0].QuarantineReason = "\xff" }, false},
		{"negative added", func(st *State) { st.Peers[0].AddedAt = -1 }, false},
		{"negative quarantined", func(st *State) { st.Peers[0].QuarantinedAt = -1 }, false},
	}
	for _, c := range cases {
		st := DefaultState("node")
		st.Peers = []Peer{base.Clone()}
		c.mod(&st)
		err := st.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// nonCanonical は同じバイト列になる別の base64 表記を作る（最後の文字の使われないビットを立てる）。
func nonCanonical(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	// 32 バイト → 43 文字 + "="。最後の文字の下 2 ビットは使われない
	i := strings.TrimRight(s, "=")
	last := strings.IndexByte(alphabet, i[len(i)-1])
	return i[:len(i)-1] + string(alphabet[last|1]) + s[len(i):]
}

func TestNonCanonicalHelper(t *testing.T) {
	p := newPeer(t, "x")
	nc := nonCanonical(p.WGPub)
	if nc == p.WGPub {
		// たまたまビットが立っていた場合は別のビット
		t.Skip("key already has the bit set")
	}
	a, err1 := identity.DecodeKey32(p.WGPub)
	b, err2 := identity.DecodeKey32(nc)
	if err1 != nil || err2 != nil || a != b {
		t.Skipf("decoder rejects non-canonical form (fine): %v %v", err1, err2)
	}
}

func TestValidateTooManyPeers(t *testing.T) {
	st := DefaultState("node")
	for i := 0; i < MaxPeers; i++ {
		st.Peers = append(st.Peers, newPeer(t, fmt.Sprintf("p%d", i)))
	}
	if err := st.Validate(); err != nil {
		t.Fatalf("%d peers must be ok: %v", MaxPeers, err)
	}
	st.Peers = append(st.Peers, newPeer(t, "one more"))
	if err := st.Validate(); err == nil {
		t.Fatal("want error for too many peers")
	}
}

func TestValidateEndpoints(t *testing.T) {
	st := DefaultState("node")
	p := newPeer(t, "p")
	p.Endpoints = []string{"udp://203.0.113.5:51820", "tcp://example.com:7443", "tcp://[2001:db8::1]:7443"}
	st.Peers = []Peer{p}
	if err := callInvite(t, st.Validate); err != nil {
		t.Fatalf("valid endpoints rejected: %v", err)
	}
	for _, bad := range []string{"", "http://a:1", "udp://a:0", "udp://a:70000", "tcp://a b:1", "udp://a:1/x"} {
		st.Peers[0].Endpoints = []string{bad}
		if err := callInvite(t, st.Validate); err == nil {
			t.Errorf("endpoint %q accepted", bad)
		}
	}
}

func TestValidateIsolation(t *testing.T) {
	cases := []struct {
		name string
		iso  Isolation
		ok   bool
	}{
		{"zero", Isolation{}, true},
		{"full", Isolation{Isolated: true, Reason: "r", Source: "tripwire:internal_auth", Since: 1, ReleaseCodeHash: strings.Repeat("0f", 32)}, true},
		{"hash upper", Isolation{ReleaseCodeHash: strings.Repeat("0F", 32)}, false},
		{"hash short", Isolation{ReleaseCodeHash: strings.Repeat("a", 63)}, false},
		{"hash long", Isolation{ReleaseCodeHash: strings.Repeat("a", 65)}, false},
		{"hash non hex", Isolation{ReleaseCodeHash: strings.Repeat("g", 64)}, false},
		{"reason long", Isolation{Reason: strings.Repeat("r", 201)}, false},
		{"source long", Isolation{Source: strings.Repeat("s", 65)}, false},
		{"negative since", Isolation{Since: -1}, false},
	}
	for _, c := range cases {
		st := DefaultState("node")
		st.Isolation = c.iso
		err := st.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestUpdateKeepsOriginalOnError(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, "p")
	if err := s.Update(func(st *State) error { st.Peers = append(st.Peers, p); return nil }); err != nil {
		t.Fatal(err)
	}
	before := s.Snapshot()
	beforeFile, _ := os.ReadFile(filepath.Join(dir, FileName))

	check := func(label string) {
		t.Helper()
		got := s.Snapshot()
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(before)
		if !bytes.Equal(gb, wb) {
			t.Fatalf("%s: state changed", label)
		}
		fb, _ := os.ReadFile(filepath.Join(dir, FileName))
		if !bytes.Equal(fb, beforeFile) {
			t.Fatalf("%s: file changed", label)
		}
	}

	// fn の誤り（途中まで変えていても元のまま）
	errFn := errors.New("nope")
	err = s.Update(func(st *State) error {
		st.Settings.NodeName = "changed"
		st.Peers[0].Name = "changed"
		st.Peers = nil
		return errFn
	})
	if !errors.Is(err, errFn) {
		t.Fatalf("err = %v", err)
	}
	check("fn error")

	// Validate の誤り
	if err := s.Update(func(st *State) error { st.Settings.AlertThreshold = 99; return nil }); err == nil {
		t.Fatal("want validate error")
	}
	check("validate error")
	if err := s.Update(func(st *State) error { st.Peers = append(st.Peers, st.Peers[0]); return nil }); err == nil {
		t.Fatal("want duplicate error")
	}
	check("duplicate")

	// panic でも元のまま（ロックも外れる）
	func() {
		defer func() { _ = recover() }()
		_ = s.Update(func(st *State) error { st.Peers[0].Enabled = false; panic("boom") })
	}()
	check("panic")

	// 保存の誤り（書けない場所）
	s.mu.Lock()
	realPath := s.path
	s.path = filepath.Join(dir, "missing-dir", FileName)
	s.mu.Unlock()
	if err := s.Update(func(st *State) error { st.Settings.ShareEnabled = false; return nil }); err == nil {
		t.Fatal("want save error")
	}
	s.mu.Lock()
	s.path = realPath
	s.mu.Unlock()
	check("save error")

	if err := s.Update(nil); err == nil {
		t.Fatal("want error for nil fn")
	}
}

func TestUpdatePersists(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	p := newPeer(t, "p")
	if err := s.Update(func(st *State) error {
		st.Peers = append(st.Peers, p)
		st.FindPeer(p.NodeID).AllowShare = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := readState(t, dir); len(got.Peers) != 1 || got.Peers[0].AllowShare {
		t.Fatalf("file = %+v", got.Peers)
	}
	if err := s.Update(func(st *State) error {
		if !st.RemovePeer(p.NodeID) || st.RemovePeer(p.NodeID) {
			return errors.New("remove")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := readState(t, dir); len(got.Peers) != 0 {
		t.Fatalf("file = %+v", got.Peers)
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !bytes.Contains(b, []byte(`"peers": []`)) {
		t.Fatalf("peers must be saved as [] not null: %s", b)
	}
}

func TestSnapshotIsDeepCopy(t *testing.T) {
	p := newPeer(t, "p")
	p.Endpoints = []string{"udp://198.51.100.1:51820"}
	st := DefaultState("node")
	st.Peers = []Peer{p}
	// Validate を通さずに直接入れる（invite の実装を待たない）
	s := &Store{path: filepath.Join(t.TempDir(), FileName), state: st}

	snap := s.Snapshot()
	snap.Peers[0].Endpoints[0] = "tcp://evil:1"
	snap.Peers[0].Name = "evil"
	snap.Peers = append(snap.Peers, Peer{})
	snap.Settings.NodeName = "evil"

	got := s.Snapshot()
	if len(got.Peers) != 1 || got.Peers[0].Endpoints[0] != "udp://198.51.100.1:51820" || got.Peers[0].Name != "p" || got.Settings.NodeName != "node" {
		t.Fatalf("snapshot aliases state: %+v", got)
	}

	one, ok := s.Peer(p.NodeID)
	if !ok {
		t.Fatal("peer not found")
	}
	one.Endpoints[0] = "tcp://evil:1"
	if got, _ := s.Peer(p.NodeID); got.Endpoints[0] != "udp://198.51.100.1:51820" {
		t.Fatal("Peer() aliases state")
	}
}

func TestUpdateDoesNotKeepFnReferences(t *testing.T) {
	s, err := Open(t.TempDir(), "node")
	if err != nil {
		t.Fatal(err)
	}
	var leaked *State
	if err := s.Update(func(st *State) error {
		st.Peers = append(st.Peers, newPeer(t, "p"))
		leaked = st
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	leaked.Peers[0].Quarantined = true
	leaked.Peers[0].NodeID = "x"
	got := s.Snapshot()
	if got.Peers[0].Quarantined || got.Peers[0].NodeID == "x" {
		t.Fatal("state aliases the slice given to fn")
	}
}

func TestPeerHelpers(t *testing.T) {
	p := newPeer(t, "p")
	if !p.Active() {
		t.Fatal("enabled peer must be active")
	}
	p.Quarantine(strings.Repeat("r", 300)+"\x00", -5)
	if !p.Quarantined || p.Active() || len([]rune(p.QuarantineReason)) != 200 || p.QuarantinedAt != 0 {
		t.Fatalf("quarantine: %+v", p)
	}
	p.Unquarantine()
	if p.Quarantined || p.QuarantineReason != "" || p.QuarantinedAt != 0 || !p.Active() {
		t.Fatalf("unquarantine: %+v", p)
	}
	p.Enabled = false
	if p.Active() {
		t.Fatal("disabled peer must not be active")
	}
	ip, ok := p.TunnelIP()
	if !ok || !identity.TunnelPrefix.Contains(ip) {
		t.Fatalf("tunnel ip = %v %v", ip, ok)
	}
	p.WGPub = "bad"
	if _, ok := p.TunnelIP(); ok {
		t.Fatal("bad key must fail")
	}

	st := DefaultState("n")
	a, b, c := newPeer(t, "a"), newPeer(t, "b"), newPeer(t, "c")
	st.Peers = []Peer{a, b, c}
	orig := st.Peers
	if !st.RemovePeer(b.NodeID) {
		t.Fatal("remove failed")
	}
	if len(st.Peers) != 2 || st.Peers[0].NodeID != a.NodeID || st.Peers[1].NodeID != c.NodeID {
		t.Fatalf("after remove: %v", st.Peers)
	}
	if orig[1].NodeID != b.NodeID {
		t.Fatal("RemovePeer modified the original backing array")
	}
	if st.FindPeer(b.NodeID) != nil || st.FindPeer(c.NodeID) == nil {
		t.Fatal("FindPeer")
	}
}

func TestConcurrentUpdates(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "node")
	if err != nil {
		t.Fatal(err)
	}
	peers := make([]Peer, 16)
	for i := range peers {
		peers[i] = newPeer(t, fmt.Sprintf("p%d", i))
	}
	var wg sync.WaitGroup
	for i := range peers {
		wg.Add(2)
		go func(p Peer) {
			defer wg.Done()
			if err := s.Update(func(st *State) error { st.Peers = append(st.Peers, p); return nil }); err != nil {
				t.Error(err)
			}
		}(peers[i])
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				snap := s.Snapshot()
				for k := range snap.Peers {
					snap.Peers[k].Name = "mutated"
				}
				_, _ = s.Peer(peers[0].NodeID)
			}
		}()
	}
	wg.Wait()
	got := s.Snapshot()
	if len(got.Peers) != len(peers) {
		t.Fatalf("peers = %d", len(got.Peers))
	}
	for _, p := range got.Peers {
		if p.Name == "mutated" {
			t.Fatal("snapshot mutation leaked")
		}
	}
	if f := readState(t, dir); len(f.Peers) != len(peers) {
		t.Fatalf("file peers = %d", len(f.Peers))
	}
}

func TestDecodeRejectsDuplicatePeers(t *testing.T) {
	st := DefaultState("node")
	a := newPeer(t, "a")
	st.Peers = []Peer{a, a}
	b, _ := json.Marshal(st)
	if _, err := Decode(b); err == nil {
		t.Fatal("want error")
	}
}
