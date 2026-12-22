package main

// ホームを増やす（Docs/AuroraLoginMultiHome.md 3 章）：鯖A（今のホーム。許可する）と鯖C（足されるホーム。始める）の側。
// 鯖B（足す）は H4。証明の署名と確かめは aurora_home_proto.go。
//
//   - 鯖C：本人がセキュリティ設定の「ホームを増やす」で鯖A を選び、確かめ直すと、鯖A に要求（purpose "add_home"・to_sub）を出してコードを出す。
//     鯖A の予約（scheduled・hid）を受けたら行を waiting にし、すぐ鯖A の homes/{hid} を聞く（受け取ったことを鯖A に知らせる）。
//   - 鯖A：本人がコードを入れ、確かめ直して「増やす」と打つと予約（3 日後に決まる）。
//   - 決まる時刻：どちらも相手に聞いてから署名する（相手が取り消していれば署名しない。届かなければ 1 時間ずつ延ばす）。
//     鯖C は鯖A の証明を受け取ってから署名する（鯖A の users.id を鯖A の証明で知るため。H3 の実装）。
//   - 両方の証明がそろったら「組」。ほかの鯖へのログインを許可するとき、login_multihome を名乗る鯖B に homes として添える。
//
// 表は 1 つ（auth_aurora_home_links。どちらの鯖も同じ形。role で分ける）。

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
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

const (
	// homeConfirmWord は鯖A の承認画面で打たせる言葉（3.5）。
	homeConfirmWord = "増やす"
	// homeCancelCooldown は取り消したあと次の予約をできない時間（3.5。引っ越しと同じ）。
	homeCancelCooldown = 24 * time.Hour
	// homeCheckEvery は待ちのあいだ・組のあと相手に聞く間隔（組のあとは、相手が外したか・許可している鯖を知るため。H5）、
	// homeGiveUp は署名・受け取りをあきらめるまで（3.6）。
	homeCheckEvery = time.Hour
	homeGiveUp     = 30 * 24 * time.Hour
	// homeAtSkew は鯖C が鯖A の決まる時刻を確かめるときに許すずれ（3.6）。
	homeAtSkew = 5 * time.Minute
	// homePerPeerRun は 1 分ごとの見回りで、同じ相手に聞く数の上限（edge は 1 秒 1 回・続けて 10 回まで）。
	homePerPeerRun = 5
)

// homeLinkSchemaSQL は組の表（8 章。H3 の実装：主キーは id。鯖C の requested の行には hid がまだ無いため）。
const homeLinkSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_aurora_home_links (
    id             BIGSERIAL PRIMARY KEY,
    hid            UUID,
    user_id        UUID NOT NULL,
    role           TEXT NOT NULL,
    peer_node_id   TEXT NOT NULL,
    peer_name      TEXT NOT NULL DEFAULT '',
    peer_user_id   UUID,
    peer_kid       TEXT NOT NULL DEFAULT '',
    peer_pub       BYTEA,
    rid            UUID,
    request_exp    TIMESTAMPTZ,
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    effective_at   TIMESTAMPTZ,
    acked_at       TIMESTAMPTZ,
    state          TEXT NOT NULL,
    cancelled_at   TIMESTAMPTZ,
    cancelled_by   TEXT,
    my_cert        TEXT NOT NULL DEFAULT '',
    peer_cert      TEXT NOT NULL DEFAULT '',
    left_cert      TEXT NOT NULL DEFAULT '',
    peer_state     TEXT NOT NULL DEFAULT '',
    peer_account   TEXT NOT NULL DEFAULT '',
    peers_snapshot JSONB NOT NULL DEFAULT '[]'::jsonb,
    peers_at       TIMESTAMPTZ,
    last_try_at    TIMESTAMPTZ,
    last_ok_at     TIMESTAMPTZ,
    sign_after     TIMESTAMPTZ,
    done_at        TIMESTAMPTZ,
    paired_at      TIMESTAMPTZ,
    left_at        TIMESTAMPTZ,
    notice_shown   BOOLEAN NOT NULL DEFAULT FALSE,
    cert_given_at  TIMESTAMPTZ
);
-- 鯖A の証明を相手に渡した時刻（渡したあとは failed にしない。見直し #46 の L-1）
ALTER TABLE auth_aurora_home_links ADD COLUMN IF NOT EXISTS cert_given_at TIMESTAMPTZ;
-- 組に入っている（requested・waiting・done）のは 1 人 1 つ（ホームは 2 つまで。11 章の 1）
CREATE UNIQUE INDEX IF NOT EXISTS auth_aurora_home_links_active_idx ON auth_aurora_home_links (user_id) WHERE state IN ('requested', 'waiting', 'done');
CREATE UNIQUE INDEX IF NOT EXISTS auth_aurora_home_links_hid_idx ON auth_aurora_home_links (hid, peer_node_id) WHERE hid IS NOT NULL;
CREATE INDEX IF NOT EXISTS auth_aurora_home_links_user_idx ON auth_aurora_home_links (user_id);
`

// homeLink は auth_aurora_home_links の 1 行。
type homeLink struct {
	ID          int64
	Hid         *uuid.UUID
	UserID      uuid.UUID
	Role        string // approver（鯖A）・starter（鯖C）
	PeerNode    string
	PeerName    string
	PeerSub     *uuid.UUID
	PeerKid     string
	PeerPub     []byte
	RID         *uuid.UUID
	RequestExp  *time.Time
	RequestedAt time.Time
	EffectiveAt *time.Time
	AckedAt     *time.Time
	State       string
	CancelledAt *time.Time
	CancelledBy string
	MyCert      string
	PeerCert    string
	PeerState   string
	PeerAccount string
	Peers       []movePeerEntry
	LastTryAt   *time.Time
	LastOkAt    *time.Time
	SignAfter   *time.Time
	DoneAt      *time.Time
	PairedAt    *time.Time
}

const homeLinkCols = `id, hid, user_id, role, peer_node_id, peer_name, peer_user_id, peer_kid, peer_pub, rid, request_exp, requested_at,
	effective_at, acked_at, state, cancelled_at, COALESCE(cancelled_by, ''), my_cert, peer_cert, peer_state, peer_account, peers_snapshot,
	last_try_at, last_ok_at, sign_after, done_at, paired_at`

func scanHomeLink(row pgx.Row) (*homeLink, error) {
	var l homeLink
	var peers []byte
	err := row.Scan(&l.ID, &l.Hid, &l.UserID, &l.Role, &l.PeerNode, &l.PeerName, &l.PeerSub, &l.PeerKid, &l.PeerPub, &l.RID, &l.RequestExp,
		&l.RequestedAt, &l.EffectiveAt, &l.AckedAt, &l.State, &l.CancelledAt, &l.CancelledBy, &l.MyCert, &l.PeerCert, &l.PeerState,
		&l.PeerAccount, &peers, &l.LastTryAt, &l.LastOkAt, &l.SignAfter, &l.DoneAt, &l.PairedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(peers, &l.Peers)
	return &l, nil
}

// loadHomeLink は id の行。
func loadHomeLink(ctx context.Context, q singleRowQuerier, id int64) (*homeLink, error) {
	return scanHomeLink(q.QueryRow(ctx, "SELECT "+homeLinkCols+" FROM auth_aurora_home_links WHERE id = $1", id))
}

// activeHomeLink はこの人の、組に入っている行（requested・waiting・done。無ければ nil）。
func activeHomeLink(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (*homeLink, error) {
	return scanHomeLink(q.QueryRow(ctx, "SELECT "+homeLinkCols+` FROM auth_aurora_home_links
		WHERE user_id = $1 AND state IN ('requested', 'waiting', 'done')`, userID))
}

// lastHomeLink はこの人のいちばん新しい行（画面に、取り消された・受け取れなかったを出すため）。
func lastHomeLink(ctx context.Context, userID uuid.UUID) (*homeLink, error) {
	return scanHomeLink(dbAuth.QueryRow(ctx, "SELECT "+homeLinkCols+` FROM auth_aurora_home_links
		WHERE user_id = $1 ORDER BY requested_at DESC, id DESC LIMIT 1`, userID))
}

// requestLive は鯖C の requested の行が、まだ鯖A の許可を待っているか（期限＋1 分まで。引っ越しの 4.10 と同じ）。
func (l *homeLink) requestLive(now time.Time) bool {
	return l.State == "requested" && l.RequestExp != nil && now.Before(l.RequestExp.Add(time.Minute))
}

// paired は両方の証明がそろった組か。
func (l *homeLink) paired() bool { return l.State == "done" && l.MyCert != "" && l.PeerCert != "" }

// homeCooldownUntil は取り消してから 24 時間の終わり（取り消していなければ zero）。system・peer の取り消しは数えない（3.6）。
func homeCooldownUntil(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (time.Time, error) {
	var at *time.Time
	if err := q.QueryRow(ctx, `SELECT max(cancelled_at) FROM auth_aurora_home_links WHERE user_id = $1
		AND cancelled_by IS NOT NULL AND cancelled_by NOT IN ('system', 'peer')`, userID).Scan(&at); err != nil {
		return time.Time{}, err
	}
	if at != nil && time.Since(*at) < homeCancelCooldown {
		return at.Add(homeCancelCooldown), nil
	}
	return time.Time{}, nil
}

// homeAccountProblem は、この人のアカウントがホームを増やせるか（ふつうのアカウント・管理者でない・active。3.3・7.1）。空ならできる。
func homeAccountProblem(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (string, error) {
	var provider, status string
	var isAdmin bool
	if err := q.QueryRow(ctx, "SELECT provider, COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).Scan(&provider, &isAdmin, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "このアカウントは使えません。", nil
		}
		return "", err
	}
	switch {
	case isAdmin:
		return "管理者のアカウントは、ホームを増やせません（管理者の権限をほかの鯖に持ち出さないため）。", nil
	case provider != "local" && provider != "google":
		return "ほかの鯖のアカウントでは、ホームを増やせません。この鯖のふつうのアカウントで入ってください。", nil
	case status != "active":
		return "このアカウントは使えません。", nil
	}
	return "", nil
}

// homeLinkProblem は、この人がいま増やす予約を始められる・許可できるかを、組・取り消し・引っ越しから見る（3.3・7.5）。空ならできる。
// starter は鯖C（始める側。引っ越しを受けたアカウントは増やせない）、approver は鯖A（許可する側）。
func homeLinkProblem(ctx context.Context, q singleRowQuerier, userID uuid.UUID, role string, now time.Time) (string, error) {
	l, err := activeHomeLink(ctx, q, userID)
	if err != nil {
		return "", err
	}
	if l != nil && (l.State != "requested" || l.requestLive(now) || role == "approver") {
		switch l.State {
		case "done":
			return fmt.Sprintf("このアカウントは、もう %s と組になっています（ホームは 2 つまでです）。", nameOr(l.PeerName, l.PeerNode)), nil
		case "waiting":
			return fmt.Sprintf("もう %s をホームに足す予約があります。別の鯖と組むなら、先に取り消してください。", nameOr(l.PeerName, l.PeerNode)), nil
		default:
			return "ホームを増やす要求を出しているところです。", nil
		}
	}
	until, err := homeCooldownUntil(ctx, q, userID)
	if err != nil {
		return "", err
	}
	if !until.IsZero() {
		return fmt.Sprintf("ホームを増やす予約を取り消してから 24 時間は、次の予約をできません（%s から）。", until.In(jst).Format("2006-01-02 15:04")), nil
	}
	out, err := loadMoveOut(ctx, q, userID)
	if err != nil {
		return "", err
	}
	switch {
	case out.MovedTo != "":
		return movedAwayText(out), nil
	case out.Waiting != nil:
		return "引っ越しを予約しているあいだは、ホームを増やせません。", nil
	}
	if role == "starter" {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM auth_aurora_moves_in WHERE user_id = $1
			AND (state IN ('waiting', 'done') OR (state = 'requested' AND request_exp + interval '1 minute' > now()))`, userID).Scan(&n); err != nil {
			return "", err
		}
		if n > 0 {
			return "引っ越しを受けた（受けている）アカウントは、ホームを増やせません。", nil
		}
	}
	return "", nil
}

