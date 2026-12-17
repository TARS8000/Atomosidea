package edge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
)

// ---- 正しい鯖の不調で隔離しない（相手の 5xx・core の不調・大きすぎる中身） ----

// B の core・サイトが 500/502/504/401 を返す・つながらない（作り直し中など）とき、B の edge は 503 unavailable を返し、
// A は何度取りに行っても B を点数にせず、隔離もせず、心拍で知らせもしない。
func TestHonestPeerUpstreamFailureNotQuarantined(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", realMon: true})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	detail := "/internal/v1/fetch/" + b.id.NodeID + "/videos/abc0123456"
	handlers := map[string]http.HandlerFunc{
		"500": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 500) },
		"502": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 502) },
		"504": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 504) },
		"401": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 401) },
		"cut": func(w http.ResponseWriter, r *http.Request) {
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				c.Close()
			}
		},
	}
	for name, h := range handlers {
		b.core.set(h)
		for i := 0; i < 30; i++ {
			resp, body := a.call("GET", detail, "", testKey)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("%s #%d: A got %d %s", name, i, resp.StatusCode, body)
			}
			a.clock.Advance(3 * time.Second)
		}
	}
	if p := a.peer(b.id.NodeID); p.Quarantined || a.mon.Score(b.id.NodeID) != 0 {
		t.Fatalf("honest B scored/quarantined: %+v score %.1f", p, a.mon.Score(b.id.NodeID))
	}
	if r := a.n.ownReports(a.st.Snapshot()); len(r) != 0 {
		t.Fatalf("A would report B: %+v", r)
	}

	// B の core のサムネイルが上限（5 MiB）より大きい → B の edge は外に出さず 404（A は点数にしない）
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(6<<20))
		_, _ = w.Write(pngBytes())
		_, _ = w.Write(make([]byte, 6<<20-len(pngBytes())))
	})
	resp, _ := a.call("GET", detail+"/thumbnail", "", testKey)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("big thumbnail: %d", resp.StatusCode)
	}

	// 説明が "&" ばかりの 100 件の一覧（json.Marshal で 1 MiB を超える）→ B は後ろを落として 1 MiB に収める
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		l := protocol.VideoList{}
		for i := 0; i < protocol.MaxListItems; i++ {
			l.Videos = append(l.Videos, protocol.Video{ID: fmt.Sprintf("v%09d", i), Title: "t",
				Description: strings.Repeat("&", protocol.MaxDescRunes), CreatedAt: "2026-01-01T00:00:00Z"})
		}
		b, _ := json.Marshal(l)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
	resp, body := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos", "", testKey)
	var l protocol.VideoList
	if resp.StatusCode != 200 || len(body) > protocol.MaxJSONBytes || json.Unmarshal(body, &l) != nil || len(l.Videos) == 0 {
		t.Fatalf("big list: %d len %d", resp.StatusCode, len(body))
	}
	if p := a.peer(b.id.NodeID); p.Quarantined || a.mon.Score(b.id.NodeID) != 0 {
		t.Fatalf("honest B scored: %+v", p)
	}
}

// ---- この鯖の利用者の依頼の多さで、相手にこの鯖を隔離させない ----

