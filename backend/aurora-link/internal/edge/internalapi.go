package edge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// 内部 API（core だけ、X-Aurora-Key 必須。Docs/AuroraLink.md §4.7）。
const (
	internalPrefix     = "/internal/v1/"
	maxInternalBody    = 64 << 10
	maxTTLHours        = 30 * 24
	defaultEventsLimit = 100
	maxEventsLimit     = 500
)

func (n *Node) newInternalServer() *http.Server {
	return &http.Server{
		Handler:                      http.HandlerFunc(n.serveInternal),
		ReadHeaderTimeout:            5 * time.Second,
		ReadTimeout:                  15 * time.Second,
		WriteTimeout:                 150 * time.Second, // 取り次ぐセグメント（110 秒まで）より長く
		IdleTimeout:                  60 * time.Second,
		MaxHeaderBytes:               8 << 10,
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(n.log.With("part", "internal-http").Handler(), slog.LevelDebug),
		BaseContext:                  func(net.Listener) context.Context { return n.ctx },
	}
}

// checkKey は X-Aurora-Key を定数時間で比べる（長さも漏らさないよう SHA-256 どうしで比べる）。
func (n *Node) checkKey(r *http.Request) bool {
	vals := r.Header.Values(protocol.HeaderInternalKey)
	if len(vals) != 1 || vals[0] == "" {
		return false
	}
	got := sha256.Sum256([]byte(vals[0]))
	want := sha256.Sum256([]byte(n.cfg.InternalKey))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

func remoteHost(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "?"
	}
	return h
}

// serveInternal は内部 API の入口：healthz 以外は接続元 → 鍵 → パスの検査 → 同時の数 → 振り分け。
// 同時の数は、取り次ぎ（利用者の依頼から来る）は相手ごとと全体（handleFetch）、管理の依頼は別の枠。
// 孤立化と孤立の解除はどの枠にも入れない（取り次ぎで枠が埋まっていても使えるように）。
func (n *Node) serveInternal(w http.ResponseWriter, r *http.Request) {
	raw := requestPath(r)
	if r.Method == http.MethodGet && raw == internalPrefix+"healthz" {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if !n.clients4in.allowed(r.Context(), r.RemoteAddr) {
		// core のアドレスでない（aurora-edge-net の側など）。core が乗っ取られた印ではないので、トリップワイヤーにしない
		if n.clients4in.warnOnce() {
			n.log.Warn("internal api: request from a client not in AURORA_INTERNAL_CLIENTS (refused, not counted)", "remote", remoteHost(r))
		}
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if !n.checkKey(r) {
		n.log.Warn("internal api: bad key", "remote", remoteHost(r))
		n.hitTripwire(TripwireInternalAuth, "bad key from "+remoteHost(r))
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	rest, ok := strings.CutPrefix(raw, internalPrefix)
	if !ok || hasBadPathChars(raw) || r.URL.Path != raw {
		n.coreViolation("bad path: " + raw)
		writeError(w, http.StatusBadRequest, "bad path")
		return
	}
	switch {
	case rest == "isolate", rest == "release-isolation":
	case strings.HasPrefix(rest, "fetch/"):
		// 相手ごとの枠は handleFetch が取る
	default:
		select {
		case n.ctrlSem <- struct{}{}:
			defer func() { <-n.ctrlSem }()
		default:
			writeError(w, http.StatusServiceUnavailable, "busy")
			return
		}
	}
	n.routeInternal(w, r, rest)
}

func (n *Node) routeInternal(w http.ResponseWriter, r *http.Request, rest string) {
	m := r.Method
	want := ""
	switch {
	case rest == "status":
		if want = http.MethodGet; m == want {
			writeJSON(w, http.StatusOK, n.status())
			return
		}
	case rest == "events":
		if want = http.MethodGet; m == want {
			n.handleEvents(w, r)
			return
		}
	case rest == "invite":
		if want = http.MethodPost; m == want {
			n.handleInvite(w, r)
			return
		}
	case rest == "peers":
		if want = http.MethodPost; m == want {
			n.handleAddPeer(w, r)
			return
		}
	case rest == "invites/inspect":
		if want = http.MethodPost; m == want {
			n.handleInspectInvite(w, r)
			return
		}
	case rest == "settings":
		if want = http.MethodPut; m == want {
			n.handleSettings(w, r)
			return
		}
	case rest == "isolate":
		if want = http.MethodPost; m == want {
			n.handleIsolate(w, r)
			return
		}
	case rest == "release-isolation":
		if want = http.MethodPost; m == want {
			n.handleReleaseIsolation(w, r)
			return
		}
	case rest == "public/join":
		if want = http.MethodPost; m == want {
			n.handlePublicJoin(w, r)
			return
		}
	case strings.HasPrefix(rest, "public/blocked/") && !strings.Contains(rest[len("public/blocked/"):], "/"):
		if want = http.MethodDelete; m == want {
			n.handleUnblock(w, rest[len("public/blocked/"):])
			return
		}
	case strings.HasPrefix(rest, "peers/"):
		parts := strings.Split(rest[len("peers/"):], "/")
		switch {
		case len(parts) == 1:
			want = "PATCH, DELETE"
			switch m {
			case http.MethodPatch:
				n.handlePatchPeer(w, r, parts[0])
				return
			case http.MethodDelete:
				n.handleDeletePeer(w, parts[0])
				return
			}
		case len(parts) == 2 && parts[1] == "release":
			if want = http.MethodPost; m == want {
				n.handleReleasePeer(w, parts[0])
				return
			}
		}
	case strings.HasPrefix(rest, "fetch/"):
		if want = http.MethodGet; m == want {
			n.handleFetch(w, r, rest[len("fetch/"):])
			return
		}
	case rest == "login/peers":
		if want = http.MethodGet; m == want {
			n.handleLoginPeers(w)
			return
		}
	case strings.HasPrefix(rest, "login/"):
		// 共通ログインの取り次ぎ（login.go）。形・メソッドの違いは中でトリップワイヤーに数える
		n.handleLoginRelay(w, r, rest[len("login/"):])
		return
	}
	if want != "" {
		n.coreViolation(fmt.Sprintf("bad method %s for %s", m, rest))
		w.Header().Set("Allow", want)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	n.coreViolation("unknown endpoint: " + rest)
	writeError(w, http.StatusNotFound, "not found")
}

// decodeBody は本文（64 KiB まで）を知らない項目なしで読む。optional なら空の本文を許す。
func decodeBody(w http.ResponseWriter, r *http.Request, v any, optional bool) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInternalBody))
	if err != nil {
		return errors.New("body too large or unreadable")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		if optional {
			return nil
		}
		return errors.New("empty body")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("bad json")
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

// handleEvents は出来事を返す。ふつうは新しい順に limit 件。
// since=<seq> を付ければ Seq がそれより大きいものを古い順に返す（読んだ最後の seq を次に渡す）。
func (n *Node) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := defaultEventsLimit
	if s := q.Get("limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 {
			writeError(w, http.StatusBadRequest, "bad limit")
			return
		}
		limit = min(v, maxEventsLimit)
	}
	var ev []monitor.Event
	if s := q.Get("since"); s != "" {
		since, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad since")
			return
		}
		ev = n.mon.EventsSince(since, limit)
	} else {
		ev = n.mon.Events(limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": ev})
}

func (n *Node) handleInvite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TTLHours *int `json:"ttl_hours"`
	}
	if err := decodeBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ttl := 7 * 24 * time.Hour
	if req.TTLHours != nil {
		h := *req.TTLHours
		if h < 1 || h > maxTTLHours {
			writeError(w, http.StatusBadRequest, "ttl_hours must be 1-720")
			return
		}
		ttl = time.Duration(h) * time.Hour
	}
	snap := n.st.Snapshot()
	now := n.now()
	code, err := n.inv.Create(n.id, snap.Settings.NodeName, n.cfg.PublicEndpoints, ttl, now)
	if err != nil {
		n.log.Error("invite create failed", "err", err)
		writeError(w, http.StatusInternalServerError, "invite failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":       code,
		"node_id":    n.id.NodeID,
		"name":       snap.Settings.NodeName,
		"endpoints":  append([]string{}, n.cfg.PublicEndpoints...),
		"expires_at": now.Add(ttl).Unix(),
	})
}

