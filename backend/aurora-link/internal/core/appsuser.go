package core

import (
	"context"
	"net/http"
	"time"

	"aurora-link/internal/protocol"
)

// 利用者向けのゲーム・静的サイト（/api/aurora/{games,sites}...。Docs/AuroraLink.md 4.13.7）。

// nodeApp は相手のアプリに、どの鯖のものかと開く URL（core だけが作る）を足したもの。
type nodeApp struct {
	protocol.App
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	URL      string `json:"url"`
}

// aggAppItem は集めた一覧の 1 件（並べるための時刻付き。URL は選んだあとで作る）。
type aggAppItem struct {
	v nodeApp
	t time.Time
}

// newerAppItem は新しい順（同じ時刻ならノード ID・ID の順）で a が先か。
func newerAppItem(a, b aggAppItem) bool {
	if !a.t.Equal(b.t) {
		return a.t.After(b.t)
	}
	if a.v.NodeID != b.v.NodeID {
		return a.v.NodeID < b.v.NodeID
	}
	return a.v.ID < b.v.ID
}

// appsBytes は Clean したアプリの一覧が持つメモリの見積もり（videosBytes と同じ考え方）。
func appsBytes(as []protocol.App) int64 {
	n := int64(listEntryOverhead) + int64(cap(as))*appHeaderBytes
	for i := range as {
		n += int64(len(as[i].ID) + len(as[i].Kind) + len(as[i].Title) + len(as[i].Description) +
			len(as[i].CreatedAt) + len(as[i].Entry))
	}
	return n
}

// fetchAppList は相手のアプリの一覧を edge から読み、確かめる（fetchList のアプリ版）。
func (s *Server) fetchAppList(ctx context.Context, kind, node, q string) ([]protocol.App, func(), int, string) {
	route := protocol.Route{Kind: protocol.KindAppList, App: kind}
	var list protocol.AppList
	release, err := s.fetchJSON(ctx, node, route, q, func(data []byte) error {
		l, err := protocol.DecodeAppList(data)
		if err != nil {
			return err
		}
		list = l
		return nil
	})
	if err != nil {
		code, msg := mapEdgeError(err)
		return nil, nil, code, msg
	}
	if err := list.Clean(kind); err != nil {
		release()
		return nil, nil, http.StatusBadGateway, "bad_response"
	}
	return list.Apps, release, http.StatusOK, ""
}

// appURL は相手 node のアプリ a を開く URL（AURORA_APPS_ORIGIN が無い・形が違えば空）。
func (s *Server) appURL(a protocol.App, node string) string {
	if s.apps == nil {
		return ""
	}
	return s.apps.url(a.Kind, a.ID, node, a.Entry)
}

// viewablePeer は相手 node のアプリを見てよいときだけ、その相手と状態を返す（だめなら edge に送らず 404）。
func (s *Server) viewablePeer(ctx context.Context, node string) (edgePeer, bool) {
	if s.apps == nil {
		return edgePeer{}, false
	}
	st, err := s.status.get(ctx)
	if err != nil {
		return edgePeer{}, false
	}
	p, ok := st.peer(node)
	if !ok || !s.appsViewable(st, p) {
		return edgePeer{}, false
	}
	return p, true
}

