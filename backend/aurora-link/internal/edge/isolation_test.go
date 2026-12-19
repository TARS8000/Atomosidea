package edge

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/store"
)

var releaseCodeRe = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{5}-[A-HJ-NP-Z2-9]{5}$`)

func TestReleaseCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c := newReleaseCode()
		if !releaseCodeRe.MatchString(c) {
			t.Fatalf("bad code %q", c)
		}
		seen[c] = true
		n, ok := normalizeReleaseCode(" " + strings.ToLower(strings.ReplaceAll(c, "-", "")) + "\n")
		if !ok || n != c {
			t.Fatalf("normalize %q → %q", c, n)
		}
	}
	if len(seen) < 195 {
		t.Fatal("codes repeat")
	}
	for _, bad := range []string{"", "ABCDE-FGHJ", "ABCDE-FGHJKL", "ABCDE-FGHJ1", "ABCDE-FGHJO", "ABCDE_FGHJK"} {
		if _, ok := normalizeReleaseCode(bad); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestSelfIsolationFlow(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)

	resp, body := b.call("POST", "/internal/v1/isolate", `{"reason":"virus ‮scanner"}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("isolate: %d %s", resp.StatusCode, body)
	}
	var st Status
	_ = json.Unmarshal(body, &st)
	if !st.Isolation.Isolated || st.Isolation.Reason != "virus scanner" || st.Isolation.Source != "admin" || st.Listening.Up {
		t.Fatalf("status %+v", st.Isolation)
	}
	// 相手は知らせを受けて B を隔離した
	pa := a.peer(b.id.NodeID)
	// 相手には入口の種類だけを知らせる（管理者の書いた理由はこの鯖の記録だけ）
	if !pa.Quarantined || pa.QuarantineReason != reasonPeerIsolatingPrefix+"孤立化（admin）" {
		t.Fatalf("A did not quarantine B: %+v", pa)
	}
	// トンネルは閉じ、相手は外れた
	if b.tun.IsUp() || len(b.tun.peerIPs()) != 0 {
		t.Fatal("tunnel still open")
	}
	// 解除コード：ファイル（0600）とハッシュ
	codePath := filepath.Join(b.dir, ReleaseCodeFile)
	fi, err := os.Stat(codePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("release code perm %v", fi.Mode().Perm())
	}
	code, err := readReleaseCode(b.dir)
	if err != nil || !releaseCodeRe.MatchString(code) {
		t.Fatalf("code %q %v", code, err)
	}
	iso := b.st.Snapshot().Isolation
	if iso.ReleaseCodeHash != hashReleaseCode(code) || iso.Since == 0 {
		t.Fatalf("isolation %+v", iso)
	}
	if !b.fmon.has("", monitor.KindIsolation) {
		t.Fatal("no self_isolation event")
	}
	// 孤立中：取り次ぎは 503、二度目の孤立は何もしない、設定は変えられる
	resp, body = b.call("GET", "/internal/v1/fetch/"+a.id.NodeID+"/hello", "", testKey)
	if resp.StatusCode != 503 || !strings.Contains(string(body), `"isolated"`) {
		t.Fatalf("fetch while isolated: %d %s", resp.StatusCode, body)
	}
	b.call("POST", "/internal/v1/isolate", `{"reason":"again"}`, testKey)
	if b.st.Snapshot().Isolation.ReleaseCodeHash != iso.ReleaseCodeHash {
		t.Fatal("second isolate replaced the code")
	}
	if resp, _ := b.call("PUT", "/internal/v1/settings", `{"share_enabled":false}`, testKey); resp.StatusCode != 200 || b.tun.IsUp() {
		t.Fatal("settings change while isolated must work and keep the tunnel down")
	}
	// 間違ったコード 5 回 → 10 分受け付けない（正しいコードでも）
	for i := 0; i < 5; i++ {
		resp, _ := b.call("POST", "/internal/v1/release-isolation", `{"code":"AAAAA-AAAAA"}`, testKey)
		if resp.StatusCode != 403 {
			t.Fatalf("wrong code %d: %d", i, resp.StatusCode)
		}
	}
	if resp, _ := b.call("POST", "/internal/v1/release-isolation", `{"code":"`+code+`"}`, testKey); resp.StatusCode != 429 {
		t.Fatalf("locked: %d", resp.StatusCode)
	}
	b.clock.Advance(9 * time.Minute)
	if resp, _ := b.call("POST", "/internal/v1/release-isolation", `{"code":"`+code+`"}`, testKey); resp.StatusCode != 429 {
		t.Fatalf("still locked: %d", resp.StatusCode)
	}
	b.clock.Advance(2 * time.Minute)
	resp, body = b.call("POST", "/internal/v1/release-isolation", `{"code":"`+strings.ToLower(code)+`"}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("release: %d %s", resp.StatusCode, body)
	}
	_ = json.Unmarshal(body, &st)
	if st.Isolation.Isolated || !st.Listening.Up || !b.tun.IsUp() || !b.tun.hasPeer(a.id.TunnelIP) {
		t.Fatalf("not released: %+v up=%v", st.Isolation, b.tun.IsUp())
	}
	if _, err := os.Stat(codePath); !os.IsNotExist(err) {
		t.Fatal("release code file not removed")
	}
	if resp, _ := b.call("POST", "/internal/v1/release-isolation", `{"code":"`+code+`"}`, testKey); resp.StatusCode != 409 {
		t.Fatalf("release when not isolated: %d", resp.StatusCode)
	}
	// A の側の隔離は A の管理者が解くまで残る
	if !a.peer(b.id.NodeID).Quarantined {
		t.Fatal("A released B by itself")
	}
}

func TestIsolationRequestFiles(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	if err := WriteIsolateRequest(b.dir, "IDS: trojan found"); err != nil {
		t.Fatal(err)
	}
	b.n.pollRequestFiles()
	iso := b.st.Snapshot().Isolation
	if !iso.Isolated || iso.Source != "cli" || iso.Reason != "IDS: trojan found" {
		t.Fatalf("isolation %+v", iso)
	}
	if _, err := os.Stat(filepath.Join(b.dir, IsolateRequestFile)); !os.IsNotExist(err) {
		t.Fatal("isolate.request not removed")
	}
	if b.tun.IsUp() {
		t.Fatal("tunnel up")
	}
	// 中身が JSON でなくても孤立する（理由は既定）
	if err := WriteReleaseRequest(b.dir); err != nil {
		t.Fatal(err)
	}
	b.n.pollRequestFiles()
	if b.st.Snapshot().Isolation.Isolated || !b.tun.IsUp() {
		t.Fatal("release.request did not release")
	}
	if err := os.WriteFile(filepath.Join(b.dir, IsolateRequestFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.n.pollRequestFiles()
	if iso := b.st.Snapshot().Isolation; !iso.Isolated || iso.Reason != "isolate.request" {
		t.Fatalf("garbage request: %+v", iso)
	}
	// 両方あれば、解除してから孤立する（最後は孤立）
	_ = WriteReleaseRequest(b.dir)
	_ = WriteIsolateRequest(b.dir, "second")
	b.n.pollRequestFiles()
	if iso := b.st.Snapshot().Isolation; !iso.Isolated || iso.Reason != "second" {
		t.Fatalf("both requests: %+v", iso)
	}
}

func TestIsolationRequestIgnoredWhenFileTripwireOff(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", tripwires: []string{TripwireInternalAuth}})
	_ = WriteIsolateRequest(b.dir, "x")
	b.n.pollRequestFiles()
	if b.st.Snapshot().Isolation.Isolated {
		t.Fatal("isolated although file tripwire is off")
	}
}

func TestIsolationFailsClosedWhenStateCannotBeSaved(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	b.fst.setFail(true)
	b.n.selfIsolate("disk full", "admin")
	if !b.n.status().Isolation.Isolated || b.tun.IsUp() || len(b.tun.peerIPs()) != 0 {
		t.Fatal("not isolated in memory")
	}
	// 隔離も保存できなくてもメモリで続ける
	b.n.quarantine(a.id.NodeID, "x", kindAdmin, true)
	if b.n.peerActive(b.st.Snapshot(), b.peer(a.id.NodeID)) {
		t.Fatal("memory quarantine not applied")
	}
	code, err := readReleaseCode(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.n.releaseWithCode("ZZZZZ-ZZZZZ"); err == nil {
		t.Fatal("wrong code accepted")
	}
	b.fst.setFail(false)
	if err := b.n.releaseWithCode(code); err != nil {
		t.Fatal(err)
	}
	if b.n.status().Isolation.Isolated || !b.tun.IsUp() {
		t.Fatal("not released")
	}
}

func TestServeKeepsIsolationAtStartupAndStops(t *testing.T) {
	fn := newFakeNet()
	id, _ := identity.Generate()
	dir := t.TempDir()
	cfg, err := Config{DataDir: dir, InternalKey: testKey, InternalListen: "127.0.0.1:0", Logger: testLogger()}.normalized()
	if err != nil {
		t.Fatal(err)
	}
	st := newFakeStore("B")
	st.st.Isolation = store.Isolation{Isolated: true, Reason: "before restart", Source: "admin", Since: 1, ReleaseCodeHash: hashReleaseCode("ABCDE-FGHJK")}
	tun := newFakeTunnel(fn, id.TunnelIP)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, err := newNode(ctx, nodeOptions{Config: cfg, Identity: id, Store: st, Monitor: newFakeMonitor(100), Tunnel: tun,
		Limiter: &fakeLimiter{}, Checker: testChecker(t), Invite: testInvite()})
	if err != nil {
		t.Fatal(err)
	}
	peerLn, _ := tun.Listen(443)
	intLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- n.serve(peerLn, intLn) }()
	url := "http://" + intLn.Addr().String() + "/internal/v1/healthz"
	eventually(t, "healthz", func() bool {
		resp, err := http.Get(url)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	if tun.IsUp() {
		t.Fatal("tunnel up although isolated")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
}
