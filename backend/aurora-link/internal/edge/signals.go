package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 隔離の理由の決まった形（心拍の reports に載せるかの判断にも使う）。
const (
	reasonReportsSuffix       = " 鯖から隔離の知らせ"
	reasonPeerIsolatingPrefix = "相手が孤立化："

	// store.Peer.QuarantineKind の値（monitor.Kind のほか）
	kindReport    = "report"
	kindIsolating = "isolating"
	kindAdmin     = "admin"

	// reportSkew は知らせの時刻（at）がこちらの時計より先でもよい幅。これより先の時刻の知らせは数えない。
	// 管理者が解除した時刻にもこの幅を足して覚え、解除より前に隔離したという知らせでは隔離し直さない。
	reportSkew = 5 * time.Minute
	// reportedUsLogGap は同じ鯖からの「この鯖を隔離した」の記録の間隔（理由が替わり続けても埋めさせない）
	reportedUsLogGap = 10 * time.Minute
)

var errNoChange = errors.New("edge: no change")

// handleSignal は検査済みの知らせ（送り手 = peer）を受ける。
func (n *Node) handleSignal(peer store.Peer, sig protocol.Signal) {
	n.mu.Lock()
	r := n.rtLocked(peer.NodeID)
	r.lastHBRecv = n.now()
	r.remoteStatus = sig.Status
	r.remoteVersion = sig.Version
	// 心拍ごとに置き換える（apps の無い心拍・孤立の知らせは「見せていない」）
	r.remoteApps = sig.Type == protocol.SignalHeartbeat && sig.Apps
	// チームも同じ（teams の無い心拍・孤立の知らせは「見せていない」。4.15.1）
	r.remoteTeams = sig.Type == protocol.SignalHeartbeat && sig.Teams
	// 音楽も同じ（music の無い心拍・孤立の知らせは「見せていない」。音楽を知らない古い版の相手も送らない。4.16.1）
	r.remoteMusic = sig.Type == protocol.SignalHeartbeat && sig.Music
	// 自動公開モードか（4.14.5。public の無い心拍・孤立の知らせは「公開でない」）
	r.remotePublic = sig.Type == protocol.SignalHeartbeat && sig.Public
	// ログイン共有（Docs/AuroraLogin.md。表示だけ）
	r.remoteLogin = sig.Type == protocol.SignalHeartbeat && sig.Login
	// 引っ越しの形を知っているか（Docs/AuroraLoginMove.md 6.6。版の印なので、孤立の知らせでも置き換える）
	r.remoteLoginMove = sig.LoginMove
	// 閉鎖の予告の形を知っているか（6.4。同じく版の印）
	r.remoteLoginClose = sig.LoginClose
	// ホームを増やすの形を知っているか（Docs/AuroraLoginMultiHome.md 7.7。同じく版の印）
	r.remoteLoginMultiHome = sig.LoginMultiHome
	// 許可の確かめの name を知っているか（Docs/AuroraLoginIdServer.md 1.6。同じく版の印）
	r.remoteLoginName = sig.LoginName
	// ID 鯖のログイン画面へ飛んで戻る形を知っているか（Docs/AuroraLoginIdServer.md 1.5。同じく版の印）
	r.remoteLoginRedirect = sig.LoginRedirect
	n.mu.Unlock()

	switch sig.Type {
	case protocol.SignalIsolating:
		reason := sig.Reason
		if reason == "" {
			reason = "（理由なし）"
		}
		n.mon.Log(peer.NodeID, monitor.KindPeerIsolating, reason)
		n.quarantine(peer.NodeID, reasonPeerIsolatingPrefix+reason, kindIsolating, false)
	case protocol.SignalHeartbeat:
		n.processReports(peer.NodeID, sig.Reports)
	}
}

// reportTargets は知らせの node_id（対象のノード ID か、protocol.ReportTag の印）から対象を引く表
// （自分と登録した相手だけ。知らない対象は引けない）。
func (n *Node) reportTargets(snap store.State, by string) map[string]string {
	m := make(map[string]string, 2*len(snap.Peers)+2)
	m[n.id.NodeID] = n.id.NodeID
	m[protocol.ReportTag(n.id.NodeID, by)] = n.id.NodeID
	for _, p := range snap.Peers {
		m[p.NodeID] = p.NodeID
		m[protocol.ReportTag(p.NodeID, by)] = p.NodeID
	}
	return m
}

