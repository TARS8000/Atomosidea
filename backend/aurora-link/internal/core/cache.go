package core

import (
	"context"
	"errors"
	"sync"
	"time"

	"aurora-link/internal/siteclient"
)

const (
	adminCacheMax  = 256
	adminCacheTTL  = 30 * time.Second
	publicCacheMax = 1024
	// publicOKTTL・publicNGTTL は「ほかの鯖に見せてよいか」を覚える長さ（4.17.2）。投稿者が印（aurora_share）を外したら、
	// HLS・サムネイル・ジャケット・アプリのファイルもこの長さのうちに 404 になる。短いほど早く消えるが、そのぶん
	// この鯖の詳細の API に問い合わせる回数が増える（相手が再生しているあいだ、1 つの作品につきこの長さに 1 回）。
	publicOKTTL = 5 * time.Second
	publicNGTTL = 5 * time.Second
)

// authCache は管理者と確かめたトークン（の SHA-256）を少しだけ覚える。数に上限がある。
type authCache struct {
	mu  sync.Mutex
	m   map[[32]byte]time.Time // 期限
	max int
	ttl time.Duration
	now func() time.Time
}

func newAuthCache(max int, ttl time.Duration, now func() time.Time) *authCache {
	return &authCache{m: make(map[[32]byte]time.Time), max: max, ttl: ttl, now: now}
}

func (c *authCache) ok(key [32]byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, found := c.m[key]
	if !found {
		return false
	}
	if !c.now().Before(exp) {
		delete(c.m, key)
		return false
	}
	return true
}

func (c *authCache) add(key [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, found := c.m[key]; !found && len(c.m) >= c.max {
		evict(c.m, now, func(exp time.Time) time.Time { return exp })
	}
	c.m[key] = now.Add(c.ttl)
}

func (c *authCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// evict は期限切れを消し、まだ一杯なら期限がいちばん近いものを 1 つ消す。
func evict[K comparable, V any](m map[K]V, now time.Time, expiry func(V) time.Time) {
	for k, v := range m {
		if !now.Before(expiry(v)) {
			delete(m, k)
		}
	}
	var (
		oldestKey K
		oldest    time.Time
		found     bool
	)
	for k, v := range m {
		if e := expiry(v); !found || e.Before(oldest) {
			oldestKey, oldest, found = k, e, true
		}
	}
	if found {
		delete(m, oldestKey)
	}
}

// publicCache は動画・ゲーム・静的サイト・チーム・曲をほかの鯖に見せてよいかを覚える（publicOKTTL・publicNGTTL、数に上限）。
type publicCache struct {
	mu  sync.Mutex
	m   map[string]pubEntry
	max int
	now func() time.Time
}

type pubEntry struct {
	exp    time.Time
	public bool
	video  siteclient.SiteVideo
	app    siteclient.SiteApp   // ゲーム・静的サイト（キーは "g:<id>"・"s:<id>"）
	team   siteclient.SiteTeam  // チーム（キーは "t:<token>"）
	music  siteclient.SiteMusic // 曲（キーは "m:<id>"）
}

func newPublicCache(max int, now func() time.Time) *publicCache {
	return &publicCache{m: make(map[string]pubEntry), max: max, now: now}
}

func (c *publicCache) get(id string) (pubEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.m[id]
	if !found {
		return pubEntry{}, false
	}
	if !c.now().Before(e.exp) {
		delete(c.m, id)
		return pubEntry{}, false
	}
	return e, true
}

func (c *publicCache) put(id string, public bool, v siteclient.SiteVideo) {
	c.putEntry(id, public, pubEntry{video: v})
}

// putApp はゲーム・静的サイトの公開を覚える（キーは appCacheKey）。
func (c *publicCache) putApp(key string, public bool, a siteclient.SiteApp) {
	c.putEntry(key, public, pubEntry{app: a})
}

func (c *publicCache) putEntry(id string, public bool, e pubEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, found := c.m[id]; !found && len(c.m) >= c.max {
		evict(c.m, now, func(e pubEntry) time.Time { return e.exp })
	}
	ttl := publicNGTTL
	if public {
		ttl = publicOKTTL
	}
	e.exp, e.public = now.Add(ttl), public
	c.m[id] = e
}

func (c *publicCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// publicVideo は公開を確かめた動画を返す（覚えていればそれを使う）。公開でなければ siteclient.ErrNotFound。
func (s *Server) publicVideo(ctx context.Context, id string, useCache bool) (siteclient.SiteVideo, error) {
	if useCache {
		if e, found := s.public.get(id); found {
			if !e.public {
				return siteclient.SiteVideo{}, siteclient.ErrNotFound
			}
			return e.video, nil
		}
	}
	// 詳細の JSON（2 MiB まで）を丸ごと読むので、同時の数に上限がある（覚えているものは要らない）
	release, ok := s.expBuf.acquire(ctx, s.bufWait)
	if !ok {
		return siteclient.SiteVideo{}, errBusy
	}
	defer release()
	v, err := s.site.PublicVideo(ctx, id)
	switch {
	case err == nil:
		s.public.put(id, true, v)
		return v, nil
	case errors.Is(err, siteclient.ErrNotFound):
		s.public.put(id, false, siteclient.SiteVideo{})
		return siteclient.SiteVideo{}, err
	}
	return siteclient.SiteVideo{}, err
}
