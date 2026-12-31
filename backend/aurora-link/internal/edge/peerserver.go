package edge

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 相手向けのサーバーの制限（Docs/AuroraLink.md §4.4）。
const (
	peerReadHeaderTimeout = 5 * time.Second
	peerReadTimeout       = 15 * time.Second
	peerWriteTimeout      = 120 * time.Second
	peerIdleTimeout       = 60 * time.Second
	peerMaxHeaderBytes    = 8 << 10
)

// 上流（相手・core）への依頼の時間の上限（種類ごと）。
func upstreamTimeout(k protocol.Kind) time.Duration {
	switch k {
	case protocol.KindSegment, protocol.KindMusicSegment:
		return 110 * time.Second
	case protocol.KindThumbnail, protocol.KindAppThumbnail, protocol.KindMusicCover:
		return 30 * time.Second
	case protocol.KindAppFile:
		// 相手向けの書き込みの上限（appFileWriteTimeout 300 秒）より少し短く
		return 290 * time.Second
	}
	return 15 * time.Second
}

func (n *Node) newPeerServer() *http.Server {
	return &http.Server{
		Handler:                      http.HandlerFunc(n.servePeer),
		ReadHeaderTimeout:            peerReadHeaderTimeout,
		ReadTimeout:                  peerReadTimeout,
		WriteTimeout:                 peerWriteTimeout,
		IdleTimeout:                  peerIdleTimeout,
		MaxHeaderBytes:               peerMaxHeaderBytes,
		TLSNextProto:                 map[string]func(*http.Server, *tls.Conn, http.Handler){}, // HTTP/2 を使わない
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(n.log.With("part", "peer-http").Handler(), slog.LevelDebug),
		BaseContext:                  func(net.Listener) context.Context { return n.ctx },
		ConnContext:                  n.trackConn,
		ConnState:                    n.connState,
	}
}

// connTrack は 1 つの接続で読み始めた依頼の数と、servePeer まで届いた依頼の数。
// 差は net/http が読めずに断った依頼（400・431・501 など）で、正しい相手は送らない。
type connTrack struct {
	active  atomic.Int32
	handled atomic.Int32
}

type connTrackKey struct{}

func (n *Node) trackConn(ctx context.Context, c net.Conn) context.Context {
	t := &connTrack{}
	n.conns.Store(c, t)
	return context.WithValue(ctx, connTrackKey{}, t)
}

// connState は読めずに断った依頼を、接続を閉じるときに相手の点数にする（malformed_request。1 秒に 1 回まで）。
func (n *Node) connState(c net.Conn, st http.ConnState) {
	v, ok := n.conns.Load(c)
	if !ok {
		return
	}
	t := v.(*connTrack)
	switch st {
	case http.StateActive:
		t.active.Add(1)
	case http.StateClosed, http.StateHijacked:
		n.conns.Delete(c)
		if t.active.Load() <= t.handled.Load() {
			return
		}
		ip, ok := netAddrToTunnelIP(c.RemoteAddr())
		if !ok {
			return
		}
		if p, ok := n.peerByTunnelIP(n.st.Snapshot(), ip); ok {
			n.score(p.NodeID, monitor.KindMalformedReq, "request rejected by the http parser")
		}
	}
}

// serverTLSConfig はトンネルの中の待ち受けの TLS。相手ごとの設定は configForClient で決める。
func (n *Node) serverTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{n.cert},
		NextProtos:             []string{"http/1.1"},
		ClientAuth:             tls.RequireAnyClientCert,
		SessionTicketsDisabled: true,
		GetConfigForClient:     n.configForClient,
		VerifyPeerCertificate: func([][]byte, [][]*x509.Certificate) error {
			return errors.New("edge: no peer bound") // configForClient が必ず置き換える
		},
	}
}

// configForClient は接続元のトンネルのアドレスから相手を引き、その相手の鍵だけを受け入れる設定を返す。
// 登録されていない・無効・隔離中・自分が孤立中なら誤りを返して切る。
func (n *Node) configForClient(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	ip, ok := netAddrToTunnelIP(hello.Conn.RemoteAddr())
	if !ok {
		return nil, errors.New("edge: not a tunnel address")
	}
	snap := n.st.Snapshot()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		return nil, errors.New("edge: not serving")
	}
	p, ok := n.peerByTunnelIP(snap, ip)
	if !ok || !n.peerActive(snap, p) {
		return nil, errors.New("edge: unknown peer")
	}
	want, err := identity.DecodeEdPub(p.EdPub)
	if err != nil {
		return nil, errors.New("edge: bad stored key")
	}
	nodeID := p.NodeID
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{n.cert},
		NextProtos:             []string{"http/1.1"},
		ClientAuth:             tls.RequireAnyClientCert,
		SessionTicketsDisabled: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			return n.verifyPinned(nodeID, want, raw)
		},
	}, nil
}

