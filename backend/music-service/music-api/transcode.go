package main

// transcode.go：音声のスキャン完了キュー（sfsp:completed:music）のワーカーと、HLS（音声だけ）への変換。
// 流れ：完了イベント → 行を探す → clean なら goroutine で変換（同時数は ffmpegSem）
//   → ffprobe（音声の有無・長さ・ビットレート・artist タグ・埋め込みジャケット）
//   → 1 回の ffmpeg で 64k / 128k / 256k の HLS → マスタープレイリスト → 埋め込みジャケット
//   → MinIO の "<id>/stream/..." へ上げる → playlist_path などを記録して public。
// 変換中に行が消えたら（削除 API・アカウント削除）変換を止め、上げたものを片付ける。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/atmosidea/shared/event"
	"github.com/atmosidea/shared/progress"
	"github.com/atmosidea/shared/queue"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// jobs は処理中の変換ジョブのキャンセル関数（曲の ID がキー）。削除ハンドラーが呼ぶ。
var (
	jobsMu sync.Mutex
	jobs   = map[string]context.CancelFunc{}
)

// musicWorker は sfsp:completed:music を BRPOPLPUSH で取り出し（処理中リストへ退避）、
// DB が終端状態（public / error / quarantined など）になってから Ack する。
// 取り出しエラー時は 5 秒待って再試行し、ctx が終了していれば戻る。
func musicWorker(ctx context.Context) {
	logger.Info("Music Worker started. Waiting for scan completion events...")
	q := queue.MusicCompletionQueue
	for {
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
		// 変換は時間がかかるため goroutine で処理する。同時実行数は ffmpegSem で制限される。
		go handleMusicEvent(payload)
	}
}

// ackMusic は処理済みのイベントを処理中リストから取り除く。失敗してもログに残すだけにする。
func ackMusic(payload string) {
	if err := queue.Ack(context.Background(), queue.MusicCompletionQueue, payload); err != nil {
		logger.Errorf("Failed to ack event on %s: %v", queue.MusicCompletionQueue, err)
	}
}

// findMusicByJob は sfsp_job_id に一致する曲を探す。スキャンが INSERT より先に終わる競合に備え、少し待って再試行する。
// 見つからない場合のみ 2 秒間隔で最大 10 回試し、それ以外のエラーは即座に返す。
func findMusicByJob(ctx context.Context, jobID uuid.UUID) (musicID, status string, err error) {
	const attempts = 10
	for i := 1; i <= attempts; i++ {
		err = db.QueryRow(ctx, "SELECT id, status FROM public.music WHERE sfsp_job_id = $1 ORDER BY created_at DESC LIMIT 1", jobID).Scan(&musicID, &status)
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if i < attempts {
			time.Sleep(2 * time.Second)
		}
	}
	return
}

