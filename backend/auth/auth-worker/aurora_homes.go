package main

// 鯖B（ログインを受ける側）：1 つのアカウントに複数のホーム（Docs/AuroraLoginMultiHome.md 4.1・8 章）。
//
// 入口になるホーム 1 つにつき 1 行（auth_aurora_account_homes）。同じホームの同じ人は、鯖B の中で 1 つのアカウントにしか付かない（主キー）。
// auth_aurora_accounts はアカウントごとの状態（rescued・superseded）だけに使い、ホームの列（home_node_id・home_user_id・home_name）は
// 最初のホームのまま凍らせて、読み書きに使わない（4.1。見直し S-5）。
//
// 行の状態（4.2.1）：ok（入口）・left（本人がそのホームで外した）・cut（鯖B の管理者が外した）。
// home_note はホームの答え（gone・revoked・moved）。判断は ok と同じで、表示と救済の文に使う。

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const homesSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_aurora_account_homes (
    home_node_id  TEXT NOT NULL,
    home_user_id  UUID NOT NULL,
    user_id       UUID NOT NULL,
    home_name     TEXT NOT NULL DEFAULT '',
    state         TEXT NOT NULL DEFAULT 'ok',
    home_note     TEXT NOT NULL DEFAULT '',
    display       BOOLEAN NOT NULL DEFAULT FALSE,
    kid           TEXT NOT NULL DEFAULT '',
    hid           UUID,
    hid_eff       BIGINT NOT NULL DEFAULT 0,
    left_hid      UUID,
    added_by      TEXT NOT NULL DEFAULT 'first',
    added_via     TEXT NOT NULL DEFAULT '',
    added_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_login_at TIMESTAMPTZ,
    left_at       TIMESTAMPTZ,
    cut_at        TIMESTAMPTZ,
    cut_by        UUID,
    cut_note      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (home_node_id, home_user_id)
);
CREATE INDEX IF NOT EXISTS auth_aurora_account_homes_user_idx ON auth_aurora_account_homes (user_id);
CREATE UNIQUE INDEX IF NOT EXISTS auth_aurora_account_homes_display_idx ON auth_aurora_account_homes (user_id) WHERE display;
-- 表示のホームを替えた行（次にそのホームから入ったとき表示名を替える。4.5。H5）
ALTER TABLE auth_aurora_account_homes ADD COLUMN IF NOT EXISTS display_pending BOOLEAN NOT NULL DEFAULT FALSE;
-- 付け替えた元へ戻る引っ越し（A → C → A）で閉じた記録（4.2.1 の「付け替えた元」。8 回目 M-1）
ALTER TABLE auth_aurora_relinks ADD COLUMN IF NOT EXISTS returned_at TIMESTAMPTZ;
-- 選ばなかったアカウントのホームの行（全部。戻すときに入れ直す。M4 の行は home_node_id などの 1 つだけ）
ALTER TABLE auth_aurora_supersedes ADD COLUMN IF NOT EXISTS homes JSONB;
-- ホームの列は凍らせて使わないので、UNIQUE は外す（同じホームの同じ人は、ホームの表の主キーで 1 つ）。
-- 名前によらず、(home_node_id, home_user_id) の UNIQUE を pg_constraint から探して消す（手で作り直した DB でも。PR #44 見直し L-2）
DO $$
DECLARE c RECORD;
BEGIN
    FOR c IN
        SELECT con.conname FROM pg_constraint con
        WHERE con.conrelid = 'auth_aurora_accounts'::regclass AND con.contype = 'u'
          AND (SELECT array_agg(att.attname::text ORDER BY att.attname)
               FROM unnest(con.conkey) k JOIN pg_attribute att ON att.attrelid = con.conrelid AND att.attnum = k)
              = ARRAY['home_node_id', 'home_user_id']
    LOOP
        EXECUTE format('ALTER TABLE auth_aurora_accounts DROP CONSTRAINT IF EXISTS %I', c.conname);
    END LOOP;
END $$;
`

// syncAccountHomesSQL は、ホームの行が 1 つも無いアカウントの、最初のホームを写す（入れるとき。起動のたびに流しても同じ）。
// 選ばなかったアカウント（superseded。ホームは印か、auth_aurora_supersedes にある）は写さない。
// ホームの答え（gone・revoked・moved）は行の home_note に移し、アカウントの状態は ok にする（4.1）。
const syncAccountHomesSQL = `
INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, home_note, display, added_by, added_at, last_login_at)
SELECT a.home_node_id, a.home_user_id, a.user_id, a.home_name, 'ok',
       CASE WHEN a.home_state IN ('gone', 'revoked', 'moved') THEN a.home_state ELSE '' END, TRUE, 'first', a.created_at, a.last_login_at
FROM auth_aurora_accounts a
WHERE a.home_state <> 'superseded' AND a.home_node_id NOT LIKE 'superseded:%'
  AND NOT EXISTS (SELECT 1 FROM auth_aurora_account_homes h WHERE h.user_id = a.user_id)