// hasActiveHomeLink は増やす予約・組があるか（引っ越しと同時に持てない。7.5）。
func hasActiveHomeLink(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM auth_aurora_home_links WHERE user_id = $1 AND (state IN ('waiting', 'done')
		OR (state = 'requested' AND request_exp + interval '1 minute' > now()))`, userID).Scan(&n)
	return n > 0, err
}

// homeLinkMoveText は、増やす予約・組があるときの引っ越しの断り（7.5）。
const homeLinkMoveText = "ホームを増やす予約か組があるあいだは、引っ越せません。"

func nameOr(name, node string) string {
	if name != "" {
		return name
	}
	return formatNodeID(node)
}

// homeClosingProblem は、閉じる予定の鯖では増やす予約を受けない（決まる前に閉じると、組ができないため。6.4 の 4 と同じ考え）。
func homeClosingProblem(c *siteClosing, now time.Time) string {
	if c == nil || !now.Add(moveDelay).After(c.At) {
		return ""
	}
	return fmt.Sprintf("この鯖は %s に閉じるため、ホームを増やす予約は受けていません（予約してから決まるまで %d 時間かかり、その前に閉じるため）。",
		closingDateText(c.At), int(moveDelay/time.Hour))
}

// ---- 鯖C：始める ----

// homeSources は増やす相手に選べる鯖（ログインに選べるホーム鯖のうち、ホームを増やす形を知っている鯖）。
func homeSources(ctx context.Context) (loginPeers, []loginPeer, error) {
	lp, homes, err := availableHomes(ctx)
	if err != nil {
		return lp, nil, err
	}
	out := []loginPeer{}
	for _, p := range homes {
		if p.RemoteLoginMove && p.RemoteLoginMultiHome {
			out = append(out, p)
		}
	}
	return lp, out, nil
}

// homeLinkView は画面に出す組の行。
func homeLinkView(l *homeLink, lp loginPeers) gin.H {
	v := gin.H{"id": l.ID, "role": l.Role, "state": l.State, "peer_name": nameOr(l.PeerName, l.PeerNode), "peer_node_id_display": formatNodeID(l.PeerNode),
		"requested_at": l.RequestedAt.Unix(), "peers": movePeersView(l.Peers, lp), "peer_state": l.PeerState, "peer_account": l.PeerAccount}
	if l.State == "requested" && !l.requestLive(time.Now()) {
		v["state"] = "expired"
	}
	if l.EffectiveAt != nil {
		v["effective_at"] = l.EffectiveAt.Unix()
	}
	if l.Role == "approver" {
		v["acked"] = l.AckedAt != nil
	} else {
		v["acked"] = true
	}
	if l.State == "done" {
		v["paired"] = l.paired()
	}
	if l.DoneAt != nil {
		v["done_at"] = l.DoneAt.Unix()
	}
	if l.CancelledAt != nil {
		v["cancelled_at"] = l.CancelledAt.Unix()
		v["cancelled_by"] = l.CancelledBy
	}
	if l.LastOkAt != nil {
		v["last_ok_at"] = l.LastOkAt.Unix()
	}
	return v
}

// homeLinkStatusHandler: GET /api/auth/aurora/home-link → この人の組・予約と、始められるか
func homeLinkStatusHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	resp := gin.H{"enabled": aurora.homeCapable(), "delay_hours": int(moveDelay / time.Hour), "sources": []any{}}
	if !aurora.homeCapable() {
		c.JSON(http.StatusOK, resp)
		return
	}
	now := time.Now()
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	// 開いたときにも相手に聞く（10 秒に 1 回まで）：取り消し・決まったか・証明を知る
	if l != nil && (l.State == "waiting" || l.State == "done") && (l.LastTryAt == nil || now.Sub(*l.LastTryAt) > homeAskGap) {
		processHomeLink(ctx, l, now)
		if l, err = activeHomeLink(ctx, dbAuth, userID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
			return
		}
	}
	lp, sources, srcErr := homeSources(ctx)
	if l != nil && l.State == "requested" && !l.requestLive(now) {
		// 期限の切れた要求は、組の行でなく「前の要求」として出す（見回りが expired にするまでのあいだ）
		resp["last"] = homeLinkView(l, lp)
	} else if l != nil {
		resp["link"] = homeLinkView(l, lp)
		if l.paired() && l.canEnd(now) {
			resp["link"].(gin.H)["can_end"] = true
		}
	} else if last, err := lastHomeLink(ctx, userID); err == nil && last != nil {
		switch {
		case last.State == "left" || last.State == "peer_left" || last.State == "ended":
			// 組が終わった（外した・相手が外した・終えた。H5）：ずっと出す
			resp["last"] = homeLinkEndedView(ctx, last, lp)
		case now.Sub(last.RequestedAt) < 7*24*time.Hour &&
			(last.State == "cancelled" || last.State == "failed" || last.State == "denied" || last.State == "expired"):
			resp["last"] = homeLinkView(last, lp)
		}
	}
	problem, err := homeAccountProblem(ctx, dbAuth, userID)
	if err == nil && problem == "" {
		problem, err = homeLinkProblem(ctx, dbAuth, userID, "starter", now)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	if problem == "" {
		if cl, err := loadSiteClosing(ctx, dbAuth); err == nil && cl != nil {
			problem = fmt.Sprintf("この鯖は %s に閉じる予定なので、ホームに足せません。", closingDateText(cl.At))
		}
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

// homeLinkStartHandler: POST /api/auth/aurora/home-link/start {from, password, mfa_code} → 鯖A に増やす要求を出し、コードを返す（3.3）
func homeLinkStartHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	if !aurora.homeCapable() {
		c.JSON(http.StatusNotFound, gin.H{"error": "この鯖では、ホームを増やす機能は使えません。"})
		return
	}
	var req struct {
		From     string `json:"from"`
		Password string `json:"password"`
		MFACode  string `json:"mfa_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !nodeIDRe.MatchString(req.From) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "今のホームの鯖を選んでください。"})
		return
	}
	busy := func() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
	}
	now := time.Now()
	problem, err := homeAccountProblem(ctx, dbAuth, userID)
	if err == nil && problem == "" {
		// 前の要求が期限を過ぎて残っていたら、鯖A に聞いてから片づける（期限の直前の許可を取りこぼさない）
		if l, lerr := activeHomeLink(ctx, dbAuth, userID); lerr == nil && l != nil && l.State == "requested" && !l.requestLive(now) {
			if pollHomeRequest(ctx, l) == "pending" {
				_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'expired' WHERE id = $1 AND state = 'requested'", l.ID)
			}
		}
		problem, err = homeLinkProblem(ctx, dbAuth, userID, "starter", now)
	}
	if err != nil {
		busy()
		return
	}
	if problem != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": problem})
		return
	}
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		busy()
		return
	}
	if cl != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("この鯖は %s に閉じる予定なので、ホームに足せません。", closingDateText(cl.At))})
		return
	}
	if msg, err := startAllowed(ctx, fmt.Sprintf("%x", hashSecret(clientIP(c))), req.From, now); err != nil {
		busy()
		return
	} else if msg != "" {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": msg})
		return
	}
	lp, sources, err := homeSources(ctx)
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
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまホームを増やせません（ログイン共有をしていないか、ホームを増やす機能に対応していない版です）。"})
		return
	}
	// 鯖C もホームになるので、今の鍵の入ったバックアップが要る（3.3。Docs/AuroraLoginMove.md 3.7）
	if !requireCurrentBackup(c, lp.Self) {
		return
	}
	// 足したあとは鯖C も同じ重さの入口なので、必ず確かめ直す（3.5）
	if !reauthenticate(c, userID, req.Password, req.MFACode) {
		return
	}
	// 鯖A の鍵を控える（受け取る証明を確かめるため）
	pub, kid, webOrigin, changed, err := fetchHomeKey(ctx, req.From)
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
	// 鯖A に要求を出す前に行を取る（同じ人が同時に 2 回始めても、部分 UNIQUE で 1 つだけ通す）
	var id int64
	err = dbAuth.QueryRow(ctx, `INSERT INTO auth_aurora_home_links (user_id, role, peer_node_id, peer_name, peer_kid, peer_pub, rid, request_exp, state)
		VALUES ($1, 'starter', $2, $3, $4, $5, $6, $7, 'requested') RETURNING id`,
		userID, req.From, cleanDisplayText(from.Name, 64), kid, []byte(pub), rid, exp).Scan(&id)
	if isUniqueViolation(err) {
		c.JSON(http.StatusConflict, gin.H{"error": "もうホームを増やす要求を出しているか、予約・組があります。"})
		return
	}
	if err != nil {
		log.Printf("ERROR: aurora home link start: %v", err)
		busy()
		return
	}
	release := func() {
		_, _ = dbAuth.Exec(context.WithoutCancel(ctx), "UPDATE auth_aurora_home_links SET state = 'expired' WHERE id = $1 AND state = 'requested'", id)
	}
	var code string
	for attempt := 0; ; attempt++ {
		if code, err = newLoginCode(); err != nil {
			release()
			busy()
			return
		}
		st, data, err := auroraCore(ctx, http.MethodPost, req.From+"/requests", map[string]any{
			"v": 1, "rid": rid.String(), "code_hash": loginCodeHash(code), "exp": exp.Unix(), "purpose": "add_home", "to_sub": userID.String(),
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
		auroraAudit(ctx, "request_failed", req.From, &userID, fmt.Sprintf("add_home: status %d %s", st, coreErrorCode(data)))
		switch st {
		case http.StatusTooManyRequests:
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "その鯖が混み合っています。しばらくしてからお試しください。"})
		case http.StatusForbidden:
			c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまホームを増やせません。"})
		default:
			c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
		}
		return
	}
	auroraAudit(ctx, "home_add_started", req.From, &userID, "")
	resp := gin.H{"code": formatLoginCode(code), "expires_in": int(aurora.codeTTL.Seconds()), "from_name": from.Name,
		"from_node_id_display": from.NodeIDDisplay}
	if webOrigin != "" {
		resp["from_url"] = webOrigin
	}
	c.JSON(http.StatusOK, resp)
}

