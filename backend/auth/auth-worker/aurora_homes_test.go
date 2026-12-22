package main

// ホームの表（H1。Docs/AuroraLoginMultiHome.md 4.1）の試験。DB を使うので AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。
// H1 ではプロトコルを変えないので、2 つ目のホームの行は試験で直に入れる（足す証明は H4）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// addHomeRow は userID のアカウントに、ホームの行を直に足す（state は ok・left・cut）。
func addHomeRow(t *testing.T, ctx context.Context, userID uuid.UUID, node string, sub uuid.UUID, name, state string) {
	t.Helper()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display, added_by,
		left_at, cut_at) VALUES ($1, $2, $3, $4, $5, FALSE, 'cert', CASE WHEN $5 = 'left' THEN now() END, CASE WHEN $5 = 'cut' THEN now() END)`,
		node, sub, userID, name, state); err != nil {
		t.Fatal(err)
	}
}

// sessionFrom は u の、home から入ったセッション（共通ログイン）を作る。
func sessionFrom(t *testing.T, ctx context.Context, u uuid.UUID, home string) uuid.UUID {
	t.Helper()
	f := rescueFixture{ctx: ctx, t: t, home: home, userID: u}
	gid := uuid.New()
	sid, _ := f.addSession(&gid)
	return sid
}

func sessionAlive(t *testing.T, ctx context.Context, sid uuid.UUID) bool {
	t.Helper()
	return scalar[int](t, ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", sid) == 1
}

func homeRowOf(t *testing.T, ctx context.Context, node string, sub uuid.UUID) (accountHome, bool) {
	t.Helper()
	h, ok, err := loadHomeRow(ctx, dbAuth, node, sub, false)
	if err != nil {
		t.Fatal(err)
	}
	return h, ok
}

func refusedLogin(t *testing.T, what string, err error, status int, text string) {
	t.Helper()
	var ae *assertionRefusal
	if !errors.As(err, &ae) || ae.status != status || !strings.Contains(ae.msg, text) {
		t.Fatalf("%s: want %d %q, got %v", what, status, text, err)
	}
}

// TestHomesMigration：入れるとき、auth_aurora_accounts の行をホームの表に 1 行ずつ写す（表示のホーム。答えは home_note に）。
// 選ばなかったアカウントは写さない。起動のたびに流しても同じで、付け替えたあとの最初のホームをまた写さない。
func TestHomesMigration(t *testing.T) {
	ctx := testDB(t)
	home := randomNodeID(t)
	ins := func(state string) (uuid.UUID, uuid.UUID) {
		u, sub := uuid.New(), uuid.New()
		node := home
		if state == "superseded" {
			node, sub = supersededMark(u), u
		}
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name, home_state) VALUES ($1, $2, $3, '鯖A', $4)`,
			u, node, sub, state); err != nil {
			t.Fatal(err)
		}
		return u, sub
	}
	ok1, _ := ins("ok")
	gone, _ := ins("gone")
	moved, _ := ins("moved")
	rescued, _ := ins("rescued")
	sup, _ := ins("superseded")
	syncTestHomes(t, ctx)
	syncTestHomes(t, ctx)
	for u, want := range map[uuid.UUID]string{ok1: "ok//ok", gone: "ok/gone/ok", moved: "ok/moved/ok", rescued: "ok//rescued"} {
		got := scalar[string](t, ctx, `SELECT h.state || '/' || h.home_note || '/' || a.home_state FROM auth_aurora_account_homes h
			JOIN auth_aurora_accounts a ON a.user_id = h.user_id WHERE h.user_id = $1 AND h.display`, u)
		if got != want {
			t.Fatalf("%s: %s, want %s", u, got, want)
		}
		if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", u); n != 1 {
			t.Fatalf("rows %d", n)
		}
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", sup); n != 0 {
		t.Fatalf("superseded copied: %d", n)
	}
	// 付け替えたあと（行が別のホームになった）：もう一度流しても、凍らせた最初のホームは写さない
	d := randomNodeID(t)
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET home_node_id = $2 WHERE user_id = $1", ok1, d); err != nil {
		t.Fatal(err)
	}
	if err := ensureHomesSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", ok1); n != 1 {
		t.Fatalf("re-copied after relink: %d", n)
	}
}

