package main

// 同じ人のアカウントが 2 つ以上あるとき（Docs/AuroraLoginMove.md 4.9 の 4・8 章の 9。M4）：鯖B（ログインを受ける側）。
//
//   - 引っ越し証明の鎖の引っ越し元のアカウント X が鯖B にあり、今のホーム鯖のアカウント Y (鯖C, to_sub) もある、
//     または X が 2 つ以上ある（そのときは Y を新しく作る）とき、Y で入ったあとに本人に選ばせる（auth_aurora_choices）。
//   - X を選ぶと X を鯖C に付け替え（4.8 と同じ applyRelink）、Y と選ばなかった X を superseded にする。
//     Y を選ぶと X を superseded にする。superseded：users.status = 'suspended'、provider_id・email = 'superseded:<id>'、
//     home_state = 'superseded'。作品は残る。止めた Y の行は (鯖C, to_sub) を空けるためホームを印（superseded:<id>）にし、
//     元のホームは auth_aurora_supersedes に残す。
//   - 選べるのは 1 回だけ。やり直しは鯖B の管理者：「付け替えを戻す」（6.5。その mid はもう使わない）と「選び直させる」（mid は使えるまま）。
//
// users は ALTER しない（行の UPDATE だけ）。

import (
	"context"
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

const choiceSchemaSQL = `
-- 鯖B：本人に選ばせる、同じ人のアカウント（user_id は入っているアカウント Y。candidates は引っ越し元のアカウント X）
CREATE TABLE IF NOT EXISTS auth_aurora_choices (
    user_id      UUID PRIMARY KEY,
    home_node_id TEXT NOT NULL,
    home_user_id UUID NOT NULL,
    home_name    TEXT NOT NULL DEFAULT '',
    candidates   UUID[] NOT NULL,
    chain        TEXT[] NOT NULL,
    deferred_sid UUID,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 鯖B：選んだ結果（戻す・選び直させるときに使う）。消さない
CREATE TABLE IF NOT EXISTS auth_aurora_choice_results (
    id           BIGSERIAL PRIMARY KEY,
    user_id      UUID NOT NULL,
    kept_user_id UUID NOT NULL,
    candidates   UUID[] NOT NULL,
    home_node_id TEXT NOT NULL,
    home_user_id UUID NOT NULL,
    home_name    TEXT NOT NULL DEFAULT '',
    chain        TEXT[] NOT NULL,
    relink_id    BIGINT,
    at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    undone_at    TIMESTAMPTZ,
    undone_kind  TEXT,
    undone_by    UUID
);
-- 鯖B：選ばなかったアカウント（元のホームと users の値。戻すときに使う）
CREATE TABLE IF NOT EXISTS auth_aurora_supersedes (
    id              BIGSERIAL PRIMARY KEY,
    user_id         UUID NOT NULL,
    result_id       BIGINT NOT NULL,
    kept_user_id    UUID NOT NULL,
    home_node_id    TEXT NOT NULL,
    home_user_id    UUID NOT NULL,
    home_name       TEXT NOT NULL DEFAULT '',
    old_provider_id TEXT NOT NULL,
    old_status      TEXT NOT NULL,
    at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    undone_at       TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS auth_aurora_supersedes_active_idx ON auth_aurora_supersedes (user_id) WHERE undone_at IS NULL;
CREATE INDEX IF NOT EXISTS auth_aurora_supersedes_home_idx ON auth_aurora_supersedes (home_node_id, home_user_id) WHERE undone_at IS NULL;
`

// supersededMsg は選ばなかったアカウントの証明で入ろうとしたときの断り。
const supersededMsg = "このアカウントは、同じ人のもう 1 つのアカウントを使うと選んだため止めています。もう一方のアカウントで入ってください。"

// supersededMark は止めたアカウントの users.provider_id・email と、止めた Y の行のホームの印。
func supersededMark(id uuid.UUID) string { return "superseded:" + id.String() }

// isSupersededMark はホームの印か（ほんとうのノード ID ではない）。
func isSupersededMark(node string) bool { return strings.HasPrefix(node, "superseded:") }

// usableCandidates は付け替えの元になりうるアカウントのうち、選ばせてよいもの（救済した・選ばなかった・止めた・消した・管理者でなく、
// 元の行が外れていない（left・cut でない）。外したホームからの引っ越しでは、そのアカウントを選ばせない。表 M の M-6・PR #44 見直し L-3）。
// 元の行が 2 つ以上あるアカウントは出さない（自動では付け替えない。表 M の M-3・PR #44 再見直し N-1・N-2）。
func usableCandidates(found []relinkCandidate) []uuid.UUID {
	rows := sourceRowsPerAccount(found)
	var out []uuid.UUID
	for _, f := range found {
		if st, _, _ := f.refusal(); st == 0 && f.RowState == "ok" && rows[f.UserID] == 1 {
			out = append(out, f.UserID)
		}
	}
	return out
}

// sourceRowsPerAccount は、鎖の引っ越し元の行の数をアカウントごとに数える。
func sourceRowsPerAccount(found []relinkCandidate) map[uuid.UUID]int {
	n := make(map[uuid.UUID]int, len(found))
	for _, f := range found {
		n[f.UserID]++
	}
	return n
}

// twoSourcesMsg は、同じアカウントに鎖の引っ越し元の行が 2 つ以上あるときの断り（表 M の M-3。PR #44 再見直し N-2）。
const twoSourcesMsg = "このアカウントは、引っ越し元のホームが 2 つあるため、自動ではつなぎ替えられません。この鯖の管理者に、アカウントのつなぎ替えを頼んでください。"

// offerChoice は、入ったアカウント userID に選ばせる（鎖に選べるアカウントがあるときだけ）。前の「あとで」は次のセッションでまた出す。
func offerChoice(ctx context.Context, userID uuid.UUID, v bReq, homeUser uuid.UUID, chain *moveChainResult) {
	if chain == nil || len(chain.offer) == 0 {
		return
	}
	cands := slices.DeleteFunc(slices.Clone(chain.offer), func(x uuid.UUID) bool { return x == userID })
	if len(cands) == 0 {
		return
	}
	_, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_choices (user_id, home_node_id, home_user_id, home_name, candidates, chain)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id) DO UPDATE SET home_node_id = EXCLUDED.home_node_id, home_user_id = EXCLUDED.home_user_id,
		  home_name = EXCLUDED.home_name, candidates = EXCLUDED.candidates, chain = EXCLUDED.chain, updated_at = now()`,
		userID, v.Home, homeUser, cleanDisplayText(v.HomeName, 64), cands, chain.certs)
	if err != nil {
		log.Printf("WARN: aurora choice: could not record the choice for %s: %v", userID, err)
		return
	}
	auroraAudit(ctx, "choice_offered", v.Home, &userID, fmt.Sprintf("%d other account(s) of the same person", len(cands)))
}

// choiceNotice は /api/auth/me の aurora_move に足す「選んでください」（「あとで」を押したセッションでは出さない）。
func choiceNotice(ctx context.Context, userID uuid.UUID, sid uuid.UUID) gin.H {
	var n int
	var deferred *uuid.UUID
	var home string
	var chain []string
	var cands []uuid.UUID
	if err := dbAuth.QueryRow(ctx, "SELECT cardinality(candidates), deferred_sid, home_node_id, chain, candidates FROM auth_aurora_choices WHERE user_id = $1", userID).
		Scan(&n, &deferred, &home, &chain, &cands); err != nil {
		return nil
	}
	if deferred != nil && sid != uuid.Nil && *deferred == sid {
		return nil
	}
	// 鎖の鯖を止めているあいだは選べない（選ぶと 403）ので、帯も出さない（見直し L-2）。
	// 見る範囲は選ぶとき（resolveChoice）と同じ：今のホームと、候補の元の行から後ろの鯖（2 回目の見直し L-1）
	nodes := []string{home}
	hops := parseMoveHops(chain)
	rows, err := dbAuth.Query(ctx, "SELECT home_node_id, home_user_id FROM auth_aurora_account_homes WHERE user_id = ANY($1)", cands)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var node string
		var sub uuid.UUID
		if rows.Scan(&node, &sub) == nil {
			nodes = append(nodes, moveNodesFrom(hops, node, sub.String())...)
		}
	}
	rows.Close()
	if blocked, err := blockedHomes(ctx, dbAuth, nodes); err != nil || len(blocked) > 0 {
		return nil
	}
	return gin.H{"count": n}
}

// meMoveNotices は /api/auth/me の aurora_move（引っ越しの知らせと、選んでください）。
func meMoveNotices(c *gin.Context, userID uuid.UUID, provider string) gin.H {
	ctx := c.Request.Context()
	out := moveNotices(ctx, userID, provider)
	if provider == "aurora" {
		sid, _ := currentSessionID(c)
		if n := choiceNotice(ctx, userID, sid); n != nil {
			out["choice"] = n
		}
	}
	return out
}

// choiceAccountView は選ぶ画面に出すアカウント 1 つ。
func choiceAccountView(ctx context.Context, q singleRowQuerier, id uuid.UUID) (gin.H, bool) {
	var name, homeNode, homeName string
	var created, last time.Time
	err := q.QueryRow(ctx, `SELECT COALESCE(u.username, ''), COALESCE(h.home_node_id, ''), COALESCE(h.home_name, ''), u.created_at, a.last_login_at
		FROM auth_aurora_accounts a JOIN users u ON u.id = a.user_id
		LEFT JOIN LATERAL (SELECT home_node_id, home_name FROM auth_aurora_account_homes WHERE user_id = a.user_id ORDER BY display DESC, added_at LIMIT 1) h ON TRUE
		WHERE a.user_id = $1`, id).Scan(&name, &homeNode, &homeName, &created, &last)
	if err != nil {
		return nil, false
	}
	return gin.H{"id": id.String(), "username": name, "home_name": homeName, "home_node_id_display": formatNodeID(homeNode),
		"created_at": created.Unix(), "last_login_at": last.Unix()}, true
}

// choiceGetHandler: GET /api/auth/aurora/choice → {current, others[]}（選ぶものが無ければ 404）
func choiceGetHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	var cands []uuid.UUID
	if err := dbAuth.QueryRow(ctx, "SELECT candidates FROM auth_aurora_choices WHERE user_id = $1", userID).Scan(&cands); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "選ぶものはありません。"})
		return
	}
	cur, ok := choiceAccountView(ctx, dbAuth, userID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "選ぶものはありません。"})
		return
	}
	others := []gin.H{}
	for _, id := range cands {
		if v, ok := choiceAccountView(ctx, dbAuth, id); ok {
			others = append(others, v)
		}
	}
	c.JSON(http.StatusOK, gin.H{"current": cur, "others": others})
}

// choiceLaterHandler: POST /api/auth/aurora/choice/later（このセッションのあいだは聞かない。次のログインでまた聞く）
func choiceLaterHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	sid, _ := currentSessionID(c)
	_, _ = dbAuth.Exec(c.Request.Context(), "UPDATE auth_aurora_choices SET deferred_sid = $2 WHERE user_id = $1", userID, sid)
	c.Status(http.StatusNoContent)
}

// choicePostHandler: POST /api/auth/aurora/choice {keep}
// keep が今のアカウントなら、ほかを止める。ほかのアカウントなら、それを今のホーム鯖に付け替えて、新しいセッション（token）を返す。
func choicePostHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	var body struct {
		Keep string `json:"keep"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "使うアカウントを選んでください。"})
		return
	}
	keep, err := uuid.Parse(body.Keep)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "使うアカウントを選んでください。"})
		return
	}
	sid, _ := currentSessionID(c)
	res, err := resolveChoice(ctx, userID, keep, sid)
	if err != nil {
		var ae *assertionRefusal
		if errors.As(err, &ae) {
			c.JSON(ae.status, gin.H{"error": ae.msg})
			return
		}
		log.Printf("ERROR: aurora choice for %s: %v", userID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if res.keep == userID {
		c.JSON(http.StatusOK, gin.H{"state": "done", "kept": keep.String()})
		return
	}
	// 付け替えたアカウントで入り直す（今のセッションは消えている）
	token, _, err := issueTokens(c, res.user)
	if err != nil {
		log.Printf("ERROR: aurora choice: issue session for %s: %v", keep, err)
		c.JSON(http.StatusOK, gin.H{"state": "done", "kept": keep.String(), "relogin": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{"state": "done", "kept": keep.String(), "token": token})
}

type choiceRow struct {
	home       string
	homeSub    uuid.UUID
	homeName   string
	candidates []uuid.UUID
	chain      []string
}

type choiceOutcome struct {
	keep uuid.UUID
	user sessionUser // keep が付け替えたアカウントのとき、入り直すセッション
}

// lockAccounts は ids のアカウント（auth_aurora_accounts と users）を FOR UPDATE で取り、そのあとホームの行も FOR UPDATE で取る
// （ロックの順はいつもアカウント → ホームの行。issueTokens と同じ）。アカウントごとに、表示のホームの行で埋めた relinkCandidate を返す
// （ホームの行が無いアカウントは HomeNode が空）。全部の行は lockedAccounts.rows。
type lockedAccounts map[uuid.UUID]relinkCandidate

func lockAccounts(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (lockedAccounts, error) {
	out, _, err := lockAccountsRows(ctx, tx, ids)
	return out, err
}

func lockAccountsRows(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (lockedAccounts, map[uuid.UUID][]relinkCandidate, error) {
	rows, err := tx.Query(ctx, `SELECT a.user_id, a.home_state, u.provider, u.status, u.is_admin, u.username, u.created_at
		FROM auth_aurora_accounts a JOIN users u ON u.id = a.user_id WHERE a.user_id = ANY($1) ORDER BY a.user_id FOR UPDATE OF a, u`, ids)
	if err != nil {
		return nil, nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (relinkCandidate, error) {
		var c relinkCandidate
		err := r.Scan(&c.UserID, &c.HomeState, &c.Provider, &c.Status, &c.IsAdmin, &c.Username, &c.Created)
		return c, err
	})
	if err != nil {
		return nil, nil, err
	}
	out := lockedAccounts{}
	for _, r := range list {
		out[r.UserID] = r
	}
	hrows, err := tx.Query(ctx, relinkCandidateSelect+`WHERE h.user_id = ANY($1) ORDER BY h.user_id, h.display DESC, h.added_at, h.home_node_id FOR UPDATE OF h`, ids)
	if err != nil {
		return nil, nil, err
	}
	hl, err := pgx.CollectRows(hrows, func(r pgx.CollectableRow) (relinkCandidate, error) { return scanRelinkCandidate(r) })
	if err != nil {
		return nil, nil, err
	}
	all := map[uuid.UUID][]relinkCandidate{}
	for _, h := range hl {
		if _, ok := out[h.UserID]; !ok {
			continue
		}
		if len(all[h.UserID]) == 0 {
			out[h.UserID] = h
		}
		all[h.UserID] = append(all[h.UserID], h)
	}
	return out, all, nil
}

// rowFor は x のアカウントのホームの行のうち、(node, sub) のもの。
func rowFor(rows []relinkCandidate, node string, sub uuid.UUID) (relinkCandidate, bool) {
	for _, r := range rows {
		if r.HomeNode == node && r.HomeSub == sub {
			return r, true
		}
	}
	return relinkCandidate{}, false
}

var errChoiceChanged = &assertionRefusal{http.StatusConflict, "アカウントの状態が変わったため、いまは選べません。もう一度ログインし直すか、この鯖の管理者に連絡してください。"}

// resolveChoice は本人の選択を当てはめる（1 つのトランザクション）。鎖は今の控えた鍵でもう一度確かめる。
func resolveChoice(ctx context.Context, userID, keep, sid uuid.UUID) (choiceOutcome, error) {
	var out choiceOutcome
	keys, err := loadPinnedKeys(ctx)
	if err != nil {
		return out, err
	}
	// 付け替えるときに入り直すセッションの許可（今のセッションの、今のホーム鯖の許可）
	var gid uuid.UUID
	var sessHome string
	if keep != userID {
		if err := dbAuth.QueryRow(ctx, "SELECT grant_id, home_node_id FROM auth_aurora_sessions WHERE session_id = $1 AND user_id = $2", sid, userID).
			Scan(&gid, &sessHome); err != nil {
			return out, &assertionRefusal{http.StatusConflict, "ホーム鯖からログインし直してから選んでください。"}
		}
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 「まとめて止める」と順に並べる（付け替えと同じ）
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", homeBlocksLock); err != nil {
		return out, err
	}
	var ch choiceRow
	err = tx.QueryRow(ctx, "SELECT home_node_id, home_user_id, home_name, candidates, chain FROM auth_aurora_choices WHERE user_id = $1 FOR UPDATE", userID).
		Scan(&ch.home, &ch.homeSub, &ch.homeName, &ch.candidates, &ch.chain)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, &assertionRefusal{http.StatusNotFound, "選ぶものはありません。"}
	}
	if err != nil {
		return out, err
	}
	if keep != userID && !slices.Contains(ch.candidates, keep) {
		return out, &assertionRefusal{http.StatusBadRequest, "そのアカウントは選べません。"}
	}
	if keep != userID && sessHome != ch.home {
		return out, &assertionRefusal{http.StatusConflict, "ホーム鯖からログインし直してから選んでください。"}
	}
	// 鎖をもう一度確かめる（鍵を替えた・付け替えを戻した mid があれば選ばせない）
	homeKey, ok := keys[ch.home]
	if !ok {
		return out, errChoiceChanged
	}
	res, err := verifyMoveChain(ch.chain, ch.home, ch.homeSub.String(), homeKey.Kid, keys, time.Now())
	if err != nil {
		auroraAudit(ctx, "move_rejected", ch.home, &userID, "choice: "+err.Error())
		return out, errChoiceChanged
	}
	accts, accRows, err := lockAccountsRows(ctx, tx, append([]uuid.UUID{userID}, ch.candidates...))
	if err != nil {
		return out, err
	}
	// 戻した mid は、アカウントのロックを取ったあとに tx の中で見る（見直し L-1）
	if undone, err := chainHasUndoneMove(ctx, tx, res.Links); err != nil {
		return out, err
	} else if undone {
		return out, errChoiceChanged
	}
	// 今のアカウント Y は、今もそのホーム（鯖C, to_sub）の行を ok で持っている
	cur, ok := rowFor(accRows[userID], ch.home, ch.homeSub)
	if !ok || cur.RowState != "ok" {
		return out, errChoiceChanged
	}
	if st, msg, _ := cur.refusal(); st != 0 {
		return out, &assertionRefusal{st, msg}
	}
	// 選べるもの：今も鎖の引っ越し元の行（ok）を持ち、止めていない。x の HomeNode などは、その元の行にする
	hops := parseMoveHops(ch.chain)
	// 鎖の引っ越し元の行が 2 つ以上あるアカウントは選ばせない（付け替えると片方だけが替わる。表 M の M-3・PR #44 再見直し N-1・N-2）。
	// 候補はアカウントごとに 1 つ
	var usable []relinkCandidate
	for _, id := range ch.candidates {
		if slices.ContainsFunc(usable, func(x relinkCandidate) bool { return x.UserID == id }) {
			continue
		}
		var x relinkCandidate
		found := 0
		for _, r := range accRows[id] {
			if slices.Contains(res.Sources, [2]string{r.HomeNode, r.HomeSub.String()}) {
				found++
				x = r
			}
		}
		if found != 1 || x.RowState != "ok" {
			continue
		}
		if st, _, _ := x.refusal(); st != 0 {
			continue
		}
		usable = append(usable, x)
	}
	_ = accts
	if len(usable) == 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_choices WHERE user_id = $1", userID); err != nil {
			return out, err
		}
		if err := tx.Commit(ctx); err != nil {
			return out, err
		}
		return out, &assertionRefusal{http.StatusConflict, "選べるアカウントがもうありません。このまま今のアカウントを使ってください。"}
	}
	if keep != userID && !slices.ContainsFunc(usable, func(x relinkCandidate) bool { return x.UserID == keep }) {
		return out, errChoiceChanged
	}
	// 鎖に止めた鯖があれば、どちらも選ばせない（4.8 と同じ。止めた鯖の署名で、この鯖のアカウントを動かさない）
	nodes := []string{ch.home}
	for _, x := range usable {
		nodes = append(nodes, moveNodesFrom(hops, x.HomeNode, x.HomeSub.String())...)
	}
	if blocked, err := blockedHomes(ctx, tx, nodes); err != nil {
		return out, err
	} else if len(blocked) > 0 {
		auroraAudit(ctx, "move_rejected", ch.home, &userID, "choice: the chain contains a blocked server ("+strings.Join(blocked, ", ")+")")
		return out, &assertionRefusal{http.StatusForbidden, "引っ越しの途中に、この鯖で止めている鯖があります。いまは選べません。この鯖の管理者に連絡してください。"}
	}
	candIDs := make([]uuid.UUID, 0, len(usable))
	for _, x := range usable {
		candIDs = append(candIDs, x.UserID)
	}
	var resultID int64
	if err := tx.QueryRow(ctx, `INSERT INTO auth_aurora_choice_results (user_id, kept_user_id, candidates, home_node_id, home_user_id, home_name, chain)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`, userID, keep, candIDs, ch.home, ch.homeSub, ch.homeName, ch.chain).Scan(&resultID); err != nil {
		return out, err
	}
	var revoked []revokedSession
	name := cur.Username.String
	if keep == userID {
		for _, x := range usable {
			r, err := supersedeAccount(ctx, tx, x, resultID, keep)
			if err != nil {
				return out, err
			}
			revoked = append(revoked, r...)
		}
	} else {
		// 先に今のアカウント Y を止めて (鯖C, to_sub) を空け、選んだ X をそこへ付け替える
		r, err := supersedeAccount(ctx, tx, cur, resultID, keep)
		if err != nil {
			return out, err
		}
		revoked = append(revoked, r...)
		mid, err := uuid.Parse(res.lastMid())
		if err != nil {
			return out, err
		}
		var x relinkCandidate
		for _, u := range usable {
			if u.UserID == keep {
				x = u
			}
		}
		if !x.Display {
			name = x.Username.String // 表示のホームでない行を付け替える：表示名は変えない
		}
		// 今のホームでの名前は、ここでは分からない（次のログイン・確かめで控える）
		r, relinkID, err := applyRelink(ctx, tx, x, ch.home, ch.homeSub, ch.homeName, "", name, mid)
		if err != nil {
			return out, err
		}
		revoked = append(revoked, r...)
		if relinkID == 0 {
			return out, errChoiceChanged
		}
		if _, err := tx.Exec(ctx, "UPDATE auth_aurora_choice_results SET relink_id = $2 WHERE id = $1", resultID, relinkID); err != nil {
			return out, err
		}
		for _, o := range usable {
			if o.UserID == keep {
				continue
			}
			r, err := supersedeAccount(ctx, tx, o, resultID, keep)
			if err != nil {
				return out, err
			}
			revoked = append(revoked, r...)
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_choices WHERE user_id = $1", userID); err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, r := range revoked {
		blocklistSession(bg, r.id, r.jti, r.exp)
	}
	out.keep = keep
	for _, x := range usable {
		if x.UserID != keep {
			id := x.UserID
			auroraAudit(bg, "superseded", ch.home, &id, "the same person chose "+keep.String())
		}
	}
	if keep == userID {
		auroraAudit(bg, "account_chosen", ch.home, &userID, fmt.Sprintf("kept the account of the new home; %d other account(s) superseded", len(usable)))
		return out, nil
	}
	auroraAudit(bg, "superseded", ch.home, &userID, "the same person chose "+keep.String())
	var x relinkCandidate
	for _, u := range usable {
		if u.UserID == keep {
			x = u
		}
	}
	if x.Display {
		syncRelinkProfile(bg, keep, name)
	}
	auroraAudit(bg, "account_chosen", ch.home, &keep, "kept the old account")
	auroraAudit(bg, "relinked", ch.home, &keep, fmt.Sprintf("from %s:%s (%s) to %s by choice", x.HomeNode, x.HomeSub, x.Username.String, ch.home))
	var created time.Time
	if x.Created != nil {
		created = *x.Created
	}
	out.user = sessionUser{ID: keep, Username: name, CreatedAt: created, Home: ch.home, HomeSub: ch.homeSub, GrantID: gid}
	return out, nil
}

// supersededHome は止めたアカウントのホームの行（auth_aurora_supersedes.homes の 1 つ。戻すときに入れ直す）。
type supersededHome struct {
	Node     string `json:"node"`
	Sub      string `json:"sub"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Note     string `json:"note"`
	Display  bool   `json:"display"`
	Kid      string `json:"kid,omitempty"`
	Hid      string `json:"hid,omitempty"`
	HidEff   int64  `json:"hid_eff,omitempty"`
	LeftHid  string `json:"left_hid,omitempty"`
	AddedBy  string `json:"added_by,omitempty"`
	AddedVia string `json:"added_via,omitempty"`
}

// supersedeAccount は x を止める（選ばなかったほう）。ホームの行は全部 auth_aurora_supersedes に移して消し、(ノード ID, users.id) を空ける
// （鎖の中に残すと、次の引っ越しで本人が入れなくなる。見直し M-1）。元のホームの古い証明はそこを引いて 403 にする。x のセッションは消す。
// x の HomeNode・HomeSub は記録の代表（表示のホーム。無ければ付け替えの元の行）。
func supersedeAccount(ctx context.Context, tx pgx.Tx, x relinkCandidate, resultID int64, kept uuid.UUID) ([]revokedSession, error) {
	hs, err := loadAccountHomes(ctx, tx, x.UserID, true)
	if err != nil {
		return nil, err
	}
	saved := make([]supersededHome, 0, len(hs))
	repNode, repSub, repName := x.HomeNode, x.HomeSub, x.HomeName
	for _, h := range hs {
		e := supersededHome{Node: h.Node, Sub: h.Sub.String(), Name: h.Name, State: h.State, Note: h.Note, Display: h.Display, Kid: h.Kid,
			HidEff: h.HidEff, AddedBy: h.AddedBy, AddedVia: h.AddedVia}
		if h.Hid != nil {
			e.Hid = h.Hid.String()
		}
		if h.LeftHid != nil {
			e.LeftHid = h.LeftHid.String()
		}
		saved = append(saved, e)
		if h.Display {
			repNode, repSub, repName = h.Node, h.Sub, h.Name
		}
	}
	if repNode == "" {
		return nil, errChoiceChanged
	}
	oldPID, err := auroraProviderID(repNode, repSub.String())
	if err != nil {
		return nil, err
	}
	homesJSON, err := json.Marshal(saved)
	if err != nil {
		return nil, err
	}
	var oldPIDNow string
	if err := tx.QueryRow(ctx, "SELECT COALESCE(provider_id, '') FROM users WHERE id = $1", x.UserID).Scan(&oldPIDNow); err == nil && oldPIDNow != "" {
		oldPID = oldPIDNow
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_supersedes (user_id, result_id, kept_user_id, home_node_id, home_user_id, home_name, old_provider_id, old_status, homes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, x.UserID, resultID, kept, repNode, repSub, repName, oldPID, x.Status.String, homesJSON); err != nil {
		return nil, err
	}
	mark := supersededMark(x.UserID)
	tag, err := tx.Exec(ctx, `UPDATE users SET status = 'suspended', provider_id = $2, email = $2
		WHERE id = $1 AND provider = 'aurora' AND is_admin = FALSE`, x.UserID, mark)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, errChoiceChanged
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_accounts SET home_state = 'superseded' WHERE user_id = $1`, x.UserID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM auth_aurora_account_homes WHERE user_id = $1`, x.UserID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_choices WHERE user_id = $1", x.UserID); err != nil {
		return nil, err
	}
	revoked, err := deleteSessions(ctx, tx, "user_id = $1", x.UserID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_sessions WHERE user_id = $1", x.UserID); err != nil {
		return nil, err
	}
	return revoked, nil
}

// restoreSuperseded は止めたアカウントを元に戻す（ホームの行・users の値・状態）。元のホームがほかのアカウントに使われていれば 409。
func restoreSuperseded(ctx context.Context, tx pgx.Tx, resultID int64) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT id, user_id, home_node_id, home_user_id, home_name, old_provider_id, old_status, homes FROM auth_aurora_supersedes
		WHERE result_id = $1 AND undone_at IS NULL ORDER BY id FOR UPDATE`, resultID)
	if err != nil {
		return nil, err
	}
	type sup struct {
		id                  int64
		user                uuid.UUID
		node                string
		sub                 uuid.UUID
		name, pid, oldState string
		homes               []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sup, error) {
		var s sup
		err := r.Scan(&s.id, &s.user, &s.node, &s.sub, &s.name, &s.pid, &s.oldState, &s.homes)
		return s, err
	})
	if err != nil {
		return nil, err
	}
	conflict := &assertionRefusal{http.StatusConflict, "止めたアカウントの元のホームを、ほかのアカウントが使っています。戻せません。"}
	var ids []uuid.UUID
	for _, s := range list {
		var homes []supersededHome
		if len(s.homes) > 0 {
			if err := json.Unmarshal(s.homes, &homes); err != nil {
				return nil, err
			}
		} else {
			// M4 で止めた（ホームの表より前の）記録：元のホームは 1 つ
			homes = []supersededHome{{Node: s.node, Sub: s.sub.String(), Name: s.name, State: "ok", Display: true, AddedBy: "first"}}
		}
		for _, h := range homes {
			var taken bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2::uuid AND user_id <> $3)",
				h.Node, h.Sub, s.user).Scan(&taken); err != nil {
				return nil, err
			}
			if taken {
				return nil, conflict
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET status = $2, provider_id = $3, email = $3
			WHERE id = $1 AND provider = 'aurora' AND provider_id = $4 AND status <> 'deleted_data' AND is_admin = FALSE`,
			s.user, s.oldState, s.pid, supersededMark(s.user))
		if isUniqueViolation(err) {
			return nil, conflict
		}
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, &assertionRefusal{http.StatusConflict, "止めたアカウントが、そのあと変わっています（消した・救済したなど）。戻せません。"}
		}
		// M4 の行はホームの列が印になっているので、凍らせた最初のホームとして元に戻す
		if _, err := tx.Exec(ctx, `UPDATE auth_aurora_accounts SET home_state = 'ok',
			  home_node_id = CASE WHEN home_node_id LIKE 'superseded:%' THEN $2 ELSE home_node_id END,
			  home_user_id = CASE WHEN home_node_id LIKE 'superseded:%' THEN $3 ELSE home_user_id END,
			  home_name = CASE WHEN home_node_id LIKE 'superseded:%' THEN $4 ELSE home_name END
			WHERE user_id = $1 AND home_state = 'superseded'`, s.user, s.node, s.sub, s.name); isUniqueViolation(err) {
			return nil, conflict
		} else if err != nil {
			return nil, err
		}
		for _, h := range homes {
			var hid, leftHid *uuid.UUID
			if u, err := uuid.Parse(h.Hid); err == nil {
				hid = &u
			}
			if u, err := uuid.Parse(h.LeftHid); err == nil {
				leftHid = &u
			}
			addedBy := h.AddedBy
			if addedBy == "" {
				addedBy = "first"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, home_note, display, kid,
				  hid, hid_eff, left_hid, added_by, added_via) VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
				h.Node, h.Sub, s.user, h.Name, h.State, h.Note, h.Display, h.Kid, hid, h.HidEff, leftHid, addedBy, h.AddedVia); isUniqueViolation(err) {
				return nil, conflict
			} else if err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE auth_aurora_supersedes SET undone_at = now() WHERE id = $1", s.id); err != nil {
			return nil, err
		}
		ids = append(ids, s.user)
	}
	return ids, nil
}

// relinkRow は auth_aurora_relinks の 1 行。
type relinkRow struct {
	id                 int64
	user               uuid.UUID
	mid                uuid.UUID
	fromNode, fromName string
	fromSub            uuid.UUID
	toNode             string
	toSub              uuid.UUID
	oldName            string
}

// revertRelink は付け替えを 1 つ戻す（ホームの行を to から from に戻す。Docs/AuroraLoginMultiHome.md 5.5）。drop なら記録を消す
// （選び直し。mid は使えるまま）、そうでなければ undone_at を入れる（その mid はもう使わない）。消したセッションを返す。
// 戻せるのは、to の行がそのアカウントにまだあるときだけ（そのあとさらに付け替えたなら、新しいほうから）。from の行が鯖B のどこかにもうあれば戻さない。
// 状態（ok・left・cut）は to の行のものを引き継ぎ、hid を消して hid_eff を戻した時刻にする。表示のホームなら users の値も戻す。
func revertRelink(ctx context.Context, tx pgx.Tx, r relinkRow, drop bool) ([]revokedSession, bool, error) {
	accts, accRows, err := lockAccountsRows(ctx, tx, []uuid.UUID{r.user})
	if err != nil {
		return nil, false, err
	}
	x, ok := accts[r.user]
	if !ok || x.Provider.String != "aurora" || x.HomeState == "rescued" || x.HomeState == "superseded" || x.Status.String == "deleted_data" {
		return nil, false, &assertionRefusal{http.StatusConflict, "このアカウントは、もうほかの鯖のアカウントとして使われていません（救済した・止めた・消したなど）。戻せません。"}
	}
	to, ok := rowFor(accRows[r.user], r.toNode, r.toSub)
	if !ok {
		return nil, false, &assertionRefusal{http.StatusConflict, "そのあとにも付け替えがあります。新しいほうから戻してください。"}
	}
	var taken bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2)",
		r.fromNode, r.fromSub).Scan(&taken); err != nil {
		return nil, false, err
	}
	if taken {
		return nil, false, &assertionRefusal{http.StatusConflict, "引っ越し元のホームの行を、ほかのアカウントが使っています。戻せません。"}
	}
	// 書く順は付け替え・初めてのログインと同じく、ホームの行 → users（PR #44 見直し L-4）
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET home_node_id = $3, home_user_id = $4, home_name = $5, home_note = '',
		  hid = NULL, hid_eff = extract(epoch FROM now())::bigint, kid = '', home_display_name = NULL
		WHERE home_node_id = $1 AND home_user_id = $2 AND user_id = $6`, r.toNode, r.toSub, r.fromNode, r.fromSub, r.fromName, r.user); isUniqueViolation(err) {
		return nil, false, &assertionRefusal{http.StatusConflict, "引っ越し元のホームの行を、ほかのアカウントが使っています。戻せません。"}
	} else if err != nil {
		return nil, false, err
	}
	if to.Display {
		pid, err := auroraProviderID(r.fromNode, r.fromSub.String())
		if err != nil {
			return nil, false, err
		}
		name := r.oldName
		if name == "" {
			name = x.Username.String
		}
		if _, err := tx.Exec(ctx, "UPDATE users SET provider_id = $2, email = $2, username = $3 WHERE id = $1 AND provider = 'aurora'", r.user, pid, name); isUniqueViolation(err) {
			return nil, false, &assertionRefusal{http.StatusConflict, "引っ越し元のアカウントの印を、ほかのアカウントが使っています。戻せません。"}
		} else if err != nil {
			return nil, false, err
		}
	}
	// 戻る引っ越しを戻す（A → C → A の C → A）：to が前の付け替えの元で returned_at が入っていたら消す（to はまた「付け替えた元」になる。9 回目 S-1）
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_relinks SET returned_at = NULL WHERE from_node_id = $1 AND from_user_id = $2
		AND undone_at IS NULL AND returned_at IS NOT NULL AND id <> $3`, r.toNode, r.toSub, r.id); err != nil {
		return nil, false, err
	}
	if drop {
		_, err = tx.Exec(ctx, "DELETE FROM auth_aurora_relinks WHERE id = $1", r.id)
	} else {
		_, err = tx.Exec(ctx, "UPDATE auth_aurora_relinks SET undone_at = now() WHERE id = $1", r.id)
	}
	if err != nil {
		return nil, false, err
	}
	// to のホームから入ったセッションだけを消す（もう片方のホームのセッションは残す）
	revoked, err := deleteSessions(ctx, tx, "user_id = $1 AND id IN (SELECT session_id FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2)",
		r.user, r.toNode)
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2", r.user, r.toNode); err != nil {
		return nil, false, err
	}
	return revoked, to.Display, nil
}

func loadRelinkRow(ctx context.Context, tx pgx.Tx, where string, args ...any) (relinkRow, error) {
	var r relinkRow
	err := tx.QueryRow(ctx, `SELECT id, user_id, mid, from_node_id, from_user_id, from_name, to_node_id, to_user_id, old_username
		FROM auth_aurora_relinks WHERE `+where+` FOR UPDATE`, args...).
		Scan(&r.id, &r.user, &r.mid, &r.fromNode, &r.fromSub, &r.fromName, &r.toNode, &r.toSub, &r.oldName)
	return r, err
}

// adminAuroraUndoRelinkHandler: POST /api/auth/admin/aurora/accounts/:id/undo-relink {admin_password, admin_code}
// 付け替えを戻す（Docs/AuroraLoginMove.md 6.5）。いちばん新しい付け替えを from に戻し、その mid はもう使わない。
// 選ぶ画面での付け替えなら、そのとき止めたアカウントも戻す。
func adminAuroraUndoRelinkHandler(c *gin.Context) {
	adminAuroraRevertHandler(c, false)
}

// adminAuroraRechooseHandler: POST /api/auth/admin/aurora/accounts/:id/rechoose {admin_password, admin_code}
// 選び直させる：選ぶ前に戻し（付け替えも戻すが mid は使えるまま）、次にホーム鯖から入ると、また選ぶ画面を出す。
func adminAuroraRechooseHandler(c *gin.Context) {
	adminAuroraRevertHandler(c, true)
}

func adminAuroraRevertHandler(c *gin.Context, rechoose bool) {
	if !requireAdmin(c) {
		return
	}
	ctx := c.Request.Context()
	adminID := c.MustGet("userUUID").(uuid.UUID)
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	var body struct {
		AdminPassword string `json:"admin_password"`
		AdminCode     string `json:"admin_code"`
		// RelinkID は戻す付け替えの記録（ホームが 2 つで、付け替えが 2 行あるとき。無ければいちばん新しいもの。5.5）
		RelinkID int64 `json:"relink_id"`
	}
	_ = c.ShouldBindJSON(&body)
	// 先に戻せるものがあるかを見る（断られる操作で管理者のパスワードの失敗を数えないように）
	var exists bool
	q := "SELECT EXISTS (SELECT 1 FROM auth_aurora_relinks WHERE user_id = $1 AND undone_at IS NULL)"
	if rechoose {
		q = "SELECT EXISTS (SELECT 1 FROM auth_aurora_choice_results WHERE undone_at IS NULL AND (user_id = $1 OR kept_user_id = $1 OR $1 = ANY(candidates)))"
	}
	if err := dbAuth.QueryRow(ctx, q, id).Scan(&exists); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "戻せる記録がありません。"})
		return
	}
	if !reauthenticate(c, adminID, body.AdminPassword, body.AdminCode) {
		return
	}
	touched, revoked, profileFix, err := revertForAdmin(ctx, id, adminID, rechoose, body.RelinkID)
	if err != nil {
		var ae *assertionRefusal
		if errors.As(err, &ae) {
			c.JSON(ae.status, gin.H{"error": ae.msg})
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "戻せる記録がありません。"})
			return
		}
		log.Printf("ERROR: aurora revert (%v) for %s: %v", rechoose, id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, r := range revoked {
		blocklistSession(bg, r.id, r.jti, r.exp)
	}
	for uid, name := range profileFix {
		if err := syncLinkedProfileName(bg, uid, name); err != nil {
			log.Printf("WARN: aurora revert: profile name of %s not updated: %v", uid, err)
		}
	}
	kind := "relink_undone"
	if rechoose {
		kind = "choice_reset"
	}
	for _, u := range touched {
		uid := u
		auroraAudit(bg, kind, "", &uid, "by admin "+adminID.String())
	}
	log.Printf("WARN: aurora: admin %s %s for account %s", adminID, kind, id)
	c.JSON(http.StatusOK, gin.H{"ok": true, "accounts": len(touched)})
}

// revertForAdmin は 1 つのトランザクションで戻す。触ったアカウント・消したセッション・プロフィールの表示名を直すものを返す。
func revertForAdmin(ctx context.Context, id, adminID uuid.UUID, rechoose bool, relinkID int64) ([]uuid.UUID, []revokedSession, map[uuid.UUID]string, error) {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var (
		touched []uuid.UUID
		revoked []revokedSession
		profile = map[uuid.UUID]string{}
	)
	var res struct {
		id         int64
		user, kept uuid.UUID
		cands      []uuid.UUID
		home       string
		homeSub    uuid.UUID
		homeName   string
		chain      []string
		relinkID   *int64
		found      bool
	}
	q := "SELECT id, user_id, kept_user_id, candidates, home_node_id, home_user_id, home_name, chain, relink_id FROM auth_aurora_choice_results WHERE "
	var err2 error
	if rechoose {
		err2 = tx.QueryRow(ctx, q+"undone_at IS NULL AND (user_id = $1 OR kept_user_id = $1 OR $1 = ANY(candidates)) ORDER BY id DESC LIMIT 1 FOR UPDATE", id).
			Scan(&res.id, &res.user, &res.kept, &res.cands, &res.home, &res.homeSub, &res.homeName, &res.chain, &res.relinkID)
		if err2 != nil {
			return nil, nil, nil, err2
		}
		res.found = true
	}
	var r relinkRow
	if rechoose {
		if res.relinkID != nil {
			r, err = loadRelinkRow(ctx, tx, "id = $1 AND undone_at IS NULL", *res.relinkID)
			if err != nil {
				return nil, nil, nil, &assertionRefusal{http.StatusConflict, "選んだときの付け替えが、もう戻されています。"}
			}
		}
	} else {
		if relinkID > 0 {
			r, err = loadRelinkRow(ctx, tx, "user_id = $1 AND id = $2 AND undone_at IS NULL", id, relinkID)
		} else {
			r, err = loadRelinkRow(ctx, tx, "user_id = $1 AND undone_at IS NULL ORDER BY id DESC LIMIT 1", id)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		// 選ぶ画面での付け替えなら、そのとき止めたアカウントも戻す
		err2 = tx.QueryRow(ctx, q+"relink_id = $1 AND undone_at IS NULL FOR UPDATE", r.id).
			Scan(&res.id, &res.user, &res.kept, &res.cands, &res.home, &res.homeSub, &res.homeName, &res.chain, &res.relinkID)
		if err2 == nil {
			res.found = true
		} else if !errors.Is(err2, pgx.ErrNoRows) {
			return nil, nil, nil, err2
		}
	}
	if r.id != 0 {
		rv, display, err := revertRelink(ctx, tx, r, rechoose)
		if err != nil {
			return nil, nil, nil, err
		}
		revoked = append(revoked, rv...)
		touched = append(touched, r.user)
		if r.oldName != "" && display {
			profile[r.user] = r.oldName
		}
	}
	if res.found {
		ids, err := restoreSuperseded(ctx, tx, res.id)
		if err != nil {
			return nil, nil, nil, err
		}
		touched = append(touched, ids...)
		kind := "undo"
		if rechoose {
			kind = "rechoose"
			// 選ぶ前に戻す：次にホーム鯖から入ると、また選ぶ画面
			if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_choices (user_id, home_node_id, home_user_id, home_name, candidates, chain)
				VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (user_id) DO UPDATE SET candidates = EXCLUDED.candidates, chain = EXCLUDED.chain,
				  home_node_id = EXCLUDED.home_node_id, home_user_id = EXCLUDED.home_user_id, home_name = EXCLUDED.home_name, deferred_sid = NULL, updated_at = now()`,
				res.user, res.home, res.homeSub, res.homeName, res.cands, res.chain); err != nil {
				return nil, nil, nil, err
			}
			// 残したアカウントのセッションも消す（入り直すと選ぶ画面が出る）
			if !slices.Contains(touched, res.kept) {
				rv, err := deleteSessions(ctx, tx, "user_id = $1", res.kept)
				if err != nil {
					return nil, nil, nil, err
				}
				revoked = append(revoked, rv...)
				if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_sessions WHERE user_id = $1", res.kept); err != nil {
					return nil, nil, nil, err
				}
				touched = append(touched, res.kept)
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE auth_aurora_choice_results SET undone_at = now(), undone_kind = $2, undone_by = $3 WHERE id = $1",
			res.id, kind, adminID); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, nil, err
	}
	return touched, revoked, profile, nil
}

