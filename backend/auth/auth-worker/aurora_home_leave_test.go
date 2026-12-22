package main

// ホームを外す（Docs/AuroraLoginMultiHome.md 5.1・6.2。H5）の、鯖A・鯖C の側の試験。DB を使う。

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type leaveCheck struct {
	PeerReached bool     `json:"peer_reached"`
	PeerLeft    bool     `json:"peer_left"`
	AskServers  []string `json:"ask_servers"`
	NotEntered  []string `json:"not_entered"`
}

func (e *homeEnv) leaveCheck(s testServer, user uuid.UUID) leaveCheck {
	e.t.Helper()
	e.as(s)
	w := e.call(homeLeaveCheckHandler, user, nil)
	var r leaveCheck
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
		e.t.Fatalf("leave check: %d %s", w.Code, w.Body)
	}
	return r
}

func (e *homeEnv) leave(s testServer, user uuid.UUID, body map[string]any) (int, string) {
	e.as(s)
	b := map[string]any{"confirm": "外す", "password": "temp-password-1"}
	for k, v := range body {
		b[k] = v
	}
	w := e.call(homeLeaveHandler, user, b)
	return w.Code, w.Body.String()
}

// forget は相手に聞いた時刻を消す（10 秒に 1 回までを待たない）。
func (e *homeEnv) forget() {
	e.t.Helper()
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET last_try_at = NULL WHERE user_id IN ($1, $2)", e.xa, e.xc); err != nil {
		e.t.Fatal(err)
	}
}

