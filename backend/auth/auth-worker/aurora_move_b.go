package main

// 引っ越しの、鯖B（ログインを受ける側）：ログインの証明に添えられた引っ越し証明の鎖を確かめ、
// 引っ越し元の鯖のアカウント（taro@鯖A）を今のホーム鯖（taro@鯖C）に付け替える（Docs/AuroraLoginMove.md 4.4・4.8）。
//
// users は ALTER せず、行の UPDATE だけ（provider_id・email・username）。id・is_admin・created_at・作品はそのまま。
// 同じ人のアカウントが 2 つあるとき（4.9 の 4・8 章の 9）は、本人に選ばせる（aurora_choice.go。M4）。

import (
	"context"
	"database/sql"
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

// checkMoveChain はログインの証明（確かめ済み）に添えられた鎖を確かめる。通らなければ記録して nil（ふつうのログインを続ける）。
func checkMoveChain(ctx context.Context, home string, a auroraAssertion, moves []string) *moveChainResult {
	if len(moves) == 0 {
		return nil
	}
	reject := func(reason string) *moveChainResult {
		log.Printf("WARN: Aurora-Link login: rejected the move certificates from %s: %s", home, reason)
		auroraAudit(ctx, "move_rejected", home, nil, reason)
		return nil
	}
	// 鯖B にある元の行のホームから後ろの証明（付け替えに効くもの）に、この鯖がまとめて止めた鯖があれば、確かめずに Blocked を返す
	// （鎖が通らなくても。4.8。オーナーの決定 2026-12-21：止めた鯖の署名で、この鯖にある誰かのアカウントを取らせない）。
	// 元の行より前の鯖だけ・元の行が無い（取られるものが無い）なら、今までどおり確かめる。
	// 断るかどうかは findOrCreateAuroraAccount が決める（今のホーム鯖のアカウントがもうあれば、ふつうに入る）
	hops := parseMoveHops(moves)
	if cb, err := chainBlocked(ctx, moves, hops); err != nil {
		return &moveChainResult{hops: hops, blockErr: err}
	} else if cb != nil {
		log.Printf("WARN: Aurora-Link login: the move certificates from %s pass a blocked server (%s)", home, strings.Join(cb.nodes, ", "))
		cb.moves = moves
		return &moveChainResult{hops: hops, Blocked: true, blockedMsg: cb.msg, block: cb}
	}
	keys, err := loadPinnedKeys(ctx)
	if err != nil {
		return reject("cannot read pinned keys")
	}
	homeKey, ok := keys[home]
	if !ok {
		return reject("the new home key is not pinned")
	}
	res, err := verifyMoveChain(moves, home, a.Sub, homeKey.Kid, keys, time.Now())
	if err != nil {
		keyProblem := errors.Is(err, errMoveToKid) || errors.Is(err, errMoveKeyChanged)
		reason := err.Error()
		if errors.Is(err, errMoveToKid) {
			// 管理画面の記録に「鯖C の鍵が、引っ越し証明に書かれた鍵と違います」と出す（4.4 の 4）
			reason = "the key of the new home differs from the key written in the move certificate"
		}
		reject(reason)
		if keyProblem && chainHasLocalAccount(ctx, moves) {
			// 鍵を認めていないだけで、引っ越し元のアカウントがこの鯖にある：新しいアカウントを作ると 2 つに割れるので待たせる（S-3）
			return &moveChainResult{Pending: true, hops: hops}
		}
		return nil
	}
	// 鯖B の管理者が付け替えを戻した引っ越し（mid）を含む鎖は、もう付け替えに使わない（6.5）
	if undone, err := chainHasUndoneMove(ctx, dbAuth, res.Links); err != nil {
		return reject("cannot read undone relinks")
	} else if undone {
		return reject("the chain contains a move that the admin undid")
	}
	if len(res.Sources) == 0 {
		return nil
	}
	res.hops = hops
	res.certs = moves
	return &res
}

// chainHasUndoneMove は鎖の mid のどれかを、鯖B の管理者が「付け替えを戻す」で戻したか（6.5）。
func chainHasUndoneMove(ctx context.Context, q singleRowQuerier, links []moveLink) (bool, error) {
	mids := make([]uuid.UUID, 0, len(links))
	for _, l := range links {
		if m, err := uuid.Parse(l.Mid); err == nil {
			mids = append(mids, m)
		}
	}
	if len(mids) == 0 {
		return false, nil
	}
	var undone bool
	err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_relinks WHERE mid = ANY($1) AND undone_at IS NOT NULL)", mids).Scan(&undone)
	return undone, err
}

