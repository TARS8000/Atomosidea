package main

// PR #56 の見直し 2 の「あとでよいもの」の試験：URL の確かめの穴（1）、edge のノード ID が変わったとき（2）、
// 相手を順に止めたときと Aurora-Link 全体を無効にしたとき（3）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// 1. 中の先・特別な範囲・短い形の IP・中の接尾辞は捨てる。外の先は通す。
func TestWatchNetURLsMoreRanges(t *testing.T) {
	for _, bad := range []string{
		"https://100.64.0.1/", "https://100.101.102.103/", "https://100.127.255.254/", "https://0.1.2.3/", "https://198.18.0.1/", "https://198.19.255.1/",
		"https://240.0.0.1/", "https://255.255.255.255/", "https://192.0.0.8/", "https://[64:ff9b::7f00:1]/", "https://[64:ff9b:1::1]/",
		"https://[::ffff:100.64.0.1]/", "https://127.1/", "https://0x7f.1/", "https://x.localdomain/", "https://nas.home/", "https://git.corp/",
		"https://1.0.0.127.in-addr.arpa/", "https://x.home.arpa/", "https://X.LocalDomain./",
	} {
		t.Setenv("AURORA_WATCH_NET_URLS", bad)
		if got := watchNetURLs(); len(got) != 0 {
			t.Errorf("%s must be ignored: %v", bad, got)
		}
	}
	for _, ok := range []string{"https://100.63.255.1/", "https://100.128.0.1/", "https://198.20.0.1/", "https://8.8.8.8/", "https://[2606:4700::1111]/",
		"https://homepage.example/", "https://corp.example.com/", "https://one.one.one.one/"} {
		t.Setenv("AURORA_WATCH_NET_URLS", ok)
		if got := watchNetURLs(); len(got) != 1 {
			t.Errorf("%s must be kept: %v", ok, got)
		}
	}
}

// 1. つなぐ直前に、名前を引いた先の IP も確かめる。プロキシを通すときは確かめない。
func TestWatchNetDialControl(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	for _, a := range []string{"127.0.0.1:443", "[::1]:443", "10.1.2.3:443", "100.100.100.100:443", "[64:ff9b::a00:1]:443", "[fe80::1]:443", "0.0.0.0:443"} {
		if err := watchNetDialControl("tcp", a, nil); err == nil {
			t.Errorf("%s must be refused", a)
		}
	}
	for _, a := range []string{"8.8.8.8:443", "[2606:4700::1111]:443"} {
		if err := watchNetDialControl("tcp", a, nil); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	// 本物の口：127.0.0.1 の TLS の鯖へは、届く鯖があってもつながない（名前が外のものでも、引いた先がループバックなら同じ）
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	_, err := watchNetClient.Get(srv.URL + "/")
	if err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("connected to a loopback address: %v", err)
	}
	if probeInternet(context.Background(), []string{srv.URL + "/"}) {
		t.Fatal("probe reached a loopback address")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.internal:3128")
	if err := watchNetDialControl("tcp", "10.1.2.3:3128", nil); err != nil {
		t.Fatalf("with a proxy, the proxy address must be allowed: %v", err)
	}
}

// 2. edge のデータを失って空から起きた（別のノード ID・相手 0）：握手できるまで見張りを止め、removed_at を付けない。
// 招待を交わし直して握手できたら、新しいノード ID を覚え、その時刻から数え直す。
func TestRescueWatchEdgeChanged(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	newFakeInternet(t)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "edgelost@ID")
	t.Cleanup(func() { f.exec("UPDATE auth_aurora_watch SET edge_self = NULL WHERE id = 1") })
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '8 days')", f.home)
	// 前の edge で見回りが成功している（ノード ID を覚える）
	observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f.home, Online: false}}})
	var self *string
	if err := dbAuth.QueryRow(ctx, "SELECT edge_self FROM auth_aurora_watch WHERE id = 1").Scan(&self); err != nil || self == nil || *self != testSelf {
		t.Fatalf("edge_self not remembered: %v %v", self, err)
	}
	f.exec("UPDATE auth_aurora_watch SET last_seen_at = now() - interval '10 minutes', resumed_at = now() - interval '30 days' WHERE id = 1")

	// 空から起きた edge：新しいノード ID・相手 0・握手なし。インターネットには届く
	fresh := randomNodeID(t)
	lost := loginPeers{Self: fresh, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}
	err := observeAuroraHomes(ctx, lost)
	if !errors.Is(err, errWatchNewEdge) || watchFailReason(err) != "new_edge" || watchFailText("new_edge") == "" {
		t.Fatalf("new edge without handshake: %v", err)
	}
	h := watchOf(t, ctx, f.home)
	if h.Removed != nil || near(*h.LastSeen) || h.problem(time.Now()) != "watch_stale" {
		t.Fatalf("a lost edge must not start the clock: %+v %s", h, h.problem(time.Now()))
	}
	// 招待を交わし直し、ID 鯖とは別の相手と握手できた（ID 鯖は落ちたまま、一覧に無い）
	other := randomNodeID(t)
	if err := observeAuroraHomes(ctx, loginPeers{Self: fresh, Quarantined: held(), NetOK: netYes(), PeerCount: peerCount(1),
		Peers: []loginPeer{{NodeID: other, Online: true}}}); err != nil {
		t.Fatalf("new edge with a handshake: %v", err)
	}
	h = watchOf(t, ctx, f.home)
	if h.Removed == nil || !near(*h.Removed) || h.Resumed == nil || !near(*h.Resumed) || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("after re-inviting: %+v %s", h, h.problem(time.Now()))
	}
	if err := dbAuth.QueryRow(ctx, "SELECT edge_self FROM auth_aurora_watch WHERE id = 1").Scan(&self); err != nil || *self != fresh {
		t.Fatalf("new edge_self not remembered: %v %v", self, err)
	}
	// そのあとは新しいノード ID でふつうに見張る（相手 0 でもインターネットで）
	if err := observeAuroraHomes(ctx, loginPeers{Self: fresh, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}); err != nil {
		t.Fatalf("same new edge: %v", err)
	}
}