// processReports は心拍の reports（送り手 by が最近隔離した相手）を扱う。
// reports は by の今の知らせの全部として扱う：前の心拍にあって今回ない対象の票は消す（取り下げ）。
// 数えるのは、今つないでいる（有効・未隔離の）鯖の票だけ。管理者が解いた相手については、
// 解いた時刻より後に隔離したという知らせだけを数える。
func (n *Node) processReports(by string, reports []protocol.Report) {
	snap := n.st.Snapshot()
	now := n.now()
	targets := n.reportTargets(snap, by)
	maxAt := now.Add(reportSkew).Unix()

	// 対象が自分のもの（毎回の心拍で丸ごと入れ替える）
	var us *protocol.Report
	for i := range reports {
		if targets[reports[i].NodeID] == n.id.NodeID {
			us = &reports[i]
			break
		}
	}
	logUs := false
	n.mu.Lock()
	if us != nil {
		prev, had := n.reportedUs[by]
		last, logged := n.usLogged[by]
		entry := reportedUs{Reason: us.Reason, At: us.At, Seen: now, Logged: last}
		// 記録は初めての知らせと、理由が替わったときだけ。同じ鯖からは、知らせを出したり消したりされても
		// reportedUsLogGap に 1 回まで（最後に記録した時刻は知らせが消えても usLogged に残す）
		if (!had || prev.Reason != us.Reason) && (!logged || now.Sub(last) >= reportedUsLogGap) {
			logUs = true
			entry.Logged = now
			n.usLogged[by] = now
		}
		n.reportedUs[by] = entry
	} else {
		delete(n.reportedUs, by)
	}
	n.mu.Unlock()
	if logUs {
		n.mon.Log(by, monitor.KindReportedUs, us.Reason)
		n.log.Warn("another node reports that it quarantined this node", "by", by, "reason", us.Reason)
	}

	policy := snap.Settings.AlertPolicy
	if policy != store.AlertWarn && policy != store.AlertAuto {
		return
	}
	if rp, ok := findPeer(snap, by); !ok || !n.peerActive(snap, rp) {
		return
	}
	current := map[string]bool{}
	for _, rep := range reports {
		target := targets[rep.NodeID]
		if target == "" || target == n.id.NodeID || target == by || current[target] {
			continue
		}
		p, ok := findPeer(snap, target)
		if !ok {
			continue
		}
		if rep.At > maxAt || (p.ReleasedAt > 0 && rep.At <= p.ReleasedAt) {
			// 先の時刻の知らせ・管理者が解く前の隔離の知らせは数えない
			continue
		}
		current[target] = true
		n.mon.AddReport(by, target, rep.Reason)
		n.mu.Lock()
		seen := n.seenReports[by]
		if seen == nil {
			seen = map[string]time.Time{}
			n.seenReports[by] = seen
		}
		last, had := seen[target]
		isNew := !had || now.Sub(last) >= reportWindow
		if isNew {
			seen[target] = now
		}
		v := n.votes[by]
		if v == nil {
			v = map[string]bool{}
			n.votes[by] = v
		}
		v[target] = true
		n.mu.Unlock()
		if isNew {
			n.mon.Log(target, monitor.KindPeerReport, fmt.Sprintf("%s から：%s", by, rep.Reason))
		}
		count := n.activeReporters(snap, target)
		if policy == store.AlertAuto && count >= snap.Settings.AlertThreshold && !n.peerQuarantined(p) {
			n.quarantine(target, fmt.Sprintf("%d%s", count, reasonReportsSuffix), kindReport, true)
		}
	}
	// 知らせから消えた対象の票は取り下げる
	var gone []string
	n.mu.Lock()
	for t := range n.votes[by] {
		if !current[t] {
			gone = append(gone, t)
			delete(n.votes[by], t)
		}
	}
	n.mu.Unlock()
	for _, t := range gone {
		n.mon.RetractReport(by, t)
	}
}

// activeReporters は target を知らせてきた鯖のうち、今つないでいる（登録済み・有効・未隔離の）招待の相手の数。
// 自動の相手（4.14.8）の知らせは記録（peer_report）するが票に数えない：鍵はだれでも作れるので、知らない鯖を
// いくつも作って扉からつなぎ、正しい相手を隔離させられないように。「残す」で招待の相手にしたら数える。
func (n *Node) activeReporters(snap store.State, target string) int {
	c := 0
	for by := range n.mon.Reports(target) {
		if p, ok := findPeer(snap, by); ok && !p.IsPublic() && n.peerActive(snap, p) {
			c++
		}
	}
	return c
}

// forgetVotesBy は nodeID が送ってきた票を消す（その鯖を隔離・無効にしたとき）。
func (n *Node) forgetVotesBy(nodeID string) {
	n.mon.ForgetReporter(nodeID)
	n.mu.Lock()
	delete(n.votes, nodeID)
	n.mu.Unlock()
}

// quarantine は相手を隔離する：保存し（失敗してもメモリで隔離を続ける）、WireGuard から外し、接続を捨てる。
// すでに隔離中なら何もしない。点数は残す。kind は隔離のきっかけ（心拍の reports に載せるかを決める）。
// notify なら、外す前にその相手へ最後の心拍（reports にその相手だけ）を送り、「隔離された」と分かるようにする
// （隔離した側はすぐ WireGuard から外すので、ふだんの心拍では相手に届かない）。
func (n *Node) quarantine(nodeID, reason, kind string, notify bool) {
	n.quarantineGen(nodeID, reason, kind, notify, 0, false)
}

