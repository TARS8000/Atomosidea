package main

// 共通ログインの管理者向け API（/api/auth/admin/aurora/...。Docs/AuroraLogin.md 3.5）。
// どれも DB の is_admin で確かめる（requireAdmin）。

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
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
		"local_login":          localLoginMode(),
		"default_home":         auroraDefaultHome(),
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
	ci, err := loadChoiceAdminInfo(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	// アカウントごと（表示のホームを代表に。ホームの行は homes に全部。Docs/AuroraLoginMultiHome.md 3.7・4.1）
	rows, err := dbAuth.Query(ctx, `SELECT a.user_id, COALESCE(u.username, ''), COALESCE(d.home_node_id, a.home_node_id), COALESCE(d.home_name, a.home_name),
		a.created_at, a.last_login_at, a.home_state, COALESCE(d.home_note, ''), COALESCE(u.status, 'deleted_data'), COALESCE(u.provider, ''),
		COALESCE(u.is_admin, FALSE), COALESCE(d.home_user_id, a.home_user_id),
		r.rescued_at, COALESCE(r.login_id, ''), COALESCE(r.note, ''), COALESCE(r.old_username, ''), COALESCE(ru.username, '')
		FROM auth_aurora_accounts a LEFT JOIN users u ON u.id = a.user_id
		LEFT JOIN LATERAL (SELECT home_node_id, home_user_id, home_name, home_note FROM auth_aurora_account_homes
		  WHERE user_id = a.user_id ORDER BY display DESC, added_at, home_node_id LIMIT 1) d ON TRUE
		LEFT JOIN auth_aurora_rescues r ON r.user_id = a.user_id LEFT JOIN users ru ON ru.id = r.admin_id
		WHERE ($1 = '' OR EXISTS (SELECT 1 FROM auth_aurora_account_homes x WHERE x.user_id = a.user_id AND x.home_node_id = $1))
		ORDER BY a.last_login_at DESC LIMIT 500`, home)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	type acct struct {
		id       uuid.UUID
		h        gin.H
		provider string
		isAdmin  bool
		status   string
		state    string
	}
	accts := []acct{}
	for rows.Next() {
		var (
			id, homeUser                       uuid.UUID
			name, node, homeName               string
			created, last                      time.Time
			accState, note, userStatus         string
			provider                           string
			isAdmin                            bool
			rescuedAt                          *time.Time
			loginID, rnote, oldName, rescuedBy string
		)
		if err := rows.Scan(&id, &name, &node, &homeName, &created, &last, &accState, &note, &userStatus, &provider, &isAdmin, &homeUser,
			&rescuedAt, &loginID, &rnote, &oldName, &rescuedBy); err != nil {
			break
		}
		if o, ok := ci.origHome[id]; ok && (isSupersededMark(node) || accState == "superseded") {
			// 止めたアカウントのホームの行は auth_aurora_supersedes に移してあるので、元のホームを出す（M4）
			node, homeName = o[0], o[2]
			homeUser, _ = uuid.Parse(o[1])
		}
		// 前の画面との互換：home_state はアカウントの状態（rescued・superseded）か、表示のホームの答え（gone・revoked・moved）
		homeState := accState
		if homeState == "ok" && note != "" {
			homeState = note
		}
		h := gin.H{"id": id.String(), "username": name, "home_node_id": node, "home_node_id_display": formatNodeID(node),
			"home_name": homeName, "created_at": created.Unix(), "last_login_at": last.Unix(), "home_state": homeState, "status": userStatus,
			"home_user_id": homeUser.String()}
		if r, ok := ci.relink[id]; ok && accState != "superseded" && provider == "aurora" {
			h["relink"] = r
		}
		if s, ok := ci.superseded[id]; ok {
			h["superseded"] = s
		}
		if _, ok := ci.results[id]; ok {
			h["choice_resettable"] = true
		}
		if ci.pending[id] {
			h["choice_pending"] = true
		}
		if rescuedAt != nil {
			h["rescue"] = gin.H{"at": rescuedAt.Unix(), "login_id": loginID, "note": rnote, "old_username": oldName, "by": rescuedBy}
		}
		accts = append(accts, acct{id: id, h: h, provider: provider, isAdmin: isAdmin, status: userStatus, state: accState})
	}
	rows.Close()

	// ホーム鯖ごとの「最後に届いた時刻」と、救済できるようになる時刻（Docs/AuroraLoginMove.md 7.1）
	now := time.Now()
	watch := map[string]homeWatch{}
	watchOf := func(n string) (homeWatch, error) {
		if w, ok := watch[n]; ok {
			return w, nil
		}
		w, err := loadHomeWatch(ctx, dbAuth, n)
		if err == nil {
			watch[n] = w
		}
		return w, err
	}
	var targets *moveTargets
	out := make([]gin.H, 0, len(accts))
	nodes := []string{}
	for _, a := range accts {
		id := a.id
		ev, err := evalAccountRescue(ctx, dbAuth, id, a.provider, a.isAdmin, a.status, a.state, now, watchOf, func() string {
			if targets == nil {
				t := loadMoveTargets(ctx)
				targets = &t
			}
			return targets.rescueState("moved", movedToOf(ctx, dbAuth, id))
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
			return
		}
		a.h["rescue_ok"] = ev.Code == ""
		if ev.Code != "" {
			a.h["rescue_problem"] = ev.Code
			if ev.Name != "" {
				a.h["rescue_problem_home"] = ev.Name
			}
		}
		if ev.None {
			a.h["no_entrance"] = true
			a.h["rescue_ready_at"] = ev.Watch.readyAt().Unix()
		}
		// ホームの行（入口・外したもの）。救済の見かた（届いているか）も行ごとに
		hs, err := loadAccountHomes(ctx, dbAuth, id, false)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
			return
		}
		homesView := make([]gin.H, 0, len(hs))
		for _, r := range hs {
			hv := gin.H{"node_id": r.Node, "node_id_display": formatNodeID(r.Node), "name": r.Name, "user_id": r.Sub.String(),
				"state": r.State, "note": r.Note, "display": r.Display, "added_by": r.AddedBy, "added_at": r.AddedAt.Unix()}
			if r.AddedVia != "" {
				hv["added_via"] = r.AddedVia
				hv["added_via_display"] = formatNodeID(r.AddedVia)
			}
			if r.LastAt != nil {
				hv["last_login_at"] = r.LastAt.Unix()
			}
			if r.LeftAt != nil {
				hv["left_at"] = r.LeftAt.Unix()
			}
			if r.CutAt != nil {
				hv["cut_at"] = r.CutAt.Unix()
				hv["cut_note"] = r.CutNote
			}
			for _, x := range ev.Homes {
				if !x.Pending && x.Row.Node == r.Node && x.Row.Sub == r.Sub {
					hv["rescue_ready"] = x.Code == ""
				}
			}
			homesView = append(homesView, hv)
			if r.State == "ok" && !slices.Contains(nodes, r.Node) {
				nodes = append(nodes, r.Node)
			}
		}
		a.h["homes"] = homesView
		// 待ちの行（まだ入ってきていない。Docs/AuroraLoginMultiHome.md 3.7・7.4）。救済の入口に数えるかも
		if pend, err := loadPendingHomes(ctx, dbAuth, id); err == nil && len(pend) > 0 {
			pv := make([]gin.H, 0, len(pend))
			for _, p := range pend {
				x := gin.H{"node_id": p.Node, "node_id_display": formatNodeID(p.Node), "name": homeNameOf(ctx, p.Node), "user_id": p.Sub.String(),
					"added_at": p.AddedAt.Unix(), "added_via": p.AddedVia, "added_via_display": formatNodeID(p.AddedVia), "counted": false}
				for _, h := range ev.Homes {
					if h.Pending && h.Row.Node == p.Node && h.Row.Sub == p.Sub {
						x["counted"] = true
						x["rescue_ready"] = h.Code == ""
					}
				}
				pv = append(pv, x)
			}
			a.h["pending_homes"] = pv
		}
		if a.state == "moved" || a.h["home_state"] == "moved" {
			if targets == nil {
				t := loadMoveTargets(ctx)
				targets = &t
			}
			if v := targets.movedToView(movedToOf(ctx, dbAuth, id)); v != nil {
				a.h["moved_to"] = v
			}
		}
		if _, ok := a.h["home_node_id"].(string); ok && !slices.Contains(nodes, a.h["home_node_id"].(string)) && a.state != "superseded" {
			nodes = append(nodes, a.h["home_node_id"].(string))
		}
		out = append(out, a.h)
	}
	homesOut := []gin.H{}
	for _, n := range nodes {
		w, err := watchOf(n)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
			return
		}
		e := gin.H{"node_id": n, "watch_started_at": w.Started.Unix(), "rescue_ready": w.problem(now) == "", "rescue_ready_at": w.readyAt().Unix(),
			"watch_stale": w.watchStale(now), "auto_quarantined": w.autoQuarantined()}
		if w.LastSeen != nil {
			e["watch_last_seen_at"] = w.LastSeen.Unix()
		}
		if w.Resumed != nil {
			e["watch_resumed_at"] = w.Resumed.Unix()
		}
		if w.FailReason != "" {
			e["watch_fail_reason"] = watchFailText(w.FailReason)
		}
		// 何で見張っているか（peer：相手との握手／net：相手が 1 つで、インターネットに届いている。I5 の 2）
		if w.WatchMode != "" {
			e["watch_mode"] = w.WatchMode
		}
		// インターネットで見張るのが使えるか（AURORA_WATCH_NET_URLS が off でない）。断る文に決まりを添えるかに使う
		e["watch_net"] = watchNetEnabled()
		if w.Quarantined != nil {
			e["quarantined_at"] = w.quarantineShownAt().Unix()
			e["quarantine_kind"] = quarantineKindText(w.QuarantineKind)
		}
		if w.Released != nil {
			e["released_at"] = w.Released.Unix()
		}
		if w.LastOK != nil {
			e["last_ok_at"] = w.LastOK.Unix()
		}
		if w.Removed != nil {
			e["removed_at"] = w.Removed.Unix()
		}
		if w.Blocked != nil {
			e["blocked_at"] = w.Blocked.Unix()
		}
		if w.Closing != nil {
			// ホーム鯖が閉じる予定（6.4 の 3）：付け替え済みの人数（ひもづいたアカウントは画面で、今の人数に足す）
			e["closing_at"] = w.Closing.Unix()
			e["closing_relinked"] = homeClosingRelinked(ctx, n)
		}
		homesOut = append(homesOut, e)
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
	resp := gin.H{"accounts": out, "blocked_homes": blocked, "homes": homesOut,
		"rescue_wait_days": int(rescueWait() / (24 * time.Hour))}
	// edge のノード ID が変わって見張りが止まっている：画面に「始め直す」を出す
	if ne := watchNewEdgeInfo(ctx); ne != nil {
		resp["watch_new_edge"] = ne
	}
	c.JSON(http.StatusOK, resp)
}

