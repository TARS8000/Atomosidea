package apps

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"aurora-link/internal/protocol"
)

// ErrBudget は 1 アプリの予算（ファイルの数・合計の大きさ）を超えた。
var ErrBudget = errors.New("apps: app budget exceeded")

// 予算の既定（Docs/AuroraLink.md 4.13.5）。
const (
	DefaultBudgetTTL     = 24 * time.Hour
	DefaultBudgetMaxApps = 512
)

// BudgetOptions は Budget の設定（0 なら既定）。
type BudgetOptions struct {
	MaxFiles int           // 1 アプリのファイルの数（既定 protocol.MaxAppFiles）
	MaxBytes int64         // 1 アプリの合計の大きさ（既定 protocol.MaxAppBytes）
	MaxApps  int           // 覚えるアプリの数（既定 DefaultBudgetMaxApps。超えたら使っていないものから忘れる）
	TTL      time.Duration // 最後に使ってから忘れるまで・超えたあと新しいファイルを断る長さ（既定 DefaultBudgetTTL）
	Now      func() time.Time
}

// Budget は取り込む側の、アプリ（相手・種類・ID）ごとの予算（メモリだけ。再起動で消える）。
//
// 200 を返し始めたファイルのパス（SHA-256 の先頭 8 バイト）と大きさを覚える。同じパスは 2 回数えない
// （同じファイルを何度読んでも減らない。前より大きくなった分だけ足す）。200 以外の応答は呼び出し側が数えない。
// 新しいパスで MaxFiles を超える、または合計が MaxBytes を超える（大きさが分かれば流す前に、分からなければ
// 流しながら）と ErrBudget で、そのアプリの新しいファイルは TTL のあいだ断る（覚えたファイルは今までどおり）。
// 1 アプリは MaxFiles × 16 バイトほど（2000 件で約 32 KiB に map の分）、全体で MaxApps 個まで。
type Budget struct {
	mu       sync.Mutex
	maxFiles int
	maxBytes int64
	maxApps  int
	ttl      time.Duration
	now      func() time.Time
	apps     map[string]*list.Element // 値は *usage
	lru      *list.List               // 前ほど最近使った
}

type usage struct {
	key     string
	files   map[uint64]int64
	bytes   int64
	last    time.Time
	blocked time.Time // この時刻まで新しいファイルを断る
}

// NewBudget は予算を作る。
func NewBudget(o BudgetOptions) *Budget {
	b := &Budget{maxFiles: o.MaxFiles, maxBytes: o.MaxBytes, maxApps: o.MaxApps, ttl: o.TTL, now: o.Now,
		apps: map[string]*list.Element{}, lru: list.New()}
	if b.maxFiles <= 0 {
		b.maxFiles = protocol.MaxAppFiles
	}
	if b.maxBytes <= 0 {
		b.maxBytes = protocol.MaxAppBytes
	}
	if b.maxApps <= 0 {
		b.maxApps = DefaultBudgetMaxApps
	}
	if b.ttl <= 0 {
		b.ttl = DefaultBudgetTTL
	}
	if b.now == nil {
		b.now = time.Now
	}
	return b
}

// Key はアプリの予算のキー（相手のノード ID・種類・ID）。
func Key(node, app, id string) string { return node + "/" + app + "/" + id }

func pathHash(p string) uint64 {
	h := sha256.Sum256([]byte(p))
	return binary.BigEndian.Uint64(h[:8])
}

// Ticket は 1 つのファイルの流しの分（Add で流したバイト数を足す）。
type Ticket struct {
	b        *Budget
	key      string
	h        uint64
	streamed int64
}

// entryLocked は key の分を返す（無ければ・古ければ作り直す）。
func (b *Budget) entryLocked(key string, now time.Time) *usage {
	if el, ok := b.apps[key]; ok {
		u := el.Value.(*usage)
		if now.Sub(u.last) < b.ttl {
			b.lru.MoveToFront(el)
			return u
		}
		b.lru.Remove(el)
		delete(b.apps, key)
	}
	for b.lru.Len() >= b.maxApps {
		back := b.lru.Back()
		b.lru.Remove(back)
		delete(b.apps, back.Value.(*usage).key)
	}
	u := &usage{key: key, files: map[uint64]int64{}, last: now}
	b.apps[key] = b.lru.PushFront(u)
	return u
}

// exceedLocked は予算を超えた印を付ける。
func (b *Budget) exceedLocked(u *usage, now time.Time) error {
	u.blocked = now.Add(b.ttl)
	return ErrBudget
}

// Begin は 200 を返し始めたファイル path（アプリ key）を数える。size は Content-Length（分からなければ負）。
// 予算を超えれば ErrBudget（何も渡さないこと）。
func (b *Budget) Begin(key, path string, size int64) (*Ticket, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	u := b.entryLocked(key, now)
	u.last = now
	h := pathHash(path)
	old, known := u.files[h]
	if !known {
		if now.Before(u.blocked) || len(u.files) >= b.maxFiles {
			return nil, b.exceedLocked(u, now)
		}
		add := max(size, 0)
		if u.bytes+add > b.maxBytes {
			return nil, b.exceedLocked(u, now)
		}
		u.files[h] = add
		u.bytes += add
	} else if size > old {
		if u.bytes+size-old > b.maxBytes {
			return nil, b.exceedLocked(u, now)
		}
		u.bytes += size - old
		u.files[h] = size
	}
	return &Ticket{b: b, key: key, h: h}, nil
}

// Refuses は、key のアプリが予算を超えたあと（TTL のあいだ）で path がまだ覚えていないファイルか（相手に取りに行かない。
// 覚えたファイル・予算の中のアプリは false）。何も作らない・数えない。
func (b *Budget) Refuses(key, path string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	el, ok := b.apps[key]
	if !ok {
		return false
	}
	u := el.Value.(*usage)
	now := b.now()
	if now.Sub(u.last) >= b.ttl || !now.Before(u.blocked) {
		return false
	}
	_, known := u.files[pathHash(path)]
	return !known
}

// Add は流した n バイトを足す。覚えた大きさを超えた分だけ合計に足し、予算を超えれば ErrBudget（流しを切ること）。
func (t *Ticket) Add(n int64) error {
	if t == nil || n <= 0 {
		return nil
	}
	b := t.b
	b.mu.Lock()
	defer b.mu.Unlock()
	t.streamed += n
	el, ok := b.apps[t.key]
	if !ok {
		return nil // 忘れた（ほかのアプリに押し出された）
	}
	u := el.Value.(*usage)
	old, ok := u.files[t.h]
	if !ok || t.streamed <= old {
		return nil
	}
	delta := t.streamed - old
	if u.bytes+delta > b.maxBytes {
		return b.exceedLocked(u, b.now())
	}
	u.bytes += delta
	u.files[t.h] = t.streamed
	return nil
}

// Usage は key の今のファイルの数と合計（試験と状態の表示用）。
func (b *Budget) Usage(key string) (files int, bytes int64, blocked bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	el, ok := b.apps[key]
	if !ok {
		return 0, 0, false
	}
	u := el.Value.(*usage)
	if b.now().Sub(u.last) >= b.ttl {
		return 0, 0, false
	}
	return len(u.files), u.bytes, b.now().Before(u.blocked)
}

// Len は覚えているアプリの数。
func (b *Budget) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lru.Len()
}

// ForgetPrefix は key が prefix で始まるアプリを忘れる（削除した相手の分。prefix は Key(node, "", "") の node + "/"）。
func (b *Budget) ForgetPrefix(prefix string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, el := range b.apps {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			b.lru.Remove(el)
			delete(b.apps, k)
		}
	}
}
