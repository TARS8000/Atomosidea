package main

// 鯖B のホームの証明の判断（Docs/AuroraLoginMultiHome.md 4.2・4.3・付録 A。H4）の試験。
// DB を使うので AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ動く。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// hbEnv は鯖B（この DB）と、ホームの鯖 A・C・D（鍵を控えた）・E（控えていない）・M（悪い鯖。控えた）。
type hbEnv struct {
	*choiceEnv
	core  *fakeCore
	e, m  testServer
	names map[string]string
	base  int64
}

// who はホームの鯖の 1 人（ノードと users.id）。
type who struct {
	s   testServer
	sub uuid.UUID
}

func newHBEnv(t *testing.T) *hbEnv {
	ce := newChoiceEnv(t)
	h := &hbEnv{choiceEnv: ce, e: newTestServer(t, 'e'), m: newTestServer(t, 'm')}
	h.e.node, h.m.node = randomNodeID(t), randomNodeID(t)
	if _, err := dbAuth.Exec(ce.ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, h.m.node, h.m.kid(), []byte(h.m.pub)); err != nil {
		t.Fatal(err)
	}
	h.names = map[string]string{ce.a.node: "鯖A", ce.c.node: "鯖C", ce.d.node: "鯖D", h.e.node: "鯖E", h.m.node: "鯖M"}
	var peers []loginPeer
	for _, s := range []testServer{ce.a, ce.c, ce.d, h.e, h.m} {
		peers = append(peers, loginPeer{NodeID: s.node, Name: h.names[s.node], Online: true, RemoteLogin: true, RemoteLoginMove: true, RemoteLoginMultiHome: true})
	}
	h.core = newFakeCore(randomNodeID(t), peers...)
	srv := httptest.NewServer(h.core)
	t.Cleanup(srv.Close)
	aurora.coreURL = srv.URL
	resetPeersCache()
	h.base = time.Now().Add(-10 * 24 * time.Hour).Unix()
	return h
}

func (h *hbEnv) person(s testServer) who { return who{s: s, sub: uuid.New()} }

// at は基準の時刻から n 時間あと（eff）。
func (h *hbEnv) at(n float64) int64 { return h.base + int64(n*3600) }