// homeLinkPollHandler: POST /api/auth/aurora/home-link/poll → 鯖A の許可を待つ（2 秒ごと）。予約されたら記録する
func homeLinkPollHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if l == nil {
		c.JSON(http.StatusGone, gin.H{"error": "ホームを増やす要求がありません。"})
		return
	}
	if l.State != "requested" {
		c.JSON(http.StatusOK, gin.H{"state": l.State})
		return
	}
	if ok, err := redisClient.SetNX(ctx, "aurora_home_c_poll:"+userID.String(), 1, aurora.peerPollEvery).Result(); err != nil || !ok {
		c.JSON(http.StatusOK, gin.H{"state": "pending"})
		return
	}
	st := pollHomeRequest(ctx, l)
	if st == "expired" {
		c.JSON(http.StatusGone, gin.H{"error": "要求の期限が切れました。もう一度はじめからお試しください。"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"state": st})
}

// pollHomeRequest は鯖C の待ちの要求の結果を鯖A に聞き、行を書き直す。返すのは pending・denied・waiting（予約された）・expired。
func pollHomeRequest(ctx context.Context, l *homeLink) string {
	if l.RID == nil || l.RequestExp == nil {
		return "expired"
	}
	expired := func() string {
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'expired' WHERE id = $1 AND state = 'requested'", l.ID)
		return "expired"
	}
	// 期限を過ぎても鯖A に聞いてから expired にする（引っ越しの見直し M-2 と同じ）。鯖A に 1 時間届かなければあきらめる
	// （そのとき予約ができていても、鯖C が受け取らないかぎり鯖A は決めない）
	// 期限＋1 時間を過ぎたら、鯖A に聞かずに expired（その後の scheduled は受け取らない。本人が帯を見られる時間を約 71 時間より短くしない）。
	// 期限＋1 分を過ぎて、鯖A が scheduled・denied 以外を答えたら expired（まともな鯖A は期限のあとに pending を返さない。PR #46 再見直し N-1）
	if time.Now().After(l.RequestExp.Add(time.Hour)) {
		return expired()
	}
	pastExp := time.Now().After(l.RequestExp.Add(time.Minute))
	st, data, err := auroraCore(ctx, http.MethodGet, l.PeerNode+"/requests/"+l.RID.String(), nil)
	if err != nil || st == http.StatusServiceUnavailable || st == http.StatusBadGateway {
		return "pending" // 届かない：期限＋1 時間まで聞き直す
	}
	if st == http.StatusNotFound || st == http.StatusGone {
		if !pastExp {
			return "pending"
		}
		return expired()
	}
	if st == http.StatusForbidden {
		return expired()
	}
	if st != http.StatusOK {
		return "pending" // 429・500 などは、期限＋1 時間まで聞き直す
	}
	var resp struct {
		State string          `json:"state"`
		Hid   string          `json:"hid"`
		At    int64           `json:"at"`
		Peers []movePeerEntry `json:"peers"`
	}
	if json.Unmarshal(data, &resp) != nil {
		if pastExp {
			return expired()
		}
		return "pending"
	}
	switch resp.State {
	case "denied":
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'denied' WHERE id = $1 AND state = 'requested'", l.ID)
		auroraAudit(ctx, "request_denied", l.PeerNode, &l.UserID, "add_home")
		return "denied"
	case "scheduled":
	default:
		if pastExp {
			return expired()
		}
		return "pending"
	}
	hid, err := uuid.Parse(resp.Hid)
	if err != nil || !uuidRe.MatchString(resp.Hid) || resp.At <= 0 {
		if pastExp {
			return expired()
		}
		return "pending"
	}
	// 鯖C も自分の待ち時間を守る：決まる時刻が「始めた時刻＋この鯖の待ち時間」より前なら受け取らない（数分のずれは許す。3.6）
	if time.Unix(resp.At, 0).Before(l.RequestedAt.Add(moveDelay - homeAtSkew)) {
		tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'cancelled', cancelled_at = now(), cancelled_by = 'system', my_cert = ''
			WHERE id = $1 AND state = 'requested'`, l.ID)
		if err == nil && tag.RowsAffected() == 1 {
			auroraAudit(ctx, "home_rejected", l.PeerNode, &l.UserID, "pair "+hid.String()+": effective time too early")
		}
		return "cancelled"
	}
	snap, _ := json.Marshal(cleanMovePeers(resp.Peers))
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'waiting', hid = $2, effective_at = $3, peers_snapshot = $4, peers_at = now()
		WHERE id = $1 AND state = 'requested'`, l.ID, hid, time.Unix(resp.At, 0), snap)
	if err != nil {
		log.Printf("ERROR: aurora home link scheduled: %v", err)
		return "pending"
	}
	if tag.RowsAffected() == 1 {
		auroraAudit(ctx, "home_add_requested", l.PeerNode, &l.UserID, "pair "+hid.String())
		// すぐに一度 homes/{hid} を聞いて、受け取ったことを鯖A に知らせる（3.6。届かなければ 1 時間ごとの見回りで）
		if w, err := loadHomeLink(ctx, dbAuth, l.ID); err == nil && w != nil {
			processHomeLink(ctx, w, time.Now())
		}
	}
	return "waiting"
}

