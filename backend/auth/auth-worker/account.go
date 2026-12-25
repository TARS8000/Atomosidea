package main

// ユーザー名とパスワードのアカウント（登録・ログイン・パスワード変更・管理者の仮パスワード発行）。
//
// - メールアドレスは使わない。ログインには「ユーザー名」（半角の英小文字・数字・_、3〜20 文字、あとで変えられない）を使う。
//   users テーブルはアプリのロールから ALTER できないので、ユーザー名は users.email の列に入れる
//   （provider='local' の行だけ。UNIQUE(provider, email) で重複を防げる）。
//   2026-12 より前にメールアドレスで登録したアカウントは、この列にメールアドレスが入っており、それでログインできる。
// - 画面に出す名前（表示名）は users.username とプロフィールのほうで、ユーザー名とは別（あとで変えられる）。
// - 一般ユーザーの登録は LOCAL_REGISTRATION_ENABLED=true のときだけ受け付ける（作って 7 日未満のアカウントの制限で抑える）。
// - 管理者コードを付けた登録は今までどおり管理者アカウントになる。
// - 登録は接続元 IP ごとに 1 時間 REGISTER_LIMIT_PER_HOUR 回（既定 10）まで、サイト全体でも 1 時間
//   REGISTER_GLOBAL_LIMIT_PER_HOUR 回（既定 50）まで（IP を偽ったり変えたりして数を増やすのを抑える）。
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

// normalizeLoginID はログインに使う名前（ユーザー名、または以前のメールアドレス）をそろえる（大文字・小文字を区別しない）。
func normalizeLoginID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

const minLoginIDLength = 3
const maxLoginIDLength = 20

// reservedLoginIDs は、運営や管理者になりすませないよう、一般の登録では使えないユーザー名。
var reservedLoginIDs = map[string]bool{
	"admin": true, "administrator": true, "root": true, "system": true, "support": true, "staff": true,
	"official": true, "moderator": true, "operator": true, "owner": true, "atomosidea": true, "security": true,
	"help": true, "info": true, "api": true, "null": true, "undefined": true, "anonymous": true, "guest": true,
}

// loginIDProblem は新しく登録するユーザー名に使えなければ理由を返す（normalizeLoginID のあとの値を渡す）。
// 見た目の似た文字や見えない文字でなりすませないよう、半角の英小文字・数字・_ だけにする。
// "@" を含まないので、以前のメールアドレスのアカウントとはぶつからない。
func loginIDProblem(id string, allowReserved bool) string {
	if len(id) < minLoginIDLength || len(id) > maxLoginIDLength {
		return fmt.Sprintf("ユーザー名は %d〜%d 文字にしてください。", minLoginIDLength, maxLoginIDLength)
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_') {
			return "ユーザー名に使えるのは、半角の英字・数字・_（アンダーバー）だけです。"
		}
	}
	if !allowReserved && reservedLoginIDs[id] {
		return "このユーザー名は使えません。別の名前にしてください。"
	}
	return ""
}

