package main

// progress.go：音楽の後処理の進み具合（backend/shared/progress、キーは progress:music:<id>）。
//   - 書く側：processMusicAsync が Tracker で段階と %（ダウンロード・アップロードはバイト数、変換は ffmpeg の
//     変換済みの時間 ÷ 曲の長さ）を書く。
//   - 読む側：詳細 API が、処理中の曲だけ投稿者と管理者に返す（detailProgress）。
// 進み具合は表示のためだけのものなので、Redis に読み書きできなくても処理と API は止めない。

import (
	"bufio"
	"context"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/atmosidea/shared/progress"
	"github.com/atmosidea/shared/queue"
)

// 進み具合の段階（画面は label を出し、stage はログと試験で使う）。
const (
	stageScanning    = "scanning"
	stageQueued      = "queued"
	stageDownloading = "downloading"
	stageConverting  = "converting"
	stageCover       = "cover"
	stageUploading   = "uploading"

	labelScanning    = "セキュリティスキャン中"
	labelQueued      = "変換の順番待ち"
	labelDownloading = "音声ファイルを取り出し中"
	labelConverting  = "音声を変換中"
	labelCover       = "ジャケット画像を取り出し中"
	labelUploading   = "配信用のファイルを保存中"
)

// newMusicTracker は曲 1 つの進み具合を書く Tracker を作る。Redis が無ければ何もしない Tracker になる。
func newMusicTracker(musicID string) *progress.Tracker {
	// queue.RedisClient は *redis.Client なので、nil のまま渡すと nil でないインターフェースになる。先に確かめる
	if queue.RedisClient == nil {
		return progress.NewTracker(nil, progress.KindMusic, musicID)
	}
	return progress.NewTracker(queue.RedisClient, progress.KindMusic, musicID)
}

// bytesProgressFunc はバイト数の進み（done / total）を tr に書く関数を返す。
func bytesProgressFunc(ctx context.Context, tr *progress.Tracker) func(done, total int64) {
	return func(done, total int64) { tr.Update(ctx, done, total) }
}

// ------------------------------------------------------------------
// ffmpeg の進み（-progress pipe:1）
// ------------------------------------------------------------------

// durationMs は ffprobe で調べた長さ（秒）をミリ秒にする。分からなければ 0。
func durationMs(sec float64) int64 {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	return int64(math.Round(sec * 1000))
}

// ffmpegOutTimeUs は ffmpeg の -progress が出す 1 行から、変換済みの時間（マイクロ秒）を取り出す。
// out_time_us と out_time_ms（名前と違い、中身はどちらもマイクロ秒）を読む。N/A・負の値・ほかの行は読まない。
func ffmpegOutTimeUs(line string) (int64, bool) {
	key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
	if !ok || (key != "out_time_us" && key != "out_time_ms") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// scanFFmpegProgress は -progress pipe:1 の出力を終わりまで読み、変換済みの時間が分かるたびに onOutTime を呼ぶ。
func scanFFmpegProgress(r io.Reader, onOutTime func(us int64)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64*1024)
	for sc.Scan() {
		if us, ok := ffmpegOutTimeUs(sc.Text()); ok {
			onOutTime(us)
		}
	}
	// 読み切れなかった（長すぎる行など）ときも、ffmpeg が書けずに止まらないよう残りを捨てる。
	_, _ = io.Copy(io.Discard, r)
}

// ffmpegProgressFunc は「変換済みの時間 ÷ 長さ」をミリ秒で tr に書く関数を返す。
// 長さが分からない（durMs <= 0）ときは nil（-progress を付けず、% なしの段階表示になる）。
func ffmpegProgressFunc(ctx context.Context, tr *progress.Tracker, durMs int64) func(us int64) {
	if durMs <= 0 {
		return nil
	}
	return func(us int64) { tr.Update(ctx, us/1000, durMs) }
}

// progressReader は読んだバイト数を数え、読むたびに onRead(読んだ合計) を呼ぶ。
type progressReader struct {
	r      io.Reader
	n      int64
	onRead func(n int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.n += int64(n)
		if p.onRead != nil {
			p.onRead(p.n)
		}
	}
	return n, err
}

// ------------------------------------------------------------------
// 詳細 API
// ------------------------------------------------------------------

// detailProgress は曲の進み具合を返す。出さないときは nil。
// 後処理の途中（status が scanning / processing）のときだけ返す（終わった後に消し忘れたキーは見せない）。
// Redis のエラーでは詳細 API を失敗させず、Redis に無いものとして扱う（待つのは 1 秒まで）。
func detailProgress(ctx context.Context, id, status string) *progress.Progress {
	if status != StatusScanning && status != StatusProcessing {
		return nil
	}
	var stored *progress.Progress
	if queue.RedisClient != nil {
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		p, err := progress.Get(rctx, queue.RedisClient, progress.KindMusic, id)
		if err != nil {
			logger.Warnf("Failed to read progress for music %s: %v", id, err)
		} else {
			stored = p
		}
	}
	return progressForStatus(status, stored, time.Now())
}

// progressForStatus は status と Redis にあった進み具合（無ければ nil）から、応答に出す進み具合を決める。
// スキャン中は SFSP が何も書かないので、Redis に無ければ status から「セキュリティスキャン中」を組み立てる。
func progressForStatus(status string, stored *progress.Progress, now time.Time) *progress.Progress {
	switch status {
	case StatusScanning:
		if stored != nil {
			return stored
		}
		return &progress.Progress{Stage: stageScanning, Label: labelScanning, UpdatedAt: now.UnixMilli()}
	case StatusProcessing:
		return stored
	}
	return nil
}
