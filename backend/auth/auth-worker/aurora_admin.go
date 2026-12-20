package main

// 共通ログインの管理者向け API（/api/auth/admin/aurora/...。Docs/AuroraLogin.md 3.5）。
// どれも DB の is_admin で確かめる（requireAdmin）。

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// adminAuroraInfoHandler: GET /api/auth/admin/aurora/info → 設定と、この鯖のログインの鍵の指紋
func adminAuroraInfoHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	resp := gin.H{
		"enabled":              aurora.enabled,
		"home":                 aurora.homeCapable(),
		"session_max_days":     int(aurora.sessMax / (24 * time.Hour)),
		"offline_grace_days":   int(aurora.grace / (24 * time.Hour)),
		"code_ttl_minutes":     int(aurora.codeTTL / time.Minute),
		"max_new_per_day":      aurora.newDay,
		"max_accounts":         aurora.maxAccts,
		"reauth_after_minutes": int(aurora.reauth / time.Minute),
	}
	if aurora.homeCapable() {
		resp["kid"] = kidOf(aurora.pub())
		resp["kid_display"] = formatKid(kidOf(aurora.pub()))
	}
	c.JSON(http.StatusOK, resp)
}

// adminAuroraAccountsHandler: GET /api/auth/admin/aurora/accounts?home=
func adminAuroraAccountsHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	home := c.Query("home")
	if home != "" && !nodeIDRe.MatchString(home) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ホーム鯖の指定が違います。"})
		return
	}
	rows, err := dbAuth.Query(ctx, `SELECT a.user_id, COALESCE(u.username, ''), a.home_node_id, a.home_name, a.created_at, a.last_login_at,
		a.home_state, COALESCE(u.status, 'deleted_data')
		FROM auth_aurora_accounts a LEFT JOIN users u ON u.id = a.user_id
		WHERE ($1 = '' OR a.home_node_id = $1) ORDER BY a.last_login_at DESC LIMIT 500`, home)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			id                    uuid.UUID
			name, node, homeName  string
			created, last         time.Time
			homeState, userStatus string
		)
		if err := rows.Scan(&id, &name, &node, &homeName, &created, &last, &homeState, &userStatus); err != nil {
			break
		}
		out = append(out, gin.H{"id": id.String(), "username": name, "home_node_id": node, "home_node_id_display": formatNodeID(node),
			"home_name": homeName, "created_at": created.Unix(), "last_login_at": last.Unix(), "home_state": homeState, "status": userStatus})
	}
	var blocked []string
	if brows, err := dbAuth.Query(ctx, "SELECT node_id FROM auth_aurora_home_blocks ORDER BY blocked_at"); err == nil {
		for brows.Next() {
			var n string
			if brows.Scan(&n) == nil {
				blocked = append(blocked, n)
			}
		}
		brows.Close()
	}
	if blocked == nil {
		blocked = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"accounts": out, "blocked_homes": blocked})
}

// auroraAccountOf は id がひもづいたアカウントか確かめる（ほかのアカウントをこの API で止めさせない）。
func auroraAccountOf(c *gin.Context) (uuid.UUID, string, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return uuid.Nil, "", false
	}
	var home string
	err = dbAuth.QueryRow(c.Request.Context(), "SELECT home_node_id FROM auth_aurora_accounts WHERE user_id = $1", id).Scan(&home)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return uuid.Nil, "", false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return uuid.Nil, "", false
	}
	return id, home, true
}

// adminAuroraSuspendHandler: POST /api/auth/admin/aurora/accounts/:id/suspend
func adminAuroraSuspendHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, home, ok := auroraAccountOf(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	tag, err := dbAuth.Exec(ctx, "UPDATE users SET status = 'suspended' WHERE id = $1 AND provider = 'aurora' AND status = 'active'", id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "止められませんでした。"})
		return
	}
	if _, err := revokeSessions(ctx, "user_id = $1", id); err != nil {
		log.Printf("WARN: aurora suspend revoke: %v", err)
	}
	if tag.RowsAffected() > 0 {
		admin := c.MustGet("userUUID").(uuid.UUID)
		auroraAudit(ctx, "account_suspended", home, &id, "by "+admin.String())
	}
	c.Status(http.StatusNoContent)
}

// adminAuroraResumeHandler: POST /api/auth/admin/aurora/accounts/:id/resume
func adminAuroraResumeHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, home, ok := auroraAccountOf(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	tag, err := dbAuth.Exec(ctx, "UPDATE users SET status = 'active' WHERE id = $1 AND provider = 'aurora' AND status = 'suspended'", id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "戻せませんでした。"})
		return
	}
	if tag.RowsAffected() > 0 {
		admin := c.MustGet("userUUID").(uuid.UUID)
		auroraAudit(ctx, "account_resumed", home, &id, "by "+admin.String())
	}
	c.Status(http.StatusNoContent)
}

// adminAuroraDeleteHandler: DELETE /api/auth/admin/aurora/accounts/:id（作品も消える。ふつうの削除と同じ処理）
func adminAuroraDeleteHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, home, ok := auroraAccountOf(c)
	if !ok {
		return
	}
	// 管理者の画面が閉じても後始末を途中で止めない（本人の削除と同じ）
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cleanupErrors, status, msg := deleteUserAccount(ctx, id, "aurora")
	if status != 0 {
		c.JSON(status, gin.H{"error": msg, "cleanupErrors": cleanupErrors})
		return
	}
	admin := c.MustGet("userUUID").(uuid.UUID)
	auroraAudit(ctx, "account_deleted", home, &id, "by "+admin.String())
	c.JSON(http.StatusOK, gin.H{"cleanupErrors": cleanupErrors})
}