// TestHomeLeave：鯖A で外す → 証明・許可の left・外した人の扱い（証明を添える・引っ越せない）・鯖C の peer_left。
func TestHomeLeave(t *testing.T) {
	e := newHomeEnv(t)
	hid := e.pair()
	e.forget()
	// 外す前の確かめ：相手に届く・まだ外していない・頼む鯖（鯖A で許可している鯖B）・鯖C からまだ入っていない鯖
	chk := e.leaveCheck(e.a, e.xa)
	if !chk.PeerReached || chk.PeerLeft || len(chk.AskServers) != 1 || chk.AskServers[0] != "鯖B" || len(chk.NotEntered) != 1 || chk.NotEntered[0] != "鯖B" {
		t.Fatalf("check: %+v", chk)
	}
	// 10 秒に 1 回まで：すぐの 2 回目は相手に聞かない
	key := "GET " + e.c.node + "/homes/" + hid.String()
	hits := func() int {
		e.core.mu.Lock()
		defer e.core.mu.Unlock()
		return e.core.hits[key]
	}
	before := hits()
	e.leaveCheck(e.a, e.xa)
	if hits() != before {
		t.Fatalf("asked the peer again within 10 seconds")
	}
	// 打ち込み・確かめ直しが無ければ外さない
	if st, body := e.leave(e.a, e.xa, map[string]any{"confirm": "はずす"}); st != 400 {
		t.Fatalf("wrong word: %d %s", st, body)
	}
	if st, body := e.leave(e.a, e.xa, map[string]any{"password": "wrong"}); st != 400 {
		t.Fatalf("wrong password: %d %s", st, body)
	}
	if st, body := e.leave(e.a, e.xa, nil); st != 204 {
		t.Fatalf("leave: %d %s", st, body)
	}
	la := e.link(e.xa)
	if la.State != "left" {
		t.Fatalf("A row: %s", la.State)
	}
	leftCert := scalar[string](t, e.ctx, "SELECT left_cert FROM auth_aurora_home_links WHERE id = $1", la.ID)
	hc, err := verifyHomeCert(leftCert, e.a.node, e.a.kid(), e.a.pub)
	if err != nil || hc.Act != "leave" || hc.Hid != hid.String() || hc.Sub != e.xa.String() {
		t.Fatalf("leave cert: %+v %v", hc, err)
	}
	// 許可は全部、理由 left で終わり、鯖B の確かめには left と hid
	if r := scalar[string](t, e.ctx, "SELECT COALESCE(revoked_reason, '') FROM auth_aurora_grants WHERE id = $1", e.grantB); r != "left" {
		t.Fatalf("grant reason %q", r)
	}
	if st, m := callPeer(peerGrantStatus, e.b.node, "gid", e.grantB.String()); st != 200 || m["active"] != false || m["reason"] != "left" || m["hid"] != hid.String() {
		t.Fatalf("grant status: %d %v", st, m)
	}
	// 外した人：外した組の証明と外す証明を必ず添える。引っ越しを予約できない
	certs := userHomeCerts(e.ctx, e.xa)
	if len(certs) != 3 || certs[2] != leftCert {
		t.Fatalf("certs: %d", len(certs))
	}
	if ok, err := isHomeLeaver(e.ctx, dbAuth, e.xa); err != nil || !ok {
		t.Fatalf("leaver: %v %v", ok, err)
	}
	out, err := loadMoveOut(e.ctx, dbAuth, e.xa)
	if err != nil || moveOutProblem(out) != homeLeftMoveText {
		t.Fatalf("move: %q %v", moveOutProblem(out), err)
	}
	// もう組は無い：2 回目は 409
	if st, _ := e.leave(e.a, e.xa, nil); st != 409 {
		t.Fatalf("second leave: %d", st)
	}
	// 鯖C：見回りで left と外す証明を受け取り、peer_left。前の組の証明（足す 2 つと外す 1 つ）を添え続ける
	e.forget()
	if lc := e.step(e.c, e.xc); lc.State != "peer_left" {
		t.Fatalf("C row: %s", lc.State)
	}
	cc := userHomeCerts(e.ctx, e.xc)
	if len(cc) != 3 || cc[2] != leftCert {
		t.Fatalf("C certs: %d", len(cc))
	}
	// 鯖C の画面：組は終わった。前の組のころ鯖A で許可していて、鯖C から入り直していない鯖（鯖B）を出す
	e.as(e.c)
	w := e.call(homeLinkStatusHandler, e.xc, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"peer_left"`) || !strings.Contains(w.Body.String(), `"reenter":["鯖B"]`) ||
		!strings.Contains(w.Body.String(), `"can_start":true`) {
		t.Fatalf("C status: %s", w.Body)
	}
	// 鯖A の画面：外した
	e.as(e.a)
	if w := e.call(homeLinkStatusHandler, e.xa, nil); !strings.Contains(w.Body.String(), `"state":"left"`) {
		t.Fatalf("A status: %s", w.Body)
	}
	// 要求を出しただけ・取り消した組では、外した人のまま（要求を放っておく・取り消すだけで引っ越せるようにしない）
	for _, st := range []string{"requested", "cancelled", "failed", "expired"} {
		if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_home_links (user_id, role, peer_node_id, state, requested_at, request_exp)
			VALUES ($1, 'starter', $2, $3, now(), now() - interval '1 hour')`, e.xa, e.old.node, st); err != nil {
			t.Fatal(err)
		}
		if ok, _ := isHomeLeaver(e.ctx, dbAuth, e.xa); !ok {
			t.Fatalf("%s: no longer a leaver", st)
		}
		if out, _ := loadMoveOut(e.ctx, dbAuth, e.xa); moveOutProblem(out) == "" {
			t.Fatalf("%s: can move", st)
		}
		if _, err := dbAuth.Exec(e.ctx, "DELETE FROM auth_aurora_home_links WHERE user_id = $1 AND state = $2", e.xa, st); err != nil {
			t.Fatal(err)
		}
	}
	// 組み直した（いちばん新しい組が left でない）なら、外した人ではない（4 回目 N4-S1）
	if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_home_links (hid, user_id, role, peer_node_id, state, effective_at)
		VALUES ($1, $2, 'approver', $3, 'waiting', now() + interval '3 days')`, uuid.New(), e.xa, e.old.node); err != nil {
		t.Fatal(err)
	}
	if ok, _ := isHomeLeaver(e.ctx, dbAuth, e.xa); ok {
		t.Fatal("re-paired account is still a leaver")
	}
	if c := userHomeCerts(e.ctx, e.xa); len(c) != 0 {
		t.Fatalf("re-paired certs: %d", len(c))
	}
}

// TestHomeLeaveLastOne：相手がもう外していれば外させない（最後の 1 つ）。相手に届かなければ、確かめてから。
func TestHomeLeaveLastOne(t *testing.T) {
	e := newHomeEnv(t)
	e.pair()
	if st, body := e.leave(e.a, e.xa, nil); st != 204 {
		t.Fatalf("A leave: %d %s", st, body)
	}
	// 鯖C はまだ知らない（done）。押すと相手に聞いて、外させない
	e.forget()
	if chk := e.leaveCheck(e.c, e.xc); !chk.PeerLeft {
		t.Fatalf("C check: %+v", chk)
	}
	e.forget()
	if st, body := e.leave(e.c, e.xc, nil); st != 409 {
		t.Fatalf("C leave: %d %s", st, body)
	}
	if l := e.link(e.xc); l.State != "peer_left" {
		t.Fatalf("C row: %s", l.State)
	}

	// 届かないとき：はじめは 409（peer_unreachable）。確かめの文を見たあと（accept_unreachable）は外せる
	e2 := newHomeEnv(t)
	e2.pair()
	e2.forget()
	e2.setDown(e2.a, true)
	if chk := e2.leaveCheck(e2.c, e2.xc); chk.PeerReached || chk.PeerLeft {
		t.Fatalf("unreachable check: %+v", chk)
	}
	e2.forget()
	st, body := e2.leave(e2.c, e2.xc, nil)
	if st != 409 || !strings.Contains(body, "peer_unreachable") {
		t.Fatalf("unreachable: %d %s", st, body)
	}
	e2.forget()
	if st, body := e2.leave(e2.c, e2.xc, map[string]any{"accept_unreachable": true}); st != 204 {
		t.Fatalf("unreachable accepted: %d %s", st, body)
	}
	// 両方ほぼ同時に外した（鯖A は鯖C が外したのを知らない）：鯖A も外せる（鯖B では入口が 0 になる。4.2）
	e2.setDown(e2.a, false)
	e2.setDown(e2.c, true)
	e2.forget()
	if st, body := e2.leave(e2.a, e2.xa, map[string]any{"accept_unreachable": true}); st != 204 {
		t.Fatalf("both left: %d %s", st, body)
	}
}

// TestHomeLeaveForgedCert：相手の外す証明は、控えた鍵・この組・相手のこの人のものだけ受ける。
func TestHomeLeaveForgedCert(t *testing.T) {
	e := newHomeEnv(t)
	hid := e.pair()
	e.as(e.c)
	l := e.link(e.xc)
	sign := func(by testServer, hidS, sub string) string {
		tok, err := signHomeCert(by.priv, homeCert{Act: "leave", Iss: e.a.node, Kid: by.kid(), Hid: hidS, Sub: sub, Iat: time.Now().Unix(), Eff: time.Now().Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	for name, cert := range map[string]string{
		"other key":     sign(e.b, hid.String(), e.xa.String()),
		"other pair":    sign(e.a, uuid.NewString(), e.xa.String()),
		"other account": sign(e.a, hid.String(), uuid.NewString()),
		"add cert":      l.PeerCert,
	} {
		receivePeerLeave(e.ctx, l, peerHomeAnswer{reached: true, State: "left", LeftCert: cert})
		if cur := e.link(e.xc); cur.State != "done" {
			t.Fatalf("%s: accepted (%s)", name, cur.State)
		}
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_rejected' AND user_id = $1", e.xc); n != 4 {
		t.Fatalf("rejected records: %d", n)
	}
	receivePeerLeave(e.ctx, l, peerHomeAnswer{reached: true, State: "left", LeftCert: sign(e.a, hid.String(), e.xa.String())})
	if cur := e.link(e.xc); cur.State != "peer_left" {
		t.Fatalf("good cert: %s", cur.State)
	}
}

// TestHomeEnd：相手に 30 日届かないときだけ、組を終えられる（6.2）。相手が戻って聞いてきたら、相手も ended。
func TestHomeEnd(t *testing.T) {
	e := newHomeEnv(t)
	e.pair()
	e.setDown(e.a, true)
	end := func(body map[string]any) (int, string) {
		e.as(e.c)
		b := map[string]any{"confirm": "終える", "password": "temp-password-1"}
		for k, v := range body {
			b[k] = v
		}
		w := e.call(homeEndHandler, e.xc, b)
		return w.Code, w.Body.String()
	}
	if st, body := end(nil); st != 409 {
		t.Fatalf("too early: %d %s", st, body)
	}
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET last_ok_at = now() - interval '31 days', paired_at = now() - interval '40 days' WHERE user_id = $1", e.xc); err != nil {
		t.Fatal(err)
	}
	e.as(e.c)
	if w := e.call(homeLinkStatusHandler, e.xc, nil); !strings.Contains(w.Body.String(), `"can_end":true`) {
		t.Fatalf("status: %s", w.Body)
	}
	if st, _ := end(map[string]any{"confirm": "外す"}); st != 400 {
		t.Fatalf("wrong word: %d", st)
	}
	if st, body := end(nil); st != 204 {
		t.Fatalf("end: %d %s", st, body)
	}
	if l := e.link(e.xc); l.State != "ended" {
		t.Fatalf("C row: %s", l.State)
	}
	// 終えた組の証明（足す 2 つ）は添え続ける（見直し L-4）
	if c := userHomeCerts(e.ctx, e.xc); len(c) != 2 {
		t.Fatalf("C certs: %d", len(c))
	}
	// 鯖A が戻った：鯖C は ended と答えるので、鯖A も ended（外す証明は無い）
	e.setDown(e.a, false)
	e.forget()
	if l := e.step(e.a, e.xa); l.State != "ended" || l.CancelledBy != "peer" {
		t.Fatalf("A row: %s %s", l.State, l.CancelledBy)
	}
	// 画面：だれが終えたか（PR #48 見直し L-2）
	for _, c := range []struct {
		s    testServer
		user uuid.UUID
		by   string
	}{{e.a, e.xa, `"ended_by":"peer"`}, {e.c, e.xc, `"ended_by":"self"`}} {
		e.as(c.s)
		if w := e.call(homeLinkStatusHandler, c.user, nil); !strings.Contains(w.Body.String(), c.by) {
			t.Fatalf("status: %s", w.Body)
		}
	}
}

// TestHomeLeaveConcurrent：同じ人が 2 回同時に外す → 1 回だけ。
func TestHomeLeaveConcurrent(t *testing.T) {
	e := newHomeEnv(t)
	e.pair()
	e.forget()
	e.as(e.a)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := callH(homeLeaveHandler, e.xa, map[string]any{"confirm": "外す", "password": "temp-password-1", "accept_unreachable": true})
			codes[i] = w.Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusNoContent {
			ok++
		} else if c != http.StatusConflict {
			t.Fatalf("codes %v", codes)
		}
	}
	if ok != 1 {
		t.Fatalf("codes %v", codes)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_left' AND user_id = $1", e.xa); n != 1 {
		t.Fatalf("home_left records: %d", n)
	}
}
