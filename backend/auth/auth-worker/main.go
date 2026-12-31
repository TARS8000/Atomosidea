package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// サービス全体で共有する接続・設定値。main() の起動時に環境変数から初期化される。
//   - dbAuth: auth-db（users テーブル）への接続プール
//   - dbApp: app-db（games / static_sites / videos / music）への接続プール。アカウント削除時に使う
//   - redisClient: JWT ブロックリストと OAuth ワンタイムコードの保存先
//   - minioClient*: プロフィール画像・ゲーム・静的サイト・動画・音楽それぞれの MinIO クライアント
//   - jwtSecret: JWT の HS256 署名鍵
//   - googleOauthConfig: Google OAuth2 設定（クライアント ID/シークレット未設定なら nil）
//   - appURL: フロントエンドの公開 URL（CORS の許可オリジンと Google のリダイレクト URL に使う）
//   - adminRegistrationCode: ローカル管理者アカウントの登録に必要なコード
//   - internalAPIKey: サービス間呼び出しで X-Internal-Key ヘッダーに載せるキー
//   - profileServiceURL / teamServiceURL: 各サービスのベース URL（末尾の / は除去済み）
//   - cookieSecure: APP_URL が https のとき true にし、Cookie に Secure 属性を付ける
//   - *BucketName: 各 MinIO バケット名
var (
	dbAuth                *pgxpool.Pool
	dbApp                 *pgxpool.Pool
	redisClient           *redis.Client
	minioClientProfile    *minio.Client
	minioClientGame       *minio.Client
	minioClientStaticSite *minio.Client
	minioClientVideo      *minio.Client // VIDEO_MINIO_* の認証情報が未設定の場合は nil
	minioClientMusic      *minio.Client // MUSIC_MINIO_* の認証情報が未設定の場合は nil
	jwtSecret             []byte
	googleOauthConfig     *oauth2.Config
	appURL                string
	adminRegistrationCode string
	internalAPIKey        string
	profileServiceURL     string
	teamServiceURL        string
	cookieSecure          bool
	profileBucketName     string = "user-profiles"
	gameBucketName        string = "games"
	staticSiteBucketName  string = "static-sites"
	videoBucketName       string = "videos"
	musicBucketName       string = "music"

	// internalHTTPClient はサービス間呼び出し（profile-service、team-service、Google）に使う。
	internalHTTPClient = &http.Client{Timeout: 15 * time.Second}
)

// OAuth の state Cookie、ワンタイムコード、管理者パスワードに関する定数。
// state Cookie の Path を /api/auth/google に限定し、Google ログイン関連のパスにだけ送られるようにしている。
const oauthStateCookieName = "oauthstate"
const oauthStateCookiePath = "/api/auth/google"
const oauthStateMaxAge = 10 * 60 // 秒
const oauthCodeKeyPrefix = "oauth_code:"
const oauthCodeTTL = 60 * time.Second

// errAccountDisabled は、ユーザーは存在するが status がログインを許可しない場合に返すエラー。
var errAccountDisabled = errors.New("account is disabled")

// isLoginAllowedStatus は users.status の値がログイン／トークン利用を許可されるかを返す。
// auth-db での値は 'active' / 'pending' / 'deleted_data'。'deleted_data'（および未知の値）のみ拒否する。
// 'pending' は旧バージョンで作成された行のために許可したままにしている。
func isLoginAllowedStatus(status string) bool {
	return status == "active" || status == "pending"
}

// randomURLToken は暗号学的乱数で n バイトを生成し、base64url（パディングなし）で返す。
func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// User 構造体（ID を uuid.UUID に設定）
// auth-db の users テーブルの1行のうち、ログイン処理で使う列を保持する。
// Username は Google ユーザーのデータ削除後に NULL になり得るため sql.NullString にしている。
type User struct {
	ID           uuid.UUID      `json:"id"`
	Username     sql.NullString `json:"username"`
	Email        string         `json:"email"`
	PasswordHash string         `json:"-"`
	IsAdmin      bool           `json:"is_admin"`
}

// authMiddleware は Authorization ヘッダーの Bearer トークン（JWT）を検証する Gin ミドルウェアを返す。
// 署名・有効期限の検証、ブロックリスト照合、users.status の確認を行い、
// 通過したらコンテキストに userID / userUUID / isAdmin / tokenString を格納する。
func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1. Authorization ヘッダーからトークン文字列を取り出す
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Authorization header is missing"})
			return
		}
		tokenString, found := strings.CutPrefix(authHeader, "Bearer ")
		if !found || tokenString == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
			return
		}

		// 2. 署名と有効期限を検証する（alg 差し替え攻撃を防ぐため HS256 のみ許可。exp の無いトークンは受け付けない）
		token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
			return jwtSecret, nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
			return
		}
		if claims, ok := token.Claims.(jwt.MapClaims); ok && token.Valid {
			// 3. トークンがブロックリストに登録されていないか確認する（Redis エラー時は拒否する Fail-Closed）
			// logoutHandler は "blocklist:<jti>" で登録するため、同じキーで照合する
			jti, _ := claims["jti"].(string)
			if jti == "" {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
				return
			}
			exists, err := redisClient.Exists(c.Request.Context(), fmt.Sprintf("blocklist:%s", jti)).Result()
			if err != nil {
				log.Printf("Redis error checking blocklist: %v", err)
				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify token"})
				return
			}
			if exists > 0 {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Token has been invalidated"})
				return
			}

			// 4. トークンからユーザー ID を取り出し UUID として解釈する
			// JWTからのID取得を文字列（UUID形式）として処理
			// 互換性のため sub → userID → user_id の順にクレームを探す
			var userIDStr string
			if idStr, ok := claims["sub"].(string); ok {
				userIDStr = idStr
			} else if idStr, ok := claims["userID"].(string); ok {
				userIDStr = idStr
			} else if idStr, ok := claims["user_id"].(string); ok {
				userIDStr = idStr
			} else {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid user ID in token"})
				return
			}

			parsedUUID, err := uuid.Parse(userIDStr)
			if err != nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid UUID format in token"})
				return
			}

			// 5. 削除済み・無効なアカウントのトークンと、ログアウト済みのセッションのトークンを拒否する（DB エラー時も拒否する Fail-Closed）
			// sid（セッション ID）は 2026-12 以降のトークンにだけある。古いトークンは有効期限まで今までどおり通す
			sessionID := uuid.Nil
			if rawSID, present := claims["sid"]; present {
				sidStr, ok := rawSID.(string)
				if !ok {
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
					return
				}
				sessionID, err = uuid.Parse(sidStr)
				if err != nil {
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
					return
				}
			}
			var status string
			var sessionAlive bool
			err = dbAuth.QueryRow(c.Request.Context(),
				`SELECT u.status, EXISTS (SELECT 1 FROM auth_sessions s WHERE s.id = $2 AND s.user_id = u.id
				                             AND s.expires_at > now() AND s.absolute_expires_at > now())
				   FROM users u WHERE u.id = $1`, parsedUUID, sessionID).Scan(&status, &sessionAlive)
			if err == pgx.ErrNoRows {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "User not found"})
				return
			}
			if err != nil {
				log.Printf("Database error checking user status: %v", err)
				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify token"})
				return
			}
			if !isLoginAllowedStatus(status) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Account is disabled"})
				return
			}
			if sessionID != uuid.Nil && !sessionAlive {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Session has ended"})
				return
			}
			if sessionID != uuid.Nil {
				c.Set("sessionID", sessionID)
			}

			// 6. 後続ハンドラ向けにユーザー情報をコンテキストへ格納する
			// isAdmin は DB ではなく JWT のクレームから取る（クレームがなければ false）
			isAdmin, ok := claims["isAdmin"].(bool)
			if !ok {
				isAdmin = false
			}
			c.Set("userID", parsedUUID.String()) // 文字列のUUIDとして格納
			c.Set("userUUID", parsedUUID)        // uuid.UUID型としても格納
			c.Set("isAdmin", isAdmin)
			c.Set("tokenString", tokenString)
			c.Next()
		} else {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		}
	}
}