func (h *hbEnv) sign(by testServer, c homeCert) string {
	h.t.Helper()
	tok, err := signHomeCert(by.priv, c)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

// addCert は x が出す足す証明（x → y）。
func (h *hbEnv) addCert(x, y who, hid uuid.UUID, eff int64) string {
	return h.sign(x.s, homeCert{Act: "add", Iss: x.s.node, Kid: x.s.kid(), Hid: hid.String(), Sub: x.sub.String(), To: y.s.node, ToKid: y.s.kid(),
		ToPub: y.s.b64(), ToSub: y.sub.String(), Iat: eff, Eff: eff})
}

// pair は x と y の組 hid の足す証明 2 つ。
func (h *hbEnv) pair(x, y who, hid uuid.UUID, eff int64) []string {
	return []string{h.addCert(x, y, hid, eff), h.addCert(y, x, hid, eff)}
}

func (h *hbEnv) leave(x who, hid uuid.UUID, eff int64) string {
	return h.sign(x.s, homeCert{Act: "leave", Iss: x.s.node, Kid: x.s.kid(), Hid: hid.String(), Sub: x.sub.String(), Iat: eff, Eff: eff})
}

func (h *hbEnv) loginW(l who, certs ...[]string) (sessionUser, error) {
	h.t.Helper()
	var all []string
	for _, c := range certs {
		all = append(all, c...)
	}
	as := auroraAssertion{Iss: l.s.node, Sub: l.sub.String(), Gid: uuid.NewString(), Name: "たろう"}
	return findOrCreateAuroraAccountHomes(h.ctx, bReq{Home: l.s.node, HomeName: h.names[l.s.node]}, as, nil, all)
}

func (h *hbEnv) mustLogin(what string, l who, certs ...[]string) uuid.UUID {
	h.t.Helper()
	u, err := h.loginW(l, certs...)
	if err != nil {
		h.t.Fatalf("%s: %v", what, err)
	}
	return u.ID
}

func (h *hbEnv) row(x who) (accountHome, bool) {
	h.t.Helper()
	return homeRowOf(h.t, h.ctx, x.s.node, x.sub)
}

// rowIs は x の行が acct にあり、状態が state であること（state が空なら行が無いこと）。
func (h *hbEnv) rowIs(what string, x who, acct uuid.UUID, state string) {
	h.t.Helper()
	r, ok := h.row(x)
	if state == "" {
		if ok {
			h.t.Fatalf("%s: row exists (%s %s)", what, r.UserID, r.State)
		}
		return
	}
	if !ok || r.UserID != acct || r.State != state {
		h.t.Fatalf("%s: got ok=%v user=%s state=%s, want %s %s", what, ok, r.UserID, r.State, acct, state)
	}
}

func (h *hbEnv) set(x who, sql string, args ...any) {
	h.t.Helper()
	if _, err := dbAuth.Exec(h.ctx, "UPDATE auth_aurora_account_homes SET "+sql+" WHERE home_node_id = $1 AND home_user_id = $2",
		append([]any{x.s.node, x.sub}, args...)...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *hbEnv) accounts() int {
	return scalar[int](h.t, h.ctx, "SELECT count(*) FROM auth_aurora_accounts")
}

func (h *hbEnv) pending(acct uuid.UUID, x who) bool {
	return scalar[int](h.t, h.ctx, "SELECT count(*) FROM auth_aurora_account_home_pending WHERE user_id = $1 AND home_node_id = $2 AND home_user_id = $3",
		acct, x.s.node, x.sub) == 1
}

// first は x が証明なしで初めて入る（新しいアカウント）。
func (h *hbEnv) first(x who) uuid.UUID {
	h.t.Helper()
	return h.mustLogin("first login", x)
}

// TestHomeBAddScenes：4.3 の a・b・c・l・m（足す・待ち・昇格・新しいアカウント）。
func TestHomeBAddScenes(t *testing.T) {
	h := newHBEnv(t)
	// a：X（鯖A）に、鯖C から初めて入る → T2-8
	a, c := h.person(h.a), h.person(h.c)
	x := h.first(a)
	h1 := uuid.New()
	if got := h.mustLogin("a", c, h.pair(c, a, h1, h.at(1))); got != x {
		t.Fatalf("a: entered %s, want %s", got, x)
	}
	rc, _ := h.row(c)
	ra, _ := h.row(a)
	if rc.State != "ok" || rc.AddedVia != h.a.node || rc.AddedBy != "cert" || rc.Hid == nil || *rc.Hid != h1 || rc.HidEff != h.at(1) || rc.Display {
		t.Fatalf("a: C row %+v", rc)
	}
	if ra.Hid == nil || *ra.Hid != h1 || ra.HidEff != h.at(1) || !ra.Display {
		t.Fatalf("a: A row %+v", ra)
	}
	out := map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if n, _ := out["home_linked"].(map[string]any); n == nil || n["name"] != "鯖C" {
		t.Fatalf("a: notice %v", out)
	}
	// 同じ対は覚えて、次からは飛ばす（4.2.4）
	if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_account_home_seen WHERE user_id = $1", x); n != 2 {
		t.Fatalf("a: seen %d", n)
	}
	n0 := h.accounts()
	if got := h.mustLogin("a again from A", a, h.pair(a, c, h1, h.at(1))); got != x {
		t.Fatal("a again")
	}
	if got := h.mustLogin("a again from C", c); got != x {
		t.Fatal("a again C")
	}
	if n := h.accounts(); n != n0 {
		t.Fatalf("a: accounts %d -> %d", n0, n)
	}

	// b：X に鯖A から入る。鯖E の鍵は控えていない → 待ちの行。入るのは X
	a2, e2 := h.person(h.a), h.person(h.e)
	x2 := h.first(a2)
	hb := uuid.New()
	if got := h.mustLogin("b", a2, h.pair(a2, e2, hb, h.at(2))); got != x2 {
		t.Fatal("b: account")
	}
	h.rowIs("b: E is not a row", e2, x2, "")
	if !h.pending(x2, e2) {
		t.Fatal("b: no pending row")
	}
	// 待ちの行はログインに使わない：鯖E の鍵を控えてから鯖E から証明なしで入ると、新しいアカウント（ぶつけない）
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, h.e.node, h.e.kid(), []byte(h.e.pub)); err != nil {
		t.Fatal(err)
	}
	// 昇格：鯖E から対を添えて入ると T2-8 で X に足され、待ちの行は消える
	if got := h.mustLogin("b promote", e2, h.pair(e2, a2, hb, h.at(2))); got != x2 {
		t.Fatalf("b promote: %s", got)
	}
	h.rowIs("b promote", e2, x2, "ok")
	if h.pending(x2, e2) {
		t.Fatal("b: pending row left")
	}

	// c：鯖B が初めて。鯖C から入る（鯖D の鍵を控えている）→ 新しい Y に C、T3-5 で D
	c3, d3 := h.person(h.c), h.person(h.d)
	y := h.mustLogin("c", c3, h.pair(c3, d3, uuid.New(), h.at(3)))
	h.rowIs("c: C", c3, y, "ok")
	h.rowIs("c: D added", d3, y, "ok")
	if got := h.mustLogin("c: from D", d3); got != y {
		t.Fatal("c: D enters Y")
	}

	// l：鯖A でアカウントが消された（home_note = gone）あと、鯖C から初めて入る → 足して入る
	a4, c4 := h.person(h.a), h.person(h.c)
	x4 := h.first(a4)
	h.set(a4, "home_note = 'gone'")
	if got := h.mustLogin("l", c4, h.pair(c4, a4, uuid.New(), h.at(4))); got != x4 {
		t.Fatal("l")
	}

	// m：h1 で外して h2 で組み直した。h2 を知らない鯖B に鯖A から入る → hid を h2 に
	a5, c5 := h.person(h.a), h.person(h.c)
	x5 := h.first(a5)
	m1, m2 := uuid.New(), uuid.New()
	h.mustLogin("m: C joins by h1", c5, h.pair(c5, a5, m1, h.at(5)))
	if got := h.mustLogin("m", a5, h.pair(a5, c5, m2, h.at(6))); got != x5 {
		t.Fatal("m")
	}
	if r, _ := h.row(a5); r.Hid == nil || *r.Hid != m2 {
		t.Fatalf("m: hid %v", r.Hid)
	}
	if r, _ := h.row(c5); r.Hid == nil || *r.Hid != m2 {
		t.Fatalf("m: C hid %v", r.Hid)
	}
}

