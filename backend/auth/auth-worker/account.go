package main

// メールアドレスとパスワードのアカウント（登録・ログイン・パスワード変更・管理者の仮パスワード発行）。
//
// - 一般ユーザーのメール登録は LOCAL_REGISTRATION_ENABLED=true のときだけ受け付ける。メールは送らないので、
//   メールアドレスの持ち主かどうかは確かめていない（作って 7 日未満のアカウントの制限で抑える）。
// - 管理者コードを付けた登録は今までどおり管理者アカウントになる。
// - 登録は接続元 IP ごとに 1 時間 REGISTER_LIMIT_PER_HOUR 回（既定 10）まで。Tailscale のあいだは全員が同じ IP に
//   見えるので、サイト全体の上限になる。
// - パスワードを忘れた人には、管理者が仮パスワードを出す（次のログインで変更を求める）。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

const minPasswordLength = 8
const maxPasswordBytes = 72 // bcrypt が扱える長さ
const maxUsernameRunes = 30

func localRegistrationEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("LOCAL_REGISTRATION_ENABLED")), "true")
}

// clientIP は nginx が付けた X-Real-IP を使う（X-Forwarded-For の先頭はクライアントが書き換えられる）。
func clientIP(c *gin.Context) string {
	if ip := strings.TrimSpace(c.GetHeader("X-Real-IP")); ip != "" {
		return ip
	}
	return c.RemoteIP()
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// validEmail は形だけを確かめる（届くかどうかはメールを送らないので分からない）。
func validEmail(email string) bool {
	if len(email) > 254 || strings.ContainsAny(email, " \t\r\n<>\"'") {
		return false
	}
	local, domain, ok := strings.Cut(email, "@")
	return ok && local != "" && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") &&
		!strings.HasSuffix(domain, ".") && !strings.Contains(domain, "@")
}

// passwordProblem は使えないパスワードなら理由を返す。
func passwordProblem(password, email string) string {
	if utf8.RuneCountInString(password) < minPasswordLength {
		return fmt.Sprintf("パスワードは %d 文字以上にしてください。", minPasswordLength)
	}
	if len(password) > maxPasswordBytes {
		return fmt.Sprintf("パスワードが長すぎます（半角 %d 文字まで）。", maxPasswordBytes)
	}
	if email != "" && strings.EqualFold(password, email) {
		return "メールアドレスと同じパスワードは使えません。"
	}
	return ""
}

// usernameProblem は使えないユーザー名なら理由を返す。
func usernameProblem(name string) string {
	n := utf8.RuneCountInString(name)
	if n == 0 {
		return "ユーザー名を入れてください。"
	}
	if n > maxUsernameRunes {
		return fmt.Sprintf("ユーザー名は %d 文字までにしてください。", maxUsernameRunes)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "ユーザー名に使えない文字が入っています。"
		}
	}
	return ""
}

// allowRegistration は接続元 IP ごとの登録回数を数え、上限を超えたら false と待ち時間を返す。Redis に届かなければ通す。
func allowRegistration(ctx context.Context, ip string) (bool, time.Duration) {
	limit := int64(10)
	if v, err := strconv.ParseInt(os.Getenv("REGISTER_LIMIT_PER_HOUR"), 10, 64); err == nil && v > 0 {
		limit = v
	}
	sum := sha256.Sum256([]byte(ip))
	key := "register_rate:" + hex.EncodeToString(sum[:8])
	n, err := redisClient.Incr(ctx, key).Result()
	if err != nil {
		log.Printf("WARN: register rate limit unavailable: %v", err)
		return true, 0
	}
	if n == 1 {
		redisClient.Expire(ctx, key, time.Hour)
	}
	if n > limit {
		ttl, _ := redisClient.TTL(ctx, key).Result()
		return false, ttl
	}
	return true, 0
}

// configHandler: GET /api/auth/config → 画面の出し分けに使う（ログイン不要）
func configHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"local_registration": localRegistrationEnabled(),
		"google_login":       googleOauthConfig != nil,
		"mfa_available":      mfaAvailable(),
	})
}

