// music-api は音楽のアップロードを受け付けて SFSP（ファイルスキャン）に送り、スキャン完了イベントを受けて
// 音声を HLS（AAC 64k / 128k / 256k）に変換して music バケットへ置くサービス。
// 動画（video-upload-api / video-worker）と違い、受け付け・変換・参照・更新・削除を 1 つのサービスにまとめている。
// 契約（名前・パス・列・JSON・環境変数・キュー名）は Docs/Music.md。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/atmosidea/shared/aurorashare"
	"github.com/atmosidea/shared/config"
	"github.com/atmosidea/shared/queue"
	"github.com/atmosidea/shared/ratelimit"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"go.uber.org/zap"
)

// 以下はプロセス全体で共有する設定値・接続。main で環境変数から初期化する。
var (
	// db は app-db（PostgreSQL）への接続プール。
	db *pgxpool.Pool
	// jwtSecret は JWT（HS256）の検証に使う共有鍵。
	jwtSecret []byte
	// uploadDir は変換ジョブの作業ディレクトリを作る親ディレクトリ（UPLOAD_DIR）。
	uploadDir string
	// sfspApiUrl / sfspApiKey は sfsp-api の URL と API キー。
	sfspApiUrl string
	sfspApiKey string
	// sfspCleanMinioClient / sfspCleanBucketName はスキャン済み（クリーン）ファイルを読む MinIO とそのバケット。
	sfspCleanMinioClient *minio.Client
	sfspCleanBucketName  string
	// musicMinioClient は HLS とジャケット画像の配信元になる music バケットの MinIO クライアント。
	musicMinioClient *minio.Client
	// maxMusicUploadBytes は音声ファイル本体の上限（MAX_MUSIC_UPLOAD_BYTES、既定 500 MiB）。
	maxMusicUploadBytes = int64(500 << 20)
	// maxImageUploadBytes はジャケット画像の上限（MAX_IMAGE_UPLOAD_BYTES、既定 10 MiB）。
	maxImageUploadBytes = int64(10 << 20)
	// ffmpegSem は同時に実行する音声の変換ジョブの数を MUSIC_FFMPEG_MAX_CONCURRENCY に制限する。
	ffmpegSem chan struct{}
	// ffmpegTimeout は ffmpeg 1 回の実行に許す最大時間（MUSIC_FFMPEG_TIMEOUT、既定 1h）。
	ffmpegTimeout = time.Hour
	// teamServiceURL はチームの権限を問い合わせる team-service のベース URL（末尾の / は除去済み）。
	teamServiceURL string
	logger         *zap.SugaredLogger
)

const (
	// musicBucketName は HLS とジャケット画像を置く MinIO のバケット。
	musicBucketName = "music"
	// multipartOverhead はファイル以外のフォーム（title / artist / description / team_id と境界）に許す余裕。
	multipartOverhead = 1 << 20
	// listenAddr は HTTP サーバーの待ち受けアドレス（nginx の upstream music_api）。
	listenAddr = ":8086"
)

// public.music.status に入る状態。scanning と processing 以外は終端状態として扱う。
const (
	// StatusScanning は SFSP のスキャン結果待ち。
	StatusScanning = "scanning"
	// StatusProcessing はスキャン済みで HLS 変換の待機中・実行中。
	StatusProcessing = "processing"
	// StatusPublic は変換が完了し公開済み。
	StatusPublic = "public"
	// StatusError は変換の失敗・音声が無いなどの処理の失敗。
	StatusError = "error"
	// StatusQuarantined はスキャンで malicious / suspicious と判定され隔離された状態。
	StatusQuarantined = "quarantined"
)

// generateRandomID は暗号論的乱数 5 バイトから 10 文字の 16 進文字列（music.id 用）を作る。
func generateRandomID() (string, error) {
	return randomHex(5)
}