// 匿名の利用者が A の取り次ぎを大量に叩いても、A は相手 B の受け付ける回数・同時の数を超えて送らない
// （超えた分は A がすぐ 503 busy）。B は A を rate_limited にも隔離にもしない。
func TestUserFloodDoesNotGetOwnNodeRateLimited(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", realMon: true, realLimiter: true})
	link(a, b)
	b.core.set(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	var seq atomic.Int64
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 16; i++ {
				id := fmt.Sprintf("x%09d", seq.Add(1))
				resp, _ := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/videos/"+id+"/thumbnail", "", testKey)
				mu.Lock()
				codes[resp.StatusCode]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if codes[http.StatusTooManyRequests] != 0 || codes[http.StatusNotFound] == 0 || codes[http.StatusServiceUnavailable] == 0 {
		t.Fatalf("codes %v (want 404s, local 503 busy, no 429 from B)", codes)
	}
	for _, e := range b.mon.Events(0) {
		if e.NodeID == a.id.NodeID && e.Kind == monitor.KindRateLimited {
			t.Fatalf("B scored A as rate limited: %+v", e)
		}
	}
	if b.peer(a.id.NodeID).Quarantined {
		t.Fatal("B quarantined A")
	}
}

// 相手の 429 に Retry-After があれば、その間は送らない。
func TestPeerRetryAfterRespected(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		http.Error(w, "slow down", 429)
	})
	path := "/internal/v1/fetch/" + mid + "/videos"
	if resp, _ := b.call("GET", path, "", testKey); resp.StatusCode != 429 {
		t.Fatalf("first: %d", resp.StatusCode)
	}
	resp, _ := b.call("GET", path, "", testKey)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" || m.hitCount("/aurora/v1/videos") != 1 {
		t.Fatalf("second: %d hits %d", resp.StatusCode, m.hitCount("/aurora/v1/videos"))
	}
	b.clock.Advance(8 * time.Second)
	m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"videos":[]}`) })
	if resp, _ := b.call("GET", path, "", testKey); resp.StatusCode != 200 {
		t.Fatalf("after cooldown: %d", resp.StatusCode)
	}
}

// ---- JSON の読み込みでメモリを使わせない ----

func TestFetchListOfNumbersRejectedCheaply(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	var body bytes.Buffer
	body.WriteString(`{"videos":[0`)
	for body.Len() < protocol.MaxJSONBytes-4 {
		body.WriteString(",0")
	}
	body.WriteString("]}")
	m.set(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body.Bytes()) })
	resp, _ := b.call("GET", "/internal/v1/fetch/"+m.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != 502 || !b.fmon.has(m.id.NodeID, monitor.KindInvalidResponse) {
		t.Fatalf("status %d events %v", resp.StatusCode, b.fmon.kinds(m.id.NodeID))
	}
}

// ---- 招待：画面で確かめたノード ID と別の鍵を登録させない ----

func TestInviteInspectAndExpectedNodeID(t *testing.T) {
	if !inviteUsable() {
		t.Skip("invite は未実装")
	}
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	_, body := a.call("POST", "/internal/v1/invite", `{}`, testKey)
	var inv struct{ Code string }
	_ = json.Unmarshal(body, &inv)

	resp, body := b.call("POST", "/internal/v1/invites/inspect", `{"invite":"`+inv.Code+`"}`, testKey)
	var ins struct {
		NodeID     string `json:"node_id"`
		Name       string `json:"name"`
		Registered bool   `json:"already_registered"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(body, &ins) != nil || ins.NodeID != a.id.NodeID || ins.Name != "A" || ins.Registered {
		t.Fatalf("inspect: %d %s", resp.StatusCode, body)
	}
	if len(b.st.Snapshot().Peers) != 0 {
		t.Fatal("inspect registered the peer")
	}
	other, _ := identity.Generate()
	resp, body = b.call("POST", "/internal/v1/peers", `{"invite":"`+inv.Code+`","expected_node_id":"`+other.NodeID+`"}`, testKey)
	if resp.StatusCode != 400 || !strings.Contains(string(body), "confirmed") || len(b.st.Snapshot().Peers) != 0 {
		t.Fatalf("mismatch: %d %s", resp.StatusCode, body)
	}
	// 表示の形（4 文字ごとの "-"）でもよい
	resp, body = b.call("POST", "/internal/v1/peers", `{"invite":"`+inv.Code+`","expected_node_id":"`+identity.FormatNodeID(a.id.NodeID)+`"}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("match: %d %s", resp.StatusCode, body)
	}
	// 大文字・小文字の違う項目名で別の node_id を重ねた招待は、inspect でも追加でも断る
	mallory, _ := identity.Generate()
	now := b.clock.Now()
	payload := fmt.Sprintf(`{"v":1,"name":"A","node_id":%q,"NODE_ID":%q,"ed":%q,"wg":%q,"ep":[],"iat":%d,"exp":%d}`,
		a.id.NodeID, mallory.NodeID, identity.EncodeKey(mallory.EdPub), identity.EncodeKey(mallory.WGPub[:]), now.Unix(), now.Add(time.Hour).Unix())
	code := signedInvite(mallory, []byte(payload))
	for _, path := range []string{"/internal/v1/invites/inspect", "/internal/v1/peers"} {
		if resp, body := b.call("POST", path, `{"invite":"`+code+`"}`, testKey); resp.StatusCode != 400 {
			t.Fatalf("%s case-folded invite: %d %s", path, resp.StatusCode, body)
		}
	}
}

// ---- 相手の知らせで出来事の記録を埋めさせない ----

func TestSignalFloodCannotHideEvents(t *testing.T) {
	fn := newFakeNet()
	v := newTestNode(t, fn, nodeOpt{name: "V", realMon: true})
	m := newTestNode(t, fn, nodeOpt{name: "M"})
	link(v, m)
	x, _ := identity.Generate()
	v.addPeer(peerRecord(x, "X"))
	v.n.quarantine(x.NodeID, "点数 100（traversal）", string(monitor.KindTraversal), false)

	vp := m.peer(v.id.NodeID)
	rejected := 0
	for i := 0; i < 120; i++ {
		body, _ := json.Marshal(protocol.Signal{Type: "heartbeat", NodeID: m.id.NodeID, Status: "ok", Version: "x", Time: 1,
			Reports: []protocol.Report{{NodeID: v.id.NodeID, Reason: fmt.Sprint("r", i), At: int64(i + 1)}}})
		if err := m.n.postSignal(t.Context(), vp, body, 2*time.Second); err != nil {
			rejected++
		}
	}
	if rejected < 100 {
		t.Fatalf("only %d of 120 signals rejected", rejected)
	}
	reportedUs := 0
	found := false
	for _, e := range v.mon.Events(defaultEventsLimit) {
		if e.Kind == monitor.KindReportedUs {
			reportedUs++
		}
		if e.Kind == monitor.KindQuarantine && e.NodeID == x.NodeID {
			found = true
		}
	}
	if !found || reportedUs > 1 {
		t.Fatalf("quarantine event visible=%v, reported_us events=%d", found, reportedUs)
	}
	if v.peer(m.id.NodeID).Quarantined {
		t.Fatal("rate limiting alone quarantined M")
	}
	resp, body := v.call("GET", "/internal/v1/events?since=0&limit=1", "", testKey)
	var out struct{ Events []monitor.Event }
	if resp.StatusCode != 200 || json.Unmarshal(body, &out) != nil || len(out.Events) != 1 || out.Events[0].Seq != 1 {
		t.Fatalf("since: %d %s", resp.StatusCode, body)
	}
}

// ---- 取り次ぎの枠：遅い相手・届かない相手で、ほかの相手とのやり取りを止めさせない ----

func TestSlowPeerDoesNotStarveOtherRelays(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", threshold: 1e9})
	h := newTestNode(t, fn, nodeOpt{name: "H"})
	link(a, h)
	slow := newEvilPeer(t, fn, nil)
	a.addPeer(peerRecord(slow.id, "S"))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow.set(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(3 * time.Second):
		}
		fmt.Fprint(w, `{"videos":[]}`)
	})
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.call("GET", "/internal/v1/fetch/"+slow.id.NodeID+"/videos", "", testKey)
		}()
	}
	time.Sleep(300 * time.Millisecond)
	a.core.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"videos":[]}`) })
	h.core.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"videos":[]}`) })
	start := time.Now()
	// H が A の一覧を見る（A の受ける側の枠）
	resp, body := h.call("GET", "/internal/v1/fetch/"+a.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != 200 || time.Since(start) > 2*time.Second {
		t.Fatalf("H -> A list: %d %s after %s", resp.StatusCode, body, time.Since(start))
	}
	// A が H の一覧を見る（A の送る側の枠）
	start = time.Now()
	resp, body = a.call("GET", "/internal/v1/fetch/"+h.id.NodeID+"/videos", "", testKey)
	if resp.StatusCode != 200 || time.Since(start) > 2*time.Second {
		t.Fatalf("A -> H list: %d %s after %s", resp.StatusCode, body, time.Since(start))
	}
	// 管理の依頼もすぐ通る
	if resp, _ := a.call("GET", "/internal/v1/status", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	wg.Wait()
}

// 取り次ぎの枠が埋まっていても、状態・孤立化・孤立の解除は通る。管理の枠が埋まっていても孤立化は通る。
func TestControlEndpointsNotBlockedByFetches(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	for i := 0; i < cap(a.n.fetchPool.global); i++ {
		a.n.fetchPool.global <- struct{}{}
	}
	if resp, body := a.call("GET", "/internal/v1/status", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("status with full fetch pool: %d %s", resp.StatusCode, body)
	}
	for i := 0; i < cap(a.n.ctrlSem); i++ {
		a.n.ctrlSem <- struct{}{}
	}
	if resp, _ := a.call("GET", "/internal/v1/status", "", testKey); resp.StatusCode != 503 {
		t.Fatalf("status with full control pool: %d", resp.StatusCode)
	}
	if resp, body := a.call("POST", "/internal/v1/isolate", `{"reason":"x"}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("isolate: %d %s", resp.StatusCode, body)
	}
	if resp, _ := a.call("POST", "/internal/v1/release-isolation", `{"code":"AAAAA-AAAAA"}`, testKey); resp.StatusCode != 403 {
		t.Fatalf("release-isolation: %d", resp.StatusCode)
	}
}