// TestHomeBNotMine：4.3 の d・e・j・u と先取りの防ぎ（M-1・2 回目 N-M2）。読むのは L の対だけ。
func TestHomeBNotMine(t *testing.T) {
	h := newHBEnv(t)
	a, c := h.person(h.a), h.person(h.c)
	x := h.first(a)
	real := h.pair(a, c, uuid.New(), h.at(1))
	// d・j：悪い鯖M の m が、taro の本当の対を添えて入る → m のアカウントだけ。X は変わらない
	m := h.person(h.m)
	if got := h.mustLogin("d", m, real); got == x {
		t.Fatal("d: entered X")
	}
	h.rowIs("d: C not added", c, x, "")
	// e：鯖M が m と鯖C の人 c2 を結ぶ対を作る（C → M は作れないので、鯖M が鯖C の名で署名する）→ 悪い（T3-1）。何も起きない
	c2 := h.person(h.c)
	forged := h.sign(h.m, homeCert{Act: "add", Iss: h.c.node, Kid: h.c.kid(), Hid: uuid.NewString(), Sub: c2.sub.String(), To: h.m.node, ToKid: h.m.kid(),
		ToPub: h.m.b64(), ToSub: m.sub.String(), Iat: h.at(2), Eff: h.at(2)})
	mine := h.addCert(m, c2, uuid.MustParse(mustHid(t, forged)), h.at(2))
	mAcct := h.mustLogin("e", m, []string{mine, forged})
	h.rowIs("e: forged C not added", c2, mAcct, "")
	if h.pending(mAcct, c2) {
		t.Fatal("e: forged pair made a pending row")
	}
	// e'：鯖M が、鍵を控えていない鯖E の人 e3 との対を作る（片方だけ）→ m のアカウントに待ちの行だけ。
	// e3 があとで来る（鍵を控えたあと）と、自分のアカウントができる（待ちの行はぶつけない）
	e3 := h.person(h.e)
	he := uuid.New()
	eSide := h.addCert(e3, m, he, h.at(3)) // 鯖M が鯖E の鍵を持っているとして作る（鯖B は鯖E の鍵を控えていないので確かめられない）
	h.mustLogin("e'", m, []string{h.addCert(m, e3, he, h.at(3)), eSide})
	if !h.pending(mAcct, e3) {
		t.Fatal("e': no pending")
	}
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, h.e.node, h.e.kid(), []byte(h.e.pub)); err != nil {
		t.Fatal(err)
	}
	if got := h.mustLogin("e' later", e3); got == mAcct {
		t.Fatal("e': e3 entered m's account")
	}
	// u：本人が作りものの対を添えた（鯖C が壊れている：iss と to が入れ替わっていない 2 つ）→ 無いものとして扱う
	a6, c6 := h.person(h.a), h.person(h.c)
	x6 := h.first(a6)
	hu := uuid.New()
	h.mustLogin("u", a6, []string{h.addCert(a6, c6, hu, h.at(4)), h.addCert(a6, c6, hu, h.at(4)+1)})
	h.rowIs("u", c6, x6, "")
	// 対の hid が合わない 2 つ・eff の違う 2 つ（同じ hid）も対にならない／悪い
	h.mustLogin("u: hid", a6, []string{h.addCert(a6, c6, uuid.New(), h.at(4)), h.addCert(c6, a6, uuid.New(), h.at(4))})
	h.mustLogin("u: eff", a6, []string{h.addCert(a6, c6, hu, h.at(4)), h.addCert(c6, a6, hu, h.at(5))})
	h.rowIs("u: still none", c6, x6, "")
	// 自分と組む証明・この鯖自身と組む証明・まだ来ていない eff は悪い
	lp, _ := auroraLoginPeers(h.ctx)
	self := who{s: testServer{node: lp.Self, priv: h.a.priv, pub: h.a.pub}, sub: uuid.New()}
	h.mustLogin("self", a6, h.pair(a6, self, uuid.New(), h.at(4)))
	h.mustLogin("future", a6, h.pair(a6, c6, uuid.New(), time.Now().Add(time.Hour).Unix()))
	h.rowIs("future: none", c6, x6, "")
	// to_pub は使わない：鯖A が鯖Z の鍵を to_pub・to_kid に書いても、鯖B は控えた鍵で確かめるので結果は同じ（足す）
	z := newTestServer(t, 'z')
	hz := uuid.New()
	aSide := h.sign(h.a, homeCert{Act: "add", Iss: h.a.node, Kid: h.a.kid(), Hid: hz.String(), Sub: a6.sub.String(), To: h.c.node, ToKid: z.kid(),
		ToPub: z.b64(), ToSub: c6.sub.String(), Iat: h.at(6), Eff: h.at(6)})
	if got := h.mustLogin("to_pub", a6, []string{aSide, h.addCert(c6, a6, hz, h.at(6))}); got != x6 {
		t.Fatal("to_pub")
	}
	h.rowIs("to_pub: C added", c6, x6, "ok")
}

func mustHid(t *testing.T, tok string) string {
	t.Helper()
	c, _, _, err := parseHomeCert(tok)
	if err != nil {
		t.Fatal(err)
	}
	return c.Hid
}

