package main

// 引っ越し（Docs/AuroraLoginMove.md 4 章）：鯖A（引っ越し元）と鯖C（引っ越し先）の側。鯖B（付け替え）は aurora_move_b.go、
// 証明の署名と鎖の確かめは aurora_move_proto.go。
//
//   - 鯖C：本人が「ほかの鯖から引っ越してくる」で鯖A を選ぶ → 鯖A に引っ越しの要求（purpose "move"・to_sub）を出し、8 文字のコードを出す。
//     鯖A の予約（scheduled）を受けたら auth_aurora_moves_in に書き、決まる時刻を過ぎたら 1 時間ごとに証明を受け取りに行く。
//   - 鯖A：本人がコードを入れ、パスワード（と 2 段階認証）を入れ直して「引っ越す」と打つと予約（auth_aurora_moves、3 日後に決まる）。
//     1 分ごとの見回りで、決まる時刻を過ぎた予約に署名し、本人の許可を全部「moved」で終える。
//
// 鯖どうしの新しい項目・口は、相手が login_move を名乗ったときだけ送る（6.6。edge も確かめる）。

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// moveConfirmWord は鯖A の承認画面で打たせる言葉（4.5 の打ち込みの確かめ）。
	moveConfirmWord = "引っ越す"
	// moveCancelCooldown は取り消したあと次の予約をできない時間（4.5）。
	moveCancelCooldown = 24 * time.Hour
	// moveFetchEvery は鯖C が決まった引っ越しの証明を聞きに行く間隔、moveFetchGiveUp はあきらめるまで（4.7）。
	moveFetchEvery  = time.Hour
	moveFetchGiveUp = 30 * 24 * time.Hour
)

// moveDelay は許可してから引っ越しが決まるまでの待ち時間（AURORA_MOVE_DELAY_HOURS、既定 72 時間）。
var moveDelay = 72 * time.Hour

