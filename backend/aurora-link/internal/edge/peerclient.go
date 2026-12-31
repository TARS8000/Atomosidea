package edge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 相手への依頼の上限。
const (
	peerDialTimeout       = 10 * time.Second
	peerHeaderTimeout     = 15 * time.Second
	heartbeatTimeout      = 10 * time.Second
	isolatingTimeout      = 3 * time.Second
	heartbeatParallel     = 8
	maxSignalRespDrain    = 4 << 10
	peerMaxConnsPerHost   = peerConcurrency
	peerMaxResponseHeader = 16 << 10
)

// peerClient は相手ごとの HTTP の利用者（トンネルの中の mTLS、鍵のピン留め）。
type peerClient struct {
	edPub  string
	tunIP  netip.Addr
	client *http.Client
	tr     *http.Transport
}

// clientFor は相手の利用者を返す（無ければ作る。鍵かアドレスが替わっていれば作り直す）。
func (n *Node) clientFor(p store.Peer) (*http.Client, error) {
	ip, _, ok := n.tunnelIPOf(p.WGPub)
	if !ok {
		return nil, errors.New("edge: bad peer wg key")
	}
	ed, err := identity.DecodeEdPub(p.EdPub)
	if err != nil {
		return nil, errors.New("edge: bad peer ed25519 key")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if c := n.clients[p.NodeID]; c != nil {
		if c.edPub == p.EdPub && c.tunIP == ip {
			return c.client, nil
		}
		c.tr.CloseIdleConnections()
	}
	nodeID := p.NodeID
	tlsCfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{n.cert},
		InsecureSkipVerify:     true, // 証明書の連鎖ではなく、下の VerifyPeerCertificate で鍵そのものを確かめる
		ServerName:             nodeID,
		NextProtos:             []string{"http/1.1"},
		SessionTicketsDisabled: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			return n.verifyPinned(nodeID, ed, raw)
		},
	}
	addr := netip.AddrPortFrom(ip, protocol.TunnelHTTPSPort)
	tun := n.tun
	tr := &http.Transport{
		Proxy: nil,
		// 行き先は常にこの相手のトンネルのアドレス（URL のホストは使わない）
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dctx, cancel := context.WithTimeout(ctx, peerDialTimeout)
			defer cancel()
			raw, err := tun.DialContext(dctx, addr)
			if err != nil {
				return nil, err
			}
			tc := tls.Client(raw, tlsCfg)
			if err := tc.HandshakeContext(dctx); err != nil {
				raw.Close()
				return nil, err
			}
			if p := tc.ConnectionState().NegotiatedProtocol; p != "" && p != "http/1.1" {
				tc.Close()
				return nil, errors.New("edge: unexpected alpn")
			}
			return tc, nil
		},
		TLSNextProto:       map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/2 を使わない
		ForceAttemptHTTP2:  false,
		DisableCompression: true,
		// 接続を使い回す（相手は接続の作り方の回数を数える）
		MaxIdleConns:           peerMaxConnsPerHost,
		MaxIdleConnsPerHost:    peerMaxConnsPerHost,
		MaxConnsPerHost:        peerMaxConnsPerHost,
		IdleConnTimeout:        60 * time.Second,
		ResponseHeaderTimeout:  peerHeaderTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: peerMaxResponseHeader,
	}
	c := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	n.clients[nodeID] = &peerClient{edPub: p.EdPub, tunIP: ip, client: c, tr: tr}
	return c, nil
}

// dropClient は相手の利用者を捨てる（待っている接続を閉じる）。
func (n *Node) dropClient(nodeID string) {
	n.mu.Lock()
	c := n.clients[nodeID]
	delete(n.clients, nodeID)
	n.mu.Unlock()
	if c != nil {
		c.tr.CloseIdleConnections()
	}
}

func (n *Node) dropAllClients() {
	n.mu.Lock()
	cs := n.clients
	n.clients = map[string]*peerClient{}
	n.mu.Unlock()
	for _, c := range cs {
		c.tr.CloseIdleConnections()
	}
}

func peerURL(p store.Peer, route protocol.Route) string {
	return "https://" + p.NodeID + ".aurora" + route.Path()
}