// verifyPinned は相手の証明書の Ed25519 公開鍵が登録した鍵と同じかを確かめる（ピン留め）。
// 違えば KindIdentityMismatch（即隔離の重み）を記録する。
func (n *Node) verifyPinned(nodeID string, want ed25519.PublicKey, raw [][]byte) error {
	if len(raw) == 0 {
		return errors.New("edge: no peer certificate")
	}
	cert, err := x509.ParseCertificate(raw[0])
	if err != nil {
		n.score(nodeID, monitor.KindIdentityMismatch, "unparsable certificate")
		return errors.New("edge: bad peer certificate")
	}
	got, err := identity.EdPubFromCert(cert)
	if err != nil {
		n.score(nodeID, monitor.KindIdentityMismatch, "certificate is not ed25519")
		return errors.New("edge: peer key is not ed25519")
	}
	if !keyEqual(got, want) {
		n.score(nodeID, monitor.KindIdentityMismatch, "tls key differs from registered key")
		return errors.New("edge: peer key mismatch")
	}
	n.markVerified(nodeID)
	return nil
}

// markVerified は相手と鍵のピン留めの mTLS が通ったことを一度だけ保存する（相手が WireGuard の鍵と
// Ed25519 の鍵の両方を持っていると分かった。招待はそれを示さないので）。
func (n *Node) markVerified(nodeID string) {
	if p, ok := n.st.Peer(nodeID); !ok || p.VerifiedAt != 0 {
		return
	}
	at := n.now().Unix()
	n.goAsync(func(context.Context) {
		_ = n.st.Update(func(s *store.State) error {
			if p := s.FindPeer(nodeID); p != nil && p.VerifiedAt == 0 {
				p.VerifiedAt = max(at, 1)
				return nil
			}
			return errNoChange
		})
	})
}