// lookupableLoginID は DB の検索に渡してよい文字列か（ログイン用。以前のメールアドレスも通すので、形の正しさまでは見ない）。
func lookupableLoginID(id string) bool {
	return id != "" && len(id) <= 254 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

// passwordProblem は使えないパスワードなら理由を返す。
func passwordProblem(password, loginID string) string {
	if utf8.RuneCountInString(password) < minPasswordLength {
		return fmt.Sprintf("パスワードは %d 文字以上にしてください。", minPasswordLength)
	}
	if len(password) > maxPasswordBytes {
		return fmt.Sprintf("パスワードが長すぎます（半角 %d 文字まで）。", maxPasswordBytes)
	}
	if loginID != "" && strings.EqualFold(password, loginID) {
		return "ユーザー名と同じパスワードは使えません。"
	}
	return ""
}

// usernameProblem は使えない表示名なら理由を返す（users.username とプロフィールの名前。日本語も使える）。
func usernameProblem(name string) string {
	n := utf8.RuneCountInString(name)
	if n == 0 {
		return "表示名を入れてください。"
	}
	if n > maxUsernameRunes {
		return fmt.Sprintf("表示名は %d 文字までにしてください。", maxUsernameRunes)
	}
	// 「@」はほかの鯖のアカウント（名前@鯖の名前）と見分けるために使わせない（Docs/AuroraLogin.md 4.3）
	if strings.ContainsAny(name, "@＠") {
		return "表示名に「@」は使えません。"
	}
	rs := []rune(name)
	for i, r := range rs {
		if emojiJoinerAt(rs, i) {
			continue // 絵文字どうしのつなぎ（「❤‍🔥」など）は使える
		}
		// 字形を選ぶ印（U+FE0E・U+FE0F）は受け取るところで stripEmojiSelectors が先に消す。
		// 制御文字・見えない文字（ゼロ幅スペース、文字の向きを変える U+202E、BOM、字形を選ぶ U+FE0F、ハングルの埋め字など）・
		// 行区切り・私用領域は使えない
		if r == utf8.RuneError || invisibleRune(r) || unicode.In(r, unicode.Cc, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp) {
			return "表示名に使えない文字（見えない文字など）が入っています。"
		}
	}
	return ""
}

func envInt(name string, def int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil && v > 0 {
		return v
	}
	return def
}

// allowRegistration は接続元 IP ごとと、サイト全体の登録回数を数え、どちらかが上限を超えたら false と待ち時間を返す。
// Redis に届かなければ false と 0 を返す（受け付けない）。
func allowRegistration(ctx context.Context, ip string) (bool, time.Duration) {
	sum := sha256.Sum256([]byte(ip))
	limits := []struct {
		key   string
		limit int64
	}{
		{"register_rate:all", envInt("REGISTER_GLOBAL_LIMIT_PER_HOUR", 50)},
		{"register_rate:" + hex.EncodeToString(sum[:8]), envInt("REGISTER_LIMIT_PER_HOUR", 10)},
	}
	for _, l := range limits {
		n, err := incrWithTTL(ctx, l.key, time.Hour)
		if err != nil {
			// 数えられないときは受け付けない（大量登録を止められないため）。待ち時間 0 は「一時的に使えない」
			log.Printf("WARN: register rate limit unavailable: %v", err)
			return false, 0
		}
		if n > l.limit {
			ttl, err := redisClient.PTTL(ctx, l.key).Result()
			if err != nil || ttl <= 0 {
				ttl = time.Minute
			}
			if l.key == "register_rate:all" && n == l.limit+1 {
				log.Printf("WARN: site-wide registration limit reached (%d per hour)", l.limit)
			}
			return false, ttl
		}
	}
	return true, 0
}

// configHandler: GET /api/auth/config → 画面の出し分けに使う（ログイン不要）
func configHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		// admin_only では一般の登録を LOCAL_REGISTRATION_ENABLED に関係なく断るので、画面にも false で返す（I5 の 9）
		"local_registration": localRegistrationEnabled() && !adminOnlyMode(),
		"google_login":       googleOauthConfig != nil,
		"mfa_available":      mfaAvailable(),
		"aurora_login":       auroraConfigInfo(),
		// Docs/AuroraLoginIdServer.md 1.2：admin_only ならログイン画面は「ID 鯖でログイン」を大きく出し、管理者のログインは小さいリンクにする
		"local_login":        localLoginMode(),
		"default_home":       auroraDefaultHome(),
		"admin_registration": !adminRegistrationDisabled(),
		// Docs/AuroraLoginIdServer.md 1.4：id なら画面は作品の画面・メニューを出さない
		"site_role":     siteRole(),
		"google_create": googleCreateAccounts(),
	})
}