// 3. 相手 2 つ（ホーム鯖 A と C）を順に止めて 0 にする。removed_at は A を止めた時刻で、あとから動かない。
func TestRescueWatchStopPeersInTurn(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	inet := newFakeInternet(t)
	for _, order := range []string{"home-first", "other-first"} {
		t.Run(order, func(t *testing.T) {
			f := newAuroraAccount(t, ctx, randomNodeID(t), "turn-"+order+"@A")
			c := randomNodeID(t)
			setWatchStarted(t, ctx, 30*24*time.Hour)
			// 2 つとも動いている
			observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(2), Peers: []loginPeer{{NodeID: f.home, Online: true}, {NodeID: c, Online: true}}})
			if h := watchOf(t, ctx, f.home); h.Removed != nil || h.WatchMode != "peer" {
				t.Fatalf("both up: %+v", h)
			}
			var removedAt time.Time
			if order == "home-first" {
				// A が落ちて、管理者が A を止めた（相手 1。C とは握手できている）
				observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: c, Online: true}}})
				h := watchOf(t, ctx, f.home)
				if h.Removed == nil || !near(*h.Removed) || h.WatchMode != "peer" {
					t.Fatalf("A stopped: %+v", h)
				}
				// 数え始めがあとから動かないことを見るため、A を止めた時刻を 3 日前にずらす
				f.exec("UPDATE auth_aurora_home_status SET removed_at = now() - interval '3 days', last_ok_at = now() - interval '4 days' WHERE node_id = $1", f.home)
				removedAt = *watchOf(t, ctx, f.home).Removed
				// C も止めた（相手 0。握手なし）：インターネットで見張る
				if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}); err != nil {
					t.Fatalf("C stopped too: %v", err)
				}
			} else {
				// C を止めた（相手 1。A は動いている）
				observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f.home, Online: true}}})
				if h := watchOf(t, ctx, f.home); h.Removed != nil || !near(*h.LastOK) {
					t.Fatalf("C stopped: %+v", h)
				}
				// A が落ちた（相手 1・握手なし）：インターネットで見張る。A はまだ一覧にあるので removed_at は付かない
				if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(1),
					Peers: []loginPeer{{NodeID: f.home, Online: false}}}); err != nil {
					t.Fatalf("A down: %v", err)
				}
				if h := watchOf(t, ctx, f.home); h.Removed != nil || h.WatchMode != "net" {
					t.Fatalf("A down: %+v", h)
				}
				// 管理者が A を止めた（相手 0）：止めた時刻が removed_at
				if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}); err != nil {
					t.Fatalf("A stopped: %v", err)
				}
				h := watchOf(t, ctx, f.home)
				if h.Removed == nil || !near(*h.Removed) {
					t.Fatalf("A stopped: %+v", h)
				}
				f.exec("UPDATE auth_aurora_home_status SET removed_at = now() - interval '3 days', last_ok_at = now() - interval '4 days' WHERE node_id = $1", f.home)
				removedAt = *watchOf(t, ctx, f.home).Removed
			}
			// 次の見回りでも removed_at は動かない。数え始めは removed_at（3 日前）なので、まだ救済できない
			if err := observeAuroraHomes(ctx, loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}); err != nil {
				t.Fatal(err)
			}
			h := watchOf(t, ctx, f.home)
			if h.WatchMode != "net" || h.Removed == nil || !h.Removed.Equal(removedAt) || !h.ClockFrom.Equal(removedAt) || h.problem(time.Now()) != "home_recent" {
				t.Fatalf("after both stopped: %+v %s", h, h.problem(time.Now()))
			}
			_ = inet
		})
	}
}

