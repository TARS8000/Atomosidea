package main

// 鯖B（ログインを受ける側）：ログインに添えられたホームの証明（homes）を読み、表 T0〜T4 で足す・待つ・外す
// （Docs/AuroraLoginMultiHome.md 4.2・付録 A。H4）。
//
//   - 読むのは、ログインしてきた人 L を片方に持つ足す対（同じ hid の足す証明 2 つで、(iss, sub, to, to_sub) が入れ替わっているもの）と、
//     読んだ対の片方が出した同じ hid の外す証明・L 自身の外す証明だけ（4.2.2）。
//   - 1 つずつ、鯖B が控えた iss の鍵で確かめる（to_pub は使わない）。悪い・鍵違い・片方だけ・確かめられた、のどれかに分ける。
//   - 判断と当てはめは 1 つのトランザクションで、アカウントの行を FOR UPDATE で取ってから行う（4.2.5）。
//   - 片方の署名しか確かめられない対の相手は「待ちの行」（auth_aurora_account_home_pending）。ログインに使わず、ぶつけない。

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const homeBSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_aurora_account_home_pending (
    user_id      UUID NOT NULL,
    home_node_id TEXT NOT NULL,
    home_user_id UUID NOT NULL,
    hid          UUID NOT NULL,
    hid_eff      BIGINT NOT NULL DEFAULT 0,
    kid          TEXT NOT NULL DEFAULT '',
    certs        TEXT[] NOT NULL DEFAULT '{}',
    added_via    TEXT NOT NULL DEFAULT '',
    via_user_id  UUID,
    added_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, home_node_id, home_user_id)
);
CREATE INDEX IF NOT EXISTS auth_aurora_account_home_pending_home_idx ON auth_aurora_account_home_pending (home_node_id, home_user_id);
CREATE TABLE IF NOT EXISTS auth_aurora_account_home_seen (
    user_id   UUID NOT NULL,
    cert_hash TEXT NOT NULL,
    at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, cert_hash)
);
CREATE TABLE IF NOT EXISTS auth_aurora_account_home_notices (
    user_id          UUID PRIMARY KEY,
    adding_from      TEXT NOT NULL DEFAULT '',
    adding_from_name TEXT NOT NULL DEFAULT '',
    adding_to_name   TEXT NOT NULL DEFAULT '',
    adding_at        TIMESTAMPTZ,
    added_name       TEXT NOT NULL DEFAULT '',
    added_at         TIMESTAMPTZ,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// homeCertsMax はログインの応答の homes の数の上限（3.4。edge も同じ数で落とす）。
const homeCertsMax = 5

// certClass は証明（と対）の分け方（4.2.2）。大きいほど悪い。
type certClass int

const (
	clsVerified   certClass = iota // 両方とも控えた鍵で署名が通った
	clsOneSided                    // iss の鍵を鯖B が控えていない
	clsKeyChanged                  // kid が控えと違う
	clsBad                         // 形が違う・控えと同じ kid なのに署名が通らない
)

func (c certClass) String() string {
	return [...]string{"verified", "one-sided", "key changed", "bad signature"}[c]
}

// homeCertIn は添えられた証明 1 つ。
type homeCertIn struct {
	raw  string
	hash string
	c    homeCert
	sub  uuid.UUID
	cls  certClass
}

// homePair は L を片方に持つ足す対。l は L が出した証明（iss ＝ L）、q はもう片方 Q が出した証明。
type homePair struct {
	hid  uuid.UUID
	eff  int64
	l, q homeCertIn
	cls  certClass
}

func (p homePair) qNode() string    { return p.q.c.Iss }
func (p homePair) qSub() uuid.UUID  { return p.q.sub }
func (p homePair) hashes() []string { return []string{p.l.hash, p.q.hash} }
func (p homePair) certs() []string  { return []string{p.l.raw, p.q.raw} }
func (p homePair) kidOfQ() string   { return p.q.c.Kid }
func (p homePair) worstSide() string { // 確かめられないほうの鯖（T2-4 の文）
	if p.l.cls >= p.q.cls {
		return p.l.c.Iss
	}
	return p.q.c.Iss
}

// homeItem は読む順に並べた対か外す証明（4.2.2：eff の古い順、同じ eff なら対が先）。
type homeItem struct {
	pair  *homePair
	leave *homeCertIn
	eff   int64
}

// homeCertSet は読んだ証明。
type homeCertSet struct {
	items []homeItem
}

func (s *homeCertSet) empty() bool { return s == nil || len(s.items) == 0 }

// pairs は対だけ（eff の古い順）。
func (s *homeCertSet) pairs() []*homePair {
	if s == nil {
		return nil
	}
	var out []*homePair
	for _, it := range s.items {
		if it.pair != nil {
			out = append(out, it.pair)
		}
	}
	return out
}

func certHash(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// readHomeCerts は添えられた証明を確かめて分け、L の対と読む外す証明を、読む順に並べる（4.2.2）。
// 読まないもの（形が違う・L の対でない・ほかの人の外す）は記録だけ（home_rejected）。
func readHomeCerts(ctx context.Context, self, lNode string, lSub uuid.UUID, raws []string, now time.Time) (*homeCertSet, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	if len(raws) > homeCertsMax {
		auroraAudit(ctx, "home_rejected", lNode, nil, "too many certificates")
		raws = raws[:homeCertsMax]
	}
	type key struct {
		kid string
		pub []byte
		ok  bool
	}
	keys := map[string]key{}
	keyOf := func(node string) (key, error) {
		if k, ok := keys[node]; ok {
			return k, nil
		}
		var k key
		err := dbAuth.QueryRow(ctx, "SELECT kid, pub FROM auth_aurora_peer_keys WHERE node_id = $1", node).Scan(&k.kid, &k.pub)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return k, err
		}
		k.ok = err == nil
		keys[node] = k
		return k, nil
	}
	var adds, leaves []homeCertIn
	seen := map[string]bool{}
	rejected := map[string]int{}
	for _, raw := range raws {
		if seen[raw] {
			continue
		}
		seen[raw] = true
		c, msg, sig, err := parseHomeCert(raw)
		if err != nil {
			rejected["bad format"]++
			continue
		}
		in := homeCertIn{raw: raw, hash: certHash(raw), c: c}
		in.sub, _ = uuid.Parse(c.Sub)
		switch {
		case c.Eff > now.Add(60*time.Second).Unix():
			in.cls = clsBad // eff より前は断る（3.4）
		case c.Iss == self || c.To == self:
			in.cls = clsBad // この鯖自身がホームになる証明は無い
		default:
			k, err := keyOf(c.Iss)
			if err != nil {
				return nil, err
			}
			switch {
			case !k.ok:
				in.cls = clsOneSided
			case c.Kid != k.kid:
				in.cls = clsKeyChanged
			case len(k.pub) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(k.pub), msg, sig):
				in.cls = clsBad
			}
		}
		if c.Act == "add" {
			adds = append(adds, in)
		} else {
			leaves = append(leaves, in)
		}
	}
	isL := func(c homeCertIn) bool { return c.c.Iss == lNode && c.sub == lSub }
	set := &homeCertSet{}
	used := map[string]bool{}
	pairHids := map[uuid.UUID][2]homeCertIn{}
	for i := range adds {
		x := adds[i]
		if !isL(x) || used[x.raw] {
			continue
		}
		for j := range adds {
			y := adds[j]
			if i == j || used[y.raw] || y.c.Hid != x.c.Hid {
				continue
			}
			ySub, _ := uuid.Parse(y.c.Sub)
			if x.c.To != y.c.Iss || x.c.ToSub != ySub.String() || y.c.To != x.c.Iss || y.c.ToSub != x.c.Sub {
				continue
			}
			hid, err := uuid.Parse(x.c.Hid)
			if err != nil {
				continue
			}
			p := &homePair{hid: hid, eff: x.c.Eff, l: x, q: y, cls: max(x.cls, y.cls)}
			if x.c.Eff != y.c.Eff {
				p.cls = clsBad // 同じ組の 2 つは同じ eff（3.6）
			}
			used[x.raw], used[y.raw] = true, true
			set.items = append(set.items, homeItem{pair: p, eff: p.eff})
			pairHids[hid] = [2]homeCertIn{x, y}
			break
		}
	}
	for _, a := range adds {
		if !used[a.raw] {
			rejected["not mine"]++
		}
	}
	for i := range leaves {
		lv := leaves[i]
		hid, _ := uuid.Parse(lv.c.Hid)
		mine := isL(lv)
		if pr, ok := pairHids[hid]; ok && !mine {
			for _, side := range pr {
				if side.c.Iss == lv.c.Iss && side.sub == lv.sub {
					mine = true
				}
			}
		}
		if !mine {
			rejected["not mine"]++
			continue
		}
		set.items = append(set.items, homeItem{leave: &leaves[i], eff: lv.c.Eff})
	}
	sort.SliceStable(set.items, func(i, j int) bool {
		a, b := set.items[i], set.items[j]
		if a.eff != b.eff {
			return a.eff < b.eff
		}
		return a.pair != nil && b.pair == nil
	})
	for why, n := range rejected {
		auroraAudit(ctx, "home_rejected", lNode, nil, fmt.Sprintf("%s (%d)", why, n))
	}
	return set, nil
}

