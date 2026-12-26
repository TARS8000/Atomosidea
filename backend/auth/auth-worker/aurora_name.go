package main

// 共通ログインの表示名（Docs/AuroraLoginIdServer.md 1.6。段階 I3）。
//
// 鯖B（作品鯖）：ひもづいたアカウントの表示名は、ふつうは「<ホームでの表示名>@<ホームの名前>」。
//   - 付けないのは、LOCAL_LOGIN_MODE=admin_only の鯖で、表示のホームが AURORA_LOGIN_DEFAULT_HOME（ID 鯖）のときだけ（決めたこと 6）。
//     付けない名前も「@」「＠」は消す（ID 鯖の人が「taro@よその鯖」を名乗れないように）。
//   - ただし、この鯖の管理者の表示名と同じ名前（空白・全角半角・大文字小文字をそろえて比べる）なら付けたままにする（D-2）。
//     比べる先は管理者の profile_db の名前と auth の名前。profile-service に聞けなければ付けたままにする（閉じる側）。
//   - 合わせるのは、ログインのたびと、許可の確かめ（約 15 分ごと）のたび。ホームでの名前は、ログインの証明の name と、
//     許可の確かめの応答の name（login_name を名乗った新しい版のホームだけが返す）で知り、ホームの行に控える
//     （確かめの応答に name が無い古いホームでも、既定のホーム・モードを替えたときに作り直せるように）。
//   - profile_db に書けたかは auth_aurora_accounts.profile_name に控える（11 章の 2-1。書けるまで毎回やり直す）。
//
// 鯖A（ホーム鯖・ID 鯖）：許可の確かめの応答に、今の表示名（users.username）を name として足す（edge が login_name を名乗らない相手には落とす）。
// ID 鯖では表示名を PUT /api/auth/display-name で変える（ID 鯖には profile-service が無いので、auth の users.username が表示名）。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

const nameSchemaSQL = `
-- ホームでの表示名（そのホームの証明・許可の確かめで最後に知ったもの。整えたもの。1.6）
ALTER TABLE auth_aurora_account_homes ADD COLUMN IF NOT EXISTS home_display_name TEXT;
-- profile_db に書けた表示名（書けるまで、ログイン・確かめのたびにやり直す。11 章の 2-1）
ALTER TABLE auth_aurora_accounts ADD COLUMN IF NOT EXISTS profile_name TEXT;
`

// plainDisplayName は「@鯖」を付けない表示名（auroraDisplayName の名前の側と同じ整え方。空なら user）。
func plainDisplayName(name string) string {
	name = strings.TrimSpace(strings.NewReplacer("@", "", "＠", "").Replace(cleanDisplayText(name, displayUserNameRunes)))
	if name == "" {
		return "user"
	}
	return name
}

// nameKey は名前を比べる形（NFKC・小文字・空白と見えない文字を全部消す。D-2）。
func nameKey(s string) string {
	s = strings.ToLower(norm.NFKC.String(s))
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || invisibleRune(r) {
			return -1
		}
		return r
	}, s)
}

// adminNamesCache は管理者の名前（比べる形）を少しのあいだ覚える（確かめのたびに profile-service を呼ばないように）。
var adminNamesCache struct {
	sync.Mutex
	at   time.Time
	keys map[string]bool
}

const adminNamesTTL = 30 * time.Second

// resetAdminNamesCache は覚えた管理者の名前を捨てる（管理者の名前・数が変わったときと試験）。
func resetAdminNamesCache() {
	adminNamesCache.Lock()
	adminNamesCache.at, adminNamesCache.keys = time.Time{}, nil
	adminNamesCache.Unlock()
}

// adminNameKeys はこの鯖の管理者全員の表示名（auth の名前と profile_db の名前。比べる形）。
// profile-service に聞けなければ誤り（呼び出し元は「同じ」として扱う）。
func adminNameKeys(ctx context.Context) (map[string]bool, error) {
	adminNamesCache.Lock()
	if adminNamesCache.keys != nil && time.Since(adminNamesCache.at) < adminNamesTTL {
		k := adminNamesCache.keys
		adminNamesCache.Unlock()
		return k, nil
	}
	adminNamesCache.Unlock()
	rows, err := dbAuth.Query(ctx, `SELECT id, COALESCE(username, '') FROM users WHERE is_admin AND status <> 'deleted_data' LIMIT 200`)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	var ids []string
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id.String())
		if k := nameKey(name); k != "" {
			keys[k] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 && !idServer() {
		names, err := profileNames(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			if k := nameKey(n); k != "" {
				keys[k] = true
			}
		}
	}
	adminNamesCache.Lock()
	adminNamesCache.at, adminNamesCache.keys = time.Now(), keys
	adminNamesCache.Unlock()
	return keys, nil
}

// profileNames は profile_db の表示名を聞く（profile-service の内部 API。無い人は返らない）。
func profileNames(ctx context.Context, ids []string) (map[string]string, error) {
	if profileServiceURL == "" {
		return nil, fmt.Errorf("profile-service is not configured")
	}
	payload, _ := json.Marshal(map[string]any{"ids": ids})
	var out struct {
		Names map[string]string `json:"names"`
	}
	if err := callInternalJSON(ctx, http.MethodPost, profileServiceURL+"/internal/users/names", payload, &out); err != nil {
		return nil, err
	}
	return out.Names, nil
}