// quarantineGen は quarantine に「点数を付けた時点の解除の回数 gen」を付けたもの。checkGen なら、
// その後に管理者が解いていたら（解除の回数が替わっていたら）隔離しない。
func (n *Node) quarantineGen(nodeID, reason, kind string, notify bool, gen uint64, checkGen bool) {
	reason = protocol.SanitizeText(reason, protocol.MaxReasonRunes, false)
	at := n.now().Unix()
	n.quarMu.Lock()
	if checkGen {
		n.mu.Lock()
		changed := n.relGen[nodeID] != gen
		n.mu.Unlock()
		if changed {
			n.quarMu.Unlock()
			return
		}
	}
	var target store.Peer
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID != nodeID {
				continue
			}
			if s.Peers[i].Quarantined {
				return errNoChange
			}
			target = s.Peers[i]
			s.Peers[i].Quarantined = true
			s.Peers[i].QuarantineReason = reason
			s.Peers[i].QuarantinedAt = at
			s.Peers[i].QuarantineKind = protocol.SanitizeText(kind, 64, false)
			return nil
		}
		return errNoChange
	})
	if errors.Is(err, errNoChange) {
		n.quarMu.Unlock()
		return
	}
	if err != nil {
		n.log.Error("could not save quarantine; keeping it in memory", "peer", nodeID, "err", err)
		n.mu.Lock()
		if _, had := n.memQuar[nodeID]; had {
			n.mu.Unlock()
			n.quarMu.Unlock()
			return
		}
		n.memQuar[nodeID] = reason
		n.mu.Unlock()
	}
	n.quarMu.Unlock()
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：外す前に、相手にいるこの鯖の人・この鯖にいる相手の人のログインを切る。
	// remote_login は下で忘れるので先に読む。相手が自分で孤立化を知らせてきた（もう依頼を受けない）・
	// 鍵が食い違う（相手が本物か分からない）ときは、相手には送らない
	var plan loginEndPlan
	if target.NodeID == nodeID {
		plan = n.planLoginEnd(target)
		if kind == kindIsolating || kind == string(monitor.KindIdentityMismatch) {
			plan.remote = false
		}
	}
	// 隔離した鯖の票はもう数えない。「アプリ・チームを見せている」も忘れる（4.13.1・4.15.1）
	n.forgetVotesBy(nodeID)
	n.forgetRemoteShares(nodeID)
	n.mon.Log(nodeID, monitor.KindQuarantine, reason)
	n.log.Warn("peer quarantined", "peer", nodeID, "reason", reason)
	if (notify || plan.remote || plan.local) && target.NodeID == nodeID {
		// 知らせが済むまで（ログインの知らせは最長 約 12 秒、心拍は最大 3 秒）WireGuard には残すが、
		// 依頼にはもう答えない（peerActive が偽）
		n.goAsync(func(ctx context.Context) {
			plan.run(ctx, n, "隔離")
			if notify {
				n.sendFarewell(ctx, target, reason, at)
			}
			n.dropClient(nodeID)
			n.kick()
		})
		return
	}
	n.dropClient(nodeID)
	n.kick()
}

// sendFarewell は隔離した相手に、その相手だけを reports に載せた心拍を送る（失敗してもよい）。
func (n *Node) sendFarewell(ctx context.Context, p store.Peer, reason string, at int64) {
	snap := n.st.Snapshot()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		return
	}
	body, err := json.Marshal(protocol.Signal{
		Type:    protocol.SignalHeartbeat,
		NodeID:  n.id.NodeID,
		Status:  protocol.StatusOK,
		Version: peerVersion(n.cfg.Version),
		Time:    n.now().Unix(),
		Reports: []protocol.Report{{NodeID: protocol.ReportTag(p.NodeID, n.id.NodeID), Reason: reason, At: at}},
		Public:  snap.Settings.PublicMode,
	})
	if err != nil {
		return
	}
	if err := n.postSignal(ctx, p, body, isolatingTimeout); err != nil {
		n.log.Debug("farewell to quarantined peer failed", "peer", p.NodeID, "err", err)
	}
}

// releasePeer は相手の隔離を解く（管理者）。点数と知らせを消し、WireGuard に戻す。
// 解いた時刻（＋reportSkew）を覚え、それより前に隔離したという知らせではまた隔離しない。
// 点数を消してから隔離の印を消し、そのあいだに古い点数で隔離し直されないよう quarMu と解除の回数で順を守る。
func (n *Node) releasePeer(nodeID string) (store.Peer, error) {
	n.quarMu.Lock()
	defer n.quarMu.Unlock()
	if _, ok := n.st.Peer(nodeID); !ok {
		return store.Peer{}, errNotFound
	}
	n.mu.Lock()
	n.relGen[nodeID]++
	n.mu.Unlock()
	n.mon.Reset(nodeID)
	releasedAt := n.now().Add(reportSkew).Unix()
	var out store.Peer
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID == nodeID {
				s.Peers[i].Unquarantine()
				s.Peers[i].ReleasedAt = max(releasedAt, 0)
				out = s.Peers[i]
				return nil
			}
		}
		return errNotFound
	})
	if err != nil {
		return store.Peer{}, err
	}
	n.mu.Lock()
	delete(n.memQuar, nodeID)
	n.mu.Unlock()
	n.mon.Log(nodeID, monitor.KindRelease, "released by admin")
	n.log.Info("peer released", "peer", nodeID)
	return out, nil
}

var errNotFound = errors.New("edge: not found")
