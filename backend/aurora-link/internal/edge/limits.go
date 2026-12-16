package edge

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 同時の数・回数・帯域の上限（Docs/AuroraLink.md §4.4・§4.7）。
const (
	// 相手へ送る依頼（取り次ぎ）。相手の受け付ける上限（1 秒 50 回・最大 200 回・同時 16 本）より必ず小さくし、
	// この鯖の利用者がどれだけ依頼しても、正しいこの鯖が相手に「回数の上限を超えた」と数えられないようにする。
	// 超えた分は相手に送らず、すぐ 503 busy を返す。
	outRate         = 40
	outBurst        = 150
	outInflight     = 12              // 相手ごとの同時の取り次ぎ（心拍の分を残す）
	outInflightWait = 2 * time.Second // 空きを待つ長さ
	maxRetryAfter   = 30 * time.Second
	// 相手に届かなかった（トンネルがつながらない）あと、ハンドシェイクが新しくなるまで同じ相手への取り次ぎを
	// すぐ断る長さ（届かない相手への依頼で枠を埋めさせない）
	downHold = 10 * time.Second

	// 本文を溜める取り次ぎ（JSON・再生リスト）。向きごとに別の枠（受けた依頼と送る依頼で取り合わない）で、
	// 1 つの相手が使えるのはその一部まで。
	maxBufferedRelays  = 16
	maxBufferedPerPeer = 6
	bufWait            = 5 * time.Second

	// 内部 API の同時の数。取り次ぎ（利用者の依頼から来る）と管理（設定・状態）で別の枠にし、
	// 孤立化・孤立の解除はどの枠にも入れない（攻撃を受けているときこそ使えるように）。
	maxInternalInflight = 256 // 取り次ぎ全体
	maxFetchPerPeer     = 32  // 1 つの相手への取り次ぎ
	maxControlInflight  = 64

	// 相手から受けた依頼のうち、動画（TS・サムネイル）は相手ごとに同時 8 本まで（超えたら 503 busy、点数なし）。
	// 送る側は相手ごとに同時 6 本までにして、正しい鯖どうしではこの上限に当たらないようにする。
	peerMediaConcurrency = 8
	outMediaInflight     = 6

	// ゲーム・静的サイトのファイル（Docs/AuroraLink.md 4.13.4・4.13.5）。受ける側は相手ごとに同時 peerAppConcurrency 本
	// （超えたら 503 busy、点数なし）、送る側は outAppsInflight 本までにして、正しい鯖どうしでは当たらない。
	// ページを開くと数十〜数百のファイルを一度に読むので、送る側は枠・回数の空きを appWait まで待つ（すぐには断らない）。
	peerAppConcurrency = 10
	outAppsInflight    = 8
	appWait            = 10 * time.Second
	// アプリのファイルは送る回数（outRL）を appRateReserve 回分残して使う（ファイルの嵐でも、動画・一覧・詳細・
	// サムネイルは残した分で送れる。動画などは待たずに 1 回だけ Allow するので、ファイルが空くたびに取り切ると 503 になる）
	appRateReserve = 50
	// ファイルの書き込みの時間の上限（相手向けのサーバーの WriteTimeout 120 秒を、ファイルだけ依頼ごとに延ばす）
	appFileWriteTimeout = 300 * time.Second
	// 内部 API でファイルを取り次ぐときの書き込みの時間の上限（相手への問い合わせ 300 秒より長く）
	appFetchWriteTimeout = 310 * time.Second

	// トンネルの中の接続の作り方の回数（相手のアドレスごと）。正しい相手は接続を使い回すので、ここまでは来ない
	connRate  = 10
	connBurst = 40

	// 心拍・孤立の知らせは、正しい相手なら AURORA_HEARTBEAT（5 秒以上）ごとに 1 回と、ときどきの最後の心拍・孤立だけ
	signalRate  = 0.5
	signalBurst = 10
)

// slotPool は全体と相手ごとの同時の数の枠。
type slotPool struct {
	global  chan struct{}
	perKey  int
	mu      sync.Mutex
	perSems map[string]chan struct{}
}

func newSlotPool(global, perKey int) *slotPool {
	return &slotPool{global: make(chan struct{}, global), perKey: perKey, perSems: map[string]chan struct{}{}}
}

func (p *slotPool) sem(key string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := p.perSems[key]
	if ch == nil {
		ch = make(chan struct{}, p.perKey)
		p.perSems[key] = ch
	}
	return ch
}

// acquire は key の枠と全体の枠を取る（wait まで待つ。0 なら待たない）。
func (p *slotPool) acquire(ctx context.Context, key string, wait time.Duration) (release func(), ok bool) {
	ks := p.sem(key)
	var timeout <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	take := func(ch chan struct{}) bool {
		select {
		case ch <- struct{}{}:
			return true
		default:
		}
		if timeout == nil {
			return false
		}
		select {
		case ch <- struct{}{}:
			return true
		case <-ctx.Done():
			return false
		case <-timeout:
			return false
		}
	}
	if !take(ks) {
		return nil, false
	}
	if !take(p.global) {
		<-ks
		return nil, false
	}
	return func() { <-p.global; <-ks }, true
}

