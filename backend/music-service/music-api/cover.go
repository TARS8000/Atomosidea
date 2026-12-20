package main

// cover.go：ジャケット画像のスキャン完了キュー（sfsp:completed:music-cover）のワーカー。
// 流れ：完了イベント → cover_sfsp_job_id で行を探す → clean-files から一時ファイルへ
//   → 大きさと形式の確認 → ffmpeg で JPEG（最大 512x512）に作り直す → "<id>/cover/<ランダム>.jpg" に上げる
//   → cover_path を更新して cover_sfsp_job_id を NULL に → 古いジャケットを消す。
// cover_sfsp_job_id が消えた（＝終端状態になった）時点で Ack する。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/atmosidea/shared/event"
	"github.com/atmosidea/shared/queue"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// coverWorker は SFSP からのジャケット画像の完了イベントを BRPOPLPUSH で取り出し、1 件ずつ処理する。
// 画像は小さいので goroutine に分けず、順に処理する。
func coverWorker(ctx context.Context) {
	logger.Info("Music Cover Worker started. Waiting for cover completion events...")
	q := queue.MusicCoverCompletionQueue
	for {
		// タイムアウト 0 で無期限に待ち、取り出したイベントは処理中リストへ移す。
		payload, err := queue.DequeueReliable(ctx, q, 0)
		if err != nil {
			if errors.Is(err, redis.Nil) {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			logger.Errorf("Error fetching event from %s: %v. Retrying in 5 seconds...", q, err)
			time.Sleep(5 * time.Second)
			continue
		}
		if handleCoverEvent(ctx, payload) {
			ackCover(payload)
		}
	}
}

// ackCover は処理を終えたイベントを処理中リストから取り除く。失敗してもログを出すだけにする。
func ackCover(payload string) {
	if err := queue.Ack(context.Background(), queue.MusicCoverCompletionQueue, payload); err != nil {
		logger.Errorf("Failed to ack event on %s: %v", queue.MusicCoverCompletionQueue, err)
	}
}

// clearCoverJob は cover_sfsp_job_id を消して終端状態にする（ジャケットは変えない）。成功したら true。
// WHERE 句でジョブ ID も照合し、後から別のジャケットが登録されていた場合はそちらを消さない。
func clearCoverJob(ctx context.Context, musicID string, jobID uuid.UUID) bool {
	_, err := db.Exec(ctx, "UPDATE public.music SET cover_sfsp_job_id = NULL, updated_at = NOW() WHERE id = $1 AND cover_sfsp_job_id = $2", musicID, jobID)
	if err != nil {
		logger.Errorf("[MusicID: %s] Failed to clear cover scan job: %v", musicID, err)
		return false
	}
	return true
}

// findMusicByCoverJob は cover_sfsp_job_id に一致する曲と、いまのジャケットの cover_path を探す。
// アップロード・更新のハンドラーがジョブ ID を保存する前にスキャンが終わることがあるため、少し待って再試行する。
func findMusicByCoverJob(ctx context.Context, jobID uuid.UUID) (musicID, currentCover string, err error) {
	const attempts = 5
	for i := 1; i <= attempts; i++ {
		err = db.QueryRow(ctx, "SELECT id, COALESCE(cover_path, '') FROM public.music WHERE cover_sfsp_job_id = $1 ORDER BY created_at DESC LIMIT 1", jobID).Scan(&musicID, &currentCover)
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if i < attempts {
			time.Sleep(2 * time.Second)
		}
	}
	return
}

// handleCoverEvent は 1 件のイベントを処理し、Ack してよいか（DB が終端状態になったか）を返す。
// 解析できないイベントや対象外のイベントは再処理しても無意味なので、true を返して破棄する。
func handleCoverEvent(ctx context.Context, payload string) bool {
	// 1. イベントを解析し、ジャケット画像向けか確認する
	var ev event.ScanCompletionEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		logger.Errorf("ERROR: Unmarshalling event payload (dropping): %v", err)
		return true
	}
	if ev.TargetService != targetMusicCover {
		logger.Infof("INFO: Skipping event for TargetService '%s' (Job ID: %s), not a music cover event.", ev.TargetService, ev.JobID)
		return true
	}

	// 2. ジョブ ID から対象の曲を探す
	musicID, currentCover, err := findMusicByCoverJob(ctx, ev.JobID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			logger.Errorf("[Cover JobID: %s] Could not find a matching music record (deleted or superseded). Dropping event.", ev.JobID)
			return true
		}
		// DB 障害。Ack せず処理中リストに残し、次回起動時に回収させる。
		logger.Errorf("[Cover JobID: %s] ERROR: Failed to look up music record: %v", ev.JobID, err)
		return false
	}

	// 3. スキャン結果が clean でなければ取り込まずにジョブを終える
	if ev.FinalStatus != "clean" {
		logger.Infof("[MusicID: %s] Cover scan result is '%s'. Aborting cover processing.", musicID, ev.FinalStatus)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}
	logger.Infof("[MusicID: %s] Cover is clean. Processing cover...", musicID)

	// 4. 作業ディレクトリを作り、clean-files から画像をダウンロードする
	// ユーザーのファイル名はローカルのパスに使わない。完了イベントがクリーンファイルの書き込みより先に届くことがあるので、
	// 3 秒おきに最大 11 回試す（video-worker のサムネイルと同じ）。
	workDir, err := os.MkdirTemp(uploadDir, "cover-"+musicID+"-")
	if err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Failed to create work directory: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}
	defer os.RemoveAll(workDir)
	inputPath := filepath.Join(workDir, "input")
	outputPath := filepath.Join(workDir, "cover.jpg")

	if err := downloadCleanFile(ctx, ev.FileID.String(), inputPath, 11, 3*time.Second, nil); err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Download cover from SFSP failed: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}

	// 5. 大きさと形式を確かめる（JPEG / PNG / GIF / WebP だけ）
	inputFormat, err := checkCoverFile(inputPath)
	if err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Rejected cover: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}

	// 6. ffmpeg で JPEG（最大 512x512）に作り直す
	if err := convertCover(ctx, inputPath, inputFormat, "0:v:0", outputPath); err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Failed to convert cover: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}

	// 7. music バケットへ上げる（名前は毎回ランダム）
	key, coverURL, err := newCoverObject(musicID)
	if err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Failed to generate cover name: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}
	if err := uploadFileToMinIO(ctx, key, outputPath); err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Failed to upload cover to MinIO: %v", musicID, err)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}

	// 8. cover_path を更新し、ジョブ ID を消して終端状態にする（WHERE でジョブ ID も照合する）
	tag, err := db.Exec(ctx,
		"UPDATE public.music SET cover_path = $1, cover_sfsp_job_id = NULL, updated_at = NOW() WHERE id = $2 AND cover_sfsp_job_id = $3",
		coverURL, musicID, ev.JobID)
	if err != nil {
		logger.Errorf("[MusicID: %s] ERROR: Failed to update cover path in DB: %v", musicID, err)
		removeCoverObject(context.Background(), musicID, coverURL)
		return clearCoverJob(ctx, musicID, ev.JobID)
	}
	if tag.RowsAffected() == 0 {
		// 処理中に曲が削除された、または別のジャケットに差し替えられた。上げた画像を片付ける。
		logger.Infof("[MusicID: %s] Music was deleted or the cover was superseded during processing; removing uploaded cover.", musicID)
		removeCoverObject(context.Background(), musicID, coverURL)
		return true
	}

	// 9. 古いジャケット（この曲の "<id>/cover/" の下のものだけ）を消す
	if currentCover != "" && currentCover != coverURL {
		removeCoverObject(ctx, musicID, currentCover)
	}

	logger.Infof("[MusicID: %s] Cover processing complete. Stored at %s", musicID, coverURL)
	return true
}

// checkCoverFile はダウンロードした画像の大きさ（MAX_IMAGE_UPLOAD_BYTES まで）と形式を確かめ、
// ffmpeg に渡す入力形式（-f）を返す。
func checkCoverFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size() > maxImageUploadBytes {
		return "", fmt.Errorf("cover exceeds the size limit (%d bytes)", st.Size())
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	ct, ok := detectImage(head[:n])
	if !ok {
		return "", fmt.Errorf("non-image content type %q", ct)
	}
	return imageInputFormats[ct], nil
}
