package main

// ホームを増やすの、取り消し・届かない・受け取られない・同時の操作の試験（Docs/AuroraLoginMultiHome.md 3.5・3.6・13 章「増やす予約」）。

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func (e *homeEnv) stateOf(user uuid.UUID) string {
	e.t.Helper()
	l := e.link(user)
	return l.State + "/" + l.CancelledBy
}

// 鯖C の本人が予約中に取り消す → 鯖A は聞いたときに peer で取り消す。24 時間の間隔は鯖C だけ。
func TestHomeLinkCancelByStarter(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.as(e.c)
	if w := e.call(homeLinkCancelHandler, e.xc, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if s := e.stateOf(e.xc); s != "cancelled/self" {
		t.Fatalf("C: %s", s)
	}
	// 鯖A は 1 時間ごとの問い合わせで知る（決まる前）
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET last_try_at = NULL WHERE user_id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	e.as(e.a)
	runHomeLinks(e.ctx)
	if s := e.stateOf(e.xa); s != "cancelled/peer" {
		t.Fatalf("A: %s", s)
	}
	if v := moveNotices(e.ctx, e.xa, "local"); v["adding_home"] != nil {
		t.Fatalf("notice after cancel: %v", v)
	}
	// 24 時間：取り消した鯖C は始められない。相手に取り消された鯖A は許可できる
	e.as(e.c)
	if w := e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "temp-password-1"}); w.Code != 403 || !strings.Contains(w.Body.String(), "24 時間") {
		t.Fatalf("start in cooldown: %d %s", w.Code, w.Body)
	}
	if msg, err := homeLinkProblem(e.ctx, dbAuth, e.xa, "approver", time.Now()); err != nil || msg != "" {
		t.Fatalf("A after a peer cancel: %q %v", msg, err)
	}
}

// 鯖A の本人が取り消す → 鯖C は決まる時刻に聞いて取り消す（署名しない）。管理者も取り消せる。
func TestHomeLinkCancelByApprover(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.as(e.a)
	if w := e.call(homeLinkCancelHandler, e.xa, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	e.due(time.Minute)
	if lc := e.step(e.c, e.xc); lc.State != "cancelled" || lc.CancelledBy != "peer" || lc.MyCert != "" {
		t.Fatalf("C: %+v", lc)
	}
	// 管理者の取り消し（もう 1 組）
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET cancelled_at = now() - interval '2 days' WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
		t.Fatal(err)
	}
	e.schedule()
	admin := newLocalUser(t, e.ctx, "管理者")
	if _, err := dbAuth.Exec(e.ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	id := e.link(e.xa).ID
	if w := callH(adminCancelHomeLinkHandler, e.xa, nil, ginParam("id", fmt.Sprint(id))); w.Code != 403 {
		t.Fatalf("non-admin: %d", w.Code)
	}
	if w := callH(adminCancelHomeLinkHandler, admin, nil, ginParam("id", fmt.Sprint(id))); w.Code != 204 {
		t.Fatalf("admin cancel: %d %s", w.Code, w.Body)
	}
	if s := e.stateOf(e.xa); s != "cancelled/admin" {
		t.Fatalf("A: %s", s)
	}
	w := callH(adminHomeLinksHandler, admin, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cancelled_by":"admin"`) {
		t.Fatalf("admin list: %d %s", w.Code, w.Body)
	}
}

// パスワードの変更（同じトランザクション）・2 段階認証・ほかの端末のログアウトで取り消す。確かめ直しのあとにパスワードが変わったら予約しない。
func TestHomeLinkCancelByPassword(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-2"), bcrypt.MinCost)
	if err := setPassword(e.ctx, e.xa, string(hash), false, ""); err != nil {
		t.Fatal(err)
	}
	if s := e.stateOf(e.xa); s != "cancelled/password" {
		t.Fatalf("A after the password change: %s", s)
	}
	e.due(time.Minute)
	if s := e.step(e.c, e.xc); s.State != "cancelled" {
		t.Fatalf("C: %+v", s)
	}
	// 2 段階認証を有効にした（鯖C）：requested の要求も取り消す
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET cancelled_at = now() - interval '2 days' WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
		t.Fatal(err)
	}
	e.start()
	revokeAuroraGrants(e.ctx, e.xc, "mfa enabled")
	if s := e.stateOf(e.xc); s != "cancelled/mfa" {
		t.Fatalf("C after mfa: %s", s)
	}
	// 確かめ直しのあとにパスワードが変わった：予約しない
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET cancelled_at = now() - interval '2 days' WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
		t.Fatal(err)
	}
	e.as(e.a)
	lp, _ := auroraLoginPeers(e.ctx)
	pc, _ := lp.find(e.c.node)
	req := putAddHomeRequest(t, e.ctx, e.c.node, e.xc.String())
	before := time.Now().Add(-time.Hour)
	if _, _, err := scheduleAddHome(e.ctx, e.xa, approveTarget{req: req, peer: pc, self: lp}, e.c.kid(), e.c.pub, nil, &before); err != errPasswordChanged {
		t.Fatalf("schedule after a password change: %v", err)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'waiting'", e.xa); n != 0 {
		t.Fatal("scheduled")
	}
}

