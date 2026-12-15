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
	"net/url"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 内部 API（core だけ、X-Aurora-Key 必須。Docs/AuroraLink.md §4.7）。
const (
	internalPrefix      = "/internal/v1/"
	maxInternalBody     = 64 << 10
	maxInternalInflight = 256
	maxTTLHours         = 30 * 24
	defaultEventsLimit  = 100
	maxEventsLimit      = 500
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

// serveInternal は内部 API の入口：healthz 以外は鍵 → 同時の数 → パスの検査 → 振り分け。
func (n *Node) serveInternal(w http.ResponseWriter, r *http.Request) {
	raw := requestPath(r)
	if r.Method == http.MethodGet && raw == internalPrefix+"healthz" {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if !n.checkKey(r) {
		n.log.Warn("internal api: bad key", "remote", remoteHost(r))
		n.hitTripwire(TripwireInternalAuth, "bad key from "+remoteHost(r))
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	select {
	case n.internalSem <- struct{}{}:
		defer func() { <-n.internalSem }()
	default:
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	}
	rest, ok := strings.CutPrefix(raw, internalPrefix)
	if !ok || hasBadPathChars(raw) || r.URL.Path != raw {
		n.coreViolation("bad path: " + raw)
		writeError(w, http.StatusBadRequest, "bad path")
		return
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

func (n *Node) handleEvents(w http.ResponseWriter, r *http.Request) {
	limit := defaultEventsLimit
	if s := r.URL.Query().Get("limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 {
			writeError(w, http.StatusBadRequest, "bad limit")
			return
		}
		limit = min(v, maxEventsLimit)
	}
	ev := n.mon.Events(limit)
	if ev == nil {
		ev = []monitor.Event{}
	}
	if len(ev) > limit {
		ev = ev[:limit]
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
	}
	if err := decodeBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	code := strings.TrimSpace(req.Invite)
	if code == "" || len(code) > 4096 {
		writeError(w, http.StatusBadRequest, "invalid invite")
		return
	}
	now := n.now()
	inv, err := n.inv.Parse(code, now)
	if err != nil || inv == nil {
		writeError(w, http.StatusBadRequest, "invalid invite")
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
	p.AddedAt = now.Unix()
	newIP, _, _ := n.tunnelIPOf(p.WGPub)
	err = n.st.Update(func(s *store.State) error {
		if len(s.Peers) >= MaxPeers {
			return addPeerError("too many peers")
		}
		for _, q := range s.Peers {
			if q.NodeID == p.NodeID || q.EdPub == p.EdPub {
				return addPeerError("peer already registered")
			}
			ip, _, ok := n.tunnelIPOf(q.WGPub)
			if q.WGPub == p.WGPub || (ok && ip == newIP) {
				return addPeerError("tunnel address collides with another peer")
			}
		}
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
	n.mon.Log(p.NodeID, monitor.KindInfo, "peer added: "+p.Name)
	n.log.Info("peer added", "peer", p.NodeID, "name", p.Name, "endpoints", p.Endpoints)
	n.applyAfterAdmin()
	n.writePeerStatus(w, p.NodeID)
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
			return nil
		}
		return errNotFound
	})
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "peer not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid change")
		return
	}
	if req.Enabled != nil && !*req.Enabled {
		n.dropClient(nodeID)
	}
	n.applyAfterAdmin()
	n.writePeerStatus(w, nodeID)
}

func (n *Node) handleDeletePeer(w http.ResponseWriter, nodeID string) {
	if !protocol.NodeIDRe.MatchString(nodeID) {
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	err := n.st.Update(func(s *store.State) error {
		for i := range s.Peers {
			if s.Peers[i].NodeID == nodeID {
				s.Peers = append(s.Peers[:i], s.Peers[i+1:]...)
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
		Enabled             *bool    `json:"enabled"`
		ShareEnabled        *bool    `json:"share_enabled"`
		NodeName            *string  `json:"node_name"`
		AlertPolicy         *string  `json:"alert_policy"`
		AlertThreshold      *int     `json:"alert_threshold"`
		QuarantineThreshold *float64 `json:"quarantine_threshold"`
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
	err := n.st.Update(func(s *store.State) error {
		if req.Enabled != nil {
			s.Settings.Enabled = *req.Enabled
		}
		if req.ShareEnabled != nil {
			s.Settings.ShareEnabled = *req.ShareEnabled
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
	writeJSON(w, http.StatusOK, n.peerStatus(p, n.statsByKey(), n.now()))
}

// handleFetch は core の依頼を相手の GET /aurora/v1/{rest} に取り次ぎ、応答を検査して返す。
// 形の違う依頼（ノード ID・パス・signals）は core_violation。未登録・無効・隔離中・見ないは 403/404 だけ。
func (n *Node) handleFetch(w http.ResponseWriter, r *http.Request, rest string) {
	node, prest, ok := strings.Cut(rest, "/")
	if !ok || !protocol.NodeIDRe.MatchString(node) {
		n.coreViolation("fetch: bad node id")
		writeError(w, http.StatusBadRequest, "bad node id")
		return
	}
	route, ok := protocol.ParsePeerPath(prest)
	if !ok || route.Kind == protocol.KindSignals {
		n.coreViolation("fetch: bad path: " + prest)
		writeError(w, http.StatusBadRequest, "bad path")
		return
	}
	q := ""
	if route.Kind == protocol.KindVideoList {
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
	if !n.peerActive(peer) || !peer.AllowView {
		writeError(w, http.StatusForbidden, "peer not available")
		return
	}
	if route.Kind == protocol.KindHello || route.Kind == protocol.KindVideoList || route.Kind == protocol.KindVideoDetail || route.Kind == protocol.KindPlaylist {
		rel, ok := n.acquireBuf(r.Context())
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "busy")
			return
		}
		defer rel()
	}
	ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout(route.Kind))
	defer cancel()
	resp, err := n.peerGet(ctx, peer, route, q)
	if err != nil {
		n.log.Debug("fetch: peer unreachable", "peer", node, "kind", route.Kind.String(), "err", err)
		writeError(w, http.StatusBadGateway, "peer unreachable")
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		writeError(w, http.StatusNotFound, "not found")
		return
	case http.StatusForbidden:
		writeError(w, http.StatusForbidden, "forbidden by peer")
		return
	case http.StatusTooManyRequests:
		// 混み具合は不正ではない（点数にしない）
		writeError(w, http.StatusTooManyRequests, "rate limited by peer")
		return
	case http.StatusServiceUnavailable:
		// 相手の鯖が混んでいる（相手の nginx の上限・相手の edge の枠）。点数にしない
		writeError(w, http.StatusServiceUnavailable, "busy")
		return
	default:
		n.score(node, monitor.KindBadStatus, fmt.Sprintf("%s: status %d", route.Kind, resp.StatusCode))
		writeError(w, http.StatusBadGateway, "bad response from peer")
		return
	}
	report := func(kind monitor.Kind, detail string) {
		n.score(node, kind, detail)
	}
	hello, ok := n.relay(w, resp, route, expect{nodeID: node, videoID: route.VideoID}, report)
	if !ok {
		writeError(w, http.StatusBadGateway, "bad response from peer")
		return
	}
	if hello != nil {
		n.mu.Lock()
		rt := n.rtLocked(node)
		rt.remoteStatus = hello.Status
		rt.remoteVersion = hello.Version
		n.mu.Unlock()
		if hello.Status == protocol.StatusIsolating {
			n.mon.Log(node, monitor.KindPeerIsolating, "hello status isolating")
			n.quarantine(node, reasonPeerIsolatingPrefix+"hello", false)
		}
	}
}
