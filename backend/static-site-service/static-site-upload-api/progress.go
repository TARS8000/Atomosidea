package main

import (
	"context"
	"time"

	"github.com/atmosidea/shared/progress"
	"github.com/atmosidea/shared/queue"
)

// 詳細 API の応答に足す進み具合（progress）を作る。
// 書くのは static-site-worker（progress:static-site:<id>）。スキャン待ち・スキャン中は SFSP が何も書かないので、
// status から「scanning」を組み立てる。

const (
	stageScanning = "scanning"
	labelScanning = "セキュリティスキャン中"
)

// detailProgress は id の進み具合を返す。出さないときは nil。
// 後処理の途中（status が scanning / processing）のときだけ返す（終わった後に消し忘れたキーは見せない）。
// Redis のエラーでは詳細 API を失敗させず、Redis に無いものとして扱う。
func detailProgress(ctx context.Context, kind, id, status string) *progress.Progress {
	if status != "scanning" && status != "processing" {
		return nil
	}
	var stored *progress.Progress
	// queue.RedisClient は *redis.Client なので、nil のまま渡すと nil でないインターフェースになる。先に確かめる
	if queue.RedisClient != nil {
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		p, err := progress.Get(rctx, queue.RedisClient, kind, id)
		if err != nil {
			logger.Warnf("Failed to read progress for %s %s: %v", kind, id, err)
		} else {
			stored = p
		}
	}
	return progressForStatus(status, stored, time.Now())
}

// progressForStatus は status と Redis にあった進み具合（無ければ nil）から、応答に出す進み具合を決める。
func progressForStatus(status string, stored *progress.Progress, now time.Time) *progress.Progress {
	switch status {
	case "scanning":
		if stored != nil {
			return stored
		}
		return &progress.Progress{Stage: stageScanning, Label: labelScanning, UpdatedAt: now.UnixMilli()}
	case "processing":
		return stored
	}
	return nil
}