// 3. Aurora-Link 全体を無効にした：edge は有効な相手を数え続ける（1）が、一覧は空で握手も無い。
// 相手が 1 つならインターネットで見張り、ホーム鯖は無効にした時刻から 7 日。相手が 2 つなら今までどおり no_net。
func TestRescueWatchAuroraLinkDisabled(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	newFakeInternet(t)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "disabled@ID")
	observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f.home, Online: true}}})
	f.exec("UPDATE auth_aurora_home_status SET last_ok_at = now() - interval '8 days' WHERE node_id = $1", f.home)

	disabled := loginPeers{Self: testSelf, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(1), Peers: []loginPeer{}}
	if err := observeAuroraHomes(ctx, disabled); err != nil {
		t.Fatalf("disabled with one peer: %v", err)
	}
	h := watchOf(t, ctx, f.home)
	if h.WatchMode != "net" || h.Removed == nil || !near(*h.Removed) || !h.ClockFrom.Equal(*h.Removed) || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("disabled with one peer: %+v %s", h, h.problem(time.Now()))
	}
	two := disabled
	two.PeerCount = peerCount(2)
	if err := observeAuroraHomes(ctx, two); !errors.Is(err, errWatchNoNet) {
		t.Fatalf("disabled with two peers: %v", err)
	}
}

// setPeersCache は edge の一覧の答えを覚えさせる（auroraLoginPeers が core に問い合わせない）。
func setPeersCache(t *testing.T, lp loginPeers) {
	t.Helper()
	peersCache.Lock()
	peersCache.at, peersCache.val = time.Now().Add(time.Hour), lp
	peersCache.Unlock()
	t.Cleanup(func() {
		peersCache.Lock()
		peersCache.at, peersCache.val = time.Time{}, loginPeers{}
		peersCache.Unlock()
	})
}

