package core

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/protocol"
)

// core のメモリと、この鯖の nginx への問い合わせを守る上限。
//
// core はコンテナの上限 256 MiB（GOMEMLIMIT 200 MiB）で動く。応答を丸ごと読む処理（JSON・再生リスト）は
// 同時の数を決めて、匿名の利用者と相手の鯖がいくら依頼を重ねてもメモリを使い切らせない。
// サムネイルと TS は丸ごと読まず、先頭を確かめてから流す（user.go・export.go）。
const (
	// userJSONBudget は利用者向けの JSON（相手の一覧・詳細。1 件 1 MiB まで）を丸ごと読むのに使ってよいバイト数（core 全体）。
	// 枠は edge の応答のヘッダーが届いてから取る（相手を待っているあいだは取らない）。大きさは Content-Length が
	// 分かればその分、分からなければ上限の分。相手 1 つの一覧・詳細（/api/aurora/peers/{node}/videos...）は、読んだ
	// ものを使って応答を書き終えるまで枠を持つ。集めた一覧の問い合わせは、読んで Clean したら返す（そこからは listBudget）。
	// 読むあいだに使うのは、本文 R と Clean する前の中身（文字列は R の 3 倍まで：壊れた UTF-8 の 1 バイトは U+FFFD の
	// 3 バイトになる）なので、core 全体で 4 × userJSONBudget = 32 MiB まで。
	userJSONBudget = 8 * protocol.MaxJSONBytes
	// userPlaylistBudget は再生リスト（256 KiB まで）の枠。JSON とは別にして、一覧が混んでいても再生は止まらない。
	userPlaylistBudget = 16 * protocol.MaxPlaylistBytes
	// exportBufSlots は相手向け（この鯖の一覧・詳細・再生リスト）で同時に丸ごと読む数（JSON は 2 MiB まで）。
	exportBufSlots = 8
	// bufWait は空きを待つ長さ（過ぎたら 503 busy。nginx も相手の edge も覚えない・点数にしない）。
	bufWait = 3 * time.Second

	// ---- 「すべての鯖」の一覧（GET /api/aurora/videos、user.go の handleAllVideos・listFlights）のメモリ ----
	//
	// core がこのために持つメモリは、次の 2 つの合計より大きくならない（匿名の利用者が依頼をいくつ重ねても、
	// 登録した相手が毎回最大の一覧を返しても）：
	//
	//   (1) 相手ごとの一覧（Clean したもの）：listBudget = 24 MiB（core 全体で 1 つ）。listFlights.used は
	//       「問い合わせ中の 1 本ごとに listFlightReserve（読む前に取る）」＋「持っているもの（覚えている cache・
	//       応答を書き終えていない依頼）がいる一覧の大きさ（何人が持っていても 1 回）」で、listBudget を超えない。
	//       一覧はこのどちらかに数えられているあいだだけ参照される（依頼は応答を書き終えてから返す）。足りなければ
	//       覚えた一覧を捨て、それでも足りなければその相手は errors に busy（まとめずに読むことはしない）。
	//   (2) 依頼ごとの一時的なもの：同時に動く依頼は aggregateSlots = 4 本まで（空かなければ bufWait 待って 503 busy。
	//       相手の点数にはしない）。1 本が使うのは aggregateRequestBytes（動画は約 6.7 MiB、アプリ（4.13.7）は約 9.0 MiB）まで：
	//         応答の JSON（1 件ずつ作る）200 件 × aggItemMaxJSON 32 KiB = 6.25 MiB（アプリは aggAppItemMaxJSON 40 KiB ＋ url で約 8 MiB）
	//         並べるための写し（文字列は一覧と分け合う）(32 相手 × 100 件 + 2 × 200 件) × aggItemBytes 160 B ≈ 0.55 MiB（アプリは 256 B で 0.9 MiB）
	//       4 本で約 36 MiB（アプリのとき）。
	//
	// 合わせて 24 + 36 ≈ 60 MiB。一覧を読むあいだの本文と Clean する前の中身は userJSONBudget の側（32 MiB まで）。
	// どれも最悪の場合で、足しても 92 MiB ほど。GOMEMLIMIT 200 MiB（コンテナ 256 MiB）より十分小さい。
	// ふつうの使い方（相手が数個・見る人が 1 人）では、1 本の依頼の問い合わせ（同時に aggregateConcurrency 本）が
	// listBudget に入るので、前と同じように全部の相手の一覧が届く（試験で確かめる）。
	//
	// 覚えるのは ?q= なしの一覧だけ（相手ごとに 1 つ、listCacheTTL・誤りは listErrorTTL）。?q= の付いた一覧は覚えない
	// （利用者が好きに選べる ?q= で覚えるものを増やさせない）。同じ（相手・?q=）の同時の問い合わせは 1 本にまとめる。
	aggregateSlots = 4
	listBudget     = 24 << 20
	listCacheTTL   = 5 * time.Second
	listErrorTTL   = 1 * time.Second
	// videoHeaderBytes は protocol.Video 1 件の、文字列の中身を除いた大きさ（unsafe.Sizeof は 72。余裕をみる）。
	videoHeaderBytes = 96
	// listEntryOverhead は一覧 1 つの、中身のほかの大きさ（map の項目・構造体・キー）。
	listEntryOverhead = 1 << 10
	// videoListReserve は Clean したあとの動画の一覧 1 つの最大の大きさ（約 2 MiB）：100 件、配列は伸ばしたときの余りを見て
	// 2 倍、文字列は ID 10 バイト・題 200 字・説明 5000 字（UTF-8 で 1 字 4 バイトまで）・created_at（32 バイトとみる）。
	videoListReserve = listEntryOverhead +
		protocol.MaxListItems*(2*videoHeaderBytes+16+4*protocol.MaxTitleRunes+4*protocol.MaxDescRunes+32)
	// appHeaderBytes は protocol.App 1 件の、文字列の中身を除いた大きさ（unsafe.Sizeof は 144。余裕をみる）。
	appHeaderBytes = 192
	// appListReserve は Clean したあとのアプリ（ゲーム・静的サイト）の一覧 1 つの最大の大きさ（約 2.1 MiB）：動画の分に
	// 種類（4 バイト）と entry（MaxAppPathBytes）を足したもの。
	appListReserve = listEntryOverhead +
		protocol.MaxAppListItems*(2*appHeaderBytes+16+4+4*protocol.MaxTitleRunes+4*protocol.MaxDescRunes+32+protocol.MaxAppPathBytes)
	// teamHeaderBytes は protocol.Team 1 件の、文字列の中身を除いた大きさ（unsafe.Sizeof は 72。余裕をみる）。
	teamHeaderBytes = 96
	// teamListReserve は Clean したあとのチームの一覧 1 つの最大の大きさ（約 2.1 MiB。4.15）：100 件、配列は 2 倍、
	// 文字列はトークン 24 バイト・名前 255 字・説明 5000 字（1 字 4 バイトまで）・created_at（32 バイトとみる）。
	teamListReserve = listEntryOverhead +
		protocol.MaxTeamListItems*(2*teamHeaderBytes+24+4*protocol.MaxTeamNameRunes+4*protocol.MaxDescRunes+32)
	// musicHeaderBytes は protocol.Music 1 件の、文字列の中身を除いた大きさ（unsafe.Sizeof は 96。余裕をみる）。
	musicHeaderBytes = 128
	// musicListReserve は Clean したあとの曲の一覧 1 つの最大の大きさ（約 2.2 MiB。4.16）：100 件、配列は 2 倍、
	// 文字列は ID 10 バイト・題 200 字・アーティスト 200 字・説明 5000 字（1 字 4 バイトまで）・created_at（32 バイトとみる）。
	musicListReserve = listEntryOverhead +
		protocol.MaxMusicListItems*(2*musicHeaderBytes+16+4*protocol.MaxTitleRunes+4*protocol.MaxArtistRunes+4*protocol.MaxDescRunes+32)
	// listFlightReserve は問い合わせ中の 1 本ごとに取る枠（動画・アプリ・チーム・曲の一覧のいちばん大きいもの）。
	listFlightReserve = max(videoListReserve, appListReserve, teamListReserve, musicListReserve)
	// aggItemMaxJSON は集めた一覧の応答の 1 件（nodeVideo）の JSON の最大：題 200 字・説明 5000 字・相手の名前 64 字が
	// 1 字 6 バイト（"<" は < になる）、ほかに ID・日時・ノード ID・項目名（試験で確かめる）。
	aggItemMaxJSON = 32 << 10
	// aggItemBytes は並べるための 1 件（aggItem：nodeVideo と時刻。文字列の中身は一覧と分け合う）の大きさ（unsafe.Sizeof は 128）。
	aggItemBytes = 160
	// aggAppItemMaxJSON は集めたアプリの一覧の 1 件（nodeApp）の JSON の最大：nodeVideo の分に entry（512 バイト）と
	// url（オリジン 300 バイトまで ＋ entry）・数の項目を足したもの（試験で確かめる。約 33 KB）。
	aggAppItemMaxJSON = 40 << 10
	// aggAppItemBytes は並べるための 1 件（aggAppItem）の大きさ（unsafe.Sizeof は 216。URL の中身は選んだ 200 件だけ別に数える）。
	aggAppItemBytes = 256
	// appURLMaxBytes は 1 件の url の中身の最大（オリジン 300 ＋ "/" ＋ entry 512）。
	appURLMaxBytes = 300 + 1 + protocol.MaxAppPathBytes
	// aggMusicItemMaxJSON は集めた曲の一覧の 1 件（nodeMusic）の JSON の最大：nodeVideo の分にアーティスト 200 字（1 字 6 バイト）と
	// 長さを足したもの（試験で確かめる。約 34 KB）。
	aggMusicItemMaxJSON = 40 << 10
	// aggMusicItemBytes は並べるための 1 件（aggMusicItem）の大きさ（unsafe.Sizeof は 152）。
	aggMusicItemBytes = 192
	// aggregateRequestBytes は集めた一覧の依頼 1 本が一時的に使う最大（上の (2)。動画とアプリの大きいほう：アプリは
	// 200 件 × 40 KiB ＋ (32 × 100 ＋ 2 × 200) × 256 B ＋ 200 × 813 B ≈ 9.0 MiB）。
	aggregateRequestBytes = max(
		aggregateMaxVideos*aggItemMaxJSON+(aggregateMaxPeers*protocol.MaxListItems+2*aggregateMaxVideos)*aggItemBytes,
		aggregateMaxVideos*(aggAppItemMaxJSON+appURLMaxBytes)+(aggregateMaxPeers*protocol.MaxAppListItems+2*aggregateMaxVideos)*aggAppItemBytes,
		aggregateMaxVideos*aggMusicItemMaxJSON+(aggregateMaxPeers*protocol.MaxMusicListItems+2*aggregateMaxVideos)*aggMusicItemBytes)

	// 覚えていないトークンで /api/auth/me を呼ぶ回数の上限。接続元（nginx の X-Real-IP）ごとに
	// adminLookupIPRate 回/秒・続けて adminLookupIPBurst 回まで、core 全体で adminLookupRate 回/秒・続けて
	// adminLookupBurst 回まで。nginx は core の依頼を全部 1 つの IP として数えるので、全体で絞らないと、ごみの
	// トークンを替えながら送るだけで core の枠（req_ip）を使い切らせ、相手への export を止められる。
	// 全体の枠は 1 つの接続元の分よりずっと大きく（nginx の接続元ごとの 5 回/秒より大きく）して、1 つの
	// 接続元がごみのトークンを送り続けても、ほかの接続元の管理者は確かめられるようにする。
	adminLookupIPRate  = 2.0
	adminLookupIPBurst = 10.0
	adminLookupRate    = 20.0
	adminLookupBurst   = 60.0
	// adminLookupIPMax は接続元ごとの枠を覚える数（超えたら、満タンに戻ったもの、なければ一番古いものから捨てる）。
	adminLookupIPMax = 4096
	// deniedCacheTTL・deniedCacheMax は、断ったトークン（401・403）を覚える長さと数。
	deniedCacheTTL = 30 * time.Second
	deniedCacheMax = 4096
	// knownAdminTTL は、管理者と確かめたトークンを「上の回数の上限に掛けない」で確かめ直す長さ
	// （攻撃で上限が埋まっていても、使っている管理者は締め出されない。確かめ直すこと自体はする）。
	knownAdminTTL = 12 * time.Hour
)

