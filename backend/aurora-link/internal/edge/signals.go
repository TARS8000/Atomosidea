package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 隔離の理由の決まった形（心拍の reports に載せるかの判断にも使う）。
const (
	reasonReportsSuffix       = " 鯖から隔離の知らせ"
	reasonPeerIsolatingPrefix = "相手が孤立化："
)

var errNoChange = errors.New("edge: no change")

// handleSignal は検査済みの知らせ（送り手 = peer）を受ける。
func (n *Node) handleSignal(peer store.Peer, sig protocol.Signal) {
	n.mu.Lock()
	r := n.rtLocked(peer.NodeID)
	r.lastHBRecv = n.now()
	r.remoteStatus = sig.Status
	r.remoteVersion = sig.Version
	n.mu.Unlock()

	switch sig.Type {
	case protocol.SignalIsolating:
		reason := sig.Reason
		if reason == "" {
			reason = "（理由なし）"
		}
		n.mon.Log(peer.NodeID, monitor.KindPeerIsolating, reason)
		n.quarantine(peer.NodeID, reasonPeerIsolatingPrefix+reason, false)
	case protocol.SignalHeartbeat:
		n.processReports(peer.NodeID, sig.Reports)
	}
}

// processReports は心拍の reports（送り手 by が最近隔離した相手）を扱う。
func (n *Node) processReports(by string, reports []protocol.Report) {
	snap := n.st.Snapshot()
	now := n.now()

	// 対象が自分のもの（毎回の心拍で丸ごと入れ替える）
	var us *protocol.Report
	for i := range reports {
		if reports[i].NodeID == n.id.NodeID {
			us = &reports[i]
			break
		}
	}
	logUs := false
	n.mu.Lock()
	if us != nil {
		prev, had := n.reportedUs[by]
		if !had || prev.Reason != us.Reason || prev.At != us.At {
			logUs = true
		}
		n.reportedUs[by] = reportedUs{Reason: us.Reason, At: us.At, Seen: now}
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
	current := map[string]bool{}
	for _, rep := range reports {
		target := rep.NodeID
		if target == n.id.NodeID || target == by || current[target] {
			continue
		}
		p, ok := findPeer(snap, target)
		if !ok {
			continue
		}
		current[target] = true
		count := n.mon.AddReport(by, target, rep.Reason)
		n.mu.Lock()
		seen := n.seenReports[by]
		if seen == nil {
			seen = map[string]bool{}
			n.seenReports[by] = seen
		}
		isNew := !seen[target]
		seen[target] = true
		n.mu.Unlock()
		if isNew {
			n.mon.Log(target, monitor.KindPeerReport, fmt.Sprintf("%s から：%s", by, rep.Reason))
		}
		if policy == store.AlertAuto && count >= snap.Settings.AlertThreshold && !n.peerQuarantined(p) {
			n.quarantine(target, fmt.Sprintf("%d%s", count, reasonReportsSuffix), true)
		}
	}
	// 知らせから消えた対象は「新しい」に戻す
	n.mu.Lock()
	for t := range n.seenReports[by] {
		if !current[t] {
			delete(n.seenReports[by], t)
		}
	}
	n.mu.Unlock()
}

// quarantine は相手を隔離する：保存し（失敗してもメモリで隔離を続ける）、WireGuard から外し、接続を捨てる。
// すでに隔離中なら何もしない。点数は残す。
// notify なら、外す前にその相手へ最後の心拍（reports にその相手だけ）を送り、「隔離された」と分かるようにする
// （隔離した側はすぐ WireGuard から外すので、ふだんの心拍では相手に届かない）。
func (n *Node) quarantine(nodeID, reason string, notify bool) {
	reason = protocol.SanitizeText(reason, protocol.MaxReasonRunes, false)
	at := n.now().Unix()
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
			return nil
		}
		return errNoChange
	})
	if errors.Is(err, errNoChange) {
		return
	}
	if err != nil {
		n.log.Error("could not save quarantine; keeping it in memory", "peer", nodeID, "err", err)
		n.mu.Lock()
		if _, had := n.memQuar[nodeID]; had {
			n.mu.Unlock()
			return
		}
		n.memQuar[nodeID] = reason
		n.mu.Unlock()
	}
	n.mon.Log(nodeID, monitor.KindQuarantine, reason)
	n.log.Warn("peer quarantined", "peer", nodeID, "reason", reason)
	if notify && target.NodeID == nodeID {
		// 知らせが済むまで（最大 3 秒）WireGuard には残すが、依頼にはもう答えない（peerActive が偽）
		n.goAsync(func(ctx context.Context) {
			n.sendFarewell(ctx, target, reason, at)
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
		Version: n.cfg.Version,
		Time:    n.now().Unix(),
		Reports: []protocol.Report{{NodeID: p.NodeID, Reason: reason, At: at}},
	})
	if err != nil {
		return
	}
	if err := n.postSignal(ctx, p, body, isolatingTimeout); err != nil {
		n.log.Debug("farewell to quarantined peer failed", "peer", p.NodeID, "err", err)
	}
}

// releasePeer は相手の隔離を解く（管理者）。点数と知らせを消し、WireGuard に戻す。
func (n *Node) releasePeer(nodeID string) (store.Peer, error) {
	var out store.Peer
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID == nodeID {
				s.Peers[i].Quarantined = false
				s.Peers[i].QuarantineReason = ""
				s.Peers[i].QuarantinedAt = 0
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
	n.mon.Reset(nodeID)
	n.mon.Log(nodeID, monitor.KindRelease, "released by admin")
	n.log.Info("peer released", "peer", nodeID)
	return out, nil
}

var errNotFound = errors.New("edge: not found")