// 鯖A が署名したあと、鯖C が署名する前に鯖C で取り消された → 鯖A も取り消して自分の証明を捨てる（2 回目 S-1）。
func TestHomeLinkCancelAfterApproverSigned(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.due(time.Minute)
	if la := e.step(e.a, e.xa); la.State != "done" || la.MyCert == "" {
		t.Fatalf("A: %+v", la)
	}
	e.as(e.c)
	if w := e.call(homeLinkCancelHandler, e.xc, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	la := e.step(e.a, e.xa)
	if la.State != "cancelled" || la.CancelledBy != "peer" || la.MyCert != "" {
		t.Fatalf("A after the peer cancelled: %+v", la)
	}
	if userHomeCerts(e.ctx, e.xa) != nil || userHomeCerts(e.ctx, e.xc) != nil {
		t.Fatal("certificates are still attached")
	}
	// 組ができたあとは、相手が取り消しと答えても（悪い相手）、自分の組は変えない
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET cancelled_at = now() - interval '2 days' WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
		t.Fatal(err)
	}
	e.pair()
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET state = 'cancelled' WHERE user_id = $1 AND state = 'done'", e.xc); err != nil {
		t.Fatal(err)
	}
	if la := e.step(e.a, e.xa); !la.paired() {
		t.Fatalf("A changed after the pair: %+v", la)
	}
}

// 鯖C が予約を受け取らないまま決まる時刻 → 鯖A は決めずに取り消す（system。24 時間の間隔に数えない）。
// あとで鯖C が予約を受け取っても、鯖A が取り消しと答えるので鯖C も取り消す。
func TestHomeLinkNeverAcked(t *testing.T) {
	e := newHomeEnv(t)
	code := e.start()
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	e.due(time.Minute)
	if la := e.step(e.a, e.xa); la.State != "cancelled" || la.CancelledBy != "system" || la.MyCert != "" {
		t.Fatalf("A: %+v", la)
	}
	if msg, _ := homeLinkProblem(e.ctx, dbAuth, e.xa, "approver", time.Now()); msg != "" {
		t.Fatalf("cooldown after a system cancel: %q", msg)
	}
	// 鯖C の遅い poll：予約を受け取り、すぐ鯖A に聞いて取り消しを知る
	if lc := e.step(e.c, e.xc); lc.State != "cancelled" || lc.CancelledBy != "peer" || lc.Hid == nil {
		t.Fatalf("C after the late poll: %+v", lc)
	}
}