// TestHomeBRefusals：T2-2〜T2-7 と T1-1・T1-2（4.3 の k・k'・k”・o・p・r・s・s'）。断るときは作らない。
func TestHomeBRefusals(t *testing.T) {
	h := newHBEnv(t)
	n0 := func() int { return h.accounts() }
	refuse := func(what string, l who, status int, text string, certs ...[]string) {
		t.Helper()
		before := n0()
		_, err := h.loginW(l, certs...)
		refusedLogin(t, what, err, status, text)
		if n0() != before {
			t.Fatalf("%s: created an account", what)
		}
		if _, ok := h.row(l); ok && strings.HasPrefix(what, "T2") {
			t.Fatalf("%s: L row added", what)
		}
	}
	// T2-7（o）：X のホームが 2 つ（A・C）。鯖A の悪い管理者が別の組 h9（A↔D）を作り、鯖D から入る → 403
	a, c, d := h.person(h.a), h.person(h.c), h.person(h.d)
	x := h.first(a)
	h.mustLogin("o: C", c, h.pair(c, a, uuid.New(), h.at(1)))
	h9 := uuid.New()
	refuse("T2-7 o", d, http.StatusForbidden, "もう 2 つ", h.pair(d, a, h9, h.at(2)))
	// p：同じことを鯖A から入って行う → 入れる（鯖A は入口）。D は足されない（limit）。覚えない
	if got := h.mustLogin("p", a, h.pair(a, d, h9, h.at(2))); got != x {
		t.Fatal("p")
	}
	h.rowIs("p: D", d, x, "")
	// 空きができたら読む（4 回目 N4-L1）：C が外れたあと、同じ対で D が足される
	h.set(c, "state = 'left', left_at = now()")
	h.mustLogin("p: later", a, h.pair(a, d, h9, h.at(2)))
	h.rowIs("p: D added later", d, x, "ok")

	// T2-5（k）：鯖B の管理者が鯖A を cut。鯖A の管理者が鯖D との新しい組 h9 を作り、鯖D から入る → 403
	a2, d2 := h.person(h.a), h.person(h.d)
	x2 := h.first(a2)
	h.set(a2, "state = 'cut', cut_at = now()")
	refuse("T2-5 k", d2, http.StatusForbidden, "管理者が外しています", h.pair(d2, a2, uuid.New(), h.at(3)))
	// T1-2：cut の行から入る → 403
	refuse("T1-2", a2, http.StatusForbidden, "管理者が外しています")
	_ = x2

	// T2-3（k'）：鯖A をまとめて止めた。鯖D から入る → 403。止めるのをやめたら足せる
	a3, d3 := h.person(h.a), h.person(h.d)
	x3 := h.first(a3)
	if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", h.a.node); err != nil {
		t.Fatal(err)
	}
	p3 := h.pair(d3, a3, uuid.New(), h.at(4))
	refuse("T2-3 k'", d3, http.StatusForbidden, "止めています", p3)
	// k''：鯖D がすでに X の入口。鯖D から、止めた鯖A との対（別の人 a4）を添えて入る → X に入る。A は足さない（T3-2）
	a4 := h.person(h.a)
	if _, err := dbAuth.Exec(h.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", h.a.node); err != nil {
		t.Fatal(err)
	}
	if got := h.mustLogin("k' unblocked", d3, p3); got != x3 {
		t.Fatal("k' unblocked")
	}
	h.set(a3, "state = 'left', left_at = now()") // 入口を 1 つにして、数の上限で止まらないように
	if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", h.a.node); err != nil {
		t.Fatal(err)
	}
	if got := h.mustLogin("k''", d3, h.pair(d3, a4, uuid.New(), h.at(5))); got != x3 {
		t.Fatal("k''")
	}
	h.rowIs("k'': A not added", a4, x3, "")
	if _, err := dbAuth.Exec(h.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", h.a.node); err != nil {
		t.Fatal(err)
	}

	// T2-4（r）：鯖A の鍵が変わり、鯖B の管理者がまだ認めていない。X（鯖A）に鯖C から初めて入る → 409
	a5, c5 := h.person(h.a), h.person(h.c)
	h.first(a5)
	a5new := who{s: newTestServer(t, 'a'), sub: a5.sub}
	a5new.s.node = h.a.node
	refuse("T2-4 r", c5, http.StatusConflict, "鍵を確かめるまで", h.pair(c5, a5new, uuid.New(), h.at(6)))
	// T2-4（片方だけ）：鯖E の鍵を控えていない。X（鯖E）は無いが…（片方だけで P の行があることは、ふつうは起きない）

	// T2-6：鯖A が h1 で外した（left・left_hid h1）。別の組 h9 の相手 D から入る → 403
	a6, d6 := h.person(h.a), h.person(h.d)
	h.first(a6)
	h.set(a6, "state = 'left', left_hid = $3, left_at = now()", uuid.New())
	refuse("T2-6", d6, http.StatusForbidden, "外されています", h.pair(d6, a6, uuid.New(), h.at(7)))

	// T2-2（s'）・T1-1（s）：救済した X
	a7, c7 := h.person(h.a), h.person(h.c)
	x7 := h.first(a7)
	if _, err := dbAuth.Exec(h.ctx, "UPDATE auth_aurora_accounts SET home_state = 'rescued' WHERE user_id = $1", x7); err != nil {
		t.Fatal(err)
	}
	refuse("T2-2 s'", c7, http.StatusForbidden, "切り替えました", h.pair(c7, a7, uuid.New(), h.at(8)))
	refuse("T1-1 s", a7, http.StatusForbidden, "切り替えました", h.pair(a7, c7, uuid.New(), h.at(8)))
	h.rowIs("s: C not added", c7, x7, "")
	// 止めたアカウント
	a8, c8 := h.person(h.a), h.person(h.c)
	x8 := h.first(a8)
	if _, err := dbAuth.Exec(h.ctx, "UPDATE users SET status = 'suspended' WHERE id = $1", x8); err != nil {
		t.Fatal(err)
	}
	refuse("T2-2 suspended", c8, http.StatusForbidden, "止められています", h.pair(c8, a8, uuid.New(), h.at(9)))
}

