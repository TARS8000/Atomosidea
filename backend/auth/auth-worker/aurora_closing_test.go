package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// TestClosingLastOK：閉じる日を過ぎ、閉じる日のあと一度も届いていなければ、閉じる日から救済できる（8 章の 11）。
// 閉じる日のあとも届いていれば（鯖A がまだ動いている）、いつもの「最後に届いた時刻から 7 日」。
func TestClosingLastOK(t *testing.T) {
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	day := 24 * time.Hour
	closing := time.Date(2027, 2, 1, 0, 0, 0, 0, jst)
	at := func(d time.Duration) *time.Time { v := closing.Add(d); return &v }
	for _, c := range []struct {
		name    string
		lastOK  *time.Time
		closing *time.Time
		seen    *time.Time // その日を初めて受け取った
		confirm *time.Time // その日を最後に受け取った
		want    *time.Time
	}{
		{"予告なし", at(-2 * day), nil, nil, nil, at(-2 * day)},
		{"届いた記録なし", nil, &closing, at(-30 * day), at(-day), nil},
		{"閉じる 2 日前まで届いた → 閉じる日から", at(-2 * day), &closing, at(-30 * day), at(-3 * day), at(-7 * day)},
		{"閉じる日ちょうどまで届いた", at(0), &closing, at(-30 * day), at(0), at(-7 * day)},
		{"閉じる 10 日前から届いていない → いつもどおり（早いほう）", at(-10 * day), &closing, at(-30 * day), at(-10 * day), at(-10 * day)},
		{"閉じる日のあとも届いた → いつもどおり", at(time.Hour), &closing, at(-30 * day), at(-day), at(time.Hour)},
		// 最後の 7 日に初めて知った日では早めない（見直し M-1。帯には出す）
		{"最後の 7 日に初めて知った → いつもどおり", at(-2 * day), &closing, at(-3 * day), at(-2 * day), at(-2 * day)},
		{"知った時刻が無い → いつもどおり", at(-2 * day), &closing, nil, at(-2 * day), at(-2 * day)},
		// 最後の 7 日に同じ日を受け取り直していない（取り下げ・延期を知らないかもしれない）→ 早めない（見直し S-1）
		{"最後の 7 日に受け取り直していない → いつもどおり", at(-2 * day), &closing, at(-30 * day), at(-8 * day), at(-2 * day)},
	} {
		h := homeWatch{LastOK: c.lastOK, Closing: c.closing, ClosingSeen: c.seen, ClosingConfirm: c.confirm}
		got := h.closingLastOK()
		if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestClosingDate：7 日より近い日は入れられない。閉じる日は JST の 0 時。予約は、決まる前に閉じるなら受けない。
func TestClosingDate(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, jst)
	if d := closingMinDate(now); d.Format("2006-01-02") != "2027-01-09" {
		t.Fatalf("min date: %v", d)
	}
	for s, ok := range map[string]bool{
		"2027-01-08": false, // 0 時が 7 日より近い
		"2027-01-09": true,
		"2027-02-01": true,
		"2027/02/01": false,
		"":           false,
		"2040-01-01": false, // 先すぎる
	} {
		d, msg := parseClosingDate(s, now)
		if (msg == "") != ok {
			t.Errorf("%q: %q", s, msg)
		}
		if ok && (d.Hour() != 0 || d.Location() != jst) {
			t.Errorf("%q: %v", s, d)
		}
	}
	moveDelay = 72 * time.Hour
	if moveClosingProblem(nil, now) != "" {
		t.Error("no closing")
	}
	if moveClosingProblem(&siteClosing{At: now.Add(73 * time.Hour)}, now) != "" {
		t.Error("closing after the move is decided")
	}
	if p := moveClosingProblem(&siteClosing{At: now.Add(71 * time.Hour)}, now); !strings.Contains(p, "予約は受けていません") {
		t.Errorf("closing before the move is decided: %q", p)
	}
	// 待ち時間が 7 日より長ければ、いちばん近い日は待ち時間で決まる（見直し L-1）
	moveDelay = 10 * 24 * time.Hour
	if d := closingMinDate(now); d.Format("2006-01-02") != "2027-01-12" {
		t.Errorf("min date with a 10-day move delay: %v", d)
	}
	if _, msg := parseClosingDate("2027-01-10", now); !strings.Contains(msg, "待ち時間") {
		t.Errorf("a date before the move delay: %q", msg)
	}
	moveDelay = 72 * time.Hour
	if closingDateText(time.Date(2027, 2, 1, 0, 0, 0, 0, jst)) != "2027/2/1" {
		t.Error("date text")
	}
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
	return m
}

// TestSiteClosingA：鯖A の管理者が閉じる予定を入れる・取り下げる。だれにでも帯（site-notice）、許可の確かめに closing_at、
// 閉じる日の待ち時間前からは新しい引っ越しの予約を受けない。管理画面の数。入れなくなったときの連絡先。
func TestSiteClosingA(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	a, c, b := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'b')
	a.node, c.node, b.node = randomNodeID(t), randomNodeID(t), randomNodeID(t)
	core := newFakeCore(a.node,
		loginPeer{NodeID: c.node, NodeIDDisplay: formatNodeID(c.node), Name: "鯖C", Online: true, RemoteLogin: true, RemoteLoginMove: true})
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, signKey: a.priv,
		codeTTL: 10 * time.Minute, asrtTTL: 2 * time.Minute, reauth: 10 * time.Minute, codeFailUser: 5, codeFailSite: 50}
	moveDelay = 72 * time.Hour
	resetPeersCache()
	// 同じ DB で前の試験が残した予告・設定を消す
	if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_site_closing; DELETE FROM auth_site_settings"); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO site_backups (kind, node_id, login_kid) VALUES ('backup', $1, $2)`, a.node, a.kid()); err != nil {
		t.Fatal(err)
	}
	x := newLocalUser(t, ctx, "たろう")
	admin := newLocalUser(t, ctx, "管理者")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	gid := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)`, gid, x, b.node); err != nil {
		t.Fatal(err)
	}
	notice := func() map[string]any {
		t.Helper()
		return decodeBody(t, callH(siteNoticeHandler, uuid.Nil, nil))
	}
	if n := notice(); n["closing"] != nil || n["contact"] != "" {
		t.Fatalf("notice before: %v", n)
	}

	// 管理者でなければ入れられない。打ち込みの確かめ・7 日より近い日は断る
	date := time.Now().In(jst).AddDate(0, 0, 40).Format("2006-01-02")
	if w := callH(adminClosingSetHandler, x, map[string]string{"date": date, "confirm": "閉じる"}); w.Code != 403 {
		t.Fatalf("non-admin: %d", w.Code)
	}
	if w := callH(adminClosingSetHandler, admin, map[string]string{"date": date}); w.Code != 400 {
		t.Fatalf("no confirm: %d %s", w.Code, w.Body)
	}
	near := time.Now().In(jst).AddDate(0, 0, 6).Format("2006-01-02")
	if w := callH(adminClosingSetHandler, admin, map[string]string{"date": near, "confirm": "閉じる"}); w.Code != 400 {
		t.Fatalf("too near: %d %s", w.Code, w.Body)
	}
	if w := callH(adminClosingSetHandler, admin, map[string]string{"date": date, "confirm": "閉じる", "message": strings.Repeat("あ", 201)}); w.Code != 400 {
		t.Fatalf("long message: %d %s", w.Code, w.Body)
	}
	w := callH(adminClosingSetHandler, admin, map[string]string{"date": date, "confirm": "閉じる", "message": "ありがとうございました"})
	m := decodeBody(t, w)
	if w.Code != 200 || m["closing"] == nil || m["moves_closed"] != false {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	want := scalar[time.Time](t, ctx, "SELECT closing_at FROM auth_site_closing")
	if want.In(jst).Format("2006-01-02 15:04") != date+" 00:00" {
		t.Fatalf("closing_at %v", want)
	}
	if n := notice(); n["closing"] == nil || n["closing"].(map[string]any)["message"] != "ありがとうございました" {
		t.Fatalf("notice: %v", n)
	}
	// 許可の確かめに closing_at（edge が login_close を名乗らない相手には落とす）
	if st, m := callPeer(peerGrantStatus, b.node, "gid", gid.String()); st != 200 || m["active"] != true || int64(m["closing_at"].(float64)) != want.Unix() {
		t.Fatalf("grant: %d %v", st, m)
	}
	// 閉じる予定を読めないときは、許可の確かめごと 503（closing_at を落として「取り下げ」と読ませない。見直し M-1）
	if _, err := dbAuth.Exec(ctx, "ALTER TABLE auth_site_closing RENAME TO auth_site_closing_hidden"); err != nil {
		t.Fatal(err)
	}
	st, _ := callPeer(peerGrantStatus, b.node, "gid", gid.String())
	if _, err := dbAuth.Exec(ctx, "ALTER TABLE auth_site_closing_hidden RENAME TO auth_site_closing"); err != nil {
		t.Fatal(err)
	}
	if st != 503 {
		t.Fatalf("grant while the closing cannot be read: %d", st)
	}
	// 閉じる予定の鯖へは引っ越してこられない（見直し S-2）
	if p, err := moveInEligible(ctx, x); err != nil || !strings.Contains(p, "閉じる予定なので") {
		t.Fatalf("move in to a closing site: %q %v", p, err)
	}
	if w := callH(moveStartHandler, x, map[string]string{"from": c.node}); w.Code != 403 || !strings.Contains(w.Body.String(), "閉じる予定なので") {
		t.Fatalf("move start on a closing site: %d %s", w.Code, w.Body)
	}
	// 管理画面の数：許可があって引っ越していない人 1
	m = decodeBody(t, callH(adminClosingGetHandler, admin, nil))
	if st := m["stats"].(map[string]any); st["granted_not_moved"].(float64) < 1 || st["moves_unfetched"] == nil {
		t.Fatalf("stats: %v", m)
	}
	// セキュリティ設定：許可している鯖の数と引っ越しの状態
	m = decodeBody(t, callH(moveStatusHandler, x, nil))
	if cl, _ := m["closing"].(map[string]any); cl == nil || cl["grants"].(float64) != 1 || cl["move_state"] != "none" || cl["moves_closed"] != false {
		t.Fatalf("move status: %v", m)
	}

	// 閉じる日が近い（予約しても決まる前に閉じる）：引っ越しの確かめの時点で断る
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_site_closing SET closing_at = now() + interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	putMoveRequest(t, ctx, c.node, uuid.NewString())
	if w := callH(approveLookupHandler, x, map[string]string{"code": "KDPF-7QXM"}); w.Code != 403 || !strings.Contains(w.Body.String(), "予約は受けていません") {
		t.Fatalf("lookup while closing: %d %s", w.Code, w.Body)
	}
	w = callH(approveHandler, x, map[string]string{"code": "KDPF-7QXM", "decision": "allow", "confirm": "引っ越す", "password": "temp-password-1"})
	if w.Code != 403 || scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_moves WHERE user_id = $1", x) != 0 {
		t.Fatalf("approve while closing: %d %s", w.Code, w.Body)
	}
	if m := decodeBody(t, callH(moveStatusHandler, x, nil)); m["closing"].(map[string]any)["moves_closed"] != true {
		t.Fatalf("moves_closed: %v", m)
	}

	// 取り下げ：帯も closing_at も無くなる
	if w := callH(adminClosingDeleteHandler, x, nil); w.Code != 403 {
		t.Fatalf("withdraw by non-admin: %d", w.Code)
	}
	if w := callH(adminClosingDeleteHandler, admin, nil); w.Code != 200 || decodeBody(t, w)["closing"] != nil {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body)
	}
	if n := notice(); n["closing"] != nil {
		t.Fatalf("notice after withdraw: %v", n)
	}
	if st, m := callPeer(peerGrantStatus, b.node, "gid", gid.String()); st != 200 || m["closing_at"] != nil {
		t.Fatalf("grant after withdraw: %d %v", st, m)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind IN ('site_closing_set', 'site_closing_withdrawn') AND user_id = $1", admin); n != 2 {
		t.Fatalf("audit: %d", n)
	}

	// 入れなくなったときの連絡先
	if w := callH(adminSiteContactHandler, x, map[string]string{"contact": "x"}); w.Code != 403 {
		t.Fatalf("contact by non-admin: %d", w.Code)
	}
	if w := callH(adminSiteContactHandler, admin, map[string]string{"contact": strings.Repeat("あ", 501)}); w.Code != 400 {
		t.Fatalf("long contact: %d", w.Code)
	}
	if w := callH(adminSiteContactHandler, admin, map[string]string{"contact": "  管理者：admin@example.jp\r\n（平日の夜）  "}); w.Code != 200 {
		t.Fatalf("contact: %d %s", w.Code, w.Body)
	}
	if n := notice(); n["contact"] != "管理者：admin@example.jp\n（平日の夜）" {
		t.Fatalf("notice contact: %q", n["contact"])
	}
	if w := callH(adminSiteContactHandler, admin, map[string]string{"contact": ""}); w.Code != 200 || notice()["contact"] != "" {
		t.Fatalf("clear contact: %d", w.Code)
	}
}

// grantAnswer はホーム鯖の許可の確かめの代わり（いつも同じ答え）。
type grantAnswer struct {
	mu   sync.Mutex
	body string
}

func (g *grantAnswer) set(b string) { g.mu.Lock(); g.body = b; g.mu.Unlock() }
func (g *grantAnswer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(g.body))
}

// TestHomeClosingB：鯖B は許可の確かめで受け取った閉じる日を覚え（無ければ取り下げ）、その人に帯、管理画面に数を出す。
// 閉じる日を過ぎて届かなければ、閉じる日から救済できる。
func TestHomeClosingB(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	home := &grantAnswer{}
	srv := httptest.NewServer(home)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, grace: 7 * 24 * time.Hour, cacheOK: time.Minute}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	node := randomNodeID(t)
	f := newAuroraAccount(t, ctx, node, "たろう@A")
	gid := uuid.New()
	sid, _ := f.addSession(&gid)
	closingOf := func() *time.Time {
		t.Helper()
		var v *time.Time
		_ = dbAuth.QueryRow(ctx, "SELECT closing_at FROM auth_aurora_home_status WHERE node_id = $1", node).Scan(&v)
		return v
	}
	refresh := func() {
		t.Helper()
		redisClient.Del(ctx, bGrantOKKey(gid.String()))
		v, err := auroraRefreshVerdict(ctx, sid)
		if err != nil || v.revoke != "" {
			t.Fatalf("refresh: %v %q", err, v.revoke)
		}
	}
	at := time.Now().Add(40 * 24 * time.Hour).Truncate(time.Second)
	home.set(`{"active":true,"closing_at":` + formatInt(at.Unix()) + `}`)
	refresh()
	if c := closingOf(); c == nil || !c.Equal(at) {
		t.Fatalf("closing_at %v", c)
	}
	if n := moveNotices(ctx, f.userID, "aurora"); n["home_closing"] == nil || n["home_closing"].(gin.H)["at"] != at.Unix() {
		t.Fatalf("notice: %v", n)
	}
	// 予約中の引っ越しの知らせがあれば、そちらだけ
	home.set(`{"active":true,"moving":{"to_name":"鯖C","at":` + formatInt(time.Now().Add(time.Hour).Unix()) + `},"closing_at":` + formatInt(at.Unix()) + `}`)
	refresh()
	if n := moveNotices(ctx, f.userID, "aurora"); n["home_closing"] != nil || n["home_moving"] == nil {
		t.Fatalf("notice while moving: %v", n)
	}
	// 先すぎる日は覚えない（前の値のまま）
	home.set(`{"active":true,"closing_at":` + formatInt(time.Now().Add(20*365*24*time.Hour).Unix()) + `}`)
	refresh()
	if c := closingOf(); c == nil || !c.Equal(at) {
		t.Fatalf("closing_at after a too far date %v", c)
	}
	// 同じ日を受け取り直すと「最後に受け取った時刻」だけ進み、「初めて受け取った時刻」は変わらない
	seenOf := func() (seen, confirm time.Time) {
		t.Helper()
		if err := dbAuth.QueryRow(ctx, "SELECT closing_seen_at, closing_confirmed_at FROM auth_aurora_home_status WHERE node_id = $1", node).Scan(&seen, &confirm); err != nil {
			t.Fatal(err)
		}
		return
	}
	f.exec("UPDATE auth_aurora_home_status SET closing_seen_at = now() - interval '5 days', closing_confirmed_at = now() - interval '5 days' WHERE node_id = $1", node)
	home.set(`{"active":true,"closing_at":` + formatInt(at.Unix()) + `}`)
	refresh()
	if seen, confirm := seenOf(); time.Since(seen) < 4*24*time.Hour || time.Since(confirm) > time.Minute {
		t.Fatalf("seen %v confirm %v", seen, confirm)
	}
	// 管理画面：閉じる日と付け替え済みの人数
	admin := newLocalUser(t, ctx, "管理者")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_relinks (user_id, mid, from_node_id, from_user_id, to_node_id, to_user_id)
		VALUES ($1, $2, $3, $4, $5, $6)`, uuid.New(), uuid.New(), node, uuid.New(), randomNodeID(t), uuid.New()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(w)
	gc.Request = httptest.NewRequest(http.MethodGet, "/?home="+node, nil)
	gc.Set("userUUID", admin)
	adminAuroraAccountsHandler(gc)
	var lst struct {
		Homes []map[string]any `json:"homes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &lst); err != nil || len(lst.Homes) != 1 ||
		int64(lst.Homes[0]["closing_at"].(float64)) != at.Unix() || lst.Homes[0]["closing_relinked"].(float64) != 1 {
		t.Fatalf("admin homes: %s", w.Body)
	}
	// 取り下げ（closing_at の無い答え）
	home.set(`{"active":true}`)
	refresh()
	if c := closingOf(); c != nil {
		t.Fatalf("closing_at after withdraw %v", c)
	}
	if n := moveNotices(ctx, f.userID, "aurora"); n["home_closing"] != nil {
		t.Fatalf("notice after withdraw: %v", n)
	}
	// 最後の 7 日に一度消えても、また受け取れば覚え直し、帯も戻る（見直し M-1）。過ぎた日も帯のために覚える
	for _, d := range []time.Duration{2 * 24 * time.Hour, -time.Hour} {
		near := time.Now().Add(d).Truncate(time.Second)
		home.set(`{"active":true,"closing_at":` + formatInt(near.Unix()) + `}`)
		refresh()
		if c := closingOf(); c == nil || !c.Equal(near) {
			t.Fatalf("closing_at after relearning a near date (%v) %v", d, c)
		}
		if n := moveNotices(ctx, f.userID, "aurora"); n["home_closing"] == nil || n["home_closing"].(gin.H)["at"] != near.Unix() {
			t.Fatalf("notice after relearning (%v): %v", d, n)
		}
	}

	// 救済：閉じる日を過ぎ、そのあと届いていない → 最後に届いてから 7 日たっていなくても救済できる
	ready := func() string {
		t.Helper()
		h, err := loadHomeWatch(ctx, dbAuth, node)
		if err != nil {
			t.Fatal(err)
		}
		return h.problem(time.Now())
	}
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '2 days', closing_at = NULL WHERE node_id = $1", node)
	if p := ready(); p != "home_recent" {
		t.Fatalf("without closing: %q", p)
	}
	f.exec(`UPDATE auth_aurora_home_status SET closing_at = now() + interval '1 day', closing_seen_at = now() - interval '30 days',
		closing_confirmed_at = now() - interval '2 days' WHERE node_id = $1`, node)
	if p := ready(); p != "home_recent" {
		t.Fatalf("before closing: %q", p)
	}
	f.exec("UPDATE auth_aurora_home_status SET closing_at = now() - interval '1 hour' WHERE node_id = $1", node)
	if p := ready(); p != "" {
		t.Fatalf("after closing: %q", p)
	}
	// 閉じる日を最後の 7 日に初めて知った（近い日を送ってから消えた鯖A）→ 帯は出すが、救済は早めない（見直し M-1）
	f.exec("UPDATE auth_aurora_home_status SET closing_seen_at = now() - interval '3 days' WHERE node_id = $1", node)
	if p := ready(); p != "home_recent" {
		t.Fatalf("closing first seen in the last 7 days: %q", p)
	}
	// 閉じる日の 7 日前より後に受け取り直していない（取り下げ・延期を知らないかもしれない）→ 早めない（見直し S-1）
	f.exec(`UPDATE auth_aurora_home_status SET closing_seen_at = now() - interval '30 days', closing_confirmed_at = now() - interval '10 days'
		WHERE node_id = $1`, node)
	if p := ready(); p != "home_recent" {
		t.Fatalf("closing not confirmed in the last 7 days: %q", p)
	}
	f.exec("UPDATE auth_aurora_home_status SET closing_confirmed_at = now() - interval '2 days' WHERE node_id = $1", node)
	// 閉じる日のあとも届いた（鯖A がまだ動いている）→ いつもどおり
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '10 minutes' WHERE node_id = $1", node)
	if p := ready(); p != "home_recent" {
		t.Fatalf("reached after closing: %q", p)
	}
	// ほかの条件はそのまま（自動の隔離中は断る）
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '2 days', quarantined_at = now() - interval '3 days' WHERE node_id = $1", node)
	if p := ready(); p != "home_quarantined" {
		t.Fatalf("quarantined: %q", p)
	}
}

// TestPlainText（見直し L-4・2 回目の N-2）：一言・連絡先は、改行の数と、制御文字・向きを変える文字を断る。ZWJ の絵文字は使える。
func TestPlainText(t *testing.T) {
	for s, ok := range map[string]bool{
		"ありがとうございました":                                  true,
		"1\n2\n3\n4\n5":                                true,
		"1\n2\n3\n4\n5\n6":                             false,
		"管理者\u202eexample.jp":                          false, // 向きを変える
		"タブ\tあり":                                       false,
		"家族\U0001F468\u200d\U0001F469\u200d\U0001F467": true, // ZWJ でつなぐ絵文字は使える
		"左から右\u200eの印":                                 false,
		"隔離\u2066あり":                                   false,
		"\xff":                                         false,
	} {
		if plainText(s, closingMessageLines) != ok {
			t.Errorf("%q: want %v", s, ok)
		}
	}
	if !plainText(strings.Repeat("a\n", 9)+"a", siteContactLines) || plainText(strings.Repeat("a\n", 10)+"a", siteContactLines) {
		t.Error("contact lines")
	}
}
