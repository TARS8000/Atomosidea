package main

// 動画の後処理の進み具合（backend/shared/progress）を書くための部品。processVideoAsync から使う。
// 変換・アップロードの関数は Tracker を受け取り、画質の組（profiles）ごとに呼べる作りにしてある
// （1 回の ffmpeg で作る画質の組を分けて、段ごとに呼び直せる）。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/atmosidea/shared/progress"
	"github.com/atmosidea/shared/queue"
	"github.com/minio/minio-go/v7"
)

// 進み具合の段階（brief の契約。画面は label を出し、stage はログと試験で使う）。
const (
	stageQueued      = "queued"
	stageDownloading = "downloading"
	stageConverting  = "converting"
	stageThumbnail   = "thumbnail"
	stageUploading   = "uploading"
	// 公開したあと、残りの高い画質を足す段階（video-worker の progressVisible が public でも出す 2 つ）。
	stageEnhancing        = "enhancing"
	stageEnhanceUploading = "enhance_uploading"
)

// newVideoTracker は動画 1 本の進み具合を書く Tracker を作る。
func newVideoTracker(videoID string) *progress.Tracker {
	return progress.NewTracker(queue.RedisClient, progress.KindVideo, videoID)
}

// profileNames は画質の一覧を "360p / 480p" の形で返す（ログと進捗の文言用）。
func profileNames(profiles []hlsProfile) string {
	names := make([]string, 0, len(profiles))
	for _, p := range profiles {
		names = append(names, fmt.Sprintf("%dp", p.height))
	}
	return strings.Join(names, " / ")
}

// ------------------------------------------------------------------
// ffprobe・ffmpeg の進み
// ------------------------------------------------------------------

// sourceInfo は元の動画について ffprobe で調べたこと。分からない項目は 0。
type sourceInfo struct {
	// height は表示したときの高さ（縦向きのスマホ動画は回転を考える）。
	height int
	// durationMs は長さ（ミリ秒）。
	durationMs int64
}

// probeSource は ffprobe を 1 回動かし、最初の映像の高さと動画の長さを調べる。調べられなければ 0 のまま返す。
func probeSource(ctx context.Context, inputPath string) sourceInfo {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height:stream_tags=rotate:stream_side_data=rotation:format=duration",
		"-of", "json", inputPath).Output()
	if err != nil {
		logger.Warnf("ffprobe failed for %s: %v", inputPath, err)
		return sourceInfo{}
	}
	return sourceInfo{height: displayHeightFromProbe(out), durationMs: durationMsFromProbe(out)}
}

// durationMsFromProbe は ffprobe の JSON の format.duration（秒の文字列）をミリ秒にする。読めなければ 0。
func durationMsFromProbe(out []byte) int64 {
	var probe struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		return 0
	}
	sec, err := strconv.ParseFloat(strings.TrimSpace(probe.Format.Duration), 64)
	if err != nil || sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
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
// 長さが分からない（durationMs <= 0）ときは nil（-progress を付けず、% なしの段階表示になる）。
func ffmpegProgressFunc(ctx context.Context, tr *progress.Tracker, durationMs int64) func(us int64) {
	if durationMs <= 0 {
		return nil
	}
	return func(us int64) { tr.Update(ctx, us/1000, durationMs) }
}

// ------------------------------------------------------------------
// MinIO との受け渡し（進み具合つき）
// ------------------------------------------------------------------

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

// downloadWithProgress は MinIO のオブジェクトを dest に書き出す（FGetObject の代わり）。
// 書いたバイト数と全体の大きさを onBytes に渡す。失敗したら書きかけの dest を消す。
func downloadWithProgress(ctx context.Context, client *minio.Client, bucket, key, dest string, onBytes func(done, total int64)) error {
	obj, err := client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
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
	pr := &progressReader{r: obj, onRead: func(n int64) {
		if onBytes != nil {
			onBytes(n, st.Size)
		}
	}}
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

// hlsUploadFiles は profiles の画質のディレクトリ（localHlsDir/<高さ>p/ 配下）のファイルを並べ、最後に
// マスタープレイリスト（localHlsDir/playlist.m3u8、あれば）を足す。マスターを最後にするのは、まだ上がっていない
// 画質を指すマスターを配信しないため。合計のバイト数も返す。
func hlsUploadFiles(localHlsDir string, profiles []hlsProfile) ([]string, int64, error) {
	var files []string
	var total int64
	add := func(path string, info os.FileInfo) {
		files = append(files, path)
		total += info.Size()
	}
	for _, p := range profiles {
		err := filepath.Walk(filepath.Join(localHlsDir, fmt.Sprintf("%dp", p.height)), func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() {
				add(path, info)
			}
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	master := filepath.Join(localHlsDir, "playlist.m3u8")
	if info, err := os.Stat(master); err == nil {
		add(master, info)
	} else if !os.IsNotExist(err) {
		return nil, 0, err
	}
	return files, total, nil
}

// uploadHLSVariants は profiles の画質のディレクトリと、最後にマスタープレイリストを動画用 MinIO バケットへ上げ、
// 上げたバイト数を tr に書く（ファイルごと）。
// オブジェクトキーは "<videoID>/<相対パス>"（バケット名の接頭辞なし）。これは nginx の配信ルートが
// "/videos/<videoID>/<path>" を bucket=videos として扱うことに合わせている。
func uploadHLSVariants(ctx context.Context, videoID, localHlsDir string, profiles []hlsProfile, tr *progress.Tracker) error {
	files, total, err := hlsUploadFiles(localHlsDir, profiles)
	if err != nil {
		return err
	}
	var done int64
	for _, path := range files {
		size, err := uploadHLSFile(ctx, videoID, localHlsDir, path)
		if err != nil {
			return err
		}
		done += size
		tr.Update(ctx, done, total)
	}
	return nil
}

// uploadHLSFile は localHlsDir の中のファイル 1 つを "<videoID>/<相対パス>" として動画用 MinIO バケットへ上げ、大きさを返す。
func uploadHLSFile(ctx context.Context, videoID, localHlsDir, path string) (int64, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	rel, err := filepath.Rel(localHlsDir, path)
	if err != nil {
		return 0, err
	}
	objectName := fmt.Sprintf("%s/%s", videoID, filepath.ToSlash(rel))
	logger.Infof("[VideoID: %s] Uploading HLS object %s to MinIO", videoID, objectName)
	f, openErr := os.Open(path)
	if openErr != nil {
		return 0, fmt.Errorf("failed to open %s: %w", objectName, openErr)
	}
	defer f.Close()
	stat, statErr := f.Stat()
	if statErr != nil {
		return 0, fmt.Errorf("failed to stat %s: %w", objectName, statErr)
	}
	if putErr := putObjectWithRetry(ctx, objectName, func() (minio.UploadInfo, error) {
		if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
			return minio.UploadInfo{}, seekErr
		}
		return videoMinioClient.PutObject(ctx, videoBucketName, objectName, f, stat.Size(), minio.PutObjectOptions{ContentType: contentTypeForHLS(path)})
	}); putErr != nil {
		return 0, fmt.Errorf("failed to upload %s to MinIO: %w", objectName, putErr)
	}
	return stat.Size(), nil
}