// main は環境変数から設定を読み込み、Redis・PostgreSQL（auth-db / app-db）・MinIO に接続したうえで、
// /api/auth 以下のルートを登録して :8080 で HTTP サーバーを起動する。
func main() {
	// 今あるアカウントを ID 鯖へまとめて移す道具（id_migrate.go。Docs/AuroraLoginIdServer.md 4.3）
	if len(os.Args) > 1 && os.Args[1] == "id-migrate" {
		os.Exit(idMigrateMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	var err error
	// 1. 環境変数から設定値を読み込む（未設定のサービス URL は Docker Compose 内の既定値を使う）
	jwtSecret = []byte(os.Getenv("JWT_SECRET"))
	authDatabaseUrl := os.Getenv("DATABASE_URL")
	appDatabaseUrl := os.Getenv("APP_DATABASE_URL")
	appURL = os.Getenv("APP_URL")
	adminRegistrationCode = os.Getenv("ADMIN_REGISTRATION_CODE")
	redisAddr := os.Getenv("REDIS_ADDR")
	redisPassword := os.Getenv("REDIS_PASSWORD")
	redisDB := 0
	if v := os.Getenv("REDIS_DB"); v != "" {
		if n, convErr := strconv.Atoi(v); convErr == nil {
			redisDB = n
		} else {
			log.Printf("WARNING: invalid REDIS_DB %q, using 0", v)
		}
	}
	internalAPIKey = os.Getenv("INTERNAL_API_KEY")
	if internalAPIKey == "" && !idServer() {
		log.Println("WARNING: INTERNAL_API_KEY is not set; internal calls to profile-service / team-service will be rejected.")
	}
	profileServiceURL = strings.TrimRight(os.Getenv("PROFILE_SERVICE_URL"), "/")
	if profileServiceURL == "" {
		profileServiceURL = "http://profile-service:8084"
	}
	teamServiceURL = strings.TrimRight(os.Getenv("TEAM_SERVICE_URL"), "/")
	if teamServiceURL == "" {
		teamServiceURL = "http://team-service:8080"
	}
	cookieSecure = strings.HasPrefix(strings.ToLower(appURL), "https://")

	// 2. Redis クライアントを初期化する（起動順の差を吸収するため 5 秒間隔で最大 5 回試行）
	for i := 0; i < 5; i++ {
		// Redis が落ちているときに 1 リクエストが何秒も待たないよう、タイムアウトを短くする
		redisClient = redis.NewClient(&redis.Options{
			Addr: redisAddr, Password: redisPassword, DB: redisDB,
			DialTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, MaxRetries: 1,
		})
		_, err = redisClient.Ping(context.Background()).Result()
		if err == nil {
			break
		}
		log.Printf("Failed to connect to Redis, retrying in 5 seconds... (%d/5)", i+1)
		time.Sleep(5 * time.Second)
	}
	if err != nil {
		log.Fatalf("Unable to connect to Redis after multiple retries: %v", err)
	}
	log.Println("Successfully connected to Redis!")

	// 3. MinIO の接続情報を読み込む（動画用エンドポイントが未設定なら共通の MINIO_ENDPOINT を使う）
	minioEndpoint := os.Getenv("MINIO_ENDPOINT")
	profileMinioAccessKey := os.Getenv("PROFILE_MINIO_ACCESS_KEY_ID")
	profileMinioSecretKey := os.Getenv("PROFILE_MINIO_SECRET_ACCESS_KEY")
	gameMinioEndpoint := os.Getenv("GAME_MINIO_ENDPOINT")
	gameMinioAccessKey := os.Getenv("GAME_MINIO_ACCESS_KEY_ID")
	gameMinioSecretKey := os.Getenv("GAME_MINIO_SECRET_ACCESS_KEY")
	staticSiteMinioEndpoint := os.Getenv("STATIC_SITE_MINIO_ENDPOINT")
	staticSiteMinioAccessKey := os.Getenv("STATIC_SITE_MINIO_ACCESS_KEY_ID")
	staticSiteMinioSecretKey := os.Getenv("STATIC_SITE_MINIO_SECRET_ACCESS_KEY")
	videoMinioEndpoint := os.Getenv("VIDEO_MINIO_ENDPOINT")
	if videoMinioEndpoint == "" {
		videoMinioEndpoint = minioEndpoint
	}
	videoMinioAccessKey := os.Getenv("VIDEO_MINIO_ACCESS_KEY_ID")
	videoMinioSecretKey := os.Getenv("VIDEO_MINIO_SECRET_ACCESS_KEY")
	musicMinioEndpoint := os.Getenv("MUSIC_MINIO_ENDPOINT")
	if musicMinioEndpoint == "" {
		musicMinioEndpoint = minioEndpoint
	}
	musicMinioAccessKey := os.Getenv("MUSIC_MINIO_ACCESS_KEY_ID")
	musicMinioSecretKey := os.Getenv("MUSIC_MINIO_SECRET_ACCESS_KEY")
	minioUseSSL := os.Getenv("MINIO_USE_SSL") == "true"

	// 4. auth-db に接続する（5 秒間隔で最大 5 回試行）
	for i := 0; i < 5; i++ {
		dbAuth, err = pgxpool.New(context.Background(), authDatabaseUrl)
		if err == nil {
			err = dbAuth.Ping(context.Background())
			if err == nil {
				break
			}
		}
		log.Printf("Failed to connect to auth database, retrying in 5 seconds... (%d/5)", i+1)
		time.Sleep(5 * time.Second)
	}
	if err != nil {
		log.Fatalf("Unable to connect to auth database after multiple retries: %v", err)
	}
	defer dbAuth.Close()
	log.Println("Successfully connected to auth PostgreSQL!")

	// 5. app-db に接続する（5 秒間隔で最大 5 回試行）。ID 鯖は作品を持たないのでつながない（Docs/AuroraLoginIdServer.md 1.3）
	if idServer() {
		log.Println("INFO: ID_SERVER=true: no app-db, profile-service, team-service or MinIO (login-only server).")
	}
	for i := 0; i < 5 && !idServer(); i++ {
		dbApp, err = pgxpool.New(context.Background(), appDatabaseUrl)
		if err == nil {
			err = dbApp.Ping(context.Background())
			if err == nil {
				break
			}
		}
		log.Printf("Failed to connect to app database, retrying in 5 seconds... (%d/5)", i+1)
		time.Sleep(5 * time.Second)
	}
	if !idServer() {
		if err != nil {
			log.Fatalf("Unable to connect to app database after multiple retries: %v", err)
		}
		defer dbApp.Close()
		log.Println("Successfully connected to app PostgreSQL!")
	}

	// セッション・二段階認証などのテーブルを用意する（session.go）
	if err := ensureAuthSchema(context.Background()); err != nil {
		log.Fatalf("Unable to prepare auth tables: %v", err)
	}
	go cleanupExpiredSessions(context.Background())
	// 共通ログイン（Aurora-Link）の設定。オンなのに鍵が足りなければ起動しない
	if err := loadAuroraConfig(); err != nil {
		log.Fatalf("Aurora-Link login: %v", err)
	}
	go cleanupAurora(context.Background())
	go watchAuroraHomes(context.Background())
	go runAuroraMoves(context.Background())
	startAuroraPeerServer()
	if !mfaAvailable() {
		log.Println("WARNING: MFA_ENCRYPTION_KEY is not set (or shorter than 32 chars); two-factor authentication is disabled.")
	}
	if adminOnlyMode() {
		log.Println("INFO: LOCAL_LOGIN_MODE=admin_only: only admins and rescued accounts can log in with a password; general users log in via Aurora-Link.")
		if localRegistrationEnabled() {
			log.Println("WARNING: LOCAL_REGISTRATION_ENABLED=true is ignored because LOCAL_LOGIN_MODE=admin_only.")
		}
		revokeAdminOnlySessions(context.Background())
	} else if localRegistrationEnabled() {
		log.Println("INFO: local (username + password) registration is enabled for everyone.")
	}
	if d := auroraDefaultHome(); d != "" && !nodeIDRe.MatchString(d) {
		log.Printf("WARNING: AURORA_LOGIN_DEFAULT_HOME is not a node ID; it matches no home server")
	}
	if adminRegistrationDisabled() {
		log.Println("INFO: ADMIN_REGISTRATION_DISABLED=true: admin registration is closed.")
	}

	// 6. 用途別の MinIO クライアントを初期化する（ID 鯖は使わない）
	// プロフィール画像用（minio.New は接続確認をしないため、ここで失敗するのは設定不備の場合）
	if !idServer() {
		initMinIOClients(minioEndpoint, profileMinioAccessKey, profileMinioSecretKey, gameMinioEndpoint, gameMinioAccessKey, gameMinioSecretKey,
			staticSiteMinioEndpoint, staticSiteMinioAccessKey, staticSiteMinioSecretKey, videoMinioEndpoint, videoMinioAccessKey, videoMinioSecretKey,
			musicMinioEndpoint, musicMinioAccessKey, musicMinioSecretKey, minioUseSSL)
	}

	startHTTP()
}

// initMinIOClients は作品鯖の MinIO クライアントを作る（minio.New は接続確認をしないので、失敗するのは設定不備のとき）。
func initMinIOClients(minioEndpoint, profileMinioAccessKey, profileMinioSecretKey, gameMinioEndpoint, gameMinioAccessKey, gameMinioSecretKey,
	staticSiteMinioEndpoint, staticSiteMinioAccessKey, staticSiteMinioSecretKey, videoMinioEndpoint, videoMinioAccessKey, videoMinioSecretKey,
	musicMinioEndpoint, musicMinioAccessKey, musicMinioSecretKey string, minioUseSSL bool) {
	var err error
	minioClientProfile, err = minio.New(minioEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(profileMinioAccessKey, profileMinioSecretKey, ""),
		Secure: minioUseSSL,
	})
	if err != nil {
		log.Fatalf("Unable to connect to profile MinIO: %v", err)
	}

	// ゲーム用
	minioClientGame, err = minio.New(gameMinioEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(gameMinioAccessKey, gameMinioSecretKey, ""),
		Secure: minioUseSSL,
	})
	if err != nil {
		log.Fatalf("Unable to connect to game MinIO: %v", err)
	}

	// 静的サイト用
	minioClientStaticSite, err = minio.New(staticSiteMinioEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(staticSiteMinioAccessKey, staticSiteMinioSecretKey, ""),
		Secure: minioUseSSL,
	})
	if err != nil {
		log.Fatalf("Unable to connect to static site MinIO: %v", err)
	}

	// 動画用（HLS とサムネイル）。アカウント削除時に使う。認証情報がなければ作成せず nil のままにする
	if videoMinioAccessKey != "" && videoMinioSecretKey != "" && videoMinioEndpoint != "" {
		minioClientVideo, err = minio.New(videoMinioEndpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(videoMinioAccessKey, videoMinioSecretKey, ""),
			Secure: minioUseSSL,
		})
		if err != nil {
			log.Fatalf("Unable to connect to video MinIO: %v", err)
		}
	} else {
		log.Println("WARNING: VIDEO_MINIO_ACCESS_KEY_ID / VIDEO_MINIO_SECRET_ACCESS_KEY not set; video objects will not be deleted on account deletion.")
	}

	// 音楽用（HLS とジャケット画像）。アカウント削除時に使う。認証情報がなければ作成せず nil のままにする
	if musicMinioAccessKey != "" && musicMinioSecretKey != "" && musicMinioEndpoint != "" {
		minioClientMusic, err = minio.New(musicMinioEndpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(musicMinioAccessKey, musicMinioSecretKey, ""),
			Secure: minioUseSSL,
		})
		if err != nil {
			log.Fatalf("Unable to connect to music MinIO: %v", err)
		}
	} else {
		log.Println("WARNING: MUSIC_MINIO_ACCESS_KEY_ID / MUSIC_MINIO_SECRET_ACCESS_KEY not set; music objects will not be deleted on account deletion.")
	}
}

