package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"aurora-link/internal/protocol"
)

// ---- 集めた一覧で core が相手ごとの一覧を持つメモリには上限がある（listBudget） ----

// listHeld は listFlights がいま持っている一覧の数と、そのメモリの見積もり（問い合わせ中のものは最悪の大きさ）。
func listHeld(c *listFlights) (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.cache {
		entries++
		if e.list != nil {
			bytes += e.list.size
		}
	}
	entries += len(c.flights)
	bytes += int64(len(c.flights)) * listFlightReserve
	return entries, bytes
}

// bigListJSON は n 件・説明が desc 字の一覧。
func bigListJSON(prefix string, n, desc int, base time.Time) string {
	var b strings.Builder
	b.WriteString(`{"videos":[`)
	d := strings.Repeat("x", desc)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"%s%07d","title":"t%d","description":"%s","created_at":"%s","has_thumbnail":false}`,
			prefix, i, i, d, base.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339))
	}
	b.WriteString(`]}`)
	return b.String()
}

func manyPeers(n int) []tp {
	var peers []tp
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%c%c", 'a'+i%26, 'a'+i/26) + strings.Repeat("q", 30)
		peers = append(peers, tp{id, fmt.Sprint("P", i), true, true, false, true})
	}
	return peers
}

// 匿名の利用者が ?q= を替えながら開いても、core は ?q= ごとの一覧を覚えない（覚えると ?q= の数だけ 1 MiB 近い一覧が
// 残り、256 MiB の core を使い切らせられた）。
func TestAggregationRandomQueriesDoNotGrowMemory(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := newHarness(t, edgeMux(statusJSON(true, false, manyPeers(8)...),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, bigListJSON(node[:3], 100, 2000, t0))
		}), nil)
	for i := 0; i < 20; i++ {
		w := serve(h.pub, "GET", fmt.Sprintf("/api/aurora/videos?q=r%d", i), "", nil)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"error"`) {
			t.Fatalf("request %d: %d %.200s", i, w.Code, w.Body)
		}
		if n, b := listHeld(h.s.lists); n != 0 || b != 0 {
			t.Fatalf("after %d random queries core still holds %d lists (%d bytes)", i+1, n, b)
		}
	}
}

// ?q= なしの一覧は覚えるが、問い合わせ中のもの・依頼が持っているものと合わせて枠（budget）を超えない。超える分の
// 相手は errors に busy（まとめずに読むことはしない）。依頼が終われば枠は空き、次の依頼には全部の相手の一覧が届く。
func TestAggregationListMemoryStaysInBudget(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var h *harness
	var peak atomic.Int64
	h = newHarness(t, edgeMux(statusJSON(true, false, manyPeers(12)...),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			_, b := listHeld(h.s.lists)
			for {
				p := peak.Load()
				if b <= p || peak.CompareAndSwap(p, b) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			writeJ(w, 200, bigListJSON(node[:3], 100, 2000, t0))
		}), nil)
	budget := int64(2*listFlightReserve + 600<<10)
	h.s.lists = newListFlights(budget, h.clock.Now)
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
				if w.Code != 200 {
					t.Errorf("round %d: %d %.200s", round, w.Code, w.Body)
					return
				}
				got := decode[struct {
					Errors []peerError `json:"errors"`
				}](t, w)
				for _, e := range got.Errors {
					if e.Error != "busy" {
						t.Errorf("round %d: %+v", round, e)
					}
				}
			}()
		}
		wg.Wait()
		_, b := listHeld(h.s.lists)
		c := h.s.lists
		c.mu.Lock()
		used := c.used
		c.mu.Unlock()
		if b > budget || used > budget || used < b {
			t.Fatalf("round %d: held %d used %d budget %d", round, b, used, budget)
		}
		h.clock.Advance(listCacheTTL)
	}
	if p := peak.Load(); p > budget {
		t.Fatalf("peak %d > budget %d", p, budget)
	}
	// 混んでいないときの 1 つの依頼には、全部の相手の一覧が届く
	h.clock.Advance(listCacheTTL)
	h.s.lists = newListFlights(listBudget, h.clock.Now)
	w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("quiet request: %d %.200s", w.Code, w.Body)
	}
}