// homeApply は当てはめた結果（コミットのあとにすること）。
type homeApply struct {
	revoke  []string     // そのホームから入ったセッションを消す（T4-2）
	added   []string     // 足したホームの名前（帯）
	display *displayMove // 表示のホームを替えた（4.5。H5）
}

// errHomeRetry は同時のほかのログインが先に行を入れた（読み直して 1 回だけやり直す。4.2.5）。
var errHomeRetry = errors.New("aurora home: concurrent change, retry")

// isRetryable は、同時の操作でトランザクションをやり直せばよいエラーか。
func isRetryable(err error) bool {
	if errors.Is(err, errHomeRetry) {
		return true
	}
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "40P01" || pe.Code == "40001")
}

func homeKey(node string, sub uuid.UUID) string { return node + "|" + sub.String() }

// lockAccount はアカウントの行を FOR UPDATE で取る（4.2.5）。無ければ false。
func lockAccount(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, "SELECT 1 FROM auth_aurora_accounts WHERE user_id = $1 FOR UPDATE", userID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// relinkedAway は (node, sub) が付け替えた元か（行が無いときだけ呼ぶ。4.2.1）。
func relinkedAway(ctx context.Context, q singleRowQuerier, node string, sub uuid.UUID) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_aurora_relinks WHERE from_node_id = $1 AND from_user_id = $2
		AND undone_at IS NULL AND returned_at IS NULL)`, node, sub).Scan(&yes)
	return yes, err
}

func homeIsBlocked(ctx context.Context, q singleRowQuerier, node string) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_home_blocks WHERE node_id = $1)", node).Scan(&yes)
	return yes, err
}

// applyHomeCerts はアカウント X について、読む順に T3（足す対）・T4（外す証明）を当てはめる（4.2.3）。
// 呼ぶ前に X の行を FOR UPDATE で取り、L の行が X にあること。
func applyHomeCerts(ctx context.Context, tx pgx.Tx, x uuid.UUID, lNode string, lSub uuid.UUID, set *homeCertSet, lp loginPeers) (homeApply, error) {
	var res homeApply
	if set.empty() {
		return res, nil
	}
	var hashes []string
	for _, it := range set.items {
		if it.pair != nil {
			hashes = append(hashes, it.pair.hashes()...)
		} else {
			hashes = append(hashes, it.leave.hash)
		}
	}
	seenRows, err := tx.Query(ctx, "SELECT cert_hash FROM auth_aurora_account_home_seen WHERE user_id = $1 AND cert_hash = ANY($2)", x, hashes)
	if err != nil {
		return res, err
	}
	seenList, err := pgx.CollectRows(seenRows, pgx.RowTo[string])
	if err != nil {
		return res, err
	}
	seen := map[string]bool{}
	for _, h := range seenList {
		seen[h] = true
	}
	rows, err := loadAccountHomes(ctx, tx, x, true)
	if err != nil {
		return res, err
	}
	byKey := map[string]*accountHome{}
	for i := range rows {
		byKey[homeKey(rows[i].Node, rows[i].Sub)] = &rows[i]
	}
	okCount := func() int {
		n := 0
		for _, r := range byKey {
			if r.State == "ok" {
				n++
			}
		}
		return n
	}
	remember := func(hs ...string) error {
		for _, h := range hs {
			if _, err := tx.Exec(ctx, "INSERT INTO auth_aurora_account_home_seen (user_id, cert_hash) VALUES ($1, $2) ON CONFLICT DO NOTHING", x, h); err != nil {
				return err
			}
		}
		return nil
	}
	reject := func(p *homePair, why string) {
		auroraAudit(ctx, "home_rejected", p.qNode(), &x, fmt.Sprintf("%s (pair %s)", why, p.hid))
	}
	// t37 は T3-7 を行 r に当てはめる。stable は「あとで読んでも結果が変わらない」（覚えてよい。4.2.4）
	t37 := func(r, other *accountHome, p *homePair) (bool, error) {
		switch r.State {
		case "ok":
			if p.eff > r.HidEff {
				if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET hid = $3, hid_eff = $4 WHERE home_node_id = $1 AND home_user_id = $2`,
					r.Node, r.Sub, p.hid, p.eff); err != nil {
					return false, err
				}
				h := p.hid
				r.Hid, r.HidEff = &h, p.eff
			}
			return true, nil
		case "left":
			if r.LeftHid != nil && *r.LeftHid == p.hid {
				return true, nil // 外した組そのもの
			}
			if r.LeftAt != nil && p.eff <= r.LeftAt.Unix() {
				return true, nil // 外すより前の組
			}
			if other == nil || other.State != "ok" || okCount() >= 2 {
				return false, nil // あとで [戻す]・空きで変わる。覚えない（4.2.4）
			}
			if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET state = 'ok', hid = $3, hid_eff = $4, left_hid = NULL, left_at = NULL
				WHERE home_node_id = $1 AND home_user_id = $2`, r.Node, r.Sub, p.hid, p.eff); err != nil {
				return false, err
			}
			h := p.hid
			r.State, r.Hid, r.HidEff, r.LeftHid, r.LeftAt = "ok", &h, p.eff, nil, nil
			auroraAudit(ctx, "home_linked", r.Node, &x, fmt.Sprintf("back to ok by pair %s", p.hid))
			return true, nil
		}
		return true, nil // cut：鯖B の管理者が戻すまで何もしない
	}
	lRow := func() *accountHome { return byKey[homeKey(lNode, lSub)] }
	for _, it := range set.items {
		if it.pair != nil {
			p := it.pair
			if seen[p.l.hash] && seen[p.q.hash] {
				continue
			}
			if p.cls == clsBad { // T3-1
				reject(p, "bad signature")
				continue
			}
			qRow, qExists, err := loadHomeRow(ctx, tx, p.qNode(), p.qSub(), false)
			if err != nil {
				return res, err
			}
			if !qExists { // T3-1b
				if away, err := relinkedAway(ctx, tx, p.qNode(), p.qSub()); err != nil {
					return res, err
				} else if away {
					reject(p, "moved away")
					continue
				}
			}
			if blocked, err := homeIsBlocked(ctx, tx, p.qNode()); err != nil { // T3-2
				return res, err
			} else if blocked {
				reject(p, "blocked")
				continue
			}
			// L が ok でない（外した・切られた）なら、外した組そのもの（left_hid ＝ この対の hid）でしか相手を覚えない。
			// 外したホームが別の相手と組んで、入口を作り直すのを防ぐ（付録 A.3。PR #47 見直し M-1）
			// （同じ相手と組み直したときは T3-7 で戻すので、相手がまだ X に無いときだけ）
			if l := lRow(); !qExists && l != nil && l.State != "ok" && (l.LeftHid == nil || *l.LeftHid != p.hid) {
				reject(p, "left home")
				continue
			}
			if p.cls != clsVerified { // T3-3
				if !qExists {
					if err := upsertPendingHome(ctx, tx, x, p, lNode, lSub); err != nil {
						return res, err
					}
				}
				reject(p, p.cls.String())
				continue
			}
			if qExists && qRow.UserID != x { // T3-4
				reject(p, "other account")
				continue
			}
			l := lRow()
			if l == nil {
				continue
			}
			if !qExists { // T3-5
				if okCount() >= 2 {
					reject(p, "limit")
					continue
				}
				tag, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display, kid, hid, hid_eff,
					added_by, added_via) VALUES ($1, $2, $3, $4, 'ok', FALSE, $5, $6, $7, 'cert', $8) ON CONFLICT DO NOTHING`,
					p.qNode(), p.qSub(), x, peerNameIn(lp, p.qNode()), p.kidOfQ(), p.hid, p.eff, lNode)
				if err != nil {
					return res, err
				}
				if tag.RowsAffected() != 1 {
					return res, errHomeRetry
				}
				if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_account_home_pending WHERE user_id = $1 AND home_node_id = $2 AND home_user_id = $3",
					x, p.qNode(), p.qSub()); err != nil {
					return res, err
				}
				h := p.hid
				nr := accountHome{Node: p.qNode(), Sub: p.qSub(), UserID: x, State: "ok", Hid: &h, HidEff: p.eff, AddedBy: "cert", AddedVia: lNode}
				byKey[homeKey(nr.Node, nr.Sub)] = &nr
				res.added = append(res.added, nameOr(peerNameIn(lp, p.qNode()), p.qNode()))
				auroraAudit(ctx, "home_linked", p.qNode(), &x, fmt.Sprintf("pair %s via %s", p.hid, lNode))
				stable, err := t37(l, &nr, p)
				if err != nil {
					return res, err
				}
				if stable {
					if err := remember(p.hashes()...); err != nil {
						return res, err
					}
				}
				continue
			}
			// T3-6：Q の行が X にある。対の 2 つの行それぞれに T3-7
			q := byKey[homeKey(p.qNode(), p.qSub())]
			s1, err := t37(l, q, p)
			if err != nil {
				return res, err
			}
			s2, err := t37(q, l, p)
			if err != nil {
				return res, err
			}
			if s1 && s2 {
				if err := remember(p.hashes()...); err != nil {
					return res, err
				}
			}
			continue
		}
		// T4：外す証明
		lv := it.leave
		if seen[lv.hash] {
			continue
		}
		if lv.cls != clsVerified { // T4-1（外す証明は出したホーム自身の署名 1 つなので、確かめられないものは悪いと同じ）
			auroraAudit(ctx, "home_rejected", lv.c.Iss, &x, "leave: "+lv.cls.String())
			continue
		}
		r := byKey[homeKey(lv.c.Iss, lv.sub)]
		if r == nil {
			continue // X に無い：何もしない（記録だけ）
		}
		hid, _ := uuid.Parse(lv.c.Hid)
		if r.State == "ok" && ((r.Hid != nil && *r.Hid == hid) || lv.c.Eff > r.HidEff) { // T4-2
			at := time.Unix(lv.c.Eff, 0)
			if _, err := tx.Exec(ctx, `UPDATE auth_aurora_account_homes SET state = 'left', left_hid = $3, left_at = $4
				WHERE home_node_id = $1 AND home_user_id = $2`, r.Node, r.Sub, hid, at); err != nil {
				return res, err
			}
			r.State, r.LeftHid, r.LeftAt = "left", &hid, &at
			res.revoke = append(res.revoke, r.Node)
			detail := "left " + hid.String()
			if okCount() == 0 {
				detail += " (home_none)"
			}
			auroraAudit(ctx, "home_left", r.Node, &x, detail)
		}
		if err := remember(lv.hash); err != nil { // T4-2・T4-3 はどちらも、あとで読んでも同じ
			return res, err
		}
	}
	if len(res.revoke) > 0 {
		// 表示のホームが外れたら、残ったホームに替える（4.5）
		dm, err := moveDisplayHome(ctx, tx, x)
		if err != nil {
			return res, err
		}
		res.display = dm
	}
	return res, nil
}

