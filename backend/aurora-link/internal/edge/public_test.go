package edge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// 自動公開モード（Docs/AuroraLink.md 4.14）の試験。

func newID(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func cardOf(t *testing.T, id *identity.Identity, name string, eps []string, at time.Time) string {
	t.Helper()
	c, err := invite.CreateCard(id, name, eps, at)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func setPublic(t *testing.T, tn *testNode, on bool) {
	t.Helper()
	resp, body := tn.call("PUT", "/internal/v1/settings", fmt.Sprintf(`{"public_mode":%v}`, on), testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("settings public_mode=%v: %d %s", on, resp.StatusCode, body)
	}
}

func (tn *testNode) ownCard() string {
	tn.t.Helper()
	c, err := tn.n.ownCard(tn.st.Snapshot())
	if err != nil {
		tn.t.Fatal(err)
	}
	return c
}

// knock は tn の扉（tunnel に置かれた関数）に src から card を送る。
func (tn *testNode) knock(src string, card string) string {
	tn.t.Helper()
	fn := tn.tun.doorFn()
	if fn == nil {
		tn.t.Fatal("door is closed")
	}
	return string(fn(context.Background(), netip.MustParseAddrPort(src), card))
}

// doorTo は from の扉への依頼を to の扉に届ける（送信元は src）。
func doorTo(from, to *testNode, src string) {
	from.n.doorDial = func(ctx context.Context, ep string, body []byte) ([]byte, error) {
		fn := to.tun.doorFn()
		if fn == nil {
			return nil, tcpbind.ErrDoorClosed
		}
		reply := fn(ctx, netip.MustParseAddrPort(src), string(body[len(tcpbind.DoorRequestPrefix):]))
		if reply == nil {
			return nil, tcpbind.ErrDoorClosed
		}
		return reply, nil
	}
}

// markOnline は tn から見て id をオンライン（ハンドシェイクと心拍が今）にし、remote_public を置く。
func (tn *testNode) markOnline(id *identity.Identity, public bool) {
	now := tn.clock.Now()
	tn.tun.mu.Lock()
	tn.tun.stats = slices.DeleteFunc(tn.tun.stats, func(s tunnel.PeerStats) bool { return s.PublicKey == id.WGPub })
	tn.tun.stats = append(tn.tun.stats, tunnel.PeerStats{PublicKey: id.WGPub, LastHandshake: now})
	tn.tun.mu.Unlock()
	tn.n.mu.Lock()
	r := tn.n.rtLocked(id.NodeID)
	r.lastHBRecv = now
	r.remotePublic = public
	tn.n.mu.Unlock()
}

func autoRecord(id *identity.Identity, name string, verified bool, addedAt int64) store.Peer {
	p := peerRecord(id, name)
	p.Origin = store.OriginPublic
	p.AddedAt = addedAt
	if verified {
		p.VerifiedAt = 1
	}
	return p
}

// fillAuto は検証済みの自動の相手を n 件足す。
func (tn *testNode) fillAuto(n int) []*identity.Identity {
	var ids []*identity.Identity
	for i := 0; i < n; i++ {
		id := newID(tn.t)
		ids = append(ids, id)
		tn.addPeer(autoRecord(id, fmt.Sprintf("auto%d", i), true, tn.clock.Now().Unix()))
	}
	return ids
}

func errorOf(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

func TestPublicDoorOpensOnlyWhenPublicEnabledAndNotIsolated(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	if b.tun.doorFn() != nil {
		t.Fatal("door open while public mode is off")
	}
	setPublic(t, b, true)
	if b.tun.doorFn() == nil {
		t.Fatal("door closed after public mode on")
	}
	var st Status
	_, body := b.call("GET", "/internal/v1/status", "", testKey)
	if err := json.Unmarshal(body, &st); err != nil || !st.Public.Enabled || !st.Settings.PublicMode || st.Public.MaxPeers != 32 {
		t.Fatalf("status public %+v settings %+v (%v)", st.Public, st.Settings, err)
	}
	door := b.tun.doorFn()
	// 全体を無効 → 閉じる。扉が閉じたあとに届いた依頼には答えない
	resp, _ := b.call("PUT", "/internal/v1/settings", `{"enabled":false}`, testKey)
	if resp.StatusCode != 200 || b.tun.doorFn() != nil {
		t.Fatalf("door after disable: %d %v", resp.StatusCode, b.tun.doorFn() != nil)
	}
	if r := door(context.Background(), netip.MustParseAddrPort("203.0.113.1:1"), cardOf(t, newID(t), "x", nil, b.clock.Now())); r != nil {
		t.Fatalf("closed door answered %q", r)
	}
	b.call("PUT", "/internal/v1/settings", `{"enabled":true}`, testKey)
	if b.tun.doorFn() == nil {
		t.Fatal("door not reopened")
	}
	// 孤立 → 閉じる
	b.n.selfIsolate("test", "admin")
	if b.tun.doorFn() != nil {
		t.Fatal("door open while isolated")
	}
	_, body = b.call("GET", "/internal/v1/status", "", testKey)
	_ = json.Unmarshal(body, &st)
	if st.Public.Enabled {
		t.Fatal("status says public enabled while isolated")
	}
	// 知らない項目はこれまでどおり断る
	resp, _ = b.call("PUT", "/internal/v1/settings", `{"public_mode":true,"bogus":1}`, testKey)
	if resp.StatusCode != 400 {
		t.Fatalf("unknown field: %d", resp.StatusCode)
	}
}

func TestPublicDoorOrderAndRefusals(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", endpoints: []string{"tcp://198.51.100.2:7443"}})
	setPublic(t, b, true)
	now := b.clock.Now()
	own := b.ownCard()
	accept := "AURA" + own
	src := "203.0.113.7:40000"

	// 1. 読めない・自分のカード・招待コード → invalid
	inv, err := invite.Create(newID(t), "x", nil, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"garbage", own, inv, cardOf(t, newID(t), "old", nil, now.Add(-25*time.Hour))} {
		if r := b.knock(src, c); r != "AURNinvalid" {
			t.Fatalf("card %.20q: %q", c, r)
		}
	}
	// 2. ブロックの一覧・隔離中・無効 → refused
	blocked, quar, dis := newID(t), newID(t), newID(t)
	if err := b.st.Update(func(s *store.State) error { s.Block(blocked.NodeID, "x", 1); return nil }); err != nil {
		t.Fatal(err)
	}
	qp := peerRecord(quar, "Q")
	qp.Quarantined, qp.QuarantinedAt = true, 1
	b.addPeer(qp)
	dp := peerRecord(dis, "D")
	dp.Enabled = false
	b.addPeer(dp)
	for _, id := range []*identity.Identity{blocked, quar, dis} {
		if r := b.knock(src, cardOf(t, id, "x", nil, now)); r != "AURNrefused" {
			t.Fatalf("%s: %q", id.NodeID, r)
		}
	}
	// 3. 登録済みで有効 → 何も変えずにこちらのカード
	reg := newID(t)
	b.addPeer(peerRecord(reg, "R", "udp://192.0.2.9:51820"))
	if r := b.knock(src, cardOf(t, reg, "renamed", []string{"tcp://203.0.113.7:1"}, now)); r != accept {
		t.Fatalf("registered: %q", r)
	}
	if p := b.peer(reg.NodeID); p.Name != "R" || p.IsPublic() || len(p.Endpoints) != 1 {
		t.Fatalf("registered peer changed: %+v", p)
	}
	// 6. 招待と同じ確かめ（こちらの WireGuard の鍵を載せたカード）→ refused
	evil := newID(t)
	evil.WGPub = b.id.WGPub
	if r := b.knock(src, cardOf(t, evil, "evil", nil, now)); r != "AURNrefused" {
		t.Fatalf("own wg key: %q", r)
	}
	// 5・7. 新しい相手：接続先は送信元の IP と同じものだけ
	nw := newID(t)
	card := cardOf(t, nw, "New", []string{"tcp://203.0.113.7:7443", "udp://203.0.113.7:51820", "tcp://198.51.100.9:7443", "tcp://new.example:7443"}, now)
	if r := b.knock(src, card); r != accept {
		t.Fatalf("new: %q", r)
	}
	p := b.peer(nw.NodeID)
	if !p.IsPublic() || p.IntroducedBy != "" || !p.Enabled || !p.AllowView || !p.AllowShare || p.AllowAppsView || p.AllowAppsShare ||
		strings.Join(p.Endpoints, ",") != "tcp://203.0.113.7:7443,udp://203.0.113.7:51820" || p.Name != "New" {
		t.Fatalf("new peer %+v", p)
	}
	if !b.fmon.has(nw.NodeID, monitor.KindPublicAdded) {
		t.Fatal("no public_added event")
	}
	eventually(t, "new peer on wireguard", func() bool { return slices.Contains(b.tun.peerIPs(), nw.TunnelIP) })
	// もう一度来ても同じ（登録済み）
	if r := b.knock(src, card); r != accept {
		t.Fatalf("again: %q", r)
	}
	// 送信元が違えば接続先なし（相手からつないでくるのを待つ）
	nw2 := newID(t)
	if r := b.knock("192.0.2.50:1", cardOf(t, nw2, "N2", []string{"tcp://203.0.113.7:7443", "tcp://new2.example:1"}, now)); r != accept {
		t.Fatalf("new2: %q", r)
	}
	if eps := b.peer(nw2.NodeID).Endpoints; len(eps) != 0 {
		t.Fatalf("endpoints not filtered: %v", eps)
	}
	// ループバックの送信元（AURORA_ALLOW_LOOPBACK_ENDPOINTS なし）は、送れない接続先なので落とす（断らない）
	nw3 := newID(t)
	if r := b.knock("127.0.0.1:1", cardOf(t, nw3, "N3", []string{"tcp://127.0.0.1:7443"}, now)); r != accept {
		t.Fatalf("loopback: %q", r)
	}
	if eps := b.peer(nw3.NodeID).Endpoints; len(eps) != 0 {
		t.Fatalf("loopback endpoint kept: %v", eps)
	}
	// 期限が切れた ctx では答えず、保存もしない
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	late := newID(t)
	if r := b.tun.doorFn()(ctx, netip.MustParseAddrPort(src), cardOf(t, late, "late", nil, now)); r != nil {
		t.Fatalf("answered after ctx: %q", r)
	}
	if _, ok := b.st.Peer(late.NodeID); ok {
		t.Fatal("saved after ctx ended")
	}
}

func TestPublicDoorSlotsAndEviction(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	setPublic(t, b, true)
	b.clock.Advance(30 * time.Minute) // 扉を開けてから 10 分を過ぎた
	now := b.clock.Now()
	src := "203.0.113.7:1"
	ids := b.fillAuto(MaxPublicPeers)
	if r := b.knock(src, cardOf(t, newID(t), "x", nil, now)); r != "AURNfull" {
		t.Fatalf("full: %q", r)
	}
	// 一度もつながっていない・10 分を過ぎた自動の相手は、古いものから追い出す
	b.updatePeer(ids[3].NodeID, func(p *store.Peer) {
		p.VerifiedAt, p.AddedAt, p.IntroducedBy = 0, now.Add(-11*time.Minute).Unix(), ids[9].NodeID
	})
	b.updatePeer(ids[5].NodeID, func(p *store.Peer) { p.VerifiedAt = 0; p.AddedAt = now.Add(-20 * time.Minute).Unix() })
	b.updatePeer(ids[7].NodeID, func(p *store.Peer) { p.VerifiedAt = 0; p.AddedAt = now.Add(-5 * time.Minute).Unix() }) // まだ 10 分たたない
	x := newID(t)
	if r := b.knock(src, cardOf(t, x, "x", nil, now)); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("evict: %q", r)
	}
	if _, ok := b.st.Peer(ids[5].NodeID); ok {
		t.Fatal("oldest stale peer not evicted")
	}
	if _, ok := b.st.Peer(ids[3].NodeID); !ok {
		t.Fatal("evicted more than one")
	}
	// 扉で足した相手（introduced_by なし）は「最近消した」に覚えない（カードを扉に送り直されて紹介を止められないように）
	if !b.fmon.has(ids[5].NodeID, monitor.KindPublicPruned) || b.n.recentlyPruned(ids[5].NodeID, now) || blockedIn(b, ids[5].NodeID) {
		t.Fatal("door-added eviction recorded wrongly")
	}
	// 隔離中の自動の相手も枠に数え、先に追い出す（ブロックの一覧に入れる。理由は隔離の理由）
	b.updatePeer(ids[0].NodeID, func(p *store.Peer) {
		p.Quarantined, p.QuarantinedAt, p.QuarantineReason = true, now.Unix(), "相手が孤立化：x"
	})
	if r := b.knock(src, cardOf(t, newID(t), "y", nil, now)); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("quarantined not evicted: %q", r)
	}
	if _, ok := b.st.Peer(ids[0].NodeID); ok || !blockedIn(b, ids[0].NodeID) {
		t.Fatal("quarantined auto peer not evicted and blocked")
	}
	for _, bl := range b.st.Snapshot().PublicBlocked {
		if bl.NodeID == ids[0].NodeID && bl.Reason != "相手が孤立化：x" {
			t.Fatalf("block reason %q", bl.Reason)
		}
	}
	if _, ok := b.st.Peer(ids[3].NodeID); !ok {
		t.Fatal("unverified evicted before the quarantined one")
	}
	// 次は一度もつながっていない紹介の相手（覚える）
	if r := b.knock(src, cardOf(t, newID(t), "z", nil, now)); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("evict 2: %q", r)
	}
	if _, ok := b.st.Peer(ids[3].NodeID); ok || !b.n.recentlyPruned(ids[3].NodeID, now) {
		t.Fatal("introduced stale peer not evicted / remembered")
	}
	if r := b.knock(src, cardOf(t, newID(t), "w", nil, now)); r != "AURNfull" {
		t.Fatalf("full again: %q", r)
	}
	if got := countPublic(ptr(b.st.Snapshot())); got != MaxPublicPeers {
		t.Fatalf("auto peers %d", got)
	}
	// 相手の合計（MaxPeers）が埋まっても full
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	setPublic(t, c, true)
	for len(c.st.Snapshot().Peers) < MaxPeers {
		c.addPeer(peerRecord(newID(t), "inv"))
	}
	if r := c.knock(src, cardOf(t, newID(t), "z", nil, c.clock.Now())); r != "AURNfull" {
		t.Fatalf("max peers: %q", r)
	}
}

