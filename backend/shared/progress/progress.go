// Package progress は、時間のかかる後処理（動画・音楽の変換、ゲーム・静的サイトの展開など）の進み具合を
// Redis に置き、詳細 API から画面へ返すための小さな仕組み。
//
// 書く側（変換・展開をする goroutine や worker）は Tracker を使い、段階が変わったら Stage、
// 進んだら Update を呼ぶ。Update は数秒に 1 回だけ Redis に書く（呼ぶ回数は気にしなくてよい）。
// 読む側（詳細 API）は Get で取り出し、応答の "progress" に入れる。
//
// キーは progress:<kind>:<id>（kind は video / game / static-site / music）。値は Progress の JSON。
// キーには TTL を付け、書くたびに延ばす。処理が終わったら Clear で消す（消し忘れても TTL で消える）。
//
// Redis に書けなくても処理は止めない（進み具合は表示のためだけのもの）。
package progress

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
)

// kind の値。
const (
	KindVideo      = "video"
	KindGame       = "game"
	KindStaticSite = "static-site"
	KindMusic      = "music"
)

// TTL は進み具合のキーの寿命。書くたびに延ばす。
const TTL = time.Hour

// DefaultInterval は Update が Redis に書く間隔。
const DefaultInterval = 2 * time.Second

// Progress は 1 件の処理の進み具合。画面に返す JSON の形そのもの。
type Progress struct {
	// Stage は段階の機械向けの名前（例: queued / downloading / converting / uploading / extracting）。
	Stage string `json:"stage"`
	// Label は画面に出す段階の説明（日本語）。
	Label string `json:"label"`
	// Percent はこの段階の進み具合（0〜100）。分からない段階では省く。
	Percent *float64 `json:"percent,omitempty"`
	// EtaSeconds はこの段階が終わるまでの残り秒数の目安。分からないときは省く。
	EtaSeconds *int64 `json:"eta_seconds,omitempty"`
	// Done / Total は数えられるもの（ファイル数・バイト数など）の進み。分からないときは 0。
	Done  int64 `json:"done,omitempty"`
	Total int64 `json:"total,omitempty"`
	// UpdatedAt は最後に書いた時刻（Unix ミリ秒）。
	UpdatedAt int64 `json:"updated_at"`
}

// Key は Redis のキー。
func Key(kind, id string) string { return "progress:" + kind + ":" + id }

// Set は進み具合を書く（TTL を延ばす）。
func Set(ctx context.Context, rdb redis.Cmdable, kind, id string, p Progress) error {
	if rdb == nil {
		return errors.New("progress: redis client is nil")
	}
	if p.UpdatedAt == 0 {
		p.UpdatedAt = time.Now().UnixMilli()
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return rdb.Set(ctx, Key(kind, id), b, TTL).Err()
}

// Get は進み具合を読む。無ければ (nil, nil)。
func Get(ctx context.Context, rdb redis.Cmdable, kind, id string) (*Progress, error) {
	if rdb == nil {
		return nil, errors.New("progress: redis client is nil")
	}
	b, err := rdb.Get(ctx, Key(kind, id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Progress
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Clear は進み具合を消す。
func Clear(ctx context.Context, rdb redis.Cmdable, kind, id string) error {
	if rdb == nil {
		return errors.New("progress: redis client is nil")
	}
	return rdb.Del(ctx, Key(kind, id)).Err()
}

// Tracker は 1 件の処理の進み具合を書く。複数の goroutine から呼んでよい。
// rdb が nil の Tracker は何もしない（試験や Redis の無い環境のため）。
type Tracker struct {
	rdb      redis.Cmdable
	kind, id string
	interval time.Duration
	now      func() time.Time

	mu         sync.Mutex
	stage      string
	label      string
	stageStart time.Time
	lastWrite  time.Time
}

// NewTracker は Tracker を作る。
func NewTracker(rdb redis.Cmdable, kind, id string) *Tracker {
	return &Tracker{rdb: rdb, kind: kind, id: id, interval: DefaultInterval, now: time.Now}
}

// Stage は段階を変え、すぐに書く（% は分からない状態にする）。
func (t *Tracker) Stage(ctx context.Context, stage, label string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	now := t.now()
	t.stage, t.label, t.stageStart, t.lastWrite = stage, label, now, now
	p := Progress{Stage: stage, Label: label, UpdatedAt: now.UnixMilli()}
	t.mu.Unlock()
	t.write(ctx, p)
}

// Update は今の段階の進み（done / total）を伝える。前に書いてから interval 経っていなければ書かない。
// done == total のときは間隔に関係なく書く。残り時間はこの段階に入ってからの速さで見積もる。
func (t *Tracker) Update(ctx context.Context, done, total int64) {
	if t == nil || total <= 0 {
		return
	}
	t.mu.Lock()
	now := t.now()
	if done < total && now.Sub(t.lastWrite) < t.interval {
		t.mu.Unlock()
		return
	}
	t.lastWrite = now
	p := Build(t.stage, t.label, done, total, now.Sub(t.stageStart))
	p.UpdatedAt = now.UnixMilli()
	t.mu.Unlock()
	t.write(ctx, p)
}

// Clear は進み具合を消す。
func (t *Tracker) Clear(ctx context.Context) {
	if t == nil || t.rdb == nil {
		return
	}
	_ = Clear(ctx, t.rdb, t.kind, t.id)
}

func (t *Tracker) write(ctx context.Context, p Progress) {
	if t.rdb == nil {
		return
	}
	// 呼び出し元の ctx が切れていても（キャンセル直後など）書けるよう、短い期限を別に付ける。
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = Set(wctx, t.rdb, t.kind, t.id, p)
}

// Build は done / total と経過時間から Progress を作る（% と残り時間を計算する）。
// 残り時間は、3 秒以上経ち、1% 以上進んでから出す（出だしの見積もりは大きく外れるため）。
func Build(stage, label string, done, total int64, elapsed time.Duration) Progress {
	if total > 0 && done > total {
		done = total
	}
	if done < 0 {
		done = 0
	}
	p := Progress{Stage: stage, Label: label, Done: done, Total: total}
	if total <= 0 {
		return p
	}
	ratio := float64(done) / float64(total)
	pct := math.Round(ratio*1000) / 10
	p.Percent = &pct
	if ratio >= 0.01 && elapsed >= 3*time.Second {
		remaining := int64(math.Ceil(elapsed.Seconds() * (1 - ratio) / ratio))
		p.EtaSeconds = &remaining
	}
	return p
}