// startHTTP はルートを登録して HTTP サーバーを起動する（戻らない）。
func startHTTP() {

	// 7. Gin ルーターを作成し、CORS は APP_URL のオリジンのみ許可する
	r := gin.Default()
	config := cors.DefaultConfig()
	config.AllowOrigins = []string{appURL}
	config.AllowMethods = []string{"GET", "POST", "OPTIONS", "DELETE"}
	config.AllowHeaders = []string{"Origin", "Content-Type", "Authorization"}
	r.Use(cors.New(config))
	// 認証の API は小さな JSON しか受け取らないので、本文は 64KiB までにする（大きな本文でメモリを使わせない）
	r.Use(func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
		}
		c.Next()
	})

	// 8. /api/auth 以下のルートを登録する（logout と /me は認証必須）
	authRoutes := r.Group("/api/auth")
	{
		authRoutes.GET("/config", configHandler)
		authRoutes.POST("/register", registerHandler)
		authRoutes.POST("/login", loginHandler)
		authRoutes.POST("/login/mfa", loginMFAHandler)
		authRoutes.POST("/refresh", refreshHandler)
		// ログアウトはアクセストークンが切れていても、更新用 Cookie だけでできるようにする
		authRoutes.POST("/logout", logoutHandler)
		authRoutes.POST("/oauth/exchange", oauthExchangeHandler)

		// Google のクライアント ID とシークレットが両方設定されている場合のみ Google ログインを有効にする
		googleClientID := os.Getenv("GOOGLE_CLIENT_ID")
		googleClientSecret := os.Getenv("GOOGLE_CLIENT_SECRET")
		if googleClientID != "" && googleClientSecret != "" && adminOnlyMode() {
			// admin_only の作品鯖は Google の口を作らない（設定任せにしない。Docs/AuroraLoginIdServer.md 1.2）
			log.Println("WARNING: LOCAL_LOGIN_MODE=admin_only: Google OAuth2 is disabled even though GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET are set.")
		} else if googleClientID != "" && googleClientSecret != "" {
			googleOauthConfig = &oauth2.Config{
				RedirectURL:  fmt.Sprintf("%s/api/auth/google/callback", appURL),
				ClientID:     googleClientID,
				ClientSecret: googleClientSecret,
				Scopes: []string{
					"https://www.googleapis.com/auth/userinfo.email",
					"https://www.googleapis.com/auth/userinfo.profile",
				},
				Endpoint: google.Endpoint,
			}
			authRoutes.GET("/google/login", googleLoginHandler)
			authRoutes.GET("/google/callback", googleCallbackHandler)
			log.Println("INFO: Google OAuth2 has been enabled.")
		} else {
			log.Println("WARNING: Google OAuth2 is disabled.")
		}
		authRoutes.GET("/me", authMiddleware(), getMeHandler)
		// 閉鎖の予告と、入れなくなったときの連絡先（ログインしていなくても読める。aurora_closing.go）
		authRoutes.GET("/site-notice", siteNoticeHandler)
		authRoutes.PUT("/admin/site/contact", authMiddleware(), adminSiteContactHandler)
		authRoutes.DELETE("/me", authMiddleware(), deleteAccountHandler)

		// パスワード・二段階認証・ログイン中の端末（account.go / mfa.go / session.go）
		authRoutes.POST("/password", authMiddleware(), changePasswordHandler)
		authRoutes.GET("/mfa", authMiddleware(), mfaStatusHandler)
		authRoutes.POST("/mfa/setup", authMiddleware(), mfaSetupHandler)
		authRoutes.POST("/mfa/enable", authMiddleware(), mfaEnableHandler)
		authRoutes.POST("/mfa/disable", authMiddleware(), mfaDisableHandler)
		authRoutes.POST("/mfa/recovery-codes", authMiddleware(), mfaRecoveryCodesHandler)
		authRoutes.GET("/sessions", authMiddleware(), listSessionsHandler)
		authRoutes.DELETE("/sessions/:id", authMiddleware(), deleteSessionHandler)
		authRoutes.POST("/sessions/revoke-others", authMiddleware(), revokeOtherSessionsHandler)
		authRoutes.POST("/admin/temp-password", authMiddleware(), adminTempPasswordHandler)

		// 共通ログイン（Aurora-Link。aurora*.go）。AURORA_LOGIN_ENABLED が false でも口はあり、使えないと答える
		authRoutes.GET("/aurora/homes", homesHandler)
		authRoutes.POST("/aurora/start", startHandler)
		authRoutes.POST("/aurora/poll", pollHandler)
		authRoutes.POST("/aurora/cancel", cancelHandler)
		authRoutes.POST("/aurora/approve/lookup", authMiddleware(), approveLookupHandler)
		authRoutes.POST("/aurora/approve", authMiddleware(), approveHandler)
		// ID 鯖のログイン画面へ飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5）：continue は ID 鯖、finish は作品鯖
		authRoutes.POST("/aurora/continue", authMiddleware(), continueHandler)
		authRoutes.POST("/aurora/finish", finishHandler)
		authRoutes.GET("/aurora/grants", authMiddleware(), listGrantsHandler)
		// 表示名（Docs/AuroraLoginIdServer.md 1.6）：ID 鯖での変更と、管理者の札（D-2）
		authRoutes.PUT("/display-name", authMiddleware(), displayNameHandler)
		authRoutes.GET("/admins", adminIDsHandler)
		// ID 鯖のトップの作品鯖の一覧（Docs/AuroraLoginIdServer.md 1.4。ID 鯖でないときは空）
		authRoutes.GET("/aurora/sites", authMiddleware(), idSitesHandler)
		authRoutes.DELETE("/aurora/grants/:id", authMiddleware(), revokeGrantHandler)
		// 引っ越し（Docs/AuroraLoginMove.md 4 章）
		authRoutes.GET("/aurora/move", authMiddleware(), moveStatusHandler)
		authRoutes.POST("/aurora/move/start", authMiddleware(), moveStartHandler)
		authRoutes.POST("/aurora/move/poll", authMiddleware(), movePollHandler)
		authRoutes.POST("/aurora/move/in/cancel", authMiddleware(), cancelMoveInHandler)
		authRoutes.POST("/aurora/move/out/cancel", authMiddleware(), cancelMoveOutHandler)
		authRoutes.POST("/aurora/relinked/seen", authMiddleware(), relinkedSeenHandler)
		// ホームを増やす（Docs/AuroraLoginMultiHome.md 3 章。鯖A・鯖C）
		authRoutes.GET("/aurora/home-link", authMiddleware(), homeLinkStatusHandler)
		authRoutes.POST("/aurora/home-link/start", authMiddleware(), homeLinkStartHandler)
		authRoutes.POST("/aurora/home-link/poll", authMiddleware(), homeLinkPollHandler)
		authRoutes.POST("/aurora/home-link/cancel", authMiddleware(), homeLinkCancelHandler)
		authRoutes.POST("/aurora/home-link/seen", authMiddleware(), homeLinkSeenHandler)
		authRoutes.GET("/aurora/home-link/leave", authMiddleware(), homeLeaveCheckHandler)
		authRoutes.POST("/aurora/home-link/leave", authMiddleware(), homeLeaveHandler)
		authRoutes.POST("/aurora/home-link/end", authMiddleware(), homeEndHandler)
		authRoutes.GET("/aurora/account-homes", authMiddleware(), accountHomesHandler)
		authRoutes.POST("/aurora/account-homes/seen", authMiddleware(), accountHomesSeenHandler)
		authRoutes.GET("/aurora/choice", authMiddleware(), choiceGetHandler)
		authRoutes.POST("/aurora/choice", authMiddleware(), choicePostHandler)
		authRoutes.POST("/aurora/choice/later", authMiddleware(), choiceLaterHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/undo-relink", authMiddleware(), adminAuroraUndoRelinkHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/rechoose", authMiddleware(), adminAuroraRechooseHandler)
		authRoutes.GET("/admin/aurora/moves", authMiddleware(), adminMovesHandler)
		authRoutes.POST("/admin/aurora/moves/:id/cancel", authMiddleware(), adminCancelMoveHandler)
		authRoutes.GET("/admin/aurora/move-blocks", authMiddleware(), adminMoveBlocksHandler)
		authRoutes.POST("/admin/aurora/move-blocks/:id/relink", authMiddleware(), adminRelinkMoveBlockHandler)
		authRoutes.GET("/admin/aurora/home-links", authMiddleware(), adminHomeLinksHandler)
		authRoutes.POST("/admin/aurora/home-links/:id/cancel", authMiddleware(), adminCancelHomeLinkHandler)
		authRoutes.GET("/admin/aurora/info", authMiddleware(), adminAuroraInfoHandler)
		authRoutes.GET("/admin/aurora/closing", authMiddleware(), adminClosingGetHandler)
		authRoutes.PUT("/admin/aurora/closing", authMiddleware(), adminClosingSetHandler)
		authRoutes.DELETE("/admin/aurora/closing", authMiddleware(), adminClosingDeleteHandler)
		authRoutes.GET("/admin/aurora/accounts", authMiddleware(), adminAuroraAccountsHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/suspend", authMiddleware(), adminAuroraSuspendHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/resume", authMiddleware(), adminAuroraResumeHandler)
		authRoutes.DELETE("/admin/aurora/accounts/:id", authMiddleware(), adminAuroraDeleteHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/homes/cut", authMiddleware(), adminAuroraHomeCutHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/homes/restore", authMiddleware(), adminAuroraHomeRestoreHandler)
		authRoutes.GET("/admin/aurora/homes/:node/added", authMiddleware(), adminAuroraAddedViaHandler)
		authRoutes.POST("/admin/aurora/accounts/:id/rescue", authMiddleware(), adminAuroraRescueHandler)
		authRoutes.POST("/admin/aurora/watch/restart", authMiddleware(), adminAuroraWatchRestartHandler)
		authRoutes.POST("/admin/aurora/homes/:node/block", authMiddleware(), adminAuroraHomeBlockHandler(true))
		authRoutes.POST("/admin/aurora/homes/:node/unblock", authMiddleware(), adminAuroraHomeBlockHandler(false))
		authRoutes.GET("/admin/aurora/keys", authMiddleware(), adminAuroraKeysHandler)
		authRoutes.POST("/admin/aurora/keys/:node/accept", authMiddleware(), adminAuroraAcceptKeyHandler)
		authRoutes.GET("/admin/aurora/audit", authMiddleware(), adminAuroraAuditHandler)
		// バックアップの記録（backup.go。Docs/AuroraLoginMove.md 3.6）
		authRoutes.GET("/admin/backup", authMiddleware(), adminBackupHandler)
	}

	// 9. HTTP サーバーを起動する
	listen := os.Getenv("AUTH_LISTEN")
	if listen == "" {
		listen = ":8080"
	}
	log.Printf("INFO: Auth service starting on %s", listen)
	// DoS 対策：r.Run はタイムアウト無しで待ち続けるため、http.Server で上限を付ける。
	// ヘッダーをゆっくり送る接続・つないだまま放置する接続を切る（本文は画像程度までなので読み取りは短め）。
	// WriteTimeout は付けない（アップロード後の処理が長いと、応答を返す前に切れてしまうため）
	srv := &http.Server{
		Addr:              listen,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("Failed to run server: %v", err)
	}
}