func ptr[T any](v T) *T { return &v }

// 鍵を替えて扉から入り、自分で「孤立した」と知らせて隔離させるのを繰り返しても、自動の相手は 32 を超えず、
// 招待の相手の枠（と正しい自動の相手）は残る（4.14.3 の 4）。
func TestPublicQuarantinedAutoPeersCannotExhaustSlots(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	setPublic(t, b, true)
	now := b.clock.Now()
	src := "203.0.113.7:1"
	var qs []*identity.Identity
	for i := 0; i < MaxPublicPeers; i++ {
		id := newID(t)
		if r := b.knock(src, cardOf(t, id, "evil", nil, now)); !strings.HasPrefix(r, "AURA") {
			t.Fatalf("knock %d: %q", i, r)
		}
		b.n.quarantine(id.NodeID, reasonPeerIsolatingPrefix+"x", kindIsolating, false)
		qs = append(qs, id)
		b.clock.Advance(time.Second)
	}
	// 33 件目：隔離中のいちばん古いものを追い出して入る
	honest := newID(t)
	if r := b.knock(src, cardOf(t, honest, "honest", nil, b.clock.Now())); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("honest peer: %q", r)
	}
	snap := b.st.Snapshot()
	if countPublic(&snap) != MaxPublicPeers || len(snap.Peers) != MaxPublicPeers || !snap.IsBlocked(qs[0].NodeID) {
		t.Fatalf("auto %d total %d blocked %v", countPublic(&snap), len(snap.Peers), snap.IsBlocked(qs[0].NodeID))
	}
	var st Status
	_, body := b.call("GET", "/internal/v1/status", "", testKey)
	if err := json.Unmarshal(body, &st); err != nil || st.Public.Peers != MaxPublicPeers {
		t.Fatalf("status public peers %d (%v)", st.Public.Peers, err)
	}
	// 招待の相手は残りの 32 を使える
	for i := 0; i < MaxPeers-MaxPublicPeers; i++ {
		code, err := invite.Create(newID(t), "inv", nil, time.Hour, b.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+code+`"}`, testKey); resp.StatusCode != 200 {
			t.Fatalf("invite %d: %d %s", i, resp.StatusCode, body)
		}
	}
}

