package edge

// 共通ログイン（Docs/AuroraLogin.md 5.1）：相手とのつながりを切る（隔離・停止・削除）とき、
// 相手にいる「この鯖を家にする人」のログインと、この鯖にいる「相手を家にする人」のログインを、すぐ切る。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// loginEndTries は相手へ知らせる回数、loginEndWaits はそのあいだの待ち、loginEndTimeout は 1 回の上限。
// 合わせて最長 約 12 秒（管理者の停止・削除はこのあいだ待つ）。テストで縮める。
var (
	loginEndTries   = 3
	loginEndWaits   = []time.Duration{time.Second, 2 * time.Second}
	loginEndTimeout = 3 * time.Second
	// loginLocalEndTimeout はこの鯖の auth-service に切らせるときの上限。相手への知らせ（最長 約 12 秒）と合わせて
	// core の edgeAdminTimeout（20 秒）より短くする（core が 504 を返したのに edge では外れた、とならないように）
	loginLocalEndTimeout = 3 * time.Second
)

// loginEndPlan は相手 p とのつながりを切る前に、何を切るか：
// remote は相手へ知らせるか（相手が hello・心拍で login を名乗っている）、local はこの鯖の auth-service に切らせるか
// （この鯖でその相手とのログイン共有がオン）。
type loginEndPlan struct {
	peer   store.Peer
	remote bool
	local  bool
}

// planLoginEnd は相手を外す直前に呼ぶ（forgetRemoteShares の前。remote_login を忘れる前に読む）。
func (n *Node) planLoginEnd(p store.Peer) loginEndPlan {
	_, on := n.remoteLoginState(p.NodeID)
	return loginEndPlan{peer: p, remote: on, local: p.AllowLogin}
}

// run は知らせと、この鯖の側の切断を行う。相手へは外す前に送ること（外したあとは届かない）。
func (pl loginEndPlan) run(ctx context.Context, n *Node, why string) {
	if pl.remote {
		n.endPeerLogins(ctx, pl.peer, why)
	}
	if pl.local {
		n.endLocalLogins(ctx, pl.peer.NodeID, why)
	}
}

// endPeerLogins は相手に DELETE /aurora/v1/login/sessions を送る（少し送り直す）。届かなければ出来事に残す。
func (n *Node) endPeerLogins(ctx context.Context, p store.Peer, why string) bool {
	route := protocol.LoginRoute{Kind: protocol.LoginSessions}
	last := "canceled"
tries:
	for i := 0; i < loginEndTries; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				break tries
			case <-time.After(loginEndWaits[min(i-1, len(loginEndWaits)-1)]):
			}
		}
		c, cancel := context.WithTimeout(ctx, loginEndTimeout)
		status, _, err := n.loginToPeer(c, p, route, http.MethodDelete, nil, protocol.MaxLoginRespBytes)
		cancel()
		switch {
		case err != nil:
			last = err.Error()
		case status == http.StatusNoContent:
			n.mon.Log(p.NodeID, monitor.KindLoginEnd, "相手にいるこの鯖の人のログインを切った（"+why+"）")
			return true
		case status == http.StatusForbidden || status == http.StatusNotFound:
			// 相手の側でログイン共有がオフ・相手がこの鯖を知らない：相手にこの鯖の人のログインは無い
			n.mon.Log(p.NodeID, monitor.KindLoginEnd, fmt.Sprintf("相手にこの鯖の人のログインは無い（%d。%s）", status, why))
			return true
		default:
			last = fmt.Sprintf("status %d", status)
		}
	}
	n.mon.Log(p.NodeID, monitor.KindLoginEndFailed, "相手に届かず、相手にいるこの鯖の人のログインを切れなかった（"+why+"。"+last+"）")
	n.log.Warn("could not tell peer to end logins", "peer", p.NodeID, "err", last)
	return false
}

// errLocalLoginEnd は core・auth-service が切る依頼を受けなかったこと。errLoginOff はこの鯖で共通ログインを使っていないこと。
var (
	errLocalLoginEnd = errors.New("edge: local login end failed")
	errLoginOff      = errors.New("edge: login sharing is not configured here")
)

// endLocalLogins はこの鯖の auth-service に、nodeID を家にする人のセッションを消させる
// （core の export に、その相手から来た依頼と同じ形で送る。X-Aurora-Peer はこの edge が決める）。
func (n *Node) endLocalLogins(ctx context.Context, nodeID, why string) {
	err := n.localLoginEnd(ctx, nodeID)
	if errors.Is(err, errLoginOff) {
		// この鯖では共通ログインを使っていない（core に auth-service の鍵が無い）：切るものは無い
		return
	}
	if err != nil {
		n.mon.Log(nodeID, monitor.KindLoginEndFailed, "この鯖にいる相手の人のログインを切れなかった（"+why+"。"+err.Error()+"）")
		n.log.Warn("could not end local logins of peer's users", "peer", nodeID, "err", err)
		return
	}
	n.mon.Log(nodeID, monitor.KindLoginEnd, "この鯖にいる相手の人のログインを切った（"+why+"）")
}

func (n *Node) localLoginEnd(ctx context.Context, nodeID string) error {
	if n.coreURL == nil {
		return errLocalLoginEnd
	}
	ctx, cancel := context.WithTimeout(ctx, loginLocalEndTimeout)
	defer cancel()
	u := *n.coreURL
	u.Path = "/export/v1/" + protocol.LoginRoute{Kind: protocol.LoginSessions}.Rest()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), http.NoBody)
	if err != nil {
		return err
	}
	req.Header = http.Header{}
	req.Header.Set(protocol.HeaderInternalKey, n.cfg.InternalKey)
	req.Header.Set(protocol.HeaderPeer, nodeID)
	req.Header.Set("User-Agent", userAgent)
	resp, err := n.coreHTTP.Do(req)
	if err != nil {
		return errLocalLoginEnd
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxLoginRespBytes))
	if resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(string(data), `"login_unavailable"`) {
		return errLoginOff
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%w: status %d", errLocalLoginEnd, resp.StatusCode)
	}
	return nil
}

// endAllLogins は、つながっている相手全員とのつながりを一度に切るとき（Aurora-Link 全体をオフにする・孤立化）に使う。
// remote なら、login を名乗った相手へ並べて知らせる（外す前に呼ぶ）。local なら、この鯖にいる相手の人のログインを切る。
func (n *Node) endAllLogins(ctx context.Context, snap store.State, why string, remote, local bool) {
	var plans []loginEndPlan
	for _, p := range snap.Peers {
		if !n.peerActive(snap, p) {
			continue
		}
		pl := n.planLoginEnd(p)
		pl.remote = pl.remote && remote
		pl.local = pl.local && local
		if pl.remote || pl.local {
			plans = append(plans, pl)
		}
	}
	sem := make(chan struct{}, heartbeatParallel)
	var wg sync.WaitGroup
	for _, pl := range plans {
		wg.Add(1)
		sem <- struct{}{}
		go func(pl loginEndPlan) {
			defer wg.Done()
			defer func() { <-sem }()
			pl.run(ctx, n, why)
		}(pl)
	}
	wg.Wait()
}
