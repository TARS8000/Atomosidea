package edge

// 自動公開モード（Docs/AuroraLink.md 4.14）：扉（4.14.3）・アドレスで繋ぐと種（4.14.4）・紹介（4.14.5）・
// ブロックの一覧（4.14.6）・掃除（4.14.7）。
//
// 自動の相手（store.Peer.Origin == store.OriginPublic）は、公開モードが ON のあいだだけ peerActive が真になる
// （WireGuard に載る・mTLS を受ける・心拍・取り次ぎ）。招待の相手の扱いは何も変わらない。
// 自動の相手からの知らせは記録するが、自動の隔離の票には数えない（signals.go の activeReporters）。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

const (
	cardRefresh         = time.Hour        // 自分のカードを作り直す間隔（名前が変われば待たずに作り直す）
	publicUnverifiedTTL = 10 * time.Minute // 一度もつながっていない自動の相手を、足してからこれを過ぎたら消す・追い出す
	publicPrunedMemory  = time.Hour        // 掃除で消したノード ID を紹介で足さない長さ
	publicOfflineTTL    = 24 * time.Hour   // この edge が動いてから続けてオフラインの自動の相手を消すまで
	publicQuarantineTTL = 24 * time.Hour   // 隔離した自動の相手を消してブロックの一覧に入れるまで
	maxPrunedMemory     = 4096             // 覚える「最近消した」の数（超えたら古いものから忘れる）

	publicSeedDelay    = 10 * time.Second // 扉を開けて（起動・ON にして）から種へつなぎに行くまで
	publicSeedInterval = 10 * time.Minute
	publicPEXDelay     = 5 * time.Second // 扉を開けてから最初の紹介の回りまで
	publicPEXParallel  = 4
	publicPEXTimeout   = 10 * time.Second
	publicPEXMaxAdd    = 8         // 1 回の紹介の回りで新しく足す数
	publicCardMinLeft  = time.Hour // 紹介に載せる相手のカードの、期限までの残り

	reasonAdminDeleted = "管理者が削除"
)

// cardCache は自分の公開カード（4.14.1）。
type cardCache struct {
	mu    sync.Mutex
	code  string
	name  string
	built time.Time
}

// publicOpen は扉を開けてよいか（公開モードが ON・全体が有効・孤立していない）。
func (n *Node) publicOpen(snap store.State) bool {
	return snap.Settings.PublicMode && snap.Settings.Enabled && !n.isIsolated(snap)
}

// setDoorLocked は扉の関数を tunnel に置く・外す（applyMu を持って呼ぶ）。開けたときは種と紹介の回りを
// それぞれの待ち時間のあとに始めさせる（起動したとき・ON にしたとき・有効に戻したとき・孤立を解いたとき）。
// 開けた時刻（doorOpenedAt）を覚え、掃除・追い出しは扉が閉じていたあいだを数えない（4.14.7）。
// 公開モードが OFF のあいだは、自動の相手の remote_apps・remote_teams・remote_public を忘れる（ON に戻したら次の心拍・hello で知る）。
func (n *Node) setDoorLocked(snap store.State) {
	if !snap.Settings.PublicMode {
		n.forgetAutoRemoteFlags(snap)
	}
	open := n.publicOpen(snap)
	if open == n.doorOpen.Load() {
		return
	}
	if open {
		n.mu.Lock()
		n.doorOpenedAt = n.now()
		n.mu.Unlock()
		n.tun.SetDoor(n.handleDoor)
	} else {
		n.tun.SetDoor(nil)
	}
	n.doorOpen.Store(open)
	if open {
		n.log.Info("public mode: door opened")
		for _, ch := range []chan struct{}{n.seedKick, n.pexKick} {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	} else {
		n.log.Info("public mode: door closed")
	}
}

// forgetAutoRemoteFlags は自動の相手の remote_apps・remote_teams・remote_public を忘れる（公開モードが OFF のあいだ。
// 自動の相手はやりとりしない相手なので、心拍・hello が来ず古い値が残る）。
func (n *Node) forgetAutoRemoteFlags(snap store.State) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range snap.Peers {
		if p := &snap.Peers[i]; p.IsPublic() {
			if r := n.rt[p.NodeID]; r != nil {
				r.remoteApps, r.remoteTeams, r.remotePublic, r.remoteMusic = false, false, false, false
			}
		}
	}
}

// doorOpenedFloor は最後に扉を開けた時刻（Unix 秒。まだ開けていなければ 0）。
func (n *Node) doorOpenedFloor() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.doorOpenedAt.IsZero() {
		return 0
	}
	return n.doorOpenedAt.Unix()
}

// ownCard は自分の公開カード（覚えたものを使い、1 時間たつか名前が変わったら作り直す）。
func (n *Node) ownCard(snap store.State) (string, error) {
	now := n.now()
	name := snap.Settings.NodeName
	n.card.mu.Lock()
	defer n.card.mu.Unlock()
	c := &n.card
	if c.code != "" && c.name == name && !now.Before(c.built) && now.Sub(c.built) < cardRefresh {
		return c.code, nil
	}
	if n.inv.CreateCard == nil {
		return "", errors.New("edge: public cards are not available")
	}
	code, err := n.inv.CreateCard(n.id, name, n.cfg.PublicEndpoints, now)
	if err != nil {
		return "", err
	}
	c.code, c.name, c.built = code, name, now
	return code, nil
}

// parseCard は公開カードを読む。誤りが時刻だけ（期限切れ・発行が先すぎる。どちらも時計のずれで正しい鯖でも
// 起こりうる）なら timeOnly を真にする：カードに書かれた発行時刻で読み直して通れば、形と署名は正しい。
// 誤りの文には頼らない。
func (n *Node) parseCard(code string, now time.Time) (inv *invite.Invite, timeOnly bool, err error) {
	if n.inv.ParseCard == nil {
		return nil, false, errors.New("edge: public cards are not available")
	}
	inv, err = n.inv.ParseCard(code, now)
	if err == nil && inv != nil {
		return inv, false, nil
	}
	if err == nil {
		err = errors.New("edge: empty card")
	}
	if iat := cardIssuedAt(code); iat > 0 {
		if _, err2 := n.inv.ParseCard(code, time.Unix(iat, 0)); err2 == nil {
			return nil, true, err
		}
	}
	return nil, false, err
}