// deleteLocalUser はローカルアカウントの行を消し、そのユーザー名を auth_retired_login_ids に控える
// （別の人があとから同じ名前で登録して、なりすませないように）。以前のメールアドレスのアカウントは控えない
// （"@" を含む名前は新しく登録できないので要らず、メールアドレスを残さないため）。
func deleteLocalUser(ctx context.Context, userID uuid.UUID) error {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var loginID string
	err = tx.QueryRow(ctx, "DELETE FROM users WHERE id = $1 AND provider = 'local' RETURNING email", userID).Scan(&loginID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.Contains(loginID, "@") {
		if _, err := tx.Exec(ctx, "INSERT INTO auth_retired_login_ids (login_id) VALUES ($1) ON CONFLICT DO NOTHING", loginID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// registerHandler: POST /api/auth/register {username, password, display_name?, adminCode?}
// username はログインに使うユーザー名、display_name は画面に出す名前（省略したらユーザー名と同じ）。
// 成功すればそのままログインした状態にして 201 {token} を返す。
func registerHandler(c *gin.Context) {
	var req struct {
		Username    string `json:"username"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
		AdminCode   string `json:"adminCode"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力の形式が正しくありません。"})
		return
	}

	wantsAdmin := req.AdminCode != ""
	if wantsAdmin && adminRegistrationDisabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では管理者の登録を止めています。"})
		return
	}
	// admin_only の作品鯖は、一般の登録を LOCAL_REGISTRATION_ENABLED に関係なく断る（Docs/AuroraLoginIdServer.md 1.2）
	if !wantsAdmin && adminOnlyMode() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では登録を受け付けていません。ID 鯖でアカウントを作り、「ID 鯖でログイン」から入ってください。", "code": "admin_only"})
		return
	}
	if !wantsAdmin && !localRegistrationEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": "ユーザー名での登録は今は受け付けていません。"})
		return
	}

	// 予約された名前（admin など）は、管理者コードが合ったときだけ使える（コードの照合はあとでする）
	loginID := normalizeLoginID(req.Username)
	if msg := loginIDProblem(loginID, wantsAdmin); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	if msg := passwordProblem(req.Password, loginID); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	username := stripEmojiSelectors(req.DisplayName)
	if username == "" {
		username = loginID
	}
	if msg := usernameProblem(username); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	// 回数は形の正しい申し込みだけ数える（壊れたリクエストで他の人の登録枠を使い切られないように）。
	// 管理者コードの総当たりもここで止まるよう、コードの照合より先に数える
	if ok, retry := allowRegistration(c.Request.Context(), clientIP(c)); !ok {
		if retry <= 0 {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは登録を受け付けられません。しばらくしてからお試しください。"})
			return
		}
		c.Header("Retry-After", strconv.Itoa(int(retry/time.Second)+1))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "登録が集中しています。しばらくしてからお試しください。"})
		return
	}

	// 管理者コードが入っていれば管理者の登録。入力されたコードはログに残さない。
	// タイミング攻撃でコードを推測されないよう定数時間比較を使う。サーバー側のコードが未設定なら常に拒否する
	isAdmin := false
	if wantsAdmin {
		if adminRegistrationCode == "" || subtle.ConstantTimeCompare([]byte(req.AdminCode), []byte(adminRegistrationCode)) != 1 {
			log.Printf("WARN: Rejected admin registration attempt with invalid admin code")
			c.JSON(http.StatusForbidden, gin.H{"error": "管理者コードが違います。"})
			return
		}
		isAdmin = true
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

	// ユーザー名は email の列に入れる（ファイルの先頭のコメント）。同じ名前があれば UNIQUE(provider, email) で
	// 何も入らない（行が返らない）。削除したアカウントの名前（auth_retired_login_ids）も使えない
	var createdAt time.Time
	err = dbAuth.QueryRow(c.Request.Context(),
		`INSERT INTO users (id, username, email, password_hash, provider, is_admin, status)
		 SELECT $1, $2, $3::text, $4, 'local', $5, 'active'
		  WHERE NOT EXISTS (SELECT 1 FROM auth_retired_login_ids WHERE login_id = $3::text)
		 ON CONFLICT DO NOTHING RETURNING created_at`,
		newID, username, loginID, string(hashedPassword), isAdmin).Scan(&createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "このユーザー名はもう使われています。別の名前にしてください。"})
		return
	}
	if err != nil {
		log.Printf("ERROR: Failed to create local user: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登録に失敗しました。"})
		return
	}
	log.Printf("INFO: local user %s registered (admin=%v)", newID, isAdmin)

	if err := createProfile(c.Request.Context(), newID.String(), username); err != nil {
		log.Printf("ERROR: Failed to create profile for %s: %v", newID, err)
	}

	respondWithLogin(c, http.StatusCreated, sessionUser{ID: newID, Username: username, IsAdmin: isAdmin, CreatedAt: createdAt}, gin.H{"userID": newID.String()})
}

