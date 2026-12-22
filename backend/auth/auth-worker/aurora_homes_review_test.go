package main

import (
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// TestHomesFromOldVersion（PR #44 見直し L-2・L-8）：前の版（M4・M5）の DB を H1 が読む。
//   - 名前の違う UNIQUE (home_node_id, home_user_id) も pg_constraint から探して外す
//   - 前の版で付け替えたアカウント（accounts のホームの列が付け替え先）：付け替え先の行だけが写り、元からは 403
//   - 前の版の選ばなかったアカウント（ホームの列が印、supersedes.homes が NULL）：写さず、[選び直させる] で元のホームの行が戻る
func TestHomesFromOldVersion(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	if _, err := dbAuth.Exec(ctx, "ALTER TABLE auth_aurora_accounts ADD CONSTRAINT old_hand_made_home_unique UNIQUE (home_node_id, home_user_id)"); err != nil {
		t.Fatal(err)
	}
	if err := ensureHomesSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'auth_aurora_accounts'::regclass AND contype = 'u'`); n != 0 {
		t.Fatalf("UNIQUE left: %d", n)
	}
	// ほかの制約（主キー）は残す
	if n := scalar[int](t, ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'auth_aurora_accounts'::regclass AND contype = 'p'`); n != 1 {
		t.Fatalf("primary key: %d", n)
	}

	// 前の版で A → D に付け替えた X1：accounts の列は (D, d)、relinks に from (A, a)。ホームの行はまだ無い
	x1, asub, dsub := uuid.New(), uuid.New(), uuid.New()
	dpid, _ := auroraProviderID(e.d.node, dsub.String())
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider, provider_id, created_at) VALUES ($1, 'たろう@鯖D', $2, 'aurora', $2, now())`, x1, dpid); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name) VALUES ($1, $2, $3, '鯖D')`, x1, e.d.node, dsub); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_relinks (user_id, mid, from_node_id, from_user_id, from_name, to_node_id, to_user_id, to_name)
		VALUES ($1, $2, $3, $4, '鯖A', $5, $6, '鯖D')`, x1, uuid.New(), e.a.node, asub, e.d.node, dsub); err != nil {
		t.Fatal(err)
	}

	// 前の版（M4）の選ぶ画面で X2 を選び、Y2 を止めた：Y2 の accounts は印、users も印で止めてある。supersedes.homes は NULL
	x2 := newAuroraAccount(t, ctx, e.a.node, "はなこ@鯖A")
	y2 := newAuroraAccount(t, ctx, e.c.node, "はなこ@鯖C")
	ypid, _ := auroraProviderID(e.c.node, y2.homeUser.String())
	mark := supersededMark(y2.userID)
	for _, q := range []string{
		"DELETE FROM auth_aurora_account_homes WHERE user_id = $1",
		"UPDATE auth_aurora_accounts SET home_node_id = '" + mark + "', home_user_id = $1, home_state = 'superseded' WHERE user_id = $1",
		"UPDATE users SET provider_id = '" + mark + "', email = '" + mark + "', status = 'suspended' WHERE id = $1",
	} {
		if _, err := dbAuth.Exec(ctx, q, y2.userID); err != nil {
			t.Fatal(err)
		}
	}
	var resultID int64
	if err := dbAuth.QueryRow(ctx, `INSERT INTO auth_aurora_choice_results (user_id, kept_user_id, candidates, home_node_id, home_user_id, home_name, chain)
		VALUES ($1, $2, ARRAY[$2, $1]::uuid[], $3, $4, '鯖C', '{}') RETURNING id`, y2.userID, x2.userID, e.c.node, y2.homeUser).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_supersedes (user_id, result_id, kept_user_id, home_node_id, home_user_id, home_name, old_provider_id, old_status)
		VALUES ($1, $2, $3, $4, $5, '鯖C', $6, 'active')`, y2.userID, resultID, x2.userID, e.c.node, y2.homeUser, ypid); err != nil {
		t.Fatal(err)
	}

	// H1 を起動する（写しを 2 回流す）
	syncTestHomes(t, ctx)
	if err := ensureHomesSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", x1); n != 1 {
		t.Fatalf("X1 rows: %d", n)
	}
	if h, ok := homeRowOf(t, ctx, e.d.node, dsub); !ok || h.UserID != x1 || !h.Display {
		t.Fatalf("X1 D row: %+v %v", h, ok)
	}
	if u, err := e.login(e.d, "鯖D", dsub.String(), nil); err != nil || u.ID != x1 {
		t.Fatalf("X1 from D: %+v %v", u, err)
	}
	_, err := e.login(e.a, "鯖A", asub.String(), nil)
	refusedLogin(t, "X1 from A", err, http.StatusForbidden, "「鯖D」へ引っ越しました")

	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", y2.userID); n != 0 {
		t.Fatalf("Y2 copied: %d", n)
	}
	before := scalar[int](t, ctx, "SELECT count(*) FROM users")
	_, err = e.login(e.c, "鯖C", y2.homeUser.String(), nil)
	refusedLogin(t, "Y2 from C", err, http.StatusForbidden, "もう 1 つのアカウントを使うと選んだ")
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != before {
		t.Fatal("made a new account for a superseded home")
	}
	// [選び直させる]：古い記録（homes が NULL）から元のホームの行を戻す
	if w := callH(adminAuroraRechooseHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, gin.Param{Key: "id", Value: y2.userID.String()}); w.Code != 200 {
		t.Fatalf("rechoose: %d %s", w.Code, w.Body)
	}
	if h, ok := homeRowOf(t, ctx, e.c.node, y2.homeUser); !ok || h.UserID != y2.userID || !h.Display || h.State != "ok" || h.AddedBy != "first" {
		t.Fatalf("Y2 row after rechoose: %+v %v", h, ok)
	}
	if got := scalar[string](t, ctx, "SELECT provider_id || ' ' || status FROM users WHERE id = $1", y2.userID); got != ypid+" active" {
		t.Fatalf("Y2 users: %s", got)
	}
	if got := scalar[string](t, ctx, "SELECT home_node_id || ' ' || home_state FROM auth_aurora_accounts WHERE user_id = $1", y2.userID); got != e.c.node+" ok" {
		t.Fatalf("Y2 account: %s", got)
	}
	if u, err := e.login(e.c, "鯖C", y2.homeUser.String(), nil); err != nil || u.ID != y2.userID {
		t.Fatalf("Y2 from C after rechoose: %+v %v", u, err)
	}
	if u, err := e.login(e.a, "鯖A", x2.homeUser.String(), nil); err != nil || u.ID != x2.userID {
		t.Fatalf("X2 from A: %+v %v", u, err)
	}
}