// cardIssuedAt はカードの payload に書かれた発行時刻（確かめていない値。parseCard の読み直しだけに使う）。
func cardIssuedAt(code string) int64 {
	code = strings.Trim(code, " \t\r\n")
	rest, ok := strings.CutPrefix(code, invite.CardPrefix)
	if !ok || len(code) > invite.MaxCodeLen {
		return 0
	}
	payload, _, ok := strings.Cut(rest, ".")
	if !ok {
		return 0
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return 0
	}
	var v struct {
		IAT int64 `json:"iat"`
	}
	if json.Unmarshal(b, &v) != nil || v.IAT <= 0 {
		return 0
	}
	return v.IAT
}

// rememberCard は相手の確かめたカードを覚える（期限の新しいものだけ。登録済みの相手だけ）。
func (n *Node) rememberCard(nodeID, code string, inv *invite.Invite) {
	if inv == nil || inv.NodeID != nodeID {
		return
	}
	if _, ok := n.st.Peer(nodeID); !ok {
		return
	}
	n.mu.Lock()
	r := n.rtLocked(nodeID)
	if inv.ExpiresAt > r.cardExp {
		r.card = strings.Trim(code, " \t\r\n")
		r.cardExp = inv.ExpiresAt
	}
	n.mu.Unlock()
}

// remotePublic は相手が最後に「自動公開モードだ」と知らせてきたか。
func (n *Node) remotePublic(nodeID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	return r != nil && r.remotePublic
}

// lastHeartbeat は相手との最後の心拍（送れた・受けた）の時刻。
func (n *Node) lastHeartbeat(nodeID string) time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := n.rt[nodeID]
	if r == nil {
		return time.Time{}
	}
	if r.lastHBSent.After(r.lastHBRecv) {
		return r.lastHBSent
	}
	return r.lastHBRecv
}

// peerOnline は相手がオンラインか（4.5：やりとりしてよい相手で、最後のハンドシェイクが 180 秒以内、
// 最後の心拍が 90 秒と AURORA_HEARTBEAT の 3 倍の長いほう以内）。
func (n *Node) peerOnline(snap store.State, p store.Peer, stats map[[32]byte]tunnel.PeerStats, now time.Time) bool {
	if !n.peerActive(snap, p) {
		return false
	}
	_, key, ok := n.tunnelIPOf(p.WGPub)
	if !ok {
		return false
	}
	s, ok := stats[key]
	if !ok || s.LastHandshake.IsZero() || now.Sub(s.LastHandshake) > onlineHandshake {
		return false
	}
	hb := n.lastHeartbeat(p.NodeID)
	return !hb.IsZero() && now.Sub(hb) <= max(onlineHeartbeat, 3*n.cfg.HeartbeatInterval)
}

// recentlyPruned は掃除で最近（publicPrunedMemory 以内に）消したノード ID か。
func (n *Node) recentlyPruned(nodeID string, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	t, ok := n.pruned[nodeID]
	return ok && now.Sub(t) < publicPrunedMemory && !now.Before(t)
}

func (n *Node) markPruned(nodeID string, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.pruned) >= maxPrunedMemory {
		var oldest string
		var ot time.Time
		for id, t := range n.pruned {
			if oldest == "" || t.Before(ot) {
				oldest, ot = id, t
			}
		}
		delete(n.pruned, oldest)
	}
	n.pruned[nodeID] = now
}

// memQuarSet は保存に失敗した隔離（n.memQuar。ノード ID → 理由）の写し。
func (n *Node) memQuarSet() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make(map[string]string, len(n.memQuar))
	for id, reason := range n.memQuar {
		out[id] = reason
	}
	return out
}

// countPublic は枠（MaxPublicPeers）に数える自動の相手の数。隔離中も数える（鍵を替えて扉から入り、自分で
// 「孤立した」と知らせて隔離させるのを繰り返して、相手の合計の枠を埋めさせないように。招待の相手には
// 少なくとも MaxPeers − MaxPublicPeers の枠が残る）。
func countPublic(s *store.State) int {
	c := 0
	for i := range s.Peers {
		if s.Peers[i].IsPublic() {
			c++
		}
	}
	return c
}

// slotsFull は自動の相手の枠（MaxPublicPeers）か相手の合計（MaxPeers）が埋まっているか。
func slotsFull(s *store.State) bool {
	return countPublic(s) >= MaxPublicPeers || len(s.Peers) >= MaxPeers
}

// quarantinedIn は p が隔離中か（保存した隔離か、保存に失敗した隔離 mq）。隔離の理由も返す。
func quarantinedIn(p *store.Peer, mq map[string]string) (bool, string) {
	if p.Quarantined {
		return true, p.QuarantineReason
	}
	reason, ok := mq[p.NodeID]
	return ok, reason
}

// evictee は枠を空けるために消す自動の相手。
type evictee struct {
	idx    int
	block  bool   // ブロックの一覧に入れる（隔離中の相手。理由は隔離の理由）
	reason string // ブロックの理由
	detail string // 出来事 public_pruned の文
}

