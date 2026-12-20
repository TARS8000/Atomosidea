package core

import (
	"context"
	"errors"
	"net/http"
	"time"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

// 音楽（music-api。Docs/AuroraLink.md 4.16）。動画と同じ作り：
//   - 相手向け（/export/v1/music...。4.16.4）：edge が見せる条件（動画の「見せる」）を確かめてから送ってくる。この鯖の匿名の
//     公開 API で読める曲のうち、aurora_share の付いたものだけを返す。ジャケット・HLS は先に詳細で確かめる。
//   - 利用者向け（/api/aurora/music・/api/aurora/peers/{node}/music...。4.16.5）。

// listKindMusic は listFlights のキーの種類。
const listKindMusic = "music"

// musicCacheKey は publicCache のキー（動画の ID・アプリの "g:"・"s:"・チームの "t:" と重ならないよう "m:" を付ける）。
func musicCacheKey(id string) string { return "m:" + id }

// ---- 相手向け（export） ----

func (s *Server) exportMusic(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	switch route.Kind {
	case protocol.KindMusicList:
		s.exportMusicList(w, r)
	case protocol.KindMusicDetail:
		s.exportMusicDetail(w, r, route)
	case protocol.KindMusicCover:
		s.exportMusicCover(w, r, route)
	case protocol.KindMusicPlaylist, protocol.KindMusicSegment:
		s.exportMusicHLS(w, r, route)
	default:
		notFound(w, r)
	}
}

func (s *Server) exportMusicList(w http.ResponseWriter, r *http.Request) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	release, ok := s.expBuf.acquire(r.Context(), s.bufWait)
	if !ok {
		exportBusy(w)
		return
	}
	defer release()
	ms, err := s.site.ListMusic(r.Context(), q)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	list := protocol.MusicList{Music: ms}
	if err := list.Clean(); err != nil {
		writeError(w, http.StatusBadGateway, "site_unavailable")
		return
	}
	b, _, err := protocol.MarshalMusicList(list, protocol.MaxJSONBytes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal")
		return
	}
	writeRawJSON(w, http.StatusOK, b)
}

func (s *Server) exportMusicDetail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sm, err := s.publicMusic(r.Context(), route.MusicID, false)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	m, err := sm.ToProtocol()
	if err != nil {
		notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) exportMusicCover(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sm, err := s.publicMusic(r.Context(), route.MusicID, true)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	if !sm.HasCover() {
		notFound(w, r)
		return
	}
	body, size, err := s.site.OpenMusicCover(r.Context(), sm.ID, sm.CoverPath)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()
	prefix, ok := readMediaPrefix(body, imageSniffLen)
	if !ok {
		writeSiteError(w, errors.New("cover read failed"))
		return
	}
	ct, ok := sniffImage(prefix)
	if !ok || len(prefix) == 0 {
		notFound(w, r)
		return
	}
	setMediaHeaders(w.Header(), ct, size)
	w.WriteHeader(http.StatusOK)
	streamBody(w, prefix, markupGuard(prefix, body), protocol.MaxThumbnailBytes, size)
}

