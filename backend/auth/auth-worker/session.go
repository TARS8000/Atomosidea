package main

// ログイン状態（セッション）の管理。
//
// - アクセストークン（JWT）は短命（既定 15 分、ACCESS_TOKEN_TTL_MINUTES）。各サービスはこれまでどおり JWT だけを見る。
// - 更新用トークンは HttpOnly Cookie（atm_refresh、Path=/api/auth、SameSite=Strict）に入れ、JavaScript からは読めない。
//   値は "<セッション ID>.<乱数>" で、DB には乱数の SHA-256 だけを置く。
// - POST /api/auth/refresh のたびに更新用トークンを作り直す（ローテーション）。
//   - 同じセッションの更新が同時に来たら、後のほうは行ロックを待たずに 409 を返し、少し待って送り直してもらう。
//   - 作り直してから refreshReuseGrace の間に「1 つ前」のトークンが来たら、応答を受け取れなかった（通信が切れた）か、
//     同時に送られたものとみなして、もう一度作り直して渡す（1 つ前 := 今、今 := 新しいもの）。
//   - 猶予を過ぎた 1 つ前のトークンは盗用とみなし、そのセッションを消す。
//   - それ以外の値（でたらめ、または 2 つ以上前）は 401 を返すだけで消さない（セッション ID は JWT に入っていて
//     秘密ではないので、これで消すと他人を好きにログアウトさせられてしまう）。
// - セッションは最後に使ってから REFRESH_TOKEN_TTL_DAYS 日（既定 30）で切れ、ログインから
//   SESSION_MAX_DAYS 日（既定 90）たつと使い続けていても切れる。
// - セッションを消すときは、そのセッションで出したまだ有効なアクセストークンの jti を全部ブロックリストに入れる
//   （Redis の sess_jti:<セッション ID> に控えておく。他のサービスもブロックリストを見るので、すぐ使えなくなる）。

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const refreshCookieName = "atm_refresh"
const refreshCookiePath = "/api/auth"
const refreshReuseGrace = 60 * time.Second

// authSchemaSQL は auth-worker が起動時に作るテーブル。users は DB のスーパーユーザーの持ち物で
// アプリのロールからは ALTER できないので、列を足す代わりに user_id で結ぶ別のテーブルにしている
// （外部キーも張れないので、アカウント削除のときは deleteAuthExtras で消す）。
const authSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_sessions (
    id                  UUID PRIMARY KEY,
    user_id             UUID NOT NULL,
    token_hash          BYTEA NOT NULL,
    prev_token_hash     BYTEA,
    rotated_at          TIMESTAMPTZ,
    access_jti          TEXT NOT NULL DEFAULT '',
    access_expires_at   TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at          TIMESTAMPTZ NOT NULL,
    absolute_expires_at TIMESTAMPTZ NOT NULL,
    user_agent          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS auth_sessions_user_idx ON auth_sessions (user_id);

CREATE TABLE IF NOT EXISTS auth_mfa (
    user_id    UUID PRIMARY KEY,
    secret_enc BYTEA NOT NULL,
    enabled_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_step  BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS auth_recovery_codes (
    user_id   UUID NOT NULL,
    code_hash BYTEA NOT NULL,
    used_at   TIMESTAMPTZ,
    PRIMARY KEY (user_id, code_hash)
);

-- 削除したアカウントのユーザー名（別の人が同じ名前で登録して、なりすませないように。account.go）
CREATE TABLE IF NOT EXISTS auth_retired_login_ids (
    login_id   TEXT PRIMARY KEY,
    retired_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS auth_password_state (
    user_id     UUID PRIMARY KEY,
    must_change BOOLEAN NOT NULL DEFAULT FALSE,
    changed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// ensureAuthSchema は起動時に一度呼ぶ。
func ensureAuthSchema(ctx context.Context) error {
	if _, err := dbAuth.Exec(ctx, authSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, auroraSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, moveSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, choiceSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, homeLinkSchemaSQL); err != nil {
		return err
	}
	if err := ensureHomesSchema(ctx); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, closingSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, nameSchemaSQL); err != nil {
		return err
	}
	_, err := dbAuth.Exec(ctx, backupSchemaSQL)
	return err
}

// envDuration は環境変数を unit 単位の正の整数として読む（max を超える値は max にする）。
func envDuration(name string, def time.Duration, unit time.Duration, max int64) time.Duration {
	if v, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil && v > 0 {
		if v > max {
			v = max
		}
		return time.Duration(v) * unit
	}
	return def
}

func accessTokenTTL() time.Duration {
	return envDuration("ACCESS_TOKEN_TTL_MINUTES", 15*time.Minute, time.Minute, 24*60)
}

func refreshIdleTTL() time.Duration {
	return envDuration("REFRESH_TOKEN_TTL_DAYS", 30*24*time.Hour, 24*time.Hour, 3650)
}

func sessionMaxAge() time.Duration {
	return envDuration("SESSION_MAX_DAYS", 90*24*time.Hour, 24*time.Hour, 3650)
}

func hashSecret(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// splitRefreshToken は "<セッション ID>.<乱数>" を分ける。形が違えば ok=false。
func splitRefreshToken(v string) (uuid.UUID, string, bool) {
	if len(v) > 200 {
		return uuid.Nil, "", false
	}
	idPart, secret, found := strings.Cut(v, ".")
	if !found || len(secret) < 32 {
		return uuid.Nil, "", false
	}
	id, err := uuid.Parse(idPart)
	if err != nil {
		return uuid.Nil, "", false
	}
	return id, secret, true
}

func setRefreshCookie(c *gin.Context, value string, maxAge time.Duration) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     refreshCookieName,
		Value:    value,
		Path:     refreshCookiePath,
		MaxAge:   int(maxAge / time.Second),
		HttpOnly: true,
		Secure:   cookieSecure,
		SameSite: http.SameSiteStrictMode,
	})
}

func clearRefreshCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     refreshCookieName,
		Value:    "",
		Path:     refreshCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cookieSecure,
		SameSite: http.SameSiteStrictMode,
	})
}

