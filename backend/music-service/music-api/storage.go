package main

// storage.go：外部のファイル置き場とのやり取り。
//   - sfsp-api へのファイルの送信（io.Pipe で流す）と、既存クリーンファイルのときの完了イベントの積み直し
//   - clean-files（スキャン済みのファイル）からのダウンロード
//   - music バケットへのアップロード（再試行つき）と、"<id>/" の下の削除

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/atmosidea/shared/event"
	"github.com/atmosidea/shared/queue"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
)

// SFSP の target_service（Docs/Music.md 5 章）。
const (
	targetMusic      = "music"
	targetMusicCover = "music-cover"
)

// SfspUploadResponse は sfsp-api の POST /api/v1/files の応答本文。
type SfspUploadResponse struct {
	FileID string `json:"file_id"`
	JobID  string `json:"job_id"`
	Status string `json:"status"`
	SHA256 string `json:"sha256"`
}

// setSFSPAuth は sfsp-api の /api/v1/* に必要な API キーを付ける。
func setSFSPAuth(req *http.Request) {
	if sfspApiKey != "" {
		req.Header.Set("X-SFSP-API-Key", sfspApiKey)
	}
}

// postFileToSFSP は r の内容をメモリや一時ファイルに溜めず、io.Pipe で multipart として sfsp-api に流し込む。
// 戻り値は (応答, HTTP ステータス, 応答本文, エラー)。接続できなかったときはステータスが 0。
func postFileToSFSP(ctx context.Context, r io.Reader, filename, targetService string) (*SfspUploadResponse, int, string, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	// 書き込み側の goroutine。HTTP クライアントが pr を読むのに合わせて本文を生成し、
	// 終了時（エラー時を含む）に pw を閉じて読み取り側へ EOF またはエラーを伝える。
	go func() {
		err := func() error {
			if err := mw.WriteField("target_service", targetService); err != nil {
				return err
			}
			part, err := mw.CreateFormFile("file", filename)
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, r); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()

	req, err := http.NewRequestWithContext(ctx, "POST", sfspApiUrl+"/api/v1/files", pr)
	if err != nil {
		// 読み取り側を閉じて、書き込み goroutine が pw への書き込みで止まったまま残らないようにする。
		pr.CloseWithError(err)
		return nil, 0, "", fmt.Errorf("failed to create SFSP request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	setSFSPAuth(req)

	// 大きな音声（〜500 MiB）の転送を見込み、タイムアウトは長め（30 分）に取る。
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		pr.CloseWithError(err)
		return nil, 0, "", fmt.Errorf("SFSP request failed: %w", err)
	}
	defer resp.Body.Close()
	// sfsp-api が本文を読み切らずに応答した（413 など）ときも、書き込み goroutine が pw への書き込みで止まったまま残らないようにする。
	defer pr.Close()

	// 応答本文は 1 MiB までに制限して読み、2xx 以外ならエラーとして本文ごと返す。
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, "", fmt.Errorf("failed to read SFSP response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, string(respBytes), fmt.Errorf("SFSP returned non-2xx status %d", resp.StatusCode)
	}
	var data SfspUploadResponse
	if err := json.Unmarshal(respBytes, &data); err != nil {
		return nil, resp.StatusCode, string(respBytes), fmt.Errorf("failed to decode SFSP response: %w", err)
	}
	return &data, resp.StatusCode, string(respBytes), nil
}

// isExistingCleanFile は SFSP の応答が「既存のクリーンファイル」（200 かつ status=clean）かを返す。
// このときはスキャンが走らず完了イベントも来ないので、こちらで積み直す（republishClean）。
func isExistingCleanFile(status int, resp *SfspUploadResponse) bool {
	return status == http.StatusOK && resp != nil && strings.EqualFold(resp.Status, "clean")
}

// republishClean は既存クリーンファイルの完了イベントを作り直して、target の完了キューへ積む。
// 積めなかった場合はログだけ残す（応答は成功のまま返す。動画と同じ扱い）。
func republishClean(resp *SfspUploadResponse, jobID uuid.UUID, filename, target string) {
	fileID, err := uuid.Parse(resp.FileID)
	if err != nil {
		logger.Errorf("CRITICAL: Invalid File ID from SFSP for existing clean file (job %s): %v", jobID, err)
		return
	}
	ev := event.ScanCompletionEvent{
		JobID:         jobID,
		FileID:        fileID,
		FinalStatus:   "clean",
		ScannedAt:     time.Now().UTC(),
		SHA256:        resp.SHA256,
		Filename:      filename,
		TargetService: target,
	}
	if err := queue.EnqueueScanCompletionEvent(context.Background(), ev); err != nil {
		logger.Errorf("CRITICAL: Failed to re-publish completion event for existing clean file (job %s, %s): %v", jobID, target, err)
		return
	}
	logger.Infof("Re-published completion event for existing clean file, job %s (%s)", jobID, target)
}

// downloadCleanFile は clean-files の fileID（SFSP のファイル ID）を destPath へダウンロードする。
// 完了イベントがクリーンファイルの書き込みより先に届くことがあるので、attempts 回まで delay おきに試す。
// ctx が終わったら途中で打ち切る。onBytes が nil でなければ、書いたバイト数と全体の大きさを渡す（進み具合の表示用）。
func downloadCleanFile(ctx context.Context, fileID, destPath string, attempts int, delay time.Duration, onBytes func(done, total int64)) error {
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if onBytes != nil {
			lastErr = downloadWithProgress(ctx, fileID, destPath, onBytes)
		} else {
			lastErr = sfspCleanMinioClient.FGetObject(ctx, sfspCleanBucketName, fileID, destPath, minio.GetObjectOptions{})
		}
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt < attempts {
			logger.Warnf("[Attempt %d/%d] Clean file %s is not available yet: %v. Retrying in %s...", attempt, attempts, fileID, lastErr, delay)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return fmt.Errorf("failed to download clean file %s: %w", fileID, lastErr)
}

// downloadWithProgress は clean-files のオブジェクトを dest に書き出す（FGetObject の代わり）。
// 書いたバイト数と全体の大きさを onBytes に渡す。失敗したら書きかけの dest を消す。
func downloadWithProgress(ctx context.Context, fileID, dest string, onBytes func(done, total int64)) error {
	obj, err := sfspCleanMinioClient.GetObject(ctx, sfspCleanBucketName, fileID, minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer obj.Close()
	st, err := obj.Stat()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	pr := &progressReader{r: obj, onRead: func(n int64) { onBytes(n, st.Size) }}
	_, copyErr := io.Copy(f, pr)
	if closeErr := f.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil && pr.n != st.Size {
		copyErr = fmt.Errorf("short download: got %d of %d bytes", pr.n, st.Size)
	}
	if copyErr != nil {
		_ = os.Remove(dest)
		return copyErr
	}
	return nil
}

// contentTypeFor は music バケットに置くファイルの Content-Type を返す（Docs/Music.md 7 章）。
func contentTypeFor(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".ts":
		return "video/mp2t"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

// putObjectWithRetry は MinIO へのアップロードを、一時的な失敗に備えて最大 5 回（2・4・6・8 秒の待機を挟んで）試す。
// 想定している一時的な失敗は、起動直後に MinIO がまだ認証を受け付けられない、という起動時の競合である。
// 本当の設定ミスは最終的にエラーとして表に出る。ctx が終了したら途中で打ち切る。
func putObjectWithRetry(ctx context.Context, objectName string, upload func() (minio.UploadInfo, error)) error {
	const maxAttempts = 5
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, err := upload()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		if attempt < maxAttempts {
			logger.Warnf("MinIO upload attempt %d/%d failed for %s: %v", attempt, maxAttempts, objectName, err)
			select {
			case <-time.After(time.Duration(attempt*2) * time.Second):
			case <-ctx.Done():
			}
		}
	}
	return fmt.Errorf("failed to upload %s to MinIO: %w", objectName, lastErr)
}

// uploadFileToMinIO はローカルのファイル 1 つを music バケットの objectName へ、拡張子に合う Content-Type で上げる。
func uploadFileToMinIO(ctx context.Context, objectName, localPath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", objectName, err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", objectName, err)
	}
	// 再試行のたびに読み取り位置を先頭へ戻してから送る。
	return putObjectWithRetry(ctx, objectName, func() (minio.UploadInfo, error) {
		if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
			return minio.UploadInfo{}, seekErr
		}
		return musicMinioClient.PutObject(ctx, musicBucketName, objectName, f, stat.Size(), minio.PutObjectOptions{ContentType: contentTypeFor(localPath)})
	})
}

// uploadDirToMinIO は localDir の下のすべてのファイルを、music バケットの "<keyPrefix><相対パス>" へ上げる。
// onBytes が nil でなければ、ファイルを 1 つ上げるたびに上げたバイト数の合計と全体の大きさを渡す。
func uploadDirToMinIO(ctx context.Context, keyPrefix, localDir string, onBytes func(done, total int64)) error {
	var total int64
	if onBytes != nil {
		if err := filepath.Walk(localDir, func(_ string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() {
				total += info.Size()
			}
			return nil
		}); err != nil {
			return err
		}
	}
	var done int64
	return filepath.Walk(localDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(localDir, path)
		if err != nil {
			return err
		}
		if err := uploadFileToMinIO(ctx, keyPrefix+filepath.ToSlash(rel), path); err != nil {
			return err
		}
		if onBytes != nil {
			done += info.Size()
			onBytes(done, total)
		}
		return nil
	})
}

