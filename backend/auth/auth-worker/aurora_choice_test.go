package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// choiceEnv は M4 の試験の 3 台（鯖A・鯖C・鯖D）と、鯖B（この DB）の準備。
type choiceEnv struct {
	ctx     context.Context
	t       *testing.T
	a, c, d testServer
	eff     int64
	profile *fakeProfile
	adminID uuid.UUID
}

func newChoiceEnv(t *testing.T) *choiceEnv {
	ctx := testDB(t)
	e := &choiceEnv{ctx: ctx, t: t, a: newTestServer(t, 'a'), c: newTestServer(t, 'c'), d: newTestServer(t, 'd')}
	e.a.node, e.c.node, e.d.node = randomNodeID(t), randomNodeID(t), randomNodeID(t)
	e.profile = &fakeProfile{names: map[string]string{}}
	psrv := httptest.NewServer(e.profile)
	t.Cleanup(psrv.Close)
	oldProfile, oldKey := profileServiceURL, internalAPIKey
	profileServiceURL, internalAPIKey = psrv.URL, "test-internal-key"
	t.Cleanup(func() { profileServiceURL, internalAPIKey = oldProfile, oldKey })
	core := newFakeCore(randomNodeID(t))
	srv := httptest.NewServer(core)
	t.Cleanup(srv.Close)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, maxAccts: 1 << 30, newDay: 1 << 30, sessMax: 24 * time.Hour}
	resetPeersCache()
	for _, s := range []testServer{e.a, e.c, e.d} {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, s.node, s.kid(), []byte(s.pub)); err != nil {
			t.Fatal(err)
		}
	}
	e.eff = time.Now().Add(-time.Hour).Unix()
	e.adminID = uuid.New()
	hash, _ := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'admin', $2, $3, 'local', TRUE)`,
		e.adminID, randomLoginID(t, "admin"), string(hash)); err != nil {
		t.Fatal(err)
	}
	return e
}

// login は鯖C（home）から chain を添えて入る（findOrCreateAuroraAccount まで）。
func (e *choiceEnv) login(home testServer, homeName, sub string, chain []string) (sessionUser, error) {
	e.t.Helper()
	as := auroraAssertion{Iss: home.node, Sub: sub, Gid: uuid.NewString(), Name: "たろう"}
	var ch *moveChainResult
	if len(chain) > 0 {
		ch = checkMoveChain(e.ctx, home.node, as, chain)
	}
	return findOrCreateAuroraAccount(e.ctx, bReq{Home: home.node, HomeName: homeName}, as, ch)
}

// session は u のセッション（共通ログイン。ホーム鯖 home）を作る。
func (e *choiceEnv) session(u uuid.UUID, home string) uuid.UUID {
	e.t.Helper()
	f := rescueFixture{ctx: e.ctx, t: e.t, home: home, userID: u}
	gid := uuid.New()
	sid, _ := f.addSession(&gid)
	return sid
}

func (e *choiceEnv) state(u uuid.UUID) string {
	e.t.Helper()
	return scalar[string](e.t, e.ctx, `SELECT a.home_node_id || ' ' || a.home_user_id || ' ' || a.home_state || ' ' || u.status || ' ' || u.provider_id
		FROM test_acct_home a JOIN users u ON u.id = a.user_id WHERE a.user_id = $1`, u)
}

// callAs はセッションつきで handler を呼ぶ（sessionID も入れる）。
func callAs(h gin.HandlerFunc, who, sid uuid.UUID, body any, params ...gin.Param) *httptest.ResponseRecorder {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set("userUUID", who)
	if sid != uuid.Nil {
		c.Set("sessionID", sid)
	}
	h(c)
	c.Writer.WriteHeaderNow()
	return w
}

func choiceRefused(err error, status int, text string) bool {
	var r *assertionRefusal
	return errors.As(err, &r) && r.status == status && strings.Contains(r.msg, text)
}

// TestChooseOldAccount：鯖B に X（鯖A）と Y（鯖C）があり、鯖C から鎖を添えて入る → Y に入り、選ぶ画面。X を選ぶと X を鯖C に付け替え、Y を止める。
// 付け替えを戻すと両方とも元に戻り、その mid はもう使わない（選ぶ画面も出ない）。
func TestChooseOldAccount(t *testing.T) {
	e := newChoiceEnv(t)
	x := newAuroraAccount(t, e.ctx, e.a.node, "たろう@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "たろう@鯖C")
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)}
	u, err := e.login(e.c, "鯖C", y.homeUser.String(), chain)
	if err != nil || u.ID != y.userID {
		t.Fatalf("login with both accounts: %+v %v", u, err)
	}
	if n := scalar[int](t, e.ctx, "SELECT cardinality(candidates) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 1 {
		t.Fatalf("choice candidates: %d", n)
	}
	ySid := e.session(y.userID, e.c.node)
	xSid := e.session(x.userID, e.a.node)
	// 知らせ：あとで決めたセッションでは出さず、ほかのセッションでは出す
	if choiceNotice(e.ctx, y.userID, ySid) == nil {
		t.Fatal("no choice notice")
	}
	if w := callAs(choiceLaterHandler, y.userID, ySid, nil); w.Code != 204 {
		t.Fatalf("later: %d", w.Code)
	}
	if choiceNotice(e.ctx, y.userID, ySid) != nil || choiceNotice(e.ctx, y.userID, uuid.New()) == nil {
		t.Fatal("later should hide the notice only for that session")
	}
	// 画面の中身
	w := callAs(choiceGetHandler, y.userID, ySid, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "たろう@鯖A") {
		t.Fatalf("choice view: %d %s", w.Code, w.Body)
	}
	// 選べないアカウント
	if w := callAs(choicePostHandler, y.userID, ySid, map[string]string{"keep": uuid.NewString()}); w.Code != 400 {
		t.Fatalf("keep a stranger: %d %s", w.Code, w.Body)
	}
	// X の鯖A での名前を控えてある（付け替えで残さない。PR #53 見直し 2）
	homeDisp := func() string {
		return scalar[string](t, e.ctx, "SELECT COALESCE(home_display_name, '-') FROM auth_aurora_account_homes WHERE user_id = $1", x.userID)
	}
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_account_homes SET home_display_name = 'たろうA' WHERE user_id = $1", x.userID); err != nil {
		t.Fatal(err)
	}
	// X を選ぶ
	w = callAs(choicePostHandler, y.userID, ySid, map[string]string{"keep": x.userID.String()})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"token"`) {
		t.Fatalf("choose X: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); s != e.c.node+" "+y.homeUser.String()+" ok active "+e.c.node+":"+y.homeUser.String() {
		t.Fatalf("X after choice: %s", s)
	}
	mark := supersededMark(y.userID)
	if s := e.state(y.userID); s != mark+" "+y.userID.String()+" superseded suspended "+mark {
		t.Fatalf("Y after choice: %s", s)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_sessions WHERE id = ANY($1)", []uuid.UUID{xSid, ySid}); n != 0 {
		t.Fatal("old sessions survived")
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_sessions WHERE user_id = $1 AND home_node_id = $2", x.userID, e.c.node); n != 1 {
		t.Fatal("no new session for X")
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 0 {
		t.Fatal("choice remains")
	}
	if name := scalar[string](t, e.ctx, "SELECT username FROM users WHERE id = $1", x.userID); name != "たろう@鯖C" {
		t.Fatalf("X name: %s", name)
	}
	if d := homeDisp(); d != "-" {
		t.Fatalf("X home_display_name after choice: %s", d)
	}
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_account_homes SET home_display_name = 'たろうC' WHERE user_id = $1", x.userID); err != nil {
		t.Fatal(err)
	}
	// 2 回目は選べない
	if w := callAs(choicePostHandler, y.userID, ySid, map[string]string{"keep": y.userID.String()}); w.Code != 404 {
		t.Fatalf("second choice: %d", w.Code)
	}
	// これからは鯖C から X に入る。鯖A の古い証明は 403（引っ越した）
	if u, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil || u.ID != x.userID {
		t.Fatalf("login after choice: %+v %v", u, err)
	}
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); !choiceRefused(err, 403, "引っ越しました") {
		t.Fatalf("old home after choice: %v", err)
	}

	// 付け替えを戻す（管理者。パスワードが要る）
	p := gin.Param{Key: "id", Value: x.userID.String()}
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]string{"admin_password": "wrong"}, p); w.Code == 200 {
		t.Fatal("undo without the admin password")
	}
	if w := callH(adminAuroraUndoRelinkHandler, x.userID, map[string]string{"admin_password": "admin-password"}, p); w.Code != 403 {
		t.Fatalf("undo by a non-admin: %d", w.Code)
	}
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, p); w.Code != 200 {
		t.Fatalf("undo: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); s != e.a.node+" "+x.homeUser.String()+" ok active "+e.a.node+":"+x.homeUser.String() {
		t.Fatalf("X after undo: %s", s)
	}
	if s := e.state(y.userID); s != e.c.node+" "+y.homeUser.String()+" ok active "+e.c.node+":"+y.homeUser.String() {
		t.Fatalf("Y after undo: %s", s)
	}
	if name := scalar[string](t, e.ctx, "SELECT username FROM users WHERE id = $1", x.userID); name != "たろう@鯖A" {
		t.Fatalf("X name after undo: %s", name)
	}
	if d := homeDisp(); d != "-" {
		t.Fatalf("X home_display_name after undo: %s", d)
	}
	// 戻した mid の鎖は使わない：鯖C からは Y に入り、選ぶ画面も出ない
	if u, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil || u.ID != y.userID {
		t.Fatalf("login after undo: %+v %v", u, err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 0 {
		t.Fatal("choice offered again with an undone move")
	}
	// 戻したあとは、鯖A から X に入れる
	if u, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); err != nil || u.ID != x.userID {
		t.Fatalf("old home after undo: %+v %v", u, err)
	}
	// 2 回は戻せない
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, p); w.Code != 404 {
		t.Fatalf("second undo: %d", w.Code)
	}
}

