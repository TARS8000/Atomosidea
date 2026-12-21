package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// S-2・S-3（オーナー決定 2026-12-21）：自動の隔離のあいだと、見回りが止まっているあいだは数えない。

func held(nodes ...string) *[]heldLoginPeer {
	out := []heldLoginPeer{}
	for _, n := range nodes {
		out = append(out, heldLoginPeer{NodeID: n, By: "auto", Kind: "report", Since: time.Now().Unix()})
	}
	return &out
}

func observe(t *testing.T, ctx context.Context, lp loginPeers) {
	t.Helper()
	lp.Self = testSelf
	if err := observeAuroraHomes(ctx, lp); err != nil {
		t.Fatal(err)
	}
}

func watchOf(t *testing.T, ctx context.Context, node string) homeWatch {
	t.Helper()
	h, err := loadHomeWatch(ctx, dbAuth, node)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// near は、t が now から 1 分以内か。
func near(t time.Time) bool { return time.Since(t).Abs() < time.Minute }

func refusedWith(t *testing.T, what string, err error, text string) {
	t.Helper()
	rr, ok := err.(*rescueRefusal)
	if !ok || rr.status != 403 || !strings.Contains(rr.msg, text) {
		t.Fatalf("%s: want 403 %q, got %v", what, text, err)
	}
}

// 自動の隔離：そのあいだは断る。解けたら解けた時刻から数える（鯖A が落ちたままでも）。
// 隔離中に管理者がつながりを消したら、消した時刻から 7 日。管理者の隔離（by=admin）は消したのと同じ。
func TestRescueAutoQuarantine(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	try := func(f rescueFixture) error {
		_, err := rescueAccount(ctx, f.userID, uuid.New(), randomLoginID(t, "q"), string(hash), "test", time.Now())
		return err
	}

	// 1. 鯖A は 20 日前から届いていない。edge が自動で隔離した：消えた扱いにせず、隔離の始まりを書く。断る
	f := newAuroraAccount(t, ctx, randomNodeID(t), "auto@A")
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '20 days')", f.home)
	observe(t, ctx, loginPeers{Quarantined: held(f.home)})
	h := watchOf(t, ctx, f.home)
	if h.Quarantined == nil || !near(*h.Quarantined) || h.Removed != nil || h.QuarantineKind != "report" {
		t.Fatalf("quarantine not recorded: %+v", h)
	}
	if h.problem(time.Now()) != "home_quarantined" {
		t.Fatalf("problem: %s", h.problem(time.Now()))
	}
	refusedWith(t, "auto quarantine", try(f), "自動で隔離")

	// 2. 自動の隔離が 8 日続いても、断る（始まりは動かさない）
	f.exec("UPDATE auth_aurora_home_status SET quarantined_at = now() - interval '8 days' WHERE node_id = $1", f.home)
	observe(t, ctx, loginPeers{Quarantined: held(f.home)})
	if h := watchOf(t, ctx, f.home); time.Since(*h.Quarantined) < 7*24*time.Hour {
		t.Fatalf("quarantine start moved: %v", h.Quarantined)
	}
	refusedWith(t, "8 days in quarantine", try(f), "自動で隔離")

	// 3. 鯖A が落ちたまま、自動の隔離が解けた（一覧に戻る・オフライン）：解けた時刻から 7 日
	observe(t, ctx, loginPeers{Quarantined: held(), Peers: []loginPeer{{NodeID: f.home, Online: false}}})
	h = watchOf(t, ctx, f.home)
	if h.Quarantined != nil || h.Released == nil || !near(*h.Released) || !near(h.ClockFrom) {
		t.Fatalf("release not recorded: %+v", h)
	}
	refusedWith(t, "just released", try(f), "7 日たっていません")
	f.exec("UPDATE auth_aurora_home_status SET released_at = now() - interval '8 days' WHERE node_id = $1", f.home)
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "" {
		t.Fatalf("8 days after the release: %s", p)
	}

	// 4. 隔離中に管理者がつながりを消した（一覧にも隔離中にも無い）：消した時刻から 7 日
	g := newAuroraAccount(t, ctx, randomNodeID(t), "removed@B")
	g.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at, quarantined_at) VALUES ($1, now() - interval '20 days', now() - interval '10 days')", g.home)
	observe(t, ctx, loginPeers{Quarantined: held()})
	h = watchOf(t, ctx, g.home)
	if h.Removed == nil || !near(*h.Removed) || h.Quarantined != nil || !near(h.ClockFrom) {
		t.Fatalf("removed during quarantine: %+v", h)
	}
	refusedWith(t, "removed during quarantine", try(g), "7 日たっていません")
	if d := h.readyAt().Sub(time.Now()); d < 7*24*time.Hour-time.Minute || d > 7*24*time.Hour+time.Minute {
		t.Fatalf("ready in %v, want 7 days", d)
	}
	g.exec("UPDATE auth_aurora_home_status SET removed_at = now() - interval '8 days', released_at = now() - interval '8 days' WHERE node_id = $1", g.home)
	if err := try(g); err != nil {
		t.Fatalf("8 days after the removal: %v", err)
	}

	// 5. 管理者の隔離（by=admin）は、管理者が自分で決めたこと：消したのと同じに数える
	k := newAuroraAccount(t, ctx, randomNodeID(t), "admin-q@C")
	k.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '20 days')", k.home)
	observe(t, ctx, loginPeers{Quarantined: &[]heldLoginPeer{{NodeID: k.home, By: "admin"}}})
	h = watchOf(t, ctx, k.home)
	if h.Quarantined != nil || h.Removed == nil || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("admin quarantine: %+v %s", h, h.problem(time.Now()))
	}

	// 6. まとめて止めているあいだは、管理者の決めたことを先にする（自動の隔離で断らない。数えるのは止めた時刻から）
	f.exec("INSERT INTO auth_aurora_home_blocks (node_id, blocked_at) VALUES ($1, now() - interval '9 days')", f.home)
	f.exec("UPDATE auth_aurora_home_status SET quarantined_at = now() - interval '9 days', removed_at = NULL, released_at = NULL WHERE node_id = $1", f.home)
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "" {
		t.Fatalf("blocked and quarantined: %s", p)
	}
}