// TestHomesRelinkVsFirstLogin（PR #44 見直し L-4・L-5・L-8）：同じ (D, d) について、鎖つき（A → D の付け替え）と
// 鎖なしの初めてのログインが同時に来ても、(D, d) の行は 1 つ、X の行も 1 つ。デッドロック・500 にならない（断るなら 409）。
func TestHomesRelinkVsFirstLogin(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	relinked := 0
	for n := 0; n < 30; n++ {
		x := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
		dsub := uuid.NewString()
		cert := certFor(t, e.a, x.homeUser.String(), e.d, dsub, e.eff)
		// 鎖の確かめ（鍵の読み取り）は先に済ませ、2 本を同時に走らせる
		as := auroraAssertion{Iss: e.d.node, Sub: dsub, Gid: uuid.NewString(), Name: "たろう"}
		ch := checkMoveChain(ctx, e.d.node, as, []string{cert})
		var wg sync.WaitGroup
		start := make(chan struct{})
		us := make([]sessionUser, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				var c *moveChainResult
				if i == 0 {
					c = ch
				}
				<-start
				if i == 1 {
					// 鎖なしのほうが速いので、少しずつ遅らせて、付け替えの書き込みと重なる時刻をなめる
					time.Sleep(time.Duration(n) * 300 * time.Microsecond)
				}
				us[i], errs[i] = findOrCreateAuroraAccount(ctx, bReq{Home: e.d.node, HomeName: "鯖D"}, as, c)
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err == nil {
				continue
			}
			var ae *assertionRefusal
			if !errors.As(err, &ae) || ae.status != http.StatusConflict {
				t.Fatalf("try %d, login %d: %v", n, i, err)
			}
		}
		if k := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", e.d.node, dsub); k != 1 {
			t.Fatalf("try %d: D rows %d", n, k)
		}
		if k := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", x.userID); k != 1 {
			t.Fatalf("try %d: X rows %d", n, k)
		}
		owner := scalar[uuid.UUID](t, ctx, "SELECT user_id FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", e.d.node, dsub)
		if owner == x.userID {
			relinked++
			if _, ok := homeRowOf(t, ctx, e.a.node, x.homeUser); ok {
				t.Fatalf("try %d: A row still there after relink", n)
			}
		} else if _, ok := homeRowOf(t, ctx, e.a.node, x.homeUser); !ok {
			t.Fatalf("try %d: A row lost without relink", n)
		}
		// 入れた方は、(D, d) の行の持ち主のアカウントに入っている
		for i, err := range errs {
			if err == nil && us[i].ID != owner {
				t.Fatalf("try %d, login %d: entered %s, row owner %s", n, i, us[i].ID, owner)
			}
		}
	}
	t.Logf("relinked %d / 30", relinked)
}
