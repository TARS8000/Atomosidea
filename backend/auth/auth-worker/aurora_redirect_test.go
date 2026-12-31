package main

// ID 鯖のログイン画面へ飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5）の試験。
// 形だけの試験はいつも動く。鯖A（ID 鯖）と鯖B（作品鯖）を 1 つの DB で動かす試験は AURORA_TEST_PG と AURORA_TEST_REDIS があるときだけ。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestCleanReturnPath(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "/",
		"/":                            "/",
		"/videos/abc?x=1":              "/videos/abc?x=1",
		"/teams/%E3%81%82":             "/teams/%E3%81%82",
		"//evil.example/x":             "/",
		"/\\evil.example":              "/",
		"https://evil.example/":        "/",
		"javascript:alert(1)":          "/",
		"evil":                         "/",
		"/a\nb":                        "/",
		"/a\\b":                        "/",
		"/login":                       "/",
		"/login?admin=1":               "/",
		"/aurora/login-return#r=x":     "/",
		"/mypage#frag":                 "/mypage",
		"/" + strings.Repeat("a", 600): "/",
	} {
		if got := cleanReturnPath(in); got != want {
			t.Errorf("cleanReturnPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// 証明の ret：飛んで戻る形の要求は ret が合うときだけ、コードの形の要求は ret が無いときだけ通る。
func TestAssertionReturnBinding(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Now()
	rid := uuid.NewString()
	want := assertionExpect{Iss: testHome, Aud: testSelf, Rid: rid, Kid: kidOf(pub)}
	ret := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"
	a := testAssertion(pub, rid, now)
	a.Ret = returnHash(ret)
	tok, err := signAssertion(priv, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyAssertion(tok, pub, want, now); err == nil {
		t.Fatal("a return-bound assertion was accepted by a code-mode request")
	}
	w := want
	w.Ret = returnHash(ret)
	if _, err := verifyAssertion(tok, pub, w, now); err != nil {
		t.Fatalf("matching ret: %v", err)
	}
	w.Ret = returnHash(ret[:42] + "R")
	if _, err := verifyAssertion(tok, pub, w, now); err != errAssertionReturn {
		t.Fatalf("other ret: %v", err)
	}
	// ret の無い証明（コードの形で許可したもの）は、飛んで戻る形の要求には使えない
	plain, err := signAssertion(priv, testAssertion(pub, rid, now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyAssertion(plain, pub, w, now); err != errAssertionReturn {
		t.Fatalf("missing ret: %v", err)
	}
	if _, err := verifyAssertion(plain, pub, want, now); err != nil {
		t.Fatalf("code mode: %v", err)
	}
	// コードとはハッシュの頭が違う（打ったコードで飛んで戻る形の要求は引けない）
	if redirectHandleHash("KDPF7QXM") == loginCodeHash("KDPF7QXM") || returnHash("x") == redirectHandleHash("x") {
		t.Fatal("hash domains overlap")
	}
}

// redirEnv は鯖A（ID 鯖）と鯖B（作品鯖）。どちらとして動くかは as で替える（relayCore は相手あての口を相手の関数に渡す）。
type redirEnv struct {
	t        *testing.T
	core     *relayCore
	a, b     testServer
	aWeb     string
	bWeb     string
	sessions int
}

func newRedirEnv(t *testing.T) *redirEnv {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	jwtSecret = []byte(strings.Repeat("j", 40))
	e := &redirEnv{t: t, a: newTestServer(t, 'a'), b: newTestServer(t, 'b'), aWeb: "https://id.example.net", bWeb: "http://100.124.167.100:3005"}
	e.a.node, e.b.node = randomNodeID(t), randomNodeID(t)
	peer := func(s testServer, name string) loginPeer {
		return loginPeer{NodeID: s.node, NodeIDDisplay: formatNodeID(s.node), Name: name, Online: true, RemoteLogin: true, RemoteLoginMove: true,
			RemoteLoginMultiHome: true, RemoteLoginRedirect: true}
	}
	e.core = &relayCore{sites: map[string]*homeSite{
		e.a.node: {srv: e.a, name: "ID 鯖", peers: []loginPeer{peer(e.b, "作品鯖")}, web: e.aWeb},
		e.b.node: {srv: e.b, name: "作品鯖", peers: []loginPeer{peer(e.a, "ID 鯖")}, web: e.bWeb},
	}, down: map[string]bool{}, busy: map[string]bool{}, hits: map[string]int{}}
	srv := httptest.NewServer(e.core)
	t.Cleanup(srv.Close)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute,
		reauth: 10 * time.Minute, codeFailUser: 5, codeFailSite: 50, startIP: 100, startHome: 100, pendingHome: 50, pendingAll: 500,
		peerPollEvery: time.Millisecond, pollInterval: time.Millisecond, maxAccts: 1 << 30, newDay: 1 << 30, sessMax: 24 * time.Hour,
		grace: 7 * 24 * time.Hour, cacheOK: time.Minute}
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", e.a.node)
	// 鯖A は ID 鯖（自動の許可は ID 鯖だけ）。continue を呼ぶあいだだけ効く（鯖B の口は ID_SERVER を見ない）
	t.Setenv("ID_SERVER", "true")
	if _, err := dbAuth.Exec(ctx, `INSERT INTO site_backups (kind, node_id, login_kid) VALUES ('backup', $1, $2)`, e.a.node, e.a.kid()); err != nil {
		t.Fatal(err)
	}
	siteURLCache.Lock()
	siteURLCache.m = nil
	siteURLCache.Unlock()
	return e
}

func (e *redirEnv) as(s testServer) {
	e.core.mu.Lock()
	e.core.cur = s.node
	e.core.mu.Unlock()
	aurora.signKey = s.priv
	resetPeersCache()
}

// browser は鯖B のブラウザー（atm_aurora_login の Cookie を持つ）。
type browser struct{ cookie string }

// callB は鯖B の口（ログイン前）をブラウザーから呼ぶ（Cookie を送り、Set-Cookie を覚える）。
func (e *redirEnv) callB(br *browser, h gin.HandlerFunc, body any) *httptest.ResponseRecorder {
	e.as(e.b)
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(b))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.RemoteAddr = "192.0.2.10:1234"
	if br != nil && br.cookie != "" {
		c.Request.AddCookie(&http.Cookie{Name: auroraLoginCookie, Value: br.cookie})
	}
	h(c)
	c.Writer.WriteHeaderNow()
	if br != nil {
		for _, ck := range w.Result().Cookies() {
			if ck.Name == auroraLoginCookie {
				br.cookie = ck.Value
				if ck.MaxAge < 0 {
					br.cookie = ""
				}
			}
		}
	}
	return w
}

// start は鯖B で「ログイン」を押す（飛んで戻る形を望む）。返すのは ID 鯖の URL のフラグメントの行きの値。
func (e *redirEnv) start(br *browser, returnTo string) string {
	e.t.Helper()
	w := e.callB(br, startHandler, map[string]any{"home": e.a.node, "redirect": true, "return_to": returnTo})
	var r struct {
		Mode string `json:"mode"`
		URL  string `json:"url"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Mode != "redirect" {
		e.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	prefix := e.aWeb + "/aurora/continue#h="
	if !strings.HasPrefix(r.URL, prefix) || br.cookie == "" {
		e.t.Fatalf("start url/cookie: %s %q", r.URL, br.cookie)
	}
	return strings.TrimPrefix(r.URL, prefix)
}

// cont は ID 鯖で、ログインしている user が飛んできた（行きの値 h）。
func (e *redirEnv) cont(user uuid.UUID, h string) *httptest.ResponseRecorder {
	e.as(e.a)
	return callH(continueHandler, user, map[string]string{"h": h})
}

// ret は continue の答えの戻り先から、戻りの値を取り出す（戻り先が鯖B の決まったページであることも確かめる）。
func (e *redirEnv) ret(w *httptest.ResponseRecorder) string {
	e.t.Helper()
	var r struct {
		ReturnURL string `json:"return_url"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
		e.t.Fatalf("continue: %d %s", w.Code, w.Body)
	}
	prefix := e.bWeb + "/aurora/login-return#r="
	if !strings.HasPrefix(r.ReturnURL, prefix) {
		e.t.Fatalf("return url: %s", r.ReturnURL)
	}
	return strings.TrimPrefix(r.ReturnURL, prefix)
}

func (e *redirEnv) finish(br *browser, r string) *httptest.ResponseRecorder {
	return e.callB(br, finishHandler, map[string]string{"r": r})
}

// loggedInAs は finish の答えでログインできたか、できたなら鯖B のどのホームの人か（home_user_id）を返す。
func (e *redirEnv) loggedInAs(w *httptest.ResponseRecorder) (uuid.UUID, string) {
	e.t.Helper()
	var r struct {
		State    string `json:"state"`
		Token    string `json:"token"`
		ReturnTo string `json:"return_to"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.State != "done" || r.Token == "" {
		return uuid.Nil, ""
	}
	sub := tokenSubject(e.t, r.Token)
	var home uuid.UUID
	if err := dbAuth.QueryRow(e.t.Context(), "SELECT home_user_id FROM auth_aurora_account_homes WHERE user_id = $1 AND home_node_id = $2", sub, e.a.node).Scan(&home); err != nil {
		e.t.Fatalf("home of %s: %v", sub, err)
	}
	return home, r.ReturnTo
}

func newIDUser(t *testing.T, admin bool) uuid.UUID {
	t.Helper()
	id := newLocalUser(t, t.Context(), "ID の人")
	if admin {
		if _, err := dbAuth.Exec(t.Context(), "UPDATE users SET is_admin = TRUE WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestRedirectLoginFlow(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)

	br := &browser{}
	h := e.start(br, "/videos/abc?x=1")
	// 打ち込むコードの形ではない（ID 鯖の要求の鍵は飛んで戻る形のハッシュ）
	if !handleRe.MatchString(h) {
		t.Fatalf("handle: %q", h)
	}
	// 飛んで戻る形の要求は poll では終わらない（証明を受け取らない）
	if w := e.callB(br, pollHandler, nil); w.Code != http.StatusConflict {
		t.Fatalf("poll on a redirect request: %d %s", w.Code, w.Body)
	}
	r := e.ret(e.cont(taro, h))
	who, back := e.loggedInAs(e.finish(br, r))
	if who != taro || back != "/videos/abc?x=1" {
		t.Fatalf("finish: who=%s back=%q", who, back)
	}
	if br.cookie != "" {
		t.Fatal("the login cookie was not cleared")
	}
	// 行きの値・戻りの値は 1 回きり
	if w := e.cont(taro, h); w.Code != http.StatusNotFound {
		t.Fatalf("handle reused: %d %s", w.Code, w.Body)
	}
	if w := e.finish(br, r); w.Code != http.StatusGone {
		t.Fatalf("return value reused: %d %s", w.Code, w.Body)
	}
	// 許可は書かれ、一覧に出る（取り消しも今までどおり）
	if n := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND peer_node_id = $2 AND revoked_at IS NULL", taro, e.b.node); n != 1 {
		t.Fatalf("grants: %d", n)
	}
	// 2 回目（もう許可がある）も画面を挟まずに入れる。戻り先を書かなければトップ
	br2 := &browser{}
	h2 := e.start(br2, "")
	if who, back := e.loggedInAs(e.finish(br2, e.ret(e.cont(taro, h2)))); who != taro || back != "/" {
		t.Fatalf("second login: %s %q", who, back)
	}
}

// 攻撃者が始めたログインの URL を他人に踏ませても、攻撃者はその人として入れない。
func TestRedirectLoginVictimOpensAttackerLink(t *testing.T) {
	e := newRedirEnv(t)
	victim := newIDUser(t, false)
	attacker := &browser{}
	h := e.start(attacker, "/")
	// 他人が（ID 鯖にログインした状態で）攻撃者の URL を開くと、戻りの値は他人のブラウザーへ行く
	rv := e.ret(e.cont(victim, h))
	// 他人のブラウザーには攻撃者の Cookie が無い：入れない
	victimBrowser := &browser{}
	if who, _ := e.loggedInAs(e.finish(victimBrowser, rv)); who != uuid.Nil {
		t.Fatal("victim's browser logged in with the attacker's request")
	}
	// 攻撃者は Cookie を持つが戻りの値を知らない：でたらめな値・ほかの要求の値では入れない
	other := &browser{}
	h2 := e.start(other, "/")
	attackerSelf := newIDUser(t, false)
	ra := e.ret(e.cont(attackerSelf, h2))
	if who, _ := e.loggedInAs(e.finish(attacker, ra)); who != uuid.Nil {
		t.Fatal("attacker logged in with another request's return value")
	}
	// 1 回失敗した要求は終わる（攻撃者が後から本物の値を手に入れても使えない）
	if w := e.finish(attacker, rv); w.Code != http.StatusGone {
		t.Fatalf("after a wrong value: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_account_homes WHERE home_user_id = $1", victim); n != 0 {
		t.Fatalf("an account of the victim was created: %d", n)
	}
}

// 攻撃者が自分で許可した戻りの値を他人に踏ませても、他人を攻撃者のアカウントで入らせられない。
func TestRedirectLoginForcedLogin(t *testing.T) {
	e := newRedirEnv(t)
	mallory := newIDUser(t, false)
	attacker := &browser{}
	ra := e.ret(e.cont(mallory, e.start(attacker, "/")))
	// 他人のブラウザー：Cookie なし、または自分で始めた別の要求の Cookie
	if who, _ := e.loggedInAs(e.finish(&browser{}, ra)); who != uuid.Nil {
		t.Fatal("logged in without the cookie")
	}
	victim := &browser{}
	e.start(victim, "/")
	w := e.finish(victim, ra)
	if who, _ := e.loggedInAs(w); who != uuid.Nil {
		t.Fatalf("victim was logged in as the attacker: %s", w.Body)
	}
	// 攻撃者本人はまだ自分の値で入れる（他人の操作で消えていない）
	if who, _ := e.loggedInAs(e.finish(attacker, ra)); who != mallory {
		t.Fatal("attacker's own login failed")
	}
}

// 自動で許可しない場合：管理者・ログイン共有をやめた相手・コードの形の要求。古い ID 鯖ならコードの形に落とす。
func TestRedirectLoginRefusals(t *testing.T) {
	e := newRedirEnv(t)
	admin := newIDUser(t, true)
	taro := newIDUser(t, false)

	h := e.start(&browser{}, "/")
	if w := e.cont(admin, h); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"admin":true`) {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	// 管理者が断られても要求は残る（ふつうのアカウントで入り直せる）
	br := &browser{}
	h = e.start(br, "/")
	e.cont(admin, h)
	if who, _ := e.loggedInAs(e.finish(br, e.ret(e.cont(taro, h)))); who != taro {
		t.Fatal("login after an admin was refused")
	}

	// ID 鯖がログイン共有をやめた（edge が相手を出さない＝オフ・止めた・隔離中）：許可を書かない
	h = e.start(&browser{}, "/")
	e.core.mu.Lock()
	saved := e.core.sites[e.a.node].peers
	e.core.sites[e.a.node].peers = nil
	e.core.mu.Unlock()
	before := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants")
	if w := e.cont(taro, h); w.Code != http.StatusForbidden {
		t.Fatalf("not shared: %d %s", w.Code, w.Body)
	}
	if after := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants"); after != before {
		t.Fatal("a grant was written for a peer that is not shared")
	}
	e.core.mu.Lock()
	e.core.sites[e.a.node].peers = saved
	e.core.mu.Unlock()

	// でたらめな値・コードの形
	if w := e.cont(taro, strings.Repeat("A", 43)); w.Code != http.StatusNotFound {
		t.Fatalf("unknown handle: %d", w.Code)
	}
	if w := e.cont(taro, "KDPF-7QXM"); w.Code != http.StatusBadRequest {
		t.Fatalf("code as handle: %d", w.Code)
	}
	// コードの形の要求（飛んで戻る形を望まない）は、continue では引けない
	br = &browser{}
	w := e.callB(br, startHandler, map[string]any{"home": e.a.node})
	var cr struct {
		Mode, Code string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cr) != nil || cr.Mode != "code" || cr.Code == "" {
		t.Fatalf("code start: %d %s", w.Code, w.Body)
	}
	// ID 鯖が古い（login_redirect を名乗らない）：飛んで戻る形を望んでもコードの形に落とす
	e.core.mu.Lock()
	for i := range e.core.sites[e.b.node].peers {
		e.core.sites[e.b.node].peers[i].RemoteLoginRedirect = false
	}
	e.core.mu.Unlock()
	w = e.callB(&browser{}, startHandler, map[string]any{"home": e.a.node, "redirect": true})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"mode":"code"`) || strings.Contains(w.Body.String(), "/aurora/continue") {
		t.Fatalf("old id server: %d %s", w.Code, w.Body)
	}
}

// 戻り先は相手の login/key の web_origin だけ（ブラウザーからの値は使わない）。分からなければ戻さない。
func TestRedirectLoginReturnOrigin(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	h := e.start(&browser{}, "https://evil.example/")
	w := e.cont(taro, h)
	u, err := url.Parse(strings.Split(strings.Split(w.Body.String(), `"return_url":"`)[1], `"`)[0])
	if err != nil || u.Scheme+"://"+u.Host != e.bWeb || u.Path != "/aurora/login-return" || u.RawQuery != "" {
		t.Fatalf("return url: %s", w.Body)
	}
	e.core.mu.Lock()
	e.core.sites[e.b.node].web = ""
	e.core.mu.Unlock()
	siteURLCache.Lock()
	siteURLCache.m = nil
	siteURLCache.Unlock()
	if w := e.cont(taro, e.start(&browser{}, "/")); w.Code != http.StatusBadGateway {
		t.Fatalf("no web origin: %d %s", w.Code, w.Body)
	}
}

// 自動の許可は ID 鯖だけ：ID_SERVER の無いふつうの鯖では、相手が作った要求でも continue は断り、許可も証明も出さない。
func TestRedirectLoginOnlyIDServer(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	h := e.start(&browser{}, "/")
	t.Setenv("ID_SERVER", "")
	if w := e.cont(taro, h); w.Code != http.StatusForbidden {
		t.Fatalf("plain server: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1", taro); n != 0 {
		t.Fatalf("a grant was written on a plain server: %d", n)
	}
	// ID 鯖に戻せば同じ要求で入れる（断っても要求は消さない）
	t.Setenv("ID_SERVER", "true")
	if w := e.cont(taro, h); w.Code != 200 {
		t.Fatalf("id server: %d %s", w.Code, w.Body)
	}
}

// 作品鯖の URL を聞きそこねた（429・403・404）ときは覚えない：次の continue で聞き直して戻れる。
func TestRedirectLoginWebOriginNotCachedOnError(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	for _, st := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusNotFound} {
		siteURLCache.Lock()
		siteURLCache.m = nil
		siteURLCache.Unlock()
		e.core.mu.Lock()
		e.core.sites[e.b.node].keyFail = []int{st}
		e.core.mu.Unlock()
		if w := e.cont(taro, e.start(&browser{}, "/")); w.Code != http.StatusBadGateway {
			t.Fatalf("%d: first: %d %s", st, w.Code, w.Body)
		}
		br := &browser{}
		if who, _ := e.loggedInAs(e.finish(br, e.ret(e.cont(taro, e.start(br, "/"))))); who != taro {
			t.Fatalf("%d: the failed lookup was remembered", st)
		}
	}
}

// 仮パスワードのままの人には、サーバーでも許可を出さない（飛んで戻る形の continue と、コードの形の approve の両方）。
func TestRedirectLoginMustChangePassword(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	if _, err := dbAuth.Exec(t.Context(), `INSERT INTO auth_password_state (user_id, must_change, changed_at) VALUES ($1, TRUE, now())`, taro); err != nil {
		t.Fatal(err)
	}
	h := e.start(&browser{}, "/")
	if w := e.cont(taro, h); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"must_change_password":true`) {
		t.Fatalf("continue: %d %s", w.Code, w.Body)
	}
	w := e.callB(&browser{}, startHandler, map[string]any{"home": e.a.node})
	var cr struct{ Code string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cr) != nil || cr.Code == "" {
		t.Fatalf("code start: %d %s", w.Code, w.Body)
	}
	e.as(e.a)
	if w := callH(approveHandler, taro, map[string]string{"code": cr.Code, "decision": "allow"}); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), `"must_change_password":true`) {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1", taro); n != 0 {
		t.Fatalf("grants: %d", n)
	}
	// パスワードを変えたら、同じ要求で入れる
	if _, err := dbAuth.Exec(t.Context(), `UPDATE auth_password_state SET must_change = FALSE WHERE user_id = $1`, taro); err != nil {
		t.Fatal(err)
	}
	if w := e.cont(taro, h); w.Code != 200 {
		t.Fatalf("after change: %d %s", w.Code, w.Body)
	}
}

// 同じブラウザー（同じ Cookie）で始め直すと前の要求は消え、待ちの枠を使い続けない。
func TestRedirectLoginRestartDropsOld(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	aurora.pendingHome = 3
	br := &browser{}
	var first string
	for i := 0; i < 10; i++ {
		h := e.start(br, "/")
		if i == 0 {
			first = h
		}
	}
	if n, err := countPending(t.Context(), bPendingKey(e.a.node), time.Now()); err != nil || n != 1 {
		t.Fatalf("pending: %d %v", n, err)
	}
	// 前の要求は ID 鯖でも消えている
	if w := e.cont(taro, first); w.Code != http.StatusNotFound {
		t.Fatalf("old handle: %d %s", w.Code, w.Body)
	}
	// 別のブラウザーは、今までどおり枠の分だけ数える
	for i := 0; i < 2; i++ {
		e.start(&browser{}, "/")
	}
	if w := e.callB(&browser{}, startHandler, map[string]any{"home": e.a.node, "redirect": true}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("limit: %d %s", w.Code, w.Body)
	}
}

// finish で Redis に届かないときは 503（期限切れとは言わず、Cookie も消さない）。直れば続けられる。
func TestRedirectFinishRedisDown(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	br := &browser{}
	r := e.ret(e.cont(taro, e.start(br, "/")))
	saved := redisClient
	redisClient = redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	w := e.finish(br, r)
	redisClient.Close()
	redisClient = saved
	if w.Code != http.StatusServiceUnavailable || br.cookie == "" {
		t.Fatalf("redis down: %d %s cookie=%q", w.Code, w.Body, br.cookie)
	}
	if who, _ := e.loggedInAs(e.finish(br, r)); who != taro {
		t.Fatal("could not finish after redis came back")
	}
}

// check は許可を書かずに行きの値が生きているかだけを答える（画面がログアウトする前に確かめる。他人のでたらめなリンクでは 404）。
func TestRedirectLoginCheck(t *testing.T) {
	e := newRedirEnv(t)
	taro := newIDUser(t, false)
	h := e.start(&browser{}, "/")
	e.as(e.a)
	if w := callH(continueHandler, taro, map[string]any{"h": h, "check": true}); w.Code != 200 || !strings.Contains(w.Body.String(), `"live":true`) {
		t.Fatalf("live: %d %s", w.Code, w.Body)
	}
	if n := scalar[int](t, t.Context(), "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1", taro); n != 0 {
		t.Fatalf("check wrote a grant: %d", n)
	}
	if w := callH(continueHandler, taro, map[string]any{"h": strings.Repeat("B", 43), "check": true}); w.Code != http.StatusNotFound {
		t.Fatalf("junk: %d %s", w.Code, w.Body)
	}
	// 確かめたあとも、同じ値で入れる。使ったあとは 404
	e.ret(e.cont(taro, h))
	e.as(e.a)
	if w := callH(continueHandler, taro, map[string]any{"h": h, "check": true}); w.Code != http.StatusNotFound {
		t.Fatalf("used: %d %s", w.Code, w.Body)
	}
}

// tokenSubject はアクセストークン（JWT）の sub。
func tokenSubject(t *testing.T, tok string) uuid.UUID {
	t.Helper()
	parsed, _, err := new(jwt.Parser).ParseUnverified(tok, jwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	sub, _ := parsed.Claims.(jwt.MapClaims)["sub"].(string)
	id, err := uuid.Parse(sub)
	if err != nil {
		t.Fatalf("sub %q: %v", sub, err)
	}
	return id
}