// moveSchemaSQL は引っ越しの表（Docs/AuroraLoginMove.md 5 章）。users は ALTER しない。
const moveSchemaSQL = `
-- 鯖A：引っ越しの予約と証明。決まったあとも消さない（鯖C が受け取りそこねても、あとで受け取れるように）
CREATE TABLE IF NOT EXISTS auth_aurora_moves (
    id             UUID PRIMARY KEY,
    user_id        UUID NOT NULL,
    to_node_id     TEXT NOT NULL,
    to_user_id     UUID NOT NULL,
    to_name        TEXT NOT NULL DEFAULT '',
    to_kid         TEXT NOT NULL,
    to_pub         BYTEA NOT NULL,
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    effective_at   TIMESTAMPTZ NOT NULL,
    state          TEXT NOT NULL DEFAULT 'waiting',
    cancelled_at   TIMESTAMPTZ,
    cancelled_by   TEXT,
    done_at        TIMESTAMPTZ,
    cert           TEXT,
    prev_chain     TEXT[] NOT NULL DEFAULT '{}',
    peers_snapshot JSONB NOT NULL DEFAULT '[]'::jsonb,
    fetched_at     TIMESTAMPTZ,
    acked_at       TIMESTAMPTZ
);
-- acked_at：鯖C が予約（mid）を受け取ったことを、鯖C からの moves/{mid} の問い合わせで知った時刻。無いまま決まる時刻になったら決めない（見直し M-2）。
-- この表は M3 で足したもので、M3 の前の版で作った鯖のために列だけ足す（ほかの表は ALTER しない）
ALTER TABLE auth_aurora_moves ADD COLUMN IF NOT EXISTS acked_at TIMESTAMPTZ;
CREATE UNIQUE INDEX IF NOT EXISTS auth_aurora_moves_waiting_idx ON auth_aurora_moves (user_id) WHERE state = 'waiting';
CREATE INDEX IF NOT EXISTS auth_aurora_moves_user_idx ON auth_aurora_moves (user_id);
-- 鯖C：受けた引っ越しと証明の鎖。1 人 1 回だけ（8 章の 15）。requested は鯖A の許可を待っているあいだ
CREATE TABLE IF NOT EXISTS auth_aurora_moves_in (
    user_id        UUID PRIMARY KEY,
    mid            UUID UNIQUE,
    rid            UUID,
    request_exp    TIMESTAMPTZ,
    from_node_id   TEXT NOT NULL,
    from_name      TEXT NOT NULL DEFAULT '',
    from_user_id   UUID,
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    effective_at   TIMESTAMPTZ,
    state          TEXT NOT NULL DEFAULT 'requested',
    chain          TEXT[] NOT NULL DEFAULT '{}',
    peers_snapshot JSONB NOT NULL DEFAULT '[]'::jsonb,
    last_try_at    TIMESTAMPTZ,
    done_at        TIMESTAMPTZ
);
-- 鯖B：付け替えの記録（戻すときにも使う。6.5）
CREATE TABLE IF NOT EXISTS auth_aurora_relinks (
    id             BIGSERIAL PRIMARY KEY,
    user_id        UUID NOT NULL,
    mid            UUID NOT NULL,
    from_node_id   TEXT NOT NULL,
    from_user_id   UUID NOT NULL,
    from_name      TEXT NOT NULL DEFAULT '',
    to_node_id     TEXT NOT NULL,
    to_user_id     UUID NOT NULL,
    to_name        TEXT NOT NULL DEFAULT '',
    old_username   TEXT NOT NULL DEFAULT '',
    new_username   TEXT NOT NULL DEFAULT '',
    at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    profile_synced BOOLEAN NOT NULL DEFAULT FALSE,
    notice_shown   BOOLEAN NOT NULL DEFAULT FALSE,
    undone_at      TIMESTAMPTZ,
    UNIQUE (mid, user_id)
);
CREATE INDEX IF NOT EXISTS auth_aurora_relinks_user_idx ON auth_aurora_relinks (user_id);
-- 鯖B：ホーム鯖が知らせてきた引っ越し（予約中の知らせと、決まった引っ越し先）。auth_aurora_accounts は ALTER しない
CREATE TABLE IF NOT EXISTS auth_aurora_account_moves (
    user_id        UUID PRIMARY KEY,
    moved_to       TEXT,
    moving_to_name TEXT,
    moving_at      TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// movePeerEntry は予約のときに控える「本人が許可していた鯖」（4.9 の 2。鯖C に渡す）。
type movePeerEntry struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
}

// ---- 鯖A：予約 ----

// moveOutState はこの人の、この鯖からの引っ越しの状態。
type moveOutState struct {
	MovedTo     string // 引っ越し済みなら引っ越し先の名前（空なら済んでいない）
	MovedToNode string
	MovedAt     time.Time
	Waiting     *moveOutRow
	CooldownTil time.Time
	HomeLink    bool // ホームを増やす予約か組がある（引っ越しと同時に持てない。Docs/AuroraLoginMultiHome.md 7.5）
	HomeLeft    bool // ホームの組から外した（引っ越せない。Docs/AuroraLoginMultiHome.md 5.1）
}

type moveOutRow struct {
	ID          uuid.UUID
	ToNode      string
	ToName      string
	EffectiveAt time.Time
	RequestedAt time.Time
	Acked       bool // 鯖C が予約を受け取った（M-2）
}

// loadMoveOut は引っ越し済みか・予約中か・取り消したばかりかを読む。
// 引っ越し済み：決まった引っ越し（done）のあとに、この鯖へ引っ越してきた（moves_in の done）ことが無い（A → C → A は戻ったとみなす）。
func loadMoveOut(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (moveOutState, error) {
	var s moveOutState
	var movedAt *time.Time
	var toName, toNode *string
	err := q.QueryRow(ctx, `SELECT m.to_name, m.to_node_id, m.done_at FROM auth_aurora_moves m
		WHERE m.user_id = $1 AND m.state = 'done'
		  AND NOT EXISTS (SELECT 1 FROM auth_aurora_moves_in i WHERE i.user_id = m.user_id AND i.state = 'done' AND i.done_at > m.done_at)
		ORDER BY m.done_at DESC LIMIT 1`, userID).Scan(&toName, &toNode, &movedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return s, err
	}
	if err == nil && movedAt != nil {
		s.MovedTo, s.MovedToNode, s.MovedAt = *toName, *toNode, *movedAt
		if s.MovedTo == "" {
			s.MovedTo = formatNodeID(s.MovedToNode)
		}
	}
	var w moveOutRow
	err = q.QueryRow(ctx, `SELECT id, to_node_id, to_name, effective_at, requested_at, acked_at IS NOT NULL FROM auth_aurora_moves
		WHERE user_id = $1 AND state = 'waiting'`, userID).Scan(&w.ID, &w.ToNode, &w.ToName, &w.EffectiveAt, &w.RequestedAt, &w.Acked)
	if err == nil {
		s.Waiting = &w
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return s, err
	}
	var cancelled *time.Time
	if err := q.QueryRow(ctx, `SELECT max(cancelled_at) FROM auth_aurora_moves WHERE user_id = $1 AND cancelled_by IS DISTINCT FROM 'system'`,
		userID).Scan(&cancelled); err != nil {
		return s, err
	}
	if cancelled != nil && time.Since(*cancelled) < moveCancelCooldown {
		s.CooldownTil = cancelled.Add(moveCancelCooldown)
	}
	if s.HomeLink, err = hasActiveHomeLink(ctx, q, userID); err != nil {
		return s, err
	}
	if s.HomeLeft, err = isHomeLeaver(ctx, q, userID); err != nil {
		return s, err
	}
	return s, nil
}

// movedAwayText は引っ越したあとの断りの文。
func movedAwayText(s moveOutState) string {
	return fmt.Sprintf("この鯖のアカウントは、%s へ引っ越しました。ほかの鯖へのログインは、引っ越し先の鯖で許可してください。", s.MovedTo)
}

// moveOutProblem は今この人が引っ越しの予約をできない理由（空ならできる）。
func moveOutProblem(s moveOutState) string {
	switch {
	case s.MovedTo != "":
		return movedAwayText(s)
	case s.HomeLink:
		return homeLinkMoveText
	case s.HomeLeft:
		return homeLeftMoveText
	case s.Waiting != nil:
		return fmt.Sprintf("もう %s への引っ越しを予約しています（%s に決まります）。別の鯖へ引っ越すなら、先に取り消してください。",
			s.Waiting.ToName, s.Waiting.EffectiveAt.In(jst).Format("2006-01-02 15:04"))
	case !s.CooldownTil.IsZero():
		return fmt.Sprintf("引っ越しを取り消してから 24 時間は、次の予約をできません（%s から）。", s.CooldownTil.In(jst).Format("2006-01-02 15:04"))
	}
	return ""
}

// userGrantPeers は本人が今許可している鯖（名前は edge の相手の一覧から。無ければ空）。
func userGrantPeers(ctx context.Context, userID uuid.UUID, lp loginPeers) []movePeerEntry {
	out := []movePeerEntry{}
	rows, err := dbAuth.Query(ctx, `SELECT peer_node_id FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL
		ORDER BY last_used_at DESC LIMIT 24`, userID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var node string
		if rows.Scan(&node) != nil {
			break
		}
		p, _ := lp.find(node)
		out = append(out, movePeerEntry{NodeID: node, Name: cleanDisplayText(p.Name, 64)})
	}
	return out
}

// scheduleMove は引っ越しを予約し、要求を「予約した」にする（鯖C の poll に mid と決まる時刻を返す）。
// 予約の行は、要求を書けたときだけ残す（取り消し・2 回目の決定と競り合ったら、トランザクションを戻す）。
func scheduleMove(ctx context.Context, userID uuid.UUID, t approveTarget, toKid string, toPub ed25519.PublicKey, peers []movePeerEntry, pwBefore *time.Time) (uuid.UUID, time.Time, error) {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 確かめ直しのあとにパスワードが変わっていたら予約しない。users の行を取るので、パスワードの変更（setPassword は
	// 同じ行を書き、同じトランザクションで予約を取り消す）と同時に起きても、予約が残らない（見直し S-2）
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", userID); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	pwNow, err := passwordChangedAt(ctx, tx, userID)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	if !sameTimePtr(pwBefore, pwNow) {
		return uuid.Nil, time.Time{}, errPasswordChanged
	}
	// ホームを増やす予約（scheduleAddHome も同じ users の行を取る）・組があれば予約しない（Docs/AuroraLoginMultiHome.md 7.5）
	if linked, err := hasActiveHomeLink(ctx, tx, userID); err != nil {
		return uuid.Nil, time.Time{}, err
	} else if linked {
		return uuid.Nil, time.Time{}, errHomeLinkBusy
	}
	// ホームの組から外した人は引っ越せない（Docs/AuroraLoginMultiHome.md 5.1。外したことをまだ知らない鯖B で付け替えさせない）
	if left, err := isHomeLeaver(ctx, tx, userID); err != nil {
		return uuid.Nil, time.Time{}, err
	} else if left {
		return uuid.Nil, time.Time{}, errHomeLeft
	}
	toSub, err := uuid.Parse(t.req.ToSub)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	mid := uuid.New()
	eff := time.Now().Add(moveDelay).Truncate(time.Second)
	snap, _ := json.Marshal(peers)
	_, err = tx.Exec(ctx, `INSERT INTO auth_aurora_moves (id, user_id, to_node_id, to_user_id, to_name, to_kid, to_pub, effective_at, peers_snapshot)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, mid, userID, t.req.Peer, toSub, cleanDisplayText(t.peer.Name, 64), toKid, []byte(toPub), eff, snap)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return uuid.Nil, time.Time{}, errMoveAlreadyWaiting
	}
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	req := t.req
	req.State, req.Mid, req.At, req.Peers = "scheduled", mid.String(), eff.Unix(), peers
	if err := saveAReq(ctx, req); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		redisClient.Del(ctx, aReqKey(req.Peer, req.RID))
		return uuid.Nil, time.Time{}, err
	}
	return mid, eff, nil
}

var errMoveAlreadyWaiting = errors.New("move: already waiting")