func clientUserAgent(c *gin.Context) string {
	ua := strings.TrimSpace(c.GetHeader("User-Agent"))
	if len(ua) > 300 {
		ua = ua[:300]
	}
	return strings.ToValidUTF8(ua, "")
}

// sessionUser はトークンを作るのに要るユーザーの情報（CreatedAt は「作ったばかりのアカウント」の制限に使う）。
type sessionUser struct {
	ID        uuid.UUID
	Username  string
	IsAdmin   bool
	CreatedAt time.Time
	// Home・HomeSub・GrantID は共通ログイン（aurora_b.go）で入ったときだけ。JWT に home を入れ、isAdmin は必ず false にする。
	// HomeSub はどのホームの行から入ったか（ホームの表。Docs/AuroraLoginMultiHome.md 4.1）
	Home    string
	HomeSub uuid.UUID
	GrantID uuid.UUID
}

// ---- セッションで出したアクセストークンの控え（消すときに全部ブロックリストへ入れる） ----

func sessionJTIKey(sid uuid.UUID) string { return "sess_jti:" + sid.String() }

// trackSessionJTI はセッションで出したアクセストークンの jti を控える（トークンが切れるころに控えも消える）。
func trackSessionJTI(ctx context.Context, sid uuid.UUID, jti string) {
	key := sessionJTIKey(sid)
	pipe := redisClient.TxPipeline()
	pipe.SAdd(ctx, key, jti)
	pipe.Expire(ctx, key, accessTokenTTL()+time.Minute)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("WARN: failed to track session jti: %v", err)
	}
}

// blocklistJTI はアクセストークンを期限まで使えなくする（他のサービスもこのキーを見る）。
func blocklistJTI(ctx context.Context, jti string, exp time.Time) {
	ttl := time.Until(exp)
	if jti == "" || ttl <= 0 {
		return
	}
	if err := redisClient.Set(ctx, fmt.Sprintf("blocklist:%s", jti), true, ttl).Err(); err != nil {
		log.Printf("WARN: failed to blocklist jti: %v", err)
	}
}