// blockedMoveMsg は鎖の中に止めた鯖があるときの断り（403）。「救済を頼める」は、救済が本当に開くときだけ（blockedMoveRefusal）。
// 文は本当に開く道だけを出す（Docs/AuroraLoginMultiHome.md 4.2.6 の M-0b の①〜③。10 回目 M-1。H4 の実装）。
const blockedMoveMsg = "引っ越しの途中に、この鯖で止めている鯖があります。引っ越しでは入れません。この鯖の管理者に連絡してください。"

// blockedMoveRescueMsg は救済が開くときの断り。日数は救済の待ち時間（rescueWait。設定で 7 日より長くなる）。
// 数え始めは止めた日より遅くなることがある（最後に届いた日など。7.1）ので「早くても」と書く。
func blockedMoveRescueMsg() string {
	days := int((rescueWait() + 24*time.Hour - 1) / (24 * time.Hour))
	return fmt.Sprintf("引っ越しの途中に、この鯖で止めている鯖があります。引っ越しでは入れません。"+
		"止めた日から早くても %d 日たつと、この鯖の管理者に救済を頼めます。", days)
}

// blockedMoveRefusal は元の行 1 つのときの断りの文を選ぶ。
//   - 元の行がもともと入れない（救済した・選ばなかった・止めた・消した・管理者。refusal）なら、その今の断りの文（見直し S-2）。
//   - 止めた鯖に元の行のホームが入っていて、その行が救済の条件にそのまま当たる（rescueAccountProblem が空。止めたホームの moved は数えない）なら「救済を頼める」。
//   - それ以外（鎖の途中の鯖だけを止めた）は救済が開かないので、連絡だけ。
func blockedMoveRefusal(blocked []string, src relinkCandidate) string {
	if st, msg, _ := src.refusal(); st != 0 {
		return msg
	}
	// 元のホームを止めているので、行の moved は数えない（救済の movedRescueState と同じ。オーナーの決定 2026-12-21）
	if slices.Contains(blocked, src.HomeNode) && rescueAccountProblem(src.Provider.String, src.IsAdmin.Bool, src.Status.String, src.HomeState) == "" {
		return blockedMoveRescueMsg()
	}
	return blockedMoveMsg
}

// chainBlocked は、鯖B にある元の行ごとに、その行のホームから後ろの証明に止めた鯖があるかを見る。
// あれば止めた鯖と断りの文、無ければ nil。元の行が 2 つ以上なら、当たり方によらず連絡だけ（どちらにも付け替えない。見直し S-1）。
func chainBlocked(ctx context.Context, moves []string, hops []moveHop) (*chainBlock, error) {
	all := moveNodesFrom(hops, "", "")
	anyBlocked, err := blockedHomes(ctx, dbAuth, all)
	if err != nil || len(anyBlocked) == 0 {
		return nil, err
	}
	srcs, err := chainLocalAccounts(ctx, moves)
	if err != nil {
		return nil, err
	}
	var hit []string
	var msg string
	kind := "3"
	for _, src := range srcs {
		var b []string
		for _, n := range moveNodesFrom(hops, src.HomeNode, src.HomeSub.String()) {
			if slices.Contains(anyBlocked, n) {
				b = append(b, n)
			}
		}
		if len(b) == 0 {
			continue
		}
		if len(srcs) == 1 {
			if msg, kind, err = blockedMoveChoice(ctx, b, src); err != nil {
				return nil, err
			}
		} else {
			msg = blockedMoveMsg
		}
		for _, n := range b {
			if !slices.Contains(hit, n) {
				hit = append(hit, n)
			}
		}
	}
	if len(hit) == 0 {
		return nil, nil
	}
	return &chainBlock{nodes: hit, msg: msg, kind: kind, srcs: srcs}, nil
}

// homeBlocksLock は「まとめて止める」と付け替えを順に並べるロック（pg_advisory_xact_lock の鍵）。
// 止める側は排他で、付け替えは共有で取る。止めるのが先に決まれば付け替えはそれを見て断り、付け替えが先なら止めるのは付け替えのあと。
const homeBlocksLock int64 = 0x61757262_6c6b0001

// insertHomeBlock はトランザクションの中で鯖を止める（付け替えと同時でも抜けないように、排他のロックを取る）。
func insertHomeBlock(ctx context.Context, tx pgx.Tx, node string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", homeBlocksLock); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1) ON CONFLICT DO NOTHING", node)
	return err
}