// ---- 知らせの票 ----

func TestReportVotes(t *testing.T) {
	fn := newFakeNet()
	v := newTestNode(t, fn, nodeOpt{name: "V", realMon: true})
	ids := map[string]*identity.Identity{}
	for _, n := range []string{"M", "H", "R", "T"} {
		id, _ := identity.Generate()
		ids[n] = id
		v.addPeer(peerRecord(id, n))
	}
	m, h, r, tg := ids["M"].NodeID, ids["H"].NodeID, ids["R"].NodeID, ids["T"].NodeID
	now := func() int64 { return v.clock.Now().Unix() }
	rep := func(at int64) []protocol.Report { return []protocol.Report{{NodeID: tg, Reason: "x", At: at}} }

	// 取り下げ：心拍から消えた対象の票は消える
	v.n.processReports(h, rep(now()))
	v.n.processReports(h, nil)
	if n := len(v.mon.Reports(tg)); n != 0 {
		t.Fatalf("retracted vote kept: %d", n)
	}
	// 隔離した鯖の票は数えない
	v.n.processReports(m, rep(now()))
	v.n.quarantine(m, "点数 100（traversal）", string(monitor.KindTraversal), false)
	v.n.processReports(h, rep(now()))
	if v.peer(tg).Quarantined {
		t.Fatal("vote of a quarantined reporter counted")
	}
	// 先の時刻の知らせは数えない
	v.n.processReports(r, rep(now()+3600))
	if v.peer(tg).Quarantined {
		t.Fatal("future-dated report counted")
	}
	// 2 つの今つないでいる鯖 → 隔離
	v.n.processReports(r, rep(now()))
	if !v.peer(tg).Quarantined {
		t.Fatal("two active reporters did not quarantine")
	}
	at := now()
	// 管理者が解く → 同じ古い知らせではまた隔離しない
	if _, err := v.n.releasePeer(tg); err != nil {
		t.Fatal(err)
	}
	v.n.processReports(h, rep(at))
	v.n.processReports(r, rep(at))
	if v.peer(tg).Quarantined {
		t.Fatal("release undone by the same stale reports")
	}
	// 解いた後に隔離し直したという新しい知らせなら数える
	v.clock.Advance(10 * time.Minute)
	v.n.processReports(h, rep(now()))
	v.n.processReports(r, rep(now()))
	if !v.peer(tg).Quarantined {
		t.Fatal("fresh reports after release not counted")
	}
	// 点数を付けたあとに解かれたら、その古い点数で隔離し直さない
	v.n.mu.Lock()
	gen := v.n.relGen[tg]
	v.n.mu.Unlock()
	if _, err := v.n.releasePeer(tg); err != nil {
		t.Fatal(err)
	}
	v.n.quarantineGen(tg, "点数 100（traversal）", "traversal", false, gen, true)
	if v.peer(tg).Quarantined {
		t.Fatal("stale score re-quarantined after release")
	}
}