// logoutHandler は POST /api/auth/logout を処理する（ログイン不要）。
// 更新用 Cookie があればそのセッションを消し、Authorization のトークンが正しければその jti もブロックリストに入れる。
// どちらも無くても 200 を返す（ログアウトは失敗させない）。
func logoutHandler(c *gin.Context) {
	ctx := c.Request.Context()
	if raw, err := c.Cookie(refreshCookieName); err == nil && raw != "" {
		if sid, secret, ok := splitRefreshToken(raw); ok {
			// 本人の Cookie であることを確かめてから消す（セッション ID だけで他人を消せないように）
			var hash []byte
			if err := dbAuth.QueryRow(ctx, "SELECT token_hash FROM auth_sessions WHERE id = $1", sid).Scan(&hash); err == nil &&
				subtle.ConstantTimeCompare(hash, hashSecret(secret)) == 1 {
				if _, err := revokeSessions(ctx, "id = $1", sid); err != nil {
					log.Printf("WARN: logout revoke session: %v", err)
				}
			}
		}
	}
	clearRefreshCookie(c)

	if tokenString := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "); tokenString != "" {
		token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
			return jwtSecret, nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
		if err == nil && token.Valid {
			if claims, ok := token.Claims.(jwt.MapClaims); ok {
				jti, _ := claims["jti"].(string)
				exp, _ := claims["exp"].(float64)
				blocklistJTI(ctx, jti, time.Unix(int64(exp), 0))
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"message": "Successfully logged out"})
}

// googleUserInfo は https://www.googleapis.com/oauth2/v2/userinfo のレスポンスのうち、このサービスで使う項目だけを持つ。
// VerifiedEmail はレスポンスに含まれない場合と false を区別するためポインタにしている。
type googleUserInfo struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	VerifiedEmail *bool  `json:"verified_email"`
	Name          string `json:"name"` // Google アカウントの設定名 (氏名)
}