// wrongPasswordMsg はパスワードのログインが合わなかったときの文。
// admin_only の作品鯖では、ID 鯖へ移した人が前のユーザー名とパスワードを入れることがある（移すとこの鯖のパスワードは消える。I5 の 8）。
// そのユーザー名が移した人のものかどうかは、パスワードを確かめられないので言わない（ユーザー名があるかどうかを漏らさない）。
// どのユーザー名でも同じ文で「ID 鯖でログイン」へ案内する。
func wrongPasswordMsg() string {
	if adminOnlyMode() {
		return "ユーザー名かパスワードが違います。この鯖の一般のアカウントは ID 鯖へ移りました。管理者でなければ、「ID 鯖でログイン」から ID 鯖のユーザー名とパスワードで入ってください。"
	}
	return "ユーザー名かパスワードが違います。"
}

// loginHandler: POST /api/auth/login {username, password}
// username にはユーザー名か、以前に登録したメールアドレスを入れる（古い画面のため "email" でも受け付ける）。
// → 200 {token, must_change_password}、二段階認証が有効なら 200 {mfa_required: true, mfa_token}
func loginHandler(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.Username == "" && req.Email == "") || req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ユーザー名とパスワードを入れてください。"})
		return
	}
	if req.Username == "" {
		req.Username = req.Email
	}
	loginID := normalizeLoginID(req.Username)

	// 0. 同じアカウントへのログインの失敗が続いていたら、しばらく受け付けない（パスワードの総当たり対策）
	if blocked, retry := loginLockedOut(c.Request.Context(), loginID); blocked {
		respondLockedOut(c, retry)
		return
	}

	// 1. ユーザー名でローカルアカウントを検索する（password_hash は NULL の可能性があるため NullString で受ける）
	//    DB に渡せない文字列（NUL・壊れた UTF-8 など）は問い合わせず「いない」と同じに扱う
	//    （loginIDProblem は使わない。以前のメールアドレスのアカウントもログインできるように）
	var (
		userID       uuid.UUID
		username     sql.NullString
		passwordHash sql.NullString
		isAdmin      bool
		status       string
		createdAt    time.Time
	)
	err := pgx.ErrNoRows
	if lookupableLoginID(loginID) {
		err = dbAuth.QueryRow(c.Request.Context(),
			"SELECT id, username, password_hash, COALESCE(is_admin, FALSE), status, created_at FROM users WHERE email = $1 AND provider = 'local'", loginID).
			Scan(&userID, &username, &passwordHash, &isAdmin, &status, &createdAt)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("Database error during login: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}

	// 2. パスワードを照合する。ユーザーがいなくても同じ時間がかかるよう、ダミーのハッシュと照合する
	//    bcrypt は 72 バイトより後ろを見ないので、それより長いもの（登録では受け付けていない）は違うものとして扱う
	hash := passwordHash.String
	if err != nil || hash == "" {
		hash = dummyPasswordHash
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil || err != nil || passwordHash.String == "" ||
		len(req.Password) > maxPasswordBytes {
		recordLoginFailure(c.Request.Context(), loginID)
		c.JSON(http.StatusUnauthorized, gin.H{"error": wrongPasswordMsg()})
		return
	}

	// 削除済み・無効なアカウントはログインさせない（パスワード照合後に判定し、存在の有無を漏らさない）
	if !isLoginAllowedStatus(status) {
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントは使えません（削除済みか、止められています）。"})
		return
	}

	// 3. 二段階認証が有効なら、コードの入力を待つ（失敗の数はまだ消さない）
	enabled, err := mfaEnabled(c.Request.Context(), userID)
	if err != nil {
		log.Printf("ERROR: mfa lookup on login: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
		return
	}
	// admin_only で管理者でも救済した人でもない：2 段階認証のある人は 2 段目のあとで断る
	// （先に断ると、2 段階認証を知らない人にも「パスワードは合っている」が分かるため）。断るときは失敗の数を消さない
	if !enabled {
		allowed, err := localSessionAllowed(c.Request.Context(), dbAuth, userID, isAdmin)
		if err != nil {
			log.Printf("ERROR: admin_only check on login: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
			return
		}
		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": adminOnlyMsg, "code": "admin_only"})
			return
		}
	}
	if enabled {
		token, err := createMFAChallenge(c.Request.Context(), userID, loginID)
		if err != nil {
			log.Printf("ERROR: create mfa challenge: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "ログインの処理に失敗しました。"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"mfa_required": true, "mfa_token": token})
		return
	}

	clearLoginFailures(c.Request.Context(), loginID)
	respondWithLogin(c, http.StatusOK, sessionUser{ID: userID, Username: username.String, IsAdmin: isAdmin, CreatedAt: createdAt}, nil)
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
	if retry <= 0 {
		// 失敗の回数を確かめられない（Redis に届かない）
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまはログインを受け付けられません。しばらくしてからお試しください。"})
		return
	}
	c.Header("Retry-After", strconv.Itoa(int(retry/time.Second)+1))
	c.JSON(http.StatusTooManyRequests, gin.H{"error": fmt.Sprintf("ログインの失敗が続いたため、このアカウントには %d 分ほどログインできません。", int((retry+time.Minute-1)/time.Minute))})
}

// checkCurrentPassword はログイン中のローカルアカウントのパスワードを確かめ、ユーザー名（以前のアカウントはメールアドレス）と今のハッシュを返す。
// 間違いはログインの失敗と同じく数え、続けばロックする。ok=false のときはレスポンスを書き終えている。
// 間違いは 400 で返す（401 にすると、フロントエンドが「ログインが切れた」と見なして送り直してしまう）。
func checkCurrentPassword(c *gin.Context, userID uuid.UUID, password string) (loginID string, ok bool) {
	loginID, _, ok = checkCurrentPasswordHash(c, userID, password)
	return loginID, ok
}

func checkCurrentPasswordHash(c *gin.Context, userID uuid.UUID, password string) (loginID, currentHash string, ok bool) {
	ctx := c.Request.Context()
	var provider string
	var hash sql.NullString
	err := dbAuth.QueryRow(ctx, "SELECT email, provider, password_hash FROM users WHERE id = $1", userID).Scan(&loginID, &provider, &hash)
	if err != nil {
		log.Printf("ERROR: read user for password check: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return "", "", false
	}
	if provider != "local" || !hash.Valid || hash.String == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Google でログインするアカウントでは使えません。"})
		return "", "", false
	}
	if blocked, retry := loginLockedOut(ctx, loginID); blocked {
		respondLockedOut(c, retry)
		return "", "", false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash.String), []byte(password)) != nil {
		recordLoginFailure(ctx, loginID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "今のパスワードが違います。"})
		return "", "", false
	}
	return loginID, hash.String, true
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
	loginID, oldHash, ok := checkCurrentPasswordHash(c, userID, req.CurrentPassword)
	if !ok {
		return
	}
	if msg := passwordProblem(req.NewPassword, loginID); msg != "" {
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
	if err := setPassword(ctx, userID, string(hashed), false, oldHash); errors.Is(err, errPasswordChanged) {
		c.JSON(http.StatusConflict, gin.H{"error": "パスワードはほかの操作で変わりました。画面を読み込み直してください。"})
		return
	} else if err != nil {
		log.Printf("ERROR: change password: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "パスワードを変えられませんでした。"})
		return
	}
	clearLoginFailures(ctx, loginID)
	current, _ := currentSessionID(c)
	n, err := revokeSessions(ctx, "user_id = $1 AND id <> $2", userID, current)
	if err != nil {
		log.Printf("WARN: revoke sessions after password change: %v", err)
	}
	revokeAuroraGrants(ctx, userID, "password changed")
	log.Printf("INFO: password changed for %s (other sessions revoked: %d)", userID, n)
	c.JSON(http.StatusOK, gin.H{"message": "パスワードを変えました。", "revoked_sessions": n})
}

var errPasswordChanged = errors.New("password was changed concurrently")

// setPassword はパスワードのハッシュと「次に変更を求めるか」を書き込む。
// expectedOld が空でなければ、今のハッシュがそれと同じときだけ書き込む（同時に 2 回変えられたら片方だけ通す）。
func setPassword(ctx context.Context, userID uuid.UUID, hash string, mustChange bool, expectedOld string) error {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	tag, err := tx.Exec(ctx,
		"UPDATE users SET password_hash = $2 WHERE id = $1 AND provider = 'local' AND ($3 = '' OR password_hash = $3)",
		userID, hash, expectedOld)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errPasswordChanged
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO auth_password_state (user_id, must_change, changed_at) VALUES ($1, $2, now())
		 ON CONFLICT (user_id) DO UPDATE SET must_change = EXCLUDED.must_change, changed_at = now()`,
		userID, mustChange); err != nil {
		return err
	}
	// 予約中の引っ越しも同じトランザクションで取り消す（Docs/AuroraLoginMove.md 4.5。接続が切れても、予約と同時でも残さない。見直し S-2）
	by := "password"
	if mustChange {
		by = "temp_password"
	}
	cancelled, err := cancelMovesIn(ctx, tx, "user_id = $1", by, userID)
	if err != nil {
		return err
	}
	// ホームを増やす要求・予約も同じトランザクションで（Docs/AuroraLoginMultiHome.md 3.6）
	cancelledLinks, err := cancelHomeLinksIn(ctx, tx, "user_id = $1", by, userID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	auditMoveCancels(ctx, cancelled, by)
	auditHomeLinkCancels(ctx, cancelledLinks, by)
	return nil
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

// recentLoginWindow は、パスワードを持たない（Google の）管理者が「ログインし直したばかり」とみなす時間。
const recentLoginWindow = 10 * time.Minute

// reauthenticate は大事な操作の前に、本人かどうかを確かめ直す。ok=false のときはレスポンスを書き終えている。
//   - ユーザー名で登録したアカウント（provider=local）: 今のパスワード（二段階認証が有効なら 6 桁のコードか予備コードも）
//   - Google のアカウント: この端末で recentLoginWindow 以内にログインし直したこと
func reauthenticate(c *gin.Context, userID uuid.UUID, password, code string) bool {
	ctx := c.Request.Context()
	var provider string
	if err := dbAuth.QueryRow(ctx, "SELECT provider FROM users WHERE id = $1", userID).Scan(&provider); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return false
	}
	if provider != "local" {
		sid, ok := currentSessionID(c)
		var createdAt time.Time
		if ok {
			_ = dbAuth.QueryRow(ctx, "SELECT created_at FROM auth_sessions WHERE id = $1 AND user_id = $2", sid, userID).Scan(&createdAt)
		}
		if createdAt.IsZero() || time.Since(createdAt) > recentLoginWindow {
			c.JSON(http.StatusForbidden, gin.H{"error": "安全のため、いったんログアウトしてログインし直してから（10 分以内に）もう一度お試しください。", "reauth_required": true})
			return false
		}
		return true
	}
	if password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "あなたのパスワードを入れてください。"})
		return false
	}
	loginID, ok := checkCurrentPassword(c, userID, password)
	if !ok {
		return false
	}
	enabled, err := mfaEnabled(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return false
	}
	if !enabled {
		return true
	}
	if strings.TrimSpace(code) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "認証アプリの 6 桁のコード（または予備コード）も入れてください。", "mfa_required": true})
		return false
	}
	ok, _, err = checkSecondFactor(ctx, userID, code)
	if err != nil {
		log.Printf("ERROR: reauth second factor: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return false
	}
	if !ok {
		recordLoginFailure(ctx, loginID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "コードが合いません。", "mfa_required": true})
		return false
	}
	return true
}

// adminTempPasswordHandler: POST /api/auth/admin/temp-password {email, reset_mfa, admin_password, admin_code}
// パスワードを忘れた人に仮パスワードを出す。その人のログインは全部切り、次のログインで変更を求める。
// reset_mfa=true なら二段階認証も外す（スマホをなくして予備コードもない人用）。
// 乗っ取られた管理者のログインで使われないよう、管理者本人の確認（reauthenticate）をし直す。
// 管理者のアカウントには出せない（管理者どうしで乗っ取りが広がらないように。管理者は DB で直す）。
func adminTempPasswordHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	// 仮パスワードを返すので、どこにも控えさせない
	c.Header("Cache-Control", "no-store")
	var req struct {
		Username      string `json:"username"`
		Email         string `json:"email"` // 古い画面のため
		ResetMFA      bool   `json:"reset_mfa"`
		AdminPassword string `json:"admin_password"`
		AdminCode     string `json:"admin_code"`
	}
	if err := c.ShouldBindJSON(&req); err == nil && strings.TrimSpace(req.Username) == "" {
		req.Username = req.Email
	}
	if strings.TrimSpace(req.Username) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "その人のユーザー名を入れてください。"})
		return
	}
	adminID := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, adminID, req.AdminPassword, req.AdminCode) {
		return
	}
	ctx := c.Request.Context()
	loginID := normalizeLoginID(req.Username)
	if !lookupableLoginID(loginID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "そのユーザー名のアカウントはありません（Google でログインする人には出せません）。"})
		return
	}
	var target uuid.UUID
	var status string
	var targetAdmin bool
	err := dbAuth.QueryRow(ctx, "SELECT id, status, COALESCE(is_admin, FALSE) FROM users WHERE email = $1 AND provider = 'local'", loginID).Scan(&target, &status, &targetAdmin)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "そのユーザー名のアカウントはありません（Google でログインする人には出せません）。"})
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
	if targetAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "管理者のアカウントには仮パスワードを出せません。"})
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
	if err := setPassword(ctx, target, string(hashed), true, ""); err != nil {
		log.Printf("ERROR: admin temp password set: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if _, err := revokeSessions(ctx, "user_id = $1", target); err != nil {
		log.Printf("WARN: revoke sessions after temp password: %v", err)
	}
	revokeAuroraGrants(ctx, target, "temp password")
	if req.ResetMFA {
		if err := disableMFA(ctx, target); err != nil {
			log.Printf("ERROR: reset mfa: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "仮パスワードは出しましたが、二段階認証を外せませんでした。", "temp_password": temp})
			return
		}
	}
	clearLoginFailures(ctx, loginID)
	log.Printf("WARN: admin %s issued a temporary password for %s (reset_mfa=%v)", c.GetString("userID"), target, req.ResetMFA)
	c.JSON(http.StatusOK, gin.H{"temp_password": temp, "mfa_reset": req.ResetMFA, "username": loginID})
}