// TestHomesLoginPerRow：ホームの行ごとの状態でログインを決める（T1）。表示名は作ったホームのまま。
// cut・left の行からは 403 で、新しいアカウントも作らない。入口が全部外れていれば [戻す] の文。
// ホームの答え（gone）はそのホームの行の home_note だけに書き、そのホームから入れれば消す（4.2.1・5.4）。
func TestHomesLoginPerRow(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	x := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
	csub := uuid.New()
	addHomeRow(t, ctx, x.userID, e.c.node, csub, "鯖C", "ok")
	users := func() int { return scalar[int](t, ctx, "SELECT count(*) FROM users") }
	before := users()

	u, err := e.login(e.c, "鯖C", csub.String(), nil)
	if err != nil || u.ID != x.userID || u.HomeSub != csub || u.Username != "たろう@鯖A" {
		t.Fatalf("login from the second home: %+v %v", u, err)
	}
	u, err = e.login(e.a, "鯖A", x.homeUser.String(), nil)
	if err != nil || u.ID != x.userID || u.HomeSub != x.homeUser {
		t.Fatalf("login from the first home: %+v %v", u, err)
	}

	// 鯖C から入ったセッションを作る直前に、鯖C の行が外された：セッションを作らない
	w, c := newGinContext()
	_ = w
	if _, _, err := issueTokens(c, sessionUser{ID: x.userID, Username: "たろう@鯖A", Home: e.c.node, HomeSub: csub, GrantID: uuid.New()}); err != nil {
		t.Fatalf("issue from ok row: %v", err)
	}
	e2 := rescueFixture{ctx: ctx, t: t, userID: x.userID}
	e2.exec("UPDATE auth_aurora_account_homes SET state = 'cut', cut_at = now() WHERE home_node_id = $1", e.c.node)
	if _, _, err := issueTokens(c, sessionUser{ID: x.userID, Username: "たろう@鯖A", Home: e.c.node, HomeSub: csub, GrantID: uuid.New()}); !errors.Is(err, errAuroraHomeRemoved) {
		t.Fatalf("issue from cut row: %v", err)
	}

	_, err = e.login(e.c, "鯖C", csub.String(), nil)
	refusedLogin(t, "cut", err, http.StatusForbidden, "管理者が外しています")
	e2.exec("UPDATE auth_aurora_account_homes SET state = 'left', left_at = now() WHERE home_node_id = $1", e.c.node)
	_, err = e.login(e.c, "鯖C", csub.String(), nil)
	refusedLogin(t, "left", err, http.StatusForbidden, "このアカウントから外されています")
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); err != nil {
		t.Fatalf("the other home still works: %v", err)
	}
	e2.exec("UPDATE auth_aurora_account_homes SET state = 'left', left_at = now() WHERE home_node_id = $1", e.a.node)
	_, err = e.login(e.a, "鯖A", x.homeUser.String(), nil)
	refusedLogin(t, "both left", err, http.StatusForbidden, "全部外れています")
	if n := users(); n != before {
		t.Fatalf("a new account was made: %d -> %d", before, n)
	}

	// ホームの答え：鯖A が「アカウントが無い」と答えたのは鯖A の行だけ
	e2.exec("UPDATE auth_aurora_account_homes SET state = 'ok', left_at = NULL, cut_at = NULL WHERE user_id = $1", x.userID)
	sa := sessionFrom(t, ctx, x.userID, e.a.node)
	sc := sessionFrom(t, ctx, x.userID, e.c.node)
	endAuroraUser(ctx, sa, auroraVerdict{aurora: true, home: e.a.node, revoke: "home: gone"})
	if h, _ := homeRowOf(t, ctx, e.a.node, x.homeUser); h.Note != "gone" || h.State != "ok" {
		t.Fatalf("A row: %+v", h)
	}
	if h, _ := homeRowOf(t, ctx, e.c.node, csub); h.Note != "" || h.State != "ok" {
		t.Fatalf("C row: %+v", h)
	}
	if sessionAlive(t, ctx, sa) || !sessionAlive(t, ctx, sc) {
		t.Fatal("only the session from A should end")
	}
	if s := scalar[string](t, ctx, "SELECT home_state FROM auth_aurora_accounts WHERE user_id = $1", x.userID); s != "ok" {
		t.Fatalf("account state: %s", s)
	}
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); err != nil {
		t.Fatal(err)
	}
	if h, _ := homeRowOf(t, ctx, e.a.node, x.homeUser); h.Note != "" {
		t.Fatalf("note not cleared: %+v", h)
	}
}

