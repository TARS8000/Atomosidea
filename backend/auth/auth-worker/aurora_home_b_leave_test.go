package main

// 鯖B：ホームが外れる（Docs/AuroraLoginMultiHome.md 4.5・5.1・5.3・7.4・付録 A.4。H5）の試験。DB を使う。

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// liveSessions は x の、home から入ったセッション（消されていないもの）の数。
func (h *hbEnv) liveSessions(x uuid.UUID, home string) int {
	return scalar[int](h.t, h.ctx, `SELECT count(*) FROM auth_sessions s JOIN auth_aurora_sessions a ON a.session_id = s.id
		WHERE a.user_id = $1 AND a.home_node_id = $2`, x, home)
}

func (h *hbEnv) username(x uuid.UUID) string {
	return scalar[string](h.t, h.ctx, "SELECT COALESCE(username, '') FROM users WHERE id = $1", x)
}

// twoHomes は鯖A（表示のホーム）と鯖C（鯖A の証明で足した）の 2 つのホームを持つアカウント X。
func (h *hbEnv) twoHomes() (uuid.UUID, who, who, uuid.UUID) {
	h.t.Helper()
	a, c := h.person(h.a), h.person(h.c)
	x := h.first(a)
	hid := uuid.New()
	if got := h.mustLogin("pair", c, h.pair(c, a, hid, h.at(1))); got != x {
		h.t.Fatal("pair: another account")
	}
	return x, a, c, hid
}

// TestHomeBGrantLeft：許可の確かめの「外した」（付録 A.4 の表）。
func TestHomeBGrantLeft(t *testing.T) {
	h := newHBEnv(t)
	x, a, c, hid := h.twoHomes()
	h.session(x, h.a.node)
	h.session(x, h.c.node)
	// hid の無い答え：何もしない（記録だけ）
	applyGrantLeft(h.ctx, x, h.a.node, "")
	h.rowIs("no hid", a, x, "ok")
	// 別の組の hid（R は新しい組で足し直された）：何もしない
	applyGrantLeft(h.ctx, x, h.a.node, uuid.NewString())
	h.rowIs("other hid", a, x, "ok")
	// R の hid と同じ：left。鯖A から入ったセッションだけ消える。表示のホームは鯖C に替わる（4.5）
	applyGrantLeft(h.ctx, x, h.a.node, hid.String())
	h.rowIs("same hid", a, x, "left")
	if ra, _ := h.row(a); ra.LeftHid == nil || *ra.LeftHid != hid || ra.LeftAt == nil || ra.Display {
		t.Fatalf("A row: %+v", ra)
	}
	if h.liveSessions(x, h.a.node) != 0 || h.liveSessions(x, h.c.node) != 1 {
		t.Fatalf("sessions A %d C %d", h.liveSessions(x, h.a.node), h.liveSessions(x, h.c.node))
	}
	if rc, _ := h.row(c); !rc.Display {
		t.Fatal("display home did not move to C")
	}
	// もう left：何もしない
	applyGrantLeft(h.ctx, x, h.a.node, hid.String())
	h.rowIs("left again", a, x, "left")
	// 鯖A から入ると 403。鯖C から入ると、表示名が「たろう@鯖C」に替わる（前の名前は記録に残す）
	if _, err := h.loginW(a); err == nil {
		t.Fatal("A login after left")
	} else {
		refusedLogin(t, "A", err, http.StatusForbidden, "外されています")
	}
	before := h.username(x)
	u, err := h.loginW(c)
	if err != nil || u.ID != x || u.Username != "たろう@鯖C" || h.username(x) != "たろう@鯖C" {
		t.Fatalf("C login: %v %+v %s", err, u, h.username(x))
	}
	if h.profile.names[x.String()] != "たろう@鯖C" {
		t.Fatalf("profile: %v", h.profile.names[x.String()])
	}
	if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'display_renamed' AND user_id = $1 AND detail LIKE $2", x, before+" -> %"); n != 1 {
		t.Fatalf("rename record: %d", n)
	}
	if rc, _ := h.row(c); scalar[bool](t, h.ctx, "SELECT display_pending FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", h.c.node, c.sub) {
		t.Fatalf("pending not cleared: %+v", rc)
	}

	// 初めのホームで、対をまだ読んでいない（hid が無く hid_eff が 0）：どの hid でも left
	a2 := h.person(h.a)
	x2 := h.first(a2)
	applyGrantLeft(h.ctx, x2, h.a.node, uuid.NewString())
	h.rowIs("first home", a2, x2, "left")
	// 入口が 0 になっても表示のホームは替えない（替える先が無い）
	if r, _ := h.row(a2); !r.Display {
		t.Fatal("display moved away with no entrance")
	}
	// [戻す]・付け替えのあと（hid が無く hid_eff ≠ 0）：何もしない（4 回目 N4-S2）
	a3 := h.person(h.a)
	x3 := h.first(a3)
	h.set(a3, "hid_eff = $3", time.Now().Unix())
	applyGrantLeft(h.ctx, x3, h.a.node, uuid.NewString())
	h.rowIs("restored", a3, x3, "ok")
	// cut の行：何もしない
	h.set(a3, "state = 'cut', hid_eff = 0")
	applyGrantLeft(h.ctx, x3, h.a.node, uuid.NewString())
	h.rowIs("cut", a3, x3, "cut")
}