// handleMusicEvent はスキャン完了イベント 1 件を処理する。処理を続けても意味がないイベント
// （壊れた JSON・対象外・該当する曲なし・重複）は Ack して捨て、clean なら変換に進む。
// DB 更新に失敗した場合は Ack せず、次回起動時の回収に任せる。
func handleMusicEvent(payload string) {
	ctx := context.Background()

	// 1. イベントを解析し、音楽向けか確認する
	var ev event.ScanCompletionEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		logger.Errorf("ERROR: Unmarshalling event payload (dropping): %v", err)
		ackMusic(payload)
		return
	}
	if ev.TargetService != targetMusic {
		logger.Infof("INFO: Skipping event for TargetService '%s' (Job ID: %s), not a music event.", ev.TargetService, ev.JobID)
		ackMusic(payload)
		return
	}

	// 2. 対応する行を探す
	musicID, status, err := findMusicByJob(ctx, ev.JobID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			logger.Errorf("[SFSP JobID: %s] Could not find a matching music record (deleted or never created). Dropping event.", ev.JobID)
			ackMusic(payload)
		} else {
			// DB 障害など。Ack せず処理中リストに残し、次回起動時に回収させる。
			logger.Errorf("[SFSP JobID: %s] ERROR: Failed to look up music record: %v", ev.JobID, err)
		}
		return
	}

	// 3. 既に終端状態なら重複イベントとして捨てる
	if status != StatusScanning && status != StatusProcessing {
		logger.Infof("[MusicID: %s] Already in terminal status '%s'. Dropping duplicate event.", musicID, status)
		ackMusic(payload)
		return
	}

	// 4. clean 以外ならスキャン結果を状態に記録して終える（malicious / suspicious は quarantined、それ以外は結果の文字列のまま）
	if ev.FinalStatus != "clean" {
		logger.Infof("[MusicID: %s] Scan result is '%s'. Aborting processing.", musicID, ev.FinalStatus)
		finalStatus := ev.FinalStatus
		if finalStatus == "malicious" || finalStatus == "suspicious" {
			finalStatus = StatusQuarantined
		}
		if finalStatus == "" {
			finalStatus = StatusError
		}
		if err := updateMusicStatus(ctx, musicID, finalStatus, fmt.Sprintf("File scan failed with status: %s", ev.FinalStatus)); err == nil {
			ackMusic(payload)
		}
		return
	}

	// 5. clean なら変換する。終端状態まで進めた場合（または曲が削除済みの場合）のみ Ack する。
	if processMusicAsync(musicID, ev.FileID.String()) {
		ackMusic(payload)
	}
}

// registerJob は曲の ID に対応する変換ジョブのキャンセル関数を登録簿に登録する。
// 同じ曲のジョブが既に動いていれば（重複したイベント）登録せずに false を返す。
// 上書きすると、先のジョブを削除ハンドラーから止められなくなり、後から終わった方の unregisterJob が
// もう一方の登録まで消してしまうため。
func registerJob(musicID string, cancel context.CancelFunc) bool {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if _, running := jobs[musicID]; running {
		return false
	}
	jobs[musicID] = cancel
	return true
}

// unregisterJob は変換ジョブの終了時に登録簿から取り除く。
func unregisterJob(musicID string) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	delete(jobs, musicID)
}

// cancelJob は処理中の変換ジョブがあればキャンセルして true を返す。無ければ false を返す。
func cancelJob(musicID string) bool {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if cancel, ok := jobs[musicID]; ok {
		cancel()
		return true
	}
	return false
}

// musicExists は行がまだ存在するかを返す（削除済みなら false）。
func musicExists(ctx context.Context, musicID string) (bool, error) {
	var exists bool
	err := db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM public.music WHERE id = $1)", musicID).Scan(&exists)
	return exists, err
}

// cleanupDeletedMusic は処理中に削除された曲について、上げた HLS とジャケットを MinIO から消す（"<id>/" の下を全部）。
func cleanupDeletedMusic(musicID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := removeMusicObjects(ctx, musicID); err != nil {
		logger.Errorf("[MusicID: %s] Failed to clean up objects of deleted music: %v", musicID, err)
	}
	logger.Infof("[MusicID: %s] Music was deleted during processing; removed its converted output.", musicID)
}

// musicDeletedPollInterval は変換中の曲の行がまだあるかを確かめる間隔。
var musicDeletedPollInterval = 10 * time.Second

// watchMusicDeleted は jobCtx が終わるまで、曲の行が消えていないかを一定間隔で確かめ、消えていれば cancel を呼ぶ。
// DB に問い合わせられないときは止めない（消えたと確かめられたときだけ止める）。
func watchMusicDeleted(jobCtx context.Context, musicID string, cancel context.CancelFunc) {
	ticker := time.NewTicker(musicDeletedPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-jobCtx.Done():
			return
		case <-ticker.C:
			ctx, done := context.WithTimeout(jobCtx, 5*time.Second)
			exists, err := musicExists(ctx, musicID)
			done()
			if err == nil && !exists {
				logger.Infof("[MusicID: %s] Music record disappeared during processing; cancelling the job", musicID)
				cancel()
				return
			}
		}
	}
}