// peerGet は相手の GET /aurora/v1/{rest}（新しい依頼。ヘッダーは User-Agent だけ）。
func (n *Node) peerGet(ctx context.Context, p store.Peer, route protocol.Route, q string) (*http.Response, error) {
	c, err := n.clientFor(p)
	if err != nil {
		return nil, err
	}
	u := peerURL(p, route)
	// 一覧の検索語（動画・ゲーム・静的サイト・チーム・音楽。core と edge で CleanQuery 済み）
	if hasQuery(route.Kind) && q != "" {
		u += "?q=" + url.QueryEscape(q)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header = http.Header{}
	req.Header.Set("User-Agent", userAgent)
	return c.Do(req)
}

// postSignal は相手に知らせ（心拍・孤立）を送る。
func (n *Node) postSignal(ctx context.Context, p store.Peer, body []byte, timeout time.Duration) error {
	c, err := n.clientFor(p)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerURL(p, protocol.Route{Kind: protocol.KindSignals}), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = http.Header{}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSignalRespDrain))
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("edge: signal status %d", resp.StatusCode)
	}
	return nil
}

// sendHeartbeats は有効な相手全員に心拍を送る（並行、各 heartbeatTimeout まで）。
func (n *Node) sendHeartbeats(ctx context.Context) {
	snap := n.st.Snapshot()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		return
	}
	sig := protocol.Signal{
		Type:    protocol.SignalHeartbeat,
		NodeID:  n.id.NodeID,
		Status:  protocol.StatusOK,
		Version: peerVersion(n.cfg.Version),
		Time:    n.now().Unix(),
		Reports: n.ownReports(snap),
		// 自動公開モードか（4.14.5。全員に同じ）
		Public: snap.Settings.PublicMode,
		// この版は引っ越しの形を知っている（Docs/AuroraLoginMove.md 6.6。全員に同じ）
		LoginMove: true,
		// 閉鎖の予告（closing_at）も知っている（Docs/AuroraLoginMove.md 6.4）
		LoginClose: true,
		// ホームを増やす（add_home・homes・login/homes）も知っている（Docs/AuroraLoginMultiHome.md 7.7）
		LoginMultiHome: true,
		// 許可の確かめの name（ホームでの表示名）も知っている（Docs/AuroraLoginIdServer.md 1.6）
		LoginName: true,
		// ID 鯖のログイン画面へ飛んで戻る形（証明の ret）を受ける。ID 鯖だけ（AURORA_LOGIN_REDIRECT=1。Docs/AuroraLoginIdServer.md 1.5.1）
		LoginRedirect: n.cfg.LoginRedirect,
	}
	// アプリ・チーム・音楽を見せる相手には apps・teams・music を付けた心拍（相手ごとに違う。4.13.1・4.15.1・4.16.1）。
	// ログイン共有（login。Docs/AuroraLogin.md）も相手ごと。bodies[apps][teams][music][login] の 16 通りを先に作る
	var bodies [2][2][2][2][]byte
	for i, a := range []bool{false, true} {
		for j, t := range []bool{false, true} {
			for k, m := range []bool{false, true} {
				for l, lg := range []bool{false, true} {
					sig.Apps, sig.Teams, sig.Music, sig.Login = a, t, m, lg
					b, err := json.Marshal(sig)
					if err != nil {
						return
					}
					bodies[i][j][k][l] = b
				}
			}
		}
	}
	sem := make(chan struct{}, heartbeatParallel)
	var wg sync.WaitGroup
	for _, p := range snap.Peers {
		if !n.peerActive(snap, p) {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		b := bodies[b2i(n.appsShared(snap, p))][b2i(n.teamsShared(snap, p))][b2i(n.musicShared(snap, p))][b2i(n.loginShared(snap, p))]
		wg.Add(1)
		go func(p store.Peer, b []byte) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := n.postSignal(ctx, p, b, heartbeatTimeout); err != nil {
				n.log.Debug("heartbeat failed", "peer", p.NodeID, "err", err)
				return
			}
			n.mu.Lock()
			n.rtLocked(p.NodeID).lastHBSent = n.now()
			n.mu.Unlock()
		}(p, b)
	}
	wg.Wait()
}