// registerHandler: POST /api/auth/register {email, password, username, adminCode?}
// 成功すればそのままログインした状態にして 201 {token} を返す。
func registerHandler(c *gin.Context) {
	var req struct {
		Email     string `json:"email"`
		Password  string `json:"password"`
		Username  string `json:"username"`
		AdminCode string `json:"adminCode"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力の形式が正しくありません。"})
		return
	}

	// 管理者コードが入っていれば管理者の登録。入力されたコードはログに残さない。
	// タイミング攻撃でコードを推測されないよう定数時間比較を使う。サーバー側のコードが未設定なら常に拒否する
	isAdmin := false
	if req.AdminCode != "" {
		if adminRegistrationCode == "" || subtle.ConstantTimeCompare([]byte(req.AdminCode), []byte(adminRegistrationCode)) != 1 {
			log.Printf("WARN: Rejected admin registration attempt with invalid admin code")
			c.JSON(http.StatusForbidden, gin.H{"error": "管理者コードが違います。"})
			return
		}
		isAdmin = true
	} else if !localRegistrationEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": "メールアドレスでの登録は今は受け付けていません。"})
		return
	}

	if ok, retry := allowRegistration(c.Request.Context(), clientIP(c)); !ok {
		c.Header("Retry-After", strconv.Itoa(int(retry/time.Second)+1))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "登録が集中しています。しばらくしてからお試しください。"})
		return
	}

	email := normalizeEmail(req.Email)
	if !validEmail(email) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "メールアドレスの形が正しくありません。"})
		return
	}
	if msg := passwordProblem(req.Password, email); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" && isAdmin {
		// 管理者は今までどおり、省略したらメールアドレスのローカル部にする（プロフィール画面で変えられる）
		username = strings.SplitN(email, "@", 2)[0]
	}
	if msg := usernameProblem(username); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登録に失敗しました。"})
		return
	}
	newID, err := uuid.NewV7()
	if err != nil {
		log.Printf("Failed to generate UUIDv7: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登録に失敗しました。"})
		return
	}

	// 同じメールアドレスのローカルアカウントがあれば、UNIQUE(provider, email) で失敗する
	tag, err := dbAuth.Exec(c.Request.Context(),
		`INSERT INTO users (id, username, email, password_hash, provider, is_admin, status)
		 VALUES ($1, $2, $3, $4, 'local', $5, 'active') ON CONFLICT DO NOTHING`,
		newID, username, email, string(hashedPassword), isAdmin)
	if err != nil {
		log.Printf("ERROR: Failed to create local user: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登録に失敗しました。"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "このメールアドレスはもう登録されています。"})
		return
	}
	log.Printf("INFO: local user %s registered (admin=%v)", newID, isAdmin)

	if err := createProfile(c.Request.Context(), newID.String(), username); err != nil {
		log.Printf("ERROR: Failed to create profile for %s: %v", newID, err)
	}

	respondWithLogin(c, http.StatusCreated, sessionUser{ID: newID, Username: username, IsAdmin: isAdmin}, gin.H{"userID": newID.String()})
}

// loginHandler: POST /api/auth/login {email, password}
// → 200 {token, must_change_password}、二段階認証が有効なら 200 {mfa_required: true, mfa_token}
func loginHandler(c *gin.Context) {
	var req struct {
		Email    string `json:"email" binding:"required"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "メールアドレスとパスワードを入れてください。"})
		return
	}
	email := normalizeEmail(req.Email)

	// 0. 同じアカウントへのログインの失敗が続いていたら、しばらく受け付けない（パスワードの総当たり対策）
	if blocked, retry := loginLockedOut(c.Request.Context(), email); blocked {
		respondLockedOut(c, retry)
		return
	}

	// 1. メールアドレスでローカルアカウントを検索する（password_hash は NULL の可能性があるため NullString で受ける）
	var (
		userID       uuid.UUID
		username     sql.NullString
		passwordHash sql.NullString
		isAdmin      bool
		status       string
	)
	err := dbAuth.QueryRow(c.Request.Context(),
		"SELECT id, username, password_hash, COALESCE(is_admin, FALSE), status FROM users WHERE email = $1 AND provider = 'local'", email).
		Scan(&userID, &username, &passwordHash, &isAdmin, &status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("Database error during login: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}

	// 2. パスワードを照合する。ユーザーがいなくても同じ時間がかかるよう、ダミーのハッシュと照合する
	hash := passwordHash.String
	if err != nil || hash == "" {
		hash = dummyPasswordHash
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil || err != nil || passwordHash.String == "" {
		recordLoginFailure(c.Request.Context(), email)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "メールアドレスかパスワードが違います。"})
		return
	}

	// 削除済み・無効なアカウントはログインさせない（パスワード照合後に判定し、存在の有無を漏らさない）
	if !isLoginAllowedStatus(status) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Account is disabled"})
		return
	}

	// 3. 二段階認証が有効なら、コードの入力を待つ（失敗の数はまだ消さない）
	enabled, err := mfaEnabled(c.Request.Context(), userID)
	if err != nil {
		log.Printf("ERROR: mfa lookup on login: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	if enabled {
		token, err := createMFAChallenge(c.Request.Context(), userID, email)
		if err != nil {
			log.Printf("ERROR: create mfa challenge: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"mfa_required": true, "mfa_token": token})
		return
	}

	clearLoginFailures(c.Request.Context(), email)
	respondWithLogin(c, http.StatusOK, sessionUser{ID: userID, Username: username.String, IsAdmin: isAdmin}, nil)
}

// dummyPasswordHash は、存在しないアカウントでも bcrypt の照合に同じ時間をかけるためのハッシュ（中身に意味はない）。
var dummyPasswordHash = func() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	h, err := bcrypt.GenerateFromPassword(b, bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return string(h)
}()

func respondLockedOut(c *gin.Context, retry time.Duration) {
	c.Header("Retry-After", strconv.Itoa(int(retry/time.Second)+1))
	c.JSON(http.StatusTooManyRequests, gin.H{"error": fmt.Sprintf("ログインの失敗が続いたため、このアカウントには %d 分ほどログインできません。", int((retry+time.Minute-1)/time.Minute))})
}

// checkCurrentPassword はログイン中のローカルアカウントのパスワードを確かめる。
// 間違いはログインの失敗と同じく数え、続けばロックする。ok=false のときはレスポンスを書き終えている。
func checkCurrentPassword(c *gin.Context, userID uuid.UUID, password string) (email string, ok bool) {
	ctx := c.Request.Context()
	var provider string
	var hash sql.NullString
	err := dbAuth.QueryRow(ctx, "SELECT email, provider, password_hash FROM users WHERE id = $1", userID).Scan(&email, &provider, &hash)
	if err != nil {
		log.Printf("ERROR: read user for password check: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return "", false
	}
	if provider != "local" || !hash.Valid || hash.String == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Google でログインするアカウントでは使えません。"})
		return "", false
	}
	if blocked, retry := loginLockedOut(ctx, email); blocked {
		respondLockedOut(c, retry)
		return "", false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash.String), []byte(password)) != nil {
		recordLoginFailure(ctx, email)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "今のパスワードが違います。"})
		return "", false
	}
	return email, true
}