// upsertPendingHome は Q を X の待ちの行に置く（T3-3。Q の行がどこにも無いときだけ）。
func upsertPendingHome(ctx context.Context, tx pgx.Tx, x uuid.UUID, p *homePair, lNode string, lSub uuid.UUID) error {
	_, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_home_pending (user_id, home_node_id, home_user_id, hid, hid_eff, kid, certs, added_via, via_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (user_id, home_node_id, home_user_id) DO UPDATE SET hid = EXCLUDED.hid, hid_eff = EXCLUDED.hid_eff, kid = EXCLUDED.kid,
		  certs = EXCLUDED.certs, added_via = EXCLUDED.added_via, via_user_id = EXCLUDED.via_user_id, updated_at = now()
		WHERE auth_aurora_account_home_pending.hid_eff <= EXCLUDED.hid_eff`,
		x, p.qNode(), p.qSub(), p.hid, p.eff, p.kidOfQ(), p.certs(), lNode, lSub)
	return err
}

func peerNameIn(lp loginPeers, node string) string {
	if p, ok := lp.find(node); ok {
		return cleanDisplayText(p.Name, 64)
	}
	return ""
}

// finishHomeApply はコミットのあとにすること（外したホームのセッションを消す・足した帯）。
func finishHomeApply(ctx context.Context, x uuid.UUID, res homeApply) {
	for _, node := range res.revoke {
		if _, err := revokeSessions(ctx, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2)", x, node); err != nil {
			log.Printf("WARN: aurora home left: revoke sessions: %v", err)
		}
	}
	if len(res.added) > 0 {
		recordHomeAdded(ctx, x, res.added[len(res.added)-1])
	}
	auditDisplayMove(ctx, x, res.display)
}

// applyHomeCertsTo は T1-3 で、L の行があるアカウント X に当てはめる（トランザクションを開いて閉じる）。
func applyHomeCertsTo(ctx context.Context, x uuid.UUID, lNode string, lSub uuid.UUID, set *homeCertSet) error {
	if set.empty() {
		return nil
	}
	lp, _ := auroraLoginPeers(ctx)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if ok, err := lockAccount(ctx, tx, x); err != nil || !ok {
		return err
	}
	// 取るまでに L の行が動いた（付け替え・管理者）なら、やり直す
	if l, ok, err := loadHomeRow(ctx, tx, lNode, lSub, false); err != nil {
		return err
	} else if !ok || l.UserID != x {
		return errHomeRetry
	} else if l.State == "cut" {
		return nil // T1-2 をロックのあとで見直す：切られた L の名では何も当てはめない（PR #47 見直し L-1）
	}
	// T1-1 も見直す：止まったアカウントには当てはめない
	var (
		provider     sql.NullString
		accountState string
		status       sql.NullString
	)
	if err := tx.QueryRow(ctx, `SELECT u.provider, COALESCE(a.home_state, 'ok'), u.status FROM users u
		LEFT JOIN auth_aurora_accounts a ON a.user_id = u.id WHERE u.id = $1`, x).Scan(&provider, &accountState, &status); err != nil {
		return err
	}
	if st, _, _ := accountRefusal(provider, accountState, status.String); st != 0 {
		return nil
	}
	res, err := applyHomeCerts(ctx, tx, x, lNode, lSub, set, lp)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	finishHomeApply(ctx, x, res)
	return nil
}

// decideByPair は T2（L の行が無い）。決める対を探し、あれば X に L を足す（T2-2〜T2-8）。
// 決める対が無ければ handled = false（T2-1 へ）。
func decideByPair(ctx context.Context, v bReq, a auroraAssertion, lSub uuid.UUID, set *homeCertSet) (u sessionUser, handled bool, err error) {
	var (
		dp   *homePair
		pRow accountHome
	)
	for _, p := range set.pairs() {
		if p.cls == clsBad {
			continue
		}
		r, ok, err := loadHomeRow(ctx, dbAuth, p.qNode(), p.qSub(), false)
		if err != nil {
			return u, true, err
		}
		if ok {
			dp, pRow = p, r
			break
		}
	}
	if dp == nil {
		return u, false, nil
	}
	x := pRow.UserID
	lp, _ := auroraLoginPeers(ctx)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return u, true, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if ok, err := lockAccount(ctx, tx, x); err != nil {
		return u, true, err
	} else if !ok {
		return u, true, errHomeRetry
	}
	// 取ったあとで読み直す（P の行が動いた・L の行が先にできた）
	if r, ok, err := loadHomeRow(ctx, tx, dp.qNode(), dp.qSub(), true); err != nil {
		return u, true, err
	} else if !ok || r.UserID != x {
		return u, true, errHomeRetry
	} else {
		pRow = r
	}
	if _, ok, err := loadHomeRow(ctx, tx, v.Home, lSub, false); err != nil {
		return u, true, err
	} else if ok {
		return u, true, errHomeRetry // 同時のほかのログインが L の行を先に入れた。読み直して T1 へ
	}
	var (
		username, status, provider sql.NullString
		accountState               string
		createdAt                  time.Time
	)
	if err := tx.QueryRow(ctx, `SELECT u.username, u.status, u.provider, COALESCE(a.home_state, 'ok'), COALESCE(u.created_at, now())
		FROM auth_aurora_accounts a LEFT JOIN users u ON u.id = a.user_id WHERE a.user_id = $1`, x).Scan(&username, &status, &provider, &accountState, &createdAt); err != nil {
		return u, true, err
	}
	refuse := func(st int, why, msg string) (sessionUser, bool, error) {
		auroraAudit(ctx, "login_refused", v.Home, &x, why)
		return sessionUser{}, true, &assertionRefusal{st, msg}
	}
	if st, msg, why := accountRefusal(provider, accountState, status.String); st != 0 { // T2-2
		return refuse(st, why, msg)
	}
	if blocked, err := homeIsBlocked(ctx, tx, dp.qNode()); err != nil { // T2-3
		return u, true, err
	} else if blocked {
		return refuse(http.StatusForbidden, "pair with a blocked home", "このホームとの組は、この鯖では止めています。")
	}
	if dp.cls != clsVerified { // T2-4
		name := nameOr(peerNameIn(lp, dp.worstSide()), formatNodeID(dp.worstSide()))
		return refuse(http.StatusConflict, "pair: "+dp.cls.String(), fmt.Sprintf("この鯖の管理者が「%s」のログインの鍵を確かめるまでお待ちください。", name))
	}
	switch {
	case pRow.State == "cut": // T2-5
		return refuse(http.StatusForbidden, "pair with a cut home", "このホームとの組は、この鯖の管理者が外しています。")
	case pRow.State == "left" && (pRow.LeftHid == nil || *pRow.LeftHid != dp.hid): // T2-6
		return refuse(http.StatusForbidden, "pair with a left home (another pair)", "このホームとの組は、このアカウントから外されています。")
	}
	rows, err := loadAccountHomes(ctx, tx, x, true)
	if err != nil {
		return u, true, err
	}
	if len(entrances(rows)) >= 2 { // T2-7
		return refuse(http.StatusForbidden, "limit", "このアカウントのホームは、この鯖ではもう 2 つです。")
	}
	// T2-8：L を X に足す
	tag, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display, kid, hid, hid_eff,
		added_by, added_via) VALUES ($1, $2, $3, $4, 'ok', FALSE, $5, $6, $7, 'cert', $8) ON CONFLICT DO NOTHING`,
		v.Home, lSub, x, cleanDisplayText(v.HomeName, 64), dp.l.c.Kid, dp.hid, dp.eff, dp.qNode())
	if err != nil {
		return u, true, err
	}
	if tag.RowsAffected() != 1 {
		return u, true, errHomeRetry
	}
	if pRow.State == "ok" && dp.eff > pRow.HidEff {
		if _, err := tx.Exec(ctx, "UPDATE auth_aurora_account_homes SET hid = $3, hid_eff = $4 WHERE home_node_id = $1 AND home_user_id = $2",
			pRow.Node, pRow.Sub, dp.hid, dp.eff); err != nil {
			return u, true, err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_account_home_pending WHERE user_id = $1 AND home_node_id = $2 AND home_user_id = $3", x, v.Home, lSub); err != nil {
		return u, true, err
	}
	auroraAudit(ctx, "home_linked", v.Home, &x, fmt.Sprintf("pair %s via %s", dp.hid, dp.qNode()))
	res, err := applyHomeCerts(ctx, tx, x, v.Home, lSub, set, lp)
	if err != nil {
		return u, true, err
	}
	var lState string
	if err := tx.QueryRow(ctx, "SELECT state FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", v.Home, lSub).Scan(&lState); err != nil {
		return u, true, err
	}
	if lState == "ok" {
		// 入れたときだけ「入れるようになりました」の帯と最後に入った日（外す証明で断った L には出さない。PR #47 見直し M-2・L-3）
		res.added = append([]string{nameOr(cleanDisplayText(v.HomeName, 64), v.Home)}, res.added...)
		if _, err := tx.Exec(ctx, "UPDATE auth_aurora_account_homes SET last_login_at = now() WHERE home_node_id = $1 AND home_user_id = $2", v.Home, lSub); err != nil {
			return u, true, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return u, true, err
	}
	finishHomeApply(ctx, x, res)
	if lState != "ok" {
		var anyOK bool
		_ = dbAuth.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_account_homes WHERE user_id = $1 AND state = 'ok')", x).Scan(&anyOK)
		auroraAudit(ctx, "login_refused", v.Home, &x, "home "+lState)
		return sessionUser{}, true, &assertionRefusal{http.StatusForbidden, homeRowRefusal(lState, anyOK)}
	}
	_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_accounts SET last_login_at = now() WHERE user_id = $1`, x)
	gid, _ := uuid.Parse(a.Gid)
	return sessionUser{ID: x, Username: username.String, CreatedAt: createdAt, Home: v.Home, HomeSub: lSub, GrantID: gid}, true, nil
}

// ---- 鯖B の帯（3.7）：ホームが知らせてきた増やす予約・足したホーム ----

// recordHomeAdding はホーム from が許可の確かめで知らせてきた増やす予約を覚える（toName が空なら、from の知らせを取り下げる）。
func recordHomeAdding(ctx context.Context, userID uuid.UUID, from, fromName, toName string, at int64) {
	if toName == "" || at <= 0 {
		_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_account_home_notices SET adding_from = '', adding_from_name = '', adding_to_name = '', adding_at = NULL, updated_at = now()
			WHERE user_id = $1 AND adding_from = $2`, userID, from)
		return
	}
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_home_notices (user_id, adding_from, adding_from_name, adding_to_name, adding_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id) DO UPDATE SET adding_from = EXCLUDED.adding_from, adding_from_name = EXCLUDED.adding_from_name,
		  adding_to_name = EXCLUDED.adding_to_name, adding_at = EXCLUDED.adding_at, updated_at = now()`,
		userID, from, cleanDisplayText(fromName, 64), cleanDisplayText(toName, 64), time.Unix(at, 0))
}

// recordHomeAdded は、このアカウントにホームを足したことを覚える（帯を 1 回。予約の知らせは取り下げる）。
func recordHomeAdded(ctx context.Context, userID uuid.UUID, name string) {
	_, _ = dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_home_notices (user_id, added_name, added_at) VALUES ($1, $2, now())
		ON CONFLICT (user_id) DO UPDATE SET added_name = EXCLUDED.added_name, added_at = now(), adding_from = '', adding_from_name = '',
		  adding_to_name = '', adding_at = NULL, updated_at = now()`, userID, cleanDisplayText(name, 64))
}