// randomHex は暗号論的乱数 n バイトを 16 進文字列（2n 文字）にして返す。
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// isValidMusicID は ID が generateRandomID の形（16 進の小文字 10 文字）かを返す。
// MinIO の接頭辞 "<id>/" の削除に使うので、空や "/" を含む値を通さないためにも使う。
func isValidMusicID(id string) bool {
	if len(id) != 10 {
		return false
	}
	for _, r := range id {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// envInt64 は環境変数を int64 として読み、未設定・不正・0 以下なら警告を出して既定値を返す。
func envInt64(name string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		log.Printf("WARN: invalid %s=%q, using default %d", name, v, def)
		return def
	}
	return n
}

// envDuration は環境変数を time.Duration（例: "90m"）として読み、未設定・不正・0 以下なら警告を出して既定値を返す。
func envDuration(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("WARN: invalid %s=%q, using default %s", name, v, def)
		return def
	}
	return d
}

// musicSchemaSQL は public.music を作る SQL（Docs/Music.md 4 章、backend/datebase/app-db/init.sql と同じ定義）。
// 何度流してもよい。init.sql が流れていない既存の DB に備えて、起動時に上から順に流す。
var musicSchemaSQL = []string{
	`CREATE TABLE IF NOT EXISTS public.music (
		id VARCHAR(10) PRIMARY KEY,
		uploader_id UUID NOT NULL,
		title VARCHAR(255) NOT NULL,
		artist VARCHAR(255),
		description TEXT,
		filename VARCHAR(255) NOT NULL,
		playlist_path VARCHAR(255),
		cover_path VARCHAR(255),
		duration_seconds DOUBLE PRECISION,
		status VARCHAR(50) NOT NULL DEFAULT 'scanning',
		sfsp_job_id UUID,
		cover_sfsp_job_id UUID,
		processing_details TEXT,
		team_id VARCHAR(24),
		upload_bytes BIGINT NOT NULL DEFAULT 0,
		aurora_share BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL,
		updated_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_music_sfsp_job_id ON public.music(sfsp_job_id)`,
	`CREATE INDEX IF NOT EXISTS idx_music_cover_sfsp_job_id ON public.music(cover_sfsp_job_id)`,
	`CREATE INDEX IF NOT EXISTS idx_music_uploader_id ON public.music(uploader_id)`,
	// updated_at の自動更新。関数は init.sql と同じ定義（関数の無い古い DB にも備えて CREATE OR REPLACE）。
	`CREATE OR REPLACE FUNCTION update_updated_at_column()
	RETURNS TRIGGER AS $$
	BEGIN
		NEW.updated_at = CURRENT_TIMESTAMP;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql`,
	`DROP TRIGGER IF EXISTS trg_music_updated_at ON public.music`,
	`CREATE TRIGGER trg_music_updated_at
		BEFORE UPDATE ON public.music
		FOR EACH ROW
		EXECUTE FUNCTION update_updated_at_column()`,
	// sfsp-worker の後片付け（cleanupTableQuery）が status を読めるようにする。ロールが無い環境では何もしない。
	`DO $$
	BEGIN
		IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'sfsp_worker') THEN
			GRANT SELECT ON TABLE public.music TO sfsp_worker;
		END IF;
	END
	$$`,
}

// initMusicTable は public.music を（無ければ）作り、インデックス・トリガー・権限をそろえる。
func initMusicTable(ctx context.Context, pool *pgxpool.Pool) error {
	for _, stmt := range musicSchemaSQL {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("failed to initialize music table (%s): %w", firstLine(stmt), err)
		}
	}
	// 「ほかの鯖に見せる」印（aurora_share）の列。music の分だけ（ほかのテーブルはそれぞれのサービスが sharelink のあとに流す）。
	// 一覧・詳細はこの列を読むので、足せなければ起動しない
	if _, err := pool.Exec(ctx, aurorashare.MusicSchemaSQL); err != nil {
		return fmt.Errorf("failed to add music.aurora_share: %w", err)
	}
	logger.Info("Music table initialized successfully.")
	return nil
}