// updateMusicStatus は曲の status と processing_details（画面に出す進捗の文言）を更新する。失敗時はログも残す。
func updateMusicStatus(ctx context.Context, musicID, status, details string) error {
	_, err := db.Exec(ctx, "UPDATE public.music SET status = $1, processing_details = $2, updated_at = NOW() WHERE id = $3", status, details, musicID)
	if err != nil {
		logger.Errorf("ERROR: Failed to update music status for %s: %v", musicID, err)
	}
	return err
}

// processMusicAsync はクリーンな音声をダウンロードして HLS に変換し、MinIO へ上げて public にする。
// 戻り値は「DB が終端状態になった（または曲が削除済み）ためイベントを Ack してよいか」。
func processMusicAsync(musicID, fileIDStr string) bool {
	bg := context.Background()

	jobCtx, cancel := context.WithCancel(bg)
	defer cancel()
	if !registerJob(musicID, cancel) {
		// 同じ曲の変換が既に動いている（重複したイベント）。動いている方が終端状態にして自分のイベントを Ack するので、
		// こちらは何もせずに Ack してよい（動いている方が Ack できなかった場合も、そのイベントは処理中リストに残る）。
		logger.Infof("[MusicID: %s] Conversion is already running. Dropping duplicate event.", musicID)
		return true
	}
	defer unregisterJob(musicID)

	// 進み具合（progress:music:<id>）。終わったら（成功・失敗・削除のどれでも）消す。
	tr := newMusicTracker(musicID)
	defer tr.Clear(bg)

	// deletedOrCancelled は削除ハンドラーによるキャンセル、または行の消失を検出する。
	deletedOrCancelled := func() bool {
		if jobCtx.Err() != nil {
			return true
		}
		exists, err := musicExists(bg, musicID)
		return err == nil && !exists
	}
	// fail は曲を error にして終了する。削除済みなら後始末だけ行う。
	// details は投稿者に見せる文言（processing_details）。err の中身（MinIO のキー・内部のパスなど）はログにだけ出す。
	fail := func(details string, err error) bool {
		if deletedOrCancelled() {
			cleanupDeletedMusic(musicID)
			return true
		}
		logger.Errorf("[MusicID: %s] Processing failed: %s: %v", musicID, details, err)
		return updateMusicStatus(bg, musicID, StatusError, details) == nil
	}

	// 処理中に行が消えたら（アカウント削除など、この API を通らない削除も含む）変換を止める。
	go watchMusicDeleted(jobCtx, musicID, cancel)

	// 1. ffmpeg の同時実行枠を確保する（待機中に削除されたら後始末して終える）
	_ = updateMusicStatus(bg, musicID, StatusProcessing, "変換の順番待ち...")
	tr.Stage(bg, stageQueued, labelQueued)
	select {
	case ffmpegSem <- struct{}{}:
	case <-jobCtx.Done():
		cleanupDeletedMusic(musicID)
		return true
	}
	defer func() { <-ffmpegSem }()

	if deletedOrCancelled() {
		cleanupDeletedMusic(musicID)
		return true
	}

	// 2. 作業ディレクトリを用意する
	// ユーザーのファイル名はローカルのパスに使わない。ジョブごとに一意な作業ディレクトリを作る。
	workDir, err := os.MkdirTemp(uploadDir, "job-"+musicID+"-")
	if err != nil {
		return fail("作業ディレクトリの作成に失敗しました", err)
	}
	defer os.RemoveAll(workDir)
	inputPath := filepath.Join(workDir, "input")

	// 3. clean-files から音声をダウンロードする（イベントが早すぎる場合に備え 5 秒おきに最大 5 回）
	_ = updateMusicStatus(bg, musicID, StatusProcessing, "スキャン済みの音声ファイルをダウンロード中...")
	tr.Stage(bg, stageDownloading, labelDownloading)
	if err := downloadCleanFile(jobCtx, fileIDStr, inputPath, 5, 5*time.Second, bytesProgressFunc(bg, tr)); err != nil {
		return fail("スキャン済みファイルのダウンロードに失敗しました", err)
	}
	if st, err := os.Stat(inputPath); err != nil || st.Size() > maxMusicUploadBytes {
		return fail("音声ファイルが読めないか、大きさの上限を超えています", err)
	}

	// 4. ffprobe で中身を調べる（音声が無ければ error）
	_ = updateMusicStatus(bg, musicID, StatusProcessing, "音声ファイルを調べています...")
	probe, err := probeAudio(jobCtx, inputPath)
	if err != nil {
		return fail("音声ファイルを読めませんでした", err)
	}
	if !allowedAudioFormats[probe.InputFormat] {
		return fail(fmt.Sprintf("対応していない形式です（%s）", sanitizeTag(probe.FormatName, 100)), nil)
	}
	if !probe.HasAudio {
		return fail("音声が見つかりません", nil)
	}

	// 5. HLS に変換する
	hlsDir := filepath.Join(workDir, "hls")
	profiles, err := convertToHLS(jobCtx, musicID, inputPath, probe, hlsDir, tr)
	if err != nil {
		return fail("HLS変換に失敗しました", err)
	}
	logger.Infof("[MusicID: %s] HLS profiles: %v", musicID, profiles)

	// 6. 変換した HLS を MinIO の "<id>/stream/" へ上げる。ローカルの作業ディレクトリは defer で削除される。
	_ = updateMusicStatus(bg, musicID, StatusProcessing, "配信用のファイルを保存中...")
	tr.Stage(bg, stageUploading, labelUploading)
	if err := uploadDirToMinIO(jobCtx, musicID+"/stream/", hlsDir, bytesProgressFunc(bg, tr)); err != nil {
		return fail("配信用ファイルの保存に失敗しました", err)
	}

	// 7. 埋め込みのジャケット画像を取り出して使う（失敗しても公開は続ける）
	if probe.CoverStream >= 0 {
		applyEmbeddedCover(jobCtx, musicID, inputPath, probe, workDir, tr)
	}

	// 変換・展開の間に削除されていたら、公開せずに後始末して終える。
	if deletedOrCancelled() {
		cleanupDeletedMusic(musicID)
		return true
	}

	// 8. 配信用のパス・長さ・アーティスト（空のときだけタグから）を記録して public にする
	playlistPath := fmt.Sprintf("/api/music/%s/stream/playlist.m3u8", musicID)
	var duration interface{}
	if probe.Duration > 0 {
		duration = probe.Duration
	}
	tag, err := db.Exec(bg,
		`UPDATE public.music
		    SET playlist_path = $1,
		        duration_seconds = $2,
		        artist = COALESCE(NULLIF(artist, ''), NULLIF($3::text, '')),
		        status = $4,
		        processing_details = NULL,
		        updated_at = NOW()
		  WHERE id = $5`,
		playlistPath, duration, probe.Artist, StatusPublic, musicID)
	if err != nil {
		return fail("最終的なDB更新に失敗しました", err)
	}
	if tag.RowsAffected() == 0 {
		// 最終更新の直前に削除された。展開済みのオブジェクトを片付ける。
		cleanupDeletedMusic(musicID)
		return true
	}

	logger.Infof("INFO: Music %s processing complete. Now public.", musicID)
	return true
}

