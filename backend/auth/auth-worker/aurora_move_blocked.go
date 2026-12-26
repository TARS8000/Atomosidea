package main

// 止めた鯖を含む引っ越し（表 M の M-0b）の断りの文と記録、鯖B の管理者が手で付け替える
// （Docs/AuroraLoginMultiHome.md 4.2.6・5.6。H4）。
//
//   - 断りの文は、本当に開く道だけを出す：① もう 1 つのホームから入れる、①b 待ちのホームから入れる、② 救済、③ 管理者に連絡。
//   - 断るたびに move_blocked を残し（auth_aurora_move_blocks）、管理画面に出す。
//   - [手で付け替える] は ③ で、鎖の署名が全部通った（verified）、元の行が 1 つのものだけ。付け替える直前に表 M を通し直す。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const moveBlocksSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_aurora_move_blocks (
    id          BIGSERIAL PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    first_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    l_node      TEXT NOT NULL,
    l_sub       UUID NOT NULL,
    l_name      TEXT NOT NULL DEFAULT '',
    l_display   TEXT NOT NULL DEFAULT '',
    src_user_id UUID,
    src_node    TEXT NOT NULL DEFAULT '',
    src_sub     UUID,
    n_srcs      INT NOT NULL DEFAULT 0,
    blocked     TEXT[] NOT NULL DEFAULT '{}',
    kind        TEXT NOT NULL,
    certs       TEXT[] NOT NULL DEFAULT '{}',
    mid         TEXT NOT NULL DEFAULT '',
    verified    BOOLEAN NOT NULL DEFAULT FALSE,
    relinked_at TIMESTAMPTZ,
    relinked_by UUID,
    relink_note TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS auth_aurora_move_blocks_l_idx ON auth_aurora_move_blocks (l_node, l_sub);