// pickEvictee は枠を空けるために消す自動の相手を選ぶ（無ければ ok=false）。順番：
//  1. 隔離中（隔離した時刻の古い順。ブロックの一覧に入れる）
//  2. 一度もつながっていない（verified_at が 0）、足した時刻の古い順。自動の相手を足すとき（lastSeen が nil）は、
//     足してから（扉を開けたのがあとならそこから）publicUnverifiedTTL を過ぎたものだけ
//  3. 招待の相手を足すとき（lastSeen あり）だけ、最後にオンラインだった時刻（lastSeen）の古い順
func pickEvictee(s *store.State, mq map[string]string, now time.Time, floor int64, lastSeen map[string]int64) (evictee, bool) {
	best := -1
	better := func(i int, less func(a, b *store.Peer) bool) {
		if best < 0 || less(&s.Peers[i], &s.Peers[best]) {
			best = i
		}
	}
	for i := range s.Peers {
		p := &s.Peers[i]
		if q, _ := quarantinedIn(p, mq); p.IsPublic() && q {
			better(i, func(a, b *store.Peer) bool { return a.QuarantinedAt < b.QuarantinedAt })
		}
	}
	if best >= 0 {
		_, reason := quarantinedIn(&s.Peers[best], mq)
		return evictee{idx: best, block: true, reason: reason, detail: "quarantined; evicted to make room and blocked"}, true
	}
	for i := range s.Peers {
		p := &s.Peers[i]
		if q, _ := quarantinedIn(p, mq); !p.IsPublic() || q || p.VerifiedAt != 0 {
			continue
		}
		if lastSeen == nil && now.Unix()-max(p.AddedAt, floor) <= int64(publicUnverifiedTTL/time.Second) {
			continue
		}
		better(i, func(a, b *store.Peer) bool { return a.AddedAt < b.AddedAt })
	}
	if best >= 0 {
		return evictee{idx: best, detail: "never connected; evicted to make room for a new peer"}, true
	}
	if lastSeen == nil {
		return evictee{}, false
	}
	for i := range s.Peers {
		if s.Peers[i].IsPublic() {
			better(i, func(a, b *store.Peer) bool {
				if lastSeen[a.NodeID] != lastSeen[b.NodeID] {
					return lastSeen[a.NodeID] < lastSeen[b.NodeID]
				}
				return a.AddedAt < b.AddedAt
			})
		}
	}
	if best >= 0 {
		return evictee{idx: best, detail: "least recently online; evicted to make room for an invite peer"}, true
	}
	return evictee{}, false
}

// removedPeer は保存の中で消した相手（保存できたあとに後片付けと記録をする）。
type removedPeer struct {
	id       string
	remember bool // 紹介で publicPrunedMemory のあいだ足さない
	detail   string
}

// evictLocked は s から e の相手を消し（隔離中ならブロックの一覧に入れ）、後片付けに使う印を返す（store の Update の中で）。
// 紹介で足した相手（introduced_by あり）だけを「最近消した」に覚える（扉で足した相手は覚えない：だれでもほかの
// 公開の鯖のカードを扉に送って登録させられるので、それを消すたびにその鯖の紹介を 1 時間止めさせないように）。
func evictLocked(s *store.State, e evictee, at int64) removedPeer {
	p := s.Peers[e.idx]
	s.Peers = append(s.Peers[:e.idx], s.Peers[e.idx+1:]...)
	if e.block {
		s.Block(p.NodeID, e.reason, at)
	}
	return removedPeer{id: p.NodeID, remember: !e.block && p.IntroducedBy != "", detail: e.detail}
}

// afterRemoved は保存の中で消した自動の相手の後片付けと記録（保存できたあとに）。
func (n *Node) afterRemoved(rs []removedPeer, now time.Time) {
	for _, r := range rs {
		n.forgetPeer(r.id)
		if r.remember {
			n.markPruned(r.id, now)
		}
		n.mon.Log(r.id, monitor.KindPublicPruned, r.detail)
		n.log.Info("public peer evicted", "peer", r.id, "reason", r.detail)
	}
}

// lastSeenMap は自動の相手ごとの、最後にオンラインと見た・心拍があった時刻（Unix 秒。招待の相手を足すときの追い出しの順）。
func (n *Node) lastSeenMap(snap store.State) map[string]int64 {
	out := map[string]int64{}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range snap.Peers {
		if !p.IsPublic() {
			continue
		}
		var t time.Time
		if r := n.rt[p.NodeID]; r != nil {
			for _, c := range []time.Time{r.lastOnline, r.lastHBRecv, r.lastHBSent} {
				if c.After(t) {
					t = c
				}
			}
		}
		out[p.NodeID] = unixOrZero(t)
	}
	return out
}

// publicSlotAvailable は、追い出しも考えたうえで新しい自動の相手を足せそうか（足すときに Update の中でもう一度確かめる）。
func (n *Node) publicSlotAvailable(snap store.State, now time.Time) bool {
	if !slotsFull(&snap) {
		return true
	}
	_, ok := pickEvictee(&snap, n.memQuarSet(), now, n.doorOpenedFloor(), nil)
	return ok
}

// squattable は、新しい自動の相手と鍵・トンネルのアドレスが重なったときに入れ替えてよい相手か：一度もつながって
// いない（verified_at が 0）・隔離中でない自動の相手。WireGuard の秘密鍵を持つことは確かめないので、他人の鍵を
// 載せたカードで先に登録されても、本物が来れば入れ替わる（本物は mTLS が通れば verified_at が付いて入れ替わらない）。
func squattable(q *store.Peer, mq map[string]string) bool {
	quar, _ := quarantinedIn(q, mq)
	return q.IsPublic() && q.VerifiedAt == 0 && !quar
}

// addResult は addPublicPeer の結果。
type addResult int

const (
	addAdded     addResult = iota // 足した
	addExists                     // 登録済み（何も変えない）
	addFull                       // 枠が空かない
	addBlocked                    // ブロックの一覧にある
	addCollision                  // 鍵・トンネルのアドレスがほかの相手と重なる
	addCanceled                   // ctx が終わった（保存しない）
	addClosed                     // 扉が閉じた（公開モード OFF・全体が無効・孤立中。保存しない）
)

type addAbort struct {
	res addResult
	err error
}

func (a addAbort) Error() string {
	if a.err != nil {
		return a.err.Error()
	}
	return fmt.Sprintf("add public peer: %d", a.res)
}