func (s *Server) exportMusicHLS(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	// HLS は ID を知っていれば nginx から読めてしまうので、必ず先に（印も含めて）確かめる
	if _, err := s.publicMusic(r.Context(), route.MusicID, true); err != nil {
		writeSiteError(w, err)
		return
	}
	if route.Kind == protocol.KindMusicPlaylist {
		release, ok := s.expBuf.acquire(r.Context(), s.bufWait)
		if !ok {
			exportBusy(w)
			return
		}
		defer release()
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	body, size, err := s.site.OpenMusicHLS(ctx, route.MusicID, route.HLSPath)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()
	if route.Kind == protocol.KindMusicPlaylist {
		data, err := siteclient.ReadCappedLen(body, protocol.MaxPlaylistBytes, size)
		if err != nil {
			writeSiteError(w, err)
			return
		}
		pl, err := validateMusicPlaylist(data, route.HLSPath)
		if err != nil {
			notFound(w, r)
			return
		}
		setMediaHeaders(w.Header(), route.ContentType(), int64(len(pl)))
		if route.HLSPath == "playlist.m3u8" {
			w.Header().Set("Cache-Control", masterPlaylistCacheControl)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pl)
		return
	}
	prefix, ok := readMediaPrefix(body, tsPrefixLen)
	if !ok {
		writeSiteError(w, errors.New("segment read failed"))
		return
	}
	if checkTSPrefix(prefix) != nil {
		notFound(w, r)
		return
	}
	setMediaHeaders(w.Header(), route.ContentType(), size)
	w.WriteHeader(http.StatusOK)
	streamBody(w, prefix, body, protocol.MaxSegmentBytes, size)
}

// publicMusic はほかの鯖に見せてよいと確かめた曲を返す（useCache なら覚えた結果を使う）。そうでなければ siteclient.ErrNotFound。
func (s *Server) publicMusic(ctx context.Context, id string, useCache bool) (siteclient.SiteMusic, error) {
	key := musicCacheKey(id)
	if useCache {
		if e, found := s.public.get(key); found {
			if !e.public {
				return siteclient.SiteMusic{}, siteclient.ErrNotFound
			}
			return e.music, nil
		}
	}
	release, ok := s.expBuf.acquire(ctx, s.bufWait)
	if !ok {
		return siteclient.SiteMusic{}, errBusy
	}
	defer release()
	m, err := s.site.PublicMusic(ctx, id)
	switch {
	case err == nil:
		s.public.putEntry(key, true, pubEntry{music: m})
		return m, nil
	case errors.Is(err, siteclient.ErrNotFound):
		s.public.putEntry(key, false, pubEntry{})
		return siteclient.SiteMusic{}, err
	}
	return siteclient.SiteMusic{}, err
}

// ---- 利用者向け ----

// nodeMusic は相手の曲に、どの鯖のものかを足したもの。
type nodeMusic struct {
	protocol.Music
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

// aggMusicItem は集めた一覧の 1 件（並べるための時刻付き）。
type aggMusicItem struct {
	v nodeMusic
	t time.Time
}

// newerMusicItem は新しい順（同じ時刻ならノード ID・曲 ID の順）で a が先か。
func newerMusicItem(a, b aggMusicItem) bool {
	if !a.t.Equal(b.t) {
		return a.t.After(b.t)
	}
	if a.v.NodeID != b.v.NodeID {
		return a.v.NodeID < b.v.NodeID
	}
	return a.v.ID < b.v.ID
}

// musicBytes は Clean した曲の一覧が持つメモリの見積もり（videosBytes と同じ考え方）。
func musicBytes(ms []protocol.Music) int64 {
	n := int64(listEntryOverhead) + int64(cap(ms))*musicHeaderBytes
	for i := range ms {
		n += int64(len(ms[i].ID) + len(ms[i].Title) + len(ms[i].Artist) + len(ms[i].Description) + len(ms[i].CreatedAt))
	}
	return n
}

// musicEnabled はこの鯖の利用者がほかの鯖の音楽を見られるか：全体が有効 ∧ 孤立していない（動画と同じ）。
func musicEnabled(st *edgeStatus) bool {
	return st.Settings.Enabled && !st.Isolation.Isolated
}

// musicViewable はこの鯖の利用者が相手 p の音楽を見てよいか（4.16.1：動画の「見る」条件 ∧ 相手が音楽を見せていると
// 知らせてきた（remote_music）。オンラインかは問わない）。
func musicViewable(st *edgeStatus, p edgePeer) bool {
	return musicEnabled(st) && p.viewable() && p.RemoteMusic
}

// viewableMusicPeer は相手 node の音楽を見てよいときだけ、その相手を返す。
// edge の状態が読めなければ ok=false と誤りのステータス、見てはいけない相手なら 403 forbidden。
func (s *Server) viewableMusicPeer(ctx context.Context, node string) (edgePeer, int, string) {
	st, err := s.status.get(ctx)
	if err != nil {
		code, msg := mapEdgeError(err)
		return edgePeer{}, code, msg
	}
	p, ok := st.peer(node)
	if !ok {
		return edgePeer{}, http.StatusNotFound, "not_found"
	}
	if !musicViewable(st, p) {
		// 見ない・隔離・音楽を見せていない（音楽を知らない古い版の相手を含む）
		return edgePeer{}, http.StatusForbidden, "forbidden"
	}
	return p, http.StatusOK, ""
}

// fetchMusicList は相手の曲の一覧を edge から読み、確かめる（fetchList の音楽版）。
func (s *Server) fetchMusicList(ctx context.Context, node, q string) ([]protocol.Music, func(), int, string) {
	var list protocol.MusicList
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindMusicList}, q, func(data []byte) error {
		l, err := protocol.DecodeMusicList(data)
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
	if err := list.Clean(); err != nil {
		release()
		return nil, nil, http.StatusBadGateway, "bad_response"
	}
	return list.Music, release, http.StatusOK, ""
}

// GET /api/aurora/music?q=
//
// /api/aurora/videos と同じ作り（aggSlots・listFlights・listBudget を分け合う）。音楽を見せていない相手（古い版を含む）は
// 問い合わせない。相手の 403（見せるのをやめたばかり）は errors に入れず黙って飛ばす。使えないときは {"music":[],"errors":[]}。
func (s *Server) handleAllMusic(w http.ResponseWriter, r *http.Request) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	val := func(it *aggMusicItem) any { return &it.v }
	errs := []peerError{}
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	if !musicEnabled(st) {
		writeAggregateOf(w, "music", []aggMusicItem(nil), val, errs)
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
		if p.Online && musicViewable(st, p) {
			if len(targets) >= aggregateMaxPeers {
				errs = append(errs, peerError{p.NodeID, "skipped"})
				continue
			}
			targets = append(targets, p)
		}
	}
	results := s.gatherLists(r.Context(), listKindMusic, targets, q)
	defer s.releaseResults(results)

	per := make([][]aggMusicItem, 0, len(targets))
	for i, p := range targets {
		if results[i].err == "forbidden" {
			// 相手が見せるのをやめたばかり（心拍で remote_music が false になる前）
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
		ms := results[i].list.music
		list := make([]aggMusicItem, 0, len(ms))
		for _, m := range ms {
			ct, _ := time.Parse(time.RFC3339, m.CreatedAt)
			list = append(list, aggMusicItem{nodeMusic{m, p.NodeID, p.Name}, ct})
		}
		per = append(per, list)
	}
	writeAggregateOf(w, "music", fairMergeBy(per, aggregateMaxVideos, newerMusicItem), val, errs)
}

// GET /api/aurora/peers/{node}/music?q=
func (s *Server) handlePeerMusicList(w http.ResponseWriter, r *http.Request) {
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
	peer, code, msg := s.viewableMusicPeer(ctx, node)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	ms, release, code, msg := s.fetchMusicList(ctx, node, q)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	defer release()
	out := make([]nodeMusic, 0, len(ms))
	for _, m := range ms {
		out = append(out, nodeMusic{m, node, peer.Name})
	}
	writeJSON(w, http.StatusOK, map[string][]nodeMusic{"music": out})
}

// GET /api/aurora/peers/{node}/music/{id}
func (s *Server) handlePeerMusic(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.MusicIDRe.MatchString(id) {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	peer, code, msg := s.viewableMusicPeer(ctx, node)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	var m protocol.Music
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindMusicDetail, MusicID: id}, "",
		func(data []byte) error { return decodeJSONValue(data, &m) })
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer release()
	if err := m.Clean(); err != nil || m.ID != id {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, nodeMusic{m, node, peer.Name})
}

// musicMediaRoute は cover・hls のパスを protocol の決まりで読む。
func musicMediaRoute(r *http.Request, isHLS bool) (string, protocol.Route, bool) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.MusicIDRe.MatchString(id) {
		return "", protocol.Route{}, false
	}
	rest := "music/" + id + "/cover"
	if isHLS {
		p := r.PathValue("path")
		if !protocol.MusicHLSPathRe.MatchString(p) {
			return "", protocol.Route{}, false
		}
		rest = "music/" + id + "/hls/" + p
	}
	route, ok := protocol.ParsePeerPath(rest)
	if !ok || (route.Kind != protocol.KindMusicCover && route.Kind != protocol.KindMusicPlaylist && route.Kind != protocol.KindMusicSegment) {
		return "", protocol.Route{}, false
	}
	return node, route, true
}

// GET /api/aurora/peers/{node}/music/{id}/cover と .../hls/{path...}（handleMedia と同じ検査。media-auth で守る）
func (s *Server) handleMusicMedia(w http.ResponseWriter, r *http.Request, isHLS bool) {
	node, route, ok := musicMediaRoute(r, isHLS)
	if !ok {
		notFound(w, r)
		return
	}
	s.serveMedia(w, r, node, route)
}