// 1 つの集めた一覧の問い合わせ（aggregateConcurrency 本）は、本番の枠に同時に入る。見積もりは実際より小さくない。
func TestListBudgetConstants(t *testing.T) {
	if listBudget < aggregateConcurrency*listFlightReserve {
		t.Fatalf("listBudget %d < %d flights x %d", listBudget, aggregateConcurrency, listFlightReserve)
	}
	if unsafe.Sizeof(protocol.Video{}) > videoHeaderBytes {
		t.Fatalf("protocol.Video is %d bytes > videoHeaderBytes %d", unsafe.Sizeof(protocol.Video{}), videoHeaderBytes)
	}
	vs := make([]protocol.Video, protocol.MaxListItems, 2*protocol.MaxListItems)
	for i := range vs {
		vs[i] = protocol.Video{ID: strings.Repeat("a", 10), Title: strings.Repeat("語", protocol.MaxTitleRunes),
			Description: strings.Repeat("😀", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	if n := videosBytes(vs); n > listFlightReserve {
		t.Fatalf("largest list %d > listFlightReserve %d", n, listFlightReserve)
	}
	// 集めた一覧の応答の 1 件の JSON の最大（"<" は \u003c の 6 バイトになる）
	worst := nodeVideo{protocol.Video{ID: strings.Repeat("a", 10), Title: strings.Repeat("<", protocol.MaxTitleRunes),
		Description: strings.Repeat("<", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339), HasThumbnail: true},
		strings.Repeat("a", 32), strings.Repeat("\u2028", protocol.MaxNameRunes)}
	if b, _ := json.Marshal(worst); len(b) > aggItemMaxJSON {
		t.Fatalf("largest aggregate item %d > aggItemMaxJSON %d", len(b), aggItemMaxJSON)
	}
	if unsafe.Sizeof(aggItem{}) > aggItemBytes {
		t.Fatalf("aggItem is %d bytes > aggItemBytes %d", unsafe.Sizeof(aggItem{}), aggItemBytes)
	}
	// 集めた一覧に使う最大（listBudget ＋ 同時の依頼の分）と、JSON を読むあいだの分を足しても、GOMEMLIMIT（200 MiB）の半分より小さい
	if total := listBudget + aggregateSlots*aggregateRequestBytes + 4*userJSONBudget; total > 100<<20 {
		t.Fatalf("aggregate worst case %d MiB is too close to GOMEMLIMIT", total>>20)
	}
}

// ---- 登録した相手が悪くても、集めた一覧のために core が持つメモリは上限を超えない ----

// holdWriter は 200 の応答を書こうとしたところで止まる http.ResponseWriter（遅い利用者・nginx の代わり）。
// 止まっているあいだ、handler は持っているもの（一覧・作った応答）を放さない。
type holdWriter struct {
	h       http.Header
	code    int
	release <-chan struct{}
	held    func()
	once    sync.Once
}

func (w *holdWriter) Header() http.Header { return w.h }
func (w *holdWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *holdWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	if w.code == 200 {
		w.once.Do(func() {
			w.held()
			<-w.release
		})
	}
	return len(p), nil
}

// hostileListJSON は 1 MiB 近い（上限いっぱいの）一覧：100 件、題 200 字・説明 3250 字（UTF-8 で 3 バイトの字）。
func hostileListJSON(base time.Time) string {
	var b strings.Builder
	b.WriteString(`{"videos":[`)
	title := strings.Repeat("あ", protocol.MaxTitleRunes)
	desc := strings.Repeat("い", 3250)
	for i := 0; i < protocol.MaxListItems; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"bad%07d","title":"%s","description":"%s","created_at":"%s","has_thumbnail":false}`,
			i, title, desc, base.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339))
	}
	b.WriteString(`]}`)
	return b.String()
}

func heapAlloc() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// 悪い相手が ?q= ごとに 1 MiB 近い一覧を返し、匿名の利用者が ?q= を替えながら 100 本を同時に開き、応答をゆっくり
// 受け取る。core が持つメモリ（測る）は listBudget ＋ aggregateSlots 本の分より大きくならず、枠（used）も budget を
// 超えない。あふれた依頼は 503 busy で、そのあと正直な依頼はふつうに通る。
func TestAggregationHostilePeerMemoryBounded(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	body := hostileListJSON(t0)
	if len(body) > protocol.MaxJSONBytes || len(body) < protocol.MaxJSONBytes*9/10 {
		t.Fatalf("hostile list is %d bytes", len(body))
	}
	var hostile atomic.Bool
	hostile.Store(true)
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "Hostile", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			if hostile.Load() {
				writeJ(w, 200, body)
				return
			}
			writeJ(w, 200, videoListJSON("hon", 3, t0, time.Minute))
		}), nil)
	c := h.s.lists
	var peakUsed atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			c.mu.Lock()
			u := c.used
			c.mu.Unlock()
			if u > peakUsed.Load() {
				peakUsed.Store(u)
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	base := heapAlloc()

	const n = 100
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)
	var heldN, doneN atomic.Int32
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := &holdWriter{h: http.Header{}, release: release, held: func() { heldN.Add(1) }}
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/aurora/videos?q=r%x", rand.Uint64()), nil)
			h.pub.ServeHTTP(w, req)
			codes[i] = w.code
			doneN.Add(1)
		}()
	}
	// 全部が「200 を書こうとして止まった」か「終わった（503 busy）」になるまで待つ
	deadline := time.Now().Add(30 * time.Second)
	for int(heldN.Load()+doneN.Load()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("held %d done %d of %d", heldN.Load(), doneN.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	held := heapAlloc() - base
	holders := int(heldN.Load())
	bound := int64(listBudget + aggregateSlots*aggregateRequestBytes)
	t.Logf("held responses %d, heap held %.1f MiB (bound %.1f MiB), peak used %.1f MiB (budget %.1f MiB)",
		holders, float64(held)/(1<<20), float64(bound)/(1<<20), float64(peakUsed.Load())/(1<<20), float64(listBudget)/(1<<20))
	// 止まっている依頼は、それぞれ 1 MiB 近い一覧（?q= が違うので分け合わない）か、それを JSON にしたものを持っている
	if live := int64(holders) * int64(len(body)); live > listBudget {
		t.Errorf("%d held responses each carry a ~1 MiB list (%d MiB) > listBudget %d MiB", holders, live>>20, listBudget>>20)
	}
	if held > bound+8<<20 {
		t.Errorf("core holds %d MiB for aggregation > bound %d MiB", held>>20, bound>>20)
	}
	if holders > aggregateSlots {
		t.Errorf("%d aggregate requests running at once (limit %d)", holders, aggregateSlots)
	}
	open()
	wg.Wait()
	close(stop)
	<-sampled
	if p := peakUsed.Load(); p > listBudget {
		t.Errorf("peak used %d > listBudget %d", p, listBudget)
	}
	busy := 0
	for i, code := range codes {
		switch code {
		case 200:
		case 503:
			busy++
		default:
			t.Errorf("request %d: %d", i, code)
		}
	}
	if busy < n-aggregateSlots {
		t.Errorf("only %d of %d requests got 503 busy", busy, n)
	}
	// 終わったら枠は空く（?q= の一覧は覚えない）
	c.mu.Lock()
	used, nf := c.used, len(c.flights)
	c.mu.Unlock()
	if used != 0 || nf != 0 {
		t.Errorf("after the attack: used %d flights %d", used, nf)
	}
	// 正直な依頼はふつうに通る
	hostile.Store(false)
	w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	got := decode[struct {
		Videos []nodeVideo `json:"videos"`
		Errors []peerError `json:"errors"`
	}](t, w)
	if w.Code != 200 || len(got.Videos) != 3 || len(got.Errors) != 0 {
		t.Fatalf("honest request after the attack: %d %.300s", w.Code, w.Body)
	}
}

// 覚えた一覧を捨てても、依頼がまだ持っていれば、その依頼が返すまで枠に数える（捨てて空いたことにしない）。
func TestListCacheEvictionKeepsHeldBytes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	c := newListFlights(1000, clock.Now)
	d := &listData{size: 600, refs: 1} // 依頼が 1 つ持っている
	c.mu.Lock()
	if !c.reserveLocked(d.size) {
		t.Fatal("reserve")
	}
	c.storeLocked(nodeA, d, "")
	if d.refs != 2 || c.used != 600 {
		t.Fatalf("refs %d used %d", d.refs, c.used)
	}
	// 600 + 500 > 1000：覚えた一覧は捨てるが、依頼が持っているので空かない
	if c.reserveLocked(500) {
		t.Fatal("reserved over the budget while a request still holds the evicted list")
	}
	if len(c.cache) != 0 || d.refs != 1 || c.used != 600 {
		t.Fatalf("after eviction: cache %d refs %d used %d", len(c.cache), d.refs, c.used)
	}
	c.mu.Unlock()
	c.release(d)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used != 0 || !c.reserveLocked(500) {
		t.Fatalf("after release: used %d", c.used)
	}
}

// 枠が埋まっていれば、その相手は busy（問い合わせない。まとめずに読むこともしない）。
func TestListBudgetFullMarksPeerBusy(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "A", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, `{"videos":[]}`)
		}), nil)
	h.s.lists = newListFlights(listFlightReserve-1, h.clock.Now)
	w := serve(h.pub, "GET", "/api/aurora/videos?q=x", "", nil)
	got := decode[struct {
		Videos []nodeVideo `json:"videos"`
		Errors []peerError `json:"errors"`
	}](t, w)
	if w.Code != 200 || len(got.Errors) != 1 || got.Errors[0] != (peerError{nodeA, "busy"}) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if n := h.edge.count("/internal/v1/fetch/"); n != 0 {
		t.Fatalf("fetched %d times without budget", n)
	}
}

// 同時に動く集めた一覧が aggregateSlots 本なら、次の依頼は bufWait 待って 503 busy（Retry-After 付き。相手には問い合わせない）。
func TestAggregateSlotsBusy(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "A", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, `{"videos":[]}`)
		}), nil)
	h.s.bufWait = 20 * time.Millisecond
	var held []func()
	for i := 0; i < aggregateSlots; i++ {
		rel, ok := h.s.aggSlots.acquire(t.Context(), 0)
		if !ok {
			t.Fatal("slot")
		}
		held = append(held, rel)
	}
	w := serve(h.pub, "GET", "/api/aurora/videos", "", nil)
	if w.Code != 503 || !strings.Contains(w.Body.String(), `"busy"`) || w.Header().Get("Retry-After") == "" {
		t.Fatalf("want 503 busy, got %d %s", w.Code, w.Body)
	}
	if n := h.edge.count("/internal/v1/fetch/"); n != 0 {
		t.Fatalf("busy request fetched %d times", n)
	}
	held[0]()
	if w := serve(h.pub, "GET", "/api/aurora/videos", "", nil); w.Code != 200 {
		t.Fatalf("after a slot freed: %d %s", w.Code, w.Body)
	}
	for _, rel := range held[1:] {
		rel()
	}
}

// ---- 帰った利用者のための問い合わせは始めず、待つ利用者が全員帰ったら止める ----

func TestListFlightNotStartedForCanceledClient(t *testing.T) {
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "A", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			writeJ(w, 200, `{"videos":[]}`)
		}), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, q := range []string{"", "x"} {
		if d, msg := h.s.sharedList(ctx, nodeA, q); d != nil || msg == "" {
			t.Fatalf("canceled client got %v %q", d, msg)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := h.edge.count("/internal/v1/fetch/"); n != 0 {
		t.Fatalf("canceled client started %d peer fetches", n)
	}
	if n, b := listHeld(h.s.lists); n != 0 || b != 0 {
		t.Fatalf("canceled client left %d flights (%d bytes)", n, b)
	}
}

func TestListFlightCanceledWhenAllWaitersLeave(t *testing.T) {
	var block atomic.Bool
	block.Store(true)
	canceled := make(chan struct{}, 4)
	h := newHarness(t, edgeMux(statusJSON(true, false, tp{nodeA, "A", true, true, false, true}),
		func(w http.ResponseWriter, r *http.Request, node, rest string) {
			if block.Load() {
				select {
				case <-r.Context().Done():
					canceled <- struct{}{}
					return
				case <-time.After(15 * time.Second):
				}
			}
			writeJ(w, 200, `{"videos":[]}`)
		}), nil)
	c := h.s.lists
	waiters := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		if f := c.flights[nodeA+"\x00x"]; f != nil {
			return f.waiters
		}
		return -1
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel1()
	defer cancel2()
	done := make(chan string, 2)
	go func() { _, msg := h.s.sharedList(ctx1, nodeA, "x"); done <- msg }()
	go func() { _, msg := h.s.sharedList(ctx2, nodeA, "x"); done <- msg }()
	deadline := time.Now().Add(5 * time.Second)
	for h.edge.count("/internal/v1/fetch/") < 1 || waiters() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("flight did not start (fetches %d, waiters %d)", h.edge.count("/internal/v1/fetch/"), waiters())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 1 人が帰っても、もう 1 人が待っているので続ける
	cancel1()
	if msg := <-done; msg == "" {
		t.Fatal("canceled waiter must get an error")
	}
	select {
	case <-canceled:
		t.Fatal("flight canceled while another waiter remained")
	case <-time.After(150 * time.Millisecond):
	}
	if n := waiters(); n != 1 {
		t.Fatalf("waiters %d", n)
	}
	// 最後の 1 人も帰ったら、相手への問い合わせを止める（aggregatePeerTimeout まで続けない）
	cancel2()
	<-done
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("flight kept running after all waiters left")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		used, nf := c.used, len(c.flights)
		c.mu.Unlock()
		if used == 0 && nf == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("abandoned flight not released: used %d flights %d", used, nf)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 次の利用者は止めた問い合わせに加わらず、新しく問い合わせる
	block.Store(false)
	d, msg := h.s.sharedList(context.Background(), nodeA, "x")
	if msg != "" || d == nil {
		t.Fatalf("new request after abandon: %v %q", d, msg)
	}
	c.release(d)
	c.mu.Lock()
	if c.used != 0 {
		t.Errorf("used %d after release", c.used)
	}
	c.mu.Unlock()
	if n := h.edge.count("/internal/v1/fetch/"); n != 2 {
		t.Fatalf("fetches %d (want 2)", n)
	}
}