// TestHomeBGrantAnswers：許可の確かめの答えのうち、gone・revoked は home_note に書くだけ。表示のホームは gone のときだけ替える。
func TestHomeBGrantAnswers(t *testing.T) {
	h := newHBEnv(t)
	x, a, c, _ := h.twoHomes()
	end := func(reason string) {
		sid := h.session(x, h.a.node)
		endAuroraUser(h.ctx, sid, auroraVerdict{aurora: true, home: h.a.node, revoke: "home: " + reason})
	}
	// 止められた（disabled → revoked）：状態は ok のまま、表示のホームも替えない（オーナーの決定 2026-12-21）
	end("disabled")
	if ra, _ := h.row(a); ra.State != "ok" || ra.Note != "revoked" || !ra.Display {
		t.Fatalf("revoked: %+v", ra)
	}
	// left で hid が無い（古い答え）：何もしない
	end("left")
	h.rowIs("left without hid", a, x, "ok")
	// 消えた（gone）：表示のホームを鯖C に替える
	end("gone")
	ra, _ := h.row(a)
	rc, _ := h.row(c)
	if ra.State != "ok" || ra.Note != "gone" || ra.Display || !rc.Display {
		t.Fatalf("gone: A %+v C %+v", ra, rc)
	}
	// 鯖A が戻っても（そのホームから入れた）、表示のホームは戻さない（5 回目 N5-L1）
	h.mustLogin("A back", a)
	if ra, _ := h.row(a); ra.Note != "" || ra.Display {
		t.Fatalf("A back: %+v", ra)
	}
}

// TestHomeBLeftCertMovesDisplay：外す証明（T4-2）で表示のホームが外れたときも、残ったホームに替える。
func TestHomeBLeftCertMovesDisplay(t *testing.T) {
	h := newHBEnv(t)
	x, a, c, hid := h.twoHomes()
	if got := h.mustLogin("C with A's leave", c, h.pair(c, a, hid, h.at(1)), []string{h.leave(a, hid, h.at(2))}); got != x {
		t.Fatal("account")
	}
	h.rowIs("A left", a, x, "left")
	if rc, _ := h.row(c); !rc.Display {
		t.Fatal("display did not move")
	}
	if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'display_home_changed' AND user_id = $1", x); n != 1 {
		t.Fatalf("display record: %d", n)
	}
	// このログイン（鯖C から）で表示名も替わっている
	if h.username(x) != "たろう@鯖C" {
		t.Fatalf("name %s", h.username(x))
	}
}