// addPublicPeer は自動の相手を足す（4.14.3 の 7）。扉が開いていること（公開モード ON・全体が有効・孤立していない）・
// 登録済み・ブロック（unblock なら外して足す）・重なり・枠を保存の中でまとめて確かめる（OFF にしたあとに、
// 扉・紹介の途中の依頼が足さないように）。鍵・トンネルのアドレスが一度もつながっていない自動の相手と重なれば
// それと入れ替える（squattable）。枠が埋まっていれば pickEvictee の順に 1 つ追い出す（4.14.3 の 4）。
// 足したら出来事 public_added を記録する。トンネルへの反映は呼び出し側が行う。
// ctx が終わっていたら保存しない（保存の直前、store の中で確かめる）：扉で答えを返せないのにこちらだけ相手を
// 足したままにしない（相手がやり直せば「登録済み」でこちらのカードを返す）。ここで待つのは store の短い書き込みだけ
// （applyMu は取らない。反映は kick で頼む）。
func (n *Node) addPublicPeer(ctx context.Context, p store.Peer, introducedBy string, unblock bool) (addResult, error) {
	now := n.now()
	mq := n.memQuarSet()
	floor := n.doorOpenedFloor()
	newIP, _, _ := n.tunnelIPOf(p.WGPub)
	p.Origin = store.OriginPublic
	p.IntroducedBy = ""
	if introducedBy != p.NodeID {
		p.IntroducedBy = introducedBy
	}
	p.Enabled = true
	p.AllowView = true
	p.AllowShare = true
	p.AllowAppsView = false
	p.AllowAppsShare = false
	p.AllowTeamsView = false
	p.AllowTeamsShare = false
	p.AddedAt = max(now.Unix(), 0)
	var removed []removedPeer
	err := n.st.Update(func(s *store.State) error {
		removed = removed[:0]
		if !n.publicOpen(*s) {
			return addAbort{res: addClosed}
		}
		for _, q := range s.Peers {
			if q.NodeID == p.NodeID || q.EdPub == p.EdPub {
				return addAbort{res: addExists}
			}
		}
		if s.IsBlocked(p.NodeID) {
			if !unblock {
				return addAbort{res: addBlocked}
			}
			s.Unblock(p.NodeID)
		}
		for i := 0; i < len(s.Peers); i++ {
			q := &s.Peers[i]
			ip, _, ok := n.tunnelIPOf(q.WGPub)
			if q.WGPub != p.WGPub && (!ok || ip != newIP) {
				continue
			}
			if !squattable(q, mq) {
				return addAbort{res: addCollision, err: collisionError(*q)}
			}
			removed = append(removed, evictLocked(s, evictee{idx: i, detail: "never connected; replaced by a new public peer with the same tunnel address"}, now.Unix()))
			removed[len(removed)-1].remember = false
			i--
		}
		if slotsFull(s) {
			e, ok := pickEvictee(s, mq, now, floor, nil)
			if !ok {
				return addAbort{res: addFull}
			}
			removed = append(removed, evictLocked(s, e, now.Unix()))
			if slotsFull(s) {
				return addAbort{res: addFull}
			}
		}
		if ctx.Err() != nil {
			return addAbort{res: addCanceled}
		}
		s.Peers = append(s.Peers, p)
		return nil
	})
	if err != nil {
		var ab addAbort
		if errors.As(err, &ab) {
			return ab.res, ab.err
		}
		return addCollision, err
	}
	n.afterRemoved(removed, now)
	detail := "door"
	if introducedBy != "" {
		detail = "introduced by " + introducedBy
	}
	n.mon.Log(p.NodeID, monitor.KindPublicAdded, protocol.SanitizeText(p.Name+"（"+detail+"）", 200, false))
	n.log.Info("public peer added", "peer", p.NodeID, "name", p.Name, "introduced_by", introducedBy, "endpoints", p.Endpoints)
	return addAdded, nil
}