// 心拍の reports の対象は印（ReportTag）で送る。受け手は自分の相手の印だけを引ける。
func TestReportTagsResolveOnlyKnownTargets(t *testing.T) {
	fn := newFakeNet()
	v := newTestNode(t, fn, nodeOpt{name: "V"})
	a, _ := identity.Generate()
	x, _ := identity.Generate()
	unknown, _ := identity.Generate()
	v.addPeer(peerRecord(a, "A"))
	v.addPeer(peerRecord(x, "X"))
	v.n.processReports(a.NodeID, []protocol.Report{
		{NodeID: protocol.ReportTag(x.NodeID, a.NodeID), Reason: "点数（traversal）", At: 1},
		{NodeID: protocol.ReportTag(unknown.NodeID, a.NodeID), Reason: "?", At: 1},
		{NodeID: protocol.ReportTag(v.id.NodeID, a.NodeID), Reason: "you", At: 1},
	})
	if got := v.fmon.Reports(x.NodeID); got[a.NodeID] == "" {
		t.Fatalf("tagged report not resolved: %v", got)
	}
	if st := v.n.status(); len(st.ReportedUs) != 1 || st.ReportedUs[0].By != a.NodeID {
		t.Fatalf("tagged report about us not resolved: %+v", st.ReportedUs)
	}
	// 別の送り手の印は合わない
	if protocol.ReportTag(x.NodeID, a.NodeID) == protocol.ReportTag(x.NodeID, v.id.NodeID) {
		t.Fatal("tag does not depend on sender")
	}
	for in, want := range map[string]string{"1.4.2-abc": "1.4", "test-1": "test", "2.0": "2.0", "": "dev", "v3.1.4+meta": "v3.1"} {
		if got := peerVersion(in); got != want {
			t.Errorf("peerVersion(%q) = %q want %q", in, got, want)
		}
	}
}