// 相手の合計が埋まっていても、招待の相手は自動の相手を追い出して足す：隔離中（ブロックする）→ 一度もつながって
// いない → 最後にオンラインだったのが古い順。自動の相手がいなければ too many peers。
func TestInviteAddEvictsAutoPeers(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	setPublic(t, b, true)
	now := b.clock.Now()
	ids := b.fillAuto(MaxPublicPeers)
	for _, id := range ids {
		b.markOnline(id, true)
	}
	for len(b.st.Snapshot().Peers) < MaxPeers {
		b.addPeer(peerRecord(newID(t), "inv"))
	}
	b.updatePeer(ids[10].NodeID, func(p *store.Peer) {
		p.Quarantined, p.QuarantinedAt, p.QuarantineReason = true, now.Unix(), "点数 100（traversal）"
	})
	b.updatePeer(ids[20].NodeID, func(p *store.Peer) { p.VerifiedAt = 0; p.AddedAt = now.Unix() })
	b.n.mu.Lock()
	b.n.rtLocked(ids[30].NodeID).lastHBRecv = now.Add(-time.Hour)
	b.n.mu.Unlock()
	add := func() (int, []byte) {
		t.Helper()
		code, err := invite.Create(newID(t), "inv", nil, time.Hour, now)
		if err != nil {
			t.Fatal(err)
		}
		resp, body := b.call("POST", "/internal/v1/peers", `{"invite":"`+code+`"}`, testKey)
		return resp.StatusCode, body
	}
	has := func(id *identity.Identity) bool { _, ok := b.st.Peer(id.NodeID); return ok }
	for i, want := range []*identity.Identity{ids[10], ids[20], ids[30]} {
		if code, body := add(); code != 200 {
			t.Fatalf("invite %d: %d %s", i, code, body)
		}
		if has(want) || len(b.st.Snapshot().Peers) != MaxPeers || !b.fmon.has(want.NodeID, monitor.KindPublicPruned) {
			t.Fatalf("eviction %d: %s still there", i, want.NodeID)
		}
		for _, other := range []*identity.Identity{ids[10], ids[20], ids[30]}[i+1:] {
			if !has(other) {
				t.Fatalf("eviction %d: evicted %s too early", i, other.NodeID)
			}
		}
	}
	snap := b.st.Snapshot()
	if !snap.IsBlocked(ids[10].NodeID) || snap.IsBlocked(ids[20].NodeID) || snap.IsBlocked(ids[30].NodeID) {
		t.Fatalf("blocked %+v", snap.PublicBlocked)
	}
	// 自動の相手がいなければ断る
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	for len(c.st.Snapshot().Peers) < MaxPeers {
		c.addPeer(peerRecord(newID(t), "inv"))
	}
	code, err := invite.Create(newID(t), "inv", nil, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp, body := c.call("POST", "/internal/v1/peers", `{"invite":"`+code+`"}`, testKey); resp.StatusCode != 400 || errorOf(body) != "too many peers" {
		t.Fatalf("all invite peers: %d %s", resp.StatusCode, body)
	}
}

// 他人の WireGuard の鍵を載せたカードで先に登録されても、本物が来れば一度もつながっていない偽物と入れ替わる。
// つながった（verified_at あり）相手・招待の相手との重なりは今までどおり断る。
func TestPublicWGKeySquatterReplaced(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	setPublic(t, b, true)
	now := b.clock.Now()
	src := "203.0.113.7:1"
	victim := newID(t)
	squatter := newID(t)
	squatter.WGPub = victim.WGPub
	if r := b.knock(src, cardOf(t, squatter, "squatter", nil, now)); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("squatter: %q", r)
	}
	if r := b.knock(src, cardOf(t, victim, "victim", nil, now)); !strings.HasPrefix(r, "AURA") {
		t.Fatalf("victim: %q", r)
	}
	if _, ok := b.st.Peer(squatter.NodeID); ok {
		t.Fatal("squatter not replaced")
	}
	if _, ok := b.st.Peer(victim.NodeID); !ok {
		t.Fatal("victim not added")
	}
	if !b.fmon.has(squatter.NodeID, monitor.KindPublicPruned) || blockedIn(b, squatter.NodeID) || b.n.recentlyPruned(squatter.NodeID, now) {
		t.Fatal("replacement not recorded / squatter blocked or remembered")
	}
	// 本物がつながったあとは入れ替わらない
	b.updatePeer(victim.NodeID, func(p *store.Peer) { p.VerifiedAt = now.Unix() })
	sq2 := newID(t)
	sq2.WGPub = victim.WGPub
	if r := b.knock(src, cardOf(t, sq2, "sq2", nil, now)); r != "AURNrefused" {
		t.Fatalf("verified collision: %q", r)
	}
	// 招待の相手（一度もつながっていなくても）とも入れ替わらない
	inv := newID(t)
	ip := peerRecord(inv, "inv")
	ip.VerifiedAt = 0
	b.addPeer(ip)
	sq3 := newID(t)
	sq3.WGPub = inv.WGPub
	if r := b.knock(src, cardOf(t, sq3, "sq3", nil, now)); r != "AURNrefused" {
		t.Fatalf("invite collision: %q", r)
	}
	if _, ok := b.st.Peer(inv.NodeID); !ok {
		t.Fatal("invite peer replaced")
	}
}