// TestChooseCurrentAccount：Y を選ぶと X を止める。X の証明では 403（選ばなかった）。選び直させると、また選ぶ画面が出る。
func TestChooseCurrentAccount(t *testing.T) {
	e := newChoiceEnv(t)
	x := newAuroraAccount(t, e.ctx, e.a.node, "じろう@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "じろう@鯖C")
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil {
		t.Fatal(err)
	}
	ySid := e.session(y.userID, e.c.node)
	xSid := e.session(x.userID, e.a.node)
	w := callAs(choicePostHandler, y.userID, ySid, map[string]string{"keep": y.userID.String()})
	if w.Code != 200 || strings.Contains(w.Body.String(), "token") {
		t.Fatalf("choose Y: %d %s", w.Code, w.Body)
	}
	// 選ばなかった X もホームを印にして空ける（見直し M-1）
	if mk := supersededMark(x.userID); e.state(x.userID) != mk+" "+x.userID.String()+" superseded suspended "+mk {
		t.Fatalf("X after choosing Y: %s", e.state(x.userID))
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", xSid); n != 0 {
		t.Fatal("X session survived")
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", ySid); n != 1 {
		t.Fatal("Y session was removed")
	}
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); !choiceRefused(err, 403, "もう 1 つのアカウントを使うと選んだ") {
		t.Fatalf("superseded account: %v", err)
	}
	// 次に鯖C から鎖を添えて入っても、もう選ばせない
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 0 {
		t.Fatal("offered again after choosing")
	}
	// 管理者の「止める・戻す」では触らない
	if w := callH(adminAuroraResumeHandler, e.adminID, nil, gin.Param{Key: "id", Value: x.userID.String()}); w.Code != 409 {
		t.Fatalf("resume a superseded account: %d", w.Code)
	}
	// 一覧に出る
	w = callAs(adminAuroraAccountsHandler, e.adminID, uuid.Nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"superseded"`) || !strings.Contains(w.Body.String(), `"choice_resettable"`) {
		t.Fatalf("admin list: %d %s", w.Code, w.Body)
	}
	// 選び直させる：X が戻り、次に鯖C から入るとまた選ぶ画面（mid は使えるまま）
	p := gin.Param{Key: "id", Value: x.userID.String()}
	if w := callH(adminAuroraRechooseHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, p); w.Code != 200 {
		t.Fatalf("rechoose: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); s != e.a.node+" "+x.homeUser.String()+" ok active "+e.a.node+":"+x.homeUser.String() {
		t.Fatalf("X after rechoose: %s", s)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_sessions WHERE id = $1", ySid); n != 0 {
		t.Fatal("Y session survived the rechoose")
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choices WHERE user_id = $1", y.userID); n != 1 {
		t.Fatal("rechoose did not arm the choice")
	}
	ySid2 := e.session(y.userID, e.c.node)
	if w := callAs(choicePostHandler, y.userID, ySid2, map[string]string{"keep": x.userID.String()}); w.Code != 200 {
		t.Fatalf("choose again: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); !strings.HasPrefix(s, e.c.node+" "+y.homeUser.String()+" ok active") {
		t.Fatalf("X after second choice: %s", s)
	}
	// 選び直させる（X を選んだあと）：X は鯖A に、Y は鯖C に戻る
	if w := callH(adminAuroraRechooseHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, gin.Param{Key: "id", Value: y.userID.String()}); w.Code != 200 {
		t.Fatalf("rechoose after X: %d %s", w.Code, w.Body)
	}
	if s := e.state(y.userID); s != e.c.node+" "+y.homeUser.String()+" ok active "+e.c.node+":"+y.homeUser.String() {
		t.Fatalf("Y after the second rechoose: %s", s)
	}
	if s := e.state(x.userID); !strings.HasPrefix(s, e.a.node+" "+x.homeUser.String()+" ok active") {
		t.Fatalf("X after the second rechoose: %s", s)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_relinks WHERE user_id = $1", x.userID); n != 0 {
		t.Fatalf("rechoose should drop the relink so the move stays usable: %d", n)
	}
}

// TestChooseTwoOldAccounts：鎖に元のアカウントが 2 つ（A → C → D で X1・X2）で、鯖D のアカウントが無い：Y を作って入り、3 つから選ぶ。
func TestChooseTwoOldAccounts(t *testing.T) {
	e := newChoiceEnv(t)
	x1 := newAuroraAccount(t, e.ctx, e.a.node, "さぶろう@鯖A")
	x2 := newAuroraAccount(t, e.ctx, e.c.node, "さぶろう@鯖C")
	zsub := uuid.NewString()
	chain := []string{certFor(t, e.a, x1.homeUser.String(), e.c, x2.homeUser.String(), e.eff), certFor(t, e.c, x2.homeUser.String(), e.d, zsub, e.eff)}
	n0 := scalar[int](t, e.ctx, "SELECT count(*) FROM users")
	u, err := e.login(e.d, "鯖D", zsub, chain)
	if err != nil || u.ID == x1.userID || u.ID == x2.userID {
		t.Fatalf("two old accounts: %+v %v", u, err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM users"); n != n0+1 {
		t.Fatal("the new home account was not created")
	}
	if n := scalar[int](t, e.ctx, "SELECT cardinality(candidates) FROM auth_aurora_choices WHERE user_id = $1", u.ID); n != 2 {
		t.Fatalf("candidates: %d", n)
	}
	// 鎖の鯖を止めているあいだは選べない
	if _, err := dbAuth.Exec(e.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", e.c.node); err != nil {
		t.Fatal(err)
	}
	sid := e.session(u.ID, e.d.node)
	if w := callAs(choicePostHandler, u.ID, sid, map[string]string{"keep": x1.userID.String()}); w.Code != 403 {
		t.Fatalf("choose with a blocked server: %d %s", w.Code, w.Body)
	}
	if s := e.state(x1.userID); !strings.HasPrefix(s, e.a.node) {
		t.Fatal("changed while blocked")
	}
	if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", e.c.node); err != nil {
		t.Fatal(err)
	}
	if w := callAs(choicePostHandler, u.ID, sid, map[string]string{"keep": x1.userID.String()}); w.Code != 200 {
		t.Fatalf("choose X1: %d %s", w.Code, w.Body)
	}
	if s := e.state(x1.userID); !strings.HasPrefix(s, e.d.node+" "+zsub+" ok active") {
		t.Fatalf("X1: %s", s)
	}
	for _, id := range []uuid.UUID{x2.userID, u.ID} {
		if s := e.state(id); !strings.Contains(s, " superseded suspended ") {
			t.Fatalf("not superseded: %s", s)
		}
	}
	// 元が 2 つで、1 つが救済した（止めた）アカウントなら、今までどおり 403 で作らない
	y1 := newAuroraAccount(t, e.ctx, e.a.node, "しろう@鯖A")
	y2 := newAuroraAccount(t, e.ctx, e.c.node, "しろう@鯖C")
	y2.exec("UPDATE users SET status = 'suspended' WHERE id = $1", y2.userID)
	wsub := uuid.NewString()
	chain2 := []string{certFor(t, e.a, y1.homeUser.String(), e.c, y2.homeUser.String(), e.eff), certFor(t, e.c, y2.homeUser.String(), e.d, wsub, e.eff)}
	n0 = scalar[int](t, e.ctx, "SELECT count(*) FROM users")
	if _, err := e.login(e.d, "鯖D", wsub, chain2); !choiceRefused(err, 403, "止められています") {
		t.Fatalf("one of two is suspended: %v", err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM users"); n != n0 {
		t.Fatal("created an account")
	}
}

// TestChooseRecheck：選ぶときに鎖をもう一度確かめる（鍵を替えた・ほかのセッション）。付け替えだけを戻すと、鯖C からは新しいアカウント。
func TestChooseRecheck(t *testing.T) {
	e := newChoiceEnv(t)
	x := newAuroraAccount(t, e.ctx, e.a.node, "ごろう@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "ごろう@鯖C")
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil {
		t.Fatal(err)
	}
	// ふつうのセッション（ホーム鯖の許可が無い）からは付け替えられない
	if w := callAs(choicePostHandler, y.userID, uuid.New(), map[string]string{"keep": x.userID.String()}); w.Code != 409 {
		t.Fatalf("without an aurora session: %d", w.Code)
	}
	// 鯖A の鍵が替わった（控えと違う）：選べない
	other := newTestServer(t, 'z')
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_peer_keys SET kid = $2, pub = $3 WHERE node_id = $1", e.a.node, other.kid(), []byte(other.pub)); err != nil {
		t.Fatal(err)
	}
	sid := e.session(y.userID, e.c.node)
	if w := callAs(choicePostHandler, y.userID, sid, map[string]string{"keep": y.userID.String()}); w.Code != 409 {
		t.Fatalf("key changed: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); strings.Contains(s, "superseded") {
		t.Fatal("superseded with an unverifiable chain")
	}

	// ふつうの付け替え（Y が無い）を戻す：その mid はもう使わない。鯖C からは新しいアカウント（6.5）
	f := newAuroraAccount(t, e.ctx, e.c.node, "ろくろう@鯖C")
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_peer_keys SET kid = $2, pub = $3 WHERE node_id = $1", e.a.node, e.a.kid(), []byte(e.a.pub)); err != nil {
		t.Fatal(err)
	}
	g := newAuroraAccount(t, e.ctx, e.a.node, "ななこ@鯖A")
	gsub := uuid.NewString()
	gchain := []string{certFor(t, e.a, g.homeUser.String(), e.d, gsub, e.eff)}
	if u, err := e.login(e.d, "鯖D", gsub, gchain); err != nil || u.ID != g.userID {
		t.Fatalf("relink: %+v %v", u, err)
	}
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, gin.Param{Key: "id", Value: g.userID.String()}); w.Code != 200 {
		t.Fatalf("undo: %d %s", w.Code, w.Body)
	}
	u, err := e.login(e.d, "鯖D", gsub, gchain)
	if err != nil || u.ID == g.userID {
		t.Fatalf("after undo: %+v %v", u, err)
	}
	_ = f
	// 選び直させるものが無いアカウント
	if w := callH(adminAuroraRechooseHandler, e.adminID, map[string]string{"admin_password": "admin-password"}, gin.Param{Key: "id", Value: g.userID.String()}); w.Code != 404 {
		t.Fatalf("rechoose without a choice: %d", w.Code)
	}
}

// addServer は鯖B が鍵を控えた 4 台目の鯖を足す。
func (e *choiceEnv) addServer(c byte) testServer {
	e.t.Helper()
	s := newTestServer(e.t, c)
	s.node = randomNodeID(e.t)
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3)`, s.node, s.kid(), []byte(s.pub)); err != nil {
		e.t.Fatal(err)
	}
	resetPeersCache()
	return s
}