// 相手に届かないと署名を 1 時間ずつ延ばし、30 日で failed。鯖C は鯖A の署名を待つ。
func TestHomeLinkUnreachable(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.due(time.Minute)
	// 鯖C が先に回っても、鯖A がまだ署名していなければ署名しない（1 分あと）
	lc := e.step(e.c, e.xc)
	if lc.State != "waiting" || lc.MyCert != "" || lc.SignAfter == nil || time.Until(*lc.SignAfter) > 2*time.Minute {
		t.Fatalf("C before A signed: %+v", lc)
	}
	e.setDown(e.c, true)
	la := e.step(e.a, e.xa)
	if la.State != "waiting" || la.MyCert != "" || la.SignAfter == nil || time.Until(*la.SignAfter) < 50*time.Minute {
		t.Fatalf("A with C unreachable: %+v", la)
	}
	// 延ばしているあいだの見回りは何もしない
	e.as(e.a)
	runHomeLinks(e.ctx)
	if la := e.link(e.xa); la.State != "waiting" {
		t.Fatalf("A in the loop: %+v", la)
	}
	e.due(31 * 24 * time.Hour)
	if la := e.step(e.a, e.xa); la.State != "failed" || la.MyCert != "" {
		t.Fatalf("A after 30 days: %+v", la)
	}
	e.setDown(e.c, false)
	e.setDown(e.a, true)
	if lc := e.step(e.c, e.xc); lc.State != "failed" {
		t.Fatalf("C after 30 days: %+v", lc)
	}
}

// 相手の証明が控えた鍵・この組・この人あてでなければ受け取らず、署名もしない。
func TestHomeLinkBadPeerCert(t *testing.T) {
	e := newHomeEnv(t)
	hid := e.schedule()
	e.due(time.Minute)
	la := e.step(e.a, e.xa)
	z := newTestServer(t, 'z')
	good, _, _, _ := parseHomeCert(la.MyCert)
	for name, cert := range map[string]homeCert{
		"other key": good,
		"other hid": func() homeCert { c := good; c.Hid = uuid.NewString(); return c }(),
		"other sub": func() homeCert { c := good; c.ToSub = uuid.NewString(); return c }(),
		"other to":  func() homeCert { c := good; c.To = z.node; return c }(),
		"other eff": func() homeCert { c := good; c.Eff++; return c }(),
		"leave":     {Act: "leave", Iss: e.a.node, Kid: e.a.kid(), Hid: hid.String(), Sub: e.xa.String(), Iat: 1, Eff: good.Eff},
	} {
		key := e.a.priv
		if name == "other key" {
			key = z.priv
		}
		tok, err := signHomeCert(key, cert)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET my_cert = $2 WHERE id = $1", la.ID, tok); err != nil {
			t.Fatal(err)
		}
		// 決まる時刻（effective_at）は動かさない（e.due で今から 1 分前に置き直すと、秒をまたいだときに C の eff が
		// good.Eff+1 になり、「other eff」の証明が合ってしまう。まれに落ちていた原因）
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET sign_after = NULL, last_try_at = NULL WHERE user_id IN ($1, $2) AND state = 'waiting'", e.xa, e.xc); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET sign_after = NULL WHERE user_id = $1", e.xc); err != nil {
			t.Fatal(err)
		}
		if lc := e.step(e.c, e.xc); lc.State != "waiting" || lc.MyCert != "" || lc.PeerCert != "" {
			t.Fatalf("%s: C accepted: %+v", name, lc)
		}
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_rejected' AND user_id = $1", e.xc); n < 5 {
		t.Fatalf("home_rejected audits: %d", n)
	}
}

// 要求の取り下げ・拒否・許可のあとの取り下げ。
func TestHomeLinkRequestStates(t *testing.T) {
	e := newHomeEnv(t)
	// 許可の前に取り下げる：鯖A の要求も消える
	code := e.start()
	e.as(e.c)
	if w := e.call(homeLinkCancelHandler, e.xc, nil); w.Code != 204 {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body)
	}
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 404 {
		t.Fatalf("approve after withdraw: %d %s", w.Code, w.Body)
	}
	// 拒否
	code = e.start()
	e.as(e.a)
	if w := e.call(approveHandler, e.xa, map[string]string{"code": code, "decision": "deny"}); w.Code != 200 {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	e.as(e.c)
	if w := e.call(homeLinkPollHandler, e.xc, nil); !strings.Contains(w.Body.String(), "denied") {
		t.Fatalf("poll after deny: %d %s", w.Code, w.Body)
	}
	// 許可されたあとに鯖C で「やめる」：予約として受け取ってから取り消す（鯖A に予約だけを残さない）
	code = e.start()
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	e.as(e.c)
	if w := e.call(homeLinkCancelHandler, e.xc, nil); w.Code != 204 {
		t.Fatalf("cancel after approve: %d %s", w.Code, w.Body)
	}
	lc := e.link(e.xc)
	if lc.State != "cancelled" || lc.Hid == nil {
		t.Fatalf("C: %+v", lc)
	}
	if la := e.link(e.xa); la.AckedAt == nil {
		t.Fatal("A never learned the hid")
	}
	e.due(time.Minute)
	if la := e.step(e.a, e.xa); la.State != "cancelled" || la.CancelledBy != "peer" {
		t.Fatalf("A: %+v", la)
	}
}