// passwordChangedAt はパスワードを最後に変えた時刻（無ければ nil）。
func passwordChangedAt(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (*time.Time, error) {
	var at *time.Time
	err := q.QueryRow(ctx, "SELECT changed_at FROM auth_password_state WHERE user_id = $1", userID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return at, err
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// approveMove は鯖A の承認画面で「引っ越す」を押したとき（approveHandler から。要求は引っ越しで、本人は許可できる人）。
func approveMove(c *gin.Context, userID uuid.UUID, t approveTarget, password, mfaCode, confirm string) {
	ctx := c.Request.Context()
	if strings.TrimSpace(confirm) != moveConfirmWord {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため「" + moveConfirmWord + "」と入れてください。"})
		return
	}
	st, err := loadMoveOut(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if msg := moveOutProblem(st); msg != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": msg})
		return
	}
	// 閉じる日までに決まらない予約は受けない（6.4 の 4）
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if msg := moveClosingProblem(cl, time.Now()); msg != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": msg})
		return
	}
	pwBefore, err := passwordChangedAt(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	// 引っ越しは、ログインからの時間に関わらず、必ず確かめ直す（4.5）
	if !reauthenticate(c, userID, password, mfaCode) {
		return
	}
	// 鯖C の鍵を読んで控える（鯖C の鍵が変わっていたら、この鯖の管理者が認めるまで予約しない。4.6 の 2）
	pub, kid, _, changed, err := fetchHomeKey(ctx, t.req.Peer)
	if changed {
		c.JSON(http.StatusForbidden, gin.H{"error": "引っ越し先の鯖のログインの鍵が変わったため、この鯖の管理者が確かめるまで引っ越せません。"})
		return
	}
	if err != nil {
		log.Printf("WARN: aurora move: cannot read the login key of %s: %v", t.req.Peer, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "引っ越し先の鯖に届きません。しばらくしてからお試しください。"})
		return
	}
	mid, eff, err := scheduleMove(ctx, userID, t, kid, pub, userGrantPeers(ctx, userID, t.self), pwBefore)
	switch {
	case errors.Is(err, errMoveAlreadyWaiting):
		c.JSON(http.StatusConflict, gin.H{"error": "もう引っ越しを予約しています。"})
		return
	case errors.Is(err, errHomeLinkBusy):
		c.JSON(http.StatusConflict, gin.H{"error": homeLinkMoveText})
		return
	case errors.Is(err, errHomeLeft):
		c.JSON(http.StatusForbidden, gin.H{"error": homeLeftMoveText})
		return
	case errors.Is(err, errPasswordChanged):
		c.JSON(http.StatusConflict, gin.H{"error": "パスワードが変わったため、引っ越しを予約しませんでした。"})
		return
	case errors.Is(err, errAReqDecided):
		saveAReqFailed(c, err)
		return
	case err != nil:
		log.Printf("ERROR: aurora move schedule: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	ctx = context.WithoutCancel(ctx) // 予約はもう COMMIT した。記録とコードの削除は接続が切れても残す（見直し L-2）
	redisClient.Del(ctx, aCodeKey(t.req.CodeHash))
	auroraAudit(ctx, "move_requested", t.req.Peer, &userID, "move "+mid.String()+" effective "+eff.UTC().Format(time.RFC3339))
	log.Printf("INFO: aurora move %s scheduled for user %s to %s (effective %s)", mid, userID, t.req.Peer, eff.UTC().Format(time.RFC3339))
	c.JSON(http.StatusOK, gin.H{"state": "scheduled", "name": t.peer.Name, "effective_at": eff.Unix()})
}

// cancelledMove は取り消した予約 1 つ（記録のため）。
type cancelledMove struct {
	id, user uuid.UUID
	to       string
}

type moveQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// cancelMovesIn は q（DB かトランザクション）で予約中の引っ越しを取り消す。記録は auditMoveCancels で（COMMIT のあとに）。
func cancelMovesIn(ctx context.Context, q moveQuerier, where string, by string, args ...any) ([]cancelledMove, error) {
	rows, err := q.Query(ctx, fmt.Sprintf(`UPDATE auth_aurora_moves SET state = 'cancelled', cancelled_at = now(), cancelled_by = $%d
		WHERE state = 'waiting' AND `+where+` RETURNING id, user_id, to_node_id`, len(args)+1), append(args, by)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var done []cancelledMove
	for rows.Next() {
		var r cancelledMove
		if err := rows.Scan(&r.id, &r.user, &r.to); err != nil {
			return nil, err
		}
		done = append(done, r)
	}
	return done, rows.Err()
}

// auditMoveCancels は取り消しを記録する（接続が切れても残す。見直し L-2）。
func auditMoveCancels(ctx context.Context, done []cancelledMove, by string) {
	ctx = context.WithoutCancel(ctx)
	for _, r := range done {
		u := r.user
		auroraAudit(ctx, "move_cancelled", r.to, &u, "move "+r.id.String()+" by "+by)
		log.Printf("INFO: aurora move %s of user %s cancelled by %s", r.id, r.user, by)
	}
}

// cancelMoves は予約中の引っ越しを取り消す（where は "user_id = $1" のような固定の条件。by は self・admin・password など）。
// 取り消した数を返す。リクエストが切れても最後まで動かす（見直し S-2）。
func cancelMoves(ctx context.Context, where string, by string, args ...any) int {
	ctx = context.WithoutCancel(ctx)
	done, err := cancelMovesIn(ctx, dbAuth, where, by, args...)
	if err != nil {
		log.Printf("WARN: cancel aurora moves (%s): %v", by, err)
		return 0
	}
	auditMoveCancels(ctx, done, by)
	return len(done)
}

// cancelReasonOf は許可を全部取り消す場面の理由を、引っ越しの取り消しの「だれが」にする（4.5）。
func cancelReasonOf(reason string) string {
	switch reason {
	case "password changed":
		return "password"
	case "temp password":
		return "temp_password"
	case "mfa enabled":
		return "mfa"
	case "revoke others":
		return "logout_others"
	}
	return "system"
}

// ---- 鯖A：3 日後（1 分ごとの見回り） ----

// finalizeDueMoves は決まる時刻を過ぎた予約に署名し、本人の許可を全部「moved」で終える。
func finalizeDueMoves(ctx context.Context) {
	if !aurora.homeCapable() {
		return
	}
	rows, err := dbAuth.Query(ctx, `SELECT id FROM auth_aurora_moves WHERE state = 'waiting' AND effective_at <= now() ORDER BY effective_at LIMIT 50`)
	if err != nil {
		log.Printf("WARN: aurora moves: %v", err)
		return
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if len(ids) == 0 {
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		// 自分のノード ID が分からないと署名できない。次の見回りでやり直す
		log.Printf("WARN: aurora moves: cannot read this node id: %v", err)
		return
	}
	for _, id := range ids {
		if err := finalizeMove(ctx, id, lp.Self, time.Now()); err != nil {
			log.Printf("WARN: aurora move %s: %v", id, err)
		}
	}
}

// finalizeMove は予約 1 つを決める（本人がもう許可できない人なら、決めずに取り消す）。
func finalizeMove(ctx context.Context, id uuid.UUID, self string, now time.Time) error {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var (
		userID, toSub  uuid.UUID
		toNode, toKid  string
		toPub          []byte
		eff, requested time.Time
		acked          *time.Time
		provider       *string
		isAdmin        *bool
		status         *string
	)
	err = tx.QueryRow(ctx, `SELECT m.user_id, m.to_node_id, m.to_user_id, m.to_kid, m.to_pub, m.effective_at, m.requested_at, m.acked_at,
		  u.provider, u.is_admin, u.status
		FROM auth_aurora_moves m LEFT JOIN users u ON u.id = m.user_id
		WHERE m.id = $1 AND m.state = 'waiting' FOR UPDATE OF m`, id).
		Scan(&userID, &toNode, &toSub, &toKid, &toPub, &eff, &requested, &acked, &provider, &isAdmin, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // 取り消された・ほかで決めた
	}
	if err != nil {
		return err
	}
	if eff.After(now) {
		return nil
	}
	why := ""
	switch {
	case provider == nil || *provider == "aurora" || isAdmin == nil || homeEligible(*isAdmin, *status) != "":
		// 待つあいだにアカウントが消えた・止まった・管理者になった：決めない
		why = "account not eligible"
	case acked == nil:
		// 鯖C が予約を受け取っていない（mid を知らない）：決めると、本人はどの鯖B にも戻れなくなる（見直し M-2）
		why = "the new home never confirmed the move"
	}
	if why != "" {
		if _, err := tx.Exec(ctx, `UPDATE auth_aurora_moves SET state = 'cancelled', cancelled_at = now(), cancelled_by = 'system' WHERE id = $1`, id); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		auroraAudit(context.WithoutCancel(ctx), "move_cancelled", toNode, &userID, "move "+id.String()+" by system ("+why+")")
		return nil
	}
	// この人がこの鯖へ引っ越してきていたなら、受け取った鎖の後ろに足す（4.9 の 3）
	var prev []string
	if err := tx.QueryRow(ctx, `SELECT chain FROM auth_aurora_moves_in WHERE user_id = $1 AND state = 'done'`, userID).Scan(&prev); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	cert, err := signMoveCert(aurora.signKey, moveCert{
		Iss: self, Kid: kidOf(aurora.pub()), Mid: id.String(), Sub: userID.String(),
		To: toNode, ToKid: toKid, ToPub: encodePub(toPub), ToSub: toSub.String(),
		Iat: now.Unix(), Eff: eff.Unix(),
	})
	if err != nil {
		return err
	}
	if len(prev) >= moveChainMax {
		prev = prev[len(prev)-(moveChainMax-1):]
	}
	if prev == nil {
		prev = []string{}
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_moves SET state = 'done', done_at = now(), cert = $2, prev_chain = $3 WHERE id = $1`, id, cert, prev); err != nil {
		return err
	}
	// 本人がほかの鯖に出していた許可を全部終える（8 章の 8。鯖B は次の確かめで「moved」を受けて切る）
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_grants SET revoked_at = now(), revoked_reason = 'moved' WHERE user_id = $1 AND revoked_at IS NULL`, userID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	auroraAudit(ctx, "move_done", toNode, &userID, "move "+id.String())
	log.Printf("INFO: aurora move %s of user %s is done (to %s)", id, userID, toNode)
	return nil
}

// ---- 鯖A：鯖どうしの口 ----

// peerMoveStatus: GET /aurora/v1/peer/login/moves/{mid}（鯖C が証明を受け取る。4.6）。
// その引っ越しの行き先の鯖からでなければ 404。決まったあとは何度でも同じ証明を返す（行は消さない）。
func peerMoveStatus(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	mid, err := uuid.Parse(r.PathValue("mid"))
	if err != nil || !uuidRe.MatchString(r.PathValue("mid")) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	var (
		state string
		eff   time.Time
		cert  *string
		prev  []string
	)
	err = dbAuth.QueryRow(ctx, `SELECT state, effective_at, cert, prev_chain FROM auth_aurora_moves WHERE id = $1 AND to_node_id = $2`, mid, peer).
		Scan(&state, &eff, &cert, &prev)
	if errors.Is(err, pgx.ErrNoRows) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	switch {
	case state == "done" && cert != nil:
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves SET fetched_at = now() WHERE id = $1 AND fetched_at IS NULL", mid)
		peerJSON(w, http.StatusOK, gin.H{"state": "done", "chain": trimMoveChain(append(prev, *cert))})
	case state == "cancelled":
		peerJSON(w, http.StatusOK, gin.H{"state": "cancelled"})
	default:
		// 鯖C が mid を知っている＝予約を受け取った（M-2。これが無いまま決まる時刻になったら決めない）
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves SET acked_at = now() WHERE id = $1 AND state = 'waiting' AND acked_at IS NULL", mid)
		peerJSON(w, http.StatusOK, gin.H{"state": "waiting", "at": eff.Unix()})
	}
}

// grantMoveInfo は許可の確かめ（peerGrantStatus）に足す引っ越しの知らせ：引っ越した（moved_to）・予約中（moving）。
func grantMoveInfo(ctx context.Context, userID uuid.UUID, revokedReason *string) (movedTo string, moving gin.H) {
	if revokedReason != nil && *revokedReason == "moved" {
		_ = dbAuth.QueryRow(ctx, `SELECT to_node_id FROM auth_aurora_moves WHERE user_id = $1 AND state = 'done' ORDER BY done_at DESC LIMIT 1`, userID).Scan(&movedTo)
		return movedTo, nil
	}
	var name string
	var at time.Time
	if err := dbAuth.QueryRow(ctx, `SELECT to_name, effective_at FROM auth_aurora_moves WHERE user_id = $1 AND state = 'waiting'`, userID).Scan(&name, &at); err == nil {
		if name == "" {
			name = "ほかの鯖"
		}
		return "", gin.H{"to_name": name, "at": at.Unix()}
	}
	return "", nil
}

// ---- 鯖A：本人・管理者の画面 ----

// moveOutView は画面に出す、この鯖からの引っ越し。
func moveOutView(s moveOutState) gin.H {
	switch {
	case s.Waiting != nil:
		return gin.H{"state": "waiting", "id": s.Waiting.ID.String(), "to_name": s.Waiting.ToName, "to_node_id_display": formatNodeID(s.Waiting.ToNode),
			"effective_at": s.Waiting.EffectiveAt.Unix(), "requested_at": s.Waiting.RequestedAt.Unix(), "acked": s.Waiting.Acked}
	case s.MovedTo != "":
		return gin.H{"state": "done", "to_name": s.MovedTo, "to_node_id_display": formatNodeID(s.MovedToNode), "done_at": s.MovedAt.Unix()}
	}
	return nil
}

// cancelMoveOutHandler: POST /api/auth/aurora/move/out/cancel（本人が予約中の引っ越しを取り消す。確かめ直しは要らない）
func cancelMoveOutHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	if cancelMoves(c.Request.Context(), "user_id = $1", "self", userID) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "取り消せる引っ越しの予約はありません。"})
		return
	}
	c.Status(http.StatusNoContent)
}

// adminMovesHandler: GET /api/auth/admin/aurora/moves → この鯖からの引っ越し（予約中・決まった・取り消した。新しい順 200 件）
func adminMovesHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	rows, err := dbAuth.Query(ctx, `SELECT m.id, m.user_id, COALESCE(u.username, ''), m.to_node_id, m.to_name, m.requested_at, m.effective_at,
		  m.state, m.cancelled_at, COALESCE(m.cancelled_by, ''), m.done_at, m.fetched_at, m.acked_at
		FROM auth_aurora_moves m LEFT JOIN users u ON u.id = m.user_id
		ORDER BY (m.state = 'waiting') DESC, m.requested_at DESC LIMIT 200`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			id, user                 uuid.UUID
			name, to, toName, state  string
			by                       string
			requested, eff           time.Time
			cancelled, done, fetched *time.Time
			acked                    *time.Time
		)
		if err := rows.Scan(&id, &user, &name, &to, &toName, &requested, &eff, &state, &cancelled, &by, &done, &fetched, &acked); err != nil {
			break
		}
		out = append(out, gin.H{"id": id.String(), "user_id": user.String(), "username": name, "to_node_id_display": formatNodeID(to),
			"to_name": toName, "requested_at": requested.Unix(), "effective_at": eff.Unix(), "state": state,
			"cancelled_at": unixOrNil(cancelled), "cancelled_by": by, "done_at": unixOrNil(done), "fetched_at": unixOrNil(fetched), "acked_at": unixOrNil(acked)})
	}
	c.JSON(http.StatusOK, gin.H{"moves": out, "delay_hours": int(moveDelay / time.Hour)})
}

// adminCancelMoveHandler: POST /api/auth/admin/aurora/moves/:id/cancel（本人から連絡を受けた管理者が取り消す）
func adminCancelMoveHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	if cancelMoves(c.Request.Context(), "id = $1", "admin", id) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "取り消せる予約はありません（もう決まったか、取り消してあります）。"})
		return
	}
	c.Status(http.StatusNoContent)
}

func unixOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

// ---- 鯖C：引っ越してくる ----

// moveInRow は auth_aurora_moves_in の 1 行。
type moveInRow struct {
	UserID      uuid.UUID
	Mid         *uuid.UUID
	RID         *uuid.UUID
	RequestExp  *time.Time
	FromNode    string
	FromName    string
	RequestedAt time.Time
	EffectiveAt *time.Time
	State       string
	Chain       []string
	Peers       []movePeerEntry
	LastTryAt   *time.Time
	DoneAt      *time.Time
}

func loadMoveIn(ctx context.Context, userID uuid.UUID) (*moveInRow, error) {
	var r moveInRow
	var peers []byte
	err := dbAuth.QueryRow(ctx, `SELECT user_id, mid, rid, request_exp, from_node_id, from_name, requested_at, effective_at, state, chain,
		  peers_snapshot, last_try_at, done_at FROM auth_aurora_moves_in WHERE user_id = $1`, userID).
		Scan(&r.UserID, &r.Mid, &r.RID, &r.RequestExp, &r.FromNode, &r.FromName, &r.RequestedAt, &r.EffectiveAt, &r.State, &r.Chain,
			&peers, &r.LastTryAt, &r.DoneAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(peers, &r.Peers)
	return &r, nil
}

// moveInBlocks は、その行があると新しく引っ越しを始められないか（1 人 1 回だけ。8 章の 15）。
// 終わった要求（拒否・期限切れ）・取り消された・受け取れなかった行は、始め直せる。
func (r *moveInRow) blocks(now time.Time) bool {
	switch r.State {
	case "waiting", "done":
		return true
	case "requested":
		return r.RequestExp != nil && now.Before(r.RequestExp.Add(time.Minute))
	}
	return false
}

// moveInEligible はこの人が鯖C として引っ越しを受けられるか（4.3：ふつうのアカウント・管理者でない・active）。空なら受けられる。
func moveInEligible(ctx context.Context, userID uuid.UUID) (string, error) {
	var provider, status string
	var isAdmin bool
	if err := dbAuth.QueryRow(ctx, "SELECT provider, COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).Scan(&provider, &isAdmin, &status); err != nil {
		return "", err
	}
	switch {
	case isAdmin:
		return "管理者のアカウントには、引っ越してこられません（管理者の権限を引っ越しに使わないため）。", nil
	case provider != "local" && provider != "google":
		return "ほかの鯖のアカウントには、引っ越してこられません。この鯖のふつうのアカウント（ユーザー名とパスワード）を作ってから始めてください。", nil
	case status != "active":
		return "このアカウントは使えません。", nil
	}
	// 閉じる予定の鯖へは引っ越してこられない（決まったあとすぐ閉じ、もう一度引っ越すこともできないため。M5 の見直し S-2）
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		return "", err
	}
	if cl != nil {
		return fmt.Sprintf("この鯖は %s に閉じる予定なので、引っ越してくることはできません。", closingDateText(cl.At)), nil
	}
	return "", nil
}