// addPeerError は相手の追加の断り（400 で返す）。
type addPeerError string

func (e addPeerError) Error() string { return string(e) }

func (n *Node) handleAddPeer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Invite     string `json:"invite"`
		AllowView  *bool  `json:"allow_view"`
		AllowShare *bool  `json:"allow_share"`
		// ゲーム・静的サイト（4.13.1）は省けば OFF
		AllowAppsView  *bool `json:"allow_apps_view"`
		AllowAppsShare *bool `json:"allow_apps_share"`
		// チーム（4.15.1）も省けば OFF
		AllowTeamsView  *bool `json:"allow_teams_view"`
		AllowTeamsShare *bool `json:"allow_teams_share"`
		// ExpectedNodeID は管理者が相手と確かめたノード ID（画面が inspect の結果から送る）。違えば断る
		ExpectedNodeID string `json:"expected_node_id"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := n.now()
	inv, ok := n.parseInviteReq(w, req.Invite, now)
	if !ok {
		return
	}
	if req.ExpectedNodeID != "" && normalizeNodeID(req.ExpectedNodeID) != inv.NodeID {
		writeError(w, http.StatusBadRequest, "node id differs from the confirmed one")
		return
	}
	p, err := n.peerFromInvite(inv.NodeID, inv.Name, inv.EdPub, inv.WGPub, inv.Endpoints)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Enabled = true
	p.AllowView = req.AllowView == nil || *req.AllowView
	p.AllowShare = req.AllowShare == nil || *req.AllowShare
	p.AllowAppsView = req.AllowAppsView != nil && *req.AllowAppsView
	p.AllowAppsShare = req.AllowAppsShare != nil && *req.AllowAppsShare
	p.AllowTeamsView = req.AllowTeamsView != nil && *req.AllowTeamsView
	p.AllowTeamsShare = req.AllowTeamsShare != nil && *req.AllowTeamsShare
	p.AddedAt = now.Unix()
	newIP, _, _ := n.tunnelIPOf(p.WGPub)
	// 相手の合計が埋まっていれば自動の相手を 1 つ追い出す（4.14.3 の 4・4.14.9）ための材料
	snap := n.st.Snapshot()
	mq, seen := n.memQuarSet(), n.lastSeenMap(snap)
	var removed []removedPeer
	err = n.st.Update(func(s *store.State) error {
		removed = removed[:0]
		for _, q := range s.Peers {
			if q.NodeID == p.NodeID || q.EdPub == p.EdPub {
				return addPeerError("peer already registered")
			}
			ip, _, ok := n.tunnelIPOf(q.WGPub)
			if q.WGPub == p.WGPub || (ok && ip == newIP) {
				return collisionError(q)
			}
		}
		if len(s.Peers) >= MaxPeers {
			// 招待の相手は自動の相手より先：隔離中（ブロックする）→ 一度もつながっていない → 最後にオンラインだった
			// 時刻の古い順に 1 つ追い出す。自動の相手がいなければ断る
			e, ok := pickEvictee(s, mq, now, 0, seen)
			if !ok {
				return addPeerError("too many peers")
			}
			removed = append(removed, evictLocked(s, e, max(now.Unix(), 0)))
		}
		// 自動公開モードのブロックの一覧にあっても、招待で足すのは管理者の判断（一覧から外す。4.14.6）
		s.Unblock(p.NodeID)
		s.Peers = append(s.Peers, p)
		return nil
	})
	if err != nil {
		var ape addPeerError
		if errors.As(err, &ape) {
			writeError(w, http.StatusBadRequest, string(ape))
			return
		}
		n.log.Error("add peer failed", "err", err)
		writeError(w, http.StatusBadRequest, "invalid peer")
		return
	}
	n.afterRemoved(removed, now)
	n.mon.Log(p.NodeID, monitor.KindInfo, "peer added: "+p.Name)
	n.log.Info("peer added", "peer", p.NodeID, "name", p.Name, "endpoints", p.Endpoints)
	n.applyAfterAdmin()
	n.writePeerStatus(w, p.NodeID)
}

// parseInviteReq は本文の招待コードを読む（だめなら 400 を書いて ok=false）。
func (n *Node) parseInviteReq(w http.ResponseWriter, raw string, now time.Time) (*invite.Invite, bool) {
	code := strings.TrimSpace(raw)
	if code == "" || len(code) > 4096 {
		writeError(w, http.StatusBadRequest, "invalid invite")
		return nil, false
	}
	inv, err := n.inv.Parse(code, now)
	if err != nil || inv == nil {
		writeError(w, http.StatusBadRequest, "invalid invite")
		return nil, false
	}
	return inv, true
}

// normalizeNodeID は表示用の形（4 文字ごとの "-"・大文字）も受け付ける。
func normalizeNodeID(s string) string {
	return strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(s)))
}

// collisionError は WireGuard の鍵（トンネルのアドレス）がすでに登録した相手 q と同じときの断り。
// 招待は WireGuard の秘密鍵を持っていることを示さないので、他人の鍵を載せた招待を先に取り込まされることがある。
// q が一度もつながっていなければ、管理者がそれを見分けて消せるように名前を出す。
func collisionError(q store.Peer) error {
	if q.VerifiedAt == 0 {
		return addPeerError(fmt.Sprintf("tunnel address collides with peer %q (%s), which has never connected; if that peer is an impostor, delete it and add this invite again",
			q.Name, identity.FormatNodeID(q.NodeID)))
	}
	return addPeerError("tunnel address collides with another peer")
}

// handleInspectInvite は招待コードを、取り込むときと同じ検査をして中身を返す（取り込まない）。
// 画面はこの結果のノード ID を相手と確かめさせ、取り込むときに expected_node_id として送る
// （ブラウザーで JSON を読み直すと、Go と別の値を読まされることがあるので）。
func (n *Node) handleInspectInvite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Invite string `json:"invite"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	inv, ok := n.parseInviteReq(w, req.Invite, n.now())
	if !ok {
		return
	}
	p, err := n.peerFromInvite(inv.NodeID, inv.Name, inv.EdPub, inv.WGPub, inv.Endpoints)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snap := n.st.Snapshot()
	newIP, _, _ := n.tunnelIPOf(p.WGPub)
	registered := false
	var conflict error
	for _, q := range snap.Peers {
		if q.NodeID == p.NodeID || q.EdPub == p.EdPub {
			registered = true
			continue
		}
		if ip, _, ok := n.tunnelIPOf(q.WGPub); q.WGPub == p.WGPub || (ok && ip == newIP) {
			conflict = collisionError(q)
		}
	}
	out := map[string]any{
		"node_id":            p.NodeID,
		"node_id_display":    identity.FormatNodeID(p.NodeID),
		"name":               p.Name,
		"endpoints":          p.Endpoints,
		"issued_at":          inv.IssuedAt,
		"expires_at":         inv.ExpiresAt,
		"already_registered": registered,
	}
	if conflict != nil {
		out["conflict"] = conflict.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// peerFromInvite は招待の中身を確かめて store.Peer にする（自分・鍵の形・アドレスの重なり・接続先）。
func (n *Node) peerFromInvite(nodeID, name, edPub, wgPub string, endpoints []string) (store.Peer, error) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		return store.Peer{}, addPeerError("invalid invite")
	}
	if nodeID == n.id.NodeID {
		return store.Peer{}, addPeerError("this is our own invite")
	}
	ed, err := identity.DecodeEdPub(edPub)
	if err != nil || identity.NodeIDFromEdPub(ed) != nodeID {
		return store.Peer{}, addPeerError("invalid invite")
	}
	wg, err := identity.DecodeKey32(wgPub)
	if err != nil || wg == n.id.WGPub || wg == ([32]byte{}) {
		return store.Peer{}, addPeerError("invalid invite")
	}
	if identity.TunnelIPFromWGPub(wg) == n.id.TunnelIP {
		return store.Peer{}, addPeerError("tunnel address collides with this node")
	}
	if len(endpoints) > maxEndpoints {
		return store.Peer{}, addPeerError("invalid invite")
	}
	eps := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		if err := n.inv.ValidateEndpoint(ep); err != nil {
			return store.Peer{}, addPeerError("invalid invite endpoint")
		}
		if err := n.checkEndpointPolicy(ep); err != nil {
			return store.Peer{}, err
		}
		eps = append(eps, ep)
	}
	name = protocol.SanitizeText(name, protocol.MaxNameRunes, false)
	if name == "" {
		name = identity.FormatNodeID(nodeID)[:9]
	}
	return store.Peer{
		NodeID:    nodeID,
		Name:      name,
		EdPub:     identity.EncodeKey(ed),
		WGPub:     identity.EncodeKey(wg[:]),
		Endpoints: eps,
	}, nil
}