// choiceAdminInfo は管理画面のアカウントの一覧に足すもの（付け替え・止めた・選んだ結果・選ぶのを待っている）。
type choiceAdminInfo struct {
	relink     map[uuid.UUID]gin.H
	superseded map[uuid.UUID]gin.H
	origHome   map[uuid.UUID][3]string // 止めた Y の元のホーム（ノード ID・users.id・名前）
	results    map[uuid.UUID]int64
	pending    map[uuid.UUID]bool
}

func loadChoiceAdminInfo(ctx context.Context) (choiceAdminInfo, error) {
	ci := choiceAdminInfo{relink: map[uuid.UUID]gin.H{}, superseded: map[uuid.UUID]gin.H{}, origHome: map[uuid.UUID][3]string{},
		results: map[uuid.UUID]int64{}, pending: map[uuid.UUID]bool{}}
	rows, err := dbAuth.Query(ctx, `SELECT DISTINCT ON (user_id) user_id, id, from_node_id, from_name, old_username, at FROM auth_aurora_relinks
		WHERE undone_at IS NULL ORDER BY user_id, id DESC`)
	if err != nil {
		return ci, err
	}
	for rows.Next() {
		var uid uuid.UUID
		var id int64
		var node, name, old string
		var at time.Time
		if rows.Scan(&uid, &id, &node, &name, &old, &at) == nil {
			ci.relink[uid] = gin.H{"id": id, "from_name": name, "from_node_id_display": formatNodeID(node), "old_username": old, "at": at.Unix()}
		}
	}
	rows.Close()
	// 選ぶ画面での付け替え：戻すと、選ぶ前に使っていたアカウント（Y）が戻る（見直し S-1）
	rows, err = dbAuth.Query(ctx, `SELECT r.relink_id, r.kept_user_id, COALESCE(u.username, '') FROM auth_aurora_choice_results r
		LEFT JOIN users u ON u.id = r.user_id WHERE r.undone_at IS NULL AND r.relink_id IS NOT NULL`)
	if err != nil {
		return ci, err
	}
	for rows.Next() {
		var rid int64
		var kept uuid.UUID
		var prev string
		if rows.Scan(&rid, &kept, &prev) == nil {
			if h, ok := ci.relink[kept]; ok && h["id"] == rid {
				h["by_choice"] = true
				h["choice_prev_username"] = prev
			}
		}
	}
	rows.Close()
	rows, err = dbAuth.Query(ctx, `SELECT s.user_id, s.home_node_id, s.home_user_id, s.home_name, s.at, s.kept_user_id, COALESCE(u.username, ''), u.created_at
		FROM auth_aurora_supersedes s LEFT JOIN users u ON u.id = s.kept_user_id WHERE s.undone_at IS NULL`)
	if err != nil {
		return ci, err
	}
	for rows.Next() {
		var uid, sub, kept uuid.UUID
		var node, name, keptName string
		var at time.Time
		var keptCreated *time.Time
		if rows.Scan(&uid, &node, &sub, &name, &at, &kept, &keptName, &keptCreated) == nil {
			ci.superseded[uid] = gin.H{"at": at.Unix(), "kept_id": kept.String(), "kept_username": keptName}
			if keptCreated != nil {
				ci.superseded[uid]["kept_created_at"] = keptCreated.Unix()
			}
			ci.origHome[uid] = [3]string{node, sub.String(), name}
		}
	}
	rows.Close()
	rows, err = dbAuth.Query(ctx, `SELECT id, user_id, kept_user_id, candidates FROM auth_aurora_choice_results WHERE undone_at IS NULL ORDER BY id`)
	if err != nil {
		return ci, err
	}
	for rows.Next() {
		var id int64
		var u, k uuid.UUID
		var cs []uuid.UUID
		if rows.Scan(&id, &u, &k, &cs) == nil {
			for _, x := range append([]uuid.UUID{u, k}, cs...) {
				ci.results[x] = id
			}
		}
	}
	rows.Close()
	rows, err = dbAuth.Query(ctx, `SELECT user_id FROM auth_aurora_choices`)
	if err != nil {
		return ci, err
	}
	for rows.Next() {
		var u uuid.UUID
		if rows.Scan(&u) == nil {
			ci.pending[u] = true
		}
	}
	rows.Close()
	return ci, nil
}