// blocklistSession は消したセッションで出したアクセストークンを全部使えなくする。
func blocklistSession(ctx context.Context, sid uuid.UUID, lastJTI string, lastExp *time.Time) {
	if lastExp != nil {
		blocklistJTI(ctx, lastJTI, *lastExp)
	}
	jtis, err := redisClient.SMembers(ctx, sessionJTIKey(sid)).Result()
	if err != nil {
		log.Printf("WARN: failed to read session jtis: %v", err)
		return
	}
	exp := time.Now().Add(accessTokenTTL())
	for _, j := range jtis {
		if j != lastJTI {
			blocklistJTI(ctx, j, exp)
		}
	}
	redisClient.Del(ctx, sessionJTIKey(sid))
}

// revokedSession は DELETE ... RETURNING で消したセッションの情報。
type revokedSession struct {
	id  uuid.UUID
	jti string
	exp *time.Time
}

type rowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func deleteSessions(ctx context.Context, q rowQuerier, where string, args ...any) ([]revokedSession, error) {
	rows, err := q.Query(ctx, "DELETE FROM auth_sessions WHERE "+where+" RETURNING id, access_jti, access_expires_at", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []revokedSession
	for rows.Next() {
		var r revokedSession
		if err := rows.Scan(&r.id, &r.jti, &r.exp); err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// revokeSessions は条件に合うセッションを消し、それぞれで出したアクセストークンも使えなくする。
// where は "user_id = $1" のような条件（呼び出し側で固定の文字列だけを渡す）。
func revokeSessions(ctx context.Context, where string, args ...any) (int, error) {
	list, err := deleteSessions(ctx, dbAuth, where, args...)
	for _, r := range list {
		blocklistSession(ctx, r.id, r.jti, r.exp)
	}
	return len(list), err
}

// issueTokens は新しいセッションを作り、更新用 Cookie を付けて、アクセストークンを返す。
// 共通ログインのセッション（u.Home がある）は、ログインからの最長を AURORA_LOGIN_SESSION_MAX_DAYS（既定 30 日）にし、
// auth_aurora_sessions にも控える（更新のたびに鯖A に許可を聞くため）。
// errAuroraAccountSwitched は、共通ログインのセッションを作ろうとしたとき、アカウントがもうほかの鯖のアカウントでなかった（救済した）。
var errAuroraAccountSwitched = errors.New("aurora account was switched to a local account")

// errAuroraHomeRemoved は、入ってきたホームの行が、セッションを作る前に外された・付け替えられた。
var errAuroraHomeRemoved = errors.New("aurora home was removed from the account")

func issueTokens(c *gin.Context, u sessionUser) (string, uuid.UUID, error) {
	ctx := c.Request.Context()
	sid, err := uuid.NewRandom()
	if err != nil {
		return "", uuid.Nil, err
	}
	secret, err := randomURLToken(32)
	if err != nil {
		return "", uuid.Nil, err
	}
	now := time.Now()
	maxAge := sessionMaxAge()
	if u.Home != "" && aurora.sessMax < maxAge {
		maxAge = aurora.sessMax
	}
	absolute := now.Add(maxAge)
	expires := minTime(now.Add(refreshIdleTTL()), absolute)

	var token, jti string
	var accessExp time.Time
	if u.Home != "" {
		token, jti, accessExp, err = generateAuroraJWT(u.ID, u.Username, sid, u.CreatedAt, u.Home)
	} else {
		token, jti, accessExp, err = generateJWT(u.ID, u.Username, u.IsAdmin, sid, u.CreatedAt)
	}
	if err != nil {
		return "", uuid.Nil, err
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return "", uuid.Nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // コミット後の Rollback は何もしない
	_, err = tx.Exec(ctx,
		`INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at, user_agent)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		sid, u.ID, hashSecret(secret), jti, accessExp, expires, absolute, clientUserAgent(c))
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("insert session: %w", err)
	}
	if u.Home != "" {
		// 救済（Docs/AuroraLoginMove.md 7 章）と重なったとき：アカウントがまだほかの鯖のアカウントのままかを、行を FOR SHARE で読んで確かめる。
		// 救済が先に COMMIT していれば断る。こちらが先なら、救済は行のロックを待ってから、このセッションも消す
		// 入ってきたホームの行も、まだ入口（ok）かを同じく FOR SHARE で読む（管理者が外す・本人が外すと同時のとき。Docs/AuroraLoginMultiHome.md 4.2.5）
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM users u JOIN auth_aurora_accounts a ON a.user_id = u.id
			WHERE u.id = $1 AND u.provider = 'aurora' AND a.home_state NOT IN ('rescued', 'superseded') FOR SHARE OF u, a`, u.ID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", uuid.Nil, errAuroraAccountSwitched
		}
		if err != nil {
			return "", uuid.Nil, fmt.Errorf("check aurora account: %w", err)
		}
		var state string
		err = tx.QueryRow(ctx, `SELECT state FROM auth_aurora_account_homes WHERE user_id = $1 AND home_node_id = $2 AND home_user_id = $3 FOR SHARE`,
			u.ID, u.Home, u.HomeSub).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != "ok") {
			return "", uuid.Nil, errAuroraHomeRemoved
		}
		if err != nil {
			return "", uuid.Nil, fmt.Errorf("check aurora home: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_sessions (session_id, user_id, home_node_id, grant_id) VALUES ($1, $2, $3, $4)`,
			sid, u.ID, u.Home, u.GrantID); err != nil {
			return "", uuid.Nil, fmt.Errorf("insert aurora session: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", uuid.Nil, err
	}
	trackSessionJTI(ctx, sid, jti)
	setRefreshCookie(c, sid.String()+"."+secret, time.Until(expires))
	return token, sid, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// respondWithLogin はログイン（登録・Google・二段階認証のあと）を終えて、アクセストークンを返す。
func respondWithLogin(c *gin.Context, status int, u sessionUser, extra gin.H) {
	// admin_only の作品鯖では、共通ログインでないセッションは管理者と救済した人にだけ出す（Docs/AuroraLoginIdServer.md 1.2）。
	// 口ごとにも断っているが、新しい口が増えても漏れないよう、セッションを作る手前でも断る
	if u.Home == "" {
		allowed, err := localSessionAllowed(c.Request.Context(), dbAuth, u.ID, u.IsAdmin)
		if err != nil {
			log.Printf("ERROR: admin_only check for %s: %v", u.ID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
			return
		}
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": adminOnlyMsg, "code": "admin_only"})
			return
		}
	}
	token, _, err := issueTokens(c, u)
	if err != nil {
		log.Printf("ERROR: failed to issue session for %s: %v", u.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	body := gin.H{"token": token, "must_change_password": mustChangePassword(c.Request.Context(), u.ID)}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(status, body)
}

// mustChangePassword は、管理者が出した仮パスワードのままなら true を返す。
func mustChangePassword(ctx context.Context, userID uuid.UUID) bool {
	var must bool
	err := dbAuth.QueryRow(ctx, "SELECT must_change FROM auth_password_state WHERE user_id = $1", userID).Scan(&must)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("WARN: could not read password state for %s: %v", userID, err)
	}
	return must
}

// isLockNotAvailable は FOR UPDATE NOWAIT でロックを取れなかったときのエラーか。
func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

// refreshHandler: POST /api/auth/refresh（本文なし、Cookie だけ）→ 200 {"token", "must_change_password"}
// 401 は「もう一度ログインが要る」、409 は「同じセッションの更新が同時に来たので、少し待って送り直す」。
func refreshHandler(c *gin.Context) {
	raw, err := c.Cookie(refreshCookieName)
	if err != nil || raw == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ログインしてください。"})
		return
	}
	sid, secret, ok := splitRefreshToken(raw)
	if !ok {
		clearRefreshCookie(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ログインしてください。"})
		return
	}

	ctx := c.Request.Context()
	failed := func() {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログイン状態の更新に失敗しました。"})
	}
	// 共通ログインのセッションなら、先に鯖A に許可を聞く（ネットワーク越しなので、行ロックを取る前に。aurora_b.go）
	verdict, err := auroraRefreshVerdict(ctx, sid)
	if err != nil {
		log.Printf("ERROR: refresh aurora check: %v", err)
		failed()
		return
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		log.Printf("ERROR: refresh begin tx: %v", err)
		failed()
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // コミット後の Rollback は何もしない

	// endSession はこのセッションを消し（出したアクセストークンも止める）、401 を返す。
	endSession := func(msg string) {
		list, err := deleteSessions(ctx, tx, "id = $1", sid)
		if err == nil && tx.Commit(ctx) == nil {
			for _, r := range list {
				blocklistSession(ctx, r.id, r.jti, r.exp)
			}
		}
		clearRefreshCookie(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": msg})
	}

	var (
		userID                 uuid.UUID
		tokenHash, prevHash    []byte
		rotatedAt              *time.Time
		expiresAt, absoluteExp time.Time
	)
	// ロックを待たない（待つあいだ DB の接続を握りっぱなしにしないため）。取れなければ 409 で送り直してもらう
	err = tx.QueryRow(ctx,
		`SELECT user_id, token_hash, prev_token_hash, rotated_at, expires_at, absolute_expires_at
		   FROM auth_sessions WHERE id = $1 FOR UPDATE NOWAIT`, sid).
		Scan(&userID, &tokenHash, &prevHash, &rotatedAt, &expiresAt, &absoluteExp)
	if isLockNotAvailable(err) {
		c.JSON(http.StatusConflict, gin.H{"error": "retry"})
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		clearRefreshCookie(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ログインの有効期限が切れました。もう一度ログインしてください。"})
		return
	}
	if err != nil {
		log.Printf("ERROR: refresh lookup: %v", err)
		failed()
		return
	}

	now := time.Now()
	presented := hashSecret(secret)
	switch {
	case subtle.ConstantTimeCompare(presented, tokenHash) == 1:
		// 今のトークン。下で作り直す
	case prevHash != nil && subtle.ConstantTimeCompare(presented, prevHash) == 1 &&
		rotatedAt != nil && now.Sub(*rotatedAt) < refreshReuseGrace:
		// 1 つ前のトークン（応答を受け取れなかった、または同時に送られた）。もう一度作り直して渡す。
		// 下の UPDATE で「1 つ前」は今のトークンになるので、先に届いたほうの Cookie も猶予のあいだは使える
	case prevHash != nil && subtle.ConstantTimeCompare(presented, prevHash) == 1:
		// 猶予を過ぎた 1 つ前のトークン。本物が 2 か所で使われている＝盗まれた可能性があるので、セッションごと消す
		log.Printf("WARN: refresh token reuse detected for session %s (user %s); revoking session", sid, userID)
		endSession("安全のためログアウトしました。もう一度ログインしてください。")
		return
	default:
		// でたらめな値（またはもっと古いトークン）。セッション ID は JWT に入っていて秘密ではないので、
		// これだけでセッションを消すと、他人を好きにログアウトさせられてしまう。消さずに断るだけにする
		clearRefreshCookie(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ログインの有効期限が切れました。もう一度ログインしてください。"})
		return
	}

	if now.After(expiresAt) || now.After(absoluteExp) {
		endSession("ログインの有効期限が切れました。もう一度ログインしてください。")
		return
	}
	if verdict.revoke != "" {
		// ホーム鯖で許可が無効になった・ログイン共有が止まった。このアカウントのセッションを消す
		_ = tx.Rollback(ctx)
		endAuroraUser(ctx, sid, verdict)
		clearRefreshCookie(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ホーム鯖でのログインの許可が無くなりました。もう一度ログインしてください。"})
		return
	}

	// ユーザーの今の状態から作る（管理者を外された・アカウントを止められた、がすぐ効くように）
	var (
		username  sql.NullString
		isAdmin   bool
		status    string
		createdAt time.Time
	)
	var provider sql.NullString
	err = tx.QueryRow(ctx, "SELECT username, COALESCE(is_admin, FALSE), status, created_at, provider FROM users WHERE id = $1", userID).
		Scan(&username, &isAdmin, &status, &createdAt, &provider)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !isLoginAllowedStatus(status)) {
		endSession("このアカウントは使えません。")
		return
	}
	if err == nil && provider.String != "aurora" && verdict.aurora {
		// 共通ログインのセッションなのに、アカウントはもうこの鯖のふつうのアカウント（救済した。Docs/AuroraLoginMove.md 7.5）。
		// 鯖A の許可で入ったログインを、ふつうのログインとして続けない
		log.Printf("WARN: refresh: aurora session %s of a non-aurora account %s (rescued?); ending session", sid, userID)
		endSession("このアカウントは、この鯖のふつうのアカウントに切り替えました。ユーザー名とパスワードで入ってください。")
		return
	}
	if err == nil && provider.String == "aurora" && !verdict.aurora {
		// ほかの鯖のアカウントなのに、共通ログインの控え（auth_aurora_sessions）が無い。
		// 鯖A に許可を聞けないので、ふつうのセッションとして続けず、閉じる側に倒す
		log.Printf("WARN: refresh: aurora account %s without aurora session %s; ending session", userID, sid)
		endSession("ログインの有効期限が切れました。もう一度ログインしてください。")
		return
	}
	if err != nil {
		log.Printf("ERROR: refresh user lookup: %v", err)
		failed()
		return
	}
	if !verdict.aurora {
		// admin_only：管理者・救済した人でないローカル・Google のセッションは、作り直さずに消す（Docs/AuroraLoginIdServer.md 1.2）
		allowed, err := localSessionAllowed(ctx, tx, userID, isAdmin)
		if err != nil {
			log.Printf("ERROR: refresh admin_only check: %v", err)
			failed()
			return
		}
		if !allowed {
			endSession(adminOnlyMsg)
			return
		}
	}

	newSecret, err := randomURLToken(32)
	if err != nil {
		failed()
		return
	}
	var token, jti string
	var accessExp time.Time
	if verdict.aurora {
		token, jti, accessExp, err = generateAuroraJWT(userID, username.String, sid, createdAt, verdict.home)
	} else {
		token, jti, accessExp, err = generateJWT(userID, username.String, isAdmin, sid, createdAt)
	}
	if err != nil {
		failed()
		return
	}
	newExpires := minTime(now.Add(refreshIdleTTL()), absoluteExp)
	_, err = tx.Exec(ctx,
		`UPDATE auth_sessions
		    SET prev_token_hash = token_hash, token_hash = $2, rotated_at = $3, last_used_at = $3,
		        expires_at = $4, access_jti = $5, access_expires_at = $6
		  WHERE id = $1`,
		sid, hashSecret(newSecret), now, newExpires, jti, accessExp)
	if err != nil {
		log.Printf("ERROR: refresh rotate: %v", err)
		failed()
		return
	}
	if err := tx.Commit(ctx); err != nil {
		log.Printf("ERROR: refresh commit: %v", err)
		failed()
		return
	}
	trackSessionJTI(ctx, sid, jti)
	setRefreshCookie(c, sid.String()+"."+newSecret, time.Until(newExpires))
	c.JSON(http.StatusOK, gin.H{"token": token, "must_change_password": mustChangePassword(ctx, userID)})
}

// currentSessionID は authMiddleware が置いたセッション ID（古いトークンには無い）。
func currentSessionID(c *gin.Context) (uuid.UUID, bool) {
	v, ok := c.Get("sessionID")
	if !ok {
		return uuid.Nil, false
	}
	id, ok := v.(uuid.UUID)
	return id, ok
}

// listSessionsHandler: GET /api/auth/sessions → ログイン中の端末の一覧
func listSessionsHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	current, _ := currentSessionID(c)
	rows, err := dbAuth.Query(c.Request.Context(),
		`SELECT id, created_at, last_used_at, user_agent FROM auth_sessions
		  WHERE user_id = $1 AND expires_at > now() ORDER BY last_used_at DESC LIMIT 100`, userID)
	if err != nil {
		log.Printf("ERROR: list sessions: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "一覧を読めませんでした。"})
		return
	}
	defer rows.Close()
	type item struct {
		ID         string    `json:"id"`
		CreatedAt  time.Time `json:"created_at"`
		LastUsedAt time.Time `json:"last_used_at"`
		UserAgent  string    `json:"user_agent"`
		Current    bool      `json:"current"`
	}
	list := []item{}
	for rows.Next() {
		var it item
		var id uuid.UUID
		if err := rows.Scan(&id, &it.CreatedAt, &it.LastUsedAt, &it.UserAgent); err != nil {
			log.Printf("ERROR: scan session: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "一覧を読めませんでした。"})
			return
		}
		it.ID = id.String()
		it.Current = id == current
		list = append(list, it)
	}
	c.JSON(http.StatusOK, gin.H{"sessions": list})
}

// deleteSessionHandler: DELETE /api/auth/sessions/:id → その端末をログアウトさせる
func deleteSessionHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	sid, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id が正しくありません。"})
		return
	}
	n, err := revokeSessions(c.Request.Context(), "id = $1 AND user_id = $2", sid, userID)
	if err != nil {
		log.Printf("ERROR: delete session: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログアウトさせられませんでした。"})
		return
	}
	if n == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	if current, ok := currentSessionID(c); ok && current == sid {
		clearRefreshCookie(c)
	}
	c.JSON(http.StatusOK, gin.H{"revoked": n})
}

// revokeOtherSessionsHandler: POST /api/auth/sessions/revoke-others → この端末以外を全部ログアウトさせる
func revokeOtherSessionsHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	current, _ := currentSessionID(c) // 古いトークン（セッション無し）なら uuid.Nil で、全部消える
	n, err := revokeSessions(c.Request.Context(), "user_id = $1 AND id <> $2", userID, current)
	if err != nil {
		log.Printf("ERROR: revoke other sessions: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログアウトさせられませんでした。"})
		return
	}
	// ほかの鯖へのログインの許可も取り消す（共通ログイン。ほかの鯖のログインも次の確かめで切れる）
	revokeAuroraGrants(c.Request.Context(), userID, "revoke others")
	c.JSON(http.StatusOK, gin.H{"revoked": n})
}

// deleteAuthExtras はアカウント削除のときに、このファイルのテーブルからそのユーザーの行を消す。
func deleteAuthExtras(ctx context.Context, userID uuid.UUID) error {
	if _, err := revokeSessions(ctx, "user_id = $1", userID); err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM auth_mfa WHERE user_id = $1",
		"DELETE FROM auth_recovery_codes WHERE user_id = $1",
		"DELETE FROM auth_password_state WHERE user_id = $1",
		"DELETE FROM auth_aurora_sessions WHERE user_id = $1",
		// 鯖A として出した許可は取り消した印を残す（鯖B が聞いたとき「gone」と答えるため、行は消さない）
		"UPDATE auth_aurora_grants SET revoked_at = COALESCE(revoked_at, now()), revoked_reason = COALESCE(revoked_reason, 'deleted') WHERE user_id = $1",
		// 予約中の引っ越しは取り消す。決まった引っ越しの行は残す（鯖C が受け取りそこねていたら、あとで受け取れるように。Docs/AuroraLoginMove.md 4.6）
		"UPDATE auth_aurora_moves SET state = 'cancelled', cancelled_at = now(), cancelled_by = 'deleted' WHERE user_id = $1 AND state = 'waiting'",
		// 鯖C として出していた、まだ予約されていない引っ越しの要求は消す
		"DELETE FROM auth_aurora_moves_in WHERE user_id = $1 AND state NOT IN ('waiting', 'done')",
		"DELETE FROM auth_aurora_account_moves WHERE user_id = $1",
		// 選ぶ画面の待ち（M4）。選んだ結果・止めた記録は残す（管理者が戻すときに、消したことが分かるように）
		"DELETE FROM auth_aurora_choices WHERE user_id = $1",
		// ホームを増やす（鯖B）：待ちの行・読んだ証明・帯（Docs/AuroraLoginMultiHome.md 8 章）。ホームの行は残す（作り直さないため）
		"DELETE FROM auth_aurora_account_home_pending WHERE user_id = $1",
		"DELETE FROM auth_aurora_account_home_seen WHERE user_id = $1",
		"DELETE FROM auth_aurora_account_home_notices WHERE user_id = $1",
	} {
		if _, err := dbAuth.Exec(ctx, q, userID); err != nil {
			return err
		}
	}
	return nil
}

// cleanupExpiredSessions は切れたセッションを 1 時間ごとに消す。
func cleanupExpiredSessions(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_sessions WHERE expires_at < now() OR absolute_expires_at < now()"); err != nil {
			log.Printf("WARN: cleanup expired sessions: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// incrWithTTL は Redis のカウンターを 1 増やし、最初の 1 回目だけ期限を付ける（INCR と EXPIRE を 1 つの操作で）。
var incrWithTTLScript = redisScript(`local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)

func incrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	return incrWithTTLScript.Run(ctx, redisClient, []string{key}, ttl.Milliseconds()).Int64()
}