// blockedHomes は nodes のうち、この鯖がまとめて止めている鯖。
func blockedHomes(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, nodes []string) ([]string, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT node_id FROM auth_aurora_home_blocks WHERE node_id = ANY($1) ORDER BY node_id", nodes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// chainHasLocalAccount は鎖の中の引っ越し元 (iss, sub)（署名を確かめる前の値）にひもづいたアカウントがこの鯖にあるか。
func chainHasLocalAccount(ctx context.Context, moves []string) bool {
	srcs, err := chainLocalAccounts(ctx, moves)
	return err != nil || len(srcs) > 0 // 読めなければ、作らないほうに倒す
}

// chainLocalAccounts は鎖の中の引っ越し元 (iss, sub)（署名を確かめる前の値）にひもづいた、この鯖のアカウントの行（users の状態も）。
func chainLocalAccounts(ctx context.Context, moves []string) ([]relinkCandidate, error) {
	var keys []string
	for _, tok := range moves {
		if c, _, _, err := parseMoveCert(tok); err == nil {
			keys = append(keys, c.Iss+":"+c.Sub)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return queryRelinkCandidates(ctx, dbAuth, keys, "")
}

// relinkCandidateSelect はホームの行とアカウント・users を合わせて読む（付け替えの元・選ぶ画面）。
const relinkCandidateSelect = `SELECT h.user_id, h.home_node_id, h.home_user_id, h.home_name, COALESCE(a.home_state, 'ok'), h.state, h.home_note, h.display,
	  u.provider, u.status, u.is_admin, u.username, u.created_at
	FROM auth_aurora_account_homes h LEFT JOIN auth_aurora_accounts a ON a.user_id = h.user_id LEFT JOIN users u ON u.id = h.user_id `

func scanRelinkCandidate(r pgx.Row) (relinkCandidate, error) {
	var c relinkCandidate
	err := r.Scan(&c.UserID, &c.HomeNode, &c.HomeSub, &c.HomeName, &c.HomeState, &c.RowState, &c.Note, &c.Display,
		&c.Provider, &c.Status, &c.IsAdmin, &c.Username, &c.Created)
	return c, err
}

// queryRelinkCandidates は keys（"ノード ID:users.id"）のホームの行（鯖B のどのアカウントでも）。
func queryRelinkCandidates(ctx context.Context, q rowsQuerier, keys []string, suffix string) ([]relinkCandidate, error) {
	rows, err := q.Query(ctx, relinkCandidateSelect+`WHERE (h.home_node_id || ':' || h.home_user_id::text) = ANY($1) ORDER BY h.user_id, h.home_node_id`+suffix, keys)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (relinkCandidate, error) { return scanRelinkCandidate(r) })
}

// relinkCandidate は付け替えの元になりうるアカウント（引っ越し元の (ノード ID, users.id) のホームの行と、そのアカウント）。
// HomeState はアカウントの状態（ok・rescued・superseded）、RowState・Note はホームの行の状態と答え（Docs/AuroraLoginMultiHome.md 4.2.1）。
type relinkCandidate struct {
	UserID    uuid.UUID
	HomeNode  string
	HomeSub   uuid.UUID
	HomeName  string
	HomeState string
	RowState  string
	Note      string
	Display   bool
	Provider  sql.NullString
	Status    sql.NullString
	IsAdmin   sql.NullBool
	Username  sql.NullString
	Created   *time.Time
}

// refusal は付け替えの元のアカウントの状態から、ログインを断る理由（空なら付け替えられる）。
// 救済した・選ばなかった・止めた・消したアカウントは付け替えず、ログインも断る（新しいアカウントも作らない。8 章の 13 と同じ。
// まとめ役の確認 2026-12-21）。
func (c relinkCandidate) refusal() (status int, msg, audit string) {
	switch {
	case !c.Provider.Valid:
		return http.StatusForbidden, "このアカウントは、この鯖では消されています。", "account deleted"
	case c.HomeState == "superseded":
		return http.StatusForbidden, supersededMsg, "account superseded"
	case c.HomeState == "rescued" || c.Provider.String != "aurora":
		return http.StatusForbidden, "このアカウントは、この鯖のふつうのアカウントに切り替えました。ユーザー名とパスワードで入ってください。", "account rescued"
	case c.Status.String == "deleted_data":
		return http.StatusForbidden, "このアカウントは、この鯖では消されています。", "account deleted"
	case !isLoginAllowedStatus(c.Status.String):
		return http.StatusForbidden, "このアカウントは、この鯖では止められています。", "account suspended"
	case c.IsAdmin.Bool:
		return http.StatusForbidden, "このアカウントは使えません。", "admin account"
	}
	return 0, "", ""
}

// relinkFromChain は鎖の引っ越し元のアカウントを探し、場面ごとに扱う（4.8 の表）。
// handled=false ならふつうのログインを続ける（付け替えるものが無い・今のホーム鯖のアカウントがもうある）。
func relinkFromChain(ctx context.Context, v bReq, a auroraAssertion, chain *moveChainResult) (sessionUser, bool, error) {
	keys := make([]string, 0, len(chain.Sources))
	for _, s := range chain.Sources {
		keys = append(keys, s[0]+":"+s[1])
	}
	// 元の行（鎖の引っ越し元の (iss, sub) の、ホームの表の行。待ちの行は見ない。表 M の M-2）
	found, err := queryRelinkCandidates(ctx, dbAuth, keys, "")
	if err != nil {
		return sessionUser{}, false, err
	}
	if len(found) == 0 {
		return sessionUser{}, false, nil // 付け替えるものが無い（M-2）
	}
	homeSub, _ := uuid.Parse(a.Sub)
	var current uuid.UUID
	err = dbAuth.QueryRow(ctx, "SELECT user_id FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", v.Home, homeSub).Scan(&current)
	if err == nil {
		// 今のホーム鯖のアカウントもある（同じ人のアカウントが 2 つ。4.9 の 4）：自動では付け替えない。
		// 今のホーム鯖のアカウントでふつうに入り、入ったあとで本人に選ばせる（M4）
		chain.offer = usableCandidates(found)
		if len(chain.offer) == 0 {
			auroraAudit(ctx, "move_rejected", v.Home, &current, fmt.Sprintf("an account of the new home already exists (%d old account(s), none usable)", len(found)))
		}
		return sessionUser{}, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return sessionUser{}, false, err
	}
	if len(found) > 1 {
		// 引っ越し元のアカウントが 2 つ以上（A → C → D で、鯖A と鯖C の両方のアカウントがある）：どちらにも付け替えず、
		// 今のホーム鯖のアカウントを新しく作って入り、選ぶ画面へ（4.8 の表）。
		// どれかが救済した・選ばなかった・止めた・消したアカウントなら、今までどおり断る（安全な側）。
		// どれかの元の行が外れている（left・cut）ときも、1 つのときの M-6 と同じく断る（作らない。PR #44 見直し L-3）
		for _, f := range found {
			if st, msg, why := f.refusal(); st != 0 {
				auroraAudit(ctx, "move_rejected", v.Home, &f.UserID, fmt.Sprintf("%d old accounts for one person; one of them: %s", len(found), why))
				return sessionUser{}, true, &assertionRefusal{st, msg}
			}
		}
		for _, f := range found {
			if f.RowState != "ok" {
				auroraAudit(ctx, "move_rejected", v.Home, &f.UserID, fmt.Sprintf("%d old accounts for one person; one old home row is %s", len(found), f.RowState))
				auroraAudit(ctx, "login_refused", v.Home, &f.UserID, "old home row is "+f.RowState)
				return sessionUser{}, true, &assertionRefusal{http.StatusForbidden, removedHomeMsg}
			}
		}
		// 同じアカウントに元の行が 2 つ以上（A → C → D で、鯖A と鯖C の行がどちらも X）：付け替えると片方だけが替わり、
		// 新しく作るとアカウントが割れて戻せない。どちらもせず断る（表 M の M-3。PR #44 再見直し N-2・まとめ役の確認 2026-12-22）
		for id, n := range sourceRowsPerAccount(found) {
			if n > 1 {
				auroraAudit(ctx, "move_rejected", v.Home, &id, fmt.Sprintf("%d old home rows of one account in the chain", n))
				auroraAudit(ctx, "login_refused", v.Home, &id, "two old home rows of one account")
				return sessionUser{}, true, &assertionRefusal{http.StatusForbidden, twoSourcesMsg}
			}
		}
		chain.offer = usableCandidates(found)
		return sessionUser{}, false, nil
	}
	src := found[0]
	if st, msg, why := src.refusal(); st != 0 {
		auroraAudit(ctx, "move_rejected", v.Home, &src.UserID, "old account: "+why)
		auroraAudit(ctx, "login_refused", v.Home, &src.UserID, why)
		return sessionUser{}, true, &assertionRefusal{st, msg}
	}
	// M-6：元の行が外れている（本人が外した・鯖B の管理者が外した）。付け替えず、作らない（Docs/AuroraLoginMultiHome.md 7.5。見直し M-3）
	if src.RowState != "ok" {
		auroraAudit(ctx, "move_rejected", v.Home, &src.UserID, "old home row is "+src.RowState)
		auroraAudit(ctx, "login_refused", v.Home, &src.UserID, "old home row is "+src.RowState)
		return sessionUser{}, true, &assertionRefusal{http.StatusForbidden, removedHomeMsg}
	}
	u, err := relinkAccount(ctx, v, a, src, *chain)
	if err != nil {
		return sessionUser{}, true, err
	}
	return u, true, nil
}

// relinkAccount は src を今のホーム鯖（v.Home・a.Sub）に付け替える（1 つのトランザクション。4.8）。
func relinkAccount(ctx context.Context, v bReq, a auroraAssertion, src relinkCandidate, chain moveChainResult) (sessionUser, error) {
	return relinkAccountAllow(ctx, v, a, src, chain, nil)
}

// relinkAccountAllow は relinkAccount の、止めた鯖のうち allow を見逃す版（鯖B の管理者が手で付け替える。5.6。M-0b だけ飛ばす）。
// 今のホーム鯖（v.Home）を止めていれば、allow にあっても付け替えない（M-0）。
func relinkAccountAllow(ctx context.Context, v bReq, a auroraAssertion, src relinkCandidate, chain moveChainResult, allow []string) (sessionUser, error) {
	homeSub, _ := uuid.Parse(a.Sub)
	gid, _ := uuid.Parse(a.Gid)
	mid, err := uuid.Parse(chain.lastMid())
	if err != nil {
		return sessionUser{}, err
	}
	name := linkedName(ctx, a.Name, v.Home, v.HomeName)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return sessionUser{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 「まとめて止める」と順に並べる（止めている途中なら、それが決まるのを待つ）
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", homeBlocksLock); err != nil {
		return sessionUser{}, err
	}
	// 行を取り直して、もう一度確かめる（救済・止める・ほかのログインの付け替えと同時でも 1 回だけ）。
	// 先にアカウント（auth_aurora_accounts と users）、次にホームの行の順にロックを取る（issueTokens と同じ順）
	if _, err := lockAccounts(ctx, tx, []uuid.UUID{src.UserID}); err != nil {
		return sessionUser{}, err
	}
	conflict := &assertionRefusal{http.StatusConflict, "アカウントが同時に変わりました。もう一度お試しください。"}
	// L の行は読むだけ（ほかのアカウント Y の行なら 409 で返すだけなので、Y のアカウントより先に Y の行のロックを取らない。PR #44 見直し L-5）
	if done, ok, err := loadHomeRow(ctx, tx, v.Home, homeSub, false); err != nil {
		return sessionUser{}, err
	} else if ok {
		// 同じ証明の、同時のもう 1 本のログインが先に付け替えた：付け替えは済んでいるので、そのアカウントでふつうに入る
		// （409 にしない。TestRelink の「同時に 2 本」がまれに落ちていた）
		if done.UserID != src.UserID {
			return sessionUser{}, conflict
		}
		cur, err := scanRelinkCandidate(tx.QueryRow(ctx, relinkCandidateSelect+"WHERE h.home_node_id = $1 AND h.home_user_id = $2", v.Home, homeSub))
		if err != nil {
			return sessionUser{}, err
		}
		if st, msg, _ := cur.refusal(); st != 0 {
			return sessionUser{}, &assertionRefusal{st, msg}
		}
		if cur.RowState != "ok" {
			return sessionUser{}, &assertionRefusal{http.StatusForbidden, removedHomeMsg}
		}
		var created time.Time
		if cur.Created != nil {
			created = *cur.Created
		}
		return sessionUser{ID: cur.UserID, Username: cur.Username.String, CreatedAt: created, Home: v.Home, HomeSub: homeSub, GrantID: gid}, nil
	}
	cur, err := scanRelinkCandidate(tx.QueryRow(ctx, relinkCandidateSelect+"WHERE h.home_node_id = $1 AND h.home_user_id = $2 FOR UPDATE OF h",
		src.HomeNode, src.HomeSub))
	if errors.Is(err, pgx.ErrNoRows) {
		return sessionUser{}, conflict
	}
	if err != nil {
		return sessionUser{}, err
	}
	if cur.UserID != src.UserID {
		return sessionUser{}, conflict
	}
	if st, msg, why := cur.refusal(); st != 0 {
		auroraAudit(ctx, "move_rejected", v.Home, &cur.UserID, "old account: "+why)
		return sessionUser{}, &assertionRefusal{st, msg}
	}
	if cur.RowState != "ok" {
		auroraAudit(ctx, "move_rejected", v.Home, &cur.UserID, "old home row is "+cur.RowState)
		return sessionUser{}, &assertionRefusal{http.StatusForbidden, removedHomeMsg}
	}
	// 止めているかを、ここでもう一度見る（鎖を確かめたあとに止めた・同時に止めた。ロックは始めに取ってある）
	blocked, err := blockedHomes(ctx, tx, append([]string{v.Home}, moveNodesFrom(chain.hops, cur.HomeNode, cur.HomeSub.String())...))
	if err != nil {
		return sessionUser{}, err
	}
	blocked = slices.DeleteFunc(blocked, func(n string) bool { return n != v.Home && slices.Contains(allow, n) })
	if len(blocked) > 0 {
		auroraAudit(ctx, "move_rejected", v.Home, &cur.UserID, "the chain contains a blocked server ("+strings.Join(blocked, ", ")+")")
		auroraAudit(ctx, "login_refused", v.Home, &cur.UserID, "blocked server in the move chain")
		return sessionUser{}, &assertionRefusal{http.StatusForbidden, blockedMoveRefusal(blocked, cur)}
	}
	revoked, _, err := applyRelink(ctx, tx, cur, v.Home, homeSub, v.HomeName, a.Name, name, mid)
	if err != nil {
		return sessionUser{}, err
	}
	if !cur.Display {
		// 表示のホームでない行を付け替えた：表示名は変えない（4.5・7.5）
		name = cur.Username.String
	}
	if err := tx.Commit(ctx); err != nil {
		return sessionUser{}, err
	}
	// ここから先はリクエストと独立に（ブラウザーが切れても、後始末は最後まで）
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, r := range revoked {
		blocklistSession(bg, r.id, r.jti, r.exp)
	}
	if cur.Display {
		syncRelinkProfile(bg, cur.UserID, name)
	}
	userID := cur.UserID
	auroraAudit(bg, "relinked", v.Home, &userID, fmt.Sprintf("from %s:%s (%s) to %s, move %s", cur.HomeNode, cur.HomeSub, cur.Username.String, v.Home, mid))
	log.Printf("INFO: aurora: relinked account %s from %s to %s (move %s)", cur.UserID, cur.HomeNode, v.Home, mid)
	var created time.Time
	if cur.Created != nil {
		created = *cur.Created
	}
	return sessionUser{ID: cur.UserID, Username: name, CreatedAt: created, Home: v.Home, HomeSub: homeSub, GrantID: gid}, nil
}

// applyRelink はトランザクションの中で cur（アカウントとホームの行を FOR UPDATE で取り、確かめたもの）を (home, homeSub) に付け替える
// （表 M の M-8。Docs/AuroraLoginMultiHome.md 4.2.6・7.5）。付け替えるのは元のホームの行だけで、もう片方のホームの行とそのセッションは残す。
// 行の hid を消し、hid_eff を今にする（前の組の外す証明で外れないように）。表示のホームの行なら users の provider_id・email・username も替える。
// L が前の付け替えの元だった（戻る引っ越し。A → C → A）なら、その記録に returned_at を入れる。
// ホームでの表示名（home_display_name）は前のホームの値を残さず、homeDisplay（今のホームの証明の名前。分からなければ空で NULL）にする
// （残すと、名前を返さない古い版のホームでは、次の確かめで前のホームの名前に替わる。PR #53 見直し 2）。
// 付け替えの記録の id と、消したセッション（コミットのあとでブロックリストに入れる）を返す。選ぶ画面（aurora_choice.go）でも使う。
func applyRelink(ctx context.Context, tx pgx.Tx, cur relinkCandidate, home string, homeSub uuid.UUID, homeName, homeDisplay, name string, mid uuid.UUID) ([]revokedSession, int64, error) {
	conflict := &assertionRefusal{http.StatusConflict, "アカウントが同時に変わりました。もう一度お試しください。"}
	// 書く順は初めてのログイン（T2-1）と同じく、ホームの行 → users（互いの書きかけの一意キーを待ち合わないように。PR #44 見直し L-4）
	tag, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET home_node_id = $3, home_user_id = $4, home_name = $5, home_note = '',
		  hid = NULL, hid_eff = extract(epoch FROM now())::bigint, kid = '', last_login_at = now(),
		  display_pending = FALSE, home_display_name = NULLIF($7, '')
		WHERE home_node_id = $1 AND home_user_id = $2 AND user_id = $6`, cur.HomeNode, cur.HomeSub, home, homeSub, cleanDisplayText(homeName, 64), cur.UserID,
		cleanDisplayText(homeDisplay, displayUserNameRunes))
	if isUniqueViolation(err) {
		// 今のホーム鯖の行が同時に作られた（主キー）：付け替えない
		return nil, 0, conflict
	}
	if err != nil {
		return nil, 0, err
	}
	if tag.RowsAffected() != 1 {
		return nil, 0, conflict
	}
	if cur.Display {
		newPID, err := auroraProviderID(home, homeSub.String())
		if err != nil {
			return nil, 0, err
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET provider_id = $2, email = $2, username = $3
			WHERE id = $1 AND provider = 'aurora' AND is_admin = FALSE`, cur.UserID, newPID, name)
		if isUniqueViolation(err) {
			// 今のホーム鯖のアカウントが同時に作られた（UNIQUE）：付け替えない
			return nil, 0, conflict
		}
		if err != nil {
			return nil, 0, err
		}
		if tag.RowsAffected() != 1 {
			return nil, 0, conflict
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_accounts SET last_login_at = now() WHERE user_id = $1", cur.UserID); err != nil {
		return nil, 0, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_account_moves WHERE user_id = $1", cur.UserID); err != nil {
		return nil, 0, err
	}
	// 戻る引っ越し：L が前の付け替えの元だった記録を閉じる（それを戻すと、また開く。5.5）
	if _, err := tx.Exec(ctx, `UPDATE auth_aurora_relinks SET returned_at = now() WHERE from_node_id = $1 AND from_user_id = $2
		AND undone_at IS NULL AND returned_at IS NULL`, home, homeSub); err != nil {
		return nil, 0, err
	}
	var relinkID int64
	err = tx.QueryRow(ctx, `INSERT INTO auth_aurora_relinks (user_id, mid, from_node_id, from_user_id, from_name, to_node_id, to_user_id, to_name,
		  old_username, new_username, profile_synced) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT (mid, user_id) DO NOTHING RETURNING id`,
		cur.UserID, mid, cur.HomeNode, cur.HomeSub, cur.HomeName, home, homeSub, cleanDisplayText(homeName, 64), cur.Username.String,
		map[bool]string{true: name, false: cur.Username.String}[cur.Display], !cur.Display).Scan(&relinkID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, err
	}
	// 引っ越し元のホームの許可で入っていたセッションだけを消す（新しいセッションは今のホーム鯖の許可で作る。もう片方のホームのセッションは残す）
	revoked, err := deleteSessions(ctx, tx, "user_id = $1 AND id IN (SELECT session_id FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2)",
		cur.UserID, cur.HomeNode)
	if err != nil {
		return nil, 0, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2", cur.UserID, cur.HomeNode); err != nil {
		return nil, 0, err
	}
	return revoked, relinkID, nil
}

// syncRelinkProfile は profile-service の表示名を「名前@鯖C」に替える。失敗したら WARN を出し、次のログインでもう一度試す（4.8）。
func syncRelinkProfile(ctx context.Context, userID uuid.UUID, name string) {
	if err := syncLinkedProfileName(ctx, userID, name); err != nil {
		log.Printf("WARN: aurora relink: profile name of %s not updated (retried at the next login): %v", userID, err)
		return
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_relinks SET profile_synced = TRUE WHERE user_id = $1 AND NOT profile_synced", userID)
}

// retryRelinkProfile はログインのたびに、付け替えたのにプロフィールの表示名を替えられていなければ、もう一度試す。
func retryRelinkProfile(ctx context.Context, userID uuid.UUID) {
	var name string
	err := dbAuth.QueryRow(ctx, `SELECT new_username FROM auth_aurora_relinks WHERE user_id = $1 AND NOT profile_synced AND undone_at IS NULL
		ORDER BY at DESC LIMIT 1`, userID).Scan(&name)
	if err != nil || name == "" {
		return
	}
	syncRelinkProfile(ctx, userID, name)
}

// recordHomeMoving は許可の確かめでホーム鯖が知らせてきた予約中の引っ越しを覚える（鯖B の帯。4.5）。
// moving が無ければ消す。
func recordHomeMoving(ctx context.Context, userID uuid.UUID, toName string, at int64) {
	if toName == "" || at <= 0 {
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_account_moves SET moving_to_name = NULL, moving_at = NULL, updated_at = now() WHERE user_id = $1 AND moving_at IS NOT NULL", userID)
		return
	}
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_moves (user_id, moving_to_name, moving_at) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET moving_to_name = EXCLUDED.moving_to_name, moving_at = EXCLUDED.moving_at, updated_at = now()`,
		userID, cleanDisplayText(toName, 64), time.Unix(at, 0))
}

// recordHomeMoved はホーム鯖が「引っ越した」と答えたとき、引っ越し先を覚える（home_state は moved。付け替え待ち）。
func recordHomeMoved(ctx context.Context, userID uuid.UUID, movedTo string) {
	if !nodeIDRe.MatchString(movedTo) {
		movedTo = ""
	}
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_moves (user_id, moved_to) VALUES ($1, NULLIF($2, ''))
		ON CONFLICT (user_id) DO UPDATE SET moved_to = EXCLUDED.moved_to, moving_to_name = NULL, moving_at = NULL, updated_at = now()`, userID, movedTo)
}

// syncLinkedProfileName は profile-service の表示名を、ほかの鯖のアカウントの形（名前@鯖。「@」は 1 つだけ）に替える
// （内部 API。linked: true のときだけ「@」を 1 つ認める）。
func syncLinkedProfileName(ctx context.Context, userID uuid.UUID, name string) error {
	if idServer() {
		return nil // ID 鯖には profile-service が無い（表示名は auth の users.username だけ）
	}
	// 「@鯖」を付けない名前（ID 鯖の人。Docs/AuroraLoginIdServer.md 1.6）は linked: false（「@」を 1 つも認めない形）で書く
	payload, _ := json.Marshal(map[string]any{"username": name, "linked": strings.Contains(name, "@")})
	return callInternal(ctx, http.MethodPut, fmt.Sprintf("%s/internal/users/%s/username", profileServiceURL, userID), payload)
}

// moveTargets は、引っ越した人（home_state moved）を救済してよいかを決めるための、ログイン共有の相手の一覧
// （Docs/AuroraLoginMove.md 7.1・4.9 の 2。8 章の 11・13 に合わせた。まとめ役の確認、2026-12-21）。
// 引っ越し先（鯖C）が、この鯖の管理者が置いているログイン共有の相手なら（今オフラインでも、edge が自動で隔離していても）、
// 本人は鯖C から入れるので救済しない。救済が開くのは、管理者が自分で鯖C を消した・止めた（管理者の隔離も含む）・
// ログイン共有を外したときと、鯖C と一度もつながっていないときだけ（自動で起きたことでは救済の道を開かない）。
// edge の一覧の peers（ログイン共有中）と quarantined の by=auto（自動の隔離中）を「置かれている」に数える。
type moveTargets struct {
	ok    bool // 一覧を読めた（古い edge で quarantined が無い・この鯖が孤立中で相手を見られないときは false）
	reg   map[string]bool
	names map[string]string
}

func loadMoveTargets(ctx context.Context) moveTargets {
	m := moveTargets{reg: map[string]bool{}, names: map[string]string{}}
	lp, err := auroraLoginPeers(ctx)
	if err != nil || lp.Quarantined == nil || lp.Isolated {
		return m
	}
	m.ok = true
	for _, p := range lp.Peers {
		m.reg[p.NodeID] = true
		m.names[p.NodeID] = p.Name
	}
	for _, q := range *lp.Quarantined {
		if q.By != "admin" {
			m.reg[q.NodeID] = true
		}
	}
	return m
}

// rescueState は救済の条件に使う home_state。引っ越した人で、引っ越し先が置かれていなければ "ok"
// （ふつうのアカウントと同じ条件で見る。鯖A の 7 日はそのままかかる）。読めない・分からないときは "moved" のまま（救済しない）。
func (m moveTargets) rescueState(homeState, movedTo string) string {
	if homeState != "moved" || !m.ok || !nodeIDRe.MatchString(movedTo) || m.reg[movedTo] {
		return homeState
	}
	return "ok"
}

// movedToOf は引っ越し先のノード ID（覚えていなければ空）。
func movedToOf(ctx context.Context, q singleRowQuerier, userID uuid.UUID) string {
	var to *string
	if err := q.QueryRow(ctx, "SELECT moved_to FROM auth_aurora_account_moves WHERE user_id = $1", userID).Scan(&to); err != nil || to == nil {
		return ""
	}
	return *to
}

// movedToView は救済の画面に出す引っ越し先（「引っ越し先：鯖C（ノード ID）」と、つなげば本人は救済しなくても入れること）。
func (m moveTargets) movedToView(movedTo string) gin.H {
	if movedTo == "" {
		return nil
	}
	return gin.H{"node_id": movedTo, "node_id_display": formatNodeID(movedTo), "name": m.names[movedTo], "registered": m.reg[movedTo], "known": m.ok}
}
