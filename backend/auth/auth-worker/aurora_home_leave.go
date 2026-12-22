package main

// ホームを外す（Docs/AuroraLoginMultiHome.md 5.1・6.2）：鯖A・鯖C（組のどちらも同じ）の側。H5。
//
//   - 本人が [この鯖をホームから外す]：押す前に相手に今の状態を聞き（10 秒に 1 回まで）、相手がもう外していれば外させない（最後の 1 つ）。
//     外す証明に署名して行を left にし、本人の許可を全部、理由 left で終える（鯖B の許可の確かめに {"active": false, "reason": "left", "hid"}）。
//   - 相手が外した：homes/{hid} の left と外す証明を、控えた相手の鍵で確かめて peer_left にする（前の組の証明は添え続ける）。
//   - 相手に届かないまま 30 日：本人が組を終える（ended。6.2）。相手が終えたと答えたら、こちらも ended。
//   - 外した人（いちばん新しい組の行が left）は、ほかの鯖へのログインの許可に自分の外す証明を必ず添え、引っ越しを予約できない。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	// homeLeaveWord は [この鯖をホームから外す] で打たせる言葉（3.7）。
	homeLeaveWord = "外す"
	// homeEndWord は相手に届かないときの [組を終える] で打たせる言葉（6.2）。
	homeEndWord = "終える"
	// homeEndAfter は、相手に届かないまま組を終えられるようになるまで（6.2）。
	homeEndAfter = 30 * 24 * time.Hour
	// homeAskGap は、本人の操作で相手に聞く間隔（10 秒に 1 回まで。5.1）。
	homeAskGap = 10 * time.Second
)

// homeLeftMoveText は、外した人の引っ越しの断り（5.1）。
const homeLeftMoveText = "このアカウントはホームの組から外したので、ほかの鯖のアカウントを引っ越せません。"

// errHomeLeft は、外した人の引っ越しを予約しようとした（scheduleMove のトランザクションの中で確かめ直す）。
var errHomeLeft = errors.New("aurora: the account left a home pair")

// homeLeaverStates は「いちばん新しい組」に数える状態：予約まで進んだ組だけ（H5 の実装）。
// 要求だけ（requested）・取り消した・決まらなかった組は数えない（要求を出して放っておく・取り消すだけで「外した人」でなくなり、
// 引っ越せるようにならないように。要求中・予約中・組のあいだは、どのみち引っ越せない。7.5）。
const homeLeaverStates = `('waiting', 'done', 'left', 'peer_left', 'ended')`

