package main

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/atmosidea/shared/progress"
)

// 進み具合の段階（stage）と画面に出す説明（label）。stage の名前は shared/progress の契約に合わせる。
const (
	stageDownloading = "downloading"
	stageExtracting  = "extracting"
	stagePlacing     = "placing"
	stageFinalizing  = "finalizing"

	labelDownloading = "スキャン済みのファイルを取得中"
	labelExtracting  = "ZIP を展開中"
	labelPlacing     = "ゲームファイルを配置中"
	labelFinalizing  = "公開の準備中"
)

// byteProgress は進んだバイト数を数えて Tracker に伝える。
// io.Writer（ダウンロード・展開の書き込みに重ねる）と io.Reader（minio の PutObjectOptions.Progress）を兼ねる。
// minio の multipart は並行して読むので、複数の goroutine から呼んでよい。
type byteProgress struct {
	ctx   context.Context
	tr    *progress.Tracker
	total int64
	done  atomic.Int64
}

func newByteProgress(ctx context.Context, tr *progress.Tracker, total int64) *byteProgress {
	return &byteProgress{ctx: ctx, tr: tr, total: total}
}

// Add は n バイト進んだことを伝える。
// 再送などで total を超えて数えた後は書かない（Tracker は done == total だと毎回書くため）。
func (b *byteProgress) Add(n int64) {
	if b == nil || n <= 0 {
		return
	}
	d := b.done.Add(n)
	if d-n >= b.total {
		return
	}
	if d > b.total {
		d = b.total
	}
	b.tr.Update(b.ctx, d, b.total)
}

// Done は数えたバイト数（total を超えることがある）。
func (b *byteProgress) Done() int64 { return b.done.Load() }

func (b *byteProgress) Write(p []byte) (int, error) {
	b.Add(int64(len(p)))
	return len(p), nil
}

func (b *byteProgress) Read(p []byte) (int, error) {
	b.Add(int64(len(p)))
	return len(p), nil
}

// dirFileBytes は root 以下の通常ファイルの合計バイト数（配置の % の分母）。
func dirFileBytes(root string) (int64, error) {
	var total int64
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