// auroraAccountOf は id がひもづいたアカウントか確かめる（ほかのアカウントをこの API で止めさせない）。
// 戻り値は user_id・ホーム鯖・home_state。
func auroraAccountOf(c *gin.Context) (uuid.UUID, string, string, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return uuid.Nil, "", "", false
	}
	var home, state string
	err = dbAuth.QueryRow(c.Request.Context(), `SELECT COALESCE((SELECT home_node_id FROM auth_aurora_account_homes h WHERE h.user_id = a.user_id
		ORDER BY h.display DESC, h.added_at LIMIT 1), ''), a.home_state FROM auth_aurora_accounts a WHERE a.user_id = $1`, id).Scan(&home, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return uuid.Nil, "", "", false
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return uuid.Nil, "", "", false
	}
	return id, home, state, true
}

// refuseRescued は救済したアカウント（もうこの鯖のふつうのアカウント）を、ほかの鯖のアカウントの「止める・戻す」で触らせない。
func refuseRescued(c *gin.Context, state string) bool {
	if state == "superseded" {
		// 選ばなかったアカウント（M4）：戻すのは「選び直させる」「付け替えを戻す」
		c.JSON(http.StatusConflict, gin.H{"error": "このアカウントは、本人がもう一方のアカウントを選んだため止めてあります。戻すには「選び直させる」を使ってください。"})
		return true
	}
	if state != "rescued" {
		return false
	}
	c.JSON(http.StatusConflict, gin.H{"error": "このアカウントは、この鯖のふつうのアカウントに切り替えてあります。"})
	return true
}

