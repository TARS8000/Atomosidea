package main

// 止めた鯖を含む引っ越し（M-0b）の断りの文①〜③・記録 move_blocked・管理者が手で付け替える（Docs/AuroraLoginMultiHome.md 4.2.6・5.6。H4）。

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestMoveBlockedChoicesAndManualRelink(t *testing.T) {
	h := newHBEnv(t)
	ctx := h.ctx
	setWatchStarted(t, ctx, 30*24*time.Hour)
	eff := time.Now().Add(-time.Hour).Unix()
	block := func(node string) {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1) ON CONFLICT DO NOTHING", node); err != nil {
			t.Fatal(err)
		}
	}
	unblock := func(node string) {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", node); err != nil {
			t.Fatal(err)
		}
	}
	reached := func(node string, ago string) {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - $2::interval) ON CONFLICT (node_id) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at",
			node, ago); err != nil {
			t.Fatal(err)
		}
	}
	// login は鯖D（今のホーム）から、鎖 chain を添えて入る
	login := func(d who, chain []string) error {
		t.Helper()
		as := auroraAssertion{Iss: d.s.node, Sub: d.sub.String(), Gid: uuid.NewString(), Name: "たろう"}
		ch := checkMoveChain(ctx, d.s.node, as, chain)
		_, err := findOrCreateAuroraAccount(ctx, bReq{Home: d.s.node, HomeName: h.names[d.s.node]}, as, ch)
		return err
	}
	record := func(d who) moveBlock {
		t.Helper()
		b, err := scanMoveBlock(dbAuth.QueryRow(ctx, `SELECT `+moveBlockCols+` FROM auth_aurora_move_blocks WHERE l_node = $1 AND l_sub = $2 ORDER BY id DESC LIMIT 1`,
			d.s.node, d.sub))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, s := range []testServer{h.a, h.c, h.d, h.e} {
		reached(s.node, "0 days")
	}

	// ① t'：X の入口は鯖A・鯖C。鯖A を止め、悪い鯖A の管理者が a → d' の引っ越しで鯖D から入る → 「もう 1 つのホーム（鯖C）から」
	a, c, d := h.person(h.a), h.person(h.c), h.person(h.d)
	x := h.first(a)
	h.mustLogin("C", c, h.pair(c, a, uuid.New(), h.at(1)))
	block(h.a.node)
	err := login(d, []string{certFor(t, h.a, a.sub.String(), h.d, d.sub.String(), eff)})
	refusedLogin(t, "①", err, http.StatusForbidden, "もう 1 つのホーム（鯖C）")
	if b := record(d); b.Kind != "1" || b.canRelink() || *b.SrcUser != x {
		t.Fatalf("①: %+v", b)
	}
	// 鯖C が 7 日届いていなければ ① にしない（② になる：元のホームを止めた）
	reached(h.c.node, "8 days")
	err = login(d, []string{certFor(t, h.a, a.sub.String(), h.d, d.sub.String(), eff)})
	refusedLogin(t, "② (C unreachable)", err, http.StatusForbidden, "救済を頼めます")
	if b := record(d); b.Kind != "2" || b.canRelink() {
		t.Fatalf("②: %+v", b)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_move_blocks WHERE l_node = $1 AND l_sub = $2", h.d.node, d.sub); n != 1 {
		t.Fatalf("records %d (should update the open one)", n)
	}
	reached(h.c.node, "0 days")
	unblock(h.a.node)

	// ①b：X の入口は鯖A だけ。待ちの行（鯖E、組の相手は鯖A）。途中の鯖C を止めて A → C → D → 「待ちのホーム（鯖E）から」
	a2, c2, d2, e2 := h.person(h.a), h.person(h.c), h.person(h.d), h.person(h.e)
	x2 := h.first(a2)
	h.mustLogin("pending E", a2, h.pair(a2, e2, uuid.New(), h.at(2)))
	if !h.pending(x2, e2) {
		t.Fatal("no pending")
	}
	block(h.c.node)
	chain2 := []string{certFor(t, h.a, a2.sub.String(), h.c, c2.sub.String(), eff-10), certFor(t, h.c, c2.sub.String(), h.d, d2.sub.String(), eff)}
	err = login(d2, chain2)
	refusedLogin(t, "①b", err, http.StatusForbidden, "待ちのホーム（鯖E）")
	if b := record(d2); b.Kind != "1b" {
		t.Fatalf("①b: %+v", b)
	}

	// ③ t6：X の入口は鯖A だけ。途中の鯖C を止めて A → C → D → 「管理者に連絡」。鎖は通るので [手で付け替える]
	a3, c3, d3 := h.person(h.a), h.person(h.c), h.person(h.d)
	x3 := h.first(a3)
	chain3 := []string{certFor(t, h.a, a3.sub.String(), h.c, c3.sub.String(), eff-10), certFor(t, h.c, c3.sub.String(), h.d, d3.sub.String(), eff)}
	err = login(d3, chain3)
	refusedLogin(t, "③", err, http.StatusForbidden, "管理者に連絡")
	b3 := record(d3)
	if b3.Kind != "3" || !b3.Verified || !b3.canRelink() {
		t.Fatalf("③: %+v", b3)
	}
	// 作りものの鎖の ③：記録はするが、ボタンは出さない
	a4, c4, d4 := h.person(h.a), h.person(h.c), h.person(h.d)
	h.first(a4)
	forged := certFor(t, h.m, c4.sub.String(), h.d, d4.sub.String(), eff) // 鯖M の鍵で作った C → D（iss は鯖M）
	err = login(d4, []string{certFor(t, h.a, a4.sub.String(), h.c, c4.sub.String(), eff-10), forged})
	refusedLogin(t, "③ forged", err, http.StatusForbidden, "管理者に連絡")
	b4 := record(d4)
	if b4.Kind != "3" || b4.Verified || b4.canRelink() {
		t.Fatalf("③ forged: %+v", b4)
	}

	relink := func(b moveBlock, body gin.H) (int, string) {
		t.Helper()
		w := callAs(adminRelinkMoveBlockHandler, h.adminID, uuid.Nil, body, gin.Param{Key: "id", Value: fmt.Sprint(b.ID)})
		return w.Code, w.Body.String()
	}
	good := gin.H{"note": "鯖A の管理者に、A→C は本人だったと確かめた", "confirm": "鯖D", "admin_password": "admin-password"}
	// 一覧
	if w := callAs(adminMoveBlocksHandler, h.adminID, uuid.Nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"can_relink":true`) {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	// ボタンの出ない記録は 409
	if st, _ := relink(b4, good); st != http.StatusConflict {
		t.Fatalf("forged relink: %d", st)
	}
	if st, _ := relink(record(d), good); st != http.StatusConflict {
		t.Fatalf("② relink: %d", st)
	}
	// メモ・名前の打ち込み・パスワード
	if st, _ := relink(b3, gin.H{"confirm": "鯖D", "admin_password": "admin-password"}); st != http.StatusBadRequest {
		t.Fatalf("no note: %d", st)
	}
	if st, _ := relink(b3, gin.H{"note": "x", "confirm": "鯖C", "admin_password": "admin-password"}); st != http.StatusBadRequest {
		t.Fatalf("bad confirm: %d", st)
	}
	if st, _ := relink(b3, gin.H{"note": "x", "confirm": "鯖D", "admin_password": "wrong"}); st == http.StatusOK {
		t.Fatal("wrong password accepted")
	}
	// 記録のときより止めた鯖が増えた（鯖A も止めた）→ 付け替えない
	block(h.a.node)
	if st, body := relink(b3, good); st != http.StatusConflict || !strings.Contains(body, "増えています") {
		t.Fatalf("more blocked: %d %s", st, body)
	}
	unblock(h.a.node)
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_move_blocks SET blocked = $2 WHERE id = $1", b3.ID, []string{h.c.node}); err != nil {
		t.Fatal(err)
	}
	// 付け替える：元の行（鯖A）を鯖D に。relinks に鎖の最後の mid。そのあと鯖D から入れる（M-4 → T1）
	if st, body := relink(b3, good); st != http.StatusOK {
		t.Fatalf("relink: %d %s", st, body)
	}
	h.rowIs("relinked", d3, x3, "ok")
	h.rowIs("old row", a3, x3, "")
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1 AND mid::text = $2", x3, b3.Mid); n != 1 {
		t.Fatal("relinks row with mid")
	}
	if err := login(d3, chain3); err != nil {
		t.Fatalf("login after manual relink: %v", err)
	}
	// 2 回目は 409（もう付け替えた）
	if st, _ := relink(b3, good); st != http.StatusConflict {
		t.Fatalf("again: %d", st)
	}
	// 5.5 で戻せる（付け替えを戻す）
	w := callAs(adminAuroraUndoRelinkHandler, h.adminID, uuid.Nil, gin.H{"admin_password": "admin-password"}, gin.Param{Key: "id", Value: x3.String()})
	if w.Code != http.StatusOK {
		t.Fatalf("undo-relink: %d %s", w.Code, w.Body.String())
	}
	h.rowIs("undone: A back", a3, x3, "ok")
	h.rowIs("undone: D gone", d3, x3, "")

	// 付け替え先の鯖を止めた（M-0）・元の行が外れた（M-6）も、通し直しで断る
	a5, c5, d5 := h.person(h.a), h.person(h.c), h.person(h.d)
	h.first(a5)
	chain5 := []string{certFor(t, h.a, a5.sub.String(), h.c, c5.sub.String(), eff-10), certFor(t, h.c, c5.sub.String(), h.d, d5.sub.String(), eff)}
	_ = login(d5, chain5)
	b5 := record(d5)
	block(h.d.node)
	if st, _ := relink(b5, good); st != http.StatusConflict {
		t.Fatalf("M-0: %d", st)
	}
	unblock(h.d.node)
	h.set(a5, "state = 'left', left_at = now()")
	if st, body := relink(b5, good); st != http.StatusConflict || !strings.Contains(body, "外されています") {
		t.Fatalf("M-6: %d %s", st, body)
	}
	unblock(h.c.node)
}