// firstLine はログ用に SQL の 1 行目だけを返す。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// newMinioClient は環境変数 <prefix>_ENDPOINT / _ACCESS_KEY_ID / _SECRET_ACCESS_KEY / _USE_SSL から MinIO クライアントを作る。
// 必須の値が欠けていれば起動を中止する。
func newMinioClient(prefix string) *minio.Client {
	endpoint := os.Getenv(prefix + "_ENDPOINT")
	accessKey := os.Getenv(prefix + "_ACCESS_KEY_ID")
	secretKey := os.Getenv(prefix + "_SECRET_ACCESS_KEY")
	useSSL := os.Getenv(prefix+"_USE_SSL") == "true"
	if endpoint == "" || accessKey == "" || secretKey == "" {
		logger.Fatalf("FATAL: Configuration for %s is incomplete. %s_ENDPOINT, %s_ACCESS_KEY_ID, and %s_SECRET_ACCESS_KEY must all be set.", prefix, prefix, prefix, prefix)
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		logger.Fatalf("Unable to create MinIO client (%s): %v", prefix, err)
	}
	return client
}

// recoverQueue は前回の異常終了で Ack されずに残ったイベントを本来のキューへ戻す。
func recoverQueue(ctx context.Context, q string) {
	if n, err := queue.RecoverProcessing(ctx, q); err != nil {
		logger.Errorf("Failed to recover unacknowledged events from %s: %v", queue.ProcessingQueueName(q), err)
	} else if n > 0 {
		logger.Warnf("Recovered %d unacknowledged event(s) back to %s", n, q)
	}
}