// TestHomesRelinkKeepsOtherHome：ホームが 2 つのアカウントの引っ越しの付け替え（M-8。7.5）は、元のホームの行だけを替え、
// もう片方の行とそのセッションは残す。表示のホームの行なら表示名も替わり、そうでなければ替わらない。
// 元の行が外れていれば（M-6）付け替えず 403、新しいアカウントも作らない。付け替えはホームの行ごとに戻せる（5.5）。
func TestHomesRelinkKeepsOtherHome(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx

	// 表示のホーム（鯖A）から鯖D へ
	x := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
	csub := uuid.New()
	addHomeRow(t, ctx, x.userID, e.c.node, csub, "鯖C", "ok")
	sa, sc := sessionFrom(t, ctx, x.userID, e.a.node), sessionFrom(t, ctx, x.userID, e.c.node)
	dsub := uuid.NewString()
	u, err := e.login(e.d, "鯖D", dsub, []string{certFor(t, e.a, x.homeUser.String(), e.d, dsub, e.eff)})
	if err != nil || u.ID != x.userID || u.Username != "たろう@鯖D" {
		t.Fatalf("relink: %+v %v", u, err)
	}
	if _, ok := homeRowOf(t, ctx, e.a.node, x.homeUser); ok {
		t.Fatal("A row still there")
	}
	if h, ok := homeRowOf(t, ctx, e.d.node, uuid.MustParse(dsub)); !ok || !h.Display || h.Hid != nil || h.HidEff == 0 {
		t.Fatalf("D row: %+v %v", h, ok)
	}
	if h, ok := homeRowOf(t, ctx, e.c.node, csub); !ok || h.UserID != x.userID || h.State != "ok" {
		t.Fatalf("C row: %+v", h)
	}
	if sessionAlive(t, ctx, sa) || !sessionAlive(t, ctx, sc) {
		t.Fatal("only the session from the old home should end")
	}
	if pid := scalar[string](t, ctx, "SELECT provider_id FROM users WHERE id = $1", x.userID); pid != e.d.node+":"+dsub {
		t.Fatalf("provider_id: %s", pid)
	}
	// もう片方のホーム（鯖C）からも入れる
	if u, err := e.login(e.c, "鯖C", csub.String(), nil); err != nil || u.ID != x.userID {
		t.Fatalf("login from C after relink: %+v %v", u, err)
	}
	// 付け替えた元 (鯖A, a) からは 403（T0）
	_, err = e.login(e.a, "鯖A", x.homeUser.String(), nil)
	refusedLogin(t, "relinked from", err, http.StatusForbidden, "引っ越しました")

	// 付け替えを行ごとに戻す（5.5）：鯖D の行が鯖A に戻り、鯖D から入ったセッションだけが消える
	sd := sessionFrom(t, ctx, x.userID, e.d.node)
	sc2 := sessionFrom(t, ctx, x.userID, e.c.node)
	rid := scalar[int64](t, ctx, "SELECT id FROM auth_aurora_relinks WHERE user_id = $1", x.userID)
	p := gin.Param{Key: "id", Value: x.userID.String()}
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]any{"admin_password": "admin-password", "relink_id": rid}, p); w.Code != 200 {
		t.Fatalf("undo: %d %s", w.Code, w.Body)
	}
	if h, ok := homeRowOf(t, ctx, e.a.node, x.homeUser); !ok || !h.Display || h.Hid != nil || h.HidEff == 0 {
		t.Fatalf("A row after undo: %+v %v", h, ok)
	}
	if sessionAlive(t, ctx, sd) || !sessionAlive(t, ctx, sc2) {
		t.Fatal("undo should end only the sessions from D")
	}
	if n := scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", x.userID); n != "たろう@鯖A" {
		t.Fatalf("name after undo: %s", n)
	}

	// 表示のホームでない行（鯖C）を鯖D へ付け替える：表示名は変えない
	y := newAuroraAccount(t, ctx, e.a.node, "はなこ@鯖A")
	ycsub := uuid.New()
	addHomeRow(t, ctx, y.userID, e.c.node, ycsub, "鯖C", "ok")
	ydsub := uuid.NewString()
	u, err = e.login(e.d, "鯖D", ydsub, []string{certFor(t, e.c, ycsub.String(), e.d, ydsub, e.eff)})
	if err != nil || u.ID != y.userID || u.Username != "はなこ@鯖A" {
		t.Fatalf("relink of the second home: %+v %v", u, err)
	}
	if n := scalar[string](t, ctx, "SELECT username || ' ' || provider_id FROM users WHERE id = $1", y.userID); n != "はなこ@鯖A "+e.a.node+":"+y.homeUser.String() {
		t.Fatalf("users after relinking a non-display home: %s", n)
	}
	if h, ok := homeRowOf(t, ctx, e.a.node, y.homeUser); !ok || !h.Display {
		t.Fatalf("display row: %+v", h)
	}

	// M-6：元の行が外れている（本人が外した）：付け替えず 403、作らない
	z := newAuroraAccount(t, ctx, e.a.node, "じろう@鯖A")
	zcsub := uuid.New()
	addHomeRow(t, ctx, z.userID, e.c.node, zcsub, "鯖C", "left")
	before := scalar[int](t, ctx, "SELECT count(*) FROM users")
	zdsub := uuid.NewString()
	_, err = e.login(e.d, "鯖D", zdsub, []string{certFor(t, e.c, zcsub.String(), e.d, zdsub, e.eff)})
	refusedLogin(t, "M-6", err, http.StatusForbidden, "外されています")
	if n := scalar[int](t, ctx, "SELECT count(*) FROM users"); n != before {
		t.Fatal("made a new account")
	}
	if h, ok := homeRowOf(t, ctx, e.c.node, zcsub); !ok || h.State != "left" {
		t.Fatalf("left row changed: %+v", h)
	}
}

