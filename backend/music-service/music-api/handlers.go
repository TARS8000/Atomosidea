package main

// handlers.go：/api/music の HTTP ハンドラー（アップロード・一覧・詳細・更新・削除・ジャケット削除）。
// 応答の形は Docs/Music.md 8 章。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/atmosidea/shared/accountdeletion"
	"github.com/atmosidea/shared/aurorashare"
	"github.com/atmosidea/shared/progress"
	"github.com/atmosidea/shared/queue"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Music は一覧・詳細で返す 1 件（Docs/Music.md 8 章）。
// 文字列の項目は無ければ ""、duration_seconds は分からなければ 0、cover_scanning は cover_sfsp_job_id が入っているか。
type Music struct {
	ID                string    `json:"id"`
	Title             string    `json:"title"`
	Artist            string    `json:"artist"`
	Description       string    `json:"description"`
	UploaderID        string    `json:"uploader_id"`
	TeamID            string    `json:"team_id"`
	Status            string    `json:"status"`
	ProcessingDetails string    `json:"processing_details"`
	PlaylistPath      string    `json:"playlist_path"`
	CoverPath         string    `json:"cover_path"`
	DurationSeconds   float64   `json:"duration_seconds"`
	CoverScanning     bool      `json:"cover_scanning"`
	CreatedAt         time.Time `json:"created_at"`
	// AuroraShare は「ほかの鯖（Aurora-Link）に見せる」印（backend/shared/aurorashare）。
	AuroraShare bool `json:"aurora_share"`
	// Progress は後処理（スキャン・変換・保存）の進み具合。詳細 API で、処理中のものを投稿者（と管理者）にだけ返す。
	Progress *progress.Progress `json:"progress,omitempty"`
}

// musicColumns は Music に読み込む列（NULL は COALESCE で "" / 0 にする）。scanMusic と順番をそろえる。
const musicColumns = `id, title, COALESCE(artist, ''), COALESCE(description, ''), uploader_id::text, COALESCE(team_id, ''),
	status, COALESCE(processing_details, ''), COALESCE(playlist_path, ''), COALESCE(cover_path, ''),
	COALESCE(duration_seconds, 0), cover_sfsp_job_id IS NOT NULL, created_at, aurora_share`

// scanMusic は musicColumns の 1 行を Music に読み込む。
func scanMusic(row pgx.Row, m *Music) error {
	return row.Scan(&m.ID, &m.Title, &m.Artist, &m.Description, &m.UploaderID, &m.TeamID,
		&m.Status, &m.ProcessingDetails, &m.PlaylistPath, &m.CoverPath,
		&m.DurationSeconds, &m.CoverScanning, &m.CreatedAt, &m.AuroraShare)
}

// openCoverField はフォームのジャケット画像を開く。names の順に探し（"thumbnail" と "cover" のどちらの名前でも受ける）、
// 無ければ nil を返す。大きさと形式（先頭のバイト）を確かめ、問題があれば応答して ok=false を返す。
// 返すファイルは読み取り位置を先頭に戻してあり、SFSP へ送るときのファイル名（"cover.<拡張子>"）も返す。
func openCoverField(c *gin.Context, names ...string) (f multipart.File, sfspName string, ok bool) {
	for _, name := range names {
		file, header, err := c.Request.FormFile(name)
		if err != nil {
			continue
		}
		if header.Size > maxImageUploadBytes {
			file.Close()
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("Cover image is too large. The maximum size is %d bytes.", maxImageUploadBytes)})
			return nil, "", false
		}
		// 申告された Content-Type やファイル名は信用せず、先頭 512 バイトから実際の形式を判定する。
		head := make([]byte, 512)
		n, rerr := io.ReadFull(file, head)
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			file.Close()
			c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read cover image"})
			return nil, "", false
		}
		ct, isImage := detectImage(head[:n])
		if !isImage {
			file.Close()
			c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "Cover image must be a JPEG, PNG, GIF or WebP image"})
			return nil, "", false
		}
		// 判定のために読んだ分を戻し、SFSP へはファイル全体を送る。
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			file.Close()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to process cover image"})
			return nil, "", false
		}
		return file, "cover" + imageExtensions[ct], true
	}
	return nil, "", true
}