// runFFmpeg は MUSIC_FFMPEG_TIMEOUT を上限に ffmpeg を 1 回実行する（ctx のキャンセルでも停止する）。
func runFFmpeg(ctx context.Context, args ...string) error {
	return runFFmpegWithProgress(ctx, nil, args...)
}

// runFFmpegWithProgress は runFFmpeg と同じだが、onOutTime が nil でなければ -progress pipe:1 -nostats を付け、
// 標準出力に出る進み（変換済みの時間、マイクロ秒）を onOutTime に渡す。標準エラーのログは今までどおり出す
// （-nostats で 1 秒ごとの統計の行だけ出なくなる）。
func runFFmpegWithProgress(ctx context.Context, onOutTime func(us int64), args ...string) error {
	runCtx, cancel := context.WithTimeout(ctx, ffmpegTimeout)
	defer cancel()
	base := []string{"-nostdin", "-y", "-hide_banner"}
	if onOutTime != nil {
		base = append(base, "-progress", "pipe:1", "-nostats")
	}
	cmd := exec.CommandContext(runCtx, "ffmpeg", append(base, args...)...)
	cmd.Stderr = os.Stderr
	// 止めたあと、パイプが閉じなくても長く待たない
	cmd.WaitDelay = 10 * time.Second
	var stdout io.ReadCloser
	if onOutTime != nil {
		var err error
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return err
		}
	} else {
		cmd.Stdout = os.Stdout
	}
	logger.Infof("Executing: %s", cmd.String())
	err := cmd.Start()
	if err == nil {
		if stdout != nil {
			scanFFmpegProgress(stdout, onOutTime)
		}
		err = cmd.Wait()
	}
	// 停止理由を区別してエラーにする（タイムアウトか、呼び出し元のキャンセルか）。
	if err != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("ffmpeg timed out after %s: %w", ffmpegTimeout, err)
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("ffmpeg cancelled: %w", ctx.Err())
	}
	return err
}