// deleteAccount は管理者がアカウントを消したあと（deleteUserAccount の aurora の枝）と同じ形にする。
func (e *choiceEnv) deleteAccount(u uuid.UUID) {
	e.t.Helper()
	if _, err := dbAuth.Exec(e.ctx, "UPDATE users SET status = 'deleted_data', username = NULL WHERE id = $1", u); err != nil {
		e.t.Fatal(err)
	}
}

// TestChooseThenMoveAgain（見直し M-1）：Y を選んだ人・元の 2 つから X1 を選んだ人が、次に引っ越しても入れる（選んだほうが付け替わる）。
// 選ばなかったアカウントは鎖に残らず、元のホームの古い証明は 403 のまま。
func TestChooseThenMoveAgain(t *testing.T) {
	e := newChoiceEnv(t)
	// 1. Y を選んだあと、鯖C → 鯖D
	x := newAuroraAccount(t, e.ctx, e.a.node, "はなこ@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "はなこ@鯖C")
	ac := certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), []string{ac}); err != nil {
		t.Fatal(err)
	}
	sid := e.session(y.userID, e.c.node)
	if w := callAs(choicePostHandler, y.userID, sid, map[string]string{"keep": y.userID.String()}); w.Code != 200 {
		t.Fatalf("choose Y: %d %s", w.Code, w.Body)
	}
	// 鯖C から入り直しても、付け替えるものが無いので move_rejected を残さない（見直し L-5）
	n0 := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'move_rejected'")
	if u, err := e.login(e.c, "鯖C", y.homeUser.String(), []string{ac}); err != nil || u.ID != y.userID {
		t.Fatalf("login from C after choosing Y: %+v %v", u, err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'move_rejected'"); n != n0 {
		t.Fatalf("move_rejected recorded for a superseded account: %d", n-n0)
	}
	dsub := uuid.NewString()
	cd := certFor(t, e.c, y.homeUser.String(), e.d, dsub, e.eff)
	u, err := e.login(e.d, "鯖D", dsub, []string{ac, cd})
	if err != nil || u.ID != y.userID {
		t.Fatalf("move again after choosing Y: %+v %v", u, err)
	}
	if s := e.state(y.userID); !strings.HasPrefix(s, e.d.node+" "+dsub+" ok active") {
		t.Fatalf("Y after moving to D: %s", s)
	}
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); !choiceRefused(err, 403, "もう 1 つのアカウントを使うと選んだ") {
		t.Fatalf("old home of the superseded account: %v", err)
	}

	// 2. 元の 2 つ（A → C → D）から X1 を選んだあと、鯖D → 鯖E
	srvE := e.addServer('e')
	x1 := newAuroraAccount(t, e.ctx, e.a.node, "たけし@鯖A")
	x2 := newAuroraAccount(t, e.ctx, e.c.node, "たけし@鯖C")
	zsub := uuid.NewString()
	c1 := certFor(t, e.a, x1.homeUser.String(), e.c, x2.homeUser.String(), e.eff)
	c2 := certFor(t, e.c, x2.homeUser.String(), e.d, zsub, e.eff)
	z, err := e.login(e.d, "鯖D", zsub, []string{c1, c2})
	if err != nil {
		t.Fatal(err)
	}
	zsid := e.session(z.ID, e.d.node)
	if w := callAs(choicePostHandler, z.ID, zsid, map[string]string{"keep": x1.userID.String()}); w.Code != 200 {
		t.Fatalf("choose X1: %d %s", w.Code, w.Body)
	}
	esub := uuid.NewString()
	c3 := certFor(t, e.d, zsub, srvE, esub, e.eff)
	u, err = e.login(srvE, "鯖E", esub, []string{c1, c2, c3})
	if err != nil || u.ID != x1.userID {
		t.Fatalf("move again after choosing X1: %+v %v", u, err)
	}
	if s := e.state(x1.userID); !strings.HasPrefix(s, srvE.node+" "+esub+" ok active") {
		t.Fatalf("X1 after moving to E: %s", s)
	}
	if _, err := e.login(e.c, "鯖C", x2.homeUser.String(), nil); !choiceRefused(err, 403, "もう 1 つのアカウントを使うと選んだ") {
		t.Fatalf("old home of X2: %v", err)
	}

	// 3. Y を選んだあと、元の鯖A へ戻る（A → C → A。鯖A の sub が X と同じ）
	p := newAuroraAccount(t, e.ctx, e.a.node, "ゆうこ@鯖A")
	q := newAuroraAccount(t, e.ctx, e.c.node, "ゆうこ@鯖C")
	pq := certFor(t, e.a, p.homeUser.String(), e.c, q.homeUser.String(), e.eff)
	if _, err := e.login(e.c, "鯖C", q.homeUser.String(), []string{pq}); err != nil {
		t.Fatal(err)
	}
	qsid := e.session(q.userID, e.c.node)
	if w := callAs(choicePostHandler, q.userID, qsid, map[string]string{"keep": q.userID.String()}); w.Code != 200 {
		t.Fatalf("choose Q: %d %s", w.Code, w.Body)
	}
	qp := certFor(t, e.c, q.homeUser.String(), e.a, p.homeUser.String(), e.eff+1)
	u, err = e.login(e.a, "鯖A", p.homeUser.String(), []string{pq, qp})
	if err != nil || u.ID != q.userID {
		t.Fatalf("move back to A after choosing Q: %+v %v", u, err)
	}
	if s := e.state(q.userID); !strings.HasPrefix(s, e.a.node+" "+p.homeUser.String()+" ok active") {
		t.Fatalf("Q after moving back: %s", s)
	}
}