// ---- 内部 API の接続元 ----

func TestInternalClientsGuard(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", tripwires: []string{TripwireInternalAuth}, internalClients: []string{"10.255.255.1"}})
	for i := 0; i < 10; i++ {
		if resp, _ := a.call("GET", "/internal/v1/status", "", "wrong-key-wrong-key-wrong-key-wrong"); resp.StatusCode != 403 {
			t.Fatalf("foreign client: %d", resp.StatusCode)
		}
	}
	if a.trips[TripwireInternalAuth].count() != 0 || a.n.isIsolated(a.st.Snapshot()) {
		t.Fatal("foreign client counted toward the tripwire")
	}
	if resp, _ := a.call("GET", "/internal/v1/healthz", "", ""); resp.StatusCode != 200 {
		t.Fatal("healthz must stay open")
	}
	b := newTestNode(t, fn, nodeOpt{name: "B", tripwires: []string{TripwireInternalAuth}, internalClients: []string{"127.0.0.0/8"}})
	if resp, _ := b.call("GET", "/internal/v1/status", "", "wrong-key-wrong-key-wrong-key-wrong"); resp.StatusCode != 401 || b.trips[TripwireInternalAuth].count() != 1 {
		t.Fatalf("allowed client with bad key: %d", resp.StatusCode)
	}
	if resp, _ := b.call("GET", "/internal/v1/status", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("allowed client: %d", resp.StatusCode)
	}

	// ホスト名は解決したアドレスで比べる
	g := newClientGuard([]string{"aurora-core"})
	addrs := map[string]string{"aurora-core": "172.30.0.5"}
	g.resolve = func(_ context.Context, host string) ([]netip.Addr, error) {
		a, err := netip.ParseAddr(addrs[host])
		return []netip.Addr{a}, err
	}
	if !g.allowed(t.Context(), "172.30.0.5:4000") || g.allowed(t.Context(), "172.30.0.6:4000") {
		t.Fatal("hostname guard")
	}
	if _, err := parseInternalClient("a b"); err == nil {
		t.Fatal("bad entry accepted")
	}
}