// moveSources は引っ越し元に選べる鯖（ログインに選べるホーム鯖のうち、引っ越しの形を知っている鯖）。
func moveSources(ctx context.Context) (loginPeers, []loginPeer, error) {
	lp, homes, err := availableHomes(ctx)
	if err != nil {
		return lp, nil, err
	}
	out := []loginPeer{}
	for _, p := range homes {
		if p.RemoteLoginMove {
			out = append(out, p)
		}
	}
	return lp, out, nil
}

// movePeersView は予約のときに引っ越し元が渡した「本人が許可していた鯖」に、この鯖（鯖C）がその鯖とログイン共有をしているかを並べる（4.9 の 2）。
func movePeersView(ps []movePeerEntry, lp loginPeers) []gin.H {
	out := []gin.H{}
	for _, p := range ps {
		peer, found := lp.find(p.NodeID)
		connected := found && peer.RemoteLogin
		name := p.Name
		if found && peer.Name != "" {
			name = peer.Name
		}
		out = append(out, gin.H{"node_id_display": formatNodeID(p.NodeID), "name": name, "connected": connected, "self": p.NodeID == lp.Self})
	}
	return out
}

// moveStatusHandler: GET /api/auth/aurora/move → この人の引っ越し（この鯖へ・この鯖から）と、始められるか
func moveStatusHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	resp := gin.H{"enabled": aurora.homeCapable(), "delay_hours": int(moveDelay / time.Hour), "sources": []any{}}
	if !aurora.homeCapable() {
		c.JSON(http.StatusOK, resp)
		return
	}
	out, err := loadMoveOut(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if v := moveOutView(out); v != nil {
		resp["out"] = v
	}
	// この鯖が閉じる予定なら、許可を出している鯖の数と引っ越しの状態（6.4 の 2）
	if cl, err := loadSiteClosing(ctx, dbAuth); err == nil && cl != nil {
		resp["closing"] = closingMoveSummary(ctx, userID, cl, out)
	}
	in, err := loadMoveIn(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	// 予約中なら、本人が開いたときにも聞きに行く（10 秒に 1 回まで）：決まる時刻を過ぎていれば受け取り、
	// 引っ越し元で取り消されていれば cancelled にする（取り消しを 3 日待たずに知り、始め直せるように）
	if in != nil && in.State == "waiting" && (in.LastTryAt == nil || time.Since(*in.LastTryAt) > 10*time.Second) {
		fetchMoveIn(ctx, in)
		if in, err = loadMoveIn(ctx, userID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
			return
		}
	}
	lp, sources, srcErr := moveSources(ctx)
	if in != nil {
		resp["in"] = moveInView(in, lp)
	}
	problem, err := moveInEligible(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if problem == "" && in != nil && in.blocks(time.Now()) {
		problem = "このアカウントには、もう引っ越しを受けています（1 つのアカウントが受けられるのは 1 回だけです）。"
	}
	if problem == "" && out.Waiting != nil {
		problem = "この鯖からの引っ越しを予約しているあいだは、引っ越してこられません。"
	}
	if problem == "" && out.HomeLink {
		problem = homeLinkMoveText
	}
	resp["can_start"] = problem == ""
	if problem != "" {
		resp["start_problem"] = problem
	}
	if srcErr != nil {
		resp["unavailable"] = true
	} else {
		list := make([]gin.H, 0, len(sources))
		for _, p := range sources {
			list = append(list, gin.H{"node_id": p.NodeID, "node_id_display": p.NodeIDDisplay, "name": p.Name, "online": p.Online})
		}
		resp["sources"] = list
	}
	c.JSON(http.StatusOK, resp)
}

func moveInView(in *moveInRow, lp loginPeers) gin.H {
	v := gin.H{"state": in.State, "from_name": in.FromName, "from_node_id_display": formatNodeID(in.FromNode),
		"requested_at": in.RequestedAt.Unix(), "peers": movePeersView(in.Peers, lp)}
	if in.EffectiveAt != nil {
		v["effective_at"] = in.EffectiveAt.Unix()
	}
	if in.DoneAt != nil {
		v["done_at"] = in.DoneAt.Unix()
	}
	if in.RequestExp != nil {
		v["request_expires_at"] = in.RequestExp.Unix()
		if in.State == "requested" && time.Now().After(*in.RequestExp) {
			v["state"] = "expired"
		}
	}
	return v
}

// moveStartHandler: POST /api/auth/aurora/move/start {from} → 鯖A に引っ越しの要求を出し、コードを返す
func moveStartHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	if !aurora.homeCapable() {
		c.JSON(http.StatusNotFound, gin.H{"error": "この鯖では、引っ越しは使えません。"})
		return
	}
	var req struct {
		From string `json:"from"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !nodeIDRe.MatchString(req.From) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "引っ越し元の鯖を選んでください。"})
		return
	}
	busy := func() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
	}
	if problem, err := moveInEligible(ctx, userID); err != nil {
		busy()
		return
	} else if problem != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": problem})
		return
	}
	now := time.Now()
	in, err := loadMoveIn(ctx, userID)
	if err == nil && in != nil && in.State == "waiting" && in.blocks(now) {
		// 予約中：引っ越し元で取り消されていないか聞いてから決める
		fetchMoveIn(ctx, in)
		in, err = loadMoveIn(ctx, userID)
	}
	if err != nil {
		busy()
		return
	} else if in != nil && in.blocks(now) {
		c.JSON(http.StatusConflict, gin.H{"error": "このアカウントには、もう引っ越しを受けているか、要求を出しています。"})
		return
	}
	if out, err := loadMoveOut(ctx, dbAuth, userID); err != nil {
		busy()
		return
	} else if out.Waiting != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖からの引っ越しを予約しているあいだは、引っ越してこられません。"})
		return
	} else if out.HomeLink {
		c.JSON(http.StatusForbidden, gin.H{"error": homeLinkMoveText})
		return
	}
	if msg, err := startAllowed(ctx, fmt.Sprintf("%x", hashSecret(clientIP(c))), req.From, now); err != nil {
		busy()
		return
	} else if msg != "" {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": msg})
		return
	}
	_, sources, err := moveSources(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link に届きません。"})
		return
	}
	var from loginPeer
	found := false
	for _, p := range sources {
		if p.NodeID == req.From {
			from, found = p, true
		}
	}
	if !found {
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖からは、いま引っ越せません（ログイン共有をしていないか、引っ越しに対応していない版です）。"})
		return
	}
	// 鯖A の鍵を控える（受け取った証明を確かめるため）
	_, _, webOrigin, changed, err := fetchHomeKey(ctx, req.From)
	if changed {
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖のログインの鍵が変わったため、この鯖の管理者が確かめるまで使えません。"})
		return
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
		return
	}
	rid := uuid.New()
	exp := now.Add(aurora.codeTTL).Truncate(time.Second)
	// 鯖A に要求を出す前に、行を requested で取る（同じ人が同時に 2 回始めても 1 つだけ通す。見直し M-2）。
	// 前の終わった行（拒否・期限切れ・取り消された・受け取れなかった）は、新しい要求で置き換える
	tag, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_moves_in (user_id, rid, request_exp, from_node_id, from_name, state)
		VALUES ($1, $2, $3, $4, $5, 'requested')
		ON CONFLICT (user_id) DO UPDATE SET mid = NULL, rid = EXCLUDED.rid, request_exp = EXCLUDED.request_exp, from_node_id = EXCLUDED.from_node_id,
		  from_name = EXCLUDED.from_name, from_user_id = NULL, requested_at = now(), effective_at = NULL, state = 'requested', chain = '{}',
		  peers_snapshot = '[]'::jsonb, last_try_at = NULL, done_at = NULL
		WHERE auth_aurora_moves_in.state NOT IN ('waiting', 'done')
		  AND NOT (auth_aurora_moves_in.state = 'requested' AND auth_aurora_moves_in.request_exp + interval '1 minute' > now())`,
		userID, rid, exp, req.From, cleanDisplayText(from.Name, 64))
	if err != nil {
		log.Printf("ERROR: aurora move start: %v", err)
		busy()
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "このアカウントには、もう引っ越しを受けているか、要求を出しています。"})
		return
	}
	release := func() {
		_, _ = dbAuth.Exec(context.WithoutCancel(ctx), "UPDATE auth_aurora_moves_in SET state = 'expired' WHERE user_id = $1 AND rid = $2 AND state = 'requested'", userID, rid)
	}
	var code string
	for attempt := 0; ; attempt++ {
		if code, err = newLoginCode(); err != nil {
			release()
			busy()
			return
		}
		st, data, err := auroraCore(ctx, http.MethodPost, req.From+"/requests", map[string]any{
			"v": 1, "rid": rid.String(), "code_hash": loginCodeHash(code), "exp": exp.Unix(), "purpose": "move", "to_sub": userID.String(),
		})
		if err != nil {
			// 届いたかどうか分からない：行は requested のまま残し、見回りで鯖A に聞く（期限が来れば切れる）
			c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
			return
		}
		if st == http.StatusCreated {
			break
		}
		if st == http.StatusConflict && attempt < 2 {
			continue
		}
		release()
		auroraAudit(ctx, "request_failed", req.From, &userID, fmt.Sprintf("move: status %d %s", st, coreErrorCode(data)))
		switch st {
		case http.StatusTooManyRequests:
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "その鯖が混み合っています。しばらくしてからお試しください。"})
		case http.StatusForbidden:
			c.JSON(http.StatusForbidden, gin.H{"error": "その鯖からは、いま引っ越せません。"})
		default:
			c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
		}
		return
	}
	auroraAudit(ctx, "move_started", req.From, &userID, "")
	resp := gin.H{"code": formatLoginCode(code), "expires_in": int(aurora.codeTTL.Seconds()), "from_name": from.Name,
		"from_node_id_display": from.NodeIDDisplay}
	if webOrigin != "" {
		resp["from_url"] = webOrigin
	}
	c.JSON(http.StatusOK, resp)
}