// cleanMovePeers は相手から来た「許可している鯖」を整える（24 まで）。
func cleanMovePeers(in []movePeerEntry) []movePeerEntry {
	out := []movePeerEntry{}
	for _, p := range in {
		if nodeIDRe.MatchString(p.NodeID) && len(out) < 24 {
			out = append(out, movePeerEntry{NodeID: p.NodeID, Name: cleanDisplayText(p.Name, 64)})
		}
	}
	return out
}

// homeLinkCancelHandler: POST /api/auth/aurora/home-link/cancel（本人が要求・予約を取り消す。確かめ直しは要らない。3.6）
func homeLinkCancelHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return
	}
	if l == nil {
		c.Status(http.StatusNoContent)
		return
	}
	if l.State == "done" && !l.paired() {
		c.JSON(http.StatusConflict, gin.H{"error": "もう決まりました。相手の鯖の署名を待っています。取り消すには、相手の鯖で取り消してもらってください。"})
		return
	}
	if l.State == "done" {
		c.JSON(http.StatusConflict, gin.H{"error": "組はもうできています。取り消しの代わりに、ホームから外してください。"})
		return
	}
	if l.State == "requested" {
		// 先に鯖A に聞く：もう許可されていたら予約として受け取ってから取り消す（取り下げると、鯖A に予約だけが残る）
		if pollHomeRequest(ctx, l) != "waiting" {
			if l.RID != nil {
				st, _, err := auroraCore(ctx, http.MethodDelete, l.PeerNode+"/requests/"+l.RID.String(), nil)
				if err != nil || (st >= 300 && st != http.StatusNotFound && st != http.StatusGone) {
					c.JSON(http.StatusBadGateway, gin.H{"error": "相手の鯖に届かないため、まだ取り下げられません。要求は期限が来れば切れます。"})
					return
				}
			}
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'expired' WHERE id = $1 AND state = 'requested'", l.ID)
			c.Status(http.StatusNoContent)
			return
		}
	}
	if cancelHomeLinks(ctx, "id = $1", "self", l.ID) == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "取り消せませんでした（もう決まったか、取り消してあります）。"})
		return
	}
	c.Status(http.StatusNoContent)
}

// homeLinkSeenHandler: POST /api/auth/aurora/home-link/seen（「ホームが加わりました」の知らせを閉じた）
func homeLinkSeenHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	_, _ = dbAuth.Exec(c.Request.Context(), "UPDATE auth_aurora_home_links SET notice_shown = TRUE WHERE user_id = $1 AND paired_at IS NOT NULL", userID)
	c.Status(http.StatusNoContent)
}

// ---- 取り消し（本人・管理者・パスワードの変更など） ----

type cancelledHomeLink struct {
	id   int64
	user uuid.UUID
	peer string
}