// isHomeLeaver は「外した人」か：いちばん新しい組の行が left（組み直していれば違う。4 回目 N4-S1）。
func isHomeLeaver(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (bool, error) {
	var state string
	err := q.QueryRow(ctx, `SELECT state FROM auth_aurora_home_links WHERE user_id = $1 AND state IN `+homeLeaverStates+`
		ORDER BY requested_at DESC, id DESC LIMIT 1`, userID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return state == "left", err
}

// leaverHomeCerts は外した人がログインの許可に添える証明：外した組の足す 2 つと、自分の外す証明（5.1）。外した人でなければ nil。
func leaverHomeCerts(ctx context.Context, userID uuid.UUID) []string {
	var state, my, peer, left string
	err := dbAuth.QueryRow(ctx, `SELECT state, my_cert, peer_cert, left_cert FROM auth_aurora_home_links WHERE user_id = $1 AND state IN `+homeLeaverStates+`
		ORDER BY requested_at DESC, id DESC LIMIT 1`, userID).Scan(&state, &my, &peer, &left)
	if err != nil || state != "left" || left == "" {
		return nil
	}
	out := []string{}
	if my != "" && peer != "" {
		out = append(out, my, peer)
	}
	return append(out, left)
}

// grantLeftHid は、外したので終えた許可（revoked_reason = left）に答える組の hid（いちばん新しく外した組）。
func grantLeftHid(ctx context.Context, userID uuid.UUID) string {
	var hid *uuid.UUID
	if err := dbAuth.QueryRow(ctx, `SELECT hid FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'left' AND hid IS NOT NULL
		ORDER BY left_at DESC NULLS LAST, id DESC LIMIT 1`, userID).Scan(&hid); err != nil || hid == nil {
		return ""
	}
	return hid.String()
}

// homeLeaveInfo は [この鯖をホームから外す] の確かめの文に出すもの（3.7・5.1）。
type homeLeaveInfo struct {
	PeerReached bool     // 相手に今の状態を聞けた
	PeerLeft    bool     // 相手がもう外している・終えている（外させない）
	PeerBusy    bool     // 相手の edge の回数制限に当たった（届かないとは扱わない）
	AskServers  []string // 「鯖C を外す」を頼む鯖（この鯖で許可している鯖）
	NotEntered  []string // 相手からまだ入っていない鯖（外すと、相手から一度入るまで入れない）
}

// askPeerForUser は本人の操作で相手に聞く（10 秒に 1 回まで。間が短ければ最後の答えを使う）。届いたか・回数制限に当たったかを返す。
func askPeerForUser(ctx context.Context, l *homeLink, now time.Time) (reached, busy bool) {
	if l.LastTryAt != nil && now.Sub(*l.LastTryAt) < homeAskGap {
		return l.LastOkAt != nil && !l.LastOkAt.Before(*l.LastTryAt), false
	}
	a := processHomeLink(ctx, l, now)
	cur, err := loadHomeLink(ctx, dbAuth, l.ID)
	if err != nil || cur == nil {
		return false, a.limited
	}
	*l = *cur
	return a.reached, a.limited
}

// leaveInfo は外す前の確かめ（相手に聞き、頼む鯖・まだ入っていない鯖を数える）。l は done の組の行。
func leaveInfo(ctx context.Context, l *homeLink, now time.Time) homeLeaveInfo {
	var info homeLeaveInfo
	info.PeerReached, info.PeerBusy = askPeerForUser(ctx, l, now)
	info.PeerLeft = l.State != "done" || l.PeerState == "left" || l.PeerState == "ended"
	lp, _ := auroraLoginPeers(ctx)
	for _, p := range userGrantPeers(ctx, l.UserID, lp) {
		name := nameOr(p.Name, p.NodeID)
		info.AskServers = append(info.AskServers, name)
		if !slices.ContainsFunc(l.Peers, func(e movePeerEntry) bool { return e.NodeID == p.NodeID }) {
			info.NotEntered = append(info.NotEntered, name)
		}
	}
	return info
}

// homeLeaveCheckHandler: GET /api/auth/aurora/home-link/leave → 外す前の確かめ（相手に聞く。10 秒に 1 回まで）
func homeLeaveCheckHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if l == nil || l.State != "done" {
		c.JSON(http.StatusConflict, gin.H{"error": "外せる組はありません。"})
		return
	}
	if !l.paired() {
		c.JSON(http.StatusConflict, gin.H{"error": homeNotPairedText(nameOr(l.PeerName, l.PeerNode))})
		return
	}
	info := leaveInfo(ctx, l, time.Now())
	if info.PeerBusy {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": homePeerBusyText(nameOr(l.PeerName, l.PeerNode))})
		return
	}
	c.JSON(http.StatusOK, gin.H{"peer_name": nameOr(l.PeerName, l.PeerNode), "peer_reached": info.PeerReached, "peer_left": info.PeerLeft,
		"ask_servers": nonNilStrings(info.AskServers), "not_entered": nonNilStrings(info.NotEntered)})
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// homeNotPairedText は、組が決まりきる前（相手の証明をまだ受け取っていない）の断り（PR #48 見直し M-1）。
func homeNotPairedText(peer string) string {
	return fmt.Sprintf("「%s」の証明を受け取るまで外せません。受け取ると、ここに［この鯖をホームから外す］が出ます。", peer)
}

// homePeerBusyText は相手の edge の回数制限に当たったときの断り。
func homePeerBusyText(peer string) string {
	return fmt.Sprintf("「%s」が混み合っています。少し待ってから、もう一度お試しください。", peer)
}

// homePeerLeftText は相手がもう外していたときの断り（最後の 1 つは外せない。5.1）。
func homePeerLeftText(peer string) string {
	return fmt.Sprintf("「%s」がもう組から外れているので、外せません（最後の 1 つのホームです）。この鯖のアカウントは、ふつうのアカウントに戻っています。", peer)
}

// homeLeaveHandler: POST /api/auth/aurora/home-link/leave {password, mfa_code, confirm, accept_unreachable}
// → 外す証明に署名して行を left にし、本人の許可を全部、理由 left で終える（5.1）。
func homeLeaveHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	var req struct {
		Password          string `json:"password"`
		MFACode           string `json:"mfa_code"`
		Confirm           string `json:"confirm"`
		AcceptUnreachable bool   `json:"accept_unreachable"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	if req.Confirm != homeLeaveWord {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため「" + homeLeaveWord + "」と打ち込んでください。"})
		return
	}
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if l == nil || l.State != "done" {
		c.JSON(http.StatusConflict, gin.H{"error": "外せる組はありません。"})
		return
	}
	if !l.paired() {
		c.JSON(http.StatusConflict, gin.H{"error": homeNotPairedText(nameOr(l.PeerName, l.PeerNode))})
		return
	}
	if msg, err := homeAccountProblem(ctx, dbAuth, userID); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	} else if msg != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": msg})
		return
	}
	if !reauthenticate(c, userID, req.Password, req.MFACode) {
		return
	}
	peer := nameOr(l.PeerName, l.PeerNode)
	// 押す前に相手に聞く（10 秒に 1 回まで）。相手がもう外していれば外させない。届かなければ、確かめの文を見てからにする
	info := leaveInfo(ctx, l, time.Now())
	if info.PeerLeft {
		c.JSON(http.StatusConflict, gin.H{"error": homePeerLeftText(peer)})
		return
	}
	if info.PeerBusy {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": homePeerBusyText(peer)})
		return
	}
	if !info.PeerReached && !req.AcceptUnreachable {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("「%s」に届きません。「%s」がもう外していると、どちらからも入れなくなります。確かめてから、もう一度押してください。", peer, peer),
			"peer_unreachable": true})
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link に届きません。しばらくしてからお試しください。"})
		return
	}
	now := time.Now()
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 本人の行（users）を先に取る（パスワードの変更・引っ越しの予約と順に並べる）。次に組の行を取り直す
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", userID); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	cur, err := scanHomeLink(tx.QueryRow(ctx, "SELECT "+homeLinkCols+" FROM auth_aurora_home_links WHERE id = $1 AND state = 'done' FOR UPDATE", l.ID))
	if err != nil || cur == nil || cur.Hid == nil || !cur.paired() {
		c.JSON(http.StatusConflict, gin.H{"error": "組が同時に変わりました。読み込み直してください。"})
		return
	}
	cert, err := signHomeCert(aurora.signKey, homeCert{Act: "leave", Iss: lp.Self, Kid: kidOf(aurora.pub()), Hid: cur.Hid.String(),
		Sub: userID.String(), Iat: now.Unix(), Eff: now.Unix()})
	if err != nil {
		log.Printf("ERROR: aurora home leave %d: sign: %v", cur.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "外せませんでした。"})
		return
	}
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'left', left_cert = $2, left_at = to_timestamp($3) WHERE id = $1",
		cur.ID, cert, now.Unix()); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "外せませんでした。"})
		return
	}
	// 本人の許可を全部、理由 left で終える（鯖B は、そのホームの行を left にして、この鯖から入ったセッションを消す）
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_grants SET revoked_at = now(), revoked_reason = 'left' WHERE user_id = $1 AND revoked_at IS NULL", userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "外せませんでした。"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	bg := context.WithoutCancel(ctx)
	auroraAudit(bg, "home_left", cur.PeerNode, &userID, "left pair "+cur.Hid.String())
	auroraAudit(bg, "grant_revoked", "", &userID, "left")
	log.Printf("INFO: aurora home link %d of user %s: left the pair with %s", cur.ID, userID, cur.PeerNode)
	c.Status(http.StatusNoContent)
}

// homeEndHandler: POST /api/auth/aurora/home-link/end {password, mfa_code, confirm}
// → 相手に 30 日届かない組を終える（ended。6.2）。前の組の証明は添え続ける。
func homeEndHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	var req struct {
		Password string `json:"password"`
		MFACode  string `json:"mfa_code"`
		Confirm  string `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力が違います。"})
		return
	}
	if req.Confirm != homeEndWord {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため「" + homeEndWord + "」と打ち込んでください。"})
		return
	}
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if l == nil || !l.paired() {
		c.JSON(http.StatusConflict, gin.H{"error": "終えられる組はありません。"})
		return
	}
	if !l.canEnd(time.Now()) {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("「%s」に 30 日届かないときだけ、組を終えられます。", nameOr(l.PeerName, l.PeerNode))})
		return
	}
	if !reauthenticate(c, userID, req.Password, req.MFACode) {
		return
	}
	tag, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'ended', left_at = now(), cancelled_by = 'self' WHERE id = $1 AND state = 'done'", l.ID)
	if err != nil || tag.RowsAffected() != 1 {
		c.JSON(http.StatusConflict, gin.H{"error": "組が同時に変わりました。読み込み直してください。"})
		return
	}
	auroraAudit(context.WithoutCancel(ctx), "home_ended", l.PeerNode, &userID, "ended pair "+l.Hid.String()+" (peer unreachable)")
	c.Status(http.StatusNoContent)
}