ON CONFLICT DO NOTHING;
UPDATE auth_aurora_accounts SET home_state = 'ok' WHERE home_state IN ('gone', 'revoked', 'moved');
`

func ensureHomesSchema(ctx context.Context) error {
	if _, err := dbAuth.Exec(ctx, homesSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, homeBSchemaSQL); err != nil {
		return err
	}
	if _, err := dbAuth.Exec(ctx, moveBlocksSchemaSQL); err != nil {
		return err
	}
	_, err := dbAuth.Exec(ctx, syncAccountHomesSQL)
	return err
}

// accountHome はホームの表の 1 行。
type accountHome struct {
	Node     string
	Sub      uuid.UUID
	UserID   uuid.UUID
	Name     string
	State    string // ok | left | cut
	Note     string // '' | gone | revoked | moved
	Display  bool
	Kid      string
	Hid      *uuid.UUID
	HidEff   int64
	LeftHid  *uuid.UUID
	AddedBy  string
	AddedVia string
	AddedAt  time.Time
	LastAt   *time.Time
	LeftAt   *time.Time
	CutAt    *time.Time
	CutNote  string
}

const accountHomeCols = `h.home_node_id, h.home_user_id, h.user_id, h.home_name, h.state, h.home_note, h.display, h.kid, h.hid, h.hid_eff,
	h.left_hid, h.added_by, h.added_via, h.added_at, h.last_login_at, h.left_at, h.cut_at, h.cut_note`

func scanAccountHome(r pgx.Row) (accountHome, error) {
	var h accountHome
	err := r.Scan(&h.Node, &h.Sub, &h.UserID, &h.Name, &h.State, &h.Note, &h.Display, &h.Kid, &h.Hid, &h.HidEff,
		&h.LeftHid, &h.AddedBy, &h.AddedVia, &h.AddedAt, &h.LastAt, &h.LeftAt, &h.CutAt, &h.CutNote)
	return h, err
}

type rowsQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// loadAccountHomes はアカウントのホームの行（表示のホームを先に）。lock なら FOR UPDATE。
func loadAccountHomes(ctx context.Context, q rowsQuerier, userID uuid.UUID, lock bool) ([]accountHome, error) {
	sql := `SELECT ` + accountHomeCols + ` FROM auth_aurora_account_homes h WHERE h.user_id = $1 ORDER BY h.display DESC, h.added_at, h.home_node_id`
	if lock {
		sql += " FOR UPDATE"
	}
	rows, err := q.Query(ctx, sql, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (accountHome, error) { return scanAccountHome(r) })
}

// loadHomeRow は (node, sub) の行。無ければ ok=false。
func loadHomeRow(ctx context.Context, q singleRowQuerier, node string, sub uuid.UUID, lock bool) (accountHome, bool, error) {
	sql := `SELECT ` + accountHomeCols + ` FROM auth_aurora_account_homes h WHERE h.home_node_id = $1 AND h.home_user_id = $2`
	if lock {
		sql += " FOR UPDATE"
	}
	h, err := scanAccountHome(q.QueryRow(ctx, sql, node, sub))
	if errors.Is(err, pgx.ErrNoRows) {
		return h, false, nil
	}
	return h, err == nil, err
}

// displayHomeOf はアカウントの表示のホーム（無ければ ok=false。選ばなかったアカウントなど）。
func displayHomeOf(ctx context.Context, q singleRowQuerier, userID uuid.UUID) (accountHome, bool, error) {
	h, err := scanAccountHome(q.QueryRow(ctx, `SELECT `+accountHomeCols+` FROM auth_aurora_account_homes h WHERE h.user_id = $1
		ORDER BY h.display DESC, h.added_at, h.home_node_id LIMIT 1`, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return h, false, nil
	}
	return h, err == nil, err
}

// entrances は入口に数える行（ok）。
func entrances(hs []accountHome) []accountHome {
	var out []accountHome
	for _, h := range hs {
		if h.State == "ok" {
			out = append(out, h)
		}
	}
	return out
}

// lastRemovedAt は left・cut の行のうち、いちばん遅く外した時刻（入口が 0 のときの救済の数え始め。7.4）。
func lastRemovedAt(hs []accountHome) *time.Time {
	var last *time.Time
	for _, h := range hs {
		for _, t := range []*time.Time{h.LeftAt, h.CutAt} {
			if t != nil && (last == nil || t.After(*last)) {
				tt := *t
				last = &tt
			}
		}
	}
	return last
}

// isUniqueViolation は主キー・UNIQUE に当たったエラーか（同時の操作。409 にしてよいのはこれだけ。PR #44 見直し L-7）。
func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// removedHomeMsg は、外した行（left・cut）のホームから入ろうとした・付け替えようとしたときの断り（T1-3・表 M の M-6）。
const removedHomeMsg = "このホームは、このアカウントから外されています。"

// homeRowRefusal は、その行から入れないときの断り（4.2.3 の T1-2・T1-3）。入れるなら空。
func homeRowRefusal(state string, anyEntrance bool) string {
	switch state {
	case "cut":
		return "このホームは、この鯖の管理者が外しています。"
	case "left":
		if !anyEntrance {
			return "このアカウントの入口は、この鯖では全部外れています。この鯖の管理者に［戻す］を頼んでください（いちばん遅く外した日から 7 日たつと救済も頼めます）。"
		}
		return removedHomeMsg
	}
	return ""
}