func (h *hbEnv) cut(x uuid.UUID, r who, body map[string]any) (int, string) {
	b := map[string]any{"node_id": r.s.node, "user_id": r.sub.String(), "note": "本人から連絡", "admin_password": "admin-password", "confirm": h.names[r.s.node]}
	for k, v := range body {
		b[k] = v
	}
	w := callH(adminAuroraHomeCutHandler, h.adminID, b, ginParam("id", x.String()))
	return w.Code, w.Body.String()
}

func (h *hbEnv) restore(x uuid.UUID, r who, body map[string]any) (int, string) {
	b := map[string]any{"node_id": r.s.node, "user_id": r.sub.String(), "note": "本人から連絡", "admin_password": "admin-password"}
	for k, v := range body {
		b[k] = v
	}
	w := callH(adminAuroraHomeRestoreHandler, h.adminID, b, ginParam("id", x.String()))
	return w.Code, w.Body.String()
}

// TestHomeBAdminCutRestore：鯖B の管理者が外す・戻す（5.3）。
func TestHomeBAdminCutRestore(t *testing.T) {
	h := newHBEnv(t)
	x, a, c, hid := h.twoHomes()
	h.session(x, h.a.node)
	h.session(x, h.c.node)
	// 管理者でなければ使えない
	if w := callH(adminAuroraHomeCutHandler, x, map[string]any{}, ginParam("id", x.String())); w.Code != 403 {
		t.Fatalf("not admin: %d", w.Code)
	}
	// メモ・名前の打ち込み・パスワードが要る
	if st, _ := h.cut(x, a, map[string]any{"note": " "}); st != 400 {
		t.Fatalf("no note: %d", st)
	}
	if st, _ := h.cut(x, a, map[string]any{"confirm": "鯖C"}); st != 400 {
		t.Fatalf("wrong name: %d", st)
	}
	if st, _ := h.cut(x, a, map[string]any{"admin_password": "wrong"}); st != 400 {
		t.Fatalf("wrong password: %d", st)
	}
	// 鯖A と、鯖A の証明で足した鯖C をまとめて外すと入口が 0：断る（最後の入口は外せない）
	also := []map[string]string{{"node_id": h.c.node, "user_id": c.sub.String()}}
	if st, body := h.cut(x, a, map[string]any{"also": also}); st != 409 || !strings.Contains(body, "最後") {
		t.Fatalf("cut both: %d %s", st, body)
	}
	// 鯖A の証明で足していない行は「一緒に」にできない
	if st, _ := h.cut(x, c, map[string]any{"also": []map[string]string{{"node_id": h.a.node, "user_id": a.sub.String()}}}); st != 400 {
		t.Fatalf("also not added via: %d", st)
	}
	// 鯖A を外す：cut、鯖A から入ったセッションだけ消える、表示のホームは鯖C へ
	if st, body := h.cut(x, a, nil); st != 204 {
		t.Fatalf("cut A: %d %s", st, body)
	}
	ra, _ := h.row(a)
	if ra.State != "cut" || ra.CutAt == nil || ra.CutNote != "本人から連絡" || ra.Display {
		t.Fatalf("A row: %+v", ra)
	}
	if h.liveSessions(x, h.a.node) != 0 || h.liveSessions(x, h.c.node) != 1 {
		t.Fatal("sessions")
	}
	if rc, _ := h.row(c); !rc.Display {
		t.Fatal("display")
	}
	// 2 回目は 409。鯖A から入ると 403（T1-2）。最後の鯖C は外せない
	if st, _ := h.cut(x, a, nil); st != 409 {
		t.Fatalf("cut again: %d", st)
	}
	if _, err := h.loginW(a); err == nil {
		t.Fatal("login from cut home")
	} else {
		refusedLogin(t, "cut", err, http.StatusForbidden, "管理者が外しています")
	}
	if st, _ := h.cut(x, c, nil); st != 409 {
		t.Fatalf("cut the last: %d", st)
	}
	// 別の組の足す証明では戻らない（T3-7）
	h.mustLogin("C with another pair", c, h.pair(c, a, uuid.New(), h.at(5)))
	h.rowIs("still cut", a, x, "cut")
	// 戻す：ok、hid を消し、hid_eff を今に。表示のホームは戻さない
	if st, _ := h.restore(x, a, map[string]any{"note": ""}); st != 400 {
		t.Fatalf("restore without note: %d", st)
	}
	if st, body := h.restore(x, a, nil); st != 204 {
		t.Fatalf("restore: %d %s", st, body)
	}
	ra, _ = h.row(a)
	if ra.State != "ok" || ra.Hid != nil || ra.HidEff < time.Now().Add(-time.Minute).Unix() || ra.CutAt != nil || ra.Display {
		t.Fatalf("restored: %+v", ra)
	}
	// 戻したあと、前の組の外す証明（戻した時刻より前）では外れない（4 回目 N4-S2）
	h.mustLogin("old leave", c, h.pair(c, a, hid, h.at(1)), []string{h.leave(a, hid, h.at(3))})
	h.rowIs("old leave after restore", a, x, "ok")
	// 戻すのは外したものだけ・入口は 2 つまで
	if st, _ := h.restore(x, a, nil); st != 409 {
		t.Fatalf("restore ok row: %d", st)
	}
	d := h.person(h.d)
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, state, left_at) VALUES ($1, $2, $3, 'left', now())`,
		h.d.node, d.sub, x); err != nil {
		t.Fatal(err)
	}
	if st, body := h.restore(x, d, nil); st != 409 || !strings.Contains(body, "2 つ") {
		t.Fatalf("restore third: %d %s", st, body)
	}
	// 本人が外した left の行も戻せる
	h.set(a, "state = 'left', left_at = now()")
	if st, body := h.restore(x, d, nil); st != 204 {
		t.Fatalf("restore left: %d %s", st, body)
	}
	h.rowIs("D restored", d, x, "ok")
	// 表示のホーム（鯖C。名前はまだ替えていない）を外すと、表示のホームは鯖D へ。鯖C の「名前を替える」印は消える
	h.set(c, "display_pending = TRUE")
	if st, body := h.cut(x, c, nil); st != 204 {
		t.Fatalf("cut C: %d %s", st, body)
	}
	pend := func(r who) string {
		return scalar[string](t, h.ctx, "SELECT display::text || ' ' || display_pending::text FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", r.s.node, r.sub)
	}
	if pend(c) != "false false" || pend(d) != "true true" {
		t.Fatalf("display after cutting C: C %s D %s", pend(c), pend(d))
	}
	// 記録
	for _, k := range []string{"home_cut", "home_restored", "display_home_changed"} {
		if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = $1 AND user_id = $2", k, x); n == 0 {
			t.Fatalf("no %s record", k)
		}
	}
	// その鯖の証明で足したホームの一覧（まとめて止める・外すときに出す）
	w := callH(adminAuroraAddedViaHandler, h.adminID, nil, ginParam("node", h.a.node))
	if w.Code != 200 || !strings.Contains(w.Body.String(), c.sub.String()) || strings.Contains(w.Body.String(), d.sub.String()) {
		t.Fatalf("added via: %d %s", w.Code, w.Body)
	}
}

// TestHomeBCutAlso：悪いホームの証明で足したホームを、一緒に外す（見直し M-2）。
func TestHomeBCutAlso(t *testing.T) {
	h := newHBEnv(t)
	// X：鯖A（表示）・鯖C（鯖A の証明で足した）。鯖D から入る別のアカウント Y の行は関係ない
	x, a, c, _ := h.twoHomes()
	d := h.person(h.d)
	y := h.first(d)
	// 鯖C を外し、鯖C の証明で足したもの（無い）は一緒に無し
	if st, body := h.cut(x, c, nil); st != 204 {
		t.Fatalf("cut C: %d %s", st, body)
	}
	h.rowIs("A", a, x, "ok")
	h.rowIs("Y", d, y, "ok")
	// X2：鯖C（表示）・鯖A（鯖C の証明で足した）・で、鯖C の行を外すときに鯖A も一緒に → 入口 0 なので断る
	a2, c2 := h.person(h.a), h.person(h.c)
	x2 := h.first(c2)
	h.mustLogin("pair", a2, h.pair(a2, c2, uuid.New(), h.at(1)))
	if st, _ := h.cut(x2, c2, map[string]any{"also": []map[string]string{{"node_id": h.a.node, "user_id": a2.sub.String()}}}); st != 409 {
		t.Fatalf("cut all: %d", st)
	}
	h.rowIs("C2", c2, x2, "ok")
	h.rowIs("A2", a2, x2, "ok")
}

// TestHomeBNoEntranceRescue：入口が 0 になったアカウントは、いちばん遅く外した時刻から 7 日たってから救済が開く（7.4。見直し S-1）。
func TestHomeBNoEntranceRescue(t *testing.T) {
	h := newHBEnv(t)
	setWatchStarted(t, h.ctx, 30*24*time.Hour)
	x, a, c, hid := h.twoHomes()
	eval := func() rescueEval {
		t.Helper()
		ev, err := evalAccountRescue(h.ctx, dbAuth, x, "aurora", false, "active", "ok", time.Now(),
			func(n string) (homeWatch, error) { return loadHomeWatch(h.ctx, dbAuth, n) }, func() string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	// 両方が外した（鯖A は許可の確かめ、鯖C は外す証明）：入口 0。外した直後は開かない
	applyGrantLeft(h.ctx, x, h.a.node, hid.String())
	h.mustLoginFails(c, []string{h.leave(c, hid, time.Now().Unix())})
	h.rowIs("A", a, x, "left")
	h.rowIs("C", c, x, "left")
	if ev := eval(); !ev.None || ev.Code != "no_entrance_recent" {
		t.Fatalf("just now: %+v %s", ev.None, ev.Code)
	}
	// 8 日前に外した → 開く
	h.set(a, "left_at = now() - interval '9 days'")
	h.set(c, "left_at = now() - interval '8 days'")
	if ev := eval(); ev.Code != "" {
		t.Fatalf("8 days: %s", ev.Code)
	}
	// 片方を管理者が 1 日前に外した（cut）→ その時刻から数える
	h.set(c, "state = 'cut', cut_at = now() - interval '1 day'")
	if ev := eval(); ev.Code != "no_entrance_recent" {
		t.Fatalf("cut 1 day: %s", ev.Code)
	}
	// 入口が 0 のアカウントに入ろうとすると、[戻す] と救済の案内
	if _, err := h.loginW(a); err == nil {
		t.Fatal("login")
	} else {
		refusedLogin(t, "no entrance", err, http.StatusForbidden, "全部外れています")
	}
}

func (h *hbEnv) mustLoginFails(l who, certs ...[]string) {
	h.t.Helper()
	if _, err := h.loginW(l, certs...); err == nil {
		h.t.Fatal("login succeeded")
	}
}

// TestHomeBCutConcurrent：同じアカウントの 2 つのホームを、管理者 2 人が同時に外す → 片方だけ（最後の入口は残る）。
func TestHomeBCutConcurrent(t *testing.T) {
	h := newHBEnv(t)
	for round := 0; round < 6; round++ {
		x, a, c, _ := h.twoHomes()
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i, r := range []who{a, c} {
			wg.Add(1)
			go func(i int, r who) {
				defer wg.Done()
				codes[i], _ = h.cut(x, r, nil)
			}(i, r)
		}
		wg.Wait()
		ok := 0
		for _, st := range codes {
			if st == 204 {
				ok++
			} else if st != 409 {
				t.Fatalf("round %d: codes %v", round, codes)
			}
		}
		if ok != 1 {
			t.Fatalf("round %d: codes %v", round, codes)
		}
		if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE user_id = $1 AND state = 'ok'", x); n != 1 {
			t.Fatalf("round %d: %d entrances", round, n)
		}
	}
}