// reportableKinds は心拍の reports に載せる（ほかの鯖に知らせる）隔離のきっかけ。正しい鯖では起こらない、
// はっきりした不正の兆候だけ。相手の鯖の不調・混雑（bad_status・rate_limited）、読めない依頼、ほかの鯖の知らせ、
// 相手の孤立による隔離は載せない（1 つの鯖の不調が鯖から鯖へ広がらないように）。
var reportableKinds = map[string]bool{
	string(monitor.KindTraversal):        true,
	string(monitor.KindUnknownPath):      true,
	string(monitor.KindBadMethod):        true,
	string(monitor.KindOversizeReq):      true,
	string(monitor.KindBadSignal):        true,
	string(monitor.KindIdentityMismatch): true,
	string(monitor.KindInvalidResponse):  true,
	string(monitor.KindOversizeResp):     true,
}

// quarantineKindOf は隔離のきっかけの種類（古い state.json では理由の文から読む）。
func quarantineKindOf(p store.Peer) string {
	if p.QuarantineKind != "" {
		return p.QuarantineKind
	}
	switch r := p.QuarantineReason; {
	case strings.HasSuffix(r, reasonReportsSuffix):
		return kindReport
	case strings.HasPrefix(r, reasonPeerIsolatingPrefix):
		return kindIsolating
	case strings.HasPrefix(r, "点数 "):
		if i := strings.LastIndex(r, "（"); i >= 0 {
			return strings.TrimSuffix(r[i+len("（"):], "）")
		}
	}
	return ""
}

// ownReports は心拍に載せる「24 時間以内にこちらが隔離した相手」（新しい順、最大 32 件）。
// 載せるのは reportableKinds で隔離した、一度は鍵のピン留めの mTLS が通った相手だけ（WireGuard の鍵を
// 他人のものにした招待の相手は、鍵の食い違いで隔離しても知らせない）。対象は ReportTag の印で送り、
// 理由は決まった形（「点数 N（種類）」）だけ。
func (n *Node) ownReports(snap store.State) []protocol.Report {
	since := n.now().Add(-reportWindow).Unix()
	var out []protocol.Report
	for _, p := range snap.Peers {
		if !p.Quarantined || p.QuarantinedAt < since || p.VerifiedAt == 0 {
			continue
		}
		kind := quarantineKindOf(p)
		if !reportableKinds[kind] {
			continue
		}
		out = append(out, protocol.Report{
			NodeID: protocol.ReportTag(p.NodeID, n.id.NodeID),
			Reason: "点数（" + kind + "）",
			At:     p.QuarantinedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	if len(out) > protocol.MaxReports {
		out = out[:protocol.MaxReports]
	}
	return out
}

// peerVersion は相手に見せる版（"1.4.2-abc" → "1.4"。細かい版で狙われないように）。
func peerVersion(v string) string {
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	if parts := strings.SplitN(v, ".", 3); len(parts) > 2 {
		v = parts[0] + "." + parts[1]
	}
	if v == "" {
		v = "dev"
	}
	return v
}

// broadcastIsolating は有効な相手全員に「孤立します」を送る（並行、各 isolatingTimeout まで）。
// 理由は入口の種類（admin・cli・tripwire:<名前>）だけを送り、自由な文（トリップワイヤーの接続元の
// アドレス・パスなど）はこの鯖の記録にだけ残す。
func (n *Node) broadcastIsolating(snap store.State, source string) {
	sig := protocol.Signal{
		Type:    protocol.SignalIsolating,
		NodeID:  n.id.NodeID,
		Status:  protocol.StatusIsolating,
		Reason:  protocol.SanitizeText("孤立化（"+source+"）", protocol.MaxReasonRunes, false),
		Version: peerVersion(n.cfg.Version),
		Time:    n.now().Unix(),
	}
	body, err := json.Marshal(sig)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, p := range snap.Peers {
		if !n.peerActive(snap, p) {
			continue
		}
		wg.Add(1)
		go func(p store.Peer) {
			defer wg.Done()
			if err := n.postSignal(n.ctx, p, body, isolatingTimeout); err != nil {
				n.log.Warn("isolating signal failed", "peer", p.NodeID, "err", err)
			}
		}(p)
	}
	wg.Wait()
}

// b2i は false を 0、true を 1 にする（心拍の本文の表を引く）。
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