// movePollHandler: POST /api/auth/aurora/move/poll → 鯖A の許可を待つ（2 秒ごと）。予約されたら記録する
func movePollHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	in, err := loadMoveIn(ctx, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if in == nil {
		c.JSON(http.StatusGone, gin.H{"error": "引っ越しの要求がありません。"})
		return
	}
	if in.State != "requested" {
		c.JSON(http.StatusOK, gin.H{"state": in.State})
		return
	}
	if ok, err := redisClient.SetNX(ctx, "aurora_move_c_poll:"+userID.String(), 1, aurora.peerPollEvery).Result(); err != nil || !ok {
		c.JSON(http.StatusOK, gin.H{"state": "pending"})
		return
	}
	st := pollMoveRequest(ctx, in)
	if st == "expired" {
		c.JSON(http.StatusGone, gin.H{"error": "引っ越しの要求の期限が切れました。もう一度はじめからお試しください。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"state": st})
}

// pollMoveRequest は待ちの要求の結果を鯖A に聞き、行を書き直す。返すのは pending・denied・waiting（予約された）・expired。
func pollMoveRequest(ctx context.Context, in *moveInRow) string {
	if in.RID == nil || in.RequestExp == nil {
		return "expired"
	}
	expired := func() string {
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET state = 'expired' WHERE user_id = $1 AND state = 'requested' AND rid = $2", in.UserID, *in.RID)
		return "expired"
	}
	// 期限を過ぎても、鯖A に聞いてから expired にする（期限の直前に許可された予約を取りこぼさない。見直し M-2）。
	// 鯖A は要求を期限＋1 分まで残すので、ふつうはそのあと 404 が来る。鯖A に 1 時間届かなければあきらめる
	// （そのとき予約ができていても、鯖C が受け取らないかぎり鯖A は決めない）
	late := time.Now().After(in.RequestExp.Add(time.Hour))
	st, data, err := auroraCore(ctx, http.MethodGet, in.FromNode+"/requests/"+in.RID.String(), nil)
	if err != nil || st == http.StatusServiceUnavailable || st == http.StatusBadGateway {
		if late {
			return expired()
		}
		return "pending"
	}
	if st == http.StatusNotFound || st == http.StatusGone {
		// 期限＋1 分より前の 404 は待つ：始めたばかりで、鯖A にまだ要求が届いていないことがある（見回りと始めるときの往復が重なる。
		// 2 回目の見直し S-1）。鯖A が期限より前に要求を消すのは、鯖C 自身の「やめる」だけ（そのときは鯖C が行を消す）
		if time.Now().Before(in.RequestExp.Add(time.Minute)) {
			return "pending"
		}
		return expired()
	}
	if st == http.StatusForbidden {
		return expired()
	}
	if st != http.StatusOK {
		return "pending"
	}
	var resp struct {
		State string          `json:"state"`
		Mid   string          `json:"mid"`
		At    int64           `json:"at"`
		Peers []movePeerEntry `json:"peers"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return "pending"
	}
	switch resp.State {
	case "denied":
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET state = 'denied' WHERE user_id = $1 AND state = 'requested' AND rid = $2", in.UserID, *in.RID)
		auroraAudit(ctx, "request_denied", in.FromNode, &in.UserID, "move")
		return "denied"
	case "scheduled":
	default:
		return "pending"
	}
	mid, err := uuid.Parse(resp.Mid)
	if err != nil || resp.At <= 0 {
		return "pending"
	}
	peers := []movePeerEntry{}
	for _, p := range resp.Peers {
		if nodeIDRe.MatchString(p.NodeID) && len(peers) < 24 {
			peers = append(peers, movePeerEntry{NodeID: p.NodeID, Name: cleanDisplayText(p.Name, 64)})
		}
	}
	snap, _ := json.Marshal(peers)
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_moves_in SET state = 'waiting', mid = $3, effective_at = $4, peers_snapshot = $5
		WHERE user_id = $1 AND state = 'requested' AND rid = $2`, in.UserID, *in.RID, mid, time.Unix(resp.At, 0), snap)
	if err != nil {
		log.Printf("ERROR: aurora move scheduled: %v", err)
		return "pending"
	}
	if tag.RowsAffected() == 1 {
		auroraAudit(ctx, "move_scheduled", in.FromNode, &in.UserID, "move "+mid.String())
		// すぐに一度 moves/{mid} を聞いて、受け取ったことを鯖A に知らせる（M-2。届かなければ 1 時間ごとの見回りで）
		eff := time.Unix(resp.At, 0)
		w := *in
		w.Mid, w.EffectiveAt, w.State = &mid, &eff, "waiting"
		fetchMoveIn(ctx, &w)
	}
	return "waiting"
}

// cancelMoveInHandler: POST /api/auth/aurora/move/in/cancel（鯖A の許可を待っている要求を取り下げる。予約のあとは鯖A で取り消す）
func cancelMoveInHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	in, err := loadMoveIn(ctx, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if in == nil || in.State != "requested" {
		if in != nil && in.State == "waiting" {
			c.JSON(http.StatusConflict, gin.H{"error": "予約したあとの引っ越しは、引っ越し元の鯖で取り消してください。"})
			return
		}
		c.Status(http.StatusNoContent)
		return
	}
	// 先に鯖A に聞く：もう許可されていたら予約として受け取る（取り下げると、鯖C が予約を知らないままになる。見直し M-2）
	if pollMoveRequest(ctx, in) == "waiting" {
		c.JSON(http.StatusConflict, gin.H{"error": "引っ越し元で、もう許可されていました（予約しました）。取り消すなら、引っ越し元の鯖で取り消してください。"})
		return
	}
	if in.RID != nil {
		st, _, err := auroraCore(ctx, http.MethodDelete, in.FromNode+"/requests/"+in.RID.String(), nil)
		if err != nil || (st >= 300 && st != http.StatusNotFound && st != http.StatusGone) {
			// 鯖A の要求が残っているかもしれないので、行は残して見回りを続ける（期限が来れば切れる）
			log.Printf("INFO: aurora move cancel: home unreachable (status %d)", st)
			c.JSON(http.StatusBadGateway, gin.H{"error": "引っ越し元の鯖に届かないため、まだ取り下げられません。要求は期限が来れば切れます。"})
			return
		}
	}
	_, _ = dbAuth.Exec(ctx, "DELETE FROM auth_aurora_moves_in WHERE user_id = $1 AND state = 'requested' AND rid IS NOT DISTINCT FROM $2", userID, in.RID)
	c.Status(http.StatusNoContent)
}

// fetchMoveIn は決まる時刻を過ぎた引っ越しの証明を鯖A に聞き、決まっていれば確かめて保管する（4.7）。
func fetchMoveIn(ctx context.Context, in *moveInRow) {
	if in.Mid == nil {
		return
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET last_try_at = now() WHERE user_id = $1", in.UserID)
	giveUp := func() {
		if in.EffectiveAt != nil && time.Since(*in.EffectiveAt) > moveFetchGiveUp {
			tag, _ := dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET state = 'failed' WHERE user_id = $1 AND state = 'waiting'", in.UserID)
			if tag.RowsAffected() == 1 {
				auroraAudit(ctx, "move_failed", in.FromNode, &in.UserID, "move "+in.Mid.String()+": not received in 30 days")
			}
		}
	}
	st, data, err := auroraCore(ctx, http.MethodGet, in.FromNode+"/moves/"+in.Mid.String(), nil)
	if err != nil || st != http.StatusOK {
		giveUp()
		return
	}
	var resp struct {
		State string   `json:"state"`
		At    int64    `json:"at"`
		Chain []string `json:"chain"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return
	}
	switch resp.State {
	case "cancelled":
		tag, _ := dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET state = 'cancelled' WHERE user_id = $1 AND state = 'waiting'", in.UserID)
		if tag.RowsAffected() == 1 {
			auroraAudit(ctx, "move_cancelled", in.FromNode, &in.UserID, "move "+in.Mid.String()+" cancelled at the old home")
		}
		return
	case "waiting":
		if resp.At > 0 {
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_moves_in SET effective_at = $2 WHERE user_id = $1 AND state = 'waiting'", in.UserID, time.Unix(resp.At, 0))
		}
		return
	case "done":
	default:
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return
	}
	keys, err := loadPinnedKeys(ctx)
	if err != nil {
		return
	}
	res, err := verifyMoveChain(resp.Chain, lp.Self, in.UserID.String(), kidOf(aurora.pub()), keys, time.Now())
	if err == nil {
		last := res.Links[len(res.Links)-1]
		if last.Mid != in.Mid.String() || last.FromNode != in.FromNode {
			err = errors.New("move chain: the last certificate is not this move")
		} else if !res.hasSource(last.FromNode, last.FromSub) {
			err = errors.New("move chain: the last certificate is not signed with the pinned key of the old home")
		}
	}
	if err != nil {
		log.Printf("WARN: aurora move %s: rejected the certificate from %s: %v", in.Mid, in.FromNode, err)
		auroraAudit(ctx, "move_rejected", in.FromNode, &in.UserID, "received: "+err.Error())
		giveUp()
		return
	}
	last := res.Links[len(res.Links)-1]
	fromSub, _ := uuid.Parse(last.FromSub)
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_moves_in SET state = 'done', chain = $2, from_user_id = $3, done_at = now()
		WHERE user_id = $1 AND state = 'waiting'`, in.UserID, trimMoveChain(resp.Chain), fromSub)
	if err != nil {
		log.Printf("ERROR: aurora move %s: store certificate: %v", in.Mid, err)
		return
	}
	if tag.RowsAffected() == 1 {
		auroraAudit(ctx, "move_received", in.FromNode, &in.UserID, "move "+in.Mid.String())
		log.Printf("INFO: aurora move %s received from %s for user %s", in.Mid, in.FromNode, in.UserID)
	}
}

// loadPinnedKeys は控えた相手のログインの鍵（変わった鍵は使わない）。
func loadPinnedKeys(ctx context.Context) (map[string]pinnedKey, error) {
	rows, err := dbAuth.Query(ctx, "SELECT node_id, kid, pub FROM auth_aurora_peer_keys")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]pinnedKey{}
	for rows.Next() {
		var node, kid string
		var pub []byte
		if err := rows.Scan(&node, &kid, &pub); err != nil {
			return nil, err
		}
		out[node] = pinnedKey{Kid: kid, Pub: pub}
	}
	return out, rows.Err()
}

// userMoveChain は鯖C として、この人が受け取った証明の鎖（ログインの許可の応答に添える。4.7）。
func userMoveChain(ctx context.Context, userID uuid.UUID) []string {
	var chain []string
	if err := dbAuth.QueryRow(ctx, "SELECT chain FROM auth_aurora_moves_in WHERE user_id = $1 AND state = 'done'", userID).Scan(&chain); err != nil {
		return nil
	}
	return trimMoveChain(chain)
}

// ---- 見回り（鯖A の決定と、鯖C の受け取り） ----

// runAuroraMoves は 1 分ごとに、決まる時刻を過ぎた予約を決め（鯖A）、待っている要求と決まった引っ越しの証明を聞きに行く（鯖C）。
func runAuroraMoves(ctx context.Context) {
	if !aurora.homeCapable() {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		c, cancel := context.WithTimeout(ctx, 50*time.Second)
		finalizeDueMoves(c)
		pollMoveIns(c)
		runHomeLinks(c) // ホームを増やす（Docs/AuroraLoginMultiHome.md 3.6）
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollMoveIns は鯖C として、許可を待っている要求（ブラウザーを閉じても予約を取りこぼさないように）と、
// 予約中の引っ越し（1 時間ごと。決まっていれば受け取り、引っ越し元で取り消されていれば cancelled にする）を聞きに行く。
func pollMoveIns(ctx context.Context) {
	rows, err := dbAuth.Query(ctx, `SELECT user_id FROM auth_aurora_moves_in
		WHERE state = 'requested'
		   OR (state = 'waiting' AND (last_try_at IS NULL OR last_try_at < now() - $1::interval))
		LIMIT 100`, fmt.Sprintf("%d seconds", int(moveFetchEvery.Seconds())))
	if err != nil {
		log.Printf("WARN: aurora moves in: %v", err)
		return
	}
	var users []uuid.UUID
	for rows.Next() {
		var u uuid.UUID
		if rows.Scan(&u) == nil {
			users = append(users, u)
		}
	}
	rows.Close()
	for _, u := range users {
		in, err := loadMoveIn(ctx, u)
		if err != nil || in == nil {
			continue
		}
		switch in.State {
		case "requested":
			pollMoveRequest(ctx, in)
		case "waiting":
			fetchMoveIn(ctx, in)
		}
	}
}

// ---- 鯖A・鯖C：本人に出す知らせ（/api/auth/me） ----

// moveNotices は /api/auth/me に足す、この人あての引っ越しの知らせ。
//   - moving_out：この鯖からの引っ越しを予約中（鯖A の全画面の帯。4.5）
//   - home_moving：ほかの鯖のアカウントで、ホーム鯖が引っ越しの予約を知らせてきた（鯖B の帯）
//   - relinked：引っ越しで付け替えたことを 1 回だけ知らせる（鯖B。4.8）
func moveNotices(ctx context.Context, userID uuid.UUID, provider string) gin.H {
	out := gin.H{}
	if provider == "aurora" {
		var name *string
		var at *time.Time
		if err := dbAuth.QueryRow(ctx, "SELECT moving_to_name, moving_at FROM auth_aurora_account_moves WHERE user_id = $1", userID).Scan(&name, &at); err == nil &&
			name != nil && at != nil && at.After(time.Now().Add(-time.Hour)) {
			out["home_moving"] = gin.H{"to_name": *name, "at": at.Unix()}
		}
		// ホーム鯖が閉じる予定（6.4 の 3。引っ越しを予約しているなら、そちらの帯だけ）
		if _, moving := out["home_moving"]; !moving {
			if n := homeClosingNotice(ctx, userID); n != nil {
				out["home_closing"] = n
			}
		}
		var id int64
		var from, to string
		if err := dbAuth.QueryRow(ctx, `SELECT id, from_name, to_name FROM auth_aurora_relinks WHERE user_id = $1 AND NOT notice_shown AND undone_at IS NULL
			ORDER BY at DESC LIMIT 1`, userID).Scan(&id, &from, &to); err == nil {
			out["relinked"] = gin.H{"id": id, "from_name": from, "to_name": to}
		}
		// ホームを増やす（Docs/AuroraLoginMultiHome.md 3.7 の鯖B の帯）
		accountHomeNotices(ctx, userID, out)
		return out
	}
	if !aurora.homeCapable() {
		return out
	}
	if st, err := loadMoveOut(ctx, dbAuth, userID); err == nil && st.Waiting != nil {
		out["moving_out"] = gin.H{"to_name": st.Waiting.ToName, "effective_at": st.Waiting.EffectiveAt.Unix(), "acked": st.Waiting.Acked}
	}
	homeLinkNotices(ctx, userID, out)
	return out
}

// relinkedSeenHandler: POST /api/auth/aurora/relinked/seen（付け替えの知らせを閉じた）
func relinkedSeenHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	_, _ = dbAuth.Exec(c.Request.Context(), "UPDATE auth_aurora_relinks SET notice_shown = TRUE WHERE user_id = $1", userID)
	c.Status(http.StatusNoContent)
}
