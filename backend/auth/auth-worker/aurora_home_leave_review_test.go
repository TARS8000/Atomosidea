package main

// PR #48 見直しの直しの試験（H5）。DB を使う。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// M-1：鯖A が署名して鯖C がまだ署名していない（paired でない done）あいだは外せない。
func TestHomeLeaveNotPaired(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.due(time.Minute)
	la := e.step(e.a, e.xa)
	if la.State != "done" || la.paired() {
		t.Fatalf("A: %+v", la)
	}
	e.as(e.a)
	if w := e.call(homeLeaveCheckHandler, e.xa, nil); w.Code != 409 || !strings.Contains(w.Body.String(), "証明を受け取るまで") {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	if st, body := e.leave(e.a, e.xa, map[string]any{"accept_unreachable": true}); st != 409 {
		t.Fatalf("leave: %d %s", st, body)
	}
	if la := e.link(e.xa); la.State != "done" || la.MyCert == "" {
		t.Fatalf("A changed: %+v", la)
	}
	// そろえば外せる
	e.step(e.c, e.xc)
	if la := e.step(e.a, e.xa); !la.paired() {
		t.Fatalf("A not paired: %+v", la)
	}
	e.forget()
	if st, body := e.leave(e.a, e.xa, nil); st != 204 {
		t.Fatalf("leave after the pair: %d %s", st, body)
	}
}

// L-1（再見直し N-1・N-2）：外したあとの鯖A をバックアップから戻した（鯖A は done、鯖C は peer_left）。
// 鯖C は ended に鯖A の外す証明を添えて答え、鯖A は自分の鍵で確かめられたときだけ、本人の手を借りずに left に戻す。
func TestHomeLeaveRestoredFromPeer(t *testing.T) {
	e := newHomeEnv(t)
	hid := e.pair()
	e.forget()
	if st, body := e.leave(e.a, e.xa, nil); st != 204 {
		t.Fatalf("leave: %d %s", st, body)
	}
	e.forget()
	if lc := e.step(e.c, e.xc); lc.State != "peer_left" {
		t.Fatalf("C: %s", lc.State)
	}
	var goodLeft string
	if err := dbAuth.QueryRow(e.ctx, "SELECT left_cert FROM auth_aurora_home_links WHERE user_id = $1", e.xa).Scan(&goodLeft); err != nil || goodLeft == "" {
		t.Fatal("no leave cert")
	}
	restore := func() {
		t.Helper()
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET state = 'done', left_cert = '', left_at = NULL, last_try_at = NULL WHERE user_id = $1", e.xa); err != nil {
			t.Fatal(err)
		}
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_grants SET revoked_at = NULL, revoked_reason = NULL WHERE user_id = $1", e.xa); err != nil {
			t.Fatal(err)
		}
	}
	setCLeft := func(cert string) {
		t.Helper()
		if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET left_cert = $2 WHERE user_id = $1", e.xc, cert); err != nil {
			t.Fatal(err)
		}
	}
	// 確かめられない外す証明（悪い鯖C）：何もしない（終えもしない）。記録 home_rejected
	restore()
	now := time.Now().Unix()
	for name, c := range map[string]struct {
		key  testServer
		cert homeCert
	}{
		"peer key":  {e.c, homeCert{Act: "leave", Iss: e.a.node, Kid: e.a.kid(), Hid: hid.String(), Sub: e.xa.String(), Iat: now, Eff: now}},
		"other sub": {e.a, homeCert{Act: "leave", Iss: e.a.node, Kid: e.a.kid(), Hid: hid.String(), Sub: uuid.NewString(), Iat: now, Eff: now}},
		"other hid": {e.a, homeCert{Act: "leave", Iss: e.a.node, Kid: e.a.kid(), Hid: uuid.NewString(), Sub: e.xa.String(), Iat: now, Eff: now}},
		"add":       {e.a, homeCert{Act: "add", Iss: e.a.node, Kid: e.a.kid(), Hid: hid.String(), Sub: e.xa.String(), To: e.c.node, ToKid: e.c.kid(), ToPub: e.c.b64(), ToSub: e.xc.String(), Iat: now, Eff: now}},
	} {
		tok, err := signHomeCert(c.key.priv, c.cert)
		if err != nil {
			t.Fatal(err)
		}
		setCLeft(tok)
		e.forget()
		if la := e.step(e.a, e.xa); la.State != "done" {
			t.Fatalf("%s: A became %s", name, la.State)
		}
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_rejected' AND user_id = $1", e.xa); n < 4 {
		t.Fatalf("home_rejected: %d", n)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND revoked_at IS NULL", e.xa); n == 0 {
		t.Fatal("grants revoked by a forged certificate")
	}
	// 本物の外す証明：left に戻し、許可を理由 left で終える
	setCLeft(goodLeft)
	e.forget()
	la := e.step(e.a, e.xa)
	if la.State != "left" {
		t.Fatalf("A after the real certificate: %s", la.State)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_grants WHERE user_id = $1 AND (revoked_at IS NULL OR revoked_reason <> 'left')", e.xa); n != 0 {
		t.Fatalf("grants not ended: %d", n)
	}
	if c := userHomeCerts(e.ctx, e.xa); len(c) != 3 {
		t.Fatalf("leaver certs: %d", len(c))
	}
}

// L-3：見回りは同じ相手に 1 回 homePerPeerRun 件まで。429 は届かないと扱わず、次の分に回す。外す確かめは「混み合っています」。
func TestHomeLinksPeerRate(t *testing.T) {
	e := newHomeEnv(t)
	e.as(e.a)
	for i := 0; i < homePerPeerRun+4; i++ {
		u := newLocalUser(t, e.ctx, fmt.Sprintf("rate%d@A", i))
		if _, err := dbAuth.Exec(e.ctx, `INSERT INTO auth_aurora_home_links (hid, user_id, role, peer_node_id, state, my_cert, peer_cert, effective_at, paired_at)
			VALUES ($1, $2, 'approver', $3, 'done', 'x', 'y', now() - interval '10 days', now() - interval '10 days')`, uuid.New(), u, e.c.node); err != nil {
			t.Fatal(err)
		}
	}
	hits := func() int {
		e.core.mu.Lock()
		defer e.core.mu.Unlock()
		n := 0
		for k, v := range e.core.hits {
			if strings.HasPrefix(k, "GET "+e.c.node+"/homes/") {
				n += v
			}
		}
		return n
	}
	runHomeLinks(e.ctx)
	if n := hits(); n != homePerPeerRun {
		t.Fatalf("first run asked %d", n)
	}
	runHomeLinks(e.ctx)
	if n := hits(); n != homePerPeerRun+4 {
		t.Fatalf("second run: %d", n)
	}

	// 429
	f := newHomeEnv(t)
	f.pair()
	f.forget()
	f.core.mu.Lock()
	f.core.busy[f.c.node] = true
	f.core.mu.Unlock()
	f.as(f.a)
	if w := f.call(homeLeaveCheckHandler, f.xa, nil); w.Code != 503 || !strings.Contains(w.Body.String(), "混み合っています") {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	la := f.link(f.xa)
	if la.State != "done" || la.LastTryAt == nil || time.Since(*la.LastTryAt) < homeCheckEvery-2*time.Minute {
		t.Fatalf("A after 429: %+v", la)
	}
	f.forget()
	if st, body := f.leave(f.a, f.xa, map[string]any{"accept_unreachable": true}); st != 503 {
		t.Fatalf("leave while busy: %d %s", st, body)
	}
	if la := f.link(f.xa); la.State != "done" {
		t.Fatalf("A left while busy: %s", la.State)
	}
}