// ---- 読めない依頼・接続の作り方の回数 ----

func TestMalformedRequestsAndConnRateScored(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	link(a, b)
	cert := certOf(t, a.id)
	raw := "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\nX-Big: " + strings.Repeat("a", 16<<10) + "\r\n\r\n"
	resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, raw)
	if err != nil || resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("big header: %v %v", resp, err)
	}
	eventually(t, "malformed_request scored", func() bool { return b.fmon.has(a.id.NodeID, monitor.KindMalformedReq) })
	// ふつうの依頼は数えない
	before := b.fmon.count(a.id.NodeID, monitor.KindMalformedReq)
	if resp, _, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("hello: %v %v", resp, err)
	}
	time.Sleep(100 * time.Millisecond)
	if b.fmon.count(a.id.NodeID, monitor.KindMalformedReq) != before {
		t.Fatal("well-formed request counted as malformed")
	}
	// 接続を次々に作る → 回数を超えた分は TLS の前に閉じ、点数にする
	for i := 0; i < connBurst+20; i++ {
		c, err := fn.rawDial(t.Context(), a.id.TunnelIP, b.id.TunnelIP)
		if err == nil {
			c.Close()
		}
	}
	eventually(t, "connection rate scored", func() bool {
		for _, e := range b.fmon.Events(1 << 20) {
			if e.NodeID == a.id.NodeID && e.Kind == monitor.KindRateLimited && strings.Contains(e.Detail, "connections") {
				return true
			}
		}
		return false
	})
}

// ---- 帯域 ----