func keyEqual(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

// requestPath は依頼のパスを生のまま（クエリの前まで）返す。
func requestPath(r *http.Request) string {
	p := r.RequestURI
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	return p
}

// hasBadPathChars はパスに ".."・"%"・"\"・"//" が含まれるか。
func hasBadPathChars(p string) bool {
	return strings.Contains(p, "..") || strings.ContainsAny(p, "%\\") || strings.Contains(p, "//")
}

// servePeer は相手からの依頼（トンネルの中の mTLS）。
// 順番：相手の確認（トンネルのアドレス・鍵）→ パスの検査（ParsePeerPath）→ メソッド → 回数 → 同時の数 → 中身。
func (n *Node) servePeer(w http.ResponseWriter, r *http.Request) {
	if t, ok := r.Context().Value(connTrackKey{}).(*connTrack); ok {
		t.handled.Add(1)
	}
	peer, ok := n.peerFromRequest(r)
	if !ok {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	id := peer.NodeID

	// パスは何よりも先に確かめる（生のパス・エスケープ・正規の形）
	raw := requestPath(r)
	if !strings.HasPrefix(raw, "/") {
		n.score(id, monitor.KindUnknownPath, "request-uri: "+raw)
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if hasBadPathChars(raw) || hasBadPathChars(r.URL.RawPath) || hasBadPathChars(r.URL.EscapedPath()) || strings.Contains(r.URL.Path, "..") {
		n.score(id, monitor.KindTraversal, raw)
		writeError(w, http.StatusBadRequest, "bad path")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, protocol.PathPrefix)
	if !ok || r.URL.Path != raw {
		n.score(id, monitor.KindUnknownPath, raw)
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if protocol.IsLoginPath(rest) {
		// 共通ログイン（Docs/AuroraLogin.md。login.go）：POST・DELETE もある別の口
		n.serveLogin(w, r, peer, rest)
		return
	}
	route, ok := protocol.ParsePeerPath(rest)
	if !ok {
		n.score(id, monitor.KindUnknownPath, raw)
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != route.Method() {
		n.score(id, monitor.KindBadMethod, r.Method+" "+route.Kind.String())
		w.Header().Set("Allow", route.Method())
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// 回数・同時の数を超えたら 429。点数にはするが、rate_limited は 1 分に 1 回しか数えないので、
	// これだけで隔離されることはない（この鯖の利用者に押された正しい相手を隔離しない）
	if !n.rl.Allow(id) {
		n.score(id, monitor.KindRateLimited, route.Kind.String())
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	release, ok := n.acquirePeerSlot(id)
	if !ok {
		n.score(id, monitor.KindRateLimited, "too many concurrent requests")
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "too many concurrent requests")
		return
	}
	defer release()
	if route.Kind == protocol.KindSignals && !n.sigRL.Allow(id) {
		// 心拍は AURORA_HEARTBEAT（5 秒以上）ごと。続けて送ってくる相手の知らせで出来事の記録を埋めさせない
		n.score(id, monitor.KindRateLimited, "too many signals")
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "too many signals")
		return
	}

	if route.Kind != protocol.KindSignals && (r.ContentLength != 0 || len(r.TransferEncoding) > 0) {
		n.score(id, monitor.KindOversizeReq, "body on GET")
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusBadRequest, "unexpected body")
		return
	}
	snap := n.st.Snapshot()
	if !snap.Settings.Enabled || n.isIsolated(snap) {
		writeError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}

	switch route.Kind {
	case protocol.KindHello:
		n.serveHello(w, peer, snap)
	case protocol.KindSignals:
		n.serveSignals(w, r, peer)
	case protocol.KindPublicPeers:
		// 紹介（4.14.5）は edge が自分で答える（core には取り次がない）
		n.servePublicPeers(w, peer, snap)
	default:
		if route.Kind.IsApp() {
			// ゲーム・静的サイトは動画の「見せる」とは別の条件で、ジャンルごと（4.13.1・4.17）。見せていなければ 403（点数なし）
			if !n.appShared(snap, peer, route.App) {
				writeError(w, http.StatusForbidden, "not shared")
				return
			}
		} else if route.Kind.IsTeam() {
			// チームも動画の「見せる」とは別の条件（4.15.1）。見せていなければ 403（点数なし）
			if !n.teamsShared(snap, peer) {
				writeError(w, http.StatusForbidden, "not shared")
				return
			}
		} else if route.Kind.IsMusic() {
			// 音楽は音楽のジャンルの「公開」と、相手ごとの「見せる」に従う（4.16.1・4.17）。見せていなければ 403（点数なし）
			if !n.musicShared(snap, peer) {
				writeError(w, http.StatusForbidden, "not shared")
				return
			}
		} else if !snap.Settings.ShareEnabled || !peer.AllowShare {
			writeError(w, http.StatusForbidden, "not shared")
			return
		}
		q := ""
		if hasQuery(route.Kind) {
			vals, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad query")
				return
			}
			var ok bool
			if q, ok = protocol.CleanQuery(vals.Get("q")); !ok {
				n.score(id, monitor.KindOversizeReq, "query too long")
				writeError(w, http.StatusBadRequest, "query too long")
				return
			}
		}
		if isMediaKind(route.Kind) {
			rel, ok := n.mediaPool.acquire(r.Context(), id, 0)
			if !ok {
				// 動画は相手ごとに同時 peerMediaConcurrency 本まで（帯域を 1 つの相手に取らせない）。点数にしない
				w.Header().Set("Retry-After", "2")
				writeError(w, http.StatusServiceUnavailable, "busy")
				return
			}
			defer rel()
		}
		if route.Kind == protocol.KindAppFile {
			// アプリのファイルは相手ごとに同時 peerAppConcurrency 本まで（点数にしない）
			rel, ok := n.appPool.acquire(r.Context(), id, 0)
			if !ok {
				w.Header().Set("Retry-After", "2")
				writeError(w, http.StatusServiceUnavailable, "busy")
				return
			}
			defer rel()
			// 128 MiB まで流すので、書き込みの時間の上限をこの依頼だけ延ばす
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(appFileWriteTimeout))
		}
		n.proxyToCore(w, r, peer, route, q)
	}
}

// peerFromRequest は依頼の接続元（トンネルのアドレス）から相手を引き、mTLS の鍵と合うかを確かめる。
func (n *Node) peerFromRequest(r *http.Request) (store.Peer, bool) {
	ip, ok := remoteStringToTunnelIP(r.RemoteAddr)
	if !ok || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return store.Peer{}, false
	}
	snap := n.st.Snapshot()
	p, ok := n.peerByTunnelIP(snap, ip)
	if !ok {
		return store.Peer{}, false
	}
	want, err := identity.DecodeEdPub(p.EdPub)
	if err != nil {
		return store.Peer{}, false
	}
	got, err := identity.EdPubFromCert(r.TLS.PeerCertificates[0])
	if err != nil || !keyEqual(got, want) {
		n.score(p.NodeID, monitor.KindIdentityMismatch, "request tls key differs from registered key")
		return store.Peer{}, false
	}
	if !n.peerActive(snap, p) {
		return store.Peer{}, false
	}
	return p, true
}

func (n *Node) serveHello(w http.ResponseWriter, peer store.Peer, snap store.State) {
	status := protocol.StatusOK
	if n.isIsolated(snap) {
		status = protocol.StatusIsolating
	}
	writeJSON(w, http.StatusOK, protocol.Hello{
		Protocol: protocol.ProtocolVersion,
		NodeID:   n.id.NodeID,
		Name:     snap.Settings.NodeName,
		Version:  peerVersion(n.cfg.Version),
		Sharing:  snap.Settings.ShareEnabled && peer.AllowShare,
		Status:   status,
		Time:     n.now().Unix(),
		Apps:     n.appsShared(snap, peer),
		Teams:    n.teamsShared(snap, peer),
		Public:   snap.Settings.PublicMode,
		Music:    n.musicShared(snap, peer),
		Login:    n.loginShared(snap, peer),
		// この版は引っ越しの形を知っている（Docs/AuroraLoginMove.md 6.6。版の印なので、だれにでも同じ）
		LoginMove: true,
		// 閉鎖の予告（closing_at）も知っている（Docs/AuroraLoginMove.md 6.4）
		LoginClose: true,
		// ホームを増やす（add_home・homes・login/homes）も知っている（Docs/AuroraLoginMultiHome.md 7.7）
		LoginMultiHome: true,
		// 許可の確かめの name（ホームでの表示名）も知っている（Docs/AuroraLoginIdServer.md 1.6）
		LoginName: true,
		// ID 鯖のログイン画面へ飛んで戻る形（証明の ret）を受ける。ID 鯖だけ（AURORA_LOGIN_REDIRECT=1。Docs/AuroraLoginIdServer.md 1.5.1）
		LoginRedirect: n.cfg.LoginRedirect,
	})
}

// serveSignals は心拍・孤立の知らせ（16 KiB まで、送り手は mTLS の相手と同じであること）。
func (n *Node) serveSignals(w http.ResponseWriter, r *http.Request, peer store.Peer) {
	id := peer.NodeID
	if r.ContentLength > protocol.MaxSignalBytes {
		n.score(id, monitor.KindOversizeReq, fmt.Sprintf("signal content-length %d", r.ContentLength))
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusRequestEntityTooLarge, "too large")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocol.MaxSignalBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			n.score(id, monitor.KindOversizeReq, "signal body too large")
			writeError(w, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		writeError(w, http.StatusBadRequest, "read failed")
		return
	}
	sig, err := protocol.DecodeSignal(body)
	if err != nil {
		n.score(id, monitor.KindBadSignal, err.Error())
		writeError(w, http.StatusBadRequest, "bad signal")
		return
	}
	if err := sig.Clean(); err != nil {
		n.score(id, monitor.KindBadSignal, err.Error())
		writeError(w, http.StatusBadRequest, "bad signal")
		return
	}
	if sig.NodeID != id {
		n.score(id, monitor.KindBadSignal, "signal node_id differs from tls peer")
		writeError(w, http.StatusBadRequest, "bad signal")
		return
	}
	n.handleSignal(peer, sig)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// proxyToCore は相手の依頼を core の export API に取り次ぐ（新しい依頼を組み立てる。相手のヘッダーは渡さない）。
// core の応答も相手からの応答と同じように検査し、大きさの上限で切る。
// この鯖の側の不調（core に届かない・core の 5xx・core の中身を検査で断った）は、相手が点数にしない
// 503 unavailable（中身が外に出せないものなら 404）で返す。相手の edge は 502 を返されても点数にしないが、
// 正しい鯖の不調を「不正」に見せる応答は返さない。
func (n *Node) proxyToCore(w http.ResponseWriter, r *http.Request, peer store.Peer, route protocol.Route, q string) {
	if bufferedJSON(route.Kind) && route.Kind != protocol.KindHello {
		rel, ok := n.inBuf.acquire(r.Context(), peer.NodeID, bufWait)
		if !ok {
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusServiceUnavailable, "busy")
			return
		}
		defer rel()
	}
	ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout(route.Kind))
	defer cancel()
	u := *n.coreURL
	u.Path = "/export/v1/" + route.Rest()
	if hasQuery(route.Kind) && q != "" {
		u.RawQuery = "q=" + url.QueryEscape(q)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		unavailable(w)
		return
	}
	req.Header = http.Header{}
	req.Header.Set(protocol.HeaderInternalKey, n.cfg.InternalKey)
	req.Header.Set(protocol.HeaderPeer, peer.NodeID)
	req.Header.Set("User-Agent", userAgent)
	resp, err := n.coreHTTP.Do(req)
	if err != nil {
		n.log.Warn("core export request failed", "kind", route.Kind.String(), "err", err)
		unavailable(w)
		return
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		writeError(w, http.StatusNotFound, "not found")
		return
	case resp.StatusCode == http.StatusServiceUnavailable:
		// この鯖の nginx が混んでいる（core が 429・503 を 503 busy にする）。相手には「混んでいる」と伝え、
		// 相手の edge はこれを点数にしない（負荷を不正に見せない）
		n.log.Debug("core export busy", "kind", route.Kind.String())
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	default:
		// core・この鯖のサイトの不調（作り直し中の 502・504、サイトの 500 など）
		n.log.Warn("core export returned unexpected status", "kind", route.Kind.String(), "status", resp.StatusCode)
		unavailable(w)
		return
	}
	rejected := false
	report := func(kind monitor.Kind, detail string) {
		// core の誤りは相手の点数にしない（記録だけ）
		rejected = true
		n.mon.Log("", monitor.KindInfo, "core export: "+string(kind)+": "+detail)
		n.log.Warn("core export response rejected", "kind", route.Kind.String(), "problem", string(kind), "detail", detail)
	}
	exp := expect{videoID: route.VideoID}
	if hasQuery(route.Kind) || route.Kind == protocol.KindTeamPosts {
		exp.maxBytes = coreListMaxBytes // 収まらなければ cleanJSON が後ろの項目を落とす
	}
	if isMediaKind(route.Kind) || route.Kind == protocol.KindAppFile {
		// ファイル・サムネイルも動画と同じ AURORA_PEER_MAX_BYTES_PER_SEC の速さを分け合う
		exp.pace = n.pacerFor(r.Context(), peer.NodeID)
	}
	if _, ok := n.relay(w, resp, route, exp, report); !ok {
		if rejected {
			// この鯖の中身が決まりに合わない（大きすぎるサムネイルなど）。外に出せないものは「ない」
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		unavailable(w)
	}
}

// isMediaKind は流す中身（TS・サムネイル・ジャケット）の種類か（相手ごとの同時の数 mediaPool・outMedia と帯域の上限を使う）。
func isMediaKind(k protocol.Kind) bool {
	switch k {
	case protocol.KindSegment, protocol.KindThumbnail, protocol.KindAppThumbnail, protocol.KindMusicSegment, protocol.KindMusicCover:
		return true
	}
	return false
}

// unavailable は 503 {"error":"unavailable"}（この鯖の側の一時的な不調。Retry-After 付き）。
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeError(w, http.StatusServiceUnavailable, "unavailable")
}