// cancelHomeLinksIn は q（DB かトランザクション）で、要求中・予約中の行を取り消す。記録は auditHomeLinkCancels で（COMMIT のあとに）。
func cancelHomeLinksIn(ctx context.Context, q moveQuerier, where string, by string, args ...any) ([]cancelledHomeLink, error) {
	rows, err := q.Query(ctx, fmt.Sprintf(`UPDATE auth_aurora_home_links SET state = 'cancelled', cancelled_at = now(), cancelled_by = $%d, my_cert = ''
		WHERE state IN ('requested', 'waiting') AND `+where+` RETURNING id, user_id, peer_node_id`, len(args)+1), append(args, by)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var done []cancelledHomeLink
	for rows.Next() {
		var r cancelledHomeLink
		if err := rows.Scan(&r.id, &r.user, &r.peer); err != nil {
			return nil, err
		}
		done = append(done, r)
	}
	return done, rows.Err()
}

func auditHomeLinkCancels(ctx context.Context, done []cancelledHomeLink, by string) {
	ctx = context.WithoutCancel(ctx)
	for _, r := range done {
		u := r.user
		auroraAudit(ctx, "home_add_cancelled", r.peer, &u, fmt.Sprintf("link %d by %s", r.id, by))
		log.Printf("INFO: aurora home link %d of user %s cancelled by %s", r.id, r.user, by)
	}
}

// cancelHomeLinks は要求中・予約中の行を取り消す（リクエストが切れても最後まで動かす）。取り消した数を返す。
func cancelHomeLinks(ctx context.Context, where string, by string, args ...any) int {
	ctx = context.WithoutCancel(ctx)
	done, err := cancelHomeLinksIn(ctx, dbAuth, where, by, args...)
	if err != nil {
		log.Printf("WARN: cancel aurora home links (%s): %v", by, err)
		return 0
	}
	auditHomeLinkCancels(ctx, done, by)
	return len(done)
}

// ---- 鯖A：許可（増やす版） ----

// approveAddHome は鯖A の承認画面で「増やす」を押したとき（approveHandler から。要求は増やすで、本人は許可できる人）。
func approveAddHome(c *gin.Context, userID uuid.UUID, t approveTarget, password, mfaCode, confirm string) {
	ctx := c.Request.Context()
	if strings.TrimSpace(confirm) != homeConfirmWord {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため「" + homeConfirmWord + "」と入れてください。"})
		return
	}
	if msg, err := addHomeApproveProblem(ctx, userID, t); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	} else if msg != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": msg})
		return
	}
	pwBefore, err := passwordChangedAt(ctx, dbAuth, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	// 増やすは、ログインからの時間に関わらず、必ず確かめ直す（3.5）
	if !reauthenticate(c, userID, password, mfaCode) {
		return
	}
	// 鯖C の鍵を読んで控える（鍵が変わっていたら、この鯖の管理者が認めるまで予約しない。3.3）
	pub, kid, _, changed, err := fetchHomeKey(ctx, t.req.Peer)
	if changed {
		c.JSON(http.StatusForbidden, gin.H{"error": "相手の鯖のログインの鍵が変わったため、この鯖の管理者が確かめるまでホームを増やせません。"})
		return
	}
	if err != nil {
		log.Printf("WARN: aurora home link: cannot read the login key of %s: %v", t.req.Peer, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "相手の鯖に届きません。しばらくしてからお試しください。"})
		return
	}
	hid, eff, err := scheduleAddHome(ctx, userID, t, kid, pub, userGrantPeers(ctx, userID, t.self), pwBefore)
	switch {
	case errors.Is(err, errHomeLinkBusy):
		c.JSON(http.StatusConflict, gin.H{"error": "もうホームを増やす予約か組があります。"})
		return
	case errors.Is(err, errMoveAlreadyWaiting):
		c.JSON(http.StatusConflict, gin.H{"error": "引っ越しを予約しているあいだは、ホームを増やせません。"})
		return
	case errors.Is(err, errPasswordChanged):
		c.JSON(http.StatusConflict, gin.H{"error": "パスワードが変わったため、ホームを増やす予約をしませんでした。"})
		return
	case errors.Is(err, errAReqDecided):
		saveAReqFailed(c, err)
		return
	case err != nil:
		log.Printf("ERROR: aurora home link schedule: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	ctx = context.WithoutCancel(ctx)
	redisClient.Del(ctx, aCodeKey(t.req.CodeHash))
	auroraAudit(ctx, "home_add_requested", t.req.Peer, &userID, "pair "+hid.String()+" effective "+eff.UTC().Format(time.RFC3339))
	log.Printf("INFO: aurora home link %s scheduled for user %s with %s (effective %s)", hid, userID, t.req.Peer, eff.UTC().Format(time.RFC3339))
	c.JSON(http.StatusOK, gin.H{"state": "scheduled", "name": t.peer.Name, "effective_at": eff.Unix()})
}

// addHomeApproveProblem は鯖A で増やす要求を許可できない理由（空ならできる。3.3）。
func addHomeApproveProblem(ctx context.Context, userID uuid.UUID, t approveTarget) (string, error) {
	if !t.peer.RemoteLoginMultiHome || !t.peer.RemoteLoginMove {
		return "相手の鯖は、ホームを増やす機能に対応していない版です。", nil
	}
	if msg, err := homeAccountProblem(ctx, dbAuth, userID); err != nil || msg != "" {
		return msg, err
	}
	if msg, err := homeLinkProblem(ctx, dbAuth, userID, "approver", time.Now()); err != nil || msg != "" {
		return msg, err
	}
	cl, err := loadSiteClosing(ctx, dbAuth)
	if err != nil {
		return "", err
	}
	return homeClosingProblem(cl, time.Now()), nil
}

var errHomeLinkBusy = errors.New("home link: already active")

// scheduleAddHome は増やす予約をし、要求を「予約した」にする（鯖C の poll に hid と決まる時刻を返す）。
// 予約の行は、要求を書けたときだけ残す（取り消し・2 回目の決定と競り合ったら、トランザクションを戻す）。
func scheduleAddHome(ctx context.Context, userID uuid.UUID, t approveTarget, toKid string, toPub ed25519.PublicKey, peers []movePeerEntry, pwBefore *time.Time) (uuid.UUID, time.Time, error) {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 確かめ直しのあとにパスワードが変わっていたら予約しない（setPassword と同じ users の行を取る。引っ越しの見直し S-2 と同じ）。
	// 引っ越しの予約（scheduleMove）も同じ行を取るので、どちらか一方だけが通る（7.5）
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
	var moving int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_moves WHERE user_id = $1 AND state = 'waiting'", userID).Scan(&moving); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	if moving > 0 {
		return uuid.Nil, time.Time{}, errMoveAlreadyWaiting
	}
	toSub, err := uuid.Parse(t.req.ToSub)
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	hid := uuid.New()
	eff := time.Now().Add(moveDelay).Truncate(time.Second)
	snap, _ := json.Marshal(peers)
	_, err = tx.Exec(ctx, `INSERT INTO auth_aurora_home_links (hid, user_id, role, peer_node_id, peer_name, peer_user_id, peer_kid, peer_pub,
		  effective_at, state, peers_snapshot, peers_at)
		VALUES ($1, $2, 'approver', $3, $4, $5, $6, $7, $8, 'waiting', $9, now())`,
		hid, userID, t.req.Peer, cleanDisplayText(t.peer.Name, 64), toSub, toKid, []byte(toPub), eff, snap)
	if isUniqueViolation(err) {
		return uuid.Nil, time.Time{}, errHomeLinkBusy
	}
	if err != nil {
		return uuid.Nil, time.Time{}, err
	}
	req := t.req
	req.State, req.Hid, req.At, req.Peers = "scheduled", hid.String(), eff.Unix(), peers
	if err := saveAReq(ctx, req); err != nil {
		return uuid.Nil, time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		redisClient.Del(ctx, aReqKey(req.Peer, req.RID))
		return uuid.Nil, time.Time{}, err
	}
	return hid, eff, nil
}

// addHomeLookupView は承認画面の「増やす」版に出すもの（3.7）。
func addHomeLookupView(c *gin.Context, userID uuid.UUID, t approveTarget) {
	ctx := c.Request.Context()
	msg, err := addHomeApproveProblem(ctx, userID, t)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if msg != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": msg})
		return
	}
	grants := []gin.H{}
	for _, p := range userGrantPeers(ctx, userID, t.self) {
		grants = append(grants, gin.H{"node_id_display": formatNodeID(p.NodeID), "name": p.Name, "same_as_destination": p.NodeID == t.req.Peer})
	}
	c.JSON(http.StatusOK, gin.H{
		"purpose":         "add_home",
		"node_id":         t.peer.NodeID,
		"node_id_display": t.peer.NodeIDDisplay,
		"name":            t.peer.Name,
		"requested_at":    t.req.Created,
		"already_granted": false,
		"reauth_required": true, // 増やすは必ず確かめ直す
		"grants":          grants,
		"delay_hours":     int(moveDelay / time.Hour),
		"confirm_word":    homeConfirmWord,
	})
}

// ---- 鯖どうしの口：GET /aurora/v1/peer/login/homes/{hid} ----