// 公開モードを OFF にした・孤立したあとは、扉・紹介の途中の依頼も足さない（保存の中で確かめる）。
func TestPublicAddAfterCloseRefused(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	setPublic(t, b, true)
	mk := func() store.Peer {
		inv, err := invite.ParseCard(cardOf(t, newID(t), "late", nil, b.clock.Now()), b.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		p, err := b.n.peerFromInvite(inv.NodeID, inv.Name, inv.EdPub, inv.WGPub, nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	setPublic(t, b, false)
	p := mk()
	if res, _ := b.n.addPublicPeer(context.Background(), p, "", false); res != addClosed {
		t.Fatalf("after off: %d", res)
	}
	if _, ok := b.st.Peer(p.NodeID); ok {
		t.Fatal("added after off")
	}
	setPublic(t, b, true)
	b.n.selfIsolate("test", "admin")
	p = mk()
	if res, _ := b.n.addPublicPeer(context.Background(), p, "x", false); res != addClosed {
		t.Fatalf("while isolated: %d", res)
	}
	if _, ok := b.st.Peer(p.NodeID); ok {
		t.Fatal("added while isolated")
	}
}

// 公開モードを OFF にしていたあいだは掃除の時間に数えない（ON に戻してすぐ消さない）。
func TestPublicPruningIgnoresClosedTime(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	setPublic(t, a, true)
	off, unv := newID(t), newID(t)
	a.addPeer(autoRecord(off, "off", true, 1))
	u := autoRecord(unv, "unv", false, a.clock.Now().Unix())
	u.IntroducedBy = off.NodeID
	a.addPeer(u)
	a.markOnline(off, true)
	a.n.maintain()
	setPublic(t, a, false)
	a.clock.Advance(48 * time.Hour)
	a.n.maintain()
	setPublic(t, a, true)
	a.n.maintain()
	has := func(id *identity.Identity) bool { _, ok := a.st.Peer(id.NodeID); return ok }
	if !has(off) || !has(unv) {
		t.Fatalf("pruned right after public mode on again: off=%v unv=%v", has(off), has(unv))
	}
	// 追い出しも同じ：開けてから 10 分たたない一度もつながっていない相手は追い出さない
	a.fillAuto(MaxPublicPeers - 2)
	if r := a.knock("203.0.113.7:1", cardOf(t, newID(t), "x", nil, a.clock.Now())); r != "AURNfull" {
		t.Fatalf("evicted right after public mode on again: %q", r)
	}
	a.clock.Advance(11 * time.Minute)
	a.n.maintain()
	if has(unv) || !has(off) {
		t.Fatalf("after 11 min: off=%v unv=%v", has(off), has(unv))
	}
	a.clock.Advance(24 * time.Hour)
	a.n.maintain()
	if has(off) {
		t.Fatal("offline auto peer not pruned 24h after reopening")
	}
}

func TestPublicJoinAPI(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", endpoints: []string{"tcp://198.51.100.1:7443"}})
	b := newTestNode(t, fn, nodeOpt{name: "B", endpoints: []string{"tcp://198.51.100.2:7443", "tcp://b.example:7443", "tcp://127.0.0.1:9"}})
	join := func(ep string) (int, []byte) {
		resp, body := a.call("POST", "/internal/v1/public/join", `{"endpoint":"`+ep+`"}`, testKey)
		return resp.StatusCode, body
	}
	expect := func(ep string, code int, msg string) {
		t.Helper()
		got, body := join(ep)
		if got != code || errorOf(body) != msg {
			t.Fatalf("join %s: %d %s (want %d %q)", ep, got, body, code, msg)
		}
	}
	doorTo(a, b, "198.51.100.1:40000")
	expect("tcp://198.51.100.2:7443", 409, "public mode is off")
	setPublic(t, a, true)
	// 相手が公開モードでない（扉が無い）→ 何も返らない
	expect("tcp://198.51.100.2:7443", 502, "no answer (the peer may not be in public mode)")
	for _, ep := range []string{"udp://198.51.100.2:51820", "198.51.100.2:7443", "tcp://127.0.0.1:7443", "tcp://169.254.169.254:80", "tcp://bad host:1", "tcp://x"} {
		expect(ep, 400, "invalid endpoint")
	}
	resp, _ := a.call("POST", "/internal/v1/public/join", `{"endpoint":"tcp://198.51.100.2:7443","x":1}`, testKey)
	if resp.StatusCode != 400 {
		t.Fatalf("unknown field: %d", resp.StatusCode)
	}
	setPublic(t, b, true)
	code, body := join("tcp://198.51.100.2:7443")
	if code != 200 {
		t.Fatalf("join: %d %s", code, body)
	}
	var ps PeerStatus
	if err := json.Unmarshal(body, &ps); err != nil || ps.NodeID != b.id.NodeID || ps.Origin != "public" || ps.IntroducedBy != "" {
		t.Fatalf("peer status %+v %v", ps, err)
	}
	// 接続先はつないだ接続先を先頭に、カードのもの（形と決まりを通るもの）
	if eps := strings.Join(a.peer(b.id.NodeID).Endpoints, ","); eps != "tcp://198.51.100.2:7443,tcp://b.example:7443" {
		t.Fatalf("a's endpoints for b: %s", eps)
	}
	// B の側：A を自動の相手として、送信元の IP の接続先だけで
	if p := b.peer(a.id.NodeID); !p.IsPublic() || strings.Join(p.Endpoints, ",") != "tcp://198.51.100.1:7443" {
		t.Fatalf("b's record of a: %+v", p)
	}
	if !a.fmon.has(b.id.NodeID, monitor.KindPublicAdded) || !b.fmon.has(a.id.NodeID, monitor.KindPublicAdded) {
		t.Fatal("public_added missing")
	}
	// 両方が互いを載せたのでトンネルの中で話せる
	eventually(t, "b has a on wireguard", func() bool { return slices.Contains(b.tun.peerIPs(), a.id.TunnelIP) })
	resp, body = a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/hello", "", testKey)
	var h protocol.Hello
	_ = json.Unmarshal(body, &h)
	if resp.StatusCode != 200 || !h.Public || !a.n.remotePublic(b.id.NodeID) {
		t.Fatalf("hello: %d %+v", resp.StatusCode, h)
	}
	// 登録済み → 200（変えない）。扉には先に聞く
	knocks := 0
	inner := a.n.doorDial
	a.n.doorDial = func(ctx context.Context, ep string, body []byte) ([]byte, error) {
		knocks++
		return inner(ctx, ep, body)
	}
	code, _ = join("tcp://198.51.100.2:7443")
	if code != 200 || knocks != 1 || len(a.peer(b.id.NodeID).Endpoints) != 2 {
		t.Fatalf("again: %d knocks=%d", code, knocks)
	}
	// 相手の答えの形
	reply := func(r []byte, err error) {
		a.n.doorDial = func(context.Context, string, []byte) ([]byte, error) { return r, err }
	}
	for _, tc := range []struct {
		r    []byte
		err  error
		code int
		msg  string
	}{
		{nil, tcpbind.ErrDoorTimeout, 502, msgNoAnswer},
		{nil, tcpbind.ErrDoorBadReply, 502, msgNoAnswer},
		{nil, tcpbind.ErrDestinationNotAllowed, 400, "invalid endpoint"},
		{[]byte("AURNfull"), nil, 409, "peer refused: full"},
		{[]byte("AURNbusy"), nil, 409, "peer refused: busy"},
		{[]byte("AURN<script>"), nil, 409, "peer refused: refused"},
		{[]byte("AURAgarbage"), nil, 502, "invalid card"},
		{[]byte("AURA" + a.ownCard()), nil, 502, "invalid card"},
		{[]byte("HTTP/1.1 200"), nil, 502, msgNoAnswer},
	} {
		reply(tc.r, tc.err)
		expect("tcp://198.51.100.2:7443", tc.code, tc.msg)
	}
	// 枠が空かない → 409
	a.fillAuto(MaxPublicPeers - 1)
	reply([]byte("AURA"+cardOf(t, newID(t), "full", nil, a.clock.Now())), nil)
	expect("tcp://198.51.100.3:7443", 409, "too many public peers")
	// 孤立中・全体が無効
	a.call("PUT", "/internal/v1/settings", `{"enabled":false}`, testKey)
	expect("tcp://198.51.100.3:7443", 503, "disabled")
	a.call("PUT", "/internal/v1/settings", `{"enabled":true}`, testKey)
	a.n.selfIsolate("x", "admin")
	expect("tcp://198.51.100.3:7443", 503, "isolated")
}

func TestPublicBlockList(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", endpoints: []string{"tcp://198.51.100.1:7443"}})
	b := newTestNode(t, fn, nodeOpt{name: "B", endpoints: []string{"tcp://198.51.100.2:7443"}, seeds: []string{"tcp://198.51.100.1:7443"}})
	setPublic(t, a, true)
	setPublic(t, b, true)
	doorTo(a, b, "198.51.100.1:1")
	doorTo(b, a, "198.51.100.2:1")
	if code, body := a.call("POST", "/internal/v1/public/join", `{"endpoint":"tcp://198.51.100.2:7443"}`, testKey); code.StatusCode != 200 {
		t.Fatalf("join: %s", body)
	}
	// B が自動の相手 A を消す → ブロックの一覧に入り、扉は refused
	resp, _ := b.call("DELETE", "/internal/v1/peers/"+a.id.NodeID, "", testKey)
	if resp.StatusCode != 204 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	snap := b.st.Snapshot()
	if len(snap.PublicBlocked) != 1 || snap.PublicBlocked[0].NodeID != a.id.NodeID || snap.PublicBlocked[0].Reason != "管理者が削除" {
		t.Fatalf("blocked %+v", snap.PublicBlocked)
	}
	var st Status
	_, body := b.call("GET", "/internal/v1/status", "", testKey)
	_ = json.Unmarshal(body, &st)
	if len(st.Public.Blocked) != 1 || st.Public.Blocked[0].NodeIDDisplay != identity.FormatNodeID(a.id.NodeID) {
		t.Fatalf("status blocked %+v", st.Public.Blocked)
	}
	if r := b.knock("198.51.100.1:1", a.ownCard()); r != "AURNrefused" {
		t.Fatalf("blocked door: %q", r)
	}
	// 種は一覧にある鯖を足さない（管理者が消した鯖を足し直さない）
	b.n.runSeeds(context.Background())
	if _, ok := b.st.Peer(a.id.NodeID); ok {
		t.Fatal("seed re-added a blocked node")
	}
	// 管理者のアドレスで繋ぐは一覧から外して足す
	resp, body = b.call("POST", "/internal/v1/public/join", `{"endpoint":"tcp://198.51.100.1:7443"}`, testKey)
	if resp.StatusCode != 200 || blockedIn(b, a.id.NodeID) {
		t.Fatalf("explicit join: %d %s", resp.StatusCode, body)
	}
	// 招待の相手を消してもブロックしない
	inv := newID(t)
	b.addPeer(peerRecord(inv, "I"))
	b.call("DELETE", "/internal/v1/peers/"+inv.NodeID, "", testKey)
	if blockedIn(b, inv.NodeID) {
		t.Fatal("invite peer blocked on delete")
	}
	// DELETE public/blocked
	x := newID(t)
	if err := b.st.Update(func(s *store.State) error { s.Block(x.NodeID, "r", 1); return nil }); err != nil {
		t.Fatal(err)
	}
	if resp, body := b.call("DELETE", "/internal/v1/public/blocked/zzzz", "", testKey); resp.StatusCode != 400 {
		t.Fatalf("bad id: %d %s", resp.StatusCode, body)
	}
	if resp, _ := b.call("GET", "/internal/v1/public/blocked/"+x.NodeID, "", testKey); resp.StatusCode != 405 {
		t.Fatalf("GET blocked: %d", resp.StatusCode)
	}
	if resp, _ := b.call("DELETE", "/internal/v1/public/blocked/"+x.NodeID, "", testKey); resp.StatusCode != 204 {
		t.Fatalf("unblock: %d", resp.StatusCode)
	}
	if resp, _ := b.call("DELETE", "/internal/v1/public/blocked/"+x.NodeID, "", testKey); resp.StatusCode != 404 {
		t.Fatalf("unblock again: %d", resp.StatusCode)
	}
	// 招待で足すと一覧から外れる
	y := newID(t)
	if err := b.st.Update(func(s *store.State) error { s.Block(y.NodeID, "r", 1); return nil }); err != nil {
		t.Fatal(err)
	}
	code, err := invite.Create(y, "Y", nil, time.Hour, b.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	resp, body = b.call("POST", "/internal/v1/peers", `{"invite":"`+code+`"}`, testKey)
	if resp.StatusCode != 200 || blockedIn(b, y.NodeID) || b.peer(y.NodeID).Origin != "" {
		t.Fatalf("invite of blocked: %d %s", resp.StatusCode, body)
	}
}

func TestPublicSeeds(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", endpoints: []string{"tcp://198.51.100.1:7443"}, seeds: []string{"tcp://198.51.100.2:7443"}})
	b := newTestNode(t, fn, nodeOpt{name: "B", endpoints: []string{"tcp://198.51.100.2:7443"}})
	doorTo(a, b, "198.51.100.1:1")
	knocks := 0
	inner := a.n.doorDial
	a.n.doorDial = func(ctx context.Context, ep string, body []byte) ([]byte, error) {
		knocks++
		return inner(ctx, ep, body)
	}
	setPublic(t, b, true)
	// 公開モードが OFF なら何もしない
	a.n.runSeeds(context.Background())
	if knocks != 0 {
		t.Fatal("seeded while public mode off")
	}
	setPublic(t, a, true)
	a.n.runSeeds(context.Background())
	if p, ok := a.st.Peer(b.id.NodeID); !ok || !p.IsPublic() || knocks != 1 {
		t.Fatalf("seed not joined (knocks %d)", knocks)
	}
	// オンラインの自動の相手がいれば種へは行かない
	a.markOnline(b.id, true)
	a.n.runSeeds(context.Background())
	if knocks != 1 {
		t.Fatal("seeded while an auto peer is online")
	}
	// 掃除で最近消した鯖は種でも足し直さない（管理者のアドレスで繋ぐは足す）
	if err := a.st.Update(func(s *store.State) error {
		s.Peers = slices.DeleteFunc(s.Peers, func(p store.Peer) bool { return p.NodeID == b.id.NodeID })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.n.forgetPeer(b.id.NodeID)
	a.n.markPruned(b.id.NodeID, a.clock.Now())
	a.n.runSeeds(context.Background())
	if _, ok := a.st.Peer(b.id.NodeID); ok || knocks != 2 {
		t.Fatalf("recently pruned seed re-added (knocks %d)", knocks)
	}
	if resp, body := a.call("POST", "/internal/v1/public/join", `{"endpoint":"tcp://198.51.100.2:7443"}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("explicit join: %d %s", resp.StatusCode, body)
	}
	if _, ok := a.st.Peer(b.id.NodeID); !ok {
		t.Fatal("explicit join did not add a recently pruned node")
	}
}

func TestPublicModeOffRemovesAutoPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	setPublic(t, a, true)
	auto, inv := newID(t), newID(t)
	a.addPeer(autoRecord(auto, "auto", true, 1))
	a.addPeer(peerRecord(inv, "inv"))
	a.markOnline(auto, true)
	a.updatePeer(auto.NodeID, func(p *store.Peer) { p.AllowAppsView = true })
	a.n.setRemoteApps(auto.NodeID, true)
	if ips := a.tun.peerIPs(); !slices.Contains(ips, auto.TunnelIP) || !slices.Contains(ips, inv.TunnelIP) {
		t.Fatalf("on: %v", ips)
	}
	setPublic(t, a, false)
	if ips := a.tun.peerIPs(); slices.Contains(ips, auto.TunnelIP) || !slices.Contains(ips, inv.TunnelIP) {
		t.Fatalf("off: %v", ips)
	}
	if a.tun.doorFn() != nil {
		t.Fatal("door open after off")
	}
	snap := a.st.Snapshot()
	if _, ok := findPeer(snap, auto.NodeID); !ok || a.n.peerActive(snap, a.peer(auto.NodeID)) {
		t.Fatal("auto peer deleted or still active")
	}
	var st Status
	_, body := a.call("GET", "/internal/v1/status", "", testKey)
	_ = json.Unmarshal(body, &st)
	for _, p := range st.Peers {
		// OFF の自動の相手は active が偽（core は利用者に見せない）。remote_apps・remote_public も忘れる
		if p.NodeID == auto.NodeID && (p.Online || p.Active || p.Origin != "public" || p.RemotePublic || p.RemoteApps) {
			t.Fatalf("auto peer status %+v", p)
		}
		if p.NodeID == inv.NodeID && (p.Origin != "invite" || !p.Active) {
			t.Fatalf("invite peer status %+v", p)
		}
	}
	if a.n.appsViewable(snap, a.peer(auto.NodeID)) || a.n.remotePublic(auto.NodeID) {
		t.Fatal("apps viewable / remote public while public mode is off")
	}
	setPublic(t, a, true)
	if ips := a.tun.peerIPs(); !slices.Contains(ips, auto.TunnelIP) || a.tun.doorFn() == nil {
		t.Fatalf("on again: %v", ips)
	}
	if a.n.remoteApps(auto.NodeID) {
		t.Fatal("stale remote_apps after public mode on again")
	}
}

// 相手向けの public/peers（4.14.5）。
func TestPublicPeersEndpoint(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	now := b.clock.Now()
	get := func() (int, protocol.PublicPeers) {
		t.Helper()
		resp, err := a.n.peerGet(context.Background(), a.peer(b.id.NodeID), protocol.Route{Kind: protocol.KindPublicPeers}, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			return resp.StatusCode, protocol.PublicPeers{}
		}
		pp, err := protocol.DecodePublicPeers(body)
		if err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		return 200, pp
	}
	if code, _ := get(); code != 403 || b.fmon.Score(a.id.NodeID) != 0 {
		t.Fatalf("off: %d score %v", code, b.fmon.Score(a.id.NodeID))
	}
	setPublic(t, b, true)
	type pc struct {
		id     *identity.Identity
		card   string
		online bool
		public bool
		hbAgo  time.Duration
	}
	mk := func(name string, issued time.Time, online, public bool, hbAgo time.Duration, auto bool) pc {
		id := newID(t)
		c := cardOf(t, id, name, nil, issued)
		rec := peerRecord(id, name)
		if auto {
			rec = autoRecord(id, name, true, 1)
		}
		b.addPeer(rec)
		inv, err := invite.ParseCard(c, now)
		if err != nil {
			t.Fatal(err)
		}
		b.n.rememberCard(id.NodeID, c, inv)
		if online {
			b.markOnline(id, public)
			b.n.mu.Lock()
			b.n.rt[id.NodeID].lastHBRecv = now.Add(-hbAgo)
			b.n.mu.Unlock()
		}
		return pc{id: id, card: c}
	}
	c1 := mk("c1", now, true, true, 20*time.Second, true)
	c2 := mk("c2", now, true, true, 5*time.Second, false)                   // 招待の相手でも公開なら載せる
	mk("short", now.Add(-23*time.Hour-30*time.Minute), true, true, 0, true) // 期限まで 1 時間を切った
	mk("notpublic", now, true, false, 0, true)
	mk("offline", now, false, true, 0, true)
	q := mk("quar", now, true, true, 0, true)
	b.updatePeer(q.id.NodeID, func(p *store.Peer) { p.Quarantined = true })
	// 依頼してきた A も公開でカードがあるが、A には返さない
	aCard := a.ownCard()
	ai, _ := invite.ParseCard(aCard, now)
	b.n.rememberCard(a.id.NodeID, aCard, ai)
	b.markOnline(a.id, true)

	code, pp := get()
	if code != 200 || pp.Self != b.ownCard() {
		t.Fatalf("on: %d self=%v", code, pp.Self == b.ownCard())
	}
	if len(pp.Cards) != 2 || pp.Cards[0] != c2.card || pp.Cards[1] != c1.card {
		t.Fatalf("cards %d", len(pp.Cards))
	}
	// 回数の上限などは相手向けのほかの依頼と同じ（相手ごとの回数を超えたら 429）
	b.lim.setDeny(a.id.NodeID, true)
	if code, _ := get(); code != 429 {
		t.Fatalf("rate limited: %d", code)
	}
	b.lim.setDeny(a.id.NodeID, false)
	// 内部 API から public/peers を取り次がせるのは core の違反
	cv := a.trips[TripwireCoreViolation]
	before := cv.count()
	resp, _ := a.call("GET", "/internal/v1/fetch/"+b.id.NodeID+"/public/peers", "", testKey)
	if resp.StatusCode != 400 || cv.count() != before+1 {
		t.Fatalf("internal fetch of public/peers: %d (violations %d → %d)", resp.StatusCode, before, cv.count())
	}
}

// 紹介の回り（4.14.5）：正しい相手から。
func TestPublicExchangeAddsIntroducedPeers(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	setPublic(t, a, true)
	setPublic(t, b, true)
	now := b.clock.Now()
	c := newID(t)
	cc := cardOf(t, c, "C", []string{"tcp://203.0.113.30:7443", "tcp://127.0.0.1:1"}, now)
	b.addPeer(autoRecord(c, "C", true, 1))
	ci, _ := invite.ParseCard(cc, now)
	b.n.rememberCard(c.NodeID, cc, ci)
	b.markOnline(c, true)
	b.markOnline(a.id, true)
	// A から見て B はオンラインでも、公開と知らせてきていなければ頼まない
	a.markOnline(b.id, false)
	a.n.exchangePublic(context.Background())
	if _, ok := a.st.Peer(c.NodeID); ok {
		t.Fatal("asked a peer that is not public")
	}
	a.markOnline(b.id, true)
	a.n.exchangePublic(context.Background())
	p, ok := a.st.Peer(c.NodeID)
	if !ok || !p.IsPublic() || p.IntroducedBy != b.id.NodeID || strings.Join(p.Endpoints, ",") != "tcp://203.0.113.30:7443" {
		t.Fatalf("introduced peer %+v %v", p, ok)
	}
	if !a.fmon.has(c.NodeID, monitor.KindPublicAdded) || a.n.lastExchange.Load() == 0 {
		t.Fatal("event / last_exchange")
	}
	// B のカードを覚えた（ほかの相手に紹介できる）
	a.n.mu.Lock()
	got := a.n.rt[b.id.NodeID].card
	a.n.mu.Unlock()
	if got != b.ownCard() {
		t.Fatal("self card not remembered")
	}
	if a.fmon.Score(b.id.NodeID) != 0 {
		t.Fatalf("honest peer scored: %v", a.fmon.kinds(b.id.NodeID))
	}
	var st Status
	_, body := a.call("GET", "/internal/v1/status", "", testKey)
	_ = json.Unmarshal(body, &st)
	for _, ps := range st.Peers {
		if ps.NodeID == c.NodeID && (ps.IntroducedBy != b.id.NodeID || ps.Origin != "public") {
			t.Fatalf("status %+v", ps)
		}
	}
}

// 紹介の回り：悪い相手の細工した一覧。
func TestPublicExchangeValidation(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	setPublic(t, a, true)
	m := newEvilPeer(t, fn, nil)
	a.addPeer(peerRecord(m.id, "M"))
	now := a.clock.Now()
	serve := func(pp any) {
		m.set(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/aurora/v1/public/peers" {
				http.NotFound(w, r)
				return
			}
			if s, ok := pp.(string); ok {
				fmt.Fprint(w, s)
				return
			}
			_ = json.NewEncoder(w).Encode(pp)
		})
	}
	mSelf := cardOf(t, m.id, "M", nil, now)
	round := func() {
		a.markOnline(m.id, true)
		a.n.exchangePublic(context.Background())
	}
	// 飛ばすもの：自分・登録済み・ブロック・最近消した・期限切れ・発行が先すぎる。新しいのは 1 回の回りで 8 件まで
	reg, blk, prn := newID(t), newID(t), newID(t)
	a.addPeer(peerRecord(reg, "reg"))
	if err := a.st.Update(func(s *store.State) error { s.Block(blk.NodeID, "x", 1); return nil }); err != nil {
		t.Fatal(err)
	}
	a.n.markPruned(prn.NodeID, now)
	cards := []string{
		a.ownCard(),
		cardOf(t, reg, "reg", nil, now),
		cardOf(t, blk, "blk", nil, now),
		cardOf(t, prn, "prn", nil, now),
		cardOf(t, newID(t), "expired", nil, now.Add(-25*time.Hour)),
		cardOf(t, newID(t), "future", nil, now.Add(time.Hour)),
	}
	var fresh []*identity.Identity
	for i := 0; i < 10; i++ {
		id := newID(t)
		fresh = append(fresh, id)
		cards = append(cards, cardOf(t, id, fmt.Sprintf("n%d", i), nil, now))
	}
	serve(protocol.PublicPeers{Self: mSelf, Cards: cards})
	round()
	added := 0
	for _, id := range fresh {
		if p, ok := a.st.Peer(id.NodeID); ok {
			added++
			if p.IntroducedBy != m.id.NodeID {
				t.Fatalf("introduced_by %q", p.IntroducedBy)
			}
		}
	}
	for _, id := range []*identity.Identity{blk, prn} {
		if _, ok := a.st.Peer(id.NodeID); ok {
			t.Fatalf("skipped card added: %s", id.NodeID)
		}
	}
	if added != publicPEXMaxAdd || a.fmon.Score(m.id.NodeID) != 0 {
		t.Fatalf("added %d score %v %v", added, a.fmon.Score(m.id.NodeID), a.fmon.kinds(m.id.NodeID))
	}
	// cards の 1 件ずつの形・署名の誤りは飛ばすだけ（点数にしない。残りは見る）
	n1, n2 := newID(t), newID(t)
	forged := cardOf(t, newID(t), "f", nil, now)
	forged = forged[:len(forged)-4] + "AAAA"
	serve(protocol.PublicPeers{Self: mSelf, Cards: []string{cardOf(t, n1, "n1", nil, now), forged, "auroracard1.garbage", cardOf(t, n2, "n2", nil, now)}})
	round()
	for _, id := range []*identity.Identity{n1, n2} {
		if _, ok := a.st.Peer(id.NodeID); !ok {
			t.Fatalf("good card next to a bad one not added: %s", id.NodeID)
		}
	}
	if len(a.fmon.kinds(m.id.NodeID)) != 0 {
		t.Fatalf("bad card scored: %v", a.fmon.kinds(m.id.NodeID))
	}
	// self の誤り → invalid_response
	n0 := newID(t)
	serve(protocol.PublicPeers{Self: mSelf[:len(mSelf)-4] + "AAAA", Cards: []string{cardOf(t, n0, "n0", nil, now)}})
	round()
	if _, ok := a.st.Peer(n0.NodeID); ok || a.fmon.count(m.id.NodeID, monitor.KindInvalidResponse) != 1 {
		t.Fatalf("bad self: added=%v kinds %v", ok, a.fmon.kinds(m.id.NodeID))
	}
	// self がほかの鯖のカード → invalid_response
	n3 := newID(t)
	serve(protocol.PublicPeers{Self: cardOf(t, newID(t), "other", nil, now), Cards: []string{cardOf(t, n3, "n3", nil, now)}})
	round()
	if _, ok := a.st.Peer(n3.NodeID); ok || a.fmon.count(m.id.NodeID, monitor.KindInvalidResponse) != 2 {
		t.Fatalf("self mismatch: added=%v kinds %v", ok, a.fmon.kinds(m.id.NodeID))
	}
	// 形の違う JSON → invalid_response
	serve(`{"self":"x","cards":[1]}`)
	round()
	if a.fmon.count(m.id.NodeID, monitor.KindInvalidResponse) != 3 {
		t.Fatalf("bad json: %v", a.fmon.kinds(m.id.NodeID))
	}
	// 403（相手が公開モードを OFF にした）は点数にしない
	m.set(func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"not public"}`, 403) })
	round()
	if a.fmon.count(m.id.NodeID, monitor.KindInvalidResponse) != 3 || len(a.fmon.kinds(m.id.NodeID)) != 3 {
		t.Fatalf("403 scored: %v", a.fmon.kinds(m.id.NodeID))
	}
	// 枠が埋まっていたら止める（点数にしない）
	cur := 0
	for _, p := range a.st.Snapshot().Peers {
		if p.IsPublic() {
			cur++
		}
	}
	a.fillAuto(MaxPublicPeers - cur)
	n4 := newID(t)
	serve(protocol.PublicPeers{Self: mSelf, Cards: []string{cardOf(t, n4, "n4", nil, now)}})
	round()
	if _, ok := a.st.Peer(n4.NodeID); ok || len(a.fmon.kinds(m.id.NodeID)) != 3 {
		t.Fatalf("added while full: %v", a.fmon.kinds(m.id.NodeID))
	}
}

func TestPublicPruning(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	has := func(id *identity.Identity) bool { _, ok := a.st.Peer(id.NodeID); return ok }
	pre := newID(t)
	a.addPeer(autoRecord(pre, "pre", false, a.clock.Now().Add(-11*time.Minute).Unix()))
	// 公開モードが OFF なら掃除しない
	a.n.maintain()
	if !has(pre) {
		t.Fatal("pruned while public mode off")
	}
	// 扉を開けたばかりなら、閉じていたあいだは数えない
	setPublic(t, a, true)
	a.n.maintain()
	if !has(pre) {
		t.Fatal("pruned right after the door opened")
	}
	a.clock.Advance(15 * time.Minute)
	now := a.clock.Now()
	unv, unvDoor, young, off, quar, online, inv := newID(t), newID(t), newID(t), newID(t), newID(t), newID(t), newID(t)
	up := autoRecord(unv, "unv", false, now.Add(-11*time.Minute).Unix())
	up.IntroducedBy = online.NodeID
	a.addPeer(up)
	a.addPeer(autoRecord(unvDoor, "unvDoor", false, now.Add(-11*time.Minute).Unix()))
	a.addPeer(autoRecord(young, "young", false, now.Add(-5*time.Minute).Unix()))
	a.addPeer(autoRecord(off, "off", true, 1))
	qp := autoRecord(quar, "quar", true, 1)
	qp.Quarantined, qp.QuarantinedAt, qp.QuarantineReason = true, now.Unix(), "点数 100（traversal）"
	a.addPeer(qp)
	a.addPeer(autoRecord(online, "online", true, 1))
	ip := peerRecord(inv, "inv")
	ip.VerifiedAt = 0
	a.addPeer(ip)
	a.markOnline(online, true)

	a.n.maintain()
	if has(unv) || !a.fmon.has(unv.NodeID, monitor.KindPublicPruned) || !a.n.recentlyPruned(unv.NodeID, now) || blockedIn(a, unv.NodeID) {
		t.Fatal("unverified introduced auto peer not pruned / remembered")
	}
	// 扉で足した相手は覚えない（4.14.7）
	for _, id := range []*identity.Identity{pre, unvDoor} {
		if has(id) || !a.fmon.has(id.NodeID, monitor.KindPublicPruned) || a.n.recentlyPruned(id.NodeID, now) {
			t.Fatalf("unverified door auto peer not pruned / remembered: %s", id.NodeID)
		}
	}
	for _, id := range []*identity.Identity{young, off, quar, online, inv} {
		if !has(id) {
			t.Fatalf("pruned too early: %s", id.NodeID)
		}
	}
	// 1 時間たてば「最近消した」を忘れる
	a.clock.Advance(61 * time.Minute)
	a.markOnline(online, true)
	a.n.maintain()
	if a.n.recentlyPruned(unv.NodeID, a.clock.Now()) {
		t.Fatal("pruned memory not forgotten")
	}
	// 24 時間
	a.clock.Advance(23 * time.Hour)
	a.markOnline(online, true)
	a.n.maintain()
	if has(off) || has(quar) || has(young) {
		t.Fatal("offline / quarantined / unverified auto peers not pruned after 24h")
	}
	snap := a.st.Snapshot()
	if snap.IsBlocked(off.NodeID) || !snap.IsBlocked(quar.NodeID) {
		t.Fatalf("blocked %+v", snap.PublicBlocked)
	}
	for _, b := range snap.PublicBlocked {
		if b.NodeID == quar.NodeID && b.Reason != "点数 100（traversal）" {
			t.Fatalf("block reason %q", b.Reason)
		}
	}
	if !has(online) || !has(inv) {
		t.Fatal("online auto peer or invite peer pruned")
	}
}

// 自動の相手の知らせは票に数えない（4.14.8）。
func TestPublicPeerReportsDoNotVote(t *testing.T) {
	fn := newFakeNet()
	v := newTestNode(t, fn, nodeOpt{name: "V", realMon: true})
	setPublic(t, v, true)
	tg, p1, p2, i1, i2 := newID(t), newID(t), newID(t), newID(t), newID(t)
	v.addPeer(autoRecord(tg, "T", true, 1)) // 対象は自動の相手でも、招待の相手の票は数える
	v.addPeer(autoRecord(p1, "P1", true, 1))
	v.addPeer(autoRecord(p2, "P2", true, 1))
	v.addPeer(peerRecord(i1, "I1"))
	v.addPeer(peerRecord(i2, "I2"))
	rep := []protocol.Report{{NodeID: tg.NodeID, Reason: "x", At: v.clock.Now().Unix()}}
	v.n.processReports(p1.NodeID, rep)
	v.n.processReports(p2.NodeID, rep)
	if v.peer(tg.NodeID).Quarantined {
		t.Fatal("two auto peers quarantined a peer")
	}
	reports := 0
	for _, e := range v.mon.Events(500) {
		if e.Kind == monitor.KindPeerReport && e.NodeID == tg.NodeID {
			reports++
		}
	}
	if reports != 2 {
		t.Fatalf("peer_report events %d", reports)
	}
	v.n.processReports(i1.NodeID, rep)
	if v.peer(tg.NodeID).Quarantined {
		t.Fatal("one invite vote + auto votes quarantined")
	}
	v.n.processReports(i2.NodeID, rep)
	if !v.peer(tg.NodeID).Quarantined {
		t.Fatal("two invite peers did not quarantine")
	}
}

func TestPublicPatchOrigin(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	setPublic(t, a, true)
	x, intro, inv := newID(t), newID(t), newID(t)
	a.addPeer(peerRecord(intro, "intro"))
	p := autoRecord(x, "X", false, 1)
	p.IntroducedBy = intro.NodeID
	a.addPeer(p)
	a.addPeer(peerRecord(inv, "inv"))
	for _, body := range []string{`{"origin":"public"}`, `{"origin":""}`, `{"origin":"INVITE"}`} {
		resp, b := a.call("PATCH", "/internal/v1/peers/"+inv.NodeID, body, testKey)
		if resp.StatusCode != 400 || errorOf(b) != "origin can only be set to invite" {
			t.Fatalf("%s: %d %s", body, resp.StatusCode, b)
		}
	}
	if resp, _ := a.call("PATCH", "/internal/v1/peers/"+x.NodeID, `{"origin":"invite","x":1}`, testKey); resp.StatusCode != 400 {
		t.Fatalf("unknown field: %d", resp.StatusCode)
	}
	if resp, _ := a.call("PATCH", "/internal/v1/peers/"+inv.NodeID, `{"origin":"invite"}`, testKey); resp.StatusCode != 200 {
		t.Fatalf("invite → invite: %d", resp.StatusCode)
	}
	resp, body := a.call("PATCH", "/internal/v1/peers/"+x.NodeID, `{"origin":"invite"}`, testKey)
	var ps PeerStatus
	_ = json.Unmarshal(body, &ps)
	if resp.StatusCode != 200 || ps.Origin != "invite" || ps.IntroducedBy != "" {
		t.Fatalf("keep: %d %s", resp.StatusCode, body)
	}
	if q := a.peer(x.NodeID); q.Origin != "" || q.IntroducedBy != "" {
		t.Fatalf("stored %+v", q)
	}
	// 残した相手は公開モードを OFF にしても載る・掃除されない
	setPublic(t, a, false)
	if !slices.Contains(a.tun.peerIPs(), x.TunnelIP) {
		t.Fatal("kept peer removed when public mode off")
	}
	setPublic(t, a, true)
	a.clock.Advance(time.Hour)
	a.n.maintain()
	if _, ok := a.st.Peer(x.NodeID); !ok {
		t.Fatal("kept peer pruned")
	}
}

// 心拍・hello の public（4.14.5）。
func TestPublicFlagInHeartbeatAndHello(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B"})
	link(a, b)
	a.n.sendHeartbeats(context.Background())
	if b.n.remotePublic(a.id.NodeID) {
		t.Fatal("public before on")
	}
	setPublic(t, a, true)
	a.n.sendHeartbeats(context.Background())
	if !b.n.remotePublic(a.id.NodeID) {
		t.Fatal("heartbeat did not carry public")
	}
	// 孤立の知らせ・public の無い心拍は「公開でない」
	b.n.handleSignal(b.peer(a.id.NodeID), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: a.id.NodeID, Status: protocol.StatusOK})
	if b.n.remotePublic(a.id.NodeID) {
		t.Fatal("heartbeat without public kept the flag")
	}
	resp, body := b.call("GET", "/internal/v1/fetch/"+a.id.NodeID+"/hello", "", testKey)
	var h protocol.Hello
	_ = json.Unmarshal(body, &h)
	if resp.StatusCode != 200 || !h.Public || !b.n.remotePublic(a.id.NodeID) {
		t.Fatalf("hello: %d %+v", resp.StatusCode, h)
	}
}

func TestPublicTCPStatusFields(t *testing.T) {
	b, _ := json.Marshal(tcpStatus(tcpbind.Counters{DoorRequests: 1, DoorAccepted: 2, DoorRefused: 3, DoorLimited: 4}))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for k, want := range map[string]float64{"door_requests": 1, "door_accepted": 2, "door_refused": 3, "door_limited": 4} {
		if m[k] != want {
			t.Fatalf("%s = %v", k, m[k])
		}
	}
}

func blockedIn(tn *testNode, nodeID string) bool {
	s := tn.st.Snapshot()
	return s.IsBlocked(nodeID)
}

// aurora-edge status（--json）に公開モード・相手の origin・ブロックの一覧が出る。
func TestPublicCLIStatus(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A", realStore: true})
	setPublic(t, a, true)
	x, intro := newID(t), newID(t)
	a.addPeer(peerRecord(intro, "I"))
	p := autoRecord(x, "X", true, 1)
	p.IntroducedBy = intro.NodeID
	a.addPeer(p)
	blk := newID(t)
	if err := a.st.Update(func(s *store.State) error { s.Block(blk.NodeID, "管理者が削除", 5); return nil }); err != nil {
		t.Fatal(err)
	}
	st, err := ReadCLIStatus(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Settings.PublicMode || len(st.PublicBlocked) != 1 || st.PublicBlocked[0].NodeID != blk.NodeID || len(st.Peers) != 2 {
		t.Fatalf("cli status %+v", st)
	}
	for _, cp := range st.Peers {
		switch cp.NodeID {
		case x.NodeID:
			if cp.Origin != "public" || cp.IntroducedBy != intro.NodeID {
				t.Fatalf("auto %+v", cp)
			}
		case intro.NodeID:
			if cp.Origin != "invite" || cp.IntroducedBy != "" {
				t.Fatalf("invite %+v", cp)
			}
		}
	}
	sum, err := StatusSummary(a.dir)
	if err != nil || !strings.Contains(sum, "自動公開モード  : ON（ブロック 1 件）") || !strings.Contains(sum, "自動・紹介元 "+intro.NodeID) {
		t.Fatalf("summary %v\n%s", err, sum)
	}
}

// 自動公開モードのカードの接続先に wss:// は使わない（知らない公開の鯖の紹介で https の依頼を出させない）
func TestCardEndpointsDropWSS(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	got := a.n.cardEndpoints("", []string{"wss://evil.example/aurora-link/v1/tunnel", "tcp://203.0.113.5:7443", "wss://x.example:8443/p"})
	if len(got) != 1 || got[0] != "tcp://203.0.113.5:7443" {
		t.Fatalf("got %v", got)
	}
}