// ------------------------------------------------------------------
// ffprobe
// ------------------------------------------------------------------

// allowedAudioFormats は ffprobe が判定した入力形式（format_name の最初の名前）のうち、変換してよいもの。
// 先頭バイトの判定（isAudioHeader）を通っても、ID3 タグの後ろに別の形式（プレイリストなど）を隠せるので、
// ここでも絞り、ffmpeg にはこの形式を -f で指定して読ませる。
var allowedAudioFormats = map[string]bool{
	"mp3":      true,
	"aac":      true,
	"flac":     true,
	"ogg":      true,
	"wav":      true,
	"aiff":     true,
	"mov":      true, // mov,mp4,m4a,3gp,3g2,mj2
	"matroska": true, // matroska,webm
}

// probeResult は ffprobe の結果のうち、変換に使うもの。
type probeResult struct {
	// FormatName は ffprobe の format_name（例: "mov,mp4,m4a,3gp,3g2,mj2"）。
	FormatName string
	// InputFormat は FormatName の最初の名前（ffmpeg の -f に渡す。例: "mov"）。
	InputFormat string
	// HasAudio は音声のストリームがあるか。
	HasAudio bool
	// Duration は曲の長さ（秒）。分からなければ 0。
	Duration float64
	// BitRate は元の音声のビットレート（bps）。分からなければ 0。
	BitRate int64
	// Artist はタグの artist（無ければ空文字。DB に入れられる形に整えたもの）。
	Artist string
	// CoverStream は埋め込みのジャケット画像（attached_pic）のストリーム番号。無ければ -1。
	CoverStream int
}

// probeAudio は ffprobe で音声ファイルを調べる。ネットワークの読み込みは許さない（-protocol_whitelist file）。
func probeAudio(ctx context.Context, inputPath string) (probeResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-show_format", "-show_streams", "-of", "json", inputPath).Output()
	if err != nil {
		return probeResult{CoverStream: -1}, fmt.Errorf("ffprobe failed: %w", err)
	}
	return parseProbe(out)
}