// submitCover はジャケット画像を SFSP（music-cover）へ送り、スキャンジョブの ID と応答を返す。
func submitCover(ctx context.Context, f io.Reader, sfspName string) (uuid.UUID, *SfspUploadResponse, int, error) {
	resp, status, body, err := postFileToSFSP(ctx, f, sfspName, targetMusicCover)
	if err != nil {
		return uuid.Nil, nil, status, fmt.Errorf("%w (body=%s)", err, body)
	}
	jobID, err := uuid.Parse(resp.JobID)
	if err != nil {
		return uuid.Nil, nil, status, fmt.Errorf("invalid job ID from SFSP: %q", resp.JobID)
	}
	return jobID, resp, status, nil
}

// ------------------------------------------------------------------
// アップロード
// ------------------------------------------------------------------

// uploadHandler は POST /api/music/upload を処理する。音声を確かめて SFSP へスキャンを頼み（ジャケット画像があればそれも）、
// public.music に status=scanning の行を作って 202 Accepted を返す。変換はスキャン完了イベントを受けた musicWorker が行う。
func uploadHandler(c *gin.Context) {
	// 1. 認証済みユーザーの ID を取り出す
	uploaderUUID, err := uuid.Parse(c.GetString("userID"))
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user session"})
		return
	}

	// 2. 大きさの上限を確かめる（Content-Length で早期に弾き、本文自体も上限で打ち切る）
	tooLarge := gin.H{"error": fmt.Sprintf("File is too large. The maximum size is %d bytes.", maxMusicUploadBytes)}
	bodyLimit := maxMusicUploadBytes + maxImageUploadBytes + multipartOverhead
	if c.Request.ContentLength > bodyLimit {
		c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
		return
	}
	// 32MB を超える部分はメモリではなく一時ファイルに置かれる。ハンドラーの終わりに消す。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, bodyLimit)
	if err := c.Request.ParseMultipartForm(32 << 20); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid multipart form"})
		return
	}
	defer func() {
		if c.Request.MultipartForm != nil {
			_ = c.Request.MultipartForm.RemoveAll()
		}
	}()

	// 3. フォームの項目を確かめる（曲名は必須。文字数の上限）
	title := strings.TrimSpace(c.PostForm("title"))
	artist := strings.TrimSpace(c.PostForm("artist"))
	description := c.PostForm("description")
	teamID := strings.TrimSpace(c.PostForm("team_id"))
	if msg := validateMusicText(title, artist, description); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if len(teamID) > maxTeamIDLen {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid team_id"})
		return
	}

	// 4. 音声ファイルを開き、大きさを確かめる（分割アップロードなら upload_id から組み立て済みのファイルを開く）
	file, origName, audioSize, ok := openMainUpload(c, "audio")
	if !ok {
		return
	}
	defer file.Close()
	if audioSize > maxMusicUploadBytes {
		c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
		return
	}
	// 保存量・ディスクの空き・検査待ちを確かめる
	if !guardUploadSize(c, audioSize) {
		return
	}

	// 5. 先頭のバイトで音声かを判定する（申告の Content-Type や拡張子は信じない）。判定後は読み取り位置を先頭へ戻す。
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read file for type detection"})
		return
	}
	if !isAudioHeader(head[:n]) {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "Unsupported file type. Only audio files (MP3, AAC, FLAC, Ogg, WAV, AIFF, M4A, WebM) are allowed."})
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset file reader"})
		return
	}

	// 6. ジャケット画像があれば、形式と大きさを確かめる
	coverFile, coverName, ok := openCoverField(c, "thumbnail", "cover")
	if !ok {
		return
	}
	if coverFile != nil {
		defer coverFile.Close()
	}

	// 7. チームの指定があれば投稿権限を確かめる
	if !teamCanPost(c, teamID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "You are not allowed to post to this team"})
		return
	}

	// 8. SFSP へ音声を送ってスキャンを頼む（接続できない場合は 503、それ以外の失敗は 500）
	originalFilename := displayFilename(origName)
	sfspResp, sfspStatus, sfspBody, err := postFileToSFSP(c.Request.Context(), file, originalFilename, targetMusic)
	if err != nil {
		if sfspStatus == 0 {
			logger.Errorf("Error forwarding file to SFSP: %v", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "File scanning service is unavailable or request timed out"})
			return
		}
		logger.Errorf("SFSP upload failed: status=%d err=%v body=%s", sfspStatus, err, sfspBody)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to submit file for scanning"})
		return
	}
	logger.Infof("SFSP response: code=%d file_id=%s job_id=%s status=%s", sfspStatus, sfspResp.FileID, sfspResp.JobID, sfspResp.Status)
	sfspJobID, err := uuid.Parse(sfspResp.JobID)
	if err != nil {
		logger.Errorf("Invalid Job ID from SFSP. file_id=%s job_id=%q status=%s", sfspResp.FileID, sfspResp.JobID, sfspResp.Status)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Invalid Job ID from SFSP"})
		return
	}

	// 9. ジャケット画像を SFSP（music-cover）へ送る。ジャケットは任意なので、失敗しても曲のアップロードは続ける。
	var coverJobID interface{}
	var coverResp *SfspUploadResponse
	var coverJob uuid.UUID
	coverStatus := 0
	if coverFile != nil {
		jobID, resp, status, err := submitCover(c.Request.Context(), coverFile, coverName)
		if err != nil {
			logger.Errorf("Failed to submit cover image to SFSP (continuing without cover): %v", err)
		} else {
			coverJobID, coverResp, coverJob, coverStatus = jobID, resp, jobID, status
		}
	}

	// 10. 曲の ID を採番し、初期状態を決める。通常は scanning から始めるが、SFSP が 200 かつ status=clean を返した場合は
	// 既存のクリーンファイルとみなし、スキャン待ちを飛ばして processing から始める。
	musicID, err := generateRandomID()
	if err != nil {
		logger.Errorf("Error generating random ID: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate music ID"})
		return
	}
	status := StatusScanning
	processingDetails := "セキュリティスキャン待機中..."
	if isExistingCleanFile(sfspStatus, sfspResp) {
		status = StatusProcessing
		processingDetails = "セキュリティスキャン完了 (既存クリーンファイル)。変換待機中..."
	}

	// 11. 行を作る。team_id・artist が空なら NULL（team_id が NULL なら全体公開）。upload_bytes は音声の大きさ。
	_, err = db.Exec(context.Background(),
		`INSERT INTO public.music (id, uploader_id, title, artist, description, filename, status, sfsp_job_id, cover_sfsp_job_id, processing_details, team_id, upload_bytes)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		musicID, uploaderUUID, title, nullIfEmpty(artist), description, originalFilename, status, sfspJobID, coverJobID, processingDetails, nullIfEmpty(teamID), audioSize)
	if err != nil {
		logger.Errorf("Error creating initial music record: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create music record"})
		return
	}

	// 削除中・削除済みのアカウントからのアップロード（削除の前に認証を通り、削除の後に行を作った）なら、
	// 作った行を消して断る。元ファイルは SFSP の片付けが消す（accountdeletion パッケージの説明を参照）。
	if deleting, err := accountdeletion.IsDeleting(context.Background(), queue.RedisClient, uploaderUUID.String()); err != nil || deleting {
		if _, delErr := db.Exec(context.Background(), "DELETE FROM public.music WHERE id = $1", musicID); delErr != nil {
			logger.Errorf("[MusicID: %s] Failed to delete music record of deleted account: %v", musicID, delErr)
		}
		if err != nil {
			logger.Errorf("Redis error checking account deletion: %v", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Failed to verify account"})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "This account has been deleted"})
		return
	}

	// 12. 既存クリーンファイルの場合はスキャンが走らないので、完了イベントをこちらで作り直して積む。
	if status == StatusProcessing {
		republishClean(sfspResp, sfspJobID, originalFilename, targetMusic)
	}
	if coverResp != nil && isExistingCleanFile(coverStatus, coverResp) {
		republishClean(coverResp, coverJob, coverName, targetMusicCover)
	}

	c.JSON(http.StatusAccepted, gin.H{
		"message": "Music upload accepted",
		"musicId": musicID,
		"status":  status,
	})
}

// ------------------------------------------------------------------
// 参照
// ------------------------------------------------------------------

// listMusicHandler は GET /api/music（?q= でタイトルかアーティストの部分一致）を処理し、新しい順に最大 50 件返す。
// 公開済み（status = 'public'）だけを返す。?team= が無ければ全体公開（team_id IS NULL）のみ、
// ?team= があれば team-service で can_view を確かめたうえでそのチーム限定の曲を返す。
func listMusicHandler(c *gin.Context) {
	searchTerm := strings.TrimSpace(c.Query("q"))
	teamToken := strings.TrimSpace(c.Query("team"))
	if msg := validateText("q", searchTerm, maxQueryRunes); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	// 1. WHERE 句を組み立てる（値はすべてプレースホルダーで渡し、SQL インジェクションを防ぐ）
	whereConds := []string{"status = $1"}
	args := []interface{}{StatusPublic}
	if teamToken != "" {
		// team_id は VARCHAR(24)。それより長いトークンは存在しないので、team-service に問い合わせずに断る。
		if len(teamToken) > maxTeamIDLen || !teamCanView(c, teamToken) {
			c.JSON(http.StatusForbidden, gin.H{"error": "You are not allowed to view this team's music"})
			return
		}
		args = append(args, teamToken)
		whereConds = append(whereConds, "team_id = $"+strconv.Itoa(len(args)))
	} else {
		whereConds = append(whereConds, "team_id IS NULL")
	}
	// ?aurora=1 なら「ほかの鯖に見せる」印のあるものだけ（Aurora-Link が使う）
	if aurorashare.WantsOnlyShared(c.Query("aurora")) {
		whereConds = append(whereConds, "aurora_share")
	}
	if searchTerm != "" {
		// % と _ は文字そのものとして探す（LIKE の既定のエスケープ文字 \ でエスケープする）
		args = append(args, "%"+escapeLike(searchTerm)+"%")
		p := "$" + strconv.Itoa(len(args))
		whereConds = append(whereConds, "(title ILIKE "+p+" OR artist ILIKE "+p+")")
	}

	// 2. 検索を実行して結果を Music に詰める
	rows, err := db.Query(c.Request.Context(),
		"SELECT "+musicColumns+" FROM public.music WHERE "+strings.Join(whereConds, " AND ")+" ORDER BY created_at DESC LIMIT 50",
		args...)
	if err != nil {
		logger.Errorf("listMusicHandler: query failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database query failed"})
		return
	}
	defer rows.Close()
	list := []Music{}
	for rows.Next() {
		var m Music
		if err := scanMusic(rows, &m); err != nil {
			logger.Errorf("listMusicHandler: failed to scan row: %v", err)
			continue
		}
		// 失敗理由などの内部情報は一覧では見せない。
		m.ProcessingDetails = ""
		list = append(list, m)
	}
	if err := rows.Err(); err != nil {
		logger.Errorf("listMusicHandler: rows error: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database query failed"})
		return
	}
	c.JSON(http.StatusOK, list)
}

// musicDetailsHandler は GET /api/music/:id を処理する。認証は任意。
// 投稿者本人と管理者は状態にかかわらず見られ、processing_details と処理中の progress も返る。それ以外は status = 'public' のものだけで、
// team_id があればチームの can_view も要る。見せられない場合は存在を明かさないよう 404 を返す。
func musicDetailsHandler(c *gin.Context) {
	musicID := c.Param("id")
	if !isValidMusicID(musicID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
		return
	}

	var m Music
	err := scanMusic(db.QueryRow(c.Request.Context(), "SELECT "+musicColumns+" FROM public.music WHERE id = $1", musicID), &m)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			logger.Errorf("musicDetailsHandler: query failed for ID %s: %v", musicID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Database query failed"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
		return
	}

	// 呼び出し元の権限に応じて閲覧可否と返す項目を決める。
	userID, isAdmin := optionalUser(c)
	isOwner := userID != "" && strings.EqualFold(userID, m.UploaderID)
	if !isOwner && !isAdmin {
		if m.Status != StatusPublic || !teamCanView(c, m.TeamID) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
			return
		}
		// 失敗理由などの内部情報は投稿者以外に見せない。
		m.ProcessingDetails = ""
	} else {
		// 進み具合は投稿者と管理者にだけ返す（処理中のときだけ。Redis に読めなくても応答は失敗させない）。
		m.Progress = detailProgress(c.Request.Context(), m.ID, m.Status)
	}
	c.JSON(http.StatusOK, m)
}

// ------------------------------------------------------------------
// 更新・削除
// ------------------------------------------------------------------

// lookupForManage は曲の投稿者とジャケットを読み、呼び出し元が投稿者本人か管理者かを確かめる。
// 見つからない・権限が無い・DB エラーのときは応答して ok=false を返す。
func lookupForManage(c *gin.Context, musicID string) (coverPath string, ok bool) {
	if !isValidMusicID(musicID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
		return "", false
	}
	var uploaderID string
	err := db.QueryRow(c.Request.Context(), "SELECT uploader_id::text, COALESCE(cover_path, '') FROM public.music WHERE id = $1", musicID).Scan(&uploaderID, &coverPath)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
			return "", false
		}
		logger.Errorf("[MusicID: %s] Failed to look up music: %v", musicID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database query failed"})
		return "", false
	}
	if !canManage(c, uploaderID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "You are not allowed to modify this music"})
		return "", false
	}
	return coverPath, true
}

// updateMusicHandler は PUT /api/music/:id を処理する（投稿者・管理者）。multipart か urlencoded で
// title（必須）・artist・description・cover（任意。"thumbnail" の名前でも受ける）を受ける。
// 画像なしは 200、画像ありは SFSP（music-cover）へ送って 202 を返す（反映はスキャン完了後に coverWorker が行う）。
func updateMusicHandler(c *gin.Context) {
	musicID := c.Param("id")
	if _, ok := lookupForManage(c, musicID); !ok {
		return
	}

	// 1. 本文の大きさを制限してからフォームを解析する
	tooLarge := gin.H{"error": fmt.Sprintf("Cover image is too large. The maximum size is %d bytes.", maxImageUploadBytes)}
	if c.Request.ContentLength > maxImageUploadBytes+multipartOverhead {
		c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxImageUploadBytes+multipartOverhead)
	if strings.HasPrefix(c.ContentType(), "multipart/") {
		if err := c.Request.ParseMultipartForm(8 << 20); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid multipart form"})
			return
		}
		// メモリ上限を超えてディスクに退避された一時ファイルを、処理後に必ず削除する。
		defer func() {
			if c.Request.MultipartForm != nil {
				_ = c.Request.MultipartForm.RemoveAll()
			}
		}()
	} else if err := c.Request.ParseForm(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			c.JSON(http.StatusRequestEntityTooLarge, tooLarge)
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid form"})
		return
	}

	// 2. 文字の項目を確かめる（曲名は必須。フォームに無い artist・description は空で上書きされる）
	title := strings.TrimSpace(c.Request.FormValue("title"))
	artist := strings.TrimSpace(c.Request.FormValue("artist"))
	description := c.Request.FormValue("description")
	if msg := validateMusicText(title, artist, description); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	// 3. ジャケット画像があれば、DB を更新する前に大きさと形式を確かめる
	var coverFile multipart.File
	coverName := ""
	if c.Request.MultipartForm != nil {
		f, name, ok := openCoverField(c, "cover", "thumbnail")
		if !ok {
			return
		}
		if f != nil {
			defer f.Close()
			coverFile, coverName = f, name
		}
	}

	// 4. 曲名・アーティスト・説明を更新する
	tag, err := db.Exec(c.Request.Context(),
		"UPDATE public.music SET title = $1, artist = $2, description = $3, updated_at = NOW() WHERE id = $4",
		title, nullIfEmpty(artist), description, musicID)
	if err != nil {
		logger.Errorf("[MusicID: %s] Failed to update music: %v", musicID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update music"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Music not found"})
		return
	}
	if coverFile == nil {
		c.JSON(http.StatusOK, gin.H{"message": "Music updated successfully"})
		return
	}

	// 5. ジャケット画像を SFSP へ送り、返ってきたジョブ ID を記録する（coverWorker はこの ID で行を探す）
	jobID, resp, status, err := submitCover(c.Request.Context(), coverFile, coverName)
	if err != nil {
		logger.Errorf("[MusicID: %s] Error forwarding cover to SFSP: %v", musicID, err)
		if status == 0 {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "File scanning service is unavailable or request timed out"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to submit cover image for scanning"})
		return
	}
	if _, err := db.Exec(c.Request.Context(),
		"UPDATE public.music SET cover_sfsp_job_id = $1, updated_at = NOW() WHERE id = $2", jobID, musicID); err != nil {
		logger.Errorf("[MusicID: %s] Error updating cover SFSP job ID: %v", musicID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update music"})
		return
	}
	if isExistingCleanFile(status, resp) {
		republishClean(resp, jobID, coverName, targetMusicCover)
	}

	c.JSON(http.StatusAccepted, gin.H{
		"message": "Cover image upload accepted for scanning",
		"job_id":  jobID.String(),
		"status":  StatusScanning,
	})
}

// deleteMusicHandler は DELETE /api/music/:id を処理する（投稿者・管理者）。
// 行を消し、変換中なら止めてから MinIO の "<id>/" の下（HLS とジャケット）を消す。
func deleteMusicHandler(c *gin.Context) {
	musicID := c.Param("id")
	if _, ok := lookupForManage(c, musicID); !ok {
		return
	}

	// 1. 先に行を消し、変換ジョブが後から public に更新できないようにする
	// （ジョブを先に止めると、行の削除に失敗したときに processing のまま残り、イベントも Ack されてしまう）
	if _, err := db.Exec(context.Background(), "DELETE FROM public.music WHERE id = $1", musicID); err != nil {
		logger.Errorf("[MusicID: %s] Error deleting music record: %v", musicID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete music record"})
		return
	}

	// 2. 変換中なら止める（ジョブ側は行が消えたことを確かめて、上げたオブジェクトを片付ける）
	if cancelJob(musicID) {
		logger.Infof("[MusicID: %s] Cancelled in-progress conversion job for deletion", musicID)
	}

	// 3. MinIO の "<id>/" の下を全部消す（失敗してもログのみで、削除自体は成功として返す）
	if err := removeMusicObjects(context.Background(), musicID); err != nil {
		logger.Errorf("[MusicID: %s] Failed to delete objects from MinIO: %v", musicID, err)
	}

	c.JSON(http.StatusOK, gin.H{"message": "Music deleted successfully"})
}

// deleteCoverHandler は DELETE /api/music/:id/cover を処理する（投稿者・管理者）。
// ジャケット画像を MinIO から消して cover_path を NULL にする。
func deleteCoverHandler(c *gin.Context) {
	musicID := c.Param("id")
	coverPath, ok := lookupForManage(c, musicID)
	if !ok {
		return
	}

	// 先に cover_path を NULL にしてから画像を消す（消した画像を指したままにならないように）。
	// WHERE で cover_path も照合し、その間に差し替わった新しいジャケットは消さない。
	tag, err := db.Exec(c.Request.Context(),
		"UPDATE public.music SET cover_path = NULL, updated_at = NOW() WHERE id = $1 AND cover_path IS NOT DISTINCT FROM $2",
		musicID, nullIfEmpty(coverPath))
	if err != nil {
		logger.Errorf("[MusicID: %s] Failed to clear cover_path: %v", musicID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update music record"})
		return
	}
	if tag.RowsAffected() > 0 && coverPath != "" {
		removeCoverObject(context.Background(), musicID, coverPath)
	}

	c.JSON(http.StatusOK, gin.H{"message": "Cover deleted successfully"})
}