// doorEndpoints は扉で受けたカードの接続先のうち、ホストが IP で扉につないできた送信元の IP と同じもの
// （と、形と checkEndpointPolicy を通るもの）だけを残す（4.14.3 の 5）。知らない鯖に、この鯖から内側の
// アドレス（ほかの IP・ホスト名）へ送らせないため。
// 送るときに断る宛先（送信元がループバックなど）は、確かめの誤り（refused）にせず落とす（どのみち使えない）。
func (n *Node) doorEndpoints(eps []string, src netip.Addr) []string {
	src = src.Unmap()
	out := []string{}
	for _, ep := range eps {
		_, host, _, err := tunnel.ParseEndpoint(ep)
		if err != nil {
			continue
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Unmap() != src {
			continue
		}
		if n.inv.ValidateEndpoint(ep) != nil || n.checkEndpointPolicy(ep) != nil {
			continue
		}
		if len(out) < maxEndpoints && !containsString(out, ep) {
			out = append(out, ep)
		}
	}
	return out
}

// cardEndpoints はカードの接続先のうち、形と checkEndpointPolicy を通るもの（first があれば先頭に。4 つまで）。
// "wss://" は使わない（知らない公開の鯖が紹介したカードで、ほかの公開の鯖に任意のホスト・パスへ https の依頼を
// 出させないため。自動公開モードの種・扉・「アドレスで繋ぐ」は "tcp://" だけ。Docs/AuroraLink.md 4.14）。
func (n *Node) cardEndpoints(first string, eps []string) []string {
	out := []string{}
	if first != "" {
		out = append(out, first)
	}
	for _, ep := range eps {
		if len(out) >= maxEndpoints {
			break
		}
		if strings.HasPrefix(ep, tcpbind.WSScheme) || containsString(out, ep) || n.inv.ValidateEndpoint(ep) != nil || n.checkEndpointPolicy(ep) != nil {
			continue
		}
		out = append(out, ep)
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// handleDoor は扉の依頼に答える（tcpbind の DoorFunc。4.14.3 の順番どおり）。
// 扉を閉じたあとに届いた依頼（公開モード OFF・全体が無効・孤立中）には何も答えない（閉じた扉と同じ）。
// tcpbind は同時の数の枠を持ったまま待ち、Close もこれが戻るのを待つので、ここでは applyMu を取らず
// （反映は kick で頼む）、待つのは store・n.mu の短い区間だけ。ctx が終わったら答えずに戻り、保存もしない。
func (n *Node) handleDoor(ctx context.Context, remote netip.AddrPort, card string) []byte {
	snap := n.st.Snapshot()
	if !n.publicOpen(snap) || ctx.Err() != nil {
		return nil
	}
	now := n.now()
	own, err := n.ownCard(snap)
	if err != nil {
		n.log.Error("public mode: could not create own card", "err", err)
		return nil
	}
	// 1. カードの誤り・自分のカード
	inv, _, err := n.parseCard(card, now)
	if err != nil || inv.NodeID == n.id.NodeID {
		return tcpbind.DoorRefuse(tcpbind.DoorReasonInvalid)
	}
	// 2. ブロックの一覧・登録済みで隔離中・無効
	if snap.IsBlocked(inv.NodeID) {
		return tcpbind.DoorRefuse(tcpbind.DoorReasonRefused)
	}
	if p, ok := findPeer(snap, inv.NodeID); ok {
		if !p.Enabled || n.peerQuarantined(p) {
			return tcpbind.DoorRefuse(tcpbind.DoorReasonRefused)
		}
		// 3. 登録済みで有効：何も変えずにこちらのカードを返す
		n.rememberCard(p.NodeID, card, inv)
		return tcpbind.DoorAccept(own)
	}
	// 4. 枠（追い出しを考えて）
	if !n.publicSlotAvailable(snap, now) {
		return tcpbind.DoorRefuse(tcpbind.DoorReasonFull)
	}
	// 5. 接続先は送信元の IP と同じものだけ
	eps := n.doorEndpoints(inv.Endpoints, remote.Addr())
	// 6. 招待と同じ確かめ
	p, err := n.peerFromInvite(inv.NodeID, inv.Name, inv.EdPub, inv.WGPub, eps)
	if err != nil {
		return tcpbind.DoorRefuse(tcpbind.DoorReasonRefused)
	}
	if ctx.Err() != nil {
		return nil
	}
	// 7. 保存（登録済み・ブロック・枠は保存の中でもう一度確かめる。ctx が終わっていたら保存しない）
	res, err := n.addPublicPeer(ctx, p, "", false)
	if res == addAdded {
		n.rememberCard(p.NodeID, card, inv)
		n.kick()
	}
	if ctx.Err() != nil || res == addClosed {
		// 答えを返せない（tcpbind は期限を過ぎた答えを使わない）。保存の直前に確かめているので、ここで足して
		// いるのは保存のあとの一瞬に期限が来たときだけ。相手はやり直せば登録済みとしてこちらのカードを受け取る。
		// 途中で扉が閉じた（公開モード OFF など）ときも、閉じた扉と同じく何も答えない
		return nil
	}
	switch res {
	case addAdded:
		return tcpbind.DoorAccept(own)
	case addExists:
		// 同時に届いた別の依頼が先に足した
		if q, ok := n.st.Peer(p.NodeID); ok && q.Enabled && !n.peerQuarantined(q) {
			return tcpbind.DoorAccept(own)
		}
		return tcpbind.DoorRefuse(tcpbind.DoorReasonRefused)
	case addFull:
		return tcpbind.DoorRefuse(tcpbind.DoorReasonFull)
	default:
		n.log.Debug("public mode: door request refused", "peer", p.NodeID, "err", err)
		return tcpbind.DoorRefuse(tcpbind.DoorReasonRefused)
	}
}

// joinError はアドレスで繋ぐ（4.14.4）の誤り（内部 API の応答の状態と文）。
type joinError struct {
	status int
	msg    string
}

func (e *joinError) Error() string { return e.msg }

const msgNoAnswer = "no answer (the peer may not be in public mode)"

// joinClosed は扉が閉じているときのアドレスで繋ぐの誤り（開いていれば nil）。
func (n *Node) joinClosed(snap store.State) *joinError {
	switch {
	case !snap.Settings.PublicMode:
		return &joinError{http.StatusConflict, "public mode is off"}
	case n.isIsolated(snap):
		return &joinError{http.StatusServiceUnavailable, "isolated"}
	case !snap.Settings.Enabled:
		return &joinError{http.StatusServiceUnavailable, "disabled"}
	}
	return nil
}

// doorRefuseReasons は相手の AURN の理由のうち、そのまま管理者に見せるもの（ほかは refused にまとめる）。
var doorRefuseReasons = map[string]bool{
	tcpbind.DoorReasonInvalid: true, tcpbind.DoorReasonFull: true,
	tcpbind.DoorReasonRefused: true, tcpbind.DoorReasonBusy: true,
}

// publicJoin は endpoint の扉に自分のカードを送り、返ったカードの相手を自動の相手として足す（4.14.4）。
// explicit は管理者がはっきり選んだ（内部 API）：ブロックの一覧にあれば外して足す。種（explicit でない）は
// ブロックの一覧にある鯖を足さない（管理者が消した鯖を、オンラインの自動の相手が無いたびに足し直さないように）。
// 足した・登録済みならそのノード ID を返す。
func (n *Node) publicJoin(ctx context.Context, endpoint string, explicit bool) (string, *joinError) {
	snap := n.st.Snapshot()
	if je := n.joinClosed(snap); je != nil {
		return "", je
	}
	endpoint = strings.TrimSpace(endpoint)
	if !strings.HasPrefix(endpoint, tcpbind.Scheme) || len(endpoint) > invite.MaxEndpointLen ||
		n.inv.ValidateEndpoint(endpoint) != nil || n.checkEndpointPolicy(endpoint) != nil {
		return "", &joinError{http.StatusBadRequest, "invalid endpoint"}
	}
	own, err := n.ownCard(snap)
	if err != nil {
		n.log.Error("public mode: could not create own card", "err", err)
		return "", &joinError{http.StatusInternalServerError, "card failed"}
	}
	if n.doorDial == nil {
		return "", &joinError{http.StatusBadGateway, msgNoAnswer}
	}
	reply, err := n.doorDial(ctx, endpoint, tcpbind.DoorRequestBody(own))
	if err != nil {
		if errors.Is(err, tcpbind.ErrDestinationNotAllowed) {
			// ホスト名を解決したら送ってはいけない宛先だった
			return "", &joinError{http.StatusBadRequest, "invalid endpoint"}
		}
		n.log.Info("public join: no answer", "endpoint", endpoint, "err", err)
		return "", &joinError{http.StatusBadGateway, msgNoAnswer}
	}
	switch {
	case len(reply) >= len(tcpbind.DoorRefusePrefix) && string(reply[:len(tcpbind.DoorRefusePrefix)]) == tcpbind.DoorRefusePrefix:
		reason := string(reply[len(tcpbind.DoorRefusePrefix):])
		if !doorRefuseReasons[reason] {
			reason = tcpbind.DoorReasonRefused
		}
		return "", &joinError{http.StatusConflict, "peer refused: " + reason}
	case len(reply) < len(tcpbind.DoorAcceptPrefix) || string(reply[:len(tcpbind.DoorAcceptPrefix)]) != tcpbind.DoorAcceptPrefix:
		return "", &joinError{http.StatusBadGateway, msgNoAnswer}
	}
	card := string(reply[len(tcpbind.DoorAcceptPrefix):])
	now := n.now()
	inv, _, err := n.parseCard(card, now)
	if err != nil || inv.NodeID == n.id.NodeID {
		return "", &joinError{http.StatusBadGateway, "invalid card"}
	}
	if _, ok := n.st.Peer(inv.NodeID); ok {
		// 登録済みなら何も変えない
		n.rememberCard(inv.NodeID, card, inv)
		return inv.NodeID, nil
	}
	if latest := n.st.Snapshot(); !explicit && latest.IsBlocked(inv.NodeID) {
		return "", &joinError{http.StatusConflict, "peer is blocked"}
	}
	if !explicit && n.recentlyPruned(inv.NodeID, now) {
		// 種は掃除で最近消した鯖を足し直さない（消しては足すのを 10 分ごとに繰り返さない）
		return "", &joinError{http.StatusConflict, "peer was recently pruned"}
	}
	p, err := n.peerFromInvite(inv.NodeID, inv.Name, inv.EdPub, inv.WGPub, n.cardEndpoints(endpoint, inv.Endpoints))
	if err != nil {
		return "", &joinError{http.StatusBadGateway, "invalid card"}
	}
	res, err := n.addPublicPeer(ctx, p, "", explicit)
	switch res {
	case addAdded, addExists:
		n.rememberCard(p.NodeID, card, inv)
		return p.NodeID, nil
	case addFull:
		return "", &joinError{http.StatusConflict, "too many public peers"}
	case addBlocked:
		return "", &joinError{http.StatusConflict, "peer is blocked"}
	case addCanceled:
		return "", &joinError{http.StatusServiceUnavailable, "canceled"}
	case addClosed:
		if je := n.joinClosed(n.st.Snapshot()); je != nil {
			return "", je
		}
		return "", &joinError{http.StatusConflict, "public mode is off"}
	default:
		msg := "invalid card"
		var ape addPeerError
		if errors.As(err, &ape) {
			msg = string(ape)
		}
		return "", &joinError{http.StatusConflict, msg}
	}
}

// seedLoop は種（AURORA_PUBLIC_SEEDS）へつなぎに行く：扉を開けて publicSeedDelay 後と、その後 publicSeedInterval ごと。
func (n *Node) seedLoop(ctx context.Context) {
	t := time.NewTimer(time.Hour)
	t.Stop()
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.seedKick:
			t.Reset(publicSeedDelay)
		case <-t.C:
			n.runSeeds(ctx)
			t.Reset(publicSeedInterval)
		}
	}
}

// runSeeds は、扉が開いていて、オンラインの自動の相手が 1 つも無いとき、種へ順にアドレスで繋ぐ（誤りはログだけ）。
func (n *Node) runSeeds(ctx context.Context) {
	if len(n.cfg.PublicSeeds) == 0 {
		return
	}
	snap := n.st.Snapshot()
	if !n.publicOpen(snap) {
		return
	}
	stats := n.statsByKey()
	now := n.now()
	for _, p := range snap.Peers {
		if p.IsPublic() && n.peerOnline(snap, p, stats, now) {
			return
		}
	}
	added := false
	for _, seed := range n.cfg.PublicSeeds {
		if ctx.Err() != nil {
			return
		}
		id, jerr := n.publicJoin(ctx, seed, false)
		if jerr != nil {
			n.log.Info("public seed failed", "seed", seed, "status", jerr.status, "err", jerr.msg)
			continue
		}
		added = true
		n.log.Info("public seed joined", "seed", seed, "peer", id)
	}
	if added {
		n.kick()
	}
}

// exchangeLoop は紹介の回り：扉を開けて publicPEXDelay 後と、その後 AURORA_PUBLIC_EXCHANGE ごと。
func (n *Node) exchangeLoop(ctx context.Context) {
	t := time.NewTimer(time.Hour)
	t.Stop()
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.pexKick:
			t.Reset(publicPEXDelay)
		case <-t.C:
			n.exchangePublic(ctx)
			t.Reset(n.cfg.PublicExchange)
		}
	}
}

