package main

// 同じアカウントに鎖の引っ越し元の行が 2 つあるとき（表 M の M-3。PR #44 再見直し N-1・N-2）の試験。
// DB を使うので AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestChooseSameAccountTwoRows(t *testing.T) {
	e := newChoiceEnv(t)
	// X に鯖A と鯖C の行（どちらも ok）。鎖は A → C → D
	x := newAuroraAccount(t, e.ctx, e.a.node, "はなこ@鯖A")
	csub := uuid.New()
	addHomeRow(t, e.ctx, x.userID, e.c.node, csub, "鯖C", "ok")
	dsub := uuid.NewString()
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, csub.String(), e.eff), certFor(t, e.c, csub.String(), e.d, dsub, e.eff)}
	rows := func() string {
		return scalar[string](t, e.ctx, `SELECT string_agg(home_node_id || ':' || state, ',' ORDER BY home_node_id) FROM auth_aurora_account_homes WHERE user_id = $1`, x.userID)
	}
	before := rows()

	// L の行が無い：403・付け替えない・作らない（N-2）
	n0 := scalar[int](t, e.ctx, "SELECT count(*) FROM users")
	if _, err := e.login(e.d, "鯖D", dsub, chain); !choiceRefused(err, 403, "管理者に") {
		t.Fatalf("two rows of one account: %v", err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created an account")
	}
	if r := rows(); r != before || strings.Contains(r, e.d.node) {
		t.Fatalf("relinked: %s", r)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE user_id = $1 AND kind = 'move_rejected'", x.userID); n == 0 {
		t.Fatal("no audit")
	}

	// L の行がある（M-4）：L で入り、X は候補に出さない（N-1）
	y := newAuroraAccount(t, e.ctx, e.d.node, "はなこ@鯖D")
	chainY := []string{certFor(t, e.a, x.homeUser.String(), e.c, csub.String(), e.eff), certFor(t, e.c, csub.String(), e.d, y.homeUser.String(), e.eff)}
	if u, err := e.login(e.d, "鯖D", y.homeUser.String(), chainY); err != nil || u.ID != y.userID {
		t.Fatalf("login as L: %+v %v", u, err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 0 {
		t.Fatal("offered an account with two old rows")
	}

	// 前に出した候補が [X, X]（重なり）でも、選ぶ画面は 500 にならず、X を選ばせない
	sid := e.session(y.userID, e.d.node)
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_choices (user_id, home_node_id, home_user_id, home_name, candidates, chain)
		VALUES ($1, $2, $3, '鯖D', $4, $5)`, y.userID, e.d.node, y.homeUser, []uuid.UUID{x.userID, x.userID}, chainY); err != nil {
		t.Fatal(err)
	}
	for _, keep := range []uuid.UUID{x.userID, y.userID} {
		if w := callAs(choicePostHandler, y.userID, sid, map[string]string{"keep": keep.String()}); w.Code != 409 {
			t.Fatalf("keep %v with [X, X]: %d %s", keep == x.userID, w.Code, w.Body)
		}
		if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_choices (user_id, home_node_id, home_user_id, home_name, candidates, chain)
			VALUES ($1, $2, $3, '鯖D', $4, $5) ON CONFLICT (user_id) DO NOTHING`, y.userID, e.d.node, y.homeUser, []uuid.UUID{x.userID, x.userID}, chainY); err != nil {
			t.Fatal(err)
		}
	}
	if r := rows(); r != before {
		t.Fatalf("X changed: %s", r)
	}
	if s := e.state(y.userID); strings.Contains(s, "superseded") {
		t.Fatalf("Y superseded: %s", s)
	}

	// 行が 1 つのアカウントは、今までどおり候補に出る。2 つあるアカウントは出さない
	ok := func(id uuid.UUID) relinkCandidate {
		return relinkCandidate{UserID: id, RowState: "ok", Provider: sql.NullString{String: "aurora", Valid: true}, Status: sql.NullString{String: "active", Valid: true}}
	}
	z := uuid.New()
	if got := usableCandidates([]relinkCandidate{ok(x.userID), ok(z), ok(x.userID)}); len(got) != 1 || got[0] != z {
		t.Fatalf("two rows: %v", got)
	}
	if got := usableCandidates([]relinkCandidate{{UserID: x.userID, RowState: "ok", Provider: sql.NullString{String: "aurora", Valid: true}, Status: sql.NullString{String: "active", Valid: true}}}); len(got) != 1 {
		t.Fatalf("single row: %v", got)
	}
}
