package main

// 鯖B：ホームが外れる（Docs/AuroraLoginMultiHome.md 4.5・5.1・5.3・付録 A.4）。H5。
//
//   - 許可の確かめで、ホームが {"active": false, "reason": "left", "hid"} と答えた：そのホームの行を left にする（付録 A.4）。
//   - 鯖B の管理者がホームを外す（cut）・戻す（5.3）。外すときは、そのホームの証明で足したホーム（added_via）も一緒に外せる。
//   - 表示のホームが外れた（left・cut）・消えた（home_note = gone）ときだけ、残ったホームに替え、
//     次にそのホームから入ったとき「名前@そのホーム」に変える（4.5。一度替えたら戻さない）。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// displayMove は表示のホームを替えたこと（コミットのあとに記録する）。
type displayMove struct {
	from, to string // ノード ID
}

// moveDisplayHome は、表示のホームが外れた・消えたときに、残った入口のホームへ表示のホームを替える（4.5）。
// 替えた先の行に display_pending を立て、そのホームから次に入ったとき表示名を替える。入口が残っていなければ替えない。
// tx はアカウントの行を取ってあること。
func moveDisplayHome(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (*displayMove, error) {
	rows, err := loadAccountHomes(ctx, tx, userID, true)
	if err != nil {
		return nil, err
	}
	var cur *accountHome
	for i := range rows {
		if rows[i].Display {
			cur = &rows[i]
		}
	}
	if cur != nil && cur.State == "ok" && cur.Note != "gone" {
		return nil, nil
	}
	var next *accountHome
	for i := range rows {
		r := &rows[i]
		if r.State != "ok" || r.Display {
			continue
		}
		// 消えていないホームを先に（どちらも同じなら、先に足したもの。loadAccountHomes の順）
		if next == nil || (next.Note == "gone" && r.Note != "gone") {
			next = r
		}
	}
	if next == nil {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_account_homes SET display = FALSE, display_pending = FALSE WHERE user_id = $1 AND display", userID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET display = TRUE, display_pending = TRUE WHERE home_node_id = $1 AND home_user_id = $2`,
		next.Node, next.Sub); err != nil {
		return nil, err
	}
	dm := &displayMove{to: next.Node}
	if cur != nil {
		dm.from = cur.Node
	}
	return dm, nil
}

// auditDisplayMove は表示のホームを替えた記録（コミットのあと）。
func auditDisplayMove(ctx context.Context, userID uuid.UUID, dm *displayMove) {
	if dm == nil {
		return
	}
	auroraAudit(ctx, "display_home_changed", dm.to, &userID, "from "+dm.from)
}

// applyDisplayRename は、表示のホームを替えた行（display_pending）から入ったときに、表示名を「名前@そのホーム」に替える（4.5）。
// 前の名前は記録に残す。プロフィールを替えられなかったら印を残し、次のログインでもう一度試す。替えた名前を返す（替えなければ空）。
func applyDisplayRename(ctx context.Context, userID uuid.UUID, home string, homeSub uuid.UUID, name, homeName string) string {
	var pending bool
	if err := dbAuth.QueryRow(ctx, `SELECT display_pending FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2 AND user_id = $3 AND display`,
		home, homeSub, userID).Scan(&pending); err != nil || !pending {
		return ""
	}
	newName := linkedName(ctx, name, home, homeName)
	var old string
	_ = dbAuth.QueryRow(ctx, "SELECT COALESCE(username, '') FROM users WHERE id = $1", userID).Scan(&old)
	if old != newName {
		tag, err := dbAuth.Exec(ctx, "UPDATE users SET username = $2 WHERE id = $1 AND provider = 'aurora' AND is_admin = FALSE", userID, newName)
		if err != nil || tag.RowsAffected() != 1 {
			log.Printf("WARN: aurora display home: username of %s not updated (retried at the next login): %v", userID, err)
			return ""
		}
		auroraAudit(ctx, "display_renamed", home, &userID, fmt.Sprintf("%s -> %s", old, newName))
	}
	if err := syncLinkedProfileName(ctx, userID, newName); err != nil {
		log.Printf("WARN: aurora display home: profile name of %s not updated (retried at the next login): %v", userID, err)
		return newName
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET display_pending = FALSE WHERE home_node_id = $1 AND home_user_id = $2", home, homeSub)
	return newName
}

// applyGrantLeft は、許可の確かめでホームが「外した」と答えたときの当てはめ（付録 A.4）。
// 行 R（そのアカウントの、そのホームの行）が ok で、R の hid ＝ 答えの hid、または R に hid が無く hid_eff が 0 のときだけ left にする。
// left にしたら、そのホームから入ったセッションを消す。hid の無い答え（古い・壊れた）は何もしない。
func applyGrantLeft(ctx context.Context, userID uuid.UUID, home, hidText string) {
	hid, err := uuid.Parse(hidText)
	if err != nil || !uuidRe.MatchString(hidText) {
		auroraAudit(ctx, "home_rejected", home, &userID, "grant left without a pair id")
		return
	}
	ctx = context.WithoutCancel(ctx)
	var dm *displayMove
	changed := false
	err = pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error {
		if ok, err := lockAccount(ctx, tx, userID); err != nil || !ok {
			return err
		}
		var (
			sub    uuid.UUID
			state  string
			rowHid *uuid.UUID
			hidEff int64
		)
		err := tx.QueryRow(ctx, `SELECT home_user_id, state, hid, hid_eff FROM auth_aurora_account_homes WHERE user_id = $1 AND home_node_id = $2 FOR UPDATE`,
			userID, home).Scan(&sub, &state, &rowHid, &hidEff)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if state != "ok" || !((rowHid != nil && *rowHid == hid) || (rowHid == nil && hidEff == 0)) {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET state = 'left', left_hid = $3, left_at = now()
			WHERE home_node_id = $1 AND home_user_id = $2`, home, sub, hid); err != nil {
			return err
		}
		changed = true
		dm, err = moveDisplayHome(ctx, tx, userID)
		return err
	})
	if err != nil {
		log.Printf("WARN: aurora grant left: %v", err)
		return
	}
	if !changed {
		return
	}
	if _, err := revokeSessions(ctx, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2)", userID, home); err != nil {
		log.Printf("WARN: aurora grant left: revoke sessions: %v", err)
	}
	auroraAudit(ctx, "home_left", home, &userID, "left "+hid.String()+" (grant check)")
	auditDisplayMove(ctx, userID, dm)
}

// noteGoneDisplay は、表示のホームでアカウントが消えた（home_note = gone）ときに表示のホームを替える（4.5）。
func noteGoneDisplay(ctx context.Context, userID uuid.UUID) {
	ctx = context.WithoutCancel(ctx)
	var dm *displayMove
	err := pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error {
		if ok, err := lockAccount(ctx, tx, userID); err != nil || !ok {
			return err
		}
		var err error
		dm, err = moveDisplayHome(ctx, tx, userID)
		return err
	})
	if err != nil {
		log.Printf("WARN: aurora display home: %v", err)
		return
	}
	auditDisplayMove(ctx, userID, dm)
}

// ---- 鯖B の管理者が外す・戻す（5.3） ----

type homeRowRef struct {
	Node string `json:"node_id"`
	Sub  string `json:"user_id"`
}

func (r homeRowRef) parse() (string, uuid.UUID, bool) {
	sub, err := uuid.Parse(r.Sub)
	return r.Node, sub, err == nil && nodeIDRe.MatchString(r.Node) && uuidRe.MatchString(r.Sub)
}

// adminAuroraHomeCutHandler: POST /api/auth/admin/aurora/accounts/:id/homes/cut
// {node_id, user_id, also: [{node_id, user_id}], note, admin_password, admin_code, confirm}
// → そのホームの行を cut にし、そのホームから入ったセッションを消す（記録 home_cut）。also は、そのホームの証明で足したホーム（一緒に外す）。
// 最後の入口（ok）は外せない。
func adminAuroraHomeCutHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, _, state, ok := auroraAccountOf(c)
	if !ok || refuseRescued(c, state) {
		return
	}
	var req struct {
		homeRowRef
		Also     []homeRowRef `json:"also"`
		Note     string       `json:"note"`
		Password string       `json:"admin_password"`
		MFACode  string       `json:"admin_code"`
		Confirm  string       `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Also) > 4 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	node, sub, valid := req.parse()
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "外すホームを選んでください。"})
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || len([]rune(note)) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "理由のメモを入れてください（500 文字まで）。"})
		return
	}
	ctx := c.Request.Context()
	main, found, err := loadHomeRow(ctx, dbAuth, node, sub, false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if !found || main.UserID != id {
		c.JSON(http.StatusNotFound, gin.H{"error": "そのホームは、このアカウントにありません。"})
		return
	}
	if strings.TrimSpace(req.Confirm) != nameOr(main.Name, main.Node) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため、外すホームの名前を打ち込んでください。"})
		return
	}
	admin := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, admin, req.Password, req.MFACode) {
		return
	}
	targets := []homeRowRef{req.homeRowRef}
	for _, a := range req.Also {
		if _, _, ok := a.parse(); !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "一緒に外すホームが違います。"})
			return
		}
		if !slices.Contains(targets, a) {
			targets = append(targets, a)
		}
	}
	var (
		dm       *displayMove
		cutNodes []string
	)
	refusal := func(st int, msg string) error { return &assertionRefusal{st, msg} }
	err = pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error {
		if ok, err := lockAccount(ctx, tx, id); err != nil {
			return err
		} else if !ok {
			return refusal(http.StatusNotFound, "見つかりません。")
		}
		rows, err := loadAccountHomes(ctx, tx, id, true)
		if err != nil {
			return err
		}
		find := func(t homeRowRef) *accountHome {
			n, s, _ := t.parse()
			for i := range rows {
				if rows[i].Node == n && rows[i].Sub == s {
					return &rows[i]
				}
			}
			return nil
		}
		cutting := map[string]bool{}
		for i, t := range targets {
			r := find(t)
			switch {
			case r == nil:
				return refusal(http.StatusConflict, "ホームが同時に変わりました。読み込み直してください。")
			case r.State == "cut":
				if i == 0 {
					return refusal(http.StatusConflict, "このホームは、もう外してあります。")
				}
				continue
			case i > 0 && r.AddedVia != node:
				return refusal(http.StatusBadRequest, "一緒に外せるのは、このホームの証明で足したホームだけです。")
			}
			cutting[homeKey(r.Node, r.Sub)] = true
		}
		cutsOK, okLeft := false, 0
		for _, r := range rows {
			if r.State != "ok" {
				continue
			}
			if cutting[homeKey(r.Node, r.Sub)] {
				cutsOK = true
			} else {
				okLeft++
			}
		}
		if cutsOK && okLeft == 0 {
			return refusal(http.StatusConflict, "最後の入口のホームは外せません。止めるか、ホームが消えていれば救済を使ってください。")
		}
		for _, r := range rows {
			if !cutting[homeKey(r.Node, r.Sub)] {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET state = 'cut', cut_at = now(), cut_by = $3, cut_note = $4
				WHERE home_node_id = $1 AND home_user_id = $2`, r.Node, r.Sub, admin, note); err != nil {
				return err
			}
			cutNodes = append(cutNodes, r.Node)
		}
		dm, err = moveDisplayHome(ctx, tx, id)
		return err
	})
	var ref *assertionRefusal
	if errors.As(err, &ref) {
		c.JSON(ref.status, gin.H{"error": ref.msg})
		return
	}
	if err != nil {
		log.Printf("ERROR: aurora home cut: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "外せませんでした。"})
		return
	}
	bg := context.WithoutCancel(ctx)
	for _, n := range cutNodes {
		if _, err := revokeSessions(bg, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2)", id, n); err != nil {
			log.Printf("WARN: aurora home cut: revoke sessions: %v", err)
		}
		auroraAudit(bg, "home_cut", n, &id, fmt.Sprintf("by %s: %s", admin, note))
	}
	auditDisplayMove(bg, id, dm)
	c.Status(http.StatusNoContent)
}

// adminAuroraHomeRestoreHandler: POST /api/auth/admin/aurora/accounts/:id/homes/restore {node_id, user_id, note, admin_password, admin_code}
// → 外したホーム（left・cut）を ok に戻す。hid を消し、hid_eff を今にする（それより前の外すで、また外れないように。4.2.1）。
// 戻すときも数（2 つまで）を見る。表示のホームは戻さない（4.5）。
func adminAuroraHomeRestoreHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, _, state, ok := auroraAccountOf(c)
	if !ok || refuseRescued(c, state) {
		return
	}
	var req struct {
		homeRowRef
		Note     string `json:"note"`
		Password string `json:"admin_password"`
		MFACode  string `json:"admin_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	node, sub, valid := req.parse()
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "戻すホームを選んでください。"})
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || len([]rune(note)) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "理由のメモを入れてください（500 文字まで）。"})
		return
	}
	ctx := c.Request.Context()
	admin := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, admin, req.Password, req.MFACode) {
		return
	}
	refusal := func(st int, msg string) error { return &assertionRefusal{st, msg} }
	var was string
	err := pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error {
		if ok, err := lockAccount(ctx, tx, id); err != nil {
			return err
		} else if !ok {
			return refusal(http.StatusNotFound, "見つかりません。")
		}
		rows, err := loadAccountHomes(ctx, tx, id, true)
		if err != nil {
			return err
		}
		var r *accountHome
		for i := range rows {
			if rows[i].Node == node && rows[i].Sub == sub {
				r = &rows[i]
			}
		}
		switch {
		case r == nil:
			return refusal(http.StatusNotFound, "そのホームは、このアカウントにありません。")
		case r.State == "ok":
			return refusal(http.StatusConflict, "このホームは外れていません。")
		case len(entrances(rows)) >= 2:
			return refusal(http.StatusConflict, "このアカウントの入口は、もう 2 つです。戻すには、先にほかのホームを外してください。")
		}
		was = r.State
		_, err = tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET state = 'ok', hid = NULL, hid_eff = extract(epoch FROM now())::bigint,
			left_hid = NULL, left_at = NULL, cut_at = NULL, cut_by = NULL, cut_note = '' WHERE home_node_id = $1 AND home_user_id = $2`, node, sub)
		return err
	})
	var ref *assertionRefusal
	if errors.As(err, &ref) {
		c.JSON(ref.status, gin.H{"error": ref.msg})
		return
	}
	if err != nil {
		log.Printf("ERROR: aurora home restore: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "戻せませんでした。"})
		return
	}
	auroraAudit(context.WithoutCancel(ctx), "home_restored", node, &id, fmt.Sprintf("by %s (was %s): %s", admin, was, note))
	c.Status(http.StatusNoContent)
}

// homeRowsAddedVia は、node の証明で足したホームの行（まとめて止める・外すときに一緒に出す。5.3。見直し M-2）。
func homeRowsAddedVia(ctx context.Context, node string) ([]gin.H, error) {
	rows, err := dbAuth.Query(ctx, `SELECT h.user_id, COALESCE(u.username, ''), h.home_node_id, h.home_user_id, h.home_name, h.state, h.added_at
		FROM auth_aurora_account_homes h LEFT JOIN users u ON u.id = h.user_id
		WHERE h.added_via = $1 AND h.home_node_id <> $1 ORDER BY h.added_at DESC LIMIT 200`, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			user, sub             uuid.UUID
			username, n, name, st string
			added                 time.Time
		)
		if err := rows.Scan(&user, &username, &n, &sub, &name, &st, &added); err != nil {
			return nil, err
		}
		out = append(out, gin.H{"account_id": user.String(), "username": username, "node_id": n, "node_id_display": formatNodeID(n),
			"name": name, "user_id": sub.String(), "state": st, "added_at": added.Unix()})
	}
	return out, rows.Err()
}

// adminAuroraAddedViaHandler: GET /api/auth/admin/aurora/homes/:node/added → その鯖の証明で足したホーム（5.3）
func adminAuroraAddedViaHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	node := c.Param("node")
	if !nodeIDRe.MatchString(node) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ノード ID が違います。"})
		return
	}
	out, err := homeRowsAddedVia(c.Request.Context(), node)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"homes": out})
}