// TestHomesReturnMove：A → C → A と戻る引っ越し（M-8 の returned_at。8 回目 M-1・9 回目 S-1）。
// 戻ったあと鯖A から入れ、鯖C からは 403。C → A を戻すと、鯖A はまた「付け替えた元」になり 403。
func TestHomesReturnMove(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	w := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
	csub := uuid.NewString()
	ac := certFor(t, e.a, w.homeUser.String(), e.c, csub, e.eff)
	if u, err := e.login(e.c, "鯖C", csub, []string{ac}); err != nil || u.ID != w.userID {
		t.Fatalf("A→C: %+v %v", u, err)
	}
	ca := certFor(t, e.c, csub, e.a, w.homeUser.String(), e.eff+10)
	if u, err := e.login(e.a, "鯖A", w.homeUser.String(), []string{ac, ca}); err != nil || u.ID != w.userID {
		t.Fatalf("C→A: %+v %v", u, err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1 AND returned_at IS NOT NULL AND from_node_id = $2", w.userID, e.a.node); n != 1 {
		t.Fatalf("returned_at not set: %d", n)
	}
	if u, err := e.login(e.a, "鯖A", w.homeUser.String(), nil); err != nil || u.ID != w.userID {
		t.Fatalf("next login from A: %+v %v", u, err)
	}
	_, err := e.login(e.c, "鯖C", csub, nil)
	refusedLogin(t, "C after return", err, http.StatusForbidden, "引っ越しました")
	// C → A を戻す：(鯖A, a) は行が無くなり、A→C の記録がまた開く
	p := gin.Param{Key: "id", Value: w.userID.String()}
	if r := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]any{"admin_password": "admin-password"}, p); r.Code != 200 {
		t.Fatalf("undo: %d %s", r.Code, r.Body)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1 AND returned_at IS NOT NULL", w.userID); n != 0 {
		t.Fatalf("returned_at not cleared: %d", n)
	}
	_, err = e.login(e.a, "鯖A", w.homeUser.String(), nil)
	refusedLogin(t, "A after undoing the return", err, http.StatusForbidden, "引っ越しました")
	if u, err := e.login(e.c, "鯖C", csub, nil); err != nil || u.ID != w.userID {
		t.Fatalf("C after undo: %+v %v", u, err)
	}
}