// 見回り：5 分より長く成功していなければ断る。止まったあとで戻ったら、戻った時刻から数え直す。
// 鯖B の edge が止まっていたあいだに鯖A が動いていたなら、戻ったあとも救済できない。
func TestRescueWatchStale(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "watch@A")
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at, removed_at) VALUES ($1, now() - interval '20 days', now() - interval '20 days')", f.home)
	try := func() error {
		_, err := rescueAccount(ctx, f.userID, uuid.New(), randomLoginID(t, "w"), string(hash), "test", time.Now())
		return err
	}
	setSeen := func(ago string) {
		f.exec("UPDATE auth_aurora_watch SET last_seen_at = now() - $1::interval WHERE id = 1", ago)
	}
	// いまは救済できる（見回りは成功している）
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "" {
		t.Fatalf("ready: %s", p)
	}

	// 1. 見回りが 10 分成功していない：断る（いつからかを出す）
	setSeen("10 minutes")
	h := watchOf(t, ctx, f.home)
	if !h.watchStale(time.Now()) || h.problem(time.Now()) != "watch_stale" {
		t.Fatalf("stale: %+v", h)
	}
	refusedWith(t, "watch stale", try(), "見張れていません")
	refusedWith(t, "watch stale", try(), h.LastSeen.In(jst).Format("2006-01-02 15:04"))

	// 2. この鯖の edge が孤立中・古い edge（自動の隔離が分からない）は、見回りの失敗にする（成功の時刻を進めない）
	if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf, Isolated: true, Quarantined: held()}); !errors.Is(err, errWatchIsolated) {
		t.Fatalf("isolated: %v", err)
	}
	if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf}); !errors.Is(err, errWatchOldEdge) {
		t.Fatalf("old edge: %v", err)
	}
	if h := watchOf(t, ctx, f.home); near(*h.LastSeen) {
		t.Fatal("last_seen_at moved on a failed watch")
	}

	// 3. 見回りが戻った（edge が止まっていたあいだに鯖A が動いていたかもしれない）：戻った時刻から 7 日を数え直す
	observe(t, ctx, loginPeers{Quarantined: held()})
	h = watchOf(t, ctx, f.home)
	if h.Resumed == nil || !near(*h.Resumed) || !near(*h.LastSeen) || !near(h.ClockFrom) || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("resumed: %+v %s", h, h.problem(time.Now()))
	}
	refusedWith(t, "just resumed", try(), "7 日たっていません")

	// 4. 短いすき間（2 分）では数え直さない
	f.exec("UPDATE auth_aurora_watch SET resumed_at = now() - interval '9 days', last_seen_at = now() - interval '2 minutes' WHERE id = 1")
	observe(t, ctx, loginPeers{Quarantined: held()})
	if h := watchOf(t, ctx, f.home); time.Since(*h.Resumed) < 8*24*time.Hour {
		t.Fatalf("short gap restarted the clock: %v", h.Resumed)
	}
	if err := try(); err != nil {
		t.Fatalf("after a short gap: %v", err)
	}
}

// 鯖B の edge が止まっていたあいだ、鯖A は動いていた（最後に届いたのは止まる前）。戻ったあとも救済できない
// （戻った直後、鯖A がまだ「届いた」になる前でも）。
func TestRescueWatchStaleHomeAlive(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "alive@A")
	// edge は 8 日止まっていた。その前は鯖A に届いていた
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f.home)
	f.exec("UPDATE auth_aurora_watch SET last_seen_at = now() - interval '8 days' WHERE id = 1")
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "watch_stale" {
		t.Fatalf("while stopped: %s", p)
	}
	// 戻った。鯖A はまだ心拍が来ていない（オフライン）
	observe(t, ctx, loginPeers{Quarantined: held(), Peers: []loginPeer{{NodeID: f.home, Online: false}}})
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "home_recent" {
		t.Fatalf("right after it came back: %s", p)
	}
	// 鯖A から心拍が来た
	observe(t, ctx, loginPeers{Quarantined: held(), Peers: []loginPeer{{NodeID: f.home, Online: true}}})
	if h := watchOf(t, ctx, f.home); h.LastOK == nil || !near(*h.LastOK) || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("home alive: %+v", h)
	}
}