// pacerFor は相手 nodeID へ送る動画の帯域の上限（制限なしなら nil）。
func (n *Node) pacerFor(ctx context.Context, nodeID string) func(int) bool {
	if n.cfg.PeerMaxBytesPerSec <= 0 {
		return nil
	}
	n.mu.Lock()
	p := n.pacers[nodeID]
	if p == nil {
		p = newBytePacer(n.cfg.PeerMaxBytesPerSec)
		n.pacers[nodeID] = p
	}
	n.mu.Unlock()
	return func(size int) bool { return p.wait(ctx, size) }
}

// score は相手の出来事を点数にし、しきい値を超えたら隔離する。
// 点数を付けたあとに管理者が隔離を解いていたら（relGen が変わっていたら）、古い点数で隔離し直さない。
func (n *Node) score(nodeID string, kind monitor.Kind, detail string) {
	detail = protocol.SanitizeText(detail, 200, false)
	n.mu.Lock()
	gen := n.relGen[nodeID]
	n.mu.Unlock()
	s, tripped := n.mon.Record(nodeID, kind, detail)
	if tripped {
		// 鍵の食い違う相手には知らせない（ピン留めで届かない）
		n.quarantineGen(nodeID, fmt.Sprintf("点数 %.0f（%s）", s, kind), string(kind), kind != monitor.KindIdentityMismatch, gen, true)
	}
}

// writeJSON は JSON の応答（no-store・nosniff）。
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"internal error"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", fmt.Sprint(len(b)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeError は {"error":"..."} の応答。
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