// pexRound は 1 回の紹介の回りで足した数（全体で publicPEXMaxAdd まで）。カードの確かめと足すのはこの mu の中で順に。
type pexRound struct {
	mu    sync.Mutex
	added int
	full  bool
}

// exchangePublic は紹介の回り（4.14.5）：オンラインで remote_public の相手（招待・自動どちらでも）全員へ、
// publicPEXParallel 本ずつ並行に public/peers を頼み、知らない公開の鯖を自動の相手として足す。
func (n *Node) exchangePublic(ctx context.Context) {
	snap := n.st.Snapshot()
	if !n.publicOpen(snap) {
		return
	}
	stats := n.statsByKey()
	now := n.now()
	var targets []store.Peer
	for _, p := range snap.Peers {
		if n.remotePublic(p.NodeID) && n.peerOnline(snap, p, stats, now) {
			targets = append(targets, p)
		}
	}
	round := &pexRound{}
	sem := make(chan struct{}, publicPEXParallel)
	var wg sync.WaitGroup
	for _, p := range targets {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(p store.Peer) {
			defer wg.Done()
			defer func() { <-sem }()
			n.exchangeWith(ctx, p, round)
		}(p)
	}
	wg.Wait()
	n.lastExchange.Store(n.now().Unix())
	round.mu.Lock()
	added := round.added
	round.mu.Unlock()
	if added > 0 {
		n.kick()
	}
}