// checkEndpointPolicy は IP で書いた接続先が、送るときに断る宛先（ループバック・未指定・マルチキャスト・
// リンクローカル。tcpbind.CheckDestination）でないかを、tunnel と同じ読み方で確かめる。
// ホスト名は取り込むときには解決しない（送るたびに解決したアドレスで tunnel・tcpbind が確かめる）。
func (n *Node) checkEndpointPolicy(ep string) error {
	_, host, _, err := tunnel.ParseEndpoint(ep)
	if err != nil {
		return addPeerError("invalid invite endpoint")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil
	}
	if tcpbind.CheckDestination(ip, n.cfg.AllowLoopbackEndpoints) != nil {
		return addPeerError("invite endpoint " + protocol.SanitizeText(ep, 80, false) +
			" is not allowed (loopback, unspecified, multicast and link-local addresses are refused)")
	}
	return nil
}

func (n *Node) handlePatchPeer(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	var req struct {
		Name       *string `json:"name"`
		Enabled    *bool   `json:"enabled"`
		AllowView  *bool   `json:"allow_view"`
		AllowShare *bool   `json:"allow_share"`
		// ゲーム・静的サイト（4.13.1）
		AllowAppsView  *bool `json:"allow_apps_view"`
		AllowAppsShare *bool `json:"allow_apps_share"`
		// チーム（4.15.1）
		AllowTeamsView  *bool `json:"allow_teams_view"`
		AllowTeamsShare *bool `json:"allow_teams_share"`
		// Origin は "invite" だけ（自動の相手を「残す」＝招待の相手にする。4.14.8。招待の相手を自動にはできない）
		Origin *string `json:"origin"`
		// AllowLogin はログイン共有（Docs/AuroraLogin.md）。招待の相手だけ
		AllowLogin *bool `json:"allow_login"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var name string
	if req.Name != nil {
		name = protocol.SanitizeText(*req.Name, protocol.MaxNameRunes, false)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name must not be empty")
			return
		}
	}
	if req.Origin != nil && *req.Origin != originInvite {
		writeError(w, http.StatusBadRequest, "origin can only be set to invite")
		return
	}
	kept := false
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：停止するなら、外す前に相手へ知らせる（少し待つことがある）。
	// ログイン共有をオフにするなら、この鯖にいる相手の人のログインをその場で切る
	var plan loginEndPlan
	if cur, ok := n.st.Peer(nodeID); ok && n.peerActive(n.st.Snapshot(), cur) {
		switch {
		case req.Enabled != nil && !*req.Enabled:
			plan = n.planLoginEnd(cur)
		case req.AllowLogin != nil && !*req.AllowLogin && cur.AllowLogin:
			plan = loginEndPlan{peer: cur, local: true}
		}
	}
	// 管理者が画面を閉じても（依頼の ctx が取り消されても）知らせと切断は続ける（削除と同じく n.ctx）
	if plan.remote {
		n.endPeerLogins(n.ctx, plan.peer, "停止")
		plan.remote = false
	}
	errLoginPublic := errors.New("login sharing requires an invited peer")
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID != nodeID {
				continue
			}
			if req.Name != nil {
				s.Peers[i].Name = name
			}
			if req.Enabled != nil {
				s.Peers[i].Enabled = *req.Enabled
			}
			if req.AllowView != nil {
				s.Peers[i].AllowView = *req.AllowView
			}
			if req.AllowShare != nil {
				s.Peers[i].AllowShare = *req.AllowShare
			}
			if req.AllowAppsView != nil {
				s.Peers[i].AllowAppsView = *req.AllowAppsView
			}
			if req.AllowAppsShare != nil {
				s.Peers[i].AllowAppsShare = *req.AllowAppsShare
			}
			if req.AllowTeamsView != nil {
				s.Peers[i].AllowTeamsView = *req.AllowTeamsView
			}
			if req.AllowTeamsShare != nil {
				s.Peers[i].AllowTeamsShare = *req.AllowTeamsShare
			}
			if req.Origin != nil && s.Peers[i].IsPublic() {
				// 紹介元も消す（招待の相手は前の版の state.json と同じ形になり、前の版の edge に戻せる）
				s.Peers[i].Origin = ""
				s.Peers[i].IntroducedBy = ""
				kept = true
			}
			if req.AllowLogin != nil {
				if *req.AllowLogin && s.Peers[i].IsPublic() {
					return errLoginPublic
				}
				s.Peers[i].AllowLogin = *req.AllowLogin
			}
			return nil
		}
		return errNotFound
	})
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "peer not found")
		return
	}
	if errors.Is(err, errLoginPublic) {
		writeError(w, http.StatusBadRequest, errLoginPublic.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid change")
		return
	}
	if plan.local {
		why := "停止"
		if req.Enabled == nil || *req.Enabled {
			why = "ログイン共有をオフ"
		}
		plan.run(n.ctx, n, why)
	}
	if req.Enabled != nil && !*req.Enabled {
		n.dropClient(nodeID)
		n.forgetVotesBy(nodeID)
		// 無効にした相手の「見せている」（アプリ・チーム）は忘れる（つなぎ直したら次の心拍・hello で知る）
		n.forgetRemoteShares(nodeID)
	}
	if kept {
		n.mon.Log(nodeID, monitor.KindInfo, "public peer kept (now an invite peer)")
		n.log.Info("public peer kept", "peer", nodeID)
	}
	n.applyAfterAdmin()
	n.writePeerStatus(w, nodeID)
}

func (n *Node) handleDeletePeer(w http.ResponseWriter, nodeID string) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：消す前に相手へ知らせる（少し待つことがある）
	var plan loginEndPlan
	if cur, ok := n.st.Peer(nodeID); ok && n.peerActive(n.st.Snapshot(), cur) {
		plan = n.planLoginEnd(cur)
		if plan.remote {
			n.endPeerLogins(n.ctx, plan.peer, "削除")
			plan.remote = false
		}
	}
	at := max(n.now().Unix(), 0)
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID == nodeID {
				public := s.Peers[i].IsPublic()
				s.Peers = append(s.Peers[:i], s.Peers[i+1:]...)
				if public {
					// 管理者が消した自動の相手は、扉でも紹介でも足し直さない（4.14.6）
					s.Block(nodeID, reasonAdminDeleted, at)
				}
				return nil
			}
		}
		return errNotFound
	})
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "peer not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	n.forgetPeer(nodeID)
	plan.run(n.ctx, n, "削除")
	n.mon.Log(nodeID, monitor.KindInfo, "peer deleted")
	n.log.Info("peer deleted", "peer", nodeID)
	n.applyAfterAdmin()
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (n *Node) handleReleasePeer(w http.ResponseWriter, nodeID string) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	if _, err := n.releasePeer(nodeID); err != nil {
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "peer not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "release failed")
		return
	}
	n.applyAfterAdmin()
	n.writePeerStatus(w, nodeID)
}

func (n *Node) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled           *bool `json:"enabled"`
		ShareEnabled      *bool `json:"share_enabled"`
		AppsViewEnabled   *bool `json:"apps_view_enabled"`
		AppsShareEnabled  *bool `json:"apps_share_enabled"`
		TeamsViewEnabled  *bool `json:"teams_view_enabled"`
		TeamsShareEnabled *bool `json:"teams_share_enabled"`
		// 音楽・静的サイト（4.17。前の版では動画・ゲームと 1 つの切り替え）
		MusicShareEnabled   *bool    `json:"music_share_enabled"`
		SitesShareEnabled   *bool    `json:"sites_share_enabled"`
		NodeName            *string  `json:"node_name"`
		AlertPolicy         *string  `json:"alert_policy"`
		AlertThreshold      *int     `json:"alert_threshold"`
		QuarantineThreshold *float64 `json:"quarantine_threshold"`
		// PublicMode は自動公開モード（4.14）
		PublicMode *bool `json:"public_mode"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var name string
	if req.NodeName != nil {
		name = protocol.SanitizeText(*req.NodeName, protocol.MaxNameRunes, false)
		if name == "" {
			writeError(w, http.StatusBadRequest, "node_name must not be empty")
			return
		}
	}
	if req.AlertPolicy != nil {
		switch *req.AlertPolicy {
		case store.AlertOff, store.AlertWarn, store.AlertAuto:
		default:
			writeError(w, http.StatusBadRequest, "alert_policy must be off, warn or auto")
			return
		}
	}
	if req.AlertThreshold != nil && (*req.AlertThreshold < 1 || *req.AlertThreshold > 10) {
		writeError(w, http.StatusBadRequest, "alert_threshold must be 1-10")
		return
	}
	if q := req.QuarantineThreshold; q != nil && (*q < 10 || *q > 10000 || *q != *q) {
		writeError(w, http.StatusBadRequest, "quarantine_threshold must be 10-10000")
		return
	}
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：Aurora-Link 全体をオフにするなら、外す前に相手全員へ知らせ、
	// あとでこの鯖にいる相手の人のログインも切る
	before := n.st.Snapshot()
	turningOff := req.Enabled != nil && !*req.Enabled && before.Settings.Enabled && !n.isIsolated(before)
	if turningOff {
		n.endAllLogins(n.ctx, before, "Aurora-Link をオフ", true, false)
	}
	err := n.st.Update(func(s *store.State) error {
		if req.Enabled != nil {
			s.Settings.Enabled = *req.Enabled
		}
		// 音楽・静的サイトは送られたときだけ書く（ポインターは作り直す。Snapshot の写しと分け合わない）
		if req.MusicShareEnabled != nil {
			v := *req.MusicShareEnabled
			s.Settings.MusicShareEnabled = &v
		}
		if req.SitesShareEnabled != nil {
			v := *req.SitesShareEnabled
			s.Settings.SitesShareEnabled = &v
		}
		if req.ShareEnabled != nil {
			s.Settings.ShareEnabled = *req.ShareEnabled
		}
		if req.AppsViewEnabled != nil {
			s.Settings.AppsViewEnabled = *req.AppsViewEnabled
		}
		if req.AppsShareEnabled != nil {
			s.Settings.AppsShareEnabled = *req.AppsShareEnabled
		}
		if req.TeamsViewEnabled != nil {
			s.Settings.TeamsViewEnabled = *req.TeamsViewEnabled
		}
		if req.TeamsShareEnabled != nil {
			s.Settings.TeamsShareEnabled = *req.TeamsShareEnabled
		}
		if req.NodeName != nil {
			s.Settings.NodeName = name
		}
		if req.AlertPolicy != nil {
			s.Settings.AlertPolicy = *req.AlertPolicy
		}
		if req.AlertThreshold != nil {
			s.Settings.AlertThreshold = *req.AlertThreshold
		}
		if req.QuarantineThreshold != nil {
			s.Settings.QuarantineThreshold = *req.QuarantineThreshold
		}
		if req.PublicMode != nil {
			s.Settings.PublicMode = *req.PublicMode
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid settings")
		return
	}
	if req.QuarantineThreshold != nil {
		n.mon.SetThreshold(*req.QuarantineThreshold)
	}
	n.mon.Log("", monitor.KindInfo, "settings changed")
	n.applyAfterAdmin()
	if turningOff {
		n.endAllLogins(n.ctx, before, "Aurora-Link をオフ", false, true)
	}
	writeJSON(w, http.StatusOK, n.status())
}

func (n *Node) handleIsolate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	n.selfIsolate(req.Reason, "admin")
	writeJSON(w, http.StatusOK, n.status())
}

func (n *Node) handleReleaseIsolation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch err := n.releaseWithCode(req.Code); {
	case err == nil:
		writeJSON(w, http.StatusOK, n.status())
	case errors.Is(err, errLocked):
		writeError(w, http.StatusTooManyRequests, "too many wrong codes; try again later")
	case errors.Is(err, errNotIsolated):
		writeError(w, http.StatusConflict, "not isolated")
	case errors.Is(err, errWrongCode):
		writeError(w, http.StatusForbidden, "wrong code")
	default:
		n.log.Error("release isolation failed", "err", err)
		writeError(w, http.StatusInternalServerError, "release failed")
	}
}

// applyAfterAdmin は管理者の変更をすぐトンネルに反映する（失敗したら後で繰り返す）。
func (n *Node) applyAfterAdmin() {
	if err := n.applyNow(false); err != nil {
		n.log.Error("tunnel apply failed", "err", err)
		n.kick()
	}
}

func (n *Node) writePeerStatus(w http.ResponseWriter, nodeID string) {
	p, ok := n.st.Peer(nodeID)
	if !ok {
		writeError(w, http.StatusNotFound, "peer not found")
		return
	}
	writeJSON(w, http.StatusOK, n.peerStatus(n.st.Snapshot(), p, n.statsByKey(), n.now()))
}

// handleFetch は core の依頼を相手の GET /aurora/v1/{rest} に取り次ぎ、応答を検査して返す。
// 形の違う依頼（ノード ID・パス・signals・public/peers）は core_violation。未登録・無効・隔離中・見ないは 403/404 だけ。
// 相手に送る依頼は相手ごとの回数・同時の数（limits.go）の中だけ。超えた分は送らずにすぐ 503 busy を返す
// （この鯖の利用者がどれだけ依頼しても、相手にこの鯖を「回数の上限を超えた」と数えさせない）。
func (n *Node) handleFetch(w http.ResponseWriter, r *http.Request, rest string) {
	node, prest, ok := strings.Cut(rest, "/")
	if !ok || !protocol.NodeIDRe.MatchString(node) {
		n.coreViolation("fetch: bad node id")
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	route, ok := protocol.ParsePeerPath(prest)
	// signals と紹介（public/peers。4.14.5）は edge どうしのもので、core が取り次がせることはない
	if !ok || route.Kind == protocol.KindSignals || route.Kind == protocol.KindPublicPeers {
		n.coreViolation("fetch: bad path: " + prest)
		writeError(w, http.StatusBadRequest, "bad path")
		return
	}
	q := ""
	if hasQuery(route.Kind) {
		vals, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad query")
			return
		}
		if q, ok = protocol.CleanQuery(vals.Get("q")); !ok {
			writeError(w, http.StatusBadRequest, "query too long")
			return
		}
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
		writeError(w, http.StatusNotFound, "unknown peer")
		return
	}
	if route.Kind.IsApp() {
		// ゲーム・静的サイトは動画の「見る」とは別の条件（4.13.1・4.13.5）。相手が「見せている」と知らせてきて
		// いなければ送らない（古い版の相手に送ると unknown_path の点数にされる）
		if !n.peerActive(snap, peer) {
			writeError(w, http.StatusForbidden, "peer not available")
			return
		}
		if !n.appsViewable(snap, peer) {
			writeError(w, http.StatusForbidden, "apps not shared")
			return
		}
		// 予算を超えたアプリの新しいファイルは、TTL のあいだ相手に取りに行かない（4.13.5。超えたときに app_budget を記録済み）
		if route.Kind == protocol.KindAppFile && n.budget.Refuses(apps.Key(node, route.App, route.AppID), route.FilePath) {
			writeError(w, http.StatusForbidden, "app too large")
			return
		}
	} else if route.Kind.IsTeam() {
		// チームも動画の「見る」とは別の条件（4.15.1・4.15.3）。相手が「見せている」と知らせてきていなければ送らない
		// （古い版の相手に送ると unknown_path の点数にされる）
		if !n.peerActive(snap, peer) {
			writeError(w, http.StatusForbidden, "peer not available")
			return
		}
		if !n.teamsViewable(snap, peer) {
			writeError(w, http.StatusForbidden, "teams not shared")
			return
		}
	} else if route.Kind.IsMusic() {
		// 音楽は動画の「見る」に従うが、相手が「見せている」（音楽の口がある）と知らせてきていなければ送らない
		// （音楽を知らない古い版の相手に送ると unknown_path の点数にされる。4.16.1）
		if !n.peerActive(snap, peer) || !peer.AllowView {
			writeError(w, http.StatusForbidden, "peer not available")
			return
		}
		if !n.musicViewable(snap, peer) {
			writeError(w, http.StatusForbidden, "music not shared")
			return
		}
	} else if !n.peerActive(snap, peer) || !peer.AllowView {
		writeError(w, http.StatusForbidden, "peer not available")
		return
	}
	if until, down := n.fetchHold(peer); down {
		// 届かない相手・429 の待ちの間は送らない（枠も回数も使わない）
		if !until.IsZero() {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(until.Sub(n.now()).Seconds()+0.5))))
			writeError(w, http.StatusTooManyRequests, "rate limited by peer")
			return
		}
		writeError(w, http.StatusBadGateway, "peer unreachable")
		return
	}
	isFile := route.Kind == protocol.KindAppFile
	if isFile {
		// ファイル（4.13.5）：ページを開くと一度にたくさん読むので待つが、待つあいだはほかの枠を持たない
		// （待っているファイルで fetchPool・outInfl を埋めて、動画・一覧・詳細・サムネイルを 503 にさせない）。
		// 1. 相手ごとのファイルの枠（outApps。相手の受ける上限 peerAppConcurrency より少なく）を待つ。持てるのは 8 本だけ
		relApp, ok := n.outApps.acquire(r.Context(), node, appWait)
		if !ok {
			busy(w)
			return
		}
		defer relApp()
		// 2. 送る回数を、appRateReserve 回分を残して待つ（持っているのは outApps だけ）。動画などは残した分を使う
		if !waitAllow(r.Context(), func() bool { return n.outRL.AllowAbove(node, appRateReserve) }, appWait) {
			busy(w)
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(appFetchWriteTimeout))
	}
	// 内部 API の取り次ぎの枠（相手ごと・全体。待たない）。ファイルは outApps の 8 本までしかここに来ない
	relFetch, ok := n.fetchPool.acquire(r.Context(), node, 0)
	if !ok {
		busy(w)
		return
	}
	defer relFetch()
	// 相手へ送っている依頼の数（相手ごと。少し待つ。ファイルは appWait まで。ファイルが持てるのは 12 のうち 8 まで）
	inflWait := outInflightWait
	if isFile {
		inflWait = appWait
	}
	relOut, ok := n.outInfl.acquire(r.Context(), node, inflWait)
	if !ok {
		busy(w)
		return
	}
	defer relOut()
	if isMediaKind(route.Kind) {
		// 動画は相手の受ける上限（peerMediaConcurrency）より少なく
		relMedia, ok := n.outMedia.acquire(r.Context(), node, outInflightWait)
		if !ok {
			busy(w)
			return
		}
		defer relMedia()
	}
	if !isFile && !n.outRL.Allow(node) {
		busy(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout(route.Kind))
	defer cancel()
	resp, err := n.peerGet(ctx, peer, route, q)
	if err != nil {
		if r.Context().Err() == nil {
			// 呼び出し元が切ったのでなければ、相手に届かなかった（しばらく同じ相手へは送らない）
			n.markDown(node)
		}
		n.log.Debug("fetch: peer unreachable", "peer", node, "kind", route.Kind.String(), "err", err)
		writeError(w, http.StatusBadGateway, "peer unreachable")
		return
	}
	defer resp.Body.Close()
	n.clearDown(node)
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
	case code == http.StatusNotFound:
		writeError(w, http.StatusNotFound, "not found")
		return
	case code == http.StatusForbidden:
		writeError(w, http.StatusForbidden, "forbidden by peer")
		return
	case code == http.StatusTooManyRequests:
		// 混み具合は不正ではない（点数にしない）。Retry-After があればその間は送らない
		if d := parseRetryAfter(resp.Header.Get("Retry-After")); d > 0 {
			n.setCooldown(node, d)
		}
		writeError(w, http.StatusTooManyRequests, "rate limited by peer")
		return
	case code == http.StatusServiceUnavailable:
		// 相手の鯖が混んでいる（相手の nginx の上限・相手の edge の枠）。点数にしない
		busy(w)
		return
	case code >= 400:
		// 5xx（相手の鯖の不調・作り直し）と、ほかの 4xx は正しい相手でも返しうるので点数にしない
		n.log.Debug("fetch: peer returned an error", "peer", node, "kind", route.Kind.String(), "status", code)
		writeError(w, http.StatusBadGateway, "peer error")
		return
	default:
		// 1xx・200 以外の 2xx・3xx は、決まりどおりの edge は返さない
		n.score(node, monitor.KindBadStatus, fmt.Sprintf("%s: status %d", route.Kind, code))
		writeError(w, http.StatusBadGateway, "bad response from peer")
		return
	}
	if bufferedJSON(route.Kind) {
		// 本文を溜める枠は、相手が応答を返し始めてから取る（応答の遅い相手に枠を持たせない）
		rel, ok := n.outBuf.acquire(r.Context(), node, bufWait)
		if !ok {
			busy(w)
			return
		}
		defer rel()
	}
	report := func(kind monitor.Kind, detail string) {
		n.score(node, kind, detail)
	}
	exp := expect{nodeID: node, videoID: route.VideoID}
	if isFile {
		key := apps.Key(node, route.App, route.AppID)
		exp.budget = func(size int64) (*apps.Ticket, error) { return n.budget.Begin(key, route.FilePath, size) }
		exp.overBudget = func(detail string) {
			n.score(node, monitor.KindAppBudget, route.App+" "+route.AppID+": "+detail)
		}
	}
	hello, ok := n.relay(w, resp, route, exp, report)
	if !ok {
		writeError(w, http.StatusBadGateway, "bad response from peer")
		return
	}
	if hello != nil {
		n.mu.Lock()
		rt := n.rtLocked(node)
		rt.remoteStatus = hello.Status
		rt.remoteVersion = hello.Version
		rt.remoteApps = hello.Apps
		rt.remoteTeams = hello.Teams
		rt.remoteMusic = hello.Music
		rt.remotePublic = hello.Public
		rt.remoteLogin = hello.Login
		rt.remoteLoginMove = hello.LoginMove
		rt.remoteLoginClose = hello.LoginClose
		rt.remoteLoginMultiHome = hello.LoginMultiHome
		rt.remoteLoginName = hello.LoginName
		rt.remoteLoginRedirect = hello.LoginRedirect
		n.mu.Unlock()
		if hello.Status == protocol.StatusIsolating {
			n.mon.Log(node, monitor.KindPeerIsolating, "hello status isolating")
			n.quarantine(node, reasonPeerIsolatingPrefix+"hello", kindIsolating, false)
		}
	}
}