// removeMusicObjects は music バケットの "<musicID>/" の下のオブジェクトをすべて消す。
// 一部で失敗しても残りの削除を続け、最初に起きたエラーを返す。ID の形が正しくなければ何もしない（バケット全体を消さないため）。
func removeMusicObjects(ctx context.Context, musicID string) error {
	if !isValidMusicID(musicID) {
		return fmt.Errorf("refusing to remove objects for invalid music ID %q", musicID)
	}
	objectCh := musicMinioClient.ListObjects(ctx, musicBucketName, minio.ListObjectsOptions{
		Prefix:    musicID + "/",
		Recursive: true,
	})
	var firstErr error
	for obj := range objectCh {
		if obj.Err != nil {
			logger.Warnf("[MusicID: %s] Error listing object %s: %v", musicID, obj.Key, obj.Err)
			if firstErr == nil {
				firstErr = obj.Err
			}
			continue
		}
		if err := musicMinioClient.RemoveObject(ctx, musicBucketName, obj.Key, minio.RemoveObjectOptions{}); err != nil {
			logger.Errorf("[MusicID: %s] Failed to remove object %s: %v", musicID, obj.Key, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// coverObjectKey は cover_path（/api/music/<id>/cover/<名前>.jpg）から music バケットのキー（<id>/cover/<名前>.jpg）を返す。
// その曲の "<id>/cover/" で始まらないもの（形の違う値）は消してはいけないので、空文字と false を返す。
func coverObjectKey(musicID, coverPath string) (string, bool) {
	prefix := "/api/music/" + musicID + "/cover/"
	if !isValidMusicID(musicID) || !strings.HasPrefix(coverPath, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(coverPath, prefix)
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
		return "", false
	}
	return musicID + "/cover/" + name, true
}

// removeCoverObject は cover_path の指すジャケット画像を music バケットから消す（その曲のジャケットの形のときだけ）。
func removeCoverObject(ctx context.Context, musicID, coverPath string) {
	key, ok := coverObjectKey(musicID, coverPath)
	if !ok {
		if coverPath != "" {
			logger.Warnf("[MusicID: %s] Not removing cover with unexpected path %q", musicID, coverPath)
		}
		return
	}
	if err := musicMinioClient.RemoveObject(ctx, musicBucketName, key, minio.RemoveObjectOptions{}); err != nil {
		logger.Warnf("[MusicID: %s] Failed to remove cover %s: %v", musicID, key, err)
	}
}

// newCoverObject はジャケット画像の新しいキーと cover_path を作る（名前は毎回ランダムな 16 桁の 16 進）。
// 名前を毎回変えるので、nginx とブラウザは長くキャッシュしてよい。
func newCoverObject(musicID string) (key, coverPath string, err error) {
	name, err := randomHex(8)
	if err != nil {
		return "", "", err
	}
	key = musicID + "/cover/" + name + ".jpg"
	return key, "/api/music/" + key, nil
}