// peerHomeStatus は組の相手に、この鯖の行の状態と証明を返す（3.6）。組の相手の鯖からでなければ 404。
// 鯖A（approver）の行を聞かれたら、鯖C が予約を受け取った印（acked_at）を書く。
func peerHomeStatus(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	raw := r.PathValue("hid")
	hid, err := uuid.Parse(raw)
	if err != nil || !uuidRe.MatchString(raw) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	var (
		id                  int64
		userID              uuid.UUID
		role, state, myCert string
		leftCert            string
		eff                 *time.Time
		isAdmin             *bool
		status, provider    *string
	)
	err = dbAuth.QueryRow(ctx, `SELECT l.id, l.user_id, l.role, l.state, l.my_cert, l.left_cert, l.effective_at, u.is_admin, u.status, u.provider
		FROM auth_aurora_home_links l LEFT JOIN users u ON u.id = l.user_id
		WHERE l.hid = $1 AND l.peer_node_id = $2`, hid, peer).
		Scan(&id, &userID, &role, &state, &myCert, &leftCert, &eff, &isAdmin, &status, &provider)
	if errors.Is(err, pgx.ErrNoRows) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	resp := gin.H{}
	switch {
	case state == "waiting" || (state == "done" && myCert == ""):
		if role == "approver" {
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET acked_at = now() WHERE id = $1 AND acked_at IS NULL", id)
		}
		resp["state"] = "waiting"
		if eff != nil {
			resp["at"] = eff.Unix()
		}
	case state == "done":
		// 証明を渡した印を、failed にするのと競り合わない形で書く（渡したあとは failed にしない）
		var cert string
		if err := dbAuth.QueryRow(ctx, `UPDATE auth_aurora_home_links SET cert_given_at = COALESCE(cert_given_at, now())
			WHERE id = $1 AND state = 'done' AND my_cert <> '' RETURNING my_cert`, id).Scan(&cert); err != nil {
			peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		resp["state"], resp["cert"] = "done", cert
	case state == "left" && leftCert != "":
		resp["state"], resp["left_cert"] = "left", leftCert
		if myCert != "" {
			resp["cert"] = myCert
		}
	case state == "peer_left" || state == "ended":
		resp["state"] = "ended"
		if state == "peer_left" {
			resp["peer_left"] = true // 聞いてきた鯖が外したと記録している（向こうがバックアップから戻ったなら、外し直してもらう。6.2）
		}
		if myCert != "" {
			resp["cert"] = myCert
		}
	case state == "failed":
		resp["state"] = "failed"
	default:
		resp["state"] = "cancelled"
	}
	// 許可している鯖は、組に入っているあいだ（waiting・done）だけ返す（取り消した・終わった相手には見せない）
	if state == "waiting" || state == "done" {
		lp, _ := auroraLoginPeers(ctx)
		if peers := userGrantPeers(ctx, userID, lp); len(peers) > 0 {
			resp["peers"] = peers
		}
	}
	switch {
	case isAdmin == nil || status == nil || provider == nil || *status == "deleted_data":
		resp["account"] = "gone"
	case homeEligible(*isAdmin, *status) != "" || *provider == "aurora":
		resp["account"] = "revoked"
	}
	peerJSON(w, http.StatusOK, resp)
}

// ---- 見回り（1 分ごと。runAuroraMoves に乗せる） ----

// runHomeLinks は、要求中の行（鯖C）を鯖A に聞き、予約中・組の行を相手に聞いて、決まる時刻を過ぎたものに署名する。
func runHomeLinks(ctx context.Context) {
	if !aurora.homeCapable() {
		return
	}
	rows, err := dbAuth.Query(ctx, `SELECT id FROM auth_aurora_home_links
		WHERE state = 'requested'
		   OR (state = 'waiting' AND effective_at <= now() AND (sign_after IS NULL OR sign_after <= now()))
		   OR (state = 'waiting' AND (last_try_at IS NULL OR last_try_at < now() - $1::interval))
		   OR (state = 'done' AND peer_cert = '' AND (last_try_at IS NULL OR last_try_at < now() -
		         CASE WHEN effective_at > now() - interval '1 day' THEN interval '5 minutes' ELSE $1::interval END))
		   OR (state = 'done' AND (last_try_at IS NULL OR last_try_at < now() - $1::interval))
		ORDER BY id LIMIT 100`,
		fmt.Sprintf("%d seconds", int(homeCheckEvery.Seconds())))
	if err != nil {
		log.Printf("WARN: aurora home links: %v", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	// 同じ相手には 1 回の見回りで homePerPeerRun 件まで（相手の edge の回数制限に当てない。残りは次の分に。PR #48 見直し L-3）
	perPeer := map[string]int{}
	for _, id := range ids {
		l, err := loadHomeLink(ctx, dbAuth, id)
		if err != nil || l == nil {
			continue
		}
		if perPeer[l.PeerNode] >= homePerPeerRun {
			continue
		}
		perPeer[l.PeerNode]++
		if l.State == "requested" {
			pollHomeRequest(ctx, l)
			continue
		}
		processHomeLink(ctx, l, time.Now())
	}
}

// peerHomeAnswer は相手の homes/{hid} の答え。reached は相手の鯖から答えが来た（404 も含む）。
type peerHomeAnswer struct {
	reached  bool
	notFound bool
	State    string          `json:"state"`
	At       int64           `json:"at"`
	Cert     string          `json:"cert"`
	LeftCert string          `json:"left_cert"`
	Peers    []movePeerEntry `json:"peers"`
	Account  string          `json:"account"`
	// PeerLeft：相手の行は peer_left（相手は「こちらが外した」と記録している。こちらをバックアップから戻したときなど。6.2）
	PeerLeft bool `json:"peer_left"`
	limited  bool // 相手の edge の回数制限（429）に当たった
}

// askPeerHome は相手の homes/{hid} を聞き、答えを行に書く（last_try_at・peer_state・peers・account・last_ok_at）。
func askPeerHome(ctx context.Context, l *homeLink) peerHomeAnswer {
	var a peerHomeAnswer
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET last_try_at = now() WHERE id = $1", l.ID)
	if l.Hid == nil {
		return a
	}
	st, data, err := auroraCore(ctx, http.MethodGet, l.PeerNode+"/homes/"+l.Hid.String(), nil)
	if err != nil {
		return a
	}
	switch st {
	case http.StatusTooManyRequests:
		// 回数制限：届かないとは扱わず、次の分の見回りでもう一度聞く（PR #48 見直し L-3）
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET last_try_at = now() - $2::interval WHERE id = $1", l.ID,
			fmt.Sprintf("%d seconds", int((homeCheckEvery-time.Minute).Seconds())))
		a.limited = true
		return a
	case http.StatusOK:
		if json.Unmarshal(data, &a) != nil || a.State == "" {
			return peerHomeAnswer{}
		}
		a.reached = true
	case http.StatusNotFound:
		if coreErrorCode(data) != "not_found" {
			return a // edge の 404（相手につながっていない）は、届かないと同じ
		}
		a.reached, a.notFound, a.State = true, true, "not_found"
	default:
		return a
	}
	account := ""
	if a.Account == "gone" || a.Account == "revoked" {
		account = a.Account
	}
	if a.notFound {
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET peer_state = 'not_found', last_ok_at = now() WHERE id = $1", l.ID)
		return a
	}
	if a.State == "left" || a.State == "ended" {
		// 相手が外した・終えた：相手の許可はもう終わっているので、控え（前の組のころ許可していた鯖）は替えない（5.1 の入り直しの勧め）。
		// 相手が「こちらが外した」と記録している（peer_left）なら you_left（こちらは外し直せる。PR #48 見直し L-1）
		ps := a.State
		if a.State == "ended" && a.PeerLeft {
			ps = "you_left"
		}
		_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET peer_state = $2, peer_account = $3, last_ok_at = now() WHERE id = $1`, l.ID, ps, account)
		return a
	}
	snap, _ := json.Marshal(cleanMovePeers(a.Peers))
	_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET peer_state = $2, peer_account = $3, peers_snapshot = $4, peers_at = now(), last_ok_at = now()
		WHERE id = $1`, l.ID, a.State, account, snap)
	return a
}

// processHomeLink は 1 つの行を進める：相手に聞き、取り消し・署名・相手の証明の受け取りをする（3.6）。
// done の行では、相手の答えを返す（ほかは空）。
func processHomeLink(ctx context.Context, l *homeLink, now time.Time) peerHomeAnswer {
	switch l.State {
	case "waiting":
	case "done":
		a := askPeerHome(ctx, l)
		if a.limited {
			return a
		}
		if !l.paired() {
			receivePeerCert(ctx, l, a, now)
		}
		// 相手が外した・終えた（H5。5.1・6.2）
		receivePeerLeave(ctx, l, a)
		return a
	default:
		return peerHomeAnswer{}
	}
	due := l.EffectiveAt != nil && !l.EffectiveAt.After(now)
	if !due {
		a := askPeerHome(ctx, l)
		if a.reached && (a.State == "cancelled" || a.State == "failed") {
			cancelHomeLinkByPeer(ctx, l, a.State)
		}
		return a
	}
	if l.SignAfter != nil && l.SignAfter.After(now) {
		return peerHomeAnswer{}
	}
	finalizeHomeLink(ctx, l, now)
	return peerHomeAnswer{}
}

// cancelHomeLinkByPeer は相手が取り消した（failed もここ）ので自分も取り消す（24 時間の間隔には数えない）。
func cancelHomeLinkByPeer(ctx context.Context, l *homeLink, peerState string) {
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'cancelled', cancelled_at = now(), cancelled_by = 'peer', my_cert = ''
		WHERE id = $1 AND (state = 'waiting' OR (state = 'done' AND peer_cert = ''))`, l.ID)
	if err == nil && tag.RowsAffected() == 1 {
		auroraAudit(context.WithoutCancel(ctx), "home_add_cancelled", l.PeerNode, &l.UserID, fmt.Sprintf("link %d by peer (%s)", l.ID, peerState))
	}
}

// cancelHomeLinkBySystem は決めずに取り消す（24 時間の間隔には数えない）。
func cancelHomeLinkBySystem(ctx context.Context, l *homeLink, why string) {
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'cancelled', cancelled_at = now(), cancelled_by = 'system', my_cert = ''
		WHERE id = $1 AND state = 'waiting'`, l.ID)
	if err == nil && tag.RowsAffected() == 1 {
		auroraAudit(context.WithoutCancel(ctx), "home_add_cancelled", l.PeerNode, &l.UserID, fmt.Sprintf("link %d by system (%s)", l.ID, why))
	}
}

// postponeHomeLink は署名を延ばす（相手に届かない・相手がまだ署名していない）。延ばしたまま 30 日たったら failed。
func postponeHomeLink(ctx context.Context, l *homeLink, now time.Time, wait time.Duration, why string) {
	if l.EffectiveAt != nil && now.Sub(*l.EffectiveAt) > homeGiveUp {
		tag, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET state = 'failed', my_cert = '' WHERE id = $1 AND state = 'waiting'", l.ID)
		if err == nil && tag.RowsAffected() == 1 {
			auroraAudit(context.WithoutCancel(ctx), "home_add_failed", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: %s for 30 days", l.ID, why))
		}
		return
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET sign_after = $2 WHERE id = $1 AND state = 'waiting'", l.ID, now.Add(wait))
}

// homeLinkEligibleNow は、決まる時刻にこの人のアカウントがまだ増やせるか（消えた・止まった・管理者になった・引っ越しと重なった。7.5）。
func homeLinkEligibleNow(ctx context.Context, q singleRowQuerier, l *homeLink) (string, error) {
	if msg, err := homeAccountProblem(ctx, q, l.UserID); err != nil || msg != "" {
		return "account not eligible", err
	}
	out, err := loadMoveOut(ctx, q, l.UserID)
	if err != nil {
		return "", err
	}
	if out.MovedTo != "" || out.Waiting != nil {
		return "moved or moving", nil
	}
	if l.Role == "starter" {
		var n int
		if err := q.QueryRow(ctx, "SELECT count(*) FROM auth_aurora_moves_in WHERE user_id = $1 AND state IN ('waiting', 'done')", l.UserID).Scan(&n); err != nil {
			return "", err
		}
		if n > 0 {
			return "the account received a move", nil
		}
	}
	return "", nil
}

// pinnedPeerKey は相手の今の控えた鍵（変わった鍵 pending は使わない）。控えが無ければ行に控えた鍵。
func pinnedPeerKey(ctx context.Context, l *homeLink) (string, ed25519.PublicKey) {
	var kid string
	var pub []byte
	if err := dbAuth.QueryRow(ctx, "SELECT kid, pub FROM auth_aurora_peer_keys WHERE node_id = $1", l.PeerNode).Scan(&kid, &pub); err != nil {
		return l.PeerKid, l.PeerPub
	}
	return kid, pub
}

// checkPeerAddCert は相手の足す証明を、控えた鍵で確かめる（この組・この鯖のこの人あて）。
func checkPeerAddCert(ctx context.Context, l *homeLink, cert, self string) (homeCert, error) {
	kid, pub := pinnedPeerKey(ctx, l)
	hc, err := verifyHomeCert(cert, l.PeerNode, kid, pub)
	if err != nil {
		return hc, err
	}
	peerSub := ""
	if l.PeerSub != nil {
		peerSub = l.PeerSub.String()
	}
	var eff int64
	if l.EffectiveAt != nil {
		eff = l.EffectiveAt.Unix()
	}
	return hc, expectAddCert(hc, l.Hid.String(), self, kidOf(aurora.pub()), l.UserID.String(), peerSub, eff)
}

// finalizeHomeLink は決まる時刻を過ぎた予約に署名する（3.6 の「決まるとき」）。
func finalizeHomeLink(ctx context.Context, l *homeLink, now time.Time) {
	if l.Hid == nil || l.EffectiveAt == nil {
		return
	}
	if why, err := homeLinkEligibleNow(ctx, dbAuth, l); err != nil {
		return
	} else if why != "" {
		cancelHomeLinkBySystem(ctx, l, why)
		return
	}
	if l.Role == "approver" && l.AckedAt == nil {
		// 鯖C が予約を受け取っていない（hid を知らない）：決めずに取り消す（3.6。引っ越しの M-2 と同じ）
		cancelHomeLinkBySystem(ctx, l, "the peer never confirmed the pair")
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return // 自分のノード ID が分からない。次の見回りで
	}
	// 署名する前に相手に聞く（相手が取り消していれば署名しない。届かなければ延ばす）
	a := askPeerHome(ctx, l)
	if a.limited {
		postponeHomeLink(ctx, l, now, time.Minute, "the peer is busy")
		return
	}
	if !a.reached || a.notFound {
		postponeHomeLink(ctx, l, now, homeCheckEvery, "the peer is unreachable")
		return
	}
	var peerCert string
	var peerSub *uuid.UUID
	switch a.State {
	case "cancelled", "failed", "left", "ended":
		cancelHomeLinkByPeer(ctx, l, a.State)
		return
	case "waiting":
		if l.Role == "starter" {
			// 鯖A がまだ署名していない（鯖A の見回り待ち）。鯖C は鯖A の証明を受け取ってから署名する
			postponeHomeLink(ctx, l, now, time.Minute, "the peer has not signed")
			return
		}
	case "done":
		hc, err := checkPeerAddCert(ctx, l, a.Cert, lp.Self)
		if err != nil {
			log.Printf("WARN: aurora home link %d: rejected the certificate from %s: %v", l.ID, l.PeerNode, err)
			auroraAudit(ctx, "home_rejected", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: %v", l.ID, err))
			postponeHomeLink(ctx, l, now, homeCheckEvery, "the peer certificate is not valid")
			return
		}
		peerCert = a.Cert
		s, _ := uuid.Parse(hc.Sub)
		peerSub = &s
	default:
		postponeHomeLink(ctx, l, now, homeCheckEvery, "unknown answer")
		return
	}
	if l.PeerSub != nil {
		peerSub = l.PeerSub
	}
	if peerSub == nil {
		postponeHomeLink(ctx, l, now, time.Minute, "the peer account is not known yet")
		return
	}
	peerKid, peerPub := pinnedPeerKey(ctx, l)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 行を取り直して、もう一度確かめる（同時の取り消し・パスワードの変更と競り合っても、どちらか一方だけ）
	cur, err := scanHomeLink(tx.QueryRow(ctx, "SELECT "+homeLinkCols+" FROM auth_aurora_home_links WHERE id = $1 AND state = 'waiting' FOR UPDATE", l.ID))
	if err != nil || cur == nil {
		return
	}
	if why, err := homeLinkEligibleNow(ctx, tx, cur); err != nil || why != "" {
		return // 次の見回りで取り消す
	}
	cert, err := signHomeCert(aurora.signKey, homeCert{
		Act: "add", Iss: lp.Self, Kid: kidOf(aurora.pub()), Hid: l.Hid.String(), Sub: l.UserID.String(),
		To: l.PeerNode, ToKid: peerKid, ToPub: encodePub(peerPub), ToSub: peerSub.String(), Iat: now.Unix(), Eff: l.EffectiveAt.Unix(),
	})
	if err != nil {
		log.Printf("ERROR: aurora home link %d: sign: %v", l.ID, err)
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'done', done_at = now(), my_cert = $2, peer_cert = $3, peer_user_id = $4,
		  sign_after = NULL, paired_at = CASE WHEN $3 <> '' THEN now() END WHERE id = $1`, l.ID, cert, peerCert, *peerSub); err != nil {
		return
	}
	if err := tx.Commit(ctx); err != nil {
		return
	}
	log.Printf("INFO: aurora home link %d of user %s signed (peer %s)", l.ID, l.UserID, l.PeerNode)
	if peerCert != "" {
		auroraAudit(ctx, "home_added", l.PeerNode, &l.UserID, "pair "+l.Hid.String())
		return
	}
	// 鯖A：鯖C の証明は見回りが聞きに行く（はじめの 1 日は 5 分ごと、そのあと 1 時間ごと）
}

// receivePeerCert は署名したあと、相手の証明を受け取る（3.6 の 3）。相手が取り消していたら自分も取り消す（2 回目 S-1）。
func receivePeerCert(ctx context.Context, l *homeLink, a peerHomeAnswer, now time.Time) {
	giveUp := func(why string) {
		if l.EffectiveAt != nil && now.Sub(*l.EffectiveAt) > homeGiveUp {
			// 証明を一度でも相手に渡していたら failed にしない（相手は組になっているかもしれない。片向きの障害。見直し #46 の L-1）
			tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_home_links SET state = 'failed', my_cert = ''
				WHERE id = $1 AND state = 'done' AND peer_cert = '' AND cert_given_at IS NULL`, l.ID)
			if err == nil && tag.RowsAffected() == 1 {
				auroraAudit(context.WithoutCancel(ctx), "home_add_failed", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: %s for 30 days", l.ID, why))
			}
		}
	}
	if !a.reached || a.notFound {
		giveUp("the peer certificate was not received")
		return
	}
	switch a.State {
	case "cancelled", "failed":
		cancelHomeLinkByPeer(ctx, l, a.State)
		return
	case "done", "left", "ended":
		if a.Cert != "" {
			break
		}
		giveUp("the peer has no certificate")
		return
	default:
		giveUp("the peer has not signed")
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return
	}
	if _, err := checkPeerAddCert(ctx, l, a.Cert, lp.Self); err != nil {
		log.Printf("WARN: aurora home link %d: rejected the certificate from %s: %v", l.ID, l.PeerNode, err)
		auroraAudit(ctx, "home_rejected", l.PeerNode, &l.UserID, fmt.Sprintf("link %d: %v", l.ID, err))
		giveUp("the peer certificate is not valid")
		return
	}
	tag, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_home_links SET peer_cert = $2, paired_at = now() WHERE id = $1 AND state = 'done' AND peer_cert = ''", l.ID, a.Cert)
	if err == nil && tag.RowsAffected() == 1 {
		auroraAudit(ctx, "home_added", l.PeerNode, &l.UserID, "pair "+l.Hid.String())
		log.Printf("INFO: aurora home link %d of user %s: the pair with %s is complete", l.ID, l.UserID, l.PeerNode)
	}
}

// ---- ログインの許可のとき（3.6） ----

// userHomeCerts は、ほかの鯖へのログインの許可に添えるホームの証明：今の組の 2 つと、すぐ前の組（相手が外した・終えた）の 3 つまで。
func userHomeCerts(ctx context.Context, userID uuid.UUID) []string {
	// 外した人は、外した組の証明と自分の外す証明を必ず添える（5.1。外したことをまだ知らない鯖B のため）
	if certs := leaverHomeCerts(ctx, userID); certs != nil {
		return certs
	}
	out := []string{}
	var my, peer string
	if err := dbAuth.QueryRow(ctx, `SELECT my_cert, peer_cert FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'done'
		AND my_cert <> '' AND peer_cert <> ''`, userID).Scan(&my, &peer); err == nil {
		out = append(out, my, peer)
	}
	var left string
	if err := dbAuth.QueryRow(ctx, `SELECT my_cert, peer_cert, left_cert FROM auth_aurora_home_links WHERE user_id = $1 AND state IN ('peer_left', 'ended')
		AND my_cert <> '' AND peer_cert <> '' ORDER BY COALESCE(left_at, done_at) DESC LIMIT 1`, userID).Scan(&my, &peer, &left); err == nil {
		out = append(out, my, peer)
		if left != "" {
			out = append(out, left)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// oldPeerCheck は、組に入っている人が login_multihome を名乗らない（古い版の）鯖B を許可しようとしたときの扱い（3.6・11 章の 10）。
// 古い鯖B は証明を読まないので、ここから入ると別のアカウントになる。相手のホームがその鯖B に許可を出していれば許可させない（block）。
// 出していなければ注意だけ出す（warn）。相手の許可は、届けばその場で聞き直し、届かなければ控え（予約のときと 1 日 1 回）で決める。
func oldPeerCheck(ctx context.Context, userID uuid.UUID, p loginPeer) (block, warn bool, peerName string) {
	if p.RemoteLoginMultiHome && p.RemoteLoginMove {
		return false, false, ""
	}
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil || l == nil || !l.paired() {
		return false, false, ""
	}
	peers := l.Peers
	if a := askPeerHome(ctx, l); a.reached && !a.notFound {
		peers = cleanMovePeers(a.Peers)
	}
	if slices.ContainsFunc(peers, func(e movePeerEntry) bool { return e.NodeID == p.NodeID }) {
		return true, true, nameOr(l.PeerName, l.PeerNode)
	}
	return false, true, nameOr(l.PeerName, l.PeerNode)
}

// oldPeerBlockText は古い鯖B を許可させないときの文（3.6）。
func oldPeerBlockText(peerName string) string {
	return fmt.Sprintf("この鯖は古い版のため、ここから入ると、%s から入っているアカウントとは別のアカウントになります。"+
		"%s から許可を出しているので、ここからは許可できません。%s から入ってください。", peerName, peerName, peerName)
}

// grantHomeInfo は許可の確かめ（peerGrantStatus）に足す、増やす予約の知らせ（3.6。引っ越しの moving と同時には出さない）。
func grantHomeInfo(ctx context.Context, userID uuid.UUID) gin.H {
	var name, node string
	var at *time.Time
	if err := dbAuth.QueryRow(ctx, `SELECT peer_name, peer_node_id, effective_at FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'waiting'`,
		userID).Scan(&name, &node, &at); err != nil || at == nil {
		return nil
	}
	return gin.H{"to_name": nameOr(name, node), "at": at.Unix()}
}

// homeLinkNotices は /api/auth/me に足す、この鯖（鯖A・鯖C）の増やす予約・組の知らせ（3.7 の帯）。
func homeLinkNotices(ctx context.Context, userID uuid.UUID, out gin.H) {
	l, err := activeHomeLink(ctx, dbAuth, userID)
	if err != nil || l == nil {
		return
	}
	switch {
	case l.State == "waiting" && l.EffectiveAt != nil:
		out["adding_home"] = gin.H{"peer_name": nameOr(l.PeerName, l.PeerNode), "effective_at": l.EffectiveAt.Unix(),
			"acked": l.Role != "approver" || l.AckedAt != nil}
	case l.paired():
		var shown bool
		if err := dbAuth.QueryRow(ctx, "SELECT notice_shown FROM auth_aurora_home_links WHERE id = $1", l.ID).Scan(&shown); err == nil && !shown {
			out["home_added"] = gin.H{"peer_name": nameOr(l.PeerName, l.PeerNode)}
		}
	}
}

// ---- 管理者 ----

// adminHomeLinksHandler: GET /api/auth/admin/aurora/home-links → この鯖の増やす予約と組（予約中を先に、新しい順 200 件）
func adminHomeLinksHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	rows, err := dbAuth.Query(ctx, `SELECT l.id, l.user_id, COALESCE(u.username, ''), l.role, l.peer_node_id, l.peer_name, l.requested_at, l.effective_at,
		  l.state, l.cancelled_at, COALESCE(l.cancelled_by, ''), l.done_at, l.paired_at, l.acked_at, l.peer_state
		FROM auth_aurora_home_links l LEFT JOIN users u ON u.id = l.user_id
		WHERE l.state <> 'expired'
		ORDER BY (l.state = 'waiting') DESC, l.requested_at DESC LIMIT 200`)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	out := []gin.H{}
	for rows.Next() {
		var (
			id                                    int64
			user                                  uuid.UUID
			name, role, node, peerName, state, by string
			peerState                             string
			requested                             time.Time
			eff, cancelled, done, paired, acked   *time.Time
		)
		if err := rows.Scan(&id, &user, &name, &role, &node, &peerName, &requested, &eff, &state, &cancelled, &by, &done, &paired, &acked, &peerState); err != nil {
			break
		}
		out = append(out, gin.H{"id": id, "user_id": user.String(), "username": name, "role": role, "peer_name": nameOr(peerName, node),
			"peer_node_id_display": formatNodeID(node), "requested_at": requested.Unix(), "effective_at": unixOrNil(eff), "state": state,
			"cancelled_at": unixOrNil(cancelled), "cancelled_by": by, "done_at": unixOrNil(done), "paired_at": unixOrNil(paired),
			"acked": role != "approver" || acked != nil, "peer_state": peerState})
	}
	c.JSON(http.StatusOK, gin.H{"links": out, "delay_hours": int(moveDelay / time.Hour)})
}

// adminCancelHomeLinkHandler: POST /api/auth/admin/aurora/home-links/:id/cancel（本人から連絡を受けた管理者が取り消す）
func adminCancelHomeLinkHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	var id int64
	if _, err := fmt.Sscan(c.Param("id"), &id); err != nil || id <= 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	if cancelHomeLinks(c.Request.Context(), "id = $1", "admin", id) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "取り消せる予約はありません（もう決まったか、取り消してあります）。"})
		return
	}
	c.Status(http.StatusNoContent)
}