// canEnd は、相手に 30 日届かない組か（6.2）。
func (l *homeLink) canEnd(now time.Time) bool {
	if !l.paired() {
		return false
	}
	since := l.PairedAt
	if l.LastOkAt != nil {
		since = l.LastOkAt
	}
	return since != nil && now.Sub(*since) > homeEndAfter
}

// receivePeerLeave は組のあと、相手が外した・終えたと答えたときに、こちらの行を peer_left・ended にする（5.1・6.2）。
// 外す証明は控えた相手の鍵で確かめる（この組・相手のこの人のもの）。確かめられなければ何もしない（記録 home_rejected）。
func receivePeerLeave(ctx context.Context, l *homeLink, a peerHomeAnswer) {
	if l.State != "done" || l.Hid == nil || !a.reached {
		return
	}
	switch a.State {
	case "ended":
		if a.LeftCert != "" {
			// 相手は「この鯖が外した」と記録していて、この鯖の外す証明を返してきた（この鯖をバックアップから戻した）。
			// 自分の鍵で確かめられたら、本人の手を借りずに left に戻す。確かめられなければ何もしない（6.2・PR #48 再見直し N-1・N-2）
			restoreOwnLeave(ctx, l, a.LeftCert)
			return
		}
		tag, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'ended', left_at = now(), cancelled_by = 'peer' WHERE id = $1 AND state = 'done'", l.ID)
		if err == nil && tag.RowsAffected() == 1 {
			auroraAudit(context.WithoutCancel(ctx), "home_ended", l.PeerNode, &l.UserID, "the peer ended pair "+l.Hid.String())
		}
	case "left":
		kid, pub := pinnedPeerKey(ctx, l)
		hc, err := verifyHomeCert(a.LeftCert, l.PeerNode, kid, pub)
		if err == nil {
			switch {
			case hc.Act != "leave" || hc.Hid != l.Hid.String():
				err = errors.New("home cert: not a leave certificate of this pair")
			case l.PeerSub != nil && hc.Sub != l.PeerSub.String():
				err = errors.New("home cert: another account of the peer")
			}
		}
		if err != nil {
			log.Printf("WARN: aurora home link %d: rejected the leave certificate from %s: %v", l.ID, l.PeerNode, err)
			auroraAudit(ctx, "home_rejected", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: %v", l.ID, err))
			return
		}
		tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'peer_left', left_cert = $2, left_at = to_timestamp($3)
			WHERE id = $1 AND state = 'done'`, l.ID, a.LeftCert, hc.Eff)
		if err == nil && tag.RowsAffected() == 1 {
			auroraAudit(context.WithoutCancel(ctx), "home_left", l.PeerNode, &l.UserID, "the peer left pair "+l.Hid.String())
			log.Printf("INFO: aurora home link %d of user %s: %s left the pair", l.ID, l.UserID, l.PeerNode)
		}
	}
}

// homeLinkEndedView は、組が終わった行（left・peer_left・ended）の画面の形。前の組のころ相手で許可していて、
// この鯖からまだ入っていない鯖（次の組を作る前に入り直すよう勧める。5.1）も出す。
func homeLinkEndedView(ctx context.Context, l *homeLink, lp loginPeers) gin.H {
	v := homeLinkView(l, lp)
	var leftAt *time.Time
	_ = dbAuth.QueryRow(ctx, "SELECT left_at FROM auth_aurora_home_links WHERE id = $1", l.ID).Scan(&leftAt)
	if leftAt != nil {
		v["left_at"] = leftAt.Unix()
	}
	if l.State == "peer_left" || l.State == "ended" {
		mine := userGrantPeers(ctx, l.UserID, lp)
		re := []string{}
		for _, p := range l.Peers {
			if p.NodeID == lp.Self || slices.ContainsFunc(mine, func(e movePeerEntry) bool { return e.NodeID == p.NodeID }) {
				continue
			}
			pp, _ := lp.find(p.NodeID)
			re = append(re, nameOr(cleanDisplayText(pp.Name, 64), p.NodeID))
		}
		v["reenter"] = re
	}
	if l.State == "ended" {
		v["ended_by"] = l.CancelledBy // self：本人が終えた・peer：相手が終えた（PR #48 見直し L-2）
	}
	return v
}

// restoreOwnLeave は、相手が返してきたこの鯖の外す証明を自分の鍵で確かめ（この鯖・この組・この人）、
// 通れば行を left に戻して、外したときと同じく本人の許可を理由 left で終える（6.2。バックアップから戻した鯖）。
func restoreOwnLeave(ctx context.Context, l *homeLink, leftCert string) {
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return
	}
	hc, err := verifyHomeCert(leftCert, lp.Self, kidOf(aurora.pub()), aurora.pub())
	if err == nil {
		switch {
		case hc.Act != "leave" || hc.Hid != l.Hid.String():
			err = errors.New("home cert: not a leave certificate of this pair")
		case hc.Sub != l.UserID.String():
			err = errors.New("home cert: another account")
		case hc.Eff > time.Now().Add(time.Minute).Unix():
			err = errors.New("home cert: effective in the future")
		}
	}
	if err != nil {
		log.Printf("WARN: aurora home link %d: rejected our own leave certificate from %s: %v", l.ID, l.PeerNode, err)
		auroraAudit(ctx, "home_rejected", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: own leave: %v", l.ID, err))
		return
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", l.UserID); err != nil {
		return
	}
	tag, err := tx.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'left', left_cert = $2, left_at = to_timestamp($3)
		WHERE id = $1 AND state = 'done'`, l.ID, leftCert, hc.Eff)
	if err != nil || tag.RowsAffected() != 1 {
		return
	}
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_grants SET revoked_at = now(), revoked_reason = 'left' WHERE user_id = $1 AND revoked_at IS NULL", l.UserID); err != nil {
		return
	}
	if err := tx.Commit(ctx); err != nil {
		return
	}
	bg := context.WithoutCancel(ctx)
	auroraAudit(bg, "home_left", l.PeerNode, &l.UserID, "left pair "+l.Hid.String()+" (restored from the peer)")
	auroraAudit(bg, "grant_revoked", "", &l.UserID, "left")
	log.Printf("INFO: aurora home link %d of user %s: restored the leave of the pair with %s", l.ID, l.UserID, l.PeerNode)
}