// TestHomesRescue：救済は、入口になっているホーム全部に 7 日以上届いていないときだけ（7.4）。left・cut は数えない。
// 入口が 0 のときは、いちばん遅く外した時刻から 7 日で開く。
func TestHomesRescue(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	a, c := randomNodeID(t), randomNodeID(t)
	admin := uuid.New()
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	try := func(u uuid.UUID) error {
		_, err := rescueAccount(ctx, u, admin, randomLoginID(t, "taro"), string(hash), "test", time.Now())
		return err
	}
	refused := func(what string, err error, text string) {
		t.Helper()
		rr, ok := err.(*rescueRefusal)
		if !ok || rr.status != http.StatusForbidden || !strings.Contains(rr.msg, text) {
			t.Fatalf("%s: want 403 %q, got %v", what, text, err)
		}
	}
	setOK := func(node string, ago time.Duration) {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, $2)
			ON CONFLICT (node_id) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at`, node, time.Now().Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	x := newAuroraAccount(t, ctx, a, "たろう@A")
	addHomeRow(t, ctx, x.userID, c, uuid.New(), "鯖C", "ok")
	setOK(a, 20*24*time.Hour)
	setOK(c, time.Hour)
	refused("C reachable", try(x.userID), "ホーム「鯖C」")
	setOK(c, 8*24*time.Hour)
	if err := try(x.userID); err != nil {
		t.Fatalf("both homes unreachable for 7 days: %v", err)
	}

	// 届いている鯖C の行が外れている（cut）なら、数えない
	y := newAuroraAccount(t, ctx, a, "はなこ@A")
	addHomeRow(t, ctx, y.userID, c, uuid.New(), "鯖C", "cut")
	setOK(c, time.Hour)
	if err := try(y.userID); err != nil {
		t.Fatalf("cut home should not count: %v", err)
	}

	// 入口が 0：外した時刻から 7 日
	z := newAuroraAccount(t, ctx, a, "じろう@A")
	addHomeRow(t, ctx, z.userID, c, uuid.New(), "鯖C", "cut")
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET state = 'left', left_at = now() - interval '9 days' WHERE user_id = $1 AND home_node_id = $2", z.userID, a); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET cut_at = now() - interval '2 days' WHERE user_id = $1 AND home_node_id = $2", z.userID, c); err != nil {
		t.Fatal(err)
	}
	refused("no entrance, cut 2 days ago", try(z.userID), "全部外れています")
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET cut_at = now() - interval '8 days' WHERE user_id = $1 AND home_node_id = $2", z.userID, c); err != nil {
		t.Fatal(err)
	}
	if err := try(z.userID); err != nil {
		t.Fatalf("no entrance for 8 days: %v", err)
	}
}

// TestHomesConcurrentFirstLogin：同じ人の初めてのログインが同時に 2 本来ても、アカウントもホームの行も 1 つで、どちらも入れる（4.2.5）。
func TestHomesConcurrentFirstLogin(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	v := bReq{Home: e.c.node, HomeName: "鯖C"}
	fails := 0
	for n := 0; n < 20; n++ {
		sub := uuid.NewString()
		var wg sync.WaitGroup
		ids := make([]uuid.UUID, 2)
		errs := make([]error, 2)
		for i := range ids {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				u, err := findOrCreateAuroraAccount(ctx, v, auroraAssertion{Iss: e.c.node, Sub: sub, Gid: uuid.NewString(), Name: "ななこ"}, nil)
				ids[i], errs[i] = u.ID, err
			}(i)
		}
		wg.Wait()
		for i := range ids {
			if errs[i] != nil || ids[i] != ids[0] {
				fails++
				t.Logf("try %d: %v %v %v", n, ids, errs[0], errs[1])
			}
		}
		if k := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", e.c.node, sub); k != 1 {
			t.Fatalf("home rows: %d", k)
		}
		if k := scalar[int](t, ctx, "SELECT count(*) FROM users WHERE provider_id = $1", e.c.node+":"+sub); k != 1 {
			t.Fatalf("users: %d", k)
		}
	}
	if fails > 0 {
		t.Fatalf("concurrent first logins failed: %d / 40", fails)
	}
}

// TestHomesSupersedeKeepsAllRows：選ばなかったアカウントのホームの行は全部 auth_aurora_supersedes に移し（どのホームからも 403）、
// 戻すと全部（状態と組も）戻る。新しいアカウントの数の上限は、ホームの行でなくアカウントで数える。
func TestHomesSupersedeKeepsAllRows(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	x := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
	csub, hid := uuid.New(), uuid.New()
	addHomeRow(t, ctx, x.userID, e.c.node, csub, "鯖C", "left")
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET left_hid = $2, hid = $2, hid_eff = 123 WHERE home_node_id = $1", e.c.node, hid); err != nil {
		t.Fatal(err)
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	accts, err := lockAccounts(ctx, tx, []uuid.UUID{x.userID})
	if err != nil {
		t.Fatal(err)
	}
	var resultID int64
	if err := tx.QueryRow(ctx, `INSERT INTO auth_aurora_choice_results (user_id, kept_user_id, candidates, home_node_id, home_user_id, chain)
		VALUES ($1, $1, '{}', $2, $3, '{}') RETURNING id`, x.userID, e.a.node, x.homeUser).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := supersedeAccount(ctx, tx, accts[x.userID], resultID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1", x.userID); n != 0 {
		t.Fatalf("rows left: %d", n)
	}
	for _, l := range []struct {
		s   testServer
		sub uuid.UUID
	}{{e.a, x.homeUser}, {e.c, csub}} {
		_, err := e.login(l.s, "鯖", l.sub.String(), nil)
		refusedLogin(t, "superseded home", err, http.StatusForbidden, "もう 1 つのアカウントを使うと選んだ")
	}
	tx, err = dbAuth.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreSuperseded(ctx, tx, resultID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if h, ok := homeRowOf(t, ctx, e.c.node, csub); !ok || h.State != "left" || h.LeftHid == nil || *h.LeftHid != hid || h.HidEff != 123 {
		t.Fatalf("C row after restore: %+v %v", h, ok)
	}
	if h, ok := homeRowOf(t, ctx, e.a.node, x.homeUser); !ok || !h.Display || h.State != "ok" {
		t.Fatalf("A row after restore: %+v %v", h, ok)
	}

	// 数の上限：ホームが 2 つのアカウントでも 1 と数える
	n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_aurora_accounts WHERE home_state <> 'rescued'")
	aurora.maxAccts = n + 1
	if _, err := e.login(e.d, "鯖D", uuid.NewString(), nil); err != nil {
		t.Fatalf("one more account within the limit: %v", err)
	}
	_, err = e.login(e.d, "鯖D", uuid.NewString(), nil)
	refusedLogin(t, "limit", err, http.StatusForbidden, "新しいアカウントを作れません")
}

// TestHomesAdminList：管理画面のアカウントの一覧に、ホームの行（状態・どのホームで断ったか）が出る。
func TestHomesAdminList(t *testing.T) {
	e := newChoiceEnv(t)
	ctx := e.ctx
	setWatchStarted(t, ctx, 30*24*time.Hour)
	x := newAuroraAccount(t, ctx, e.a.node, "たろう@鯖A")
	addHomeRow(t, ctx, x.userID, e.c.node, uuid.New(), "鯖C", "ok")
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '20 days'), ($2, now())`, e.a.node, e.c.node); err != nil {
		t.Fatal(err)
	}
	w := callH(adminAuroraAccountsHandler, e.adminID, nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{`"homes":[{`, `"name":"鯖C"`, `"rescue_problem_home":"鯖C"`, `"display":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("list lacks %s: %s", want, body)
		}
	}
}

// newGinContext はハンドラーの外で issueTokens を呼ぶための文脈。
func newGinContext() (*httptest.ResponseRecorder, *gin.Context) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	return w, c
}