// linkedName は作品鯖でのひもづいたアカウントの表示名（1.6）。home は表示のホーム、homeName はその鯖の名前。
func linkedName(ctx context.Context, name, home, homeName string) string {
	if adminOnlyMode() && isDefaultHome(home) {
		n, err := defaultHomeName(ctx, name, homeName)
		if err != nil {
			log.Printf("WARN: aurora display name: cannot read the admins' names (keeping @%s): %v", homeName, err)
			return auroraDisplayName(name, homeName)
		}
		return n
	}
	return auroraDisplayName(name, homeName)
}

// defaultHomeName は既定のホーム（ID 鯖）の人の表示名：「@鯖」を付けない。管理者と同じ名前なら付けたまま（D-2）。
// 管理者の名前を読めなければ誤り（まとめて移す道具は止まり、linkedName は付けたままにする）。
func defaultHomeName(ctx context.Context, name, homeName string) (string, error) {
	plain := plainDisplayName(name)
	keys, err := adminNameKeys(ctx)
	if err != nil {
		return "", err
	}
	if keys[nameKey(plain)] {
		return auroraDisplayName(name, homeName), nil
	}
	return plain, nil
}

// syncLinkedName は、ホーム home から入った・確かめたときに表示名を合わせる（1.6）。rawName はそのホームが言う今の名前
// （古いホームの確かめの応答には無い＝空。そのときは控えた名前で作り直す）。合わせた名前を返す（合わせなければ空）。
// homeName はホームの鯖の名前（空なら edge の一覧の名前、読めなければホームの行の名前。edge が読めないあいだに
// 「名前@<ノード ID>」に替えないように）。表示のホームでないホーム・外したホームの名前では替えない。
func syncLinkedName(ctx context.Context, userID uuid.UUID, home, rawName, homeName string) string {
	var display bool
	var stored *string
	var rowHomeName string
	if err := dbAuth.QueryRow(ctx, `SELECT display, home_display_name, home_name FROM auth_aurora_account_homes
		WHERE user_id = $1 AND home_node_id = $2 AND state = 'ok' LIMIT 1`, userID, home).Scan(&display, &stored, &rowHomeName); err != nil {
		return ""
	}
	if homeName == "" {
		if lp, err := auroraLoginPeers(ctx); err == nil {
			homeName = peerNameIn(lp, home)
		}
		if homeName == "" {
			homeName = rowHomeName
		}
	}
	raw := cleanDisplayText(rawName, displayUserNameRunes)
	switch {
	case raw != "" && (stored == nil || *stored != raw):
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET home_display_name = $3 WHERE user_id = $1 AND home_node_id = $2", userID, home, raw)
	case raw == "" && stored != nil:
		raw = *stored
	case raw == "":
		return ""
	}
	if !display {
		return ""
	}
	desired := linkedName(ctx, raw, home, homeName)
	var old string
	if err := dbAuth.QueryRow(ctx, `UPDATE users u SET username = $2 FROM (SELECT id, username FROM users WHERE id = $1 FOR UPDATE) o
		WHERE u.id = o.id AND u.provider = 'aurora' AND NOT COALESCE(u.is_admin, FALSE) AND u.username IS DISTINCT FROM $2
		RETURNING COALESCE(o.username, '')`, userID, desired).Scan(&old); err == nil {
		auroraAudit(ctx, "name_synced", home, &userID, fmt.Sprintf("%s -> %s", old, desired))
	}
	var synced *string
	_ = dbAuth.QueryRow(ctx, "SELECT profile_name FROM auth_aurora_accounts WHERE user_id = $1", userID).Scan(&synced)
	if synced == nil || *synced != desired {
		if err := syncLinkedProfileName(ctx, userID, desired); err != nil {
			log.Printf("WARN: aurora display name: profile name of %s not updated (retried at the next check): %v", userID, err)
		} else {
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_accounts SET profile_name = $2 WHERE user_id = $1", userID, desired)
		}
	}
	return desired
}

// grantName は許可の確かめの応答に載せる、今の表示名（鯖A。空なら載せない）。
func grantName(username *string) string {
	if username == nil {
		return ""
	}
	return strings.TrimSpace(cleanDisplayText(*username, displayUserNameRunes))
}

// displayNameHandler: PUT /api/auth/display-name {name}（ID 鯖だけ。1.6 の決めたこと 7）
// 表示名（users.username）を変える。作品鯖には、次の許可の確かめ（約 15 分ごと）で届く。
func displayNameHandler(c *gin.Context) {
	if !idServer() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では、表示名はプロフィールの編集で変えてください。"})
		return
	}
	userID := c.MustGet("userUUID").(uuid.UUID)
	var req struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "表示名を入れてください。"})
		return
	}
	name := stripEmojiSelectors(req.Name) // 「❤️」は「❤」として通す
	if msg := usernameProblem(name); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	tag, err := dbAuth.Exec(c.Request.Context(), "UPDATE users SET username = $2 WHERE id = $1 AND provider IN ('local', 'google') AND status = 'active'", userID, name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "変えられませんでした。"})
		return
	}
	if tag.RowsAffected() != 1 {
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントでは表示名を変えられません。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"name": name})
}

// adminIDsHandler: GET /api/auth/admins → {"ids": [...]}（ログイン不要）。画面が管理者の名前の横に「管理者」の札を出す（D-2）。
// 管理者の名前は作品の詳細などでもともと見えるので、ID を出しても新しく分かることは無い。
func adminIDsHandler(c *gin.Context) {
	rows, err := dbAuth.Query(c.Request.Context(), "SELECT id FROM users WHERE is_admin AND status = 'active' LIMIT 200")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id.String())
		}
	}
	c.Header("Cache-Control", "public, max-age=60")
	c.JSON(http.StatusOK, gin.H{"ids": ids})
}