// adminAuroraHomeBlockHandler: POST /api/auth/admin/aurora/homes/:node/block・/unblock
// その鯖からのログインをまとめて止める（ひもづいたアカウントのセッションも全部消す）・戻す。
func adminAuroraHomeBlockHandler(block bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !requireAdmin(c) {
			return
		}
		node := c.Param("node")
		if !nodeIDRe.MatchString(node) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ノード ID が違います。"})
			return
		}
		ctx := c.Request.Context()
		admin := c.MustGet("userUUID").(uuid.UUID)
		if !block {
			if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", node); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "戻せませんでした。"})
				return
			}
			auroraAudit(ctx, "home_unblocked", node, nil, "by "+admin.String())
			c.Status(http.StatusNoContent)
			return
		}
		if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1) ON CONFLICT DO NOTHING", node); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "止められませんでした。"})
			return
		}
		if _, err := revokeSessions(ctx, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE home_node_id = $1)", node); err != nil {
			log.Printf("WARN: aurora home block revoke: %v", err)
		}
		auroraAudit(ctx, "home_blocked", node, nil, "by "+admin.String())
		c.Status(http.StatusNoContent)
	}
}

// adminAuroraKeysHandler: GET /api/auth/admin/aurora/keys → 相手ごとの控えた鍵と変わった鍵
func adminAuroraKeysHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	rows, err := dbAuth.Query(c.Request.Context(),
		"SELECT node_id, kid, pinned_at, pending_kid, pending_seen_at FROM auth_aurora_peer_keys ORDER BY pinned_at")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			node, kid  string
			pinned     time.Time
			pendingKid *string
			pendingAt  *time.Time
		)
		if err := rows.Scan(&node, &kid, &pinned, &pendingKid, &pendingAt); err != nil {
			break
		}
		k := gin.H{"node_id": node, "node_id_display": formatNodeID(node), "kid": kid, "kid_display": formatKid(kid), "pinned_at": pinned.Unix()}
		if pendingKid != nil {
			k["pending_kid"] = *pendingKid
			k["pending_kid_display"] = formatKid(*pendingKid)
			if pendingAt != nil {
				k["pending_seen_at"] = pendingAt.Unix()
			}
		}
		out = append(out, k)
	}
	c.JSON(http.StatusOK, gin.H{"keys": out})
}

// adminAuroraAcceptKeyHandler: POST /api/auth/admin/aurora/keys/:node/accept {kid}
// 変わった鍵を認める（画面で見た指紋を送らせ、そのあいだにまた変わっていたら断る）。
func adminAuroraAcceptKeyHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	node := c.Param("node")
	var req struct {
		Kid string `json:"kid"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !nodeIDRe.MatchString(node) || !kidRe.MatchString(req.Kid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "指定が違います。"})
		return
	}
	ctx := c.Request.Context()
	var old string
	err := dbAuth.QueryRow(ctx, `UPDATE auth_aurora_peer_keys p SET kid = p.pending_kid, pub = p.pending_pub, pinned_at = now(),
		pending_kid = NULL, pending_pub = NULL, pending_seen_at = NULL
		FROM (SELECT kid FROM auth_aurora_peer_keys WHERE node_id = $1) o
		WHERE p.node_id = $1 AND p.pending_kid = $2 RETURNING o.kid`, node, req.Kid).Scan(&old)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "その鍵はもう認める対象ではありません。画面を読み込み直してください。"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	admin := c.MustGet("userUUID").(uuid.UUID)
	auroraAudit(ctx, "key_accepted", node, nil, "old "+old+" new "+req.Kid+" by "+admin.String())
	c.Status(http.StatusNoContent)
}

// adminAuroraAuditHandler: GET /api/auth/admin/aurora/audit?limit=
func adminAuroraAuditHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := dbAuth.Query(c.Request.Context(), `SELECT a.id, a.at, a.kind, a.peer_node_id, a.user_id, COALESCE(u.username, ''), a.detail
		FROM auth_aurora_audit a LEFT JOIN users u ON u.id = a.user_id ORDER BY a.id DESC LIMIT $1`, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			id           int64
			at           time.Time
			kind, peer   string
			userID       *uuid.UUID
			name, detail string
		)
		if err := rows.Scan(&id, &at, &kind, &peer, &userID, &name, &detail); err != nil {
			break
		}
		e := gin.H{"id": id, "at": at.Unix(), "kind": kind, "peer_node_id": peer, "detail": detail}
		if peer != "" {
			e["peer_node_id_display"] = formatNodeID(peer)
		}
		if userID != nil {
			e["user_id"] = userID.String()
			e["username"] = name
		}
		out = append(out, e)
	}
	c.JSON(http.StatusOK, gin.H{"events": out})
}

// auroraHomeOf はひもづいたアカウントのホーム鯖（/me と画面の札に使う）。無ければ空。
func auroraHomeOf(ctx context.Context, userID uuid.UUID) (node, name string) {
	_ = dbAuth.QueryRow(ctx, "SELECT home_node_id, home_name FROM auth_aurora_accounts WHERE user_id = $1", userID).Scan(&node, &name)
	return node, name
}
