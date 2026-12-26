package main

// 二段階認証（認証アプリの 6 桁のコード）の設定とログイン。ユーザー名とパスワードのアカウント（provider=local）だけが使える
// （Google でログインする人は Google 側の二段階認証を使う）。
//
//   GET  /api/auth/mfa                 状態
//   POST /api/auth/mfa/setup           鍵を作る（まだ有効にしない。10 分だけ Redis に置く）→ {secret, otpauth_uri}
//   POST /api/auth/mfa/enable          {password, code} → 有効にして予備コードを返す（予備コードはこの 1 回しか見せない）
//   POST /api/auth/mfa/disable         {password, code} → 外す（code は 6 桁か予備コード）
//   POST /api/auth/mfa/recovery-codes  {password, code} → 予備コードを作り直す
//   POST /api/auth/login/mfa           {mfa_token, code} → ログインの 2 段目

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const mfaSetupTTL = 10 * time.Minute
const mfaChallengeTTL = 5 * time.Minute
const mfaChallengeMaxTries = 5

// redisScript は Lua スクリプトを用意する（初回だけ本文を送り、あとは SHA で呼ぶ）。
func redisScript(src string) *redis.Script { return redis.NewScript(src) }

func mfaEnabled(ctx context.Context, userID uuid.UUID) (bool, error) {
	var one int
	err := dbAuth.QueryRow(ctx, "SELECT 1 FROM auth_mfa WHERE user_id = $1", userID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func disableMFA(ctx context.Context, userID uuid.UUID) error {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "DELETE FROM auth_mfa WHERE user_id = $1", userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_recovery_codes WHERE user_id = $1", userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// checkSecondFactor は 6 桁のコードか予備コードを確かめる。使ったコードは二度と通らないようにする。
func checkSecondFactor(ctx context.Context, userID uuid.UUID, code string) (ok bool, usedRecovery bool, err error) {
	code = normalizeCode(code)
	if len(code) == totpDigits {
		var enc []byte
		var lastStep int64
		err := dbAuth.QueryRow(ctx, "SELECT secret_enc, last_step FROM auth_mfa WHERE user_id = $1", userID).Scan(&enc, &lastStep)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil // そのあいだに外された
		}
		if err != nil {
			return false, false, err
		}
		secret, err := decryptMFASecret(userID, enc)
		if err != nil {
			return false, false, err
		}
		step, ok := verifyTOTP(secret, code, time.Now(), lastStep)
		if !ok {
			return false, false, nil
		}
		// 同時に 2 つ届いても片方しか通らないよう、last_step を条件付きで進める
		tag, err := dbAuth.Exec(ctx, "UPDATE auth_mfa SET last_step = $2 WHERE user_id = $1 AND last_step < $2", userID, step)
		if err != nil {
			return false, false, err
		}
		return tag.RowsAffected() == 1, false, nil
	}
	if code == "" || len(code) > 32 {
		return false, false, nil
	}
	tag, err := dbAuth.Exec(ctx,
		"UPDATE auth_recovery_codes SET used_at = now() WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL",
		userID, recoveryCodeHash(userID, code))
	if err != nil {
		return false, false, err
	}
	return tag.RowsAffected() == 1, true, nil
}

// replaceRecoveryCodes は予備コードを作り直し、平文を返す（DB にはハッシュだけを置く）。
func replaceRecoveryCodes(ctx context.Context, userID uuid.UUID) ([]string, error) {
	codes := make([]string, 0, recoveryCodeCount)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "DELETE FROM auth_recovery_codes WHERE user_id = $1", userID); err != nil {
		return nil, err
	}
	for len(codes) < recoveryCodeCount {
		code, err := newRecoveryCode()
		if err != nil {
			return nil, err
		}
		tag, err := tx.Exec(ctx,
			"INSERT INTO auth_recovery_codes (user_id, code_hash) VALUES ($1, $2) ON CONFLICT DO NOTHING",
			userID, recoveryCodeHash(userID, code))
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 1 {
			codes = append(codes, code)
		}
	}
	return codes, tx.Commit(ctx)
}

func mfaSetupKey(userID uuid.UUID) string { return "mfa_setup:" + userID.String() }

// mfaStatusHandler: GET /api/auth/mfa
func mfaStatusHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	var provider, loginID string
	if err := dbAuth.QueryRow(ctx, "SELECT provider, COALESCE(email, '') FROM users WHERE id = $1", userID).Scan(&provider, &loginID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "状態を読めませんでした。"})
		return
	}
	enabled, err := mfaEnabled(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "状態を読めませんでした。"})
		return
	}
	var left int
	if enabled {
		_ = dbAuth.QueryRow(ctx, "SELECT count(*) FROM auth_recovery_codes WHERE user_id = $1 AND used_at IS NULL", userID).Scan(&left)
	}
	c.JSON(http.StatusOK, gin.H{
		"available":           mfaAvailable() && provider == "local",
		"enabled":             enabled,
		"recovery_codes_left": left,
		"provider":            provider,
		// ローカルのアカウントはユーザー名（以前のアカウントはメールアドレス）。パスワード管理アプリに渡す
		"login_id":             loginID,
		"must_change_password": mustChangePassword(ctx, userID),
	})
}

