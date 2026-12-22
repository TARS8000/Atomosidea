package main

// 閉鎖の予告（Docs/AuroraLoginMove.md 6.4・8 章の 14。M5）と、この鯖の「入れなくなったときの連絡先」（7.2 の 1）。
//
// 鯖A（閉じる鯖）：
//   - 管理者が「この鯖を閉じる予定」に日付と一言を入れる（7 日より近い日は入れられない。30 日以上先を勧める）。取り下げもできる。
//   - 管理者でない全員に帯を出す（GET /api/auth/site-notice。ログインしていない人にも）。セキュリティ設定に、許可を出している鯖の数と引っ越しの状態。
//   - 許可の確かめの応答（login/grants/{gid}）に closing_at を足す。edge は login_close を名乗らない相手には落とす（6.6）。
//   - 閉じる日の「引っ越しの待ち時間」前から、新しい引っ越しの予約を受けない（予約しても決まる前に閉じるため）。
//   - 管理画面に、決まった・予約中・許可があって引っ越していない人の数と、引っ越し先がまだ受け取っていない証明の数。
//
// 鯖B（ほかの鯖のアカウントを持つ鯖）：
//   - 許可の確かめで受け取った closing_at を auth_aurora_home_status.closing_at に覚える（無ければ消す＝取り下げ）。
//   - そのホーム鯖の人に帯、管理画面のホーム鯖ごとに「閉じる予定・ひもづいたアカウント N 人（付け替え済み M 人）」。
//   - 救済（7.1）：閉じる日を過ぎ、閉じる日のあと一度も届いていなければ、「最後に届いた時刻から 7 日」の代わりに閉じる日から救済できる
//     （ほかの条件はそのまま。8 章の 11。まとめ役の確認 2026-12-21）。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const closingSchemaSQL = `
-- 閉鎖の予告（1 行だけ。取り下げたら消す。Docs/AuroraLoginMove.md 6.4）
CREATE TABLE IF NOT EXISTS auth_site_closing (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    closing_at TIMESTAMPTZ NOT NULL,
    message    TEXT NOT NULL DEFAULT '',
    set_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    set_by     UUID
);
-- この鯖の設定（1 行だけ）。contact は「入れなくなったとき」の連絡先（ログインの画面に出す。7.2 の 1）
CREATE TABLE IF NOT EXISTS auth_site_settings (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    contact    TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by UUID
);
`

const (
	// closingMinLead より近い日は閉じる日に入れられない。closingRecommendLead より近ければ、画面で勧めない（8 章の 14）
	closingMinLead       = 7 * 24 * time.Hour
	closingRecommendLead = 30 * 24 * time.Hour
	// closingConfirmWord は閉じる予定を入れるときの打ち込み
	closingConfirmWord  = "閉じる"
	closingMessageMax   = 200
	closingMessageLines = 5
	siteContactMax      = 500
	siteContactLines    = 10
	// closingAtMax は鯖B が受け取る閉じる日の上限（今から。おかしな値を覚えない）
	closingAtMax = 10 * 365 * 24 * time.Hour
)

// plainText は、帯・ログインの画面に出す文として使えるか（正しい UTF-8・改行は maxLines 行まで・改行のほかの制御文字
// （Cc）と、向きを変える文字（Bidi_Control）は使わない。見直し L-4。ZWJ でつなぐ絵文字は使えるよう、書式文字（Cf）全部は断らない）。
func plainText(s string, maxLines int) bool {
	if !utf8.ValidString(s) || strings.Count(s, "\n") >= maxLines {
		return false
	}
	for _, r := range s {
		if r != '\n' && (unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Bidi_Control, r)) {
			return false
		}
	}
	return true
}

// siteClosing はこの鯖の閉鎖の予告。
type siteClosing struct {
	At      time.Time
	Message string
	SetAt   time.Time
}

// loadSiteClosing は閉鎖の予告を読む（無ければ nil）。
func loadSiteClosing(ctx context.Context, q singleRowQuerier) (*siteClosing, error) {
	var s siteClosing
	err := q.QueryRow(ctx, "SELECT closing_at, message, set_at FROM auth_site_closing WHERE id = 1").Scan(&s.At, &s.Message, &s.SetAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func loadSiteContact(ctx context.Context) string {
	var contact string
	_ = dbAuth.QueryRow(ctx, "SELECT contact FROM auth_site_settings WHERE id = 1").Scan(&contact)
	return contact
}

// closingDateText は閉じる日を画面の文にする（2027/2/1）。
func closingDateText(t time.Time) string {
	t = t.In(jst)
	return fmt.Sprintf("%d/%d/%d", t.Year(), int(t.Month()), t.Day())
}

// moveClosingProblem は、閉じる日までに決まらないので新しい引っ越しの予約を受けないときの文（空なら受ける。6.4 の 4）。
func moveClosingProblem(c *siteClosing, now time.Time) string {
	if c == nil || !now.Add(moveDelay).After(c.At) {
		return ""
	}
	return fmt.Sprintf("この鯖は %s に閉じるため、新しい引っ越しの予約は受けていません（予約してから決まるまで %d 時間かかり、その前に閉じるため）。"+
		"この鯖の管理者に相談してください。", closingDateText(c.At), int(moveDelay/time.Hour))
}

func closingView(c *siteClosing) gin.H {
	if c == nil {
		return nil
	}
	return gin.H{"at": c.At.Unix(), "message": c.Message, "set_at": c.SetAt.Unix()}
}

// siteNoticeHandler: GET /api/auth/site-notice（ログインしていなくてもよい）→ {closing?: {at, message}, contact}
func siteNoticeHandler(c *gin.Context) {
	ctx := c.Request.Context()
	resp := gin.H{"contact": loadSiteContact(ctx)}
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if cl != nil {
		resp["closing"] = gin.H{"at": cl.At.Unix(), "message": cl.Message}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, resp)
}

// closingStats は鯖A の管理者の画面に出す数（6.4 の 5・6）。
func closingStats(ctx context.Context) (gin.H, error) {
	var done, waiting, unfetched, granted int
	err := dbAuth.QueryRow(ctx, `SELECT
		  count(*) FILTER (WHERE state = 'done'),
		  count(*) FILTER (WHERE state = 'waiting'),
		  count(*) FILTER (WHERE state = 'done' AND fetched_at IS NULL)
		FROM auth_aurora_moves`).Scan(&done, &waiting, &unfetched)
	if err != nil {
		return nil, err
	}
	// 許可があって、引っ越していない（決まった引っ越しも予約も無い）人
	err = dbAuth.QueryRow(ctx, `SELECT count(DISTINCT g.user_id) FROM auth_aurora_grants g JOIN users u ON u.id = g.user_id
		WHERE g.revoked_at IS NULL AND u.status = 'active'
		  AND NOT EXISTS (SELECT 1 FROM auth_aurora_moves m WHERE m.user_id = g.user_id AND m.state IN ('done', 'waiting'))`).Scan(&granted)
	if err != nil {
		return nil, err
	}
	return gin.H{"moves_done": done, "moves_waiting": waiting, "moves_unfetched": unfetched, "granted_not_moved": granted}, nil
}

// adminClosingGetHandler: GET /api/auth/admin/aurora/closing → {closing?, stats, min_date, recommend_date, delay_hours}
func adminClosingGetHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	stats, err := closingStats(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	now := time.Now()
	resp := gin.H{"stats": stats, "min_date": closingMinDate(now).Format("2006-01-02"),
		"recommend_date": closingDay(now.Add(closingRecommendLead)).Format("2006-01-02"), "delay_hours": int(moveDelay / time.Hour),
		"contact": loadSiteContact(ctx)}
	if v := closingView(cl); v != nil {
		resp["closing"] = v
		resp["moves_closed"] = moveClosingProblem(cl, now) != ""
	}
	c.JSON(http.StatusOK, resp)
}

// closingDay は日付（JST）の 0 時。閉じる日は日付で決め、その日の 0 時（JST）を closing_at にする。
func closingDay(t time.Time) time.Time {
	t = t.In(jst)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, jst)
}

// closingMinDate は入れられるいちばん近い日（その日の 0 時が今から 7 日より先）。
// 引っ越しの待ち時間が 7 日より長い鯖では、待ち時間より先（今ある予約が閉じる日より前に決まるように。見直し L-1）。
func closingMinDate(now time.Time) time.Time {
	lead := closingMinLead
	if moveDelay > lead {
		lead = moveDelay
	}
	d := closingDay(now.Add(lead))
	if !d.After(now.Add(lead)) {
		d = d.AddDate(0, 0, 1)
	}
	return d
}

// parseClosingDate は "2027-02-01" を閉じる日（JST の 0 時）にする。7 日より近ければ断る。
func parseClosingDate(s string, now time.Time) (time.Time, string) {
	d, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(s), jst)
	if err != nil {
		return time.Time{}, "日付の形が違います。"
	}
	if d.Before(closingMinDate(now)) {
		return time.Time{}, fmt.Sprintf("閉じる日は %s 以降にしてください（7 日と引っ越しの待ち時間より近い日は入れられません。30 日以上先を勧めます）。",
			closingDateText(closingMinDate(now)))
	}
	if d.After(now.Add(closingAtMax)) {
		return time.Time{}, "閉じる日が先すぎます。"
	}
	return d, ""
}

// adminClosingSetHandler: PUT /api/auth/admin/aurora/closing {date, message, confirm}
func adminClosingSetHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	adminID := c.MustGet("userUUID").(uuid.UUID)
	var body struct {
		Date    string `json:"date"`
		Message string `json:"message"`
		Confirm string `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	if strings.TrimSpace(body.Confirm) != closingConfirmWord {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため「" + closingConfirmWord + "」と入れてください。"})
		return
	}
	at, msg := parseClosingDate(body.Date, time.Now())
	if msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	message := strings.TrimSpace(body.Message)
	if utf8.RuneCountInString(message) > closingMessageMax || !plainText(message, closingMessageLines) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("一言は %d 字・%d 行までにしてください（制御文字は使えません）。", closingMessageMax, closingMessageLines)})
		return
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_site_closing (id, closing_at, message, set_at, set_by) VALUES (1, $1, $2, now(), $3)
		ON CONFLICT (id) DO UPDATE SET closing_at = EXCLUDED.closing_at, message = EXCLUDED.message, set_at = now(), set_by = EXCLUDED.set_by`,
		at, message, adminID); err != nil {
		log.Printf("ERROR: site closing: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存できませんでした。"})
		return
	}
	auroraAudit(ctx, "site_closing_set", "", &adminID, "closing "+at.UTC().Format(time.RFC3339))
	log.Printf("INFO: site closing set to %s by %s", at.UTC().Format(time.RFC3339), adminID)
	adminClosingGetHandler(c)
}

// adminClosingDeleteHandler: DELETE /api/auth/admin/aurora/closing（取り下げる）
func adminClosingDeleteHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	adminID := c.MustGet("userUUID").(uuid.UUID)
	tag, err := dbAuth.Exec(ctx, "DELETE FROM auth_site_closing WHERE id = 1")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "取り下げられませんでした。"})
		return
	}
	if tag.RowsAffected() > 0 {
		auroraAudit(ctx, "site_closing_withdrawn", "", &adminID, "")
		log.Printf("INFO: site closing withdrawn by %s", adminID)
	}
	adminClosingGetHandler(c)
}

// adminSiteContactHandler: PUT /api/auth/admin/site/contact {contact}（入れなくなったときの連絡先。空なら出さない）
func adminSiteContactHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	adminID := c.MustGet("userUUID").(uuid.UUID)
	var body struct {
		Contact string `json:"contact"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	contact := strings.TrimSpace(strings.ReplaceAll(body.Contact, "\r\n", "\n"))
	if utf8.RuneCountInString(contact) > siteContactMax || !plainText(contact, siteContactLines) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("連絡先は %d 字・%d 行までにしてください（制御文字は使えません）。", siteContactMax, siteContactLines)})
		return
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_site_settings (id, contact, updated_at, updated_by) VALUES (1, $1, now(), $2)
		ON CONFLICT (id) DO UPDATE SET contact = EXCLUDED.contact, updated_at = now(), updated_by = EXCLUDED.updated_by`, contact, adminID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存できませんでした。"})
		return
	}
	auroraAudit(ctx, "site_contact_set", "", &adminID, fmt.Sprintf("%d chars", utf8.RuneCountInString(contact)))
	c.JSON(http.StatusOK, gin.H{"contact": contact})
}

// grantClosingAt は許可の確かめの応答に足す閉じる日（Unix 秒。予告が無ければ 0）。
// 読めなければ誤りを返す（許可の確かめごと 503 にし、closing_at の無い答えを「取り下げ」と読ませない。見直し M-1）。
func grantClosingAt(ctx context.Context) (int64, error) {
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil || cl == nil {
		return 0, err
	}
	return cl.At.Unix(), nil
}

// closingMoveSummary は鯖A の本人に見せる、閉じる予定と、許可を出している鯖の数・引っ越しの状態（6.4 の 2。セキュリティ設定）。
func closingMoveSummary(ctx context.Context, userID uuid.UUID, cl *siteClosing, out moveOutState) gin.H {
	var grants int
	_ = dbAuth.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL", userID).Scan(&grants)
	state := "none"
	switch {
	case out.MovedTo != "":
		state = "done"
	case out.Waiting != nil:
		state = "waiting"
	}
	return gin.H{"at": cl.At.Unix(), "message": cl.Message, "grants": grants, "move_state": state, "moves_closed": moveClosingProblem(cl, time.Now()) != ""}
}

// ---- 鯖B ----

// recordHomeClosing は許可の確かめで受け取ったホーム鯖の閉じる日を覚える（0 なら取り下げ）。10 年より先は覚えない。
// 帯と管理画面のため、形の正しい日はいつも覚える（近い日・過ぎた日でも。一度消えても覚え直せるように。見直し M-1）。
// 救済に閉じる日を使ってよいかは、別に覚える 2 つの時刻で決める（closingLastOK）：
//   - closing_seen_at：その日を初めて受け取った時刻（違う日を受け取ったら今にする）
//   - closing_confirmed_at：その日を最後に受け取った時刻
func recordHomeClosing(ctx context.Context, home string, at int64) {
	if at <= 0 {
		_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_home_status SET closing_at = NULL, closing_seen_at = NULL, closing_confirmed_at = NULL
			WHERE node_id = $1 AND closing_at IS NOT NULL`, home)
		return
	}
	t := time.Unix(at, 0)
	if t.After(time.Now().Add(closingAtMax)) {
		return
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_home_status AS h (node_id, closing_at, closing_seen_at, closing_confirmed_at) VALUES ($1, $2, now(), now())
		ON CONFLICT (node_id) DO UPDATE SET
		  closing_seen_at = CASE WHEN h.closing_at IS DISTINCT FROM EXCLUDED.closing_at THEN now() ELSE h.closing_seen_at END,
		  closing_at = EXCLUDED.closing_at, closing_confirmed_at = now()
		WHERE h.closing_at IS DISTINCT FROM EXCLUDED.closing_at OR h.closing_confirmed_at IS NULL
		   OR h.closing_confirmed_at < now() - interval '1 minute'`, home, t); err != nil {
		log.Printf("WARN: aurora home closing %s: %v", home, err)
	}
}

// homeClosingNotice は、ほかの鯖のアカウントの人に出す「ホーム鯖が閉じる」の知らせ（6.4 の 3）。
func homeClosingNotice(ctx context.Context, userID uuid.UUID) gin.H {
	var name string
	var at *time.Time
	// 入口のホーム（ok）のうち、閉じる日を知らせてきたもの（表示のホームを先に。Docs/AuroraLoginMultiHome.md 4.1）
	err := dbAuth.QueryRow(ctx, `SELECT h.home_name, s.closing_at FROM auth_aurora_account_homes h
		JOIN auth_aurora_home_status s ON s.node_id = h.home_node_id WHERE h.user_id = $1 AND h.state = 'ok' AND s.closing_at IS NOT NULL
		ORDER BY h.display DESC, s.closing_at LIMIT 1`, userID).Scan(&name, &at)
	if err != nil || at == nil {
		return nil
	}
	return gin.H{"home_name": name, "at": at.Unix()}
}

// homeClosingRelinked は鯖B の管理画面に出す、閉じる予定のホーム鯖の付け替え済みの人数（6.4 の 3）。
func homeClosingRelinked(ctx context.Context, node string) int {
	var n int
	_ = dbAuth.QueryRow(ctx, "SELECT count(DISTINCT user_id) FROM auth_aurora_relinks WHERE from_node_id = $1 AND undone_at IS NULL", node).Scan(&n)
	return n
}