`

// chainBlock は鎖の中に止めた鯖があったときの、断りの文と記録に使うもの。
type chainBlock struct {
	nodes []string // 当たった止めた鯖
	msg   string
	kind  string // 1・1b・2・3（M-0b の①〜③）、5（元のアカウントがもともと入れない。M-5 の文）
	srcs  []relinkCandidate
	moves []string
}

// blockedMoveChoice は元の行 1 つのときの断りの文と種類（M-0b の①〜③）。
func blockedMoveChoice(ctx context.Context, blocked []string, src relinkCandidate) (string, string, error) {
	if st, msg, _ := src.refusal(); st != 0 {
		return msg, "5", nil
	}
	rows, err := loadAccountHomes(ctx, dbAuth, src.UserID, false)
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	// ① 元の行のほかに、本当に入れる ok の行（止めていない・gone・revoked でない・7 日届かないではない。11 回目 S-2）
	for _, r := range rows {
		if (r.Node == src.HomeNode && r.Sub == src.HomeSub) || r.State != "ok" || r.Note == "gone" || r.Note == "revoked" {
			continue
		}
		if yes, err := homeIsBlocked(ctx, dbAuth, r.Node); err != nil {
			return "", "", err
		} else if yes {
			continue
		}
		w, err := loadHomeWatch(ctx, dbAuth, r.Node)
		if err != nil {
			return "", "", err
		}
		if w.ready(now) {
			continue
		}
		return fmt.Sprintf("引っ越しの途中に、この鯖で止めている鯖があります。引っ越しでは入れません。もう 1 つのホーム（%s）から入ってください。",
			homeNameOf(ctx, r.Node)), "1", nil
	}
	// ①b 救済の入口に数える待ちの行（そこから入れば T2-8 で X に入れる。12 回目 M-1）
	pend, err := countedPendingHomes(ctx, dbAuth, src.UserID, rows)
	if err != nil {
		return "", "", err
	}
	if len(pend) > 0 {
		return fmt.Sprintf("引っ越しの途中に、この鯖で止めている鯖があります。引っ越しでは入れません。"+
			"待ちのホーム（%s）から入ってください（そこから入ると、このアカウントに加わります）。", pend[0].Name), "1b", nil
	}
	// ② 止めた鯖が元の行のホームで、救済の条件にそのまま当たる（止めたホームの moved は数えない）
	if slices.Contains(blocked, src.HomeNode) && rescueAccountProblem(src.Provider.String, src.IsAdmin.Bool, src.Status.String, src.HomeState) == "" {
		return blockedMoveRescueMsg(), "2", nil
	}
	return blockedMoveMsg, "3", nil // ③
}

// recordMoveBlock は M-0b で断ったことを残す（同じ L・同じ元の行の、まだ付け替えていない記録があれば書き直す）。
// 鎖の署名が全部通るか（verified）は、今の控えた鍵で確かめる（断る判断には使わない。PR #39 見直し M-1）。
func recordMoveBlock(ctx context.Context, v bReq, a auroraAssertion, lSub uuid.UUID, cb *chainBlock) {
	if cb == nil {
		return
	}
	var (
		srcUser *uuid.UUID
		srcNode string
		srcSub  *uuid.UUID
	)
	if len(cb.srcs) == 1 {
		u, s := cb.srcs[0].UserID, cb.srcs[0].HomeSub
		srcUser, srcNode, srcSub = &u, cb.srcs[0].HomeNode, &s
	}
	verified, mid := false, ""
	if keys, err := loadPinnedKeys(ctx); err == nil {
		if hk, ok := keys[v.Home]; ok {
			if res, err := verifyMoveChain(cb.moves, v.Home, a.Sub, hk.Kid, keys, time.Now()); err == nil {
				undone, uerr := chainHasUndoneMove(ctx, dbAuth, res.Links)
				verified, mid = uerr == nil && !undone, res.lastMid()
			}
		}
	}
	var id int64
	err := dbAuth.QueryRow(ctx, `SELECT id FROM auth_aurora_move_blocks WHERE l_node = $1 AND l_sub = $2 AND relinked_at IS NULL
		AND src_user_id IS NOT DISTINCT FROM $3 AND src_node = $4 ORDER BY id DESC LIMIT 1`, v.Home, lSub, srcUser, srcNode).Scan(&id)
	switch {
	case err == nil:
		_, err = dbAuth.Exec(ctx, `UPDATE auth_aurora_move_blocks SET at = now(), l_name = $2, l_display = $3, src_sub = $4, n_srcs = $5, blocked = $6,
			kind = $7, certs = $8, mid = $9, verified = $10 WHERE id = $1`,
			id, cleanDisplayText(v.HomeName, 64), cleanDisplayText(a.Name, 64), srcSub, len(cb.srcs), cb.nodes, cb.kind, cb.moves, mid, verified)
	case errors.Is(err, pgx.ErrNoRows):
		err = dbAuth.QueryRow(ctx, `INSERT INTO auth_aurora_move_blocks (l_node, l_sub, l_name, l_display, src_user_id, src_node, src_sub, n_srcs, blocked, kind, certs, mid, verified)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING id`,
			v.Home, lSub, cleanDisplayText(v.HomeName, 64), cleanDisplayText(a.Name, 64), srcUser, srcNode, srcSub, len(cb.srcs), cb.nodes, cb.kind, cb.moves, mid, verified).Scan(&id)
	}
	if err != nil {
		log.Printf("WARN: aurora move_blocked record: %v", err)
		return
	}
	auroraAudit(ctx, "move_blocked", v.Home, srcUser, fmt.Sprintf("record %d kind %s blocked %s verified %v", id, cb.kind, strings.Join(cb.nodes, ","), verified))
}

// moveBlock は記録 1 つ。
type moveBlock struct {
	ID         int64
	At         time.Time
	FirstAt    time.Time
	LNode      string
	LSub       uuid.UUID
	LName      string
	LDisplay   string
	SrcUser    *uuid.UUID
	SrcNode    string
	SrcSub     *uuid.UUID
	NSrcs      int
	Blocked    []string
	Kind       string
	Certs      []string
	Mid        string
	Verified   bool
	RelinkedAt *time.Time
	RelinkedBy *uuid.UUID
	RelinkNote string
}

const moveBlockCols = `id, at, first_at, l_node, l_sub, l_name, l_display, src_user_id, src_node, src_sub, n_srcs, blocked, kind, certs, mid, verified,
	relinked_at, relinked_by, relink_note`

func scanMoveBlock(r pgx.Row) (moveBlock, error) {
	var b moveBlock
	err := r.Scan(&b.ID, &b.At, &b.FirstAt, &b.LNode, &b.LSub, &b.LName, &b.LDisplay, &b.SrcUser, &b.SrcNode, &b.SrcSub, &b.NSrcs, &b.Blocked, &b.Kind,
		&b.Certs, &b.Mid, &b.Verified, &b.RelinkedAt, &b.RelinkedBy, &b.RelinkNote)
	return b, err
}

// canRelink は [手で付け替える] を出せるか（③・verified・元の行が 1 つ・まだ付け替えていない。5.6）。
func (b moveBlock) canRelink() bool {
	return b.Kind == "3" && b.Verified && b.NSrcs == 1 && b.SrcUser != nil && b.SrcSub != nil && b.RelinkedAt == nil
}

// moveBlockKindText は管理画面の文（5.6）。
func moveBlockKindText(b moveBlock) string {
	switch b.Kind {
	case "1":
		return "① もう 1 つのホームから入れます。付け替えは要りません。"
	case "1b":
		return "①b 待ちのホームから入れます。付け替えは要りません。"
	case "2":
		return "② 止めたのは元のホームです。救済を使ってください（止めた鯖の言うことでは付け替えません）。"
	case "5":
		return "元のアカウントは、もともと入れない状態です（救済した・止めた・消したなど）。"
	}
	if b.NSrcs > 1 {
		return "③ 引っ越し元のアカウントが 2 つ以上あります。手では付け替えられません。"
	}
	if !b.Verified {
		return "③ 鎖の署名が通りません（作りものかもしれません）。手では付け替えられません。"
	}
	return "③ 途中の鯖を止めています。本人を確かめてから、手で付け替えられます。"
}

// adminMoveBlocksHandler: GET /api/auth/admin/aurora/move-blocks → 止めた鯖を含む引っ越しで断った記録（新しい順 100 件）。
func adminMoveBlocksHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	rows, err := dbAuth.Query(ctx, `SELECT `+moveBlockCols+` FROM auth_aurora_move_blocks ORDER BY (relinked_at IS NULL) DESC, at DESC LIMIT 100`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (moveBlock, error) { return scanMoveBlock(r) })
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	out := make([]gin.H, 0, len(list))
	for _, b := range list {
		names := make([]string, 0, len(b.Blocked))
		for _, n := range b.Blocked {
			names = append(names, homeNameOf(ctx, n))
		}
		h := gin.H{"id": b.ID, "at": b.At.Unix(), "first_at": b.FirstAt.Unix(), "to_name": nameOr(b.LName, formatNodeID(b.LNode)),
			"to_node_id_display": formatNodeID(b.LNode), "to_display": b.LDisplay, "blocked": names, "kind": b.Kind, "kind_text": moveBlockKindText(b),
			"verified": b.Verified, "sources": b.NSrcs, "can_relink": b.canRelink(), "mid": b.Mid}
		if b.SrcUser != nil {
			var username string
			_ = dbAuth.QueryRow(ctx, "SELECT username FROM users WHERE id = $1", *b.SrcUser).Scan(&username)
			h["account_id"], h["account_username"] = b.SrcUser.String(), username
			h["from_name"], h["from_node_id_display"] = homeNameOf(ctx, b.SrcNode), formatNodeID(b.SrcNode)
		}
		if b.RelinkedAt != nil {
			h["relinked_at"] = b.RelinkedAt.Unix()
			h["relink_note"] = b.RelinkNote
		}
		out = append(out, h)
	}
	c.JSON(http.StatusOK, gin.H{"blocks": out})
}

// adminRelinkMoveBlockHandler: POST /api/auth/admin/aurora/move-blocks/:id/relink（5.6）
// 理由のメモ・管理者のパスワード（と 2 段階認証）・付け替え先の名前の打ち込み。直前に表 M を通し直す（M-0b だけ飛ばす）。
func adminRelinkMoveBlockHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	var req struct {
		Note          string `json:"note"`
		Confirm       string `json:"confirm"`
		AdminPassword string `json:"admin_password"`
		AdminCode     string `json:"admin_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が正しくありません。"})
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" || len([]rune(note)) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "本人をどう確かめたかを、メモに書いてください（500 文字まで）。"})
		return
	}
	b, err := scanMoveBlock(dbAuth.QueryRow(ctx, `SELECT `+moveBlockCols+` FROM auth_aurora_move_blocks WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if !b.canRelink() {
		c.JSON(http.StatusConflict, gin.H{"error": moveBlockKindText(b)})
		return
	}
	toName := nameOr(b.LName, formatNodeID(b.LNode))
	if strings.TrimSpace(req.Confirm) != toName {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため、付け替え先の鯖の名前をそのまま打ってください。"})
		return
	}
	adminID := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, adminID, req.AdminPassword, req.AdminCode) {
		return
	}
	refuse := func(st int, msg string) {
		auroraAudit(ctx, "relink_by_admin_refused", b.LNode, b.SrcUser, fmt.Sprintf("record %d: %s", b.ID, msg))
		c.JSON(st, gin.H{"error": msg})
	}
	// 表 M を通し直す（5.6）
	if blocked, err := homeIsBlocked(ctx, dbAuth, b.LNode); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	} else if blocked { // M-0
		refuse(http.StatusConflict, "付け替え先の鯖を、この鯖で止めています。")
		return
	}
	keys, err := loadPinnedKeys(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	hk, ok := keys[b.LNode]
	if !ok {
		refuse(http.StatusConflict, "付け替え先の鯖の鍵を控えていません。")
		return
	}
	res, err := verifyMoveChain(b.Certs, b.LNode, b.LSub.String(), hk.Kid, keys, time.Now())
	if err != nil { // M-1：今の控えた鍵で全部確かめ直す
		refuse(http.StatusConflict, "鎖の署名を、今の控えた鍵で確かめられません。")
		return
	}
	if undone, err := chainHasUndoneMove(ctx, dbAuth, res.Links); err != nil || undone {
		refuse(http.StatusConflict, "鎖に、付け替えを戻した引っ越しが入っています。")
		return
	}
	if _, ok, err := loadHomeRow(ctx, dbAuth, b.LNode, b.LSub, false); err != nil || ok { // M-4
		refuse(http.StatusConflict, "付け替え先の鯖の人は、もうこの鯖にアカウントがあります（付け替えは要りません）。")
		return
	}
	if away, err := relinkedAway(ctx, dbAuth, b.LNode, b.LSub); err != nil || away {
		refuse(http.StatusConflict, "付け替え先の鯖の人は、もう別の鯖へ引っ越しています。")
		return
	}
	keysOf := make([]string, 0, len(res.Sources))
	for _, s := range res.Sources {
		keysOf = append(keysOf, s[0]+":"+s[1])
	}
	found, err := queryRelinkCandidates(ctx, dbAuth, keysOf, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	switch {
	case len(found) == 0: // M-2
		refuse(http.StatusConflict, "引っ越し元のアカウントが、もうこの鯖にありません。")
		return
	case len(found) > 1: // M-3
		refuse(http.StatusConflict, "引っ越し元のアカウントが 2 つ以上あります。手では付け替えられません。")
		return
	}
	src := found[0]
	if src.UserID != *b.SrcUser || src.HomeNode != b.SrcNode || src.HomeSub != *b.SrcSub {
		refuse(http.StatusConflict, "引っ越し元のアカウントが、記録のときから変わっています。")
		return
	}
	if st, msg, _ := src.refusal(); st != 0 { // M-5
		refuse(http.StatusConflict, msg)
		return
	}
	if src.RowState != "ok" { // M-6
		refuse(http.StatusConflict, removedHomeMsg)
		return
	}
	// 記録のときより止めた鯖が増えていたら、付け替えずにもう一度出す（11 回目 S-1）
	hops := parseMoveHops(b.Certs)
	now, err := blockedHomes(ctx, dbAuth, moveNodesFrom(hops, src.HomeNode, src.HomeSub.String()))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	for _, n := range now {
		if !slices.Contains(b.Blocked, n) {
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_move_blocks SET blocked = $2 WHERE id = $1", b.ID, now)
			refuse(http.StatusConflict, "記録のときより、止めている鯖が増えています。もう一度確かめてください。")
			return
		}
	}
	res.hops = hops
	v := bReq{Home: b.LNode, HomeName: b.LName}
	as := auroraAssertion{Iss: b.LNode, Sub: b.LSub.String(), Name: b.LDisplay, Gid: uuid.Nil.String()}
	u, err := relinkAccountAllow(ctx, v, as, src, res, b.Blocked)
	if err != nil {
		var ae *assertionRefusal
		if errors.As(err, &ae) {
			refuse(http.StatusConflict, ae.msg)
			return
		}
		log.Printf("ERROR: aurora relink by admin: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_move_blocks SET relinked_at = now(), relinked_by = $2, relink_note = $3 WHERE id = $1", b.ID, adminID, note)
	auroraAudit(ctx, "relinked_by_admin", b.LNode, &u.ID, fmt.Sprintf("record %d by %s: %s", b.ID, adminID, note))
	c.JSON(http.StatusOK, gin.H{"ok": true, "username": u.Username})
}