func (p *slotPool) forget(key string) {
	p.mu.Lock()
	delete(p.perSems, key)
	p.mu.Unlock()
}

// bytePacer は 1 つの相手に送るバイト数の上限（トークンバケット、1 秒 rate バイト、最大 burst）。
type bytePacer struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newBytePacer(rate int64) *bytePacer {
	burst := float64(min(rate, 1<<20))
	return &bytePacer{rate: float64(rate), burst: burst, tokens: burst, last: time.Now()}
}

// wait は n バイト分のトークンが溜まるまで待つ（ctx が終われば false）。
func (b *bytePacer) wait(ctx context.Context, n int) bool {
	b.mu.Lock()
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	b.tokens -= float64(n)
	debt := -b.tokens
	b.mu.Unlock()
	if debt <= 0 {
		return true
	}
	t := time.NewTimer(time.Duration(debt / b.rate * float64(time.Second)))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// internalClient は AURORA_INTERNAL_CLIENTS の 1 項目（IP・CIDR・ホスト名）。
type internalClient struct {
	prefix netip.Prefix
	host   string
}

func parseInternalClient(s string) (internalClient, error) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil {
		if a.Zone() != "" {
			return internalClient{}, errors.New("zones are not allowed")
		}
		a = a.Unmap()
		return internalClient{prefix: netip.PrefixFrom(a, a.BitLen())}, nil
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return internalClient{prefix: p.Masked()}, nil
	}
	if s == "" || len(s) > 253 || strings.ContainsAny(s, "/:@ ") {
		return internalClient{}, errors.New("bad entry " + strconv.Quote(s))
	}
	return internalClient{host: s}, nil
}

// clientGuard は内部 API の接続元を確かめる（ホスト名は解決したアドレス。30 秒覚え、知らないアドレスが来たら
// 5 秒に 1 回まで引き直す。aurora-core が作り直されてアドレスが替わっても追いつく）。
type clientGuard struct {
	entries  []internalClient
	resolve  func(ctx context.Context, host string) ([]netip.Addr, error)
	mu       sync.Mutex
	resolved map[netip.Addr]bool
	at       time.Time
	tried    time.Time
	warned   time.Time
}

const (
	clientCacheTTL  = 30 * time.Second
	clientRetryGap  = 5 * time.Second
	clientResolveTO = 2 * time.Second
)

func newClientGuard(list []string) *clientGuard {
	g := &clientGuard{resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}}
	for _, s := range list {
		if c, err := parseInternalClient(s); err == nil {
			g.entries = append(g.entries, c)
		}
	}
	return g
}

// allowed は remote（"ip:port"）が内部 API を使ってよい接続元か。
func (g *clientGuard) allowed(ctx context.Context, remote string) bool {
	if g == nil || len(g.entries) == 0 {
		return true
	}
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	hasHost := false
	for _, e := range g.entries {
		if e.host != "" {
			hasHost = true
			continue
		}
		if e.prefix.Contains(ip) {
			return true
		}
	}
	if !hasHost {
		return false
	}
	now := time.Now()
	g.mu.Lock()
	fresh := now.Sub(g.at) < clientCacheTTL
	ok := g.resolved[ip]
	retry := !ok && now.Sub(g.tried) >= clientRetryGap
	if ok && fresh {
		g.mu.Unlock()
		return true
	}
	if fresh && !retry {
		g.mu.Unlock()
		return false
	}
	g.tried = now
	g.mu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, clientResolveTO)
	defer cancel()
	set := map[netip.Addr]bool{}
	for _, e := range g.entries {
		if e.host == "" {
			continue
		}
		addrs, err := g.resolve(rctx, e.host)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			set[a.Unmap()] = true
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(set) > 0 {
		g.resolved = set
		g.at = now
	}
	return g.resolved[ip]
}

// warnOnce は断った接続元のログを 10 秒に 1 回までにする。
func (g *clientGuard) warnOnce() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Since(g.warned) < 10*time.Second {
		return false
	}
	g.warned = time.Now()
	return true
}

// parseRetryAfter は Retry-After（秒）を読む（1〜maxRetryAfter に収める。読めなければ 0）。
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0
	}
	return min(time.Duration(n)*time.Second, maxRetryAfter)
}

// waitAllow は allow が true になるまで wait まで待つ（ctx が終われば false）。
// 待つあいだはほかの枠を持たないこと（Docs/AuroraLink.md 4.13.5）。
func waitAllow(ctx context.Context, allow func() bool, wait time.Duration) bool {
	if allow() {
		return true
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return false
		case <-tick.C:
			if allow() {
				return true
			}
		}
	}
}