// setOAuthStateCookie は OAuth の state を保持する HttpOnly Cookie を設定する。
// maxAge に負の値を渡すと Cookie を削除する。
func setOAuthStateCookie(c *gin.Context, value string, maxAge int) {
	// Domain は指定しない（host-only Cookie）。Google からのトップレベル GET で送られるよう SameSite=Lax。
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    value,
		Path:     oauthStateCookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   cookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

// googleCallbackHandler は GET /api/auth/google/callback を処理する。
// state を検証して Google ユーザー情報を取得し、ユーザーを検索または新規作成して JWT を発行する。
// JWT は直接渡さず、Redis に保存したワンタイムコードを付けて /login/success へリダイレクトする。
// エラー時は /login?error=... へリダイレクトする。
func googleCallbackHandler(c *gin.Context) {
	// 1. state Cookie とクエリの state を照合する（CSRF 対策）
	oauthState, _ := c.Cookie(oauthStateCookieName)
	// state は一度きり: 照合の成否にかかわらず Cookie を削除する
	setOAuthStateCookie(c, "", -1)

	queryState := c.Query("state")
	if oauthState == "" || queryState == "" || subtle.ConstantTimeCompare([]byte(queryState), []byte(oauthState)) != 1 {
		log.Println("WARN: OAuth state mismatch or missing")
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=state_mismatch")
		return
	}

	// 2. 認可コードを Google のトークンに交換し、ユーザー情報を取得する
	code := c.Query("code")
	if code == "" {
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=google_error")
		return
	}

	googleUser, err := getGoogleUserData(c.Request.Context(), code)
	if err != nil {
		log.Printf("WARN: Failed to get Google user data: %v", err)
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=google_error")
		return
	}
	log.Printf("DEBUG: Google user data received - ID: %s", googleUser.ID)

	// 3. Google のユーザー ID（provider_id）で既存ユーザーを検索する
	var user User
	var status string
	err = dbAuth.QueryRow(context.Background(),
		"SELECT id, username, is_admin, status FROM users WHERE provider = 'google' AND provider_id = $1", googleUser.ID).Scan(&user.ID, &user.Username, &user.IsAdmin, &status)

	if err == nil && status == "deleted_data" && idServer() {
		// ID 鯖では、消した Google のアカウントを同じ Google のアカウントで作り直せる（新しいアカウント・新しい UUID。
		// 消した前のアカウントや、作品鯖の前のアカウントにはつながらない。Docs/AuroraLoginIdServer.md 11 章の 3-2）。
		// 消した行から Google の ID とメールを外し（前の版で消した行も）、知らない人として扱う
		if err := releaseDeletedGoogle(context.Background(), user.ID); err != nil {
			log.Printf("ERROR: Failed to release a deleted Google account %s: %v", user.ID, err)
			c.Redirect(http.StatusTemporaryRedirect, "/login?error=db_error")
			return
		}
		log.Printf("INFO: deleted Google account %s released for re-creation (ID server)", user.ID)
		err = pgx.ErrNoRows
	}
	if err == pgx.ErrNoRows && !googleCreateAccounts() {
		// 知らない Google の人は作らない（ID 鯖で、移し終わるまで。Docs/AuroraLoginIdServer.md 4.3 の 2）
		log.Printf("INFO: Google login of an unknown account refused (GOOGLE_CREATE_ACCOUNTS=false)")
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=no_new_accounts")
		return
	}
	if err == pgx.ErrNoRows {
		// 3a. 未登録なら新規ユーザーを作成する
		log.Printf("DEBUG: User not found in DB, attempting to create new user for Google ID: %s", googleUser.ID)

		// Googleユーザー新規作成時に UUID v7 を採番
		newID, err := uuid.NewV7()
		if err != nil {
			log.Printf("ERROR: Failed to generate UUIDv7 for Google user: %v", err)
			c.Redirect(http.StatusTemporaryRedirect, "/login?error=creation_failed")
			return
		}

		// 初期ユーザー名は Google ID の先頭 8 文字から "user_xxxxxxxx" の形で作る
		idPrefix := googleUser.ID
		if len(idPrefix) > 8 {
			idPrefix = idPrefix[:8]
		}
		defaultUsername := fmt.Sprintf("user_%s", idPrefix)
		// google_name カラムに Googleの Name を INSERT
		err = dbAuth.QueryRow(context.Background(),
			"INSERT INTO users (id, email, provider, provider_id, username, google_name, status) VALUES ($1, $2, 'google', $3, $4, $5, 'active') RETURNING id, username, is_admin",
			newID, googleUser.Email, googleUser.ID, defaultUsername, googleUser.Name).Scan(&user.ID, &user.Username, &user.IsAdmin)

		if err != nil {
			log.Printf("ERROR: Failed to create new Google user: %v", err)
			c.Redirect(http.StatusTemporaryRedirect, "/login?error=creation_failed")
			return
		}
		log.Printf("DEBUG: New Google user created with ID: %s, Username: %s", user.ID.String(), user.Username.String)

		// profile-service へ初期プロフィールの自動作成リクエストを送信
		// ログインのリダイレクトを待たせないよう非同期で行う。リクエスト終了後も続くため独立したコンテキストを使う
		go func(userIDStr, username string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := createProfile(ctx, userIDStr, username); err != nil {
				log.Printf("ERROR: Failed to create profile for user %s: %v", userIDStr, err)
				return
			}
			log.Printf("DEBUG: Successfully triggered profile creation for user %s", userIDStr)
		}(user.ID.String(), user.Username.String)

	} else if err != nil {
		log.Printf("ERROR: Database error during Google user lookup: %v", err)
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=db_error")
		return
	} else {
		// 3b. 既存ユーザーなら status を確認し、削除済み・無効なアカウントは拒否する
		if !isLoginAllowedStatus(status) {
			log.Printf("WARN: Rejected Google login for disabled account %s (status=%s)", user.ID.String(), status)
			c.Redirect(http.StatusTemporaryRedirect, "/login?error=account_disabled")
			return
		}
		log.Printf("DEBUG: Existing Google user found with ID: %s, Username: %s", user.ID.String(), user.Username.String)
		// 既存ユーザーの Google 名が変更されている可能性を考慮し更新
		_, updateErr := dbAuth.Exec(context.Background(),
			"UPDATE users SET google_name = $1 WHERE id = $2", googleUser.Name, user.ID)
		if updateErr != nil {
			log.Printf("WARNING: Failed to update google_name for user %s: %v", user.ID.String(), updateErr)
		}
	}

	// 4. ワンタイムコードを発行してフロントエンドへリダイレクトする
	// トークンを URL に載せず、60 秒・1 回限りのコードを Redis に保存してコードだけを渡す（中身はユーザー ID）。
	// フロントエンドが POST /api/auth/oauth/exchange で交換したときに、セッションを作ってトークンを出す。
	oneTimeCode, err := randomURLToken(32)
	if err != nil {
		log.Printf("ERROR: Failed to generate one-time code: %v", err)
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=jwt_failed")
		return
	}
	if err := redisClient.Set(c.Request.Context(), oauthCodeKeyPrefix+oneTimeCode, user.ID.String(), oauthCodeTTL).Err(); err != nil {
		log.Printf("ERROR: Failed to store one-time code: %v", err)
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=jwt_failed")
		return
	}
	log.Printf("DEBUG: One-time login code issued for user %s", user.ID.String())

	c.Redirect(http.StatusTemporaryRedirect, "/login/success?code="+oneTimeCode)
}

// oauthExchangeHandler: POST /api/auth/oauth/exchange {"code"} → 200 {"token"}（更新用 Cookie も付ける）
// コードは GETDEL で取り出すため 1 回しか使えない。
func oauthExchangeHandler(c *gin.Context) {
	if adminOnlyMode() {
		c.JSON(http.StatusForbidden, gin.H{"error": adminOnlyMsg, "code": "admin_only"})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	// 空や過度に長いコードは Redis に問い合わせる前に弾く
	if err := c.ShouldBindJSON(&req); err != nil || req.Code == "" || len(req.Code) > 128 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "code is required"})
		return
	}

	idStr, err := redisClient.GetDel(c.Request.Context(), oauthCodeKeyPrefix+req.Code).Result()
	if err == redis.Nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired code"})
		return
	}
	if err != nil {
		log.Printf("Redis error exchanging one-time code: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to exchange code"})
		return
	}
	userID, err := uuid.Parse(idStr)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired code"})
		return
	}
	var (
		username  sql.NullString
		isAdmin   bool
		status    string
		createdAt time.Time
	)
	err = dbAuth.QueryRow(c.Request.Context(), "SELECT username, COALESCE(is_admin, FALSE), status, created_at FROM users WHERE id = $1", userID).
		Scan(&username, &isAdmin, &status, &createdAt)
	if err != nil || !isLoginAllowedStatus(status) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired code"})
		return
	}
	respondWithLogin(c, http.StatusOK, sessionUser{ID: userID, Username: username.String, IsAdmin: isAdmin, CreatedAt: createdAt}, nil)
}

// googleLoginHandler は GET /api/auth/google/login を処理する。
// ランダムな state を生成して Cookie に保存し、Google の認可画面へリダイレクトする。
func googleLoginHandler(c *gin.Context) {
	state, err := randomURLToken(32)
	if err != nil {
		log.Printf("ERROR: Failed to generate OAuth state: %v", err)
		c.Redirect(http.StatusTemporaryRedirect, "/login?error=google_error")
		return
	}
	setOAuthStateCookie(c, state, oauthStateMaxAge)
	c.Redirect(http.StatusTemporaryRedirect, googleOauthConfig.AuthCodeURL(state))
}