// changePasswordHandler: POST /api/auth/password {current_password, new_password}
// 変えたら、この端末以外のログインを全部切る。
func changePasswordHandler(c *gin.Context) {
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.CurrentPassword == "" || req.NewPassword == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "今のパスワードと新しいパスワードを入れてください。"})
		return
	}
	userID := c.MustGet("userUUID").(uuid.UUID)
	email, ok := checkCurrentPassword(c, userID, req.CurrentPassword)
	if !ok {
		return
	}
	if msg := passwordProblem(req.NewPassword, email); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if req.NewPassword == req.CurrentPassword {
		c.JSON(http.StatusBadRequest, gin.H{"error": "今と同じパスワードです。"})
		return
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	ctx := c.Request.Context()
	if err := setPassword(ctx, userID, string(hashed), false); err != nil {
		log.Printf("ERROR: change password: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "パスワードを変えられませんでした。"})
		return
	}
	clearLoginFailures(ctx, email)
	current, _ := currentSessionID(c)
	n, err := revokeSessions(ctx, "user_id = $1 AND id <> $2", userID, current)
	if err != nil {
		log.Printf("WARN: revoke sessions after password change: %v", err)
	}
	log.Printf("INFO: password changed for %s (other sessions revoked: %d)", userID, n)
	c.JSON(http.StatusOK, gin.H{"message": "パスワードを変えました。", "revoked_sessions": n})
}

// setPassword はパスワードのハッシュと「次に変更を求めるか」を書き込む。
func setPassword(ctx context.Context, userID uuid.UUID, hash string, mustChange bool) error {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "UPDATE users SET password_hash = $2 WHERE id = $1 AND provider = 'local'", userID, hash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO auth_password_state (user_id, must_change, changed_at) VALUES ($1, $2, now())
		 ON CONFLICT (user_id) DO UPDATE SET must_change = EXCLUDED.must_change, changed_at = now()`,
		userID, mustChange); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// requireAdmin は DB 上で今も管理者かを確かめる（JWT の isAdmin だけに頼らない）。
func requireAdmin(c *gin.Context) bool {
	userID := c.MustGet("userUUID").(uuid.UUID)
	var isAdmin bool
	err := dbAuth.QueryRow(c.Request.Context(), "SELECT COALESCE(is_admin, FALSE) FROM users WHERE id = $1", userID).Scan(&isAdmin)
	if err != nil || !isAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "管理者だけが使えます。"})
		return false
	}
	return true
}

// 仮パスワードに使う文字（紛らわしい 0/O/o、1/l/I を抜いたもの）
const tempPasswordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"

func newTempPassword() (string, error) {
	return randomFromAlphabet(tempPasswordAlphabet, 14)
}

// randomFromAlphabet は偏りが出ないよう、余りの出る値を捨てながら n 文字を選ぶ。
func randomFromAlphabet(alphabet string, n int) (string, error) {
	limit := 256 - 256%len(alphabet)
	out := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) < limit {
				out = append(out, alphabet[int(b)%len(alphabet)])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out), nil
}

// adminTempPasswordHandler: POST /api/auth/admin/temp-password {email, reset_mfa}
// パスワードを忘れた人に仮パスワードを出す。その人のログインは全部切り、次のログインで変更を求める。
// reset_mfa=true なら二段階認証も外す（スマホをなくして予備コードもない人用）。
func adminTempPasswordHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	var req struct {
		Email    string `json:"email"`
		ResetMFA bool   `json:"reset_mfa"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "メールアドレスを入れてください。"})
		return
	}
	ctx := c.Request.Context()
	email := normalizeEmail(req.Email)
	var target uuid.UUID
	var status string
	err := dbAuth.QueryRow(ctx, "SELECT id, status FROM users WHERE email = $1 AND provider = 'local'", email).Scan(&target, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "そのメールアドレスのアカウント（メール登録）はありません。"})
		return
	}
	if err != nil {
		log.Printf("ERROR: admin temp password lookup: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if !isLoginAllowedStatus(status) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "このアカウントは削除済みです。"})
		return
	}
	temp, err := newTempPassword()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(temp), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if err := setPassword(ctx, target, string(hashed), true); err != nil {
		log.Printf("ERROR: admin temp password set: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if _, err := revokeSessions(ctx, "user_id = $1", target); err != nil {
		log.Printf("WARN: revoke sessions after temp password: %v", err)
	}
	if req.ResetMFA {
		if err := disableMFA(ctx, target); err != nil {
			log.Printf("ERROR: reset mfa: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "仮パスワードは出しましたが、二段階認証を外せませんでした。", "temp_password": temp})
			return
		}
	}
	clearLoginFailures(ctx, email)
	log.Printf("WARN: admin %s issued a temporary password for %s (reset_mfa=%v)", c.GetString("userID"), target, req.ResetMFA)
	c.JSON(http.StatusOK, gin.H{"temp_password": temp, "mfa_reset": req.ResetMFA})
}