// mfaSetupHandler: POST /api/auth/mfa/setup
func mfaSetupHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	if !mfaAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "二段階認証はまだ使えません（サーバーの設定待ち）。"})
		return
	}
	var email, provider string
	if err := dbAuth.QueryRow(ctx, "SELECT email, provider FROM users WHERE id = $1", userID).Scan(&email, &provider); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if provider != "local" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Google でログインするアカウントでは、Google の二段階認証を使ってください。"})
		return
	}
	if enabled, err := mfaEnabled(ctx, userID); err != nil || enabled {
		c.JSON(http.StatusConflict, gin.H{"error": "二段階認証はもう有効です。"})
		return
	}
	secret, err := newTOTPSecret()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	enc, err := encryptMFASecret(userID, secret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if err := redisClient.Set(ctx, mfaSetupKey(userID), hex.EncodeToString(enc), mfaSetupTTL).Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"secret":      b32.EncodeToString(secret),
		"otpauth_uri": totpURI(secret, email),
		"expires_in":  int(mfaSetupTTL / time.Second),
	})
}

// mfaEnableHandler: POST /api/auth/mfa/enable {password, code}
func mfaEnableHandler(c *gin.Context) {
	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Password == "" || req.Code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "パスワードと 6 桁のコードを入れてください。"})
		return
	}
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	email, ok := checkCurrentPassword(c, userID, req.Password)
	if !ok {
		return
	}
	encHex, err := redisClient.Get(ctx, mfaSetupKey(userID)).Result()
	if errors.Is(err, redis.Nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "設定の有効期限（10 分）が切れました。最初からやり直してください。"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	enc, err := hex.DecodeString(encHex)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	secret, err := decryptMFASecret(userID, enc)
	if err != nil {
		log.Printf("ERROR: decrypt pending mfa secret: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	step, ok := verifyTOTP(secret, req.Code, time.Now(), 0)
	if !ok {
		recordLoginFailure(ctx, email)
		c.JSON(http.StatusBadRequest, gin.H{"error": "コードが合いません。認証アプリの今のコードを入れてください（スマホの時刻がずれていると合いません）。"})
		return
	}
	tag, err := dbAuth.Exec(ctx,
		"INSERT INTO auth_mfa (user_id, secret_enc, last_step) VALUES ($1, $2, $3) ON CONFLICT (user_id) DO NOTHING",
		userID, enc, step)
	if err != nil {
		log.Printf("ERROR: enable mfa: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "二段階認証はもう有効です。"})
		return
	}
	redisClient.Del(ctx, mfaSetupKey(userID))
	codes, err := replaceRecoveryCodes(ctx, userID)
	if err != nil {
		log.Printf("ERROR: create recovery codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "有効にしましたが、予備コードを作れませんでした。予備コードの作り直しをしてください。"})
		return
	}
	// 有効にする前からログインしていたほかの端末（乗っ取られていたかもしれない）は切る
	current, _ := currentSessionID(c)
	n, err := revokeSessions(ctx, "user_id = $1 AND id <> $2", userID, current)
	if err != nil {
		log.Printf("WARN: revoke sessions after enabling mfa: %v", err)
	}
	revokeAuroraGrants(ctx, userID, "mfa enabled")
	log.Printf("INFO: mfa enabled for %s (other sessions revoked: %d)", userID, n)
	c.JSON(http.StatusOK, gin.H{"enabled": true, "recovery_codes": codes, "revoked_sessions": n})
}

// requirePasswordAndSecondFactor は「外す」「予備コードを作り直す」の前に、パスワードと 2 段目を確かめる。
func requirePasswordAndSecondFactor(c *gin.Context) (uuid.UUID, bool) {
	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Password == "" || req.Code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "パスワードと、6 桁のコードか予備コードを入れてください。"})
		return uuid.Nil, false
	}
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	email, ok := checkCurrentPassword(c, userID, req.Password)
	if !ok {
		return uuid.Nil, false
	}
	if enabled, err := mfaEnabled(ctx, userID); err != nil || !enabled {
		c.JSON(http.StatusBadRequest, gin.H{"error": "二段階認証は有効になっていません。"})
		return uuid.Nil, false
	}
	ok, _, err := checkSecondFactor(ctx, userID, req.Code)
	if err != nil {
		log.Printf("ERROR: check second factor: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return uuid.Nil, false
	}
	if !ok {
		recordLoginFailure(ctx, email)
		c.JSON(http.StatusBadRequest, gin.H{"error": "コードが合いません。"})
		return uuid.Nil, false
	}
	return userID, true
}

// mfaDisableHandler: POST /api/auth/mfa/disable {password, code}
func mfaDisableHandler(c *gin.Context) {
	userID, ok := requirePasswordAndSecondFactor(c)
	if !ok {
		return
	}
	if err := disableMFA(c.Request.Context(), userID); err != nil {
		log.Printf("ERROR: disable mfa: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	log.Printf("INFO: mfa disabled for %s", userID)
	c.JSON(http.StatusOK, gin.H{"enabled": false})
}

// mfaRecoveryCodesHandler: POST /api/auth/mfa/recovery-codes {password, code}
func mfaRecoveryCodesHandler(c *gin.Context) {
	userID, ok := requirePasswordAndSecondFactor(c)
	if !ok {
		return
	}
	codes, err := replaceRecoveryCodes(c.Request.Context(), userID)
	if err != nil {
		log.Printf("ERROR: regenerate recovery codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"recovery_codes": codes})
}

// ---- ログインの 2 段目 ----

func challengeKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "mfa_challenge:" + hex.EncodeToString(sum[:])
}

// createMFAChallenge はパスワードが合ったあとに、2 段目を待つための短い引換券を作る。
func createMFAChallenge(ctx context.Context, userID uuid.UUID, email string) (string, error) {
	token, err := randomURLToken(32)
	if err != nil {
		return "", err
	}
	if err := redisClient.Set(ctx, challengeKey(token), userID.String()+"|"+email, mfaChallengeTTL).Err(); err != nil {
		return "", err
	}
	return token, nil
}

// loginMFAHandler: POST /api/auth/login/mfa {mfa_token, code} → 200 {token, must_change_password, used_recovery_code}
func loginMFAHandler(c *gin.Context) {
	var req struct {
		MFAToken string `json:"mfa_token"`
		Code     string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.MFAToken == "" || len(req.MFAToken) > 128 || req.Code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "コードを入れてください。"})
		return
	}
	ctx := c.Request.Context()
	key := challengeKey(req.MFAToken)
	val, err := redisClient.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "時間が切れました。もう一度ログインしてください。", "retryable": false})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	idStr, email, _ := strings.Cut(val, "|")
	userID, err := uuid.Parse(idStr)
	if err != nil {
		redisClient.Del(ctx, key)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "もう一度ログインしてください。"})
		return
	}
	if blocked, retry := loginLockedOut(ctx, email); blocked {
		redisClient.Del(ctx, key)
		respondLockedOut(c, retry)
		return
	}
	// 引換券 1 枚あたりの試行回数
	tries, err := incrWithTTL(ctx, key+":tries", mfaChallengeTTL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	if tries > mfaChallengeMaxTries {
		redisClient.Del(ctx, key, key+":tries")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "間違いが続いたので、もう一度ログインからやり直してください。"})
		return
	}

	ok, usedRecovery, err := checkSecondFactor(ctx, userID, req.Code)
	if err != nil {
		log.Printf("ERROR: login mfa check: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	if !ok {
		recordLoginFailure(ctx, email)
		left := max(0, mfaChallengeMaxTries-int(tries))
		if left == 0 {
			redisClient.Del(ctx, key, key+":tries")
			c.JSON(http.StatusUnauthorized, gin.H{"error": "間違いが続いたので、もう一度ログインからやり直してください。", "retryable": false})
			return
		}
		// retryable=true なら同じ引換券でもう一度コードを入れられる（画面はコード入力のまま）
		c.JSON(http.StatusUnauthorized, gin.H{"error": fmt.Sprintf("コードが合いません（あと %d 回）。", left), "retryable": true})
		return
	}
	redisClient.Del(ctx, key, key+":tries")

	var (
		username  string
		isAdmin   bool
		status    string
		createdAt time.Time
	)
	err = dbAuth.QueryRow(ctx, "SELECT COALESCE(username, ''), COALESCE(is_admin, FALSE), status, created_at FROM users WHERE id = $1", userID).
		Scan(&username, &isAdmin, &status, &createdAt)
	if err != nil || !isLoginAllowedStatus(status) {
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントは使えません（削除済みか、止められています）。"})
		return
	}
	// admin_only：コードが通ったあとで断る（切り替えの前に出た引換券でも入れないように）。失敗の数は消さない
	if allowed, err := localSessionAllowed(ctx, dbAuth, userID, isAdmin); err != nil {
		log.Printf("ERROR: admin_only check on login mfa: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	} else if !allowed {
		c.JSON(http.StatusForbidden, gin.H{"error": adminOnlyMsg, "code": "admin_only"})
		return
	}
	clearLoginFailures(ctx, email)
	if usedRecovery {
		log.Printf("INFO: user %s logged in with a recovery code", userID)
	}
	respondWithLogin(c, http.StatusOK, sessionUser{ID: userID, Username: username, IsAdmin: isAdmin, CreatedAt: createdAt}, gin.H{"used_recovery_code": usedRecovery})
}