func TestBytePacerAndMediaConcurrency(t *testing.T) {
	p := newBytePacer(512 << 10)
	start := time.Now()
	for sent := 0; sent < 1<<20; sent += 32 << 10 {
		if !p.wait(t.Context(), 32<<10) {
			t.Fatal("wait failed")
		}
	}
	if d := time.Since(start); d < 800*time.Millisecond {
		t.Fatalf("1 MiB at 512 KiB/s (burst 512 KiB) took only %s", d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if newBytePacer(1<<16).wait(ctx, 1<<20) {
		t.Fatal("canceled wait succeeded")
	}

	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	var rels []func()
	for i := 0; i < peerMediaConcurrency; i++ {
		rel, ok := b.n.mediaPool.acquire(t.Context(), a.id.NodeID, 0)
		if !ok {
			t.Fatal("media slot")
		}
		rels = append(rels, rel)
	}
	resp, body, err := peerRaw(t, fn, a.id.TunnelIP, certOf(t, a.id), b, "GET /aurora/v1/videos/abc0123456/thumbnail HTTP/1.1\r\nHost: x\r\n\r\n")
	if err != nil || resp.StatusCode != 503 || !strings.Contains(string(body), "busy") || len(b.fmon.kinds(a.id.NodeID)) != 0 {
		t.Fatalf("media over limit: %v %s %v", resp, body, err)
	}
	for _, r := range rels {
		r()
	}
	if outMediaInflight >= peerMediaConcurrency || outInflight >= peerConcurrency || outRate >= peerRate || outBurst >= peerBurst {
		t.Fatal("outbound limits must stay below what peers accept")
	}
}

// ---- 招待の接続先・WireGuard の鍵の重なり ----

func TestInviteEndpointPolicy(t *testing.T) {
	if !inviteUsable() {
		t.Skip("invite は未実装")
	}
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	bl := newTestNode(t, fn, nodeOpt{name: "BL", allowLoopback: true})
	mk := func(ep string) string {
		id, _ := identity.Generate()
		code, err := invite.Create(id, "x", []string{ep}, time.Hour, b.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	cases := []struct {
		ep          string
		strict, dev int
	}{
		{"udp://127.0.0.1:51820", 400, 200},
		{"tcp://[::1]:7443", 400, 200},
		{"udp://169.254.169.254:51820", 400, 400},
		{"tcp://[fe80::1]:7443", 400, 400},
		{"tcp://localhost:8080", 200, 200}, // ホスト名は送るときに確かめる
		{"udp://203.0.113.5:51820", 200, 200},
	}
	for _, c := range cases {
		resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+mk(c.ep)+`"}`, testKey)
		if resp.StatusCode != c.strict || (c.strict == 400 && !strings.Contains(string(body), "not allowed")) {
			t.Errorf("%s: %d %s", c.ep, resp.StatusCode, body)
		}
		if resp, body := bl.call("POST", "/internal/v1/peers", `{"invite":"`+mk(c.ep)+`"}`, testKey); resp.StatusCode != c.dev {
			t.Errorf("%s (allow loopback): %d %s", c.ep, resp.StatusCode, body)
		}
	}
}

func TestWGKeyCollisionNamesUnverifiedPeerAndVerification(t *testing.T) {
	if !inviteUsable() {
		t.Skip("invite は未実装")
	}
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	// Mallory の招待に A の WireGuard の鍵が載っていた（先に取り込まされた）
	mallory, _ := identity.Generate()
	squat := peerRecord(mallory, "Alice?")
	squat.WGPub = identity.EncodeKey(a.id.WGPub[:])
	b.addPeer(squat)
	_, body := a.call("POST", "/internal/v1/invite", `{}`, testKey)
	var inv struct{ Code string }
	_ = json.Unmarshal(body, &inv)
	resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+inv.Code+`"}`, testKey)
	if resp.StatusCode != 400 || !strings.Contains(string(body), "never connected") || !strings.Contains(string(body), "Alice?") {
		t.Fatalf("collision: %d %s", resp.StatusCode, body)
	}
	if _, body := b.call("POST", "/internal/v1/invites/inspect", `{"invite":"`+inv.Code+`"}`, testKey); !strings.Contains(string(body), "never connected") {
		t.Fatalf("inspect conflict: %s", body)
	}
	// 本物どうしは mTLS が通ったら verified_at が付く
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	link(a, c)
	if resp, _ := a.call("GET", "/internal/v1/fetch/"+c.id.NodeID+"/hello", "", testKey); resp.StatusCode != 200 {
		t.Fatalf("hello: %d", resp.StatusCode)
	}
	eventually(t, "verified_at on both sides", func() bool {
		return a.peer(c.id.NodeID).VerifiedAt != 0 && c.peer(a.id.NodeID).VerifiedAt != 0
	})
}

// ---- 孤立の解除 ----

func TestReleaseIsolationNotIsolatedDuringLockout(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	a.n.mu.Lock()
	a.n.relLocked = a.clock.Now().Add(time.Hour)
	a.n.mu.Unlock()
	if resp, body := a.call("POST", "/internal/v1/release-isolation", `{"code":"AAAAA-AAAAA"}`, testKey); resp.StatusCode != 409 {
		t.Fatalf("not isolated during lockout: %d %s", resp.StatusCode, body)
	}
}

// ---- 試験の道具 ----

// signedInvite は payload をそのまま id の鍵で署名した招待コードにする（形の悪い招待を作るため）。
func signedInvite(id *identity.Identity, payload []byte) string {
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(id.EdPriv, []byte(invite.SignContext+p))
	return invite.Prefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// ---- 心拍の reports に自分を出したり消したりされても、reported_us の記録は埋まらない ----

// 知らせが消えると reportedUs の項目は消えるが、最後に記録した時刻は残し、初めての知らせにも間隔を掛ける。
func TestReportedUsToggleIsRateLimited(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	a, _ := identity.Generate()
	c, _ := identity.Generate()
	b.addPeer(peerRecord(a, "A"))
	b.addPeer(peerRecord(c, "C"))
	us := []protocol.Report{{NodeID: protocol.ReportTag(b.id.NodeID, a.NodeID), Reason: "点数（traversal）", At: 1}}

	// A が数秒ごとに自分を載せたり外したりする（理由も替える）
	for i := 0; i < 200; i++ {
		r := us
		if i%4 == 0 {
			r = []protocol.Report{{NodeID: us[0].NodeID, Reason: fmt.Sprint("点数（x", i, "）"), At: 1}}
		}
		b.n.processReports(a.NodeID, r)
		if st := b.n.status(); len(st.ReportedUs) != 1 {
			t.Fatalf("round %d: reported_us must still be shown: %+v", i, st.ReportedUs)
		}
		b.clock.Advance(time.Second)
		b.n.processReports(a.NodeID, nil)
		if st := b.n.status(); len(st.ReportedUs) != 0 {
			t.Fatalf("round %d: retracted report still shown: %+v", i, st.ReportedUs)
		}
		b.clock.Advance(time.Second)
	}
	// 400 秒で記録は 1 回だけ
	if got := b.fmon.count(a.NodeID, monitor.KindReportedUs); got != 1 {
		t.Fatalf("toggling produced %d reported_us events in 400s (want 1)", got)
	}
	// ほかの鯖の知らせは別に数える
	b.n.processReports(c.NodeID, []protocol.Report{{NodeID: protocol.ReportTag(b.id.NodeID, c.NodeID), Reason: "r", At: 1}})
	if got := b.fmon.count(c.NodeID, monitor.KindReportedUs); got != 1 {
		t.Fatalf("other reporter: %d", got)
	}
	// 間隔が過ぎれば、また出てきた知らせは記録する
	b.clock.Advance(reportedUsLogGap)
	b.n.processReports(a.NodeID, us)
	if got := b.fmon.count(a.NodeID, monitor.KindReportedUs); got != 2 {
		t.Fatalf("after gap: %d", got)
	}
	// 同じ理由が続くだけなら、間隔が過ぎても記録しない
	b.clock.Advance(2 * reportedUsLogGap)
	b.n.processReports(a.NodeID, us)
	if got := b.fmon.count(a.NodeID, monitor.KindReportedUs); got != 2 {
		t.Fatalf("unchanged report logged again: %d", got)
	}
	// 手入れで古い記録の時刻は片付き、相手を消せば残らない
	b.n.processReports(a.NodeID, nil)
	b.n.maintain()
	b.n.mu.Lock()
	_, kept := b.n.usLogged[a.NodeID]
	b.n.mu.Unlock()
	if kept {
		t.Fatal("stale log time not pruned")
	}
	b.n.processReports(c.NodeID, nil)
	b.n.forgetPeer(c.NodeID)
	b.n.mu.Lock()
	_, kept = b.n.usLogged[c.NodeID]
	b.n.mu.Unlock()
	if kept {
		t.Fatal("log time kept after peer removal")
	}
}
