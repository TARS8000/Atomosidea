package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 見直し #46 の M-1：鯖A の決まる時刻が「始めた時刻＋鯖C の待ち時間」より早ければ、鯖C は受け取らず、署名もしない。
func TestHomeLinkEarlyAt(t *testing.T) {
	e := newHomeEnv(t)
	code := e.start()
	saved := moveDelay
	t.Cleanup(func() { moveDelay = saved })
	moveDelay = time.Hour // 鯖A だけ待ち時間が短い（または悪い鯖A）
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	moveDelay = saved
	e.as(e.c)
	if w := e.call(homeLinkPollHandler, e.xc, nil); strings.Contains(w.Body.String(), "waiting") {
		t.Fatalf("poll accepted an early time: %d %s", w.Code, w.Body)
	}
	lc := e.link(e.xc)
	if lc.State != "cancelled" || lc.CancelledBy != "system" || lc.MyCert != "" || lc.EffectiveAt != nil {
		t.Fatalf("C: %+v", lc)
	}
	if n := scalar[int](t, e.ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'home_rejected' AND user_id = $1", e.xc); n != 1 {
		t.Fatalf("home_rejected: %d", n)
	}
	// 鯖A の予約は受け取られないので、決まる時刻に取り消される
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET effective_at = now() - interval '1 minute' WHERE user_id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	if la := e.step(e.a, e.xa); la.State != "cancelled" || la.MyCert != "" {
		t.Fatalf("A: %+v", la)
	}
	// 数分のずれまでは受け取る
	code = e.start()
	moveDelay = saved - 2*time.Minute
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve 2: %d %s", w.Code, w.Body)
	}
	moveDelay = saved
	e.as(e.c)
	if w := e.call(homeLinkPollHandler, e.xc, nil); !strings.Contains(w.Body.String(), "waiting") {
		t.Fatalf("poll with a small skew: %d %s", w.Code, w.Body)
	}
}