// adminAuroraSuspendHandler: POST /api/auth/admin/aurora/accounts/:id/suspend
func adminAuroraSuspendHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, home, state, ok := auroraAccountOf(c)
	if !ok || refuseRescued(c, state) {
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
	id, home, state, ok := auroraAccountOf(c)
	if !ok || refuseRescued(c, state) {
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
	id, home, _, ok := auroraAccountOf(c)
	if !ok {
		return
	}
	// 救済したアカウントは provider が local（行を消し、ユーザー名を控える）。今の provider で消す
	provider := "aurora"
	_ = dbAuth.QueryRow(c.Request.Context(), "SELECT provider FROM users WHERE id = $1", id).Scan(&provider)
	// 管理者の画面が閉じても後始末を途中で止めない（本人の削除と同じ）
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cleanupErrors, status, msg := deleteUserAccount(ctx, id, provider)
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
			// 救済・付け替えと同じロックを取ってやめる（止めた前提で動いている救済のあいだに、やめるのが割り込まないように）
			if err := pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", homeBlocksLock); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", node)
				return err
			}); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "戻せませんでした。"})
				return
			}
			auroraAudit(ctx, "home_unblocked", node, nil, "by "+admin.String())
			c.Status(http.StatusNoContent)
			return
		}
		// 付け替えと同時でも抜けないように、付け替えと同じロックを取って止める（aurora_move_b.go の homeBlocksLock）
		if err := pgx.BeginFunc(ctx, dbAuth, func(tx pgx.Tx) error { return insertHomeBlock(ctx, tx, node) }); err != nil {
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
	// 表示のホーム（Docs/AuroraLoginMultiHome.md 4.5）
	_ = dbAuth.QueryRow(ctx, `SELECT home_node_id, home_name FROM auth_aurora_account_homes WHERE user_id = $1
		ORDER BY display DESC, added_at LIMIT 1`, userID).Scan(&node, &name)
	return node, name
}