// exchangeWith は相手 p に public/peers を頼んで確かめ、カードの相手を足す。
// 送る側の上限（429 の待ち・届かない相手・同時の数・回数）は取り次ぎと同じものを使う（相手に「多すぎる」と数えさせない）。
// 相手の応答の誤りは取り次ぎと同じく点数にする（形の誤り・自分でないカード・大きすぎる）。
func (n *Node) exchangeWith(ctx context.Context, p store.Peer, round *pexRound) {
	node := p.NodeID
	route := protocol.Route{Kind: protocol.KindPublicPeers}
	if _, hold := n.fetchHold(p); hold {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, publicPEXTimeout)
	defer cancel()
	relOut, ok := n.outInfl.acquire(ctx, node, outInflightWait)
	if !ok {
		return
	}
	defer relOut()
	if !n.outRL.Allow(node) {
		return
	}
	resp, err := n.peerGet(ctx, p, route, "")
	if err != nil {
		n.log.Debug("public exchange: peer unreachable", "peer", node, "err", err)
		return
	}
	defer resp.Body.Close()
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
	case code == http.StatusTooManyRequests:
		if d := parseRetryAfter(resp.Header.Get("Retry-After")); d > 0 {
			n.setCooldown(node, d)
		}
		return
	case code >= 400:
		// 403（相手が公開モードを OFF にした）・503・ほかの誤りは、正しい相手でも返しうるので点数にしない
		n.log.Debug("public exchange: peer returned an error", "peer", node, "status", code)
		return
	default:
		n.score(node, monitor.KindBadStatus, fmt.Sprintf("%s: status %d", route.Kind, code))
		return
	}
	rel, ok := n.outBuf.acquire(ctx, node, bufWait)
	if !ok {
		return
	}
	defer rel()
	report := func(kind monitor.Kind, detail string) { n.score(node, kind, detail) }
	max := route.MaxBytes()
	if resp.ContentLength > max {
		report(monitor.KindOversizeResp, fmt.Sprintf("%s: content-length %d > %d", route.Kind, resp.ContentLength, max))
		return
	}
	body, ok := readCapped(resp.Body, max, route, report)
	if !ok {
		return
	}
	pp, err := protocol.DecodePublicPeers(body)
	if err != nil {
		report(monitor.KindInvalidResponse, "public/peers: "+err.Error())
		return
	}
	now := n.now()
	self, timeOnly, err := n.parseCard(pp.Self, now)
	if err != nil {
		if !timeOnly {
			report(monitor.KindInvalidResponse, "public/peers: bad self card")
		}
		return
	}
	if self.NodeID != node {
		report(monitor.KindInvalidResponse, "public/peers: self card of another node")
		return
	}
	n.rememberCard(node, pp.Self, self)

	round.mu.Lock()
	defer round.mu.Unlock()
	snap := n.st.Snapshot()
	for _, c := range pp.Cards {
		if round.full || round.added >= publicPEXMaxAdd || ctx.Err() != nil {
			return
		}
		inv, _, err := n.parseCard(c, now)
		if err != nil {
			// 1 件ずつの誤り（形・署名・期限・時計のずれ）は飛ばすだけで点数にしない（紹介元はほかの鯖のカードを
			// 渡しているだけで、版の違う鯖のカードを読めないこともある）。点数にするのは本文と self の誤りだけ
			n.log.Debug("public exchange: bad card skipped", "peer", node, "err", err)
			continue
		}
		id := inv.NodeID
		if id == n.id.NodeID || snap.IsBlocked(id) || n.recentlyPruned(id, now) {
			continue
		}
		if _, ok := findPeer(snap, id); ok {
			continue
		}
		np, err := n.peerFromInvite(id, inv.Name, inv.EdPub, inv.WGPub, n.cardEndpoints("", inv.Endpoints))
		if err != nil {
			n.log.Debug("public exchange: card skipped", "peer", node, "card", id, "err", err)
			continue
		}
		res, err := n.addPublicPeer(ctx, np, node, false)
		switch res {
		case addAdded:
			round.added++
			n.rememberCard(id, c, inv)
		case addFull, addClosed:
			// 枠が空かない・途中で扉が閉じた（公開モード OFF など）：この回りはもう足さない
			round.full = true
		default:
			n.log.Debug("public exchange: card not added", "peer", node, "card", id, "result", int(res), "err", err)
		}
	}
}

// servePublicPeers は相手の GET /aurora/v1/public/peers（4.14.5。core には取り次がない）。
// 公開モードが OFF なら 403（点数なし）。cards は、こちらの相手のうちやりとりしてよい（有効・未隔離）・オンラインで、
// 相手が公開モードで、相手のカードを覚えていて期限まで publicCardMinLeft 以上あり、依頼してきた相手でないもの
// （最後の心拍の新しい順、MaxPublicCards 件まで）。
func (n *Node) servePublicPeers(w http.ResponseWriter, peer store.Peer, snap store.State) {
	if !snap.Settings.PublicMode {
		writeError(w, http.StatusForbidden, "not public")
		return
	}
	own, err := n.ownCard(snap)
	if err != nil {
		n.log.Error("public mode: could not create own card", "err", err)
		unavailable(w)
		return
	}
	stats := n.statsByKey()
	now := n.now()
	type cand struct {
		card string
		hb   time.Time
	}
	var cs []cand
	for _, p := range snap.Peers {
		if p.NodeID == peer.NodeID || !n.peerOnline(snap, p, stats, now) {
			continue
		}
		n.mu.Lock()
		r := n.rt[p.NodeID]
		var c cand
		if r != nil && r.remotePublic && r.card != "" && r.cardExp-now.Unix() >= int64(publicCardMinLeft/time.Second) {
			c = cand{card: r.card, hb: r.lastHBRecv}
			if r.lastHBSent.After(c.hb) {
				c.hb = r.lastHBSent
			}
		}
		n.mu.Unlock()
		if c.card != "" {
			cs = append(cs, c)
		}
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].hb.After(cs[j].hb) })
	out := protocol.PublicPeers{Self: own, Cards: []string{}}
	size := len(own) + 64
	for _, c := range cs {
		if len(out.Cards) >= protocol.MaxPublicCards || size+len(c.card)+8 > protocol.MaxPublicPeersBytes {
			break
		}
		size += len(c.card) + 8
		out.Cards = append(out.Cards, c.card)
	}
	writeJSON(w, http.StatusOK, out)
}