// 見直し #46 の M-2：期限の切れた要求は link でなく last で返す（画面に「決まりました」と出さない）。
func TestHomeLinkExpiredRequestView(t *testing.T) {
	e := newHomeEnv(t)
	e.start()
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET request_exp = now() - interval '2 minutes' WHERE user_id = $1", e.xc); err != nil {
		t.Fatal(err)
	}
	e.as(e.c)
	e.setDown(e.a, true) // 見回りがまだ expired にしていない
	w := e.call(homeLinkStatusHandler, e.xc, nil)
	var r struct {
		Link map[string]any `json:"link"`
		Last map[string]any `json:"last"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	if r.Link != nil || r.Last == nil || r.Last["state"] != "expired" {
		t.Fatalf("status: %s", w.Body)
	}
	if e.link(e.xc).State != "requested" {
		t.Fatal("the row changed")
	}
}

// 見直し #46 の L-1：鯖A が証明を鯖C に渡したあとは、鯖C に届かなくても failed にしない（鯖C は組になっている）。
// 渡していなければ、30 日で failed にする。
func TestHomeLinkOneWayFailure(t *testing.T) {
	e := newHomeEnv(t)
	e.schedule()
	e.due(time.Minute)
	if la := e.step(e.a, e.xa); la.State != "done" || la.MyCert == "" {
		t.Fatalf("A signed: %+v", la)
	}
	if lc := e.step(e.c, e.xc); !lc.paired() { // 鯖C は鯖A の証明を受け取って組になる
		t.Fatalf("C: %+v", lc)
	}
	e.setDown(e.c, true) // 鯖A から鯖C へは届かない
	eff := *e.link(e.xa).EffectiveAt
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET effective_at = now() - interval '31 days', last_try_at = NULL WHERE user_id = $1", e.xa); err != nil {
		t.Fatal(err)
	}
	if la := e.step(e.a, e.xa); la.State != "done" || la.MyCert == "" {
		t.Fatalf("A gave up after giving its certificate: %+v", la)
	}
	e.setDown(e.c, false)
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET effective_at = $2, last_try_at = NULL WHERE user_id = $1", e.xa, eff); err != nil {
		t.Fatal(err)
	}
	if la := e.step(e.a, e.xa); !la.paired() {
		t.Fatalf("A after C came back: %+v", la)
	}

	// 渡していない：30 日で failed、鯖C はそれを聞いて取り消す
	f := newHomeEnv(t)
	f.schedule()
	f.due(time.Minute)
	f.setDown(f.c, true)
	if la := f.step(f.a, f.xa); la.State != "waiting" { // 届かないので署名を延ばす
		t.Fatalf("A: %+v", la)
	}
	f.setDown(f.c, false)
	f.due(time.Minute)
	if _, err := dbAuth.Exec(f.ctx, "UPDATE auth_aurora_home_links SET sign_after = NULL WHERE user_id = $1", f.xa); err != nil {
		t.Fatal(err)
	}
	if la := f.step(f.a, f.xa); la.State != "done" {
		t.Fatalf("A signed: %+v", la)
	}
	f.setDown(f.c, true)
	if _, err := dbAuth.Exec(f.ctx, "UPDATE auth_aurora_home_links SET effective_at = now() - interval '31 days' WHERE user_id = $1", f.xa); err != nil {
		t.Fatal(err)
	}
	if la := f.step(f.a, f.xa); la.State != "failed" || la.MyCert != "" {
		t.Fatalf("A without giving: %+v", la)
	}
	f.setDown(f.c, false)
	if lc := f.step(f.c, f.xc); lc.State != "cancelled" && lc.State != "failed" {
		t.Fatalf("C after A failed: %+v", lc)
	}
}

// 見直し #46 の L-3：取り消した組の相手には、許可している鯖を返さない。
func TestHomeLinkPeersOnlyWhileLinked(t *testing.T) {
	e := newHomeEnv(t)
	hid := e.schedule()
	ask := func() map[string]any {
		t.Helper()
		e.as(e.a)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("hid", hid.String())
		w := httptest.NewRecorder()
		peerHomeStatus(w, req, e.c.node)
		var r map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil {
			t.Fatalf("homes: %d %s", w.Code, w.Body)
		}
		return r
	}
	if r := ask(); r["peers"] == nil {
		t.Fatalf("waiting without peers: %v", r)
	}
	e.as(e.a)
	if w := e.call(homeLinkCancelHandler, e.xa, nil); w.Code != 204 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if r := ask(); r["state"] != "cancelled" || r["peers"] != nil {
		t.Fatalf("cancelled: %v", r)
	}
}

// 再見直し #46 の N-1：期限＋1 分を過ぎて鯖A が pending と答えたら expired。期限＋1 時間を過ぎたら聞かずに expired
// （悪い鯖A が pending と答え続け、3 日後に scheduled を返しても受け取らない）。
func TestHomeLinkPendingAfterExpiry(t *testing.T) {
	e := newHomeEnv(t)
	e.start() // 鯖A の要求（Redis）はまだ生きているので、鯖A は pending と答える
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET request_exp = now() - interval '2 minutes' WHERE user_id = $1", e.xc); err != nil {
		t.Fatal(err)
	}
	if lc := e.step(e.c, e.xc); lc.State != "expired" {
		t.Fatalf("pending after the expiry: %s", lc.State)
	}
	// 期限＋1 時間を過ぎた要求は、鯖A に聞かない（あとで許可されても受け取らない）
	code := e.start()
	if w := e.approve(code, map[string]string{"confirm": "増やす", "password": "temp-password-1"}); w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if _, err := dbAuth.Exec(e.ctx, "UPDATE auth_aurora_home_links SET request_exp = now() - interval '61 minutes' WHERE user_id = $1 AND state = 'requested'", e.xc); err != nil {
		t.Fatal(err)
	}
	if lc := e.step(e.c, e.xc); lc.State != "expired" || lc.Hid != nil {
		t.Fatalf("scheduled after an hour: %+v", lc)
	}
	// まだ期限内なら pending のまま
	e.as(e.a)
	e.start()
	if lc := e.step(e.c, e.xc); lc.State != "requested" {
		t.Fatalf("within the expiry: %s", lc.State)
	}
}