// busy は 503 {"error":"busy"}（Retry-After 付き）。
func busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, "busy")
}

// fetchTimeout は相手への取り次ぎの時間の上限（JSON は core の一覧の待ち時間（8 秒）に合わせる）。
func fetchTimeout(k protocol.Kind) time.Duration {
	switch k {
	case protocol.KindSegment, protocol.KindThumbnail, protocol.KindAppThumbnail, protocol.KindMusicSegment, protocol.KindMusicCover:
		return upstreamTimeout(k)
	case protocol.KindAppFile:
		return 300 * time.Second
	}
	return 8 * time.Second
}

// fetchHold は相手へ今は送らないか：429 の Retry-After の待ち（until が非ゼロ）か、
// 届かなかったあとでハンドシェイクが新しくなっていない（downHold の間）。
func (n *Node) fetchHold(p store.Peer) (until time.Time, hold bool) {
	now := n.now()
	n.mu.Lock()
	cd := n.cooldown[p.NodeID]
	down, isDown := n.downAt[p.NodeID]
	n.mu.Unlock()
	if now.Before(cd) {
		return cd, true
	}
	if !isDown || now.Sub(down) >= downHold {
		return time.Time{}, false
	}
	_, key, ok := n.tunnelIPOf(p.WGPub)
	if !ok {
		return time.Time{}, true
	}
	if hs := n.statsByKey()[key].LastHandshake; hs.After(down) {
		return time.Time{}, false
	}
	return time.Time{}, true
}

func (n *Node) setCooldown(node string, d time.Duration) {
	n.mu.Lock()
	n.cooldown[node] = n.now().Add(d)
	n.mu.Unlock()
}

func (n *Node) markDown(node string) {
	n.mu.Lock()
	n.downAt[node] = n.now()
	n.mu.Unlock()
}

func (n *Node) clearDown(node string) {
	n.mu.Lock()
	delete(n.downAt, node)
	n.mu.Unlock()
}
