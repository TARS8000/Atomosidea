package edge

// 共通ログインの口（Docs/AuroraLogin.md 3.3）。
//
//   - 相手から来る依頼（serveLogin）：鯖A として、鯖B のログインの要求・結果の読み取り・許可の確かめを受け、core の
//     export に取り次ぐ（core はさらに auth-service に取り次ぐ）。中身（証明の署名）は見ない。
//   - core からの取り次ぎ（handleLoginRelay）：鯖B として、この鯖の auth-service の依頼を相手に送る。
//
// どちらも「その相手とのログイン共有がこちらでオン」（loginShared：招待の相手・有効・未隔離）が要る。
// 相手の側のオンは相手の edge が見る（こちらが受け取る remote_login は表示だけに使う）。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tunnel"
)

const (
	loginUpstreamTimeout = 8 * time.Second
	loginPeerTimeout     = 8 * time.Second
)

// loginLimits は相手ごと・口ごとの回数（1 秒あたり・最大）。Docs/AuroraLogin.md 3.3。
var loginLimits = map[protocol.LoginKind]struct {
	rate  float64
	burst int
}{
	protocol.LoginKey:      {1, 10},
	protocol.LoginRequests: {1, 10},
	protocol.LoginRequest:  {5, 20},
	protocol.LoginGrant:    {5, 50},
	protocol.LoginSessions: {1, 5},
	// 引っ越しの証明の受け取り（Docs/AuroraLoginMove.md 6.6）
	protocol.LoginMove: {1, 10},
	// ホームの組の相手の状態と証明（Docs/AuroraLoginMultiHome.md 7.7）
	protocol.LoginHome: {1, 10},
}

// loginLimiter は口ごとの回数の上限（相手ごと）。
func (n *Node) loginLimiter(k protocol.LoginKind) limiter {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.loginRL == nil {
		n.loginRL = map[protocol.LoginKind]limiter{}
	}
	l := n.loginRL[k]
	if l == nil {
		lim := loginLimits[k]
		l = monitor.NewRateLimiter(lim.rate, lim.burst)
		n.loginRL[k] = l
	}
	return l
}