// errBusy は core が混んでいる（丸ごと読む枠が空かない）。利用者には 503 busy。
var errBusy = errors.New("core: busy")

// gate は同時の数の上限。
type gate chan struct{}

func newGate(n int) gate { return make(gate, n) }

// acquire は空きを wait まで待つ。取れたら返す関数で返す。
func (g gate) acquire(ctx context.Context, wait time.Duration) (func(), bool) {
	release := func() { <-g }
	select {
	case g <- struct{}{}:
		return release, true
	default:
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case g <- struct{}{}:
		return release, true
	case <-t.C:
	case <-ctx.Done():
	}
	return nil, false
}

// tokenBucket は回数の上限（rate 回/秒、burst 回まで続けて）。
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newTokenBucket(rate, burst float64, now func() time.Time) *tokenBucket {
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, now: now}
}

func (b *tokenBucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if !b.last.IsZero() {
		if d := now.Sub(b.last).Seconds(); d > 0 {
			b.tokens = min(b.burst, b.tokens+d*b.rate)
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// byteGate はバイト数で数える同時の上限（重み付きのセマフォ。待つ順は来た順）。
type byteGate struct {
	mu      sync.Mutex
	size    int64
	used    int64
	waiters []*byteWaiter
}

type byteWaiter struct {
	n     int64
	ready chan struct{}
}

func newByteGate(size int64) *byteGate { return &byteGate{size: size} }

// acquire は n バイト（1〜size に丸める）の空きを wait まで待つ。取れたら返す関数で返す。
func (g *byteGate) acquire(ctx context.Context, n int64, wait time.Duration) (func(), bool) {
	n = min(max(n, 1), g.size)
	var once sync.Once
	release := func() { once.Do(func() { g.release(n) }) }
	g.mu.Lock()
	if len(g.waiters) == 0 && g.used+n <= g.size {
		g.used += n
		g.mu.Unlock()
		return release, true
	}
	if wait <= 0 {
		g.mu.Unlock()
		return nil, false
	}
	w := &byteWaiter{n: n, ready: make(chan struct{})}
	g.waiters = append(g.waiters, w)
	g.mu.Unlock()

	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-w.ready:
		return release, true
	case <-t.C:
	case <-ctx.Done():
	}
	g.mu.Lock()
	select {
	case <-w.ready:
		// 諦めたのと同時に渡された：返す
		g.mu.Unlock()
		g.release(n)
		return nil, false
	default:
	}
	for i, x := range g.waiters {
		if x == w {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			break
		}
	}
	// 先頭が抜けたら、後ろが入れるかもしれない
	g.grantLocked()
	g.mu.Unlock()
	return nil, false
}

func (g *byteGate) release(n int64) {
	g.mu.Lock()
	g.used -= n
	g.grantLocked()
	g.mu.Unlock()
}

// grantLocked は待っているものに、来た順で入れるだけ渡す。
func (g *byteGate) grantLocked() {
	for len(g.waiters) > 0 {
		w := g.waiters[0]
		if g.used+w.n > g.size {
			return
		}
		g.used += w.n
		g.waiters = g.waiters[1:]
		close(w.ready)
	}
}

// bufSize は丸ごと読む応答に取る枠の大きさ（Content-Length が分かればその分、分からなければ上限の分）。
func bufSize(contentLength, max int64) int64 {
	if contentLength >= 0 && contentLength <= max {
		return contentLength
	}
	return max
}

// ipLimiter は接続元ごとの回数の上限（覚える数に上限がある）。
type ipLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	max     int
	buckets map[string]*ipBucket
	now     func() time.Time
}

type ipBucket struct {
	tokens float64
	last   time.Time
}

func newIPLimiter(rate, burst float64, max int, now func() time.Time) *ipLimiter {
	return &ipLimiter{rate: rate, burst: burst, max: max, buckets: map[string]*ipBucket{}, now: now}
}

func (l *ipLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= l.max {
			l.evictLocked(now)
		}
		b = &ipBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else if d := now.Sub(b.last).Seconds(); d > 0 {
		b.tokens = min(l.burst, b.tokens+d*l.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// evictLocked は満タンに戻った枠（捨てても同じ）を捨てる。無ければ一番長く使われていない枠を捨てる。
func (l *ipLimiter) evictLocked(now time.Time) {
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	var oldest string
	var oldestAt time.Time
	for k, b := range l.buckets {
		if now.Sub(b.last) >= full {
			delete(l.buckets, k)
			continue
		}
		if oldest == "" || b.last.Before(oldestAt) {
			oldest, oldestAt = k, b.last
		}
	}
	if len(l.buckets) >= l.max && oldest != "" {
		delete(l.buckets, oldest)
	}
}

func (l *ipLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// clientKey は回数を数える接続元。core の :8080 に届くのは aurora-site の nginx（X-Real-IP を $remote_addr で
// 上書きして付ける。利用者の送った X-Real-IP は残らない）と、aurora-internal の edge だけ。X-Real-IP が 1 つで
// IP として読めればそれ、ほかは TCP の接続元。IPv6 は /64 ごとにまとめる（1 つの回線が持つアドレスを替えても増えない）。
func clientKey(r *http.Request) string {
	if vals := r.Header.Values("X-Real-IP"); len(vals) == 1 {
		if a, err := netip.ParseAddr(strings.TrimSpace(vals[0])); err == nil {
			return "ip:" + addrKey(a)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return "conn:" + addrKey(a)
	}
	return "conn:?"
}

func addrKey(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}