// TestHomeBLeaveScenes：外す証明（T4）と、外したあとの組み直し（T3-7）。4.3 の f・g・h・h'・h”・h”'・i・i'・n・v。
func TestHomeBLeaveScenes(t *testing.T) {
	h := newHBEnv(t)
	h1, h2 := uuid.New(), uuid.New()

	// f：本人が鯖A を外したあと、鯖C から入る。X は鯖A しか知らない → C を足し、A を left。A のセッションは消える
	a, c := h.person(h.a), h.person(h.c)
	x := h.first(a)
	sidA := h.session(x, h.a.node)
	if got := h.mustLogin("f", c, h.pair(c, a, h1, h.at(1)), []string{h.leave(a, h1, h.at(2))}); got != x {
		t.Fatal("f")
	}
	h.rowIs("f: C", c, x, "ok")
	h.rowIs("f: A left", a, x, "left")
	if r, _ := h.row(a); r.LeftHid == nil || *r.LeftHid != h1 {
		t.Fatal("f: left_hid")
	}
	if sessionAlive(t, h.ctx, sidA) {
		t.Fatal("f: A session alive")
	}
	_, err := h.loginW(a)
	refusedLogin(t, "f: from A", err, http.StatusForbidden, "外されています")

	// i：外した鯖A の人（盗んだ人）が鯖A から入る。鯖B はまだ知らない。鯖A が添える自分の外す → 403
	a2, c2 := h.person(h.a), h.person(h.c)
	x2 := h.first(a2)
	h.mustLogin("i: C", c2, h.pair(c2, a2, h1, h.at(1)))
	_, err = h.loginW(a2, []string{h.leave(a2, h1, h.at(2))})
	refusedLogin(t, "i", err, http.StatusForbidden, "外されています")
	h.rowIs("i: A left", a2, x2, "left")
	h.rowIs("i: C ok", c2, x2, "ok")
	// i2：鯖B は X を鯖C だけで知っている。外した鯖A の人が、対と鯖A の外す証明を添えて鯖A から入る（T2-8 で足して T4 で left）→ 403。
	// 断った L には「入れるようになりました」の帯も最後に入った日も付けない（PR #47 見直し M-2・L-3）
	{
		a, c := h.person(h.a), h.person(h.c)
		xc := h.first(c)
		if w := callAs(accountHomesSeenHandler, xc, uuid.Nil, nil); w.Code != http.StatusNoContent {
			t.Fatal(w.Code)
		}
		_, err := h.loginW(a, h.pair(a, c, h1, h.at(1)), []string{h.leave(a, h1, h.at(2))})
		refusedLogin(t, "i2", err, http.StatusForbidden, "外されています")
		h.rowIs("i2: A left", a, xc, "left")
		out := map[string]any{}
		accountHomeNotices(h.ctx, xc, out)
		if out["home_linked"] != nil {
			t.Fatalf("i2: notice %v", out)
		}
		if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2 AND last_login_at IS NOT NULL",
			a.s.node, a.sub); n != 0 {
			t.Fatal("i2: last_login_at")
		}
	}

	// i'：i と同じだが、鯖B に taro の行が 1 つも無い → 403。Y を作らない（C の行もできない）
	a3, c3 := h.person(h.a), h.person(h.c)
	before := h.accounts()
	_, err = h.loginW(a3, h.pair(a3, c3, h1, h.at(1)), []string{h.leave(a3, h1, h.at(2))})
	refusedLogin(t, "i'", err, http.StatusForbidden, "外されています")
	if h.accounts() != before {
		t.Fatal("i': created")
	}
	if _, ok := h.row(c3); ok {
		t.Fatal("i': C row")
	}

	// g：鯖A が外し、鯖C が次の組 h2（C↔D）を作って鯖C から入る。X は鯖A しか知らない → C・D が入口、A は left
	a4, c4, d4 := h.person(h.a), h.person(h.c), h.person(h.d)
	x4 := h.first(a4)
	h.mustLogin("g", c4, h.pair(c4, a4, h1, h.at(1)), []string{h.leave(a4, h1, h.at(2))}, h.pair(c4, d4, h2, h.at(3)))
	h.rowIs("g: A", a4, x4, "left")
	h.rowIs("g: C", c4, x4, "ok")
	h.rowIs("g: D", d4, x4, "ok")

	// h：h1 で外し、h2 で A↔C を作り直した。X は A を ok・h2 で持つ。鯖C から（前の組 h1 も）→ A は ok のまま
	a5, c5 := h.person(h.a), h.person(h.c)
	x5 := h.first(a5)
	h.mustLogin("h: C by h2", c5, h.pair(c5, a5, h2, h.at(3)))
	h.mustLogin("h", c5, h.pair(c5, a5, h1, h.at(1)), []string{h.leave(a5, h1, h.at(2))}, h.pair(c5, a5, h2, h.at(3)))
	h.rowIs("h: A ok", a5, x5, "ok")

	// h'：X は h1 しか知らない（A・C とも ok・h1）。鯖C から → A を left にしてから、h2 で ok・h2 に戻す
	a6, c6 := h.person(h.a), h.person(h.c)
	x6 := h.first(a6)
	h.mustLogin("h': C by h1", c6, h.pair(c6, a6, h1, h.at(1)))
	h.mustLogin("h'", c6, h.pair(c6, a6, h1, h.at(1)), []string{h.leave(a6, h1, h.at(2))}, h.pair(c6, a6, h2, h.at(3)))
	if r, _ := h.row(a6); r.State != "ok" || r.Hid == nil || *r.Hid != h2 {
		t.Fatalf("h': A %+v", r)
	}
	_ = x6

	// h''：X は許可の確かめで A を left（h1）と知っている → 鯖C から入ると h2 で戻る
	a7, c7 := h.person(h.a), h.person(h.c)
	x7 := h.first(a7)
	h.mustLogin("h'': C", c7, h.pair(c7, a7, h1, h.at(1)))
	h.set(a7, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	h.mustLogin("h''", c7, h.pair(c7, a7, h1, h.at(1)), []string{h.leave(a7, h1, h.at(2))}, h.pair(c7, a7, h2, h.at(3)))
	h.rowIs("h'': A ok", a7, x7, "ok")

	// h'''：h'' のあと（A は left）、鯖C より先に鯖A から入る → L の行を h2 で戻して入る
	a8, c8 := h.person(h.a), h.person(h.c)
	x8 := h.first(a8)
	h.mustLogin("h''': C", c8, h.pair(c8, a8, h1, h.at(1)))
	h.set(a8, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	if got := h.mustLogin("h'''", a8, h.pair(a8, c8, h2, h.at(3))); got != x8 {
		t.Fatal("h'''")
	}
	h.rowIs("h''': A ok", a8, x8, "ok")
	// 別の相手と組み直しても、外したホームは戻らない（N4-L2）：A が left のとき、鯖A↔鯖D の対で鯖A から入る → 403
	a9, c9, d9 := h.person(h.a), h.person(h.c), h.person(h.d)
	x9 := h.first(a9)
	h.mustLogin("L2: C", c9, h.pair(c9, a9, h1, h.at(1)))
	h.set(a9, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	_, err = h.loginW(a9, h.pair(a9, d9, h2, h.at(3)))
	refusedLogin(t, "N4-L2", err, http.StatusForbidden, "外されています")
	h.rowIs("N4-L2: A still left", a9, x9, "left")
	h.rowIs("N4-L2: D not added", d9, x9, "") // PR #47 見直し M-1：外したホームの新しい相手は足さない
	if _, err := h.loginW(d9, h.pair(d9, a9, h2, h.at(3))); err == nil {
		if r, ok := h.row(d9); ok && r.UserID == x9 {
			t.Fatal("N4-L2: D entered X")
		}
	}
	// 場面 2：X は鯖A（left）だけを知っている。鯖A↔鯖D の対 → D を足さず、A も戻らない
	a9b, d9b := h.person(h.a), h.person(h.d)
	x9b := h.first(a9b)
	h.set(a9b, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	_, err = h.loginW(a9b, h.pair(a9b, d9b, h2, h.at(3)))
	refusedLogin(t, "N4-L2 only A", err, http.StatusForbidden, "外れています")
	h.rowIs("N4-L2 only A: A left", a9b, x9b, "left")
	h.rowIs("N4-L2 only A: D", d9b, x9b, "")
	if n := scalar[int](t, h.ctx, "SELECT count(*) FROM auth_aurora_account_home_pending WHERE user_id = $1", x9b); n != 0 {
		t.Fatalf("N4-L2 only A: pending %d", n)
	}

	// n：鯖B の管理者が left の鯖A を [戻す]（hid を消し hid_eff ＝ 戻した時刻）。そのあと鯖C から前の組 h1 の外すが届く → A は ok のまま
	a10, c10 := h.person(h.a), h.person(h.c)
	x10 := h.first(a10)
	h.mustLogin("n: C", c10, h.pair(c10, a10, h1, h.at(1)))
	h.set(a10, "state = 'ok', hid = NULL, hid_eff = $3, left_hid = NULL, left_at = NULL", time.Now().Unix())
	h.mustLogin("n", c10, h.pair(c10, a10, h1, h.at(1)), []string{h.leave(a10, h1, h.at(2))})
	h.rowIs("n: A ok", a10, x10, "ok")

	// v：A が h1 で外し、C も別の組で外した（両方 left）。そのあと A↔C で h3 を作り、鯖A から入る → 戻らず、[戻す] の文
	a11, c11 := h.person(h.a), h.person(h.c)
	x11 := h.first(a11)
	h.mustLogin("v: C", c11, h.pair(c11, a11, h1, h.at(1)))
	h.set(a11, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	h.set(c11, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h2, h.at(3))
	_, err = h.loginW(a11, h.pair(a11, c11, uuid.New(), h.at(4)))
	refusedLogin(t, "v", err, http.StatusForbidden, "全部外れています")
	h.rowIs("v: A left", a11, x11, "left")
	h.rowIs("v: C left", c11, x11, "left")

	// A.8 の 5・T2-8：P が left で left_hid ＝ 決める対の hid → L を足して入る
	a12, c12 := h.person(h.a), h.person(h.c)
	x12 := h.first(a12)
	h.set(a12, "state = 'left', left_hid = $3, left_at = to_timestamp($4)", h1, h.at(2))
	if got := h.mustLogin("T2-8 left", c12, h.pair(c12, a12, h1, h.at(1))); got != x12 {
		t.Fatal("T2-8 left")
	}
	h.rowIs("T2-8: A stays left", a12, x12, "left")
	// 外す証明を出したのが X に無い人なら何もしない。悪い外す証明も何もしない
	a13, c13 := h.person(h.a), h.person(h.c)
	x13 := h.first(a13)
	h.mustLogin("T4 other", c13, h.pair(c13, a13, h1, h.at(1)))
	bad := h.sign(h.m, homeCert{Act: "leave", Iss: h.a.node, Kid: h.a.kid(), Hid: h1.String(), Sub: a13.sub.String(), Iat: h.at(2), Eff: h.at(2)})
	h.mustLogin("T4-1", c13, h.pair(c13, a13, h1, h.at(1)), []string{bad})
	h.rowIs("T4-1: A ok", a13, x13, "ok")
}

// TestHomeBRelinkedAway：付け替えた元は L・P・Q のどれで来ても足さない（4.3 の t”'・t””・t””'。7 回目 M-1）。
func TestHomeBRelinkedAway(t *testing.T) {
	h := newHBEnv(t)
	a, c, d := h.person(h.a), h.person(h.c), h.person(h.d)
	x := h.first(a)
	h1 := uuid.New()
	h.mustLogin("C", c, h.pair(c, a, h1, h.at(1)))
	// 鯖A → 鯖D の付け替え（M-8 と同じ形を直に）
	h.set(a, "home_node_id = $3, home_user_id = $4, hid = NULL, hid_eff = $5", h.d.node, d.sub, time.Now().Unix())
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_relinks (user_id, from_node_id, from_user_id, to_node_id, to_user_id, mid, from_name, to_name)
		VALUES ($1, $2, $3, $4, $5, $6, '鯖A', '鯖D')`, x, h.a.node, a.sub, h.d.node, d.sub, uuid.New()); err != nil {
		t.Fatal(err)
	}
	// t'''：悪くなった鯖A の管理者が、a のログインと h1 の対を添えて入る → 403（引っ越しました）
	_, err := h.loginW(a, h.pair(a, c, h1, h.at(1)))
	refusedLogin(t, "t'''", err, http.StatusForbidden, "引っ越しました")
	// t''''：鯖C から h1 の対を添えて入る → X に入る。鯖A は足さない
	if got := h.mustLogin("t''''", c, h.pair(c, a, h1, h.at(1))); got != x {
		t.Fatal("t''''")
	}
	h.rowIs("t'''': A", a, x, "")
	// t'''''：初めて来る鯖C の人が、h1 の対（P ＝ 鯖A の人 a は付け替えた元）と自分の外す証明を添える → 403。Y を作らない
	c2 := h.person(h.c)
	before := h.accounts()
	_, err = h.loginW(c2, h.pair(c2, a, h1, h.at(1)), []string{h.leave(c2, h1, h.at(2))})
	refusedLogin(t, "t'''''", err, http.StatusForbidden, "外されています")
	if h.accounts() != before {
		t.Fatal("t''''': created")
	}
}

// TestHomeBConcurrent：鯖A からの足すと、鯖C からの初めてのログインが同時に来ても、アカウントが 1 つで、ホームの行も 1 つ（4.2.5・13 章）。
func TestHomeBConcurrent(t *testing.T) {
	h := newHBEnv(t)
	for round := 0; round < 12; round++ {
		a, c := h.person(h.a), h.person(h.c)
		var x uuid.UUID
		if round%2 == 0 {
			x = h.first(a) // X（鯖A）があるところへ、鯖A から足す・鯖C から初めて、が同時に
		}
		hid := uuid.New()
		var wg sync.WaitGroup
		res := make([]error, 2)
		ids := make([]uuid.UUID, 2)
		for i, l := range []who{a, c} {
			wg.Add(1)
			go func(i int, l who) {
				defer wg.Done()
				other := c
				if i == 1 {
					other = a
				}
				u, err := h.loginW(l, h.pair(l, other, hid, h.at(1)))
				res[i], ids[i] = err, u.ID
			}(i, l)
		}
		wg.Wait()
		ra, okA := h.row(a)
		rc, okC := h.row(c)
		if !okA || !okC || ra.UserID != rc.UserID {
			t.Fatalf("round %d: rows A %v %s / C %v %s (errs %v)", round, okA, ra.UserID, okC, rc.UserID, res)
		}
		if x != uuid.Nil && ra.UserID != x {
			t.Fatalf("round %d: not X", round)
		}
		for i := range res {
			if res[i] != nil {
				refusedLogin(t, fmt.Sprintf("round %d", round), res[i], http.StatusConflict, "同時")
			} else if ids[i] != ra.UserID {
				t.Fatalf("round %d: login %d entered %s", round, i, ids[i])
			}
		}
		n := scalar[int](t, h.ctx, `SELECT count(DISTINCT user_id) FROM auth_aurora_account_homes WHERE (home_node_id, home_user_id) IN (($1, $2), ($3, $4))`,
			h.a.node, a.sub, h.c.node, c.sub)
		if n != 1 {
			t.Fatalf("round %d: %d accounts", round, n)
		}
	}
}

// TestHomeBPendingRescue：待ちの行は、そこから入れば本当に X に入れるものだけ救済の入口に数える（7.4・付録 A.8）。
func TestHomeBPendingRescue(t *testing.T) {
	h := newHBEnv(t)
	setWatchStarted(t, h.ctx, 30*24*time.Hour)
	for _, s := range []testServer{h.a, h.c, h.d, h.e} {
		if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days') ON CONFLICT (node_id) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at", s.node); err != nil {
			t.Fatal(err)
		}
	}
	eval := func(x uuid.UUID) rescueEval {
		t.Helper()
		ev, err := evalAccountRescue(h.ctx, dbAuth, x, "aurora", false, "active", "ok", time.Now(),
			func(n string) (homeWatch, error) { return loadHomeWatch(h.ctx, dbAuth, n) }, func() string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	// X：鯖A が ok、鯖E（鍵を控えていない）が待ちの行
	a, e := h.person(h.a), h.person(h.e)
	x := h.first(a)
	he := uuid.New()
	h.mustLogin("pending", a, h.pair(a, e, he, h.at(1)))
	if !h.pending(x, e) {
		t.Fatal("no pending")
	}
	// 1：鯖E が届いている → 断る（鯖E から入れる）
	if _, err := dbAuth.Exec(h.ctx, "UPDATE auth_aurora_home_status SET last_ok_at = now() WHERE node_id = $1", h.e.node); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x); ev.Code == "" || !strings.Contains(ev.Name, "待ち") {
		t.Fatalf("1: %+v", ev.Code)
	}
	// 3：待ちのホームを止めている → 数えない
	if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", h.e.node); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("3: %s", ev.Code)
	}
	if _, err := dbAuth.Exec(h.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", h.e.node); err != nil {
		t.Fatal(err)
	}
	// 2：組の相手（鯖A）を止めている → 数えない（鯖A は止めた時刻から数える）
	if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_blocks (node_id, blocked_at) VALUES ($1, now() - interval '8 days')", h.a.node); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("2: %s", ev.Code)
	}
	if _, err := dbAuth.Exec(h.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", h.a.node); err != nil {
		t.Fatal(err)
	}
	// 4：相手が cut → 数えない（入口 0 なので cut から 7 日で開く。ここではもう 8 日）
	h.set(a, "state = 'cut', cut_at = now() - interval '8 days'")
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("4: %s", ev.Code)
	}
	// 5：相手が同じ組で left → 数える
	h.set(a, "state = 'left', cut_at = NULL, left_hid = $3, left_at = now() - interval '8 days'", he)
	if ev := eval(x); ev.Code == "" {
		t.Fatal("5: counted pending not refused")
	}
	// 6：相手が別の組で left → 数えない
	h.set(a, "left_hid = $3", uuid.New())
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("6: %s", ev.Code)
	}
	h.set(a, "state = 'ok', left_hid = NULL, left_at = NULL")
	// 9：鯖E の鍵を控えたが、待ちの行の kid と違う → 数えない
	other := newTestServer(t, 'e')
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, h.e.node, other.kid(), []byte(other.pub)); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("9: %s", ev.Code)
	}
	if _, err := dbAuth.Exec(h.ctx, `UPDATE auth_aurora_peer_keys SET kid = $2, pub = $3 WHERE node_id = $1`, h.e.node, h.e.kid(), []byte(h.e.pub)); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x); ev.Code == "" {
		t.Fatal("9: kid matches, should count")
	}
	// 8：鯖E の人の行がほかのアカウント Y にある → 数えない
	y := h.first(e)
	if ev := eval(x); ev.Code != "" {
		t.Fatalf("8: %s", ev.Code)
	}
	_ = y
	// 10：鯖B の相手に置かれていない待ちのホーム → 数えない
	a2, z := h.person(h.a), who{s: newTestServer(t, 'z'), sub: uuid.New()}
	z.s.node = randomNodeID(t)
	x2 := h.first(a2)
	h.mustLogin("10", a2, h.pair(a2, z, uuid.New(), h.at(1)))
	if !h.pending(x2, z) {
		t.Fatal("10: no pending")
	}
	if _, err := dbAuth.Exec(h.ctx, "INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now())", z.s.node); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x2); ev.Code != "" {
		t.Fatalf("10: %s", ev.Code)
	}
	// 7：X の入口が 2 つ → 数えない
	a3, d3, e3 := h.person(h.a), h.person(h.d), h.person(h.e)
	x3 := h.first(a3)
	h.mustLogin("7: D", d3, h.pair(d3, a3, uuid.New(), h.at(1)))
	if _, err := dbAuth.Exec(h.ctx, `INSERT INTO auth_aurora_account_home_pending (user_id, home_node_id, home_user_id, hid, kid, added_via, via_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, x3, h.e.node, e3.sub, uuid.New(), h.e.kid(), h.a.node, a3.sub); err != nil {
		t.Fatal(err)
	}
	if ev := eval(x3); ev.Code != "" {
		t.Fatalf("7: %s", ev.Code)
	}
}

// TestHomeBNotices：ホームが知らせてきた増やす予約の帯（3.7 の鯖B）。知らせたホームだけが取り下げられる。
func TestHomeBNotices(t *testing.T) {
	h := newHBEnv(t)
	a := h.person(h.a)
	x := h.first(a)
	at := time.Now().Add(72 * time.Hour).Unix()
	recordHomeAdding(h.ctx, x, h.a.node, "鯖A", "鯖C", at)
	out := map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	n, _ := out["home_adding"].(map[string]any)
	if n == nil || n["home_name"] != "鯖A" || n["to_name"] != "鯖C" {
		t.Fatalf("adding: %v", out)
	}
	recordHomeAdding(h.ctx, x, h.d.node, "", "", 0) // ほかのホームの「無し」では消さない
	out = map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if out["home_adding"] == nil {
		t.Fatal("cleared by another home")
	}
	recordHomeAdding(h.ctx, x, h.a.node, "", "", 0)
	out = map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if out["home_adding"] != nil {
		t.Fatal("not cleared")
	}
	// 許可の確かめの答えに adding_home があれば帯に（auroraRefreshVerdict）
	sid := h.session(x, h.a.node)
	gid := scalar[uuid.UUID](t, h.ctx, "SELECT grant_id FROM auth_aurora_sessions WHERE session_id = $1", sid)
	h.core.set("GET "+h.a.node+"/grants/"+gid.String(), http.StatusOK, fmt.Sprintf(`{"active":true,"adding_home":{"to_name":"鯖C","at":%d}}`, at))
	if _, err := auroraRefreshVerdict(h.ctx, sid); err != nil {
		t.Fatal(err)
	}
	out = map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if n, _ := out["home_adding"].(map[string]any); n == nil || n["home_name"] != "鯖A" {
		t.Fatalf("from grant: %v", out)
	}
	// 足したあと 1 回：「鯖C からも入れるようになりました」→ 閉じたら出ない
	c := h.person(h.c)
	h.mustLogin("add", c, h.pair(c, a, uuid.New(), h.at(1)))
	out = map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if out["home_adding"] != nil || out["home_linked"] == nil {
		t.Fatalf("linked: %v", out)
	}
	if w := callAs(accountHomesSeenHandler, x, uuid.Nil, nil); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	out = map[string]any{}
	accountHomeNotices(h.ctx, x, out)
	if out["home_linked"] != nil {
		t.Fatal("seen")
	}
	// セキュリティ設定の一覧：2 つのホームと、いま入っているホーム
	w := callAs(accountHomesHandler, x, sid, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"current":true`) || strings.Count(w.Body.String(), `"state":"ok"`) != 2 {
		t.Fatalf("account-homes: %d %s", w.Code, w.Body.String())
	}
}

// PR #47 見直し L-1：T1-1・T1-2 はロックのあとでも見直す。L が切られた・アカウントが止まったなら、当てはめで何も足さない。
func TestHomeBApplyRecheckAfterLock(t *testing.T) {
	h := newHBEnv(t)
	lp, err := auroraLoginPeers(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"cut", "blocked account"} {
		a, d := h.person(h.a), h.person(h.d)
		x := h.first(a)
		set, err := readHomeCerts(h.ctx, lp.Self, a.s.node, a.sub, h.pair(a, d, uuid.New(), h.at(1)), time.Now())
		if err != nil || set == nil {
			t.Fatalf("%s: read %v", kind, err)
		}
		// 読んだあと・ロックの前に、管理者が L を切った／アカウントを止めた
		if kind == "cut" {
			h.set(a, "state = 'cut', cut_at = now()")
		} else if _, err := dbAuth.Exec(h.ctx, "UPDATE users SET status = 'banned' WHERE id = $1", x); err != nil {
			t.Fatal(err)
		}
		if err := applyHomeCertsTo(h.ctx, x, a.s.node, a.sub, set); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		h.rowIs(kind+": D not added", d, x, "")
	}
}