// serveLogin は相手からの共通ログインの依頼（servePeer から。相手の確認とパスの文字の検査は済んでいる）。
func (n *Node) serveLogin(w http.ResponseWriter, r *http.Request, peer store.Peer, rest string) {
	id := peer.NodeID
	route, ok := protocol.ParseLoginPath(rest)
	if !ok {
		n.score(id, monitor.KindUnknownPath, protocol.PathPrefix+rest)
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !route.Allows(r.Method) {
		n.score(id, monitor.KindBadMethod, r.Method+" "+route.Kind.String())
		w.Header().Set("Allow", route.AllowHeader())
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !n.rl.Allow(id) {
		n.score(id, monitor.KindRateLimited, route.Kind.String())
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	release, ok := n.acquirePeerSlot(id)
	if !ok {
		n.score(id, monitor.KindRateLimited, "too many concurrent requests")
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	defer release()
	if !n.loginLimiter(route.Kind).Allow(id) {
		n.score(id, monitor.KindRateLimited, "too many "+route.Kind.String())
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	var body []byte
	addHome := false
	if r.Method == http.MethodPost {
		if r.ContentLength > protocol.MaxLoginBodyBytes {
			n.score(id, monitor.KindOversizeReq, "login body too large")
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxLoginBodyBytes))
		if err != nil {
			n.score(id, monitor.KindOversizeReq, "login body too large")
			writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		req, err := protocol.DecodeLoginRequest(b, n.now())
		if err != nil {
			n.score(id, monitor.KindBadSignal, err.Error())
			writeError(w, http.StatusBadRequest, "bad_request")
			return
		}
		body, addHome = b, req.IsAddHome()
	} else if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		n.score(id, monitor.KindOversizeReq, "body on "+r.Method)
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusBadRequest, "unexpected_body")
		return
	}
	snap := n.st.Snapshot()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	cur, ok := findPeer(snap, id)
	if !ok || !n.loginShared(snap, cur) {
		// こちらがオンにしていない（点数にしない。相手の管理者がオンにしただけのこともある）
		writeError(w, http.StatusForbidden, "not_shared")
		return
	}
	// 応答に引っ越しの項目が入りうる口（要求の結果・許可の確かめ）は、相手の版（login_move）をまだ知らなければ受けない
	// （起動の直後など。知らないまま古い版として項目を落とすと、新しい版の相手が付け替えずに新しいアカウントを作ってしまう。
	// 503 は相手が「届かない」として、あとでやり直す。Docs/AuroraLoginMove.md 6.6）
	heard, _ := n.remoteLoginState(id)
	if !heard && r.Method == http.MethodGet &&
		(route.Kind == protocol.LoginRequest || route.Kind == protocol.LoginGrant) {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	// ホームを増やすの要求・口（add_home・login/homes）は、login_multihome を名乗った相手からだけ受ける
	// （名乗らない相手に予約の答え hid は返せないので、承認しても進まない要求を残さない。点数にはしない。PR #45 見直し L-1）。
	// 版を知る前は 503（あとでやり直してもらう）
	if route.Kind == protocol.LoginHome || addHome {
		if !heard {
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusServiceUnavailable, "busy")
			return
		}
		if !n.remoteLoginMultiHome(id) {
			writeError(w, http.StatusForbidden, "no_multihome")
			return
		}
	}
	n.mon.Log(id, monitor.KindInfo, "login: "+r.Method+" "+route.Kind.String())
	n.loginToCore(w, r, id, route, body, n.remoteLoginMove(id), n.remoteLoginClose(id), n.remoteLoginMultiHome(id), n.remoteLoginName(id))
}

// loginToCore は相手の共通ログインの依頼を core の export（/export/v1/login/...）に取り次ぐ。
// core・auth-service の不調は 503 unavailable（相手が点数にしない形）にする。
// 相手が login_move（引っ越しの形を知っている）を名乗っていなければ、応答から引っ越しの項目を落としてから返す
// （古い版は知らない項目・大きな応答を誤りにして、こちらの点数にするため。Docs/AuroraLoginMove.md 6.6）。
// login_close（閉鎖の予告の形を知っている）を名乗っていなければ、許可の確かめの応答から closing_at を落とす（6.4）。
// login_multihome（ホームを増やすの形を知っている）を名乗っていなければ、ホームの証明・増やす予約の知らせを落とし、
// 理由 left を revoked にする（Docs/AuroraLoginMultiHome.md 7.7）。
// login_name（許可の確かめの name を知っている）を名乗っていなければ、許可の確かめの応答から name を落とす（Docs/AuroraLoginIdServer.md 1.6）。
func (n *Node) loginToCore(w http.ResponseWriter, r *http.Request, peerID string, route protocol.LoginRoute, body []byte, peerKnowsMove, peerKnowsClose, peerKnowsMultiHome, peerKnowsName bool) {
	ctx, cancel := context.WithTimeout(r.Context(), loginUpstreamTimeout)
	defer cancel()
	u := *n.coreURL
	u.Path = "/export/v1/" + route.Rest()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), rd)
	if err != nil {
		unavailable(w)
		return
	}
	req.Header = http.Header{}
	req.Header.Set(protocol.HeaderInternalKey, n.cfg.InternalKey)
	req.Header.Set(protocol.HeaderPeer, peerID)
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := n.coreHTTP.Do(req)
	if err != nil {
		n.log.Warn("core login request failed", "kind", route.Kind.String(), "err", err)
		unavailable(w)
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxLoginRespBytes+1))
	if err != nil {
		unavailable(w)
		return
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	if !protocol.LoginStatusOK(resp.StatusCode) {
		n.log.Warn("core login returned unexpected status", "kind", route.Kind.String(), "status", resp.StatusCode)
		unavailable(w)
		return
	}
	clean, err := protocol.CleanLoginResponse(route, r.Method, resp.StatusCode, data)
	if err != nil {
		n.mon.Log("", monitor.KindInfo, "core login: "+err.Error())
		n.log.Warn("core login response rejected", "kind", route.Kind.String(), "err", err)
		unavailable(w)
		return
	}
	if !peerKnowsMultiHome {
		if clean, err = protocol.DropLoginMultiHome(route, r.Method, resp.StatusCode, clean); err != nil {
			n.log.Warn("core login response not for a peer without login_multihome", "kind", route.Kind.String(), "err", err)
			unavailable(w)
			return
		}
	}
	if !peerKnowsClose {
		if clean, err = protocol.DropLoginClose(route, r.Method, resp.StatusCode, clean); err != nil {
			unavailable(w)
			return
		}
	}
	if !peerKnowsName {
		if clean, err = protocol.DropLoginName(route, r.Method, resp.StatusCode, clean); err != nil {
			unavailable(w)
			return
		}
	}
	if !peerKnowsMove {
		if clean, err = protocol.DowngradeLoginResponse(route, r.Method, resp.StatusCode, clean); err != nil {
			n.log.Warn("core login response too large for an old peer", "kind", route.Kind.String(), "err", err)
			unavailable(w)
			return
		}
	}
	writeLoginRaw(w, resp.StatusCode, clean)
}

// writeLoginRaw は検査済みの JSON（204 なら本文なし）を返す。
func writeLoginRaw(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusNoContent || body == nil {
		w.WriteHeader(status)
		return
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// loginPeer は core に見せる、ログイン共有ができる相手。
type loginPeer struct {
	NodeID        string `json:"node_id"`
	NodeIDDisplay string `json:"node_id_display"`
	Name          string `json:"name"`
	Online        bool   `json:"online"`
	RemoteLogin   bool   `json:"remote_login"`
	// RemoteLoginMove は相手が引っ越しの形を知っているか（Docs/AuroraLoginMove.md 6.6）
	RemoteLoginMove bool `json:"remote_login_move"`
	// RemoteLoginMultiHome は相手がホームを増やすの形を知っているか（login_move も名乗ったときだけ true。Docs/AuroraLoginMultiHome.md 7.7）
	RemoteLoginMultiHome bool `json:"remote_login_multihome"`
	// RemoteLoginRedirect は相手が「ID 鯖のログイン画面へ飛んで戻る」形を知っているか（Docs/AuroraLoginIdServer.md 1.5）
	RemoteLoginRedirect bool `json:"remote_login_redirect"`
}

// heldLoginPeer は、ログイン共有をオンにしているが、いま隔離している相手（Docs/AuroraLoginMove.md 7.1）。
// auth-service は、自動の隔離（by=auto）のあいだは救済を断り、救済までの日数を数えない。管理者の隔離（by=admin）は
// 管理者が自分で決めたこととして、つながりを消したのと同じに数える。
type heldLoginPeer struct {
	NodeID string `json:"node_id"`
	By     string `json:"by"`             // auto（通報・相手の孤立化・点数）か admin
	Kind   string `json:"kind,omitempty"` // 隔離のきっかけ（store.Peer.QuarantineKind。report・isolating・monitor の種類）
	Since  int64  `json:"since,omitempty"`
}

// netOKWindow は「この鯖は外とつながっている」と言える、相手との最後の握手からの時間（net_ok）。
const netOKWindow = 5 * time.Minute

// netOK は、どれかの相手（ログイン共有に限らない）と netOKWindow 以内に WireGuard の握手ができたか。
// 鯖B の回線が切れていて edge だけが動いているあいだ、auth-service はこれで「見張れていない」と分かる
// （Docs/AuroraLoginMove.md 7.1。第三者のサービスには問い合わせない）。
func netOK(stats map[[32]byte]tunnel.PeerStats, now time.Time) bool {
	for _, s := range stats {
		if !s.LastHandshake.IsZero() && now.Sub(s.LastHandshake) <= netOKWindow && !s.LastHandshake.After(now.Add(time.Minute)) {
			return true
		}
	}
	return false
}

// handleLoginPeers は GET /internal/v1/login/peers：自分のノード ID と、こちらがログイン共有をオンにしている相手
// （招待の相手・有効・未隔離）。全体が無効・孤立中なら空。
// quarantined には、ログイン共有をオンにしている有効な招待の相手のうち、いま隔離しているもの（理由つき）を載せる。
// isolated はこの鯖が孤立中か、net_ok はどれかの相手と最近握手できたか、peer_count は相手の数（どれも、相手を見張れているかに使う）。
func (n *Node) handleLoginPeers(w http.ResponseWriter) {
	snap := n.st.Snapshot()
	stats := n.statsByKey()
	now := n.now()
	isolated := n.isIsolated(snap)
	mq := n.memQuarSet()
	out := []loginPeer{}
	held := []heldLoginPeer{}
	count := 0
	for _, p := range snap.Peers {
		if p.Enabled && (!p.IsPublic() || snap.Settings.PublicMode) {
			count++
		}
		if !n.loginShared(snap, p) {
			_, memQ := mq[p.NodeID]
			if snap.Settings.Enabled && !isolated && p.Enabled && !p.IsPublic() && p.AllowLogin && (p.Quarantined || memQ) {
				h := heldLoginPeer{NodeID: p.NodeID, By: "auto", Kind: p.QuarantineKind, Since: p.QuarantinedAt}
				if p.Quarantined && p.QuarantineKind == kindAdmin {
					h.By = "admin"
				}
				held = append(held, h)
			}
			continue
		}
		out = append(out, loginPeer{
			NodeID:               p.NodeID,
			NodeIDDisplay:        identity.FormatNodeID(p.NodeID),
			Name:                 p.Name,
			Online:               n.peerOnline(snap, p, stats, now),
			RemoteLogin:          n.remoteLogin(p.NodeID),
			RemoteLoginMove:      n.remoteLoginMove(p.NodeID),
			RemoteLoginMultiHome: n.remoteLoginMultiHome(p.NodeID),
			RemoteLoginRedirect:  n.remoteLoginRedirect(p.NodeID),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"self":         n.id.NodeID,
		"self_display": identity.FormatNodeID(n.id.NodeID),
		"name":         snap.Settings.NodeName,
		"peers":        out,
		"quarantined":  held,
		"isolated":     isolated,
		"net_ok":       !isolated && netOK(stats, now),
		// peer_count：管理者が「つなぐ」にしている相手の数（隔離中・まだつながっていない招待も数える。自動の相手は自動公開モードのあいだだけ）。
		// auth-service は、これが 1 以下のときだけ、net_ok が偽でもインターネットに届いていれば見張れているとみなす
		// （Docs/AuroraLoginMove.md 7.1。インターネットの確かめは auth-service がする。edge は第三者に問い合わせない）
		"peer_count": count,
	})
}

// handleLoginRelay は core からの共通ログインの取り次ぎ：/internal/v1/login/{node}/{key|requests|requests/{rid}|grants/{gid}}。
// 形・メソッドの違いは core の決まりの外（core_violation）。条件に合わない相手は 403/404（数えない）。
func (n *Node) handleLoginRelay(w http.ResponseWriter, r *http.Request, rest string) {
	node, tail, ok := strings.Cut(rest, "/")
	if !ok || !protocol.NodeIDRe.MatchString(node) {
		n.coreViolation("login: bad node id")
		writeError(w, http.StatusBadRequest, "bad_node")
		return
	}
	route, ok := protocol.ParseLoginPath(protocol.LoginPathPrefix + tail)
	if !ok {
		n.coreViolation("login: bad path: " + tail)
		writeError(w, http.StatusBadRequest, "bad_path")
		return
	}
	if route.Kind == protocol.LoginSessions {
		// 相手へのログインの終わりの知らせは edge が自分で送る（5.1）。core・auth-service からは送らせない
		n.coreViolation("login: sessions via relay")
		writeError(w, http.StatusBadRequest, "bad_path")
		return
	}
	if !route.Allows(r.Method) {
		n.coreViolation("login: bad method " + r.Method + " for " + route.Kind.String())
		w.Header().Set("Allow", route.AllowHeader())
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	var body []byte
	// 引っ越しの項目・口（purpose・to_sub・login/moves）は、相手が login_move を名乗ったときだけ送る（6.6）
	needMove := route.Kind == protocol.LoginMove
	// ホームを増やすの項目・口（purpose add_home・login/homes）は、相手が login_multihome を名乗ったときだけ送る（Docs/AuroraLoginMultiHome.md 7.7）
	needMultiHome := route.Kind == protocol.LoginHome
	if r.Method == http.MethodPost {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxLoginBodyBytes))
		if err != nil {
			writeError(w, http.StatusBadRequest, "too_large")
			return
		}
		req, err := protocol.DecodeLoginRequest(b, n.now())
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request")
			return
		}
		needMove = needMove || req.HasMoveFields()
		needMultiHome = needMultiHome || req.IsAddHome()
		body = b
	}
	snap := n.st.Snapshot()
	if n.isIsolated(snap) {
		writeError(w, http.StatusServiceUnavailable, "isolated")
		return
	}
	if !snap.Settings.Enabled {
		writeError(w, http.StatusServiceUnavailable, "disabled")
		return
	}
	peer, found := findPeer(snap, node)
	if !found {
		writeError(w, http.StatusNotFound, "unknown_peer")
		return
	}
	if !n.loginShared(snap, peer) {
		writeError(w, http.StatusForbidden, "not_shared")
		return
	}
	// ログインの依頼は、hello・心拍で login を名乗った相手にだけ送る。共通ログインを知らない古い版の相手に送ると、
	// 知らないパスとしてこちらの点数にされるため。まだ何も聞いていない（起動の直後）なら「届かない」として断り、
	// 聞いたうえで login が無い（相手がオフ・古い版）なら「共有していない」として断る
	switch heard, on := n.remoteLoginState(node); {
	case !heard:
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "peer_unknown")
		return
	case !on:
		writeError(w, http.StatusForbidden, "remote_off")
		return
	}
	if needMultiHome && !n.remoteLoginMultiHome(node) {
		// 相手はホームを増やすを知らない版（知らない項目・パスとして、こちらの点数にされる）
		writeError(w, http.StatusForbidden, "remote_no_multihome")
		return
	}
	if needMove && !n.remoteLoginMove(node) {
		// 相手は引っ越しを知らない古い版（知らない項目・パスとして、こちらの点数にされる）
		writeError(w, http.StatusForbidden, "remote_no_move")
		return
	}
	if !n.outRL.Allow(node) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	// 応答の上限は、送る時の相手の名乗りで決める（要求のあいだに隔離・名乗りが変わっても、送った版の答えとして読む。PR #45 再見直し L2-2）
	limit := protocol.LoginRespLimit(n.remoteLoginMove(node), n.remoteLoginMultiHome(node))
	status, clean, err := n.loginToPeer(r.Context(), peer, route, r.Method, body, limit)
	if err != nil {
		var bad *badLoginResponse
		if errors.As(err, &bad) {
			n.score(node, monitor.KindInvalidResponse, "login: "+bad.Error())
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		n.log.Debug("login relay failed", "peer", node, "err", err)
		writeError(w, http.StatusBadGateway, "peer_unreachable")
		return
	}
	writeLoginRaw(w, status, clean)
}

// badLoginResponse は相手の応答が決まりの形でない（相手の点数にする）。
type badLoginResponse struct{ msg string }

func (e *badLoginResponse) Error() string { return e.msg }

// loginToPeer は相手の /aurora/v1/login/... に依頼を送り、検査した応答（状態・本文）を返す。
// 相手の 503 は busy（点数にしない）、ほかの決まりにない状態は peer error（点数にしない）として誤りにする。
// limit は相手の名乗りに応じた応答の上限（protocol.LoginRespLimit）。
func (n *Node) loginToPeer(ctx context.Context, p store.Peer, route protocol.LoginRoute, method string, body []byte, limit int) (int, []byte, error) {
	c, err := n.clientFor(p)
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, loginPeerTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+p.NodeID+".aurora"+protocol.PathPrefix+route.Rest(), rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header = http.Header{}
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, protocol.MaxLoginRespBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return http.StatusServiceUnavailable, []byte(`{"error":"busy"}`), nil
	}
	if !protocol.LoginStatusOK(resp.StatusCode) {
		return http.StatusBadGateway, []byte(`{"error":"peer_error"}`), nil
	}
	// 相手の名乗りに応じた上限（login_multihome を名乗らない相手は 8 KiB、login_move も名乗らない相手は 4 KiB までしか返さない。PR #45 見直し L-2）。
	// 決まりにない状態（点数にしない）を先に除いてから見る（PR #45 再見直し L2-1）
	if len(data) > limit {
		return 0, nil, &badLoginResponse{msg: "protocol: login response too large for the peer's version"}
	}
	clean, err := protocol.CleanLoginResponse(route, method, resp.StatusCode, data)
	if err != nil {
		return 0, nil, &badLoginResponse{msg: err.Error()}
	}
	return resp.StatusCode, clean, nil
}