// prunePublic は自動の相手の掃除（4.14.7。maintain から。全体が有効・孤立していないときに呼ばれ、公開モードが ON で
// 扉を開けたあとだけ）。消したら真。時間は、扉が閉じていたあいだ（公開モード OFF・全体が無効・孤立中）を数えない
// （最後に扉を開けた時刻 doorOpenedAt から数え直す。閉じているあいだ自動の相手はつながらないので）。
//   - 一度もつながっていない（verified_at が 0）で、足してから（扉を開けたのがあとならそこから）publicUnverifiedTTL を
//     過ぎた → 消す（紹介で足した相手は 1 時間は紹介で足さない）
//   - この edge が動いてから・足してから・扉を開けてから publicOfflineTTL 続けてオフライン → 消す（ブロックしない）
//   - 隔離して publicQuarantineTTL たった → 消してブロックの一覧に入れる（理由は隔離の理由）
//
// 隔離中の自動の相手は 3 つ目だけで扱う（1 つ目で先に消すとブロックの一覧に入らず、扉からすぐ足し直せるので）。
func (n *Node) prunePublic(snap store.State, stats map[[32]byte]tunnel.PeerStats, now time.Time) bool {
	// 設定は ON でも、まだ扉を開けていない（反映の前）なら doorOpenedAt が古いので待つ
	if !n.publicOpen(snap) || !n.doorOpen.Load() {
		return false
	}
	floor := n.doorOpenedFloor()
	type victim struct {
		id         string
		block      bool
		reason     string
		unverified bool
		remember   bool
		detail     string
	}
	var vs []victim
	nowUnix := now.Unix()
	for _, p := range snap.Peers {
		if !p.IsPublic() {
			continue
		}
		online := n.peerOnline(snap, p, stats, now)
		n.mu.Lock()
		r := n.rtLocked(p.NodeID)
		if online {
			r.lastOnline = now
		}
		since := r.lastOnline
		n.mu.Unlock()
		switch {
		case p.Quarantined:
			if p.QuarantinedAt > 0 && nowUnix-p.QuarantinedAt >= int64(publicQuarantineTTL/time.Second) {
				vs = append(vs, victim{id: p.NodeID, block: true, reason: p.QuarantineReason, detail: "quarantined for 24h; blocked"})
			}
		case n.peerQuarantined(p):
			// 保存に失敗した隔離（時刻が無い）は消さない
		case p.VerifiedAt == 0:
			if nowUnix-max(p.AddedAt, floor) > int64(publicUnverifiedTTL/time.Second) {
				// 扉で足した相手（introduced_by なし）は覚えない（evictLocked と同じ）
				vs = append(vs, victim{id: p.NodeID, unverified: true, remember: p.IntroducedBy != "", detail: "never connected within 10 minutes"})
			}
		case !online:
			for _, t := range []time.Time{n.started, time.Unix(p.AddedAt, 0), time.Unix(floor, 0)} {
				if since.Before(t) {
					since = t
				}
			}
			if now.Sub(since) >= publicOfflineTTL {
				vs = append(vs, victim{id: p.NodeID, detail: "offline for 24h"})
			}
		}
	}
	if len(vs) == 0 {
		return false
	}
	removed := map[string]bool{}
	err := n.st.Update(func(s *store.State) error {
		clear(removed)
		for _, v := range vs {
			for i := range s.Peers {
				q := &s.Peers[i]
				if q.NodeID != v.id || !q.IsPublic() {
					continue
				}
				// 見てから保存するまでに替わっていないこと（管理者が「残す」・解除した、つながった）
				if (v.block && !q.Quarantined) || (v.unverified && (q.VerifiedAt != 0 || q.Quarantined)) {
					break
				}
				s.Peers = append(s.Peers[:i], s.Peers[i+1:]...)
				if v.block {
					s.Block(v.id, v.reason, nowUnix)
				}
				removed[v.id] = true
				break
			}
		}
		if len(removed) == 0 {
			return errNoChange
		}
		return nil
	})
	if err != nil {
		if !errors.Is(err, errNoChange) {
			n.log.Error("public mode: prune failed", "err", err)
		}
		return false
	}
	for _, v := range vs {
		if !removed[v.id] {
			continue
		}
		n.forgetPeer(v.id)
		if v.remember {
			n.markPruned(v.id, now)
		}
		n.mon.Log(v.id, monitor.KindPublicPruned, v.detail)
		n.log.Info("public peer pruned", "peer", v.id, "reason", v.detail)
	}
	n.kick()
	return true
}

// ---- 内部 API（4.14.4・4.14.6。どちらも「ほか」の枠） ----

// originInvite は PeerStatus の origin の招待の相手（store には空で保存する）。
const originInvite = "invite"

// handlePublicJoin は POST /internal/v1/public/join {"endpoint":"tcp://host:port"}（管理者のアドレスで繋ぐ）。
func (n *Node) handlePublicJoin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, jerr := n.publicJoin(r.Context(), req.Endpoint, true)
	if jerr != nil {
		writeError(w, jerr.status, jerr.msg)
		return
	}
	n.applyAfterAdmin()
	n.writePeerStatus(w, id)
}

// handleUnblock は DELETE /internal/v1/public/blocked/{node}（ブロックの一覧から外す。無ければ 404）。
func (n *Node) handleUnblock(w http.ResponseWriter, nodeID string) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	err := n.st.Update(func(s *store.State) error {
		if !s.Unblock(nodeID) {
			return errNotFound
		}
		return nil
	})
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "not blocked")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "unblock failed")
		return
	}
	n.mon.Log(nodeID, monitor.KindInfo, "removed from the public block list")
	n.log.Info("public peer unblocked", "peer", nodeID)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