// callInternal は X-Internal-Key ヘッダーを付けて他の内部サービスへリクエストを送る。
// 2xx 以外のレスポンスはエラーとして返す（レスポンス本文の先頭 1KB をエラーメッセージに含める）。
func callInternal(ctx context.Context, method, url string, body []byte) error {
	return callInternalJSON(ctx, method, url, body, nil)
}

// callInternalJSON は callInternal と同じく呼び、out が nil でなければ 2xx の本文（JSON。64 KiB まで）を out に読む。
func callInternalJSON(ctx context.Context, method, url string, body []byte, out any) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if internalAPIKey != "" {
		req.Header.Set("X-Internal-Key", internalAPIKey)
	}
	resp, err := internalHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s %s returned status %d: %s", method, url, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
	}
	return nil
}

// createProfile は profile-service に初期プロフィール行の作成を依頼する（リクエストボディの形式は従来どおり）。
func createProfile(ctx context.Context, userID, username string) error {
	if idServer() {
		return nil // ID 鯖には profile-service が無い（Docs/AuroraLoginIdServer.md 1.3）
	}
	payload, _ := json.Marshal(map[string]string{
		"user_id":  userID,
		"username": username,
	})
	return callInternal(ctx, http.MethodPost, profileServiceURL+"/internal/create", payload)
}

// removeObjectsWithPrefix は bucket 内で prefix から始まるすべてのオブジェクトを削除する。
// 途中で失敗しても残りの削除は続け、最初に発生したエラーだけを返す。
func removeObjectsWithPrefix(ctx context.Context, client *minio.Client, bucket, prefix string) error {
	var firstErr error
	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			if firstErr == nil {
				firstErr = object.Err
			}
			continue
		}
		if err := client.RemoveObject(ctx, bucket, object.Key, minio.RemoveObjectOptions{}); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// queryIDs は app-db に query（引数 args）を実行し、結果の id 列を文字列のスライスで返す。
func queryIDs(ctx context.Context, query string, args ...interface{}) ([]string, error) {
	rows, err := dbApp.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// accountDeletingTTL は「削除中」の印を残す時間。削除の前に認証を通ったアップロードの最後のリクエストが
// 終わるまで残っていればよい（大きなファイルの送信やスキャンへの転送を見て長めにとる）。
const accountDeletingTTL = 24 * time.Hour

// accountDeletingKey は「このアカウントは削除中・削除済み」の印の Redis キーを返す。
// 各アップロード API が読む shared/accountdeletion の Key と同じ形にすること。
func accountDeletingKey(userID string) string { return "account_deleting:" + userID }

// deleteAccountHandler は DELETE /api/auth/me を処理し、ログイン中ユーザーのアカウントと関連データを削除する。
// 「削除中」の印を付けてから、profile-service / team-service のデータ、投稿（app-db の行 → MinIO 上のファイルの順）を削除し、
// 最後に auth-db のユーザーを処理する（ローカルは行を削除、Google は status を 'deleted_data' にして個人情報を消す）。
// 途中の後始末が失敗しても処理は続け、失敗した項目名を cleanupErrors としてレスポンスに含める。
func deleteAccountHandler(c *gin.Context) {
	userIDStr := c.GetString("userID")
	if userIDStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user session"})
		return
	}

	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID format"})
		return
	}

	// クライアントが切断しても後始末を途中で止めないよう、リクエストとは独立したコンテキストを使う
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// 最後の auth-db の処理方法を決めるため provider（local / google）を取得する
	var provider string
	err = dbAuth.QueryRow(ctx, "SELECT provider FROM users WHERE id = $1", userID).Scan(&provider)
	if err != nil {
		log.Printf("Error getting user provider for deletion: %v", err)
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}

	cleanupErrors, status, msg := deleteUserAccount(ctx, userID, provider)
	if status != 0 {
		c.JSON(status, gin.H{"error": msg, "cleanupErrors": cleanupErrors})
		return
	}
	clearRefreshCookie(c)

	// 使用中のトークンも無効化する（他サービスもブロックリストを参照する）
	if tokenString := c.GetString("tokenString"); tokenString != "" {
		if token, _, err := new(jwt.Parser).ParseUnverified(tokenString, jwt.MapClaims{}); err == nil {
			if claims, ok := token.Claims.(jwt.MapClaims); ok {
				jti, _ := claims["jti"].(string)
				exp, _ := claims["exp"].(float64)
				if ttl := time.Until(time.Unix(int64(exp), 0)); jti != "" && ttl > 0 {
					if err := redisClient.Set(ctx, fmt.Sprintf("blocklist:%s", jti), true, ttl).Err(); err != nil {
						log.Printf("Warning: Failed to blocklist token after account deletion: %v", err)
					}
				}
			}
		}
	}

	if len(cleanupErrors) > 0 {
		c.JSON(http.StatusOK, gin.H{
			"message":       "アカウントは削除されましたが、一部のデータの削除に失敗しました。",
			"cleanupErrors": cleanupErrors,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "アカウントデータが正常に削除されました。", "cleanupErrors": cleanupErrors})
}

// deleteUserAccount はアカウントと投稿を消す（本人の削除と、管理者がほかの鯖のアカウントを消すとき。aurora_admin.go）。
// 「削除中」の印を付けてから、profile-service / team-service のデータ、投稿（app-db の行 → MinIO 上のファイルの順）を削除し、
// 最後に auth-db のユーザーを処理する（ローカルは行を削除、Google・ほかの鯖のアカウントは status を 'deleted_data' にして個人情報を消す）。
// status が 0 でなければアカウントは消えていない（msg を利用者に返す）。cleanupErrors は失敗した後始末の項目。
func deleteUserAccount(ctx context.Context, userID uuid.UUID, provider string) (cleanupErrors []string, status int, msg string) {
	cleanupErrors = []string{}
	// 投稿を消し始める前に「削除中」の印を付ける。削除の前に認証を通ったアップロードが、
	// 削除の後に投稿の行を作っても、アップロード API がこの印を見て自分で消す（shared/accountdeletion）。
	// 印を付けられなければ何も消さずに断る（付けないまま消すと、その隙間の投稿が残りうる）。
	deletingKey := accountDeletingKey(userID.String())
	if err := redisClient.Set(ctx, deletingKey, "1", accountDeletingTTL).Err(); err != nil {
		log.Printf("Error marking account %s as deleting: %v", userID, err)
		return nil, http.StatusServiceUnavailable, "アカウントの削除を始められませんでした。時間をおいてやり直してください。"
	}
	// アカウント自体を消せなかったとき（アカウントは残る）は印を外し、投稿できる状態に戻す
	unmark := func() {
		if err := redisClient.Del(context.Background(), deletingKey).Err(); err != nil {
			log.Printf("Warning: failed to clear deleting mark for %s: %v", userID, err)
		}
	}

	// 失敗した後始末の項目（レスポンスの cleanupErrors に入れる。詳細はログのみ）
	fail := func(step string, err error) {
		log.Printf("Warning: account deletion step %q failed for user %s: %v", step, userID, err)
		cleanupErrors = append(cleanupErrors, step)
	}

	if !idServer() {
		deleteUserWorks(ctx, userID, fail)
	}

	// --- 最後に auth-db のユーザーレコードを処理する ---
	return finishUserDeletion(ctx, userID, provider, cleanupErrors, unmark)
}