// main は設定を読み込み、DB・Redis・2 つの MinIO に接続したうえで、
// 2 つのスキャン完了キュー（音声・ジャケット）のワーカーを起動し、:8086 で HTTP API を提供する。
func main() {
	// 1. ロガーを初期化する
	zapLogger, err := zap.NewProduction()
	if err != nil {
		log.Fatalf("can't initialize zap logger: %v", err)
	}
	defer zapLogger.Sync()
	logger = zapLogger.Sugar()

	// 2. 環境変数から設定を読み込む（必須項目が欠けていれば起動を中止する）
	ctx := context.Background()
	databaseUrl := os.Getenv("DATABASE_URL")
	if databaseUrl == "" {
		logger.Fatal("DATABASE_URL environment variable is not set")
	}
	jwtSecret = []byte(os.Getenv("JWT_SECRET"))
	if len(jwtSecret) == 0 {
		logger.Fatal("JWT_SECRET environment variable is not set")
	}
	uploadDir = os.Getenv("UPLOAD_DIR")
	if uploadDir == "" {
		logger.Fatal("UPLOAD_DIR environment variable is not set")
	}
	sfspApiUrl = strings.TrimRight(os.Getenv("SFSP_API_URL"), "/")
	if sfspApiUrl == "" {
		logger.Fatal("SFSP_API_URL environment variable is not set")
	}
	sfspApiKey = os.Getenv("SFSP_API_KEY")
	if sfspApiKey == "" {
		logger.Warn("SFSP_API_KEY is not set; requests to sfsp-api will be rejected if it requires an API key")
	}
	teamServiceURL = os.Getenv("TEAM_SERVICE_URL")
	if teamServiceURL == "" {
		teamServiceURL = "http://team-service:8080"
	}
	teamServiceURL = strings.TrimRight(teamServiceURL, "/")
	sfspCleanBucketName = os.Getenv("SFSP_CLEAN_BUCKET_NAME")
	if sfspCleanBucketName == "" {
		sfspCleanBucketName = "clean-files"
	}

	// アップロード上限と ffmpeg の同時実行数・タイムアウトを決める。
	maxMusicUploadBytes = envInt64("MAX_MUSIC_UPLOAD_BYTES", 500<<20)
	maxImageUploadBytes = envInt64("MAX_IMAGE_UPLOAD_BYTES", 10<<20)
	ffmpegSem = make(chan struct{}, int(envInt64("MUSIC_FFMPEG_MAX_CONCURRENCY", 2)))
	ffmpegTimeout = envDuration("MUSIC_FFMPEG_TIMEOUT", time.Hour)
	logger.Infof("Limits: MAX_MUSIC_UPLOAD_BYTES=%d MAX_IMAGE_UPLOAD_BYTES=%d MUSIC_FFMPEG_MAX_CONCURRENCY=%d MUSIC_FFMPEG_TIMEOUT=%s",
		maxMusicUploadBytes, maxImageUploadBytes, cap(ffmpegSem), ffmpegTimeout)

	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		logger.Fatalf("Failed to create upload directory: %v", err)
	}

	// 共通設定（Redis 接続情報など）を読み込む。
	cfg, err := config.LoadConfig()
	if err != nil {
		logger.Fatalf("Failed to load configuration: %v", err)
	}

	// 3. DB に接続する（起動直後の DB 未準備に備え、最大 5 回再試行する）
	for i := 0; i < 5; i++ {
		db, err = pgxpool.New(ctx, databaseUrl)
		if err == nil {
			err = db.Ping(ctx)
			if err == nil {
				break
			}
			db.Close()
		}
		logger.Warnf("Failed to connect to database, retrying in 5 seconds... (%d/5)", i+1)
		time.Sleep(5 * time.Second)
	}
	if err != nil {
		logger.Fatalf("Failed to connect to database after multiple retries: %v", err)
	}
	defer db.Close()
	logger.Info("Successfully connected to PostgreSQL!")

	// 4. public.music を用意し、続けて保存量の列と分割アップロードの置き場所を用意する
	if err := initMusicTable(ctx, db); err != nil {
		logger.Fatalf("Failed to initialize database tables: %v", err)
	}
	initUploadGuard(ctx, maxMusicUploadBytes)

	// 5. Redis に接続する（イベントキュー・トークン失効リスト・アップロード制限に使う）
	if err := queue.ConnectRedis(cfg, logger); err != nil {
		logger.Fatalf("Failed to connect to Redis: %v", err)
	}

	// 6. clean-files を読む MinIO と、music バケットの MinIO のクライアントを作る
	sfspCleanMinioClient = newMinioClient("SFSP_CLEAN_MINIO")
	logger.Info("Successfully created SFSP Clean MinIO client!")
	musicMinioClient = newMinioClient("MUSIC_MINIO")
	logger.Info("Successfully created Music MinIO client!")

	// 7. 前回の異常終了で Ack されずに残ったイベントを戻してから、2 つのワーカーを起動する
	recoverQueue(ctx, queue.MusicCompletionQueue)
	recoverQueue(ctx, queue.MusicCoverCompletionQueue)
	go musicWorker(ctx)
	go coverWorker(ctx)

	// 8. ルーティングを設定して HTTP サーバーを起動する
	// ユーザーごとのアップロード制限（UPLOAD_LIMIT_*、未設定なら既定値）
	uploadLimits := ratelimit.LoadUploadLimitsFromEnv()
	logger.Infof("Per-user upload limits: %d/hour, %d/day, %d concurrent", uploadLimits.PerHour, uploadLimits.PerDay, uploadLimits.Concurrent)

	r := gin.Default()
	r.MaxMultipartMemory = 32 << 20

	api := r.Group("/api/music")
	{
		// 参照（認証は任意）
		api.GET("", listMusicHandler)
		api.GET("/:id", musicDetailsHandler)
		// アップロード（分割アップロードは Cloudflare の 100 MB 制限への対応）
		api.POST("/upload", authMiddleware(), uploadLimitMiddleware(uploadLimits), uploadHandler)
		registerChunkRoutes(api, "/upload/chunks", authMiddleware())
		// 更新・削除（投稿者・管理者）
		api.PUT("/:id", authMiddleware(), imageLimitMiddleware(), updateMusicHandler)
		api.DELETE("/:id", authMiddleware(), deleteMusicHandler)
		api.DELETE("/:id/cover", authMiddleware(), deleteCoverHandler)
	}

	logger.Infof("Music API starting on port %s", listenAddr)
	// DoS 対策：r.Run はタイムアウト無しで待ち続けるため、http.Server で上限を付ける。
	// ヘッダーをゆっくり送る接続・つないだまま放置する接続を切る（大きなアップロードを受けるので本文の読み取りは長めに許す）。
	// WriteTimeout は付けない（アップロード後の処理が長いと、応答を返す前に切れてしまうため）
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logger.Fatalf("Failed to run server: %v", err)
	}
}
