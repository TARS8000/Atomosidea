package main

// 見張りの「インターネットに届いている」（aurora_watch_net.go。I5 の 2。オーナー決定 2026-12-25）の試験。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func peerCount(n int) *int { return &n }

// fakeInternet は、インターネットの確かめの先の代わり（TLS）。up が偽なら閉じたあとの先と同じく届かない。
type fakeInternet struct {
	srv      *httptest.Server
	hits     atomic.Int32
	followed atomic.Int32
	up       atomic.Bool
	now      time.Time
}

func newFakeInternet(t *testing.T) *fakeInternet {
	t.Helper()
	f := &fakeInternet{now: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
	f.up.Store(true)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("User-Agent") != "Atomosidea-watch/1" {
			t.Errorf("the probe carries extra headers: %v", r.Header)
		}
		if !f.up.Load() {
			// 届かない：答えずに切る
			hj, ok := w.(http.Hijacker)
			if ok {
				c, _, _ := hj.Hijack()
				_ = c.Close()
			}
			return
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/followed", http.StatusFound)
			return
		}
		if r.URL.Path == "/followed" {
			f.followed.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(f.srv.Close)
	oldClient := watchNetClient
	c := f.srv.Client()
	c.CheckRedirect = watchNetClient.CheckRedirect
	c.Timeout = 2 * time.Second
	watchNetClient = c
	watchNet.now = func() time.Time { return f.now }
	resetWatchNet()
	watchNetAllowLocal = true
	t.Cleanup(func() { watchNetClient = oldClient; watchNet.now = nil; watchNetAllowLocal = false; resetWatchNet() })
	// 2 つ目の先は届かない（閉じた口）。どれか 1 つに届けばよい
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	t.Setenv("AURORA_WATCH_NET_URLS", deadURL+"/x, "+f.srv.URL+"/generate_204")
	return f
}

func TestWatchNetURLs(t *testing.T) {
	t.Setenv("AURORA_WATCH_NET_URLS", "")
	if got := watchNetURLs(); len(got) < 3 {
		t.Fatalf("default targets: %v", got)
	}
	t.Setenv("AURORA_WATCH_NET_URLS", "off")
	if got := watchNetURLs(); got != nil {
		t.Fatalf("off: %v", got)
	}
	t.Setenv("AURORA_WATCH_NET_URLS", "http://plain.example/, https://u:p@x.example/, ftp://x, https://ok.example/a")
	if got := watchNetURLs(); len(got) != 1 || got[0] != "https://ok.example/a" {
		t.Fatalf("filtered: %v", got)
	}
	// 中の鯖・自分の鯖（回線が切れても届いてしまう）と、クエリの付いたものは捨てる
	for _, bad := range []string{"https://auth-db:5432/", "https://127.0.0.1/", "https://[::1]/", "https://10.0.0.5/", "https://192.168.1.2/",
		"https://localhost/", "https://x.local/", "https://nas.lan/", "https://host.ts.net/", "https://ok.example/?id=1", "https://ok.example/#f"} {
		t.Setenv("AURORA_WATCH_NET_URLS", bad)
		if got := watchNetURLs(); len(got) != 0 || watchNetEnabled() {
			t.Fatalf("%s must be ignored: %v", bad, got)
		}
	}
	t.Setenv("AURORA_WATCH_NET_URLS", "https://8.8.8.8/, https://one.one.one.one/")
	if got := watchNetURLs(); len(got) != 2 {
		t.Fatalf("public hosts: %v", got)
	}
	t.Setenv("AURORA_WATCH_NET_URLS", "http://only-bad.example/")
	if internetReachable(context.Background()) {
		t.Fatal("no valid target must mean unreachable")
	}
}

// off（大文字・空白入りも）なら外へ出ない。3xx は「届いた」に数え、先は追わない。
func TestWatchNetOffAndRedirect(t *testing.T) {
	f := newFakeInternet(t)
	for _, v := range []string{"off", " OFF ", "Off"} {
		t.Setenv("AURORA_WATCH_NET_URLS", v)
		resetWatchNet()
		if internetReachable(context.Background()) || watchNetEnabled() || f.hits.Load() != 0 {
			t.Fatalf("%q: reached out (hits %d)", v, f.hits.Load())
		}
	}
	if !probeInternet(context.Background(), []string{f.srv.URL + "/redirect"}) {
		t.Fatal("a 3xx answer must count as reached")
	}
	if f.followed.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

// 外への問い合わせは watchNetInterval（3 分）に 1 回まで。最後に届いてから 5 分を過ぎたら届いていない。
func TestInternetReachableInterval(t *testing.T) {
	f := newFakeInternet(t)
	ctx := context.Background()
	if !internetReachable(ctx) || f.hits.Load() != 1 {
		t.Fatalf("first probe: hits %d", f.hits.Load())
	}
	f.now = f.now.Add(time.Minute)
	if !internetReachable(ctx) || f.hits.Load() != 1 {
		t.Fatalf("within the interval: hits %d", f.hits.Load())
	}
	// 届かなくなった。3 分たって確かめ直す（失敗）。最後に届いてから 5 分以内なら、まだ届いている扱い
	f.up.Store(false)
	f.now = f.now.Add(2 * time.Minute)
	// （切られた GET は Go の HTTP の口が 1 回だけやり直すので、数は 2 以上）
	if !internetReachable(ctx) || f.hits.Load() < 2 {
		t.Fatalf("failed probe within the gap: hits %d", f.hits.Load())
	}
	h := f.hits.Load()
	f.now = f.now.Add(time.Minute)
	if !internetReachable(ctx) || f.hits.Load() != h {
		t.Fatalf("a failed probe must also wait for the interval: hits %d", f.hits.Load())
	}
	f.now = f.now.Add(-time.Minute)
	f.now = f.now.Add(3 * time.Minute)
	if internetReachable(ctx) {
		t.Fatal("last success over 5 minutes ago must be unreachable")
	}
	// 戻った
	f.up.Store(true)
	f.now = f.now.Add(3 * time.Minute)
	if !internetReachable(ctx) {
		t.Fatal("back")
	}
}

// 相手が 1 つ（ID 鯖だけ）で、その相手が落ちた：インターネットに届けば見張れている（watch_mode net）。
// 届かなければ今までどおり見回りの失敗（no_internet）。相手が 2 つ以上・古い edge（peer_count 無し）は今のまま（no_net）。
func TestRescueWatchSinglePeerInternet(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	inet := newFakeInternet(t)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "only@ID")
	// ID 鯖が落ちたのは 8 日前。見張りはそのあいだもインターネットで続いていた（last_seen は今）
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f.home)
	down := loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f.home, Online: false}}}

	// 1. インターネットに届く → 見張れている。ID 鯖に「届いた」とは書かない
	if err := observeAuroraHomes(ctx, down); err != nil {
		t.Fatalf("single peer, internet up: %v", err)
	}
	h := watchOf(t, ctx, f.home)
	if h.WatchMode != "net" || !near(*h.LastSeen) || h.FailReason != "" || near(*h.LastOK) {
		t.Fatalf("net watch: %+v", h)
	}
	if p := h.problem(time.Now()); p != "" {
		t.Fatalf("rescue must be ready after 8 days of net watch: %s", p)
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("temp-password-1"), bcrypt.MinCost)
	if _, err := rescueAccount(ctx, f.userID, uuid.New(), randomLoginID(t, "net"), string(hash), "test", time.Now()); err != nil {
		t.Fatalf("rescue with a net watch: %v", err)
	}

	// 2. インターネットにも届かない → 見回りの失敗（成功の時刻を進めない）。5 分たてば watch_stale
	f2 := newAuroraAccount(t, ctx, randomNodeID(t), "only2@ID")
	f2.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f2.home)
	f2.exec("UPDATE auth_aurora_watch SET last_seen_at = now() - interval '10 minutes' WHERE id = 1")
	inet.up.Store(false)
	resetWatchNet()
	down.Peers = []loginPeer{{NodeID: f2.home, Online: false}}
	err := observeAuroraHomes(ctx, down)
	if !errors.Is(err, errWatchNoInternet) || watchFailReason(err) != "no_internet" {
		t.Fatalf("single peer, internet down: %v", err)
	}
	f2.exec("UPDATE auth_aurora_watch SET fail_reason = $1 WHERE id = 1", watchFailReason(err))
	h = watchOf(t, ctx, f2.home)
	if near(*h.LastSeen) || h.problem(time.Now()) != "watch_stale" {
		t.Fatalf("internet down counted as a watch: %+v", h)
	}
	_, err = rescueAccount(ctx, f2.userID, uuid.New(), randomLoginID(t, "nonet"), string(hash), "test", time.Now())
	refusedWith(t, "internet down", err, "インターネットの確かめの先にもどれも届かない")

	// 3. 相手が 2 つ以上：インターネットに届いても今までどおり見張れていない。外へは問い合わせない
	inet.up.Store(true)
	resetWatchNet()
	before := inet.hits.Load()
	two := down
	two.PeerCount = peerCount(2)
	if err := observeAuroraHomes(ctx, two); !errors.Is(err, errWatchNoNet) {
		t.Fatalf("two peers: %v", err)
	}
	// 古い edge（peer_count を送らない）も今のまま
	old := down
	old.PeerCount = nil
	if err := observeAuroraHomes(ctx, old); !errors.Is(err, errWatchNoNet) {
		t.Fatalf("edge without peer_count: %v", err)
	}
	if inet.hits.Load() != before {
		t.Fatal("probed the internet with two peers / an old edge")
	}
	// AURORA_WATCH_NET_URLS=off なら、相手が 1 つでもインターネットでは見張らない（今までどおり no_net。断る文に決まりを添えない）
	t.Setenv("AURORA_WATCH_NET_URLS", "off")
	if err := observeAuroraHomes(ctx, down); !errors.Is(err, errWatchNoNet) {
		t.Fatalf("off: %v", err)
	}
	f2.exec("UPDATE auth_aurora_watch SET fail_reason = 'no_net' WHERE id = 1")
	if _, err := rescueAccount(ctx, f2.userID, uuid.New(), randomLoginID(t, "off"), string(hash), "test", time.Now()); err == nil {
		t.Fatal("rescue while off and stale")
	} else if rr, ok := err.(*rescueRefusal); !ok || strings.Contains(rr.msg, "インターネットに届いていれば") {
		t.Fatalf("off: the refusal must not mention the internet rule: %v", err)
	}
	t.Setenv("AURORA_WATCH_NET_URLS", inet.srv.URL+"/generate_204")
	resetWatchNet()

	// 3b. 相手が 0（ただ 1 つの相手を管理者が止めた・消した）：インターネットに届けば見張れている。
	// ホーム鯖は一覧に無いので removed_at が付き、そこから 7 日（数え始めは管理者が決めたこと。PR #56 見直し M-1）
	f3 := newAuroraAccount(t, ctx, randomNodeID(t), "removed@ID")
	f3.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f3.home)
	f3.exec("UPDATE auth_aurora_watch SET last_seen_at = now(), resumed_at = now() - interval '30 days', fail_reason = NULL WHERE id = 1")
	zero := loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}
	if err := observeAuroraHomes(ctx, zero); err != nil {
		t.Fatalf("zero peers, internet up: %v", err)
	}
	h = watchOf(t, ctx, f3.home)
	if h.WatchMode != "net" || h.Removed == nil || !near(*h.Removed) || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("zero peers: %+v %s", h, h.problem(time.Now()))
	}
	// 止めてから 7 日たてば救済できる
	f3.exec("UPDATE auth_aurora_home_status SET removed_at = now() - interval '8 days' WHERE node_id = $1", f3.home)
	if _, err := rescueAccount(ctx, f3.userID, uuid.New(), randomLoginID(t, "zero"), string(hash), "test", time.Now()); err != nil {
		t.Fatalf("rescue 8 days after removing the only peer: %v", err)
	}

	// 4. 相手と握手できていれば（相手が 1 つでも）今までどおり peer で見張る
	observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f2.home, Online: true}}})
	if h := watchOf(t, ctx, f2.home); h.WatchMode != "peer" || !near(*h.LastOK) {
		t.Fatalf("peer watch: %+v", h)
	}
}