// deleteUserWorks はプロフィール・チーム・投稿を消す（作品鯖だけ。ID 鯖は作品を持たないので呼ばない。
// ID 鯖で消した人の作品鯖の作品は、作品鯖の「許可の確かめで gone」の扱いに任せる。Docs/AuroraLoginIdServer.md 4.4・11 章の L-1-5）。
func deleteUserWorks(ctx context.Context, userID uuid.UUID, fail func(step string, err error)) {
	var err error
	// --- profile-db (profile-service) ---
	if err := callInternal(ctx, http.MethodDelete, fmt.Sprintf("%s/internal/users/%s", profileServiceURL, userID), nil); err != nil {
		fail("profile-service", err)
	}

	// --- team-db (team-service) ---
	if err := callInternal(ctx, http.MethodDelete, fmt.Sprintf("%s/internal/users/%s", teamServiceURL, userID), nil); err != nil {
		fail("team-service", err)
	}

	// --- MinIO 上のプロフィール画像（キー: icons/<userId>-<uuid>.<ext>, backgrounds/<userId>-<uuid>.<ext>） ---
	// 末尾に "-" を付け、ID が前方一致する別ユーザーのファイルを消さないようにしている
	for _, prefix := range []string{"icons/" + userID.String() + "-", "backgrounds/" + userID.String() + "-"} {
		if err := removeObjectsWithPrefix(ctx, minioClientProfile, profileBucketName, prefix); err != nil {
			fail("profile-images", err)
			break
		}
	}

	// 投稿は「行を先に消す → ファイル」の順にする（動画 1 本の削除と同じ）。処理中のワーカーは行が消えたことに
	// 気づいて自分の出力を片付けるので、ファイルを先に消すと、その後でワーカーが上げたファイルが残ることがある。

	// --- ゲーム: app-db の行を削除してから MinIO の games/<id>/ と thumbnails/<id> を消す ---
	gameIDs, err := queryIDs(ctx, "SELECT id::text FROM games WHERE user_id = $1", userID)
	if err != nil {
		fail("games", err)
	}
	for _, gameID := range gameIDs {
		if _, err := dbApp.Exec(ctx, "DELETE FROM games WHERE id = $1", gameID); err != nil {
			fail("game-record:"+gameID, err)
		}
		if err := removeObjectsWithPrefix(ctx, minioClientGame, gameBucketName, gameID+"/"); err != nil {
			fail("game:"+gameID, err)
		}
		if err := minioClientGame.RemoveObject(ctx, gameBucketName, "thumbnails/"+gameID, minio.RemoveObjectOptions{}); err != nil {
			fail("game-thumbnail:"+gameID, err)
		}
	}

	// --- 静的サイト: app-db の行を削除してから MinIO の static-sites/<id>/ とサムネイル（消した行の thumbnail_url から求める）を消す ---
	// siteRow は削除対象の静的サイトの ID とサムネイル URL を保持する。
	type siteRow struct {
		id        string
		thumbnail sql.NullString
	}
	// 行を消すときに thumbnail_url を受け取る（先に一覧した値だと、その後でワーカーが差し替えた新しいサムネイルを取りこぼす）
	sites := []siteRow{}
	if rows, err := dbApp.Query(ctx, "DELETE FROM static_sites WHERE user_id = $1 RETURNING id::text, thumbnail_url", userID); err != nil {
		fail("static-sites", err)
	} else {
		for rows.Next() {
			var s siteRow
			if err := rows.Scan(&s.id, &s.thumbnail); err != nil {
				fail("static-sites", err)
				break
			}
			sites = append(sites, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			fail("static-sites", err)
		}
	}
	for _, site := range sites {
		if err := removeObjectsWithPrefix(ctx, minioClientStaticSite, staticSiteBucketName, site.id+"/"); err != nil {
			fail("static-site:"+site.id, err)
		}
		// "/static-sites/thumbnails/xxxx.ext" → "thumbnails/xxxx.ext"
		// DB の値をそのままキーにするため、thumbnails/ 配下で ".." を含まないものだけを削除対象にする
		if site.thumbnail.Valid {
			if obj, ok := strings.CutPrefix(site.thumbnail.String, "/static-sites/"); ok && strings.HasPrefix(obj, "thumbnails/") && !strings.Contains(obj, "..") {
				if err := minioClientStaticSite.RemoveObject(ctx, staticSiteBucketName, obj, minio.RemoveObjectOptions{}); err != nil {
					fail("static-site-thumbnail:"+site.id, err)
				}
			}
		}
	}

	// --- 動画: app-db の行を削除してから MinIO の videos/<id>/（HLS）と thumbnails/<id> を消す ---
	// 変換中の動画は、video-upload-api が行の消えたことに気づいて変換を止め、上げたファイルを片付ける。
	// 動画用 MinIO クライアントが未設定の場合はファイル削除を失敗扱いにし、DB の行だけ削除する
	videoIDs, err := queryIDs(ctx, "SELECT id::text FROM videos WHERE uploader_id = $1", userID)
	if err != nil {
		fail("videos", err)
	}
	for _, videoID := range videoIDs {
		if _, err := dbApp.Exec(ctx, "DELETE FROM videos WHERE id = $1", videoID); err != nil {
			fail("video-record:"+videoID, err)
		}
		if minioClientVideo == nil {
			fail("video:"+videoID, errors.New("video MinIO credentials are not configured"))
		} else {
			if err := removeObjectsWithPrefix(ctx, minioClientVideo, videoBucketName, videoID+"/"); err != nil {
				fail("video:"+videoID, err)
			}
			if err := minioClientVideo.RemoveObject(ctx, videoBucketName, "thumbnails/"+videoID, minio.RemoveObjectOptions{}); err != nil {
				fail("video-thumbnail:"+videoID, err)
			}
		}
	}

	// --- 音楽: app-db の行を削除してから MinIO の music/<id>/（HLS とジャケット画像）を消す ---
	// public.music は music-api が起動時に作るので、まだ無い DB（music-api を一度も起動していない）では何もしない。
	// 変換中の曲は、music-api が行の消えたことに気づいて変換を止め、上げたファイルを片付ける。
	// 音楽用 MinIO クライアントが未設定の場合はファイル削除を失敗扱いにし、DB の行だけ削除する
	var musicTableExists bool
	if err := dbApp.QueryRow(ctx, "SELECT to_regclass('public.music') IS NOT NULL").Scan(&musicTableExists); err != nil {
		fail("music", err)
	} else if musicTableExists {
		musicIDs, err := queryIDs(ctx, "DELETE FROM music WHERE uploader_id = $1 RETURNING id::text", userID)
		if err != nil {
			fail("music", err)
		}
		for _, musicID := range musicIDs {
			if minioClientMusic == nil {
				fail("music:"+musicID, errors.New("music MinIO credentials are not configured"))
				continue
			}
			if err := removeObjectsWithPrefix(ctx, minioClientMusic, musicBucketName, musicID+"/"); err != nil {
				fail("music:"+musicID, err)
			}
		}
	}

}

// releaseDeletedGoogle は消した Google の行（deleted_data）から Google の ID とメールを外す（ID 鯖だけ。11 章の 3-2）。
// 行（UUID）は残すので、消した前のアカウントの UUID が新しい人に使われることはない。
func releaseDeletedGoogle(ctx context.Context, userID uuid.UUID) error {
	_, err := dbAuth.Exec(ctx, `UPDATE users SET provider_id = NULL, email = 'deleted:' || id::text
		WHERE id = $1 AND provider = 'google' AND status = 'deleted_data'`, userID)
	return err
}

// finishUserDeletion は auth-db のユーザーを処理する。
func finishUserDeletion(ctx context.Context, userID uuid.UUID, provider string, cleanupErrors []string, unmark func()) ([]string, int, string) {
	var err error
	// ローカルアカウントは行ごと削除する（ユーザー名は使い回されないよう控える）。Google アカウントは行を残して status を 'deleted_data' にし、
	// ユーザー名と Google 名を消す（以後の Google ログインは isLoginAllowedStatus で拒否される。ID 鯖では作り直せる：releaseDeletedGoogle）
	if provider == "local" {
		err = deleteLocalUser(ctx, userID)
		if err != nil {
			log.Printf("Error deleting local user account from auth-db: %v", err)
			unmark()
			return cleanupErrors, http.StatusInternalServerError, "アカウントの削除に失敗しました。"
		}
	} else {
		_, err = dbAuth.Exec(ctx, "UPDATE users SET status = 'deleted_data', username = NULL, google_name = NULL WHERE id = $1", userID)
		if err == nil && provider == "google" && idServer() {
			// ID 鯖では、同じ Google のアカウントで作り直せるよう、Google の ID とメールも外す（11 章の 3-2）
			err = releaseDeletedGoogle(ctx, userID)
		}
		if err != nil {
			log.Printf("Error updating Google user status after data deletion: %v", err)
			unmark()
			return cleanupErrors, http.StatusInternalServerError, "アカウントデータの削除に失敗しました。"
		}
	}

	// セッション・二段階認証などを消し、全端末のログインを切る（各セッションの最後のトークンもブロックリストに入る）
	if err := deleteAuthExtras(ctx, userID); err != nil {
		log.Printf("Warning: account deletion step %q failed for user %s: %v", "auth-sessions", userID, err)
		cleanupErrors = append(cleanupErrors, "auth-sessions")
	}
	return cleanupErrors, 0, ""
}

// getMeHandler は GET /api/auth/me を処理し、JWT のユーザーの auth-db 上のアカウント情報を返す
// （provider はフロントエンドのアカウント削除ダイアログなどで必要になる）。
func getMeHandler(c *gin.Context) {
	userID, ok := c.Get("userUUID")
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user session"})
		return
	}

	var (
		email    string
		username sql.NullString
		provider string
		isAdmin  bool
		status   string
	)
	err := dbAuth.QueryRow(c.Request.Context(),
		"SELECT email, username, provider, COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).
		Scan(&email, &username, &provider, &isAdmin, &status)
	if err == pgx.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	if err != nil {
		log.Printf("Error getting auth user info: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get user info"})
		return
	}

	// username が NULL の場合は JSON で null を返す
	var usernameValue interface{}
	if username.Valid {
		usernameValue = username.String
	}
	// ローカルのアカウントの email の列はユーザー名（account.go の先頭のコメント）。メールアドレスのときだけ email として返す
	loginID, emailValue := "", email
	var home any
	if provider == "aurora" {
		// ほかの鯖のアカウント：email の列はホーム鯖でのユーザーを指す印で、メールアドレスではない
		emailValue = ""
		if node, name := auroraHomeOf(c.Request.Context(), userID.(uuid.UUID)); node != "" {
			home = gin.H{"node_id": node, "node_id_display": formatNodeID(node), "name": name}
		}
	}
	if provider == "local" {
		loginID = email
		if !strings.Contains(email, "@") {
			emailValue = ""
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"id":       userID.(uuid.UUID).String(),
		"email":    emailValue,
		"login_id": loginID,
		"username": usernameValue,
		"provider": provider,
		"isAdmin":  isAdmin,
		"status":   status,
		"home":     home,
		// この人がほかの鯖へのログインを許可できるか（共通ログイン。管理者・ほかの鯖のアカウントは使えない）
		"aurora_can_approve": aurora.homeCapable() && !isAdmin && provider != "aurora",
		// 引っ越しの知らせ（Docs/AuroraLoginMove.md 4.5・4.8。予約中・ホーム鯖の予約・付け替えた）
		"aurora_move": meMoveNotices(c, userID.(uuid.UUID), provider),
	})
}