// accountHomeNotices は /api/auth/me の aurora_move に足す、鯖B の増やすの帯。
func accountHomeNotices(ctx context.Context, userID uuid.UUID, out map[string]any) {
	var fromName, toName, added string
	var at, addedAt *time.Time
	if err := dbAuth.QueryRow(ctx, `SELECT adding_from_name, adding_to_name, adding_at, added_name, added_at FROM auth_aurora_account_home_notices WHERE user_id = $1`,
		userID).Scan(&fromName, &toName, &at, &added, &addedAt); err != nil {
		return
	}
	if toName != "" && at != nil && at.After(time.Now().Add(-time.Hour)) {
		out["home_adding"] = map[string]any{"home_name": fromName, "to_name": toName, "at": at.Unix()}
	}
	if added != "" && addedAt != nil {
		out["home_linked"] = map[string]any{"name": added}
	}
}

// ---- 鯖B のセキュリティ設定（3.7）：このアカウントのホーム ----

// pendingHome は待ちの行。
type pendingHome struct {
	Node     string
	Sub      uuid.UUID
	Hid      uuid.UUID
	Kid      string
	AddedVia string
	ViaSub   *uuid.UUID
	AddedAt  time.Time
}

func loadPendingHomes(ctx context.Context, q rowsQuerier, userID uuid.UUID) ([]pendingHome, error) {
	rows, err := q.Query(ctx, `SELECT home_node_id, home_user_id, hid, kid, added_via, via_user_id, added_at FROM auth_aurora_account_home_pending
		WHERE user_id = $1 ORDER BY added_at, home_node_id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingHome, error) {
		var p pendingHome
		err := r.Scan(&p.Node, &p.Sub, &p.Hid, &p.Kid, &p.AddedVia, &p.ViaSub, &p.AddedAt)
		return p, err
	})
}

// pendingCounts は待ちの行が救済の入口に数えるもの（そこから入れば本当に X に入れる。7.4・付録 A.8）か。
func pendingCounts(ctx context.Context, q singleRowQuerier, lp loginPeers, x uuid.UUID, rows []accountHome, p pendingHome) (bool, error) {
	if _, ok := lp.find(p.Node); !ok {
		return false, nil // 鯖B のログイン共有の相手に置かれていない（A.8 の 10）
	}
	if blocked, err := homeIsBlocked(ctx, q, p.Node); err != nil || blocked {
		return false, err // 待ちのホームを止めている（A.8 の 3）
	}
	var other uuid.UUID
	err := q.QueryRow(ctx, "SELECT user_id FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", p.Node, p.Sub).Scan(&other)
	if err == nil {
		return false, nil // ほかのアカウントとぶつかる（A.8 の 8）
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var kid string
	err = q.QueryRow(ctx, "SELECT kid FROM auth_aurora_peer_keys WHERE node_id = $1", p.Node).Scan(&kid)
	if err == nil && kid != p.Kid {
		return false, nil // 控えた鍵と違う（A.8 の 9）
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if len(entrances(rows)) >= 2 {
		return false, nil // A.8 の 7
	}
	for _, r := range rows {
		if r.Node != p.AddedVia || (p.ViaSub != nil && r.Sub != *p.ViaSub) {
			continue
		}
		if r.State != "ok" && !(r.State == "left" && r.LeftHid != nil && *r.LeftHid == p.Hid) {
			return false, nil // 相手が cut・別の組で left（A.8 の 4・6）
		}
		if blocked, err := homeIsBlocked(ctx, q, r.Node); err != nil || blocked {
			return false, err // 組の相手を止めている（A.8 の 2）
		}
		return true, nil
	}
	return false, nil // 相手の行が X に無い（A.8 の 11）
}

// homeNameOf はホーム鯖の名前（ログイン共有の相手の一覧から。無ければノード ID の表示）。
func homeNameOf(ctx context.Context, node string) string {
	if lp, err := auroraLoginPeers(ctx); err == nil {
		if n := peerNameIn(lp, node); n != "" {
			return n
		}
	}
	return formatNodeID(node)
}

// accountHomesHandler: GET /api/auth/aurora/account-homes → このアカウント（共通ログインのアカウント）のホーム（3.7 の鯖B のセキュリティ設定）。
// 外したホームも出す。待ちの行は「まだ入ってきていない」として分けて出す。
func accountHomesHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	resp := gin.H{"homes": []gin.H{}, "pending": []gin.H{}}
	rows, err := loadAccountHomes(ctx, dbAuth, userID, false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	var current string
	if sid, ok := currentSessionID(c); ok {
		_ = dbAuth.QueryRow(ctx, "SELECT home_node_id FROM auth_aurora_sessions WHERE session_id = $1", sid).Scan(&current)
	}
	lp, _ := auroraLoginPeers(ctx)
	name := func(node, stored string) string {
		if n := peerNameIn(lp, node); n != "" {
			return n
		}
		return nameOr(stored, formatNodeID(node))
	}
	list := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		h := gin.H{"name": name(r.Node, r.Name), "node_id_display": formatNodeID(r.Node), "state": r.State, "note": r.Note,
			"display": r.Display, "current": r.Node == current, "added_at": r.AddedAt.Unix()}
		if r.LastAt != nil {
			h["last_login_at"] = r.LastAt.Unix()
		}
		list = append(list, h)
	}
	resp["homes"] = list
	if pend, err := loadPendingHomes(ctx, dbAuth, userID); err == nil {
		pl := make([]gin.H, 0, len(pend))
		for _, p := range pend {
			pl = append(pl, gin.H{"name": name(p.Node, ""), "node_id_display": formatNodeID(p.Node), "added_at": p.AddedAt.Unix()})
		}
		resp["pending"] = pl
	}
	c.JSON(http.StatusOK, resp)
}

// accountHomesSeenHandler: POST /api/auth/aurora/account-homes/seen → 「鯖C からも入れるようになりました」を閉じる。
func accountHomesSeenHandler(c *gin.Context) {
	userID := c.MustGet("userUUID").(uuid.UUID)
	if _, err := dbAuth.Exec(c.Request.Context(), `UPDATE auth_aurora_account_home_notices SET added_name = '', added_at = NULL, updated_at = now() WHERE user_id = $1`, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存できませんでした。"})
		return
	}
	c.Status(http.StatusNoContent)
}