// GET /api/aurora/games?q=・/api/aurora/sites?q=
//
// /api/aurora/videos と同じ作り（aggSlots・listFlights・listBudget を分け合う）。相手の 403（見せるのをやめたばかり）は
// errors に入れず黙って飛ばす。使えないときは {"apps":[],"errors":[]}。
func (s *Server) handleAllApps(w http.ResponseWriter, r *http.Request, kind string) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	errs := []peerError{}
	if s.apps == nil {
		writeAggregateOf(w, "apps", []aggAppItem(nil), func(it *aggAppItem) any { return &it.v }, errs)
		return
	}
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	if !s.appsEnabled(st) {
		writeAggregateOf(w, "apps", []aggAppItem(nil), func(it *aggAppItem) any { return &it.v }, errs)
		return
	}
	release, ok := s.aggSlots.acquire(r.Context(), s.bufWait)
	if !ok {
		writeBusy(w)
		return
	}
	defer release()
	var targets []edgePeer
	for _, p := range st.Peers {
		if p.Online && s.appsViewable(st, p) {
			if len(targets) >= aggregateMaxPeers {
				errs = append(errs, peerError{p.NodeID, "skipped"})
				continue
			}
			targets = append(targets, p)
		}
	}
	results := s.gatherLists(r.Context(), kind, targets, q)
	defer s.releaseResults(results)

	per := make([][]aggAppItem, 0, len(targets))
	for i, p := range targets {
		if results[i].err == "forbidden" {
			// 相手が見せるのをやめたばかり（心拍で remote_apps が false になる前）
			continue
		}
		if results[i].err != "" || results[i].list == nil {
			msg := results[i].err
			if msg == "" {
				msg = "busy"
			}
			errs = append(errs, peerError{p.NodeID, msg})
			continue
		}
		as := results[i].list.apps
		list := make([]aggAppItem, 0, len(as))
		for _, a := range as {
			t, _ := time.Parse(time.RFC3339, a.CreatedAt)
			list = append(list, aggAppItem{nodeApp{App: a, NodeID: p.NodeID, NodeName: p.Name}, t})
		}
		per = append(per, list)
	}
	out := fairMergeBy(per, aggregateMaxVideos, newerAppItem)
	// URL は選んだものにだけ作る（全部の相手の全部の項目には作らない）
	kept := out[:0]
	for _, it := range out {
		if it.v.URL = s.appURL(it.v.App, it.v.NodeID); it.v.URL != "" {
			kept = append(kept, it)
		}
	}
	writeAggregateOf(w, "apps", kept, func(it *aggAppItem) any { return &it.v }, errs)
}

// GET /api/aurora/peers/{node}/{games,sites}?q=
func (s *Server) handlePeerApps(w http.ResponseWriter, r *http.Request, kind string) {
	node, ok := pathNode(r)
	if !ok {
		notFound(w, r)
		return
	}
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	peer, ok := s.viewablePeer(ctx, node)
	if !ok {
		notFound(w, r)
		return
	}
	as, release, code, msg := s.fetchAppList(ctx, kind, node, q)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	defer release()
	out := make([]nodeApp, 0, len(as))
	for _, a := range as {
		if u := s.appURL(a, node); u != "" {
			out = append(out, nodeApp{a, node, peer.Name, u})
		}
	}
	writeJSON(w, http.StatusOK, map[string][]nodeApp{"apps": out})
}

// GET /api/aurora/peers/{node}/{games,sites}/{id}
func (s *Server) handlePeerApp(w http.ResponseWriter, r *http.Request, kind string) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.AppIDRe.MatchString(id) {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	peer, ok := s.viewablePeer(ctx, node)
	if !ok {
		notFound(w, r)
		return
	}
	var a protocol.App
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindAppDetail, App: kind, AppID: id}, "",
		func(data []byte) error { return decodeJSONValue(data, &a) })
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer release()
	if err := a.Clean(kind); err != nil || a.ID != id {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	u := s.appURL(a, node)
	if u == "" {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, nodeApp{a, node, peer.Name, u})
}

// GET /api/aurora/peers/{node}/{games,sites}/{id}/thumbnail（動画のサムネイルと同じ確かめ）
func (s *Server) handleAppThumbnail(w http.ResponseWriter, r *http.Request, kind string) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.AppIDRe.MatchString(id) {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, ok := s.viewablePeer(ctx, node); !ok {
		notFound(w, r)
		return
	}
	route := protocol.Route{Kind: protocol.KindAppThumbnail, App: kind, AppID: id}
	resp, err := s.edge.fetch(ctx, node, route, "")
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		he := newEdgeHTTPError(resp)
		code, msg := mapEdgeStatus(he.Code, he.Busy)
		writeError(w, code, msg)
		return
	}
	max := route.MaxBytes()
	if resp.ContentLength > max {
		writeError(w, http.StatusBadGateway, "too_large")
		return
	}
	ct := allowedImageType(resp.Header.Get("Content-Type"))
	if ct == "" {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	prefix, ok := readMediaPrefix(resp.Body, imageSniffLen)
	if !ok || len(prefix) == 0 {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	if sniffed, ok := sniffImage(prefix); !ok || sniffed != ct {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	setMediaHeaders(w.Header(), ct, resp.ContentLength)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	streamBody(w, prefix, markupGuard(prefix, resp.Body), max, resp.ContentLength)
}