// tagValue はタグの中から name の値を大文字・小文字を区別せずに探す（Vorbis コメントは "ARTIST" のように大文字）。
func tagValue(tags map[string]string, name string) string {
	for k, v := range tags {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// parseProbe は ffprobe の JSON（-show_format -show_streams -of json）を解釈する。
// ビットレートは音声のストリームの値を優先し、無ければファイル全体の値を使う（全体の値は埋め込み画像の分だけ大きくなる）。
// artist はファイル全体のタグを優先し、無ければ音声のストリームのタグ（Ogg は Vorbis コメントがこちらに入る）を使う。
func parseProbe(out []byte) (probeResult, error) {
	res := probeResult{CoverStream: -1}
	var raw struct {
		Streams []struct {
			Index       int               `json:"index"`
			CodecType   string            `json:"codec_type"`
			BitRate     string            `json:"bit_rate"`
			Tags        map[string]string `json:"tags"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			FormatName string            `json:"format_name"`
			Duration   string            `json:"duration"`
			BitRate    string            `json:"bit_rate"`
			Tags       map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return res, fmt.Errorf("failed to parse ffprobe output: %w", err)
	}

	res.FormatName = raw.Format.FormatName
	res.InputFormat = strings.SplitN(raw.Format.FormatName, ",", 2)[0]
	if d, err := strconv.ParseFloat(raw.Format.Duration, 64); err == nil && d > 0 && !math.IsInf(d, 0) && !math.IsNaN(d) {
		res.Duration = d
	}

	artist := tagValue(raw.Format.Tags, "artist")
	for _, st := range raw.Streams {
		switch st.CodecType {
		case "audio":
			if res.HasAudio {
				continue // 最初の音声だけを見る（変換も 0:a:0 を使う）
			}
			res.HasAudio = true
			if br, err := strconv.ParseInt(st.BitRate, 10, 64); err == nil && br > 0 {
				res.BitRate = br
			}
			if artist == "" {
				artist = tagValue(st.Tags, "artist")
			}
		case "video":
			if res.CoverStream < 0 && st.Disposition.AttachedPic == 1 {
				res.CoverStream = st.Index
			}
		}
	}
	if res.BitRate == 0 {
		if br, err := strconv.ParseInt(raw.Format.BitRate, 10, 64); err == nil && br > 0 {
			res.BitRate = br
		}
	}
	res.Artist = sanitizeTag(artist, maxArtistRunes)
	return res, nil
}

// ------------------------------------------------------------------
// HLS
// ------------------------------------------------------------------

// musicProfiles は作る音質（kbps、低い順。Docs/Music.md 6 章）。
var musicProfiles = []int{64, 128, 256}

// selectMusicProfiles は元のビットレート（bps）× 1.05 以下の音質だけを選ぶ（元より高い音質にしても音は良くならない）。
// いちばん低い 64k は必ず作る。元のビットレートが分からない（0 以下）ときは全部作る。
func selectMusicProfiles(sourceBps int64) []int {
	if sourceBps <= 0 {
		return append([]int(nil), musicProfiles...)
	}
	out := []int{musicProfiles[0]}
	for _, kbps := range musicProfiles[1:] {
		if float64(kbps)*1000 <= float64(sourceBps)*1.05 {
			out = append(out, kbps)
		}
	}
	return out
}

// profileDir は音質ごとの出力先のディレクトリ名（"64k" など）。
func profileDir(kbps int) string {
	return fmt.Sprintf("%dk", kbps)
}

// hlsFFmpegArgs は 1 回の ffmpeg で、元の音声を 1 回だけ読んで全部の音質の HLS を出す引数を作る。
// AAC-LC・ステレオ・44.1 kHz、6 秒の MPEG-TS セグメント。映像（ジャケット）とメタデータは落とす。
// inputFormat が空でなければ -f で入力形式を決めて読ませる。ネットワークの読み込みは許さない。
func hlsFFmpegArgs(inputPath, inputFormat, hlsOutputDir string, profiles []int) []string {
	args := []string{"-protocol_whitelist", "file"}
	if inputFormat != "" {
		args = append(args, "-f", inputFormat)
	}
	args = append(args, "-i", inputPath)
	for _, kbps := range profiles {
		variantPath := filepath.Join(hlsOutputDir, profileDir(kbps))
		args = append(args,
			"-map", "0:a:0",
			"-vn",
			"-map_metadata", "-1",
			"-c:a", "aac",
			"-profile:a", "aac_low",
			"-ac", "2",
			"-ar", "44100",
			"-b:a", profileDir(kbps),
			"-f", "hls",
			"-hls_time", "6",
			"-hls_playlist_type", "vod",
			"-hls_segment_filename", filepath.Join(variantPath, "segment%03d.ts"),
			filepath.Join(variantPath, "playlist.m3u8"),
		)
	}
	return args
}

// masterPlaylist は音質ごとのプレイリストを束ねるマスタープレイリストの中身を作る。
func masterPlaylist(profiles []int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	for _, kbps := range profiles {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=\"mp4a.40.2\"\n%s/playlist.m3u8\n", kbps*1000, profileDir(kbps))
	}
	return b.String()
}

// convertToHLS は入力の音声を HLS に変換し、hlsOutputDir/playlist.m3u8 にマスタープレイリストを書き出す。
// 作った音質（kbps）の一覧を返す。進み具合（変換済みの時間 ÷ 曲の長さ）を tr に書く。
func convertToHLS(ctx context.Context, musicID, inputPath string, probe probeResult, hlsOutputDir string, tr *progress.Tracker) ([]int, error) {
	profiles := selectMusicProfiles(probe.BitRate)

	// 1. 音質ごとの出力先を作り、1 回の ffmpeg で全部の音質を出す
	names := make([]string, 0, len(profiles))
	for _, kbps := range profiles {
		variantPath := filepath.Join(hlsOutputDir, profileDir(kbps))
		if err := os.MkdirAll(variantPath, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create variant directory %s: %w", variantPath, err)
		}
		names = append(names, profileDir(kbps))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_ = updateMusicStatus(context.Background(), musicID, StatusProcessing, fmt.Sprintf("音声を変換中（%s）...", strings.Join(names, " / ")))
	tr.Stage(context.Background(), stageConverting, labelConverting)
	onOutTime := ffmpegProgressFunc(context.Background(), tr, durationMs(probe.Duration))
	started := time.Now()
	if err := runFFmpegWithProgress(ctx, onOutTime, hlsFFmpegArgs(inputPath, probe.InputFormat, hlsOutputDir, profiles)...); err != nil {
		return nil, fmt.Errorf("ffmpeg failed (%s): %w", strings.Join(names, ","), err)
	}
	logger.Infof("[MusicID: %s] HLS conversion (%s) took %s", musicID, strings.Join(names, ","), time.Since(started).Round(time.Second))

	// 2. マスタープレイリストを書き出す
	if err := os.WriteFile(filepath.Join(hlsOutputDir, "playlist.m3u8"), []byte(masterPlaylist(profiles)), 0o644); err != nil {
		return nil, fmt.Errorf("failed to write master playlist: %w", err)
	}
	return profiles, nil
}

// ------------------------------------------------------------------
// 埋め込みのジャケット画像
// ------------------------------------------------------------------

// coverMaxPixels はジャケット画像として読む画像の画素数の上限（8K 相当より少し大きい）。
// 10 MiB の PNG でも縦横数万画素の画像（展開すると数 GiB）を作れるので、デコーダーの -max_pixels で断る。
const coverMaxPixels = 40000000

// coverFFmpegArgs は画像（または音声ファイルの埋め込み画像のストリーム）を 1 枚の JPEG（最大 512x512）に作り直す引数を作る。
// mapSpec は "0:v:0" や "0:3" のような -map の指定。inputFormat が空でなければ -f で入力形式を決めて読ませる。
// 元の画像のバイト列（EXIF などのメタデータを含む）はそのまま配信しない。
func coverFFmpegArgs(inputPath, inputFormat, mapSpec, outputPath string) []string {
	args := []string{"-protocol_whitelist", "file", "-max_pixels", strconv.Itoa(coverMaxPixels)}
	if inputFormat != "" {
		args = append(args, "-f", inputFormat)
	}
	return append(args,
		"-i", inputPath,
		"-map", mapSpec,
		"-map_metadata", "-1",
		"-frames:v", "1",
		"-vf", "scale=w='min(512,iw)':h='min(512,ih)':force_original_aspect_ratio=decrease",
		"-q:v", "3",
		"-update", "1",
		outputPath,
	)
}

// convertCover は coverFFmpegArgs で JPEG を作る。画像は小さいので、ffmpeg の上限は 2 分にする。
func convertCover(ctx context.Context, inputPath, inputFormat, mapSpec, outputPath string) error {
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := runFFmpeg(runCtx, coverFFmpegArgs(inputPath, inputFormat, mapSpec, outputPath)...); err != nil {
		return err
	}
	if st, err := os.Stat(outputPath); err != nil || st.Size() == 0 {
		return fmt.Errorf("ffmpeg produced no cover image")
	}
	return nil
}

// applyEmbeddedCover は音声ファイルに埋め込まれたジャケット画像を JPEG にして "<id>/cover/<ランダム>.jpg" に上げ、
// ジャケットがまだ無く・スキャン中でもないときだけ cover_path に記録する。記録できなければ上げた画像を消す。
// 失敗してもログだけ残す（曲の公開は続ける）。
func applyEmbeddedCover(ctx context.Context, musicID, inputPath string, probe probeResult, workDir string, tr *progress.Tracker) {
	// 1. 既にジャケットがある・スキャン中なら、取り出す手間をかけない
	var hasCover bool
	if err := db.QueryRow(ctx, "SELECT cover_path IS NOT NULL OR cover_sfsp_job_id IS NOT NULL FROM public.music WHERE id = $1", musicID).Scan(&hasCover); err != nil || hasCover {
		return
	}

	// 2. 埋め込み画像を JPEG に作り直す
	_ = updateMusicStatus(context.Background(), musicID, StatusProcessing, "ジャケット画像を取り出しています...")
	tr.Stage(context.Background(), stageCover, labelCover)
	jpgPath := filepath.Join(workDir, "embedded-cover.jpg")
	if err := convertCover(ctx, inputPath, probe.InputFormat, fmt.Sprintf("0:%d", probe.CoverStream), jpgPath); err != nil {
		logger.Warnf("[MusicID: %s] Failed to extract embedded cover: %v", musicID, err)
		return
	}

	// 3. MinIO へ上げる
	key, coverURL, err := newCoverObject(musicID)
	if err != nil {
		logger.Warnf("[MusicID: %s] Failed to generate cover name: %v", musicID, err)
		return
	}
	if err := uploadFileToMinIO(ctx, key, jpgPath); err != nil {
		logger.Warnf("[MusicID: %s] Failed to upload embedded cover: %v", musicID, err)
		return
	}

	// 4. まだジャケットが無いときだけ記録する（その間にアップロードされたものを上書きしない）
	tag, err := db.Exec(context.Background(),
		"UPDATE public.music SET cover_path = $1, updated_at = NOW() WHERE id = $2 AND cover_path IS NULL AND cover_sfsp_job_id IS NULL",
		coverURL, musicID)
	if err != nil || tag.RowsAffected() == 0 {
		if err != nil {
			logger.Warnf("[MusicID: %s] Failed to record embedded cover: %v", musicID, err)
		}
		removeCoverObject(context.Background(), musicID, coverURL)
		return
	}
	logger.Infof("[MusicID: %s] Embedded cover stored at %s", musicID, coverURL)
}