// PR #59 見直しのあとで 1：ただ 1 つの相手（ID 鯖＝ホーム）が落ちたまま edge のデータも失った（new_edge・相手 0）。
// 管理者が「見張りを始め直す」を押すと new_edge が解け、インターネットで見張り、7 日の数え始めは押した時刻になる。
// 管理者でない人・打ち直しの違う人・画面と違うノード ID・止まっていないときは断る。
func TestRescueWatchRestartByAdmin(t *testing.T) {
	ctx := testDB(t)
	aurora = auroraConfig{grace: 7 * 24 * time.Hour}
	setWatchStarted(t, ctx, 30*24*time.Hour)
	newFakeInternet(t)
	f := newAuroraAccount(t, ctx, randomNodeID(t), "restart@ID")
	t.Cleanup(func() { f.exec("UPDATE auth_aurora_watch SET edge_self = NULL, fail_reason = NULL WHERE id = 1") })
	adminID := uuid.New()
	hash, _ := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	f.exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'admin', $2, $3, 'local', TRUE)`,
		adminID, randomLoginID(t, "admin"), string(hash))
	pw := "admin-password"

	// 前の edge でホームを見張っていた。ホームは 30 日前に落ち、そのまま
	observe(t, ctx, loginPeers{Quarantined: held(), PeerCount: peerCount(1), Peers: []loginPeer{{NodeID: f.home, Online: false}}})
	f.exec("INSERT INTO auth_aurora_home_status (node_id, last_ok_at) VALUES ($1, now() - interval '30 days') ON CONFLICT (node_id) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at", f.home)
	// 止まっていないときは押せない
	fresh := randomNodeID(t)
	lost := loginPeers{Self: fresh, Quarantined: held(), NetOK: netNo(), PeerCount: peerCount(0)}
	setPeersCache(t, lost)
	if w := callH(adminAuroraWatchRestartHandler, adminID, map[string]string{"node_id": fresh, "admin_password": pw}); w.Code != 409 {
		t.Fatalf("not stopped: %d %s", w.Code, w.Body)
	}
	// edge のデータを失って空から起きた：new_edge で止まる
	err := observeAuroraHomes(ctx, lost)
	if !errors.Is(err, errWatchNewEdge) {
		t.Fatalf("lost edge: %v", err)
	}
	f.exec("UPDATE auth_aurora_watch SET fail_reason = 'new_edge', last_seen_at = now() - interval '2 days' WHERE id = 1")
	// 画面の一覧に今と前のノード ID が出る
	w := callAs(adminAuroraAccountsHandler, adminID, uuid.Nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"watch_new_edge":{`) || !strings.Contains(w.Body.String(), fresh) || !strings.Contains(w.Body.String(), testSelf) {
		t.Fatalf("accounts must show watch_new_edge: %d %s", w.Code, w.Body)
	}

	// 管理者でない人は呼べない（ホームのアカウント本人でも）
	if w := callH(adminAuroraWatchRestartHandler, f.userID, map[string]string{"node_id": fresh, "admin_password": pw}); w.Code != 403 {
		t.Fatalf("non-admin: %d %s", w.Code, w.Body)
	}
	// 打ち直しが違う・画面と違うノード ID
	if w := callH(adminAuroraWatchRestartHandler, adminID, map[string]string{"node_id": fresh, "admin_password": "wrong"}); w.Code == 200 {
		t.Fatalf("wrong password: %d", w.Code)
	}
	if w := callH(adminAuroraWatchRestartHandler, adminID, map[string]string{"node_id": randomNodeID(t), "admin_password": pw}); w.Code != 409 {
		t.Fatalf("other node id: %d %s", w.Code, w.Body)
	}
	if h := watchOf(t, ctx, f.home); h.FailReason != "new_edge" || h.Removed != nil {
		t.Fatalf("refused calls changed the watch: %+v", h)
	}

	// 押す
	pressed := time.Now()
	w = callH(adminAuroraWatchRestartHandler, adminID, map[string]string{"node_id": fresh, "admin_password": pw})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"watching":true`) || !strings.Contains(w.Body.String(), `"watch_mode":"net"`) {
		t.Fatalf("restart: %d %s", w.Code, w.Body)
	}
	h := watchOf(t, ctx, f.home)
	if h.FailReason != "" || h.WatchMode != "net" || h.watchStale(time.Now()) || h.Removed == nil || h.Resumed == nil ||
		h.Removed.Sub(pressed).Abs() > 10*time.Second || h.Resumed.Sub(pressed).Abs() > 10*time.Second ||
		h.ClockFrom.Sub(pressed).Abs() > 10*time.Second || h.problem(time.Now()) != "home_recent" {
		t.Fatalf("after restart: %+v %s", h, h.problem(time.Now()))
	}
	var self *string
	if err := dbAuth.QueryRow(ctx, "SELECT edge_self FROM auth_aurora_watch WHERE id = 1").Scan(&self); err != nil || self == nil || *self != fresh {
		t.Fatalf("edge_self: %v %v", self, err)
	}
	// そのあとの見回りも new_edge にならない。押した時刻から 7 日たてば救済できる
	if err := observeAuroraHomes(ctx, lost); err != nil {
		t.Fatalf("next watch: %v", err)
	}
	f.exec("UPDATE auth_aurora_watch SET resumed_at = resumed_at - interval '8 days' WHERE id = 1")
	f.exec("UPDATE auth_aurora_home_status SET removed_at = removed_at - interval '8 days' WHERE node_id = $1", f.home)
	if p := watchOf(t, ctx, f.home).problem(time.Now()); p != "" {
		t.Fatalf("8 days after the restart: %s", p)
	}
	// もう止まっていないので、もう一度は押せない
	if w := callH(adminAuroraWatchRestartHandler, adminID, map[string]string{"node_id": fresh, "admin_password": pw}); w.Code != 409 {
		t.Fatalf("second restart: %d", w.Code)
	}
}