// TestRevertDeletedAccount（見直し M-2）：止めた・付け替えたアカウントを消したあとは、［選び直させる］［付け替えを戻す］で戻さない（409）。
func TestRevertDeletedAccount(t *testing.T) {
	e := newChoiceEnv(t)
	pw := map[string]string{"admin_password": "admin-password"}
	// Y を選び、止めた X を消す → 選び直させるは 409。X は消したまま
	x := newAuroraAccount(t, e.ctx, e.a.node, "あきら@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "あきら@鯖C")
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil {
		t.Fatal(err)
	}
	if w := callAs(choicePostHandler, y.userID, e.session(y.userID, e.c.node), map[string]string{"keep": y.userID.String()}); w.Code != 200 {
		t.Fatalf("choose Y: %d %s", w.Code, w.Body)
	}
	e.deleteAccount(x.userID)
	if w := callH(adminAuroraRechooseHandler, e.adminID, pw, gin.Param{Key: "id", Value: y.userID.String()}); w.Code != 409 {
		t.Fatalf("rechoose with a deleted account: %d %s", w.Code, w.Body)
	}
	if s := e.state(x.userID); !strings.Contains(s, " superseded deleted_data ") {
		t.Fatalf("deleted X came back: %s", s)
	}
	if _, err := e.login(e.a, "鯖A", x.homeUser.String(), nil); err == nil {
		t.Fatal("logged in to a deleted account")
	}

	// X を選び、止めた Y を消す → 付け替えを戻すは 409。X は鯖C のまま
	x2 := newAuroraAccount(t, e.ctx, e.a.node, "いさむ@鯖A")
	y2 := newAuroraAccount(t, e.ctx, e.c.node, "いさむ@鯖C")
	chain2 := []string{certFor(t, e.a, x2.homeUser.String(), e.c, y2.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", y2.homeUser.String(), chain2); err != nil {
		t.Fatal(err)
	}
	if w := callAs(choicePostHandler, y2.userID, e.session(y2.userID, e.c.node), map[string]string{"keep": x2.userID.String()}); w.Code != 200 {
		t.Fatalf("choose X: %d %s", w.Code, w.Body)
	}
	e.deleteAccount(y2.userID)
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, pw, gin.Param{Key: "id", Value: x2.userID.String()}); w.Code != 409 {
		t.Fatalf("undo with a deleted superseded account: %d %s", w.Code, w.Body)
	}
	if s := e.state(y2.userID); !strings.Contains(s, " superseded deleted_data ") {
		t.Fatalf("deleted Y came back: %s", s)
	}
	if s := e.state(x2.userID); !strings.HasPrefix(s, e.c.node+" "+y2.homeUser.String()+" ok active") {
		t.Fatalf("X moved by a refused undo: %s", s)
	}

	// 付け替えたアカウントそのものを消したあとの［付け替えを戻す］も 409
	g := newAuroraAccount(t, e.ctx, e.a.node, "まこと@鯖A")
	gsub := uuid.NewString()
	if u, err := e.login(e.d, "鯖D", gsub, []string{certFor(t, e.a, g.homeUser.String(), e.d, gsub, e.eff)}); err != nil || u.ID != g.userID {
		t.Fatalf("relink: %+v %v", u, err)
	}
	e.deleteAccount(g.userID)
	if w := callH(adminAuroraUndoRelinkHandler, e.adminID, pw, gin.Param{Key: "id", Value: g.userID.String()}); w.Code != 409 {
		t.Fatalf("undo a deleted account: %d %s", w.Code, w.Body)
	}
	if s := e.state(g.userID); !strings.HasPrefix(s, e.d.node+" "+gsub+" ") {
		t.Fatalf("deleted account was moved back: %s", s)
	}
}

// TestChoiceBlockedAndConcurrent（見直し S-2・L-2）：鎖の鯖を止めているあいだは帯を出さない。同時に 2 回選んでも 1 回だけ。
func TestChoiceBlockedAndConcurrent(t *testing.T) {
	e := newChoiceEnv(t)
	x := newAuroraAccount(t, e.ctx, e.a.node, "けんじ@鯖A")
	y := newAuroraAccount(t, e.ctx, e.c.node, "けんじ@鯖C")
	chain := []string{certFor(t, e.a, x.homeUser.String(), e.c, y.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", y.homeUser.String(), chain); err != nil {
		t.Fatal(err)
	}
	if choiceNotice(e.ctx, y.userID, uuid.Nil) == nil {
		t.Fatal("no notice")
	}
	if _, err := dbAuth.Exec(e.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", e.a.node); err != nil {
		t.Fatal(err)
	}
	if choiceNotice(e.ctx, y.userID, uuid.Nil) != nil {
		t.Fatal("notice shown while a server of the chain is blocked")
	}
	if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", e.a.node); err != nil {
		t.Fatal(err)
	}
	if choiceNotice(e.ctx, y.userID, uuid.Nil) == nil {
		t.Fatal("notice not back after unblocking")
	}
	// 候補の元の行より前の鯖だけを止めている（D → A → C で D だけ）：選べるので帯も出す（2 回目の見直し L-1）
	p := newAuroraAccount(t, e.ctx, e.a.node, "まさお@鯖A")
	q := newAuroraAccount(t, e.ctx, e.c.node, "まさお@鯖C")
	dsub := uuid.NewString()
	pchain := []string{certFor(t, e.d, dsub, e.a, p.homeUser.String(), e.eff), certFor(t, e.a, p.homeUser.String(), e.c, q.homeUser.String(), e.eff)}
	if _, err := e.login(e.c, "鯖C", q.homeUser.String(), pchain); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(e.ctx, "INSERT INTO auth_aurora_home_blocks (node_id) VALUES ($1)", e.d.node); err != nil {
		t.Fatal(err)
	}
	if choiceNotice(e.ctx, q.userID, uuid.Nil) == nil {
		t.Fatal("notice hidden although only a server before the old account is blocked")
	}
	if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_blocks WHERE node_id = $1", e.d.node); err != nil {
		t.Fatal(err)
	}
	// 同時に 2 回：1 回は 200、もう 1 回は 404（FOR UPDATE で待ち、行が消えている）
	sid := e.session(y.userID, e.c.node)
	codes := make(chan int, 2)
	for _, keep := range []uuid.UUID{y.userID, x.userID} {
		go func(k uuid.UUID) {
			codes <- callAs(choicePostHandler, y.userID, sid, map[string]string{"keep": k.String()}).Code
		}(keep)
	}
	a, b := <-codes, <-codes
	if !(a == 200 && b == 404 || a == 404 && b == 200) {
		t.Fatalf("concurrent choices: %d %d", a, b)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_choice_results WHERE user_id = $1", y.userID); n != 1 {
		t.Fatalf("results: %d", n)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_supersedes WHERE result_id IN (SELECT id FROM auth_aurora_choice_results WHERE user_id = $1)", y.userID); n != 1 {
		t.Fatalf("supersedes: %d", n)
	}
}