// generateJWT は HS256 で署名したアクセストークンを作る。有効期限は accessTokenTTL（既定 15 分）で、
// 切れたら更新用 Cookie で作り直す（session.go）。sid はそのトークンを出したセッションの ID。
// ログアウト時のブロックリスト登録に使うため、jti にランダムな UUID を設定する。
// createdAt はアカウントを作った時刻（アップロード API が「作ったばかりのアカウント」の制限に使う。ゼロなら入れない）。
// iat は発行時刻で、フロントエンドが端末の時計のずれを見積もるのに使う。
// 戻り値はトークン・jti・有効期限。
func generateJWT(userID uuid.UUID, username string, isAdmin bool, sid uuid.UUID, createdAt time.Time) (string, string, time.Time, error) {
	return buildJWT(userID, username, isAdmin, sid, createdAt, "")
}

// generateAuroraJWT は共通ログイン（ほかの鯖のアカウント）のアクセストークン。isAdmin は必ず false で、
// home（ホーム鯖のノード ID）を入れる。管理者にできないよう、isAdmin を引数に取らない。
func generateAuroraJWT(userID uuid.UUID, username string, sid uuid.UUID, createdAt time.Time, home string) (string, string, time.Time, error) {
	if home == "" {
		return "", "", time.Time{}, errors.New("aurora jwt without home")
	}
	return buildJWT(userID, username, false, sid, createdAt, home)
}

func buildJWT(userID uuid.UUID, username string, isAdmin bool, sid uuid.UUID, createdAt time.Time, home string) (string, string, time.Time, error) {
	jti, err := uuid.NewRandom()
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("failed to generate jti: %w", err)
	}
	now := time.Now()
	exp := now.Add(accessTokenTTL())

	userIDStr := userID.String()

	// トークンを読む側の互換性のため、同じユーザー ID を sub / userID / user_id / id に重複して入れている
	claims := jwt.MapClaims{
		"sub":      userIDStr,
		"userID":   userIDStr,
		"user_id":  userIDStr,
		"id":       userIDStr,
		"username": username,
		"isAdmin":  isAdmin,
		"iat":      now.Unix(),
		"exp":      exp.Unix(),
		"jti":      jti.String(),
		"sid":      sid.String(),
	}
	if !createdAt.IsZero() {
		claims["acctCreated"] = createdAt.Unix()
	}
	if home != "" {
		claims["home"] = home
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(jwtSecret)
	return signed, jti.String(), exp, err
}

// googleUserInfoURL は Google の userinfo API（試験で差し替える）。
var googleUserInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"

// getGoogleUserData は認可コードをアクセストークンに交換し、Google の userinfo API からユーザー情報を取得する。
// ID・メールアドレスが空の場合や、メールアドレスが未確認（verified_email が false）の場合はエラーを返す。
func getGoogleUserData(parent context.Context, code string) (*googleUserInfo, error) {
	// 1. タイムアウト付きのコンテキストを作り、oauth2 ライブラリにもタイムアウト付き HTTP クライアントを使わせる
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, oauth2.HTTPClient, internalHTTPClient)

	// 2. 認可コードをトークンに交換する
	token, err := googleOauthConfig.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("code exchange failed: %w", err)
	}

	// 3. userinfo API を呼び出す
	// アクセストークンは URL ではなく Authorization ヘッダーで送る
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googleUserInfoURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	response, err := internalHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed getting user info: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo returned status %d", response.StatusCode)
	}

	// 4. レスポンスを読み込んで検証する（読み込みは最大 1MiB に制限する）
	// verified_email がレスポンスにない場合は拒否せず通す
	var info googleUserInfo
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&info); err != nil {
		return nil, fmt.Errorf("failed to decode user info: %w", err)
	}
	info.ID = strings.TrimSpace(info.ID)
	info.Email = strings.TrimSpace(info.Email)
	if info.ID == "" || info.Email == "" {
		return nil, errors.New("user info is missing id or email")
	}
	if info.VerifiedEmail != nil && !*info.VerifiedEmail {
		return nil, errors.New("google email is not verified")
	}
	return &info, nil
}

// ---- ログインの失敗が続いたアカウントのロック（パスワードの総当たり対策） ----
// nginx の制限は接続元 IP ごとなので、IP を変えながら 1 つのアカウントを狙う攻撃はここで止める。
// LOGIN_MAX_FAILURES 回（既定 10）失敗すると、最初の失敗から LOGIN_LOCKOUT_MINUTES 分（既定 15）は受け付けない。
// Redis に届かないときはロック中と同じに扱う（受け付けない）。キーはユーザー名そのものではなくハッシュにする

func loginFailureKey(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return "login_fail:" + hex.EncodeToString(sum[:])
}

func loginLimitSettings() (maxFailures int64, window time.Duration) {
	maxFailures, window = 10, 15*time.Minute
	if v, err := strconv.ParseInt(os.Getenv("LOGIN_MAX_FAILURES"), 10, 64); err == nil && v > 0 {
		maxFailures = v
	}
	if v, err := strconv.ParseInt(os.Getenv("LOGIN_LOCKOUT_MINUTES"), 10, 64); err == nil && v > 0 {
		window = time.Duration(v) * time.Minute
	}
	return
}

// loginLockedOut は、このアカウントがロック中なら true と残り時間を返す。
// Redis に届かないときは、総当たりを止められないので「ロック中」と同じに扱う（ログインできなくする）。
func loginLockedOut(ctx context.Context, email string) (bool, time.Duration) {
	if redisClient == nil || email == "" {
		return false, 0
	}
	maxFailures, _ := loginLimitSettings()
	key := loginFailureKey(email)
	n, err := redisClient.Get(ctx, key).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		log.Printf("WARN: login lockout check unavailable: %v", err)
		return true, 0
	}
	if n < maxFailures {
		return false, 0
	}
	ttl, err := redisClient.TTL(ctx, key).Result()
	if err != nil || ttl <= 0 {
		return false, 0
	}
	return true, ttl
}

// recordLoginFailure はログインの失敗を 1 回数える（最初の失敗から window のあいだ数える）。
func recordLoginFailure(ctx context.Context, email string) {
	if redisClient == nil || email == "" {
		return
	}
	maxFailures, window := loginLimitSettings()
	key := loginFailureKey(email)
	n, err := incrWithTTL(ctx, key, window)
	if err != nil {
		log.Printf("WARN: failed to record login failure: %v", err)
		return
	}
	if n == maxFailures {
		log.Printf("WARN: login locked for %s after %d failures", key, n)
	}
}

// clearLoginFailures はログインに成功したら失敗の数を消す。
func clearLoginFailures(ctx context.Context, email string) {
	if redisClient == nil || email == "" {
		return
	}
	redisClient.Del(ctx, loginFailureKey(email))
}