// 始められない・許可できないアカウント（管理者・ほかの鯖のアカウント・引っ越しを受けた・引っ越し中・閉じる予定）。
func TestHomeLinkEligibility(t *testing.T) {
	e := newHomeEnv(t)
	e.as(e.c)
	start := func(who uuid.UUID) *httptest.ResponseRecorder {
		return e.call(homeLinkStartHandler, who, map[string]string{"from": e.a.node, "password": "temp-password-1"})
	}
	admin := newLocalUser(t, e.ctx, "管理者")
	if _, err := dbAuth.Exec(e.ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	if w := start(admin); w.Code != 403 || !strings.Contains(w.Body.String(), "管理者") {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
	other := newLocalUser(t, e.ctx, "ほか")
	if _, err := dbAuth.Exec(e.ctx, "UPDATE users SET provider = 'aurora' WHERE id = $1", other); err != nil {
		t.Fatal(err)
	}
	if w := start(other); w.Code != 403 {
		t.Fatalf("aurora account: %d %s", w.Code, w.Body)
	}
	movedIn := newLocalUser(t, e.ctx, "引っ越してきた")
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_moves_in (user_id, from_node_id, state) VALUES ($1, $2, 'done')`, movedIn, e.a.node); err != nil {
		t.Fatal(err)
	}
	if w := start(movedIn); w.Code != 403 || !strings.Contains(w.Body.String(), "引っ越し") {
		t.Fatalf("moved-in account: %d %s", w.Code, w.Body)
	}
	// 鯖A：引っ越しを予約している人は許可できない。増やす予約がある人は引っ越しを予約できない（7.5）
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_moves (id, user_id, to_node_id, to_user_id, to_kid, to_pub, effective_at)
		VALUES ($1, $2, $3, $4, 'k', '\x00', now() + interval '1 day')`, uuid.New(), e.xa, e.b.node, uuid.New()); err != nil {
		t.Fatal(err)
	}
	code := e.start()
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 403 || !strings.Contains(w.Body.String(), "引っ越し") {
		t.Fatalf("approve while moving: %d %s", w.Code, w.Body)
	}
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_moves SET state = 'cancelled', cancelled_by = 'system' WHERE user_id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if st, _ := loadMoveOut(e.ctx, dbAuth, e.xa); moveOutProblem(st) != homeLinkMoveText {
		t.Fatal("move allowed while adding a home")
	}
	e.as(e.c)
	if w := e.call(moveStartHandler, e.xc, map[string]string{"from": e.a.node}); w.Code != 403 {
		t.Fatalf("move in while adding a home: %d %s", w.Code, w.Body)
	}
	// 決まる前に鯖A のアカウントが止まった：決めずに取り消す。鯖C には account revoked が伝わる
	e.as(e.c)
	e.call(homeLinkPollHandler, e.xc, nil)
	if _, err := dbAuth.Exec(e.ctx, "UPDATE users SET status = 'suspended' WHERE id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	e.due(time.Minute)
	if la := e.step(e.a, e.xa); la.State != "cancelled" || la.CancelledBy != "system" {
		t.Fatalf("A suspended: %+v", la)
	}
	if st, m := callPeer(peerHomeStatus, e.c.node, "hid", e.link(e.xa).Hid.String()); st != 200 || m["account"] != "revoked" || m["state"] != "cancelled" {
		t.Fatalf("homes after suspend: %d %v", st, m)
	}
	if _, err := dbAuth.Exec(e.ctx, "DELETE FROM users WHERE id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	if _, m := callPeer(peerHomeStatus, e.c.node, "hid", e.link(e.xa).Hid.String()); m["account"] != "gone" {
		t.Fatalf("homes after delete: %v", m)
	}
}

// 同時の操作：2 回の「始める」・別々のコードの 2 回の許可・増やすと引っ越しの予約・取り消しと署名。
func TestHomeLinkConcurrent(t *testing.T) {
	e := newHomeEnv(t)
	e.as(e.c)
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.call(homeLinkStartHandler, e.xc, map[string]string{"from": e.a.node, "password": "temp-password-1"}).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		}
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'requested'", e.xc); ok != 1 || n != 1 {
		t.Fatalf("concurrent starts: %v rows %d", codes, n)
	}

	// 鯖A：別々の鯖からの 2 つの増やす要求と、引っ越しの要求を同時に許可 → 1 つだけ
	e.as(e.a)
	lp, _ := auroraLoginPeers(e.ctx)
	pc, _ := lp.find(e.c.node)
	pb, _ := lp.find(e.b.node)
	var mu sync.Mutex
	results := []string{}
	for round := 0; round < 5; round++ {
		if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_links WHERE user_id = $1", e.xa); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_moves WHERE user_id = $1", e.xa); err != nil {
			t.Fatal(err)
		}
		reqs := []approveTarget{
			{req: aReq{Peer: e.c.node, RID: uuid.NewString(), State: "pending", Exp: time.Now().Add(5 * time.Minute).Unix(), Purpose: "add_home", ToSub: uuid.NewString()}, peer: pc, self: lp},
			{req: aReq{Peer: e.b.node, RID: uuid.NewString(), State: "pending", Exp: time.Now().Add(5 * time.Minute).Unix(), Purpose: "add_home", ToSub: uuid.NewString()}, peer: pb, self: lp},
			{req: aReq{Peer: e.b.node, RID: uuid.NewString(), State: "pending", Exp: time.Now().Add(5 * time.Minute).Unix(), Purpose: "move", ToSub: uuid.NewString()}, peer: pb, self: lp},
		}
		for _, r := range reqs {
			b, _ := json.Marshal(r.req)
			redisClient.Set(e.ctx, aReqKey(r.req.Peer, r.req.RID), b, time.Minute)
		}
		var wg sync.WaitGroup
		for i, r := range reqs {
			wg.Add(1)
			go func(i int, r approveTarget) {
				defer wg.Done()
				var err error
				if r.req.Purpose == "move" {
					_, _, err = scheduleMove(e.ctx, e.xa, r, e.b.kid(), e.b.pub, nil, nil)
				} else {
					_, _, err = scheduleAddHome(e.ctx, e.xa, r, e.c.kid(), e.c.pub, nil, nil)
				}
				mu.Lock()
				results = append(results, fmt.Sprint(i, err == nil))
				mu.Unlock()
			}(i, r)
		}
		wg.Wait()
		links := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_home_links WHERE user_id = $1 AND state = 'waiting'", e.xa)
		moves := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_moves WHERE user_id = $1 AND state = 'waiting'", e.xa)
		if links+moves != 1 {
			t.Fatalf("round %d: links %d moves %d (%v)", round, links, moves, results)
		}
	}

	// 取り消しと署名が同時：取り消したなら証明は残らない。署名したなら取り消されていない
	outcomes := map[string]int{}
	for round := 0; round < 8; round++ {
		if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_links WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_moves WHERE user_id = $1", e.xa); err != nil {
			t.Fatal(err)
		}
		e.schedule()
		e.due(time.Minute)
		e.as(e.a)
		l := e.link(e.xa)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); finalizeHomeLink(e.ctx, l, time.Now()) }()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(round) * 200 * time.Microsecond)
			cancelHomeLinks(e.ctx, "id = $1", "self", l.ID)
		}()
		wg.Wait()
		la := e.link(e.xa)
		if (la.State == "cancelled") == (la.MyCert != "") || (la.State != "cancelled" && la.State != "done") {
			t.Fatalf("round %d: %s cert=%v", round, la.State, la.MyCert != "")
		}
		outcomes[la.State]++
	}
	t.Logf("cancel vs sign: %v; schedules: %v", outcomes, results)
}

func ginParam(k, v string) gin.Param { return gin.Param{Key: k, Value: v} }
