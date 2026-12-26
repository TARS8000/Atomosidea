package core

import (
	"context"
	"errors"
	"net/http"
	"time"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

// チーム（team-service。Docs/AuroraLink.md 4.15）。
//   - 相手向け（/export/v1/teams...。4.15.4）：edge が見せる条件を確かめてから送ってくる。この鯖の匿名の公開 API で
//     読める公開チームと、その投稿だけを返す。
//   - 利用者向け（/api/aurora/teams・/api/aurora/peers/{node}/teams...。4.15.5）：JSON だけ（サムネイル・ファイルは無い）。

// listKindTeam は listFlights のキーの種類（動画は ""、アプリは protocol.AppGame・protocol.AppSite）。
const listKindTeam = "team"

// teamCacheKey は publicCache のキー（動画の ID・アプリの "g:"・"s:" と重ならないよう "t:" を付ける）。
func teamCacheKey(token string) string { return "t:" + token }

// ---- 相手向け（export） ----

func (s *Server) exportTeams(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	switch route.Kind {
	case protocol.KindTeamList:
		s.exportTeamList(w, r)
	case protocol.KindTeamDetail:
		s.exportTeamDetail(w, r, route)
	case protocol.KindTeamPosts:
		s.exportTeamPosts(w, r, route)
	default:
		notFound(w, r)
	}
}

func (s *Server) exportTeamList(w http.ResponseWriter, r *http.Request) {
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
	ts, err := s.site.ListTeams(r.Context(), q)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	list := protocol.TeamList{Teams: ts}
	if err := list.Clean(); err != nil {
		writeError(w, http.StatusBadGateway, "site_unavailable")
		return
	}
	// 説明が長いと 1 MiB を超えうるので、後ろ（古いもの）から落として収める
	b, _, err := protocol.MarshalTeamList(list, protocol.MaxJSONBytes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal")
		return
	}
	writeRawJSON(w, http.StatusOK, b)
}

func (s *Server) exportTeamDetail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	st, err := s.publicTeam(r.Context(), route.TeamToken, false)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	t, err := st.ToProtocol()
	if err != nil {
		notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) exportTeamPosts(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	// 先に公開を確かめる（team-service は非公開チームの投稿も、メンバーのトークンがあれば返す。core は匿名だが念のため）
	if _, err := s.publicTeam(r.Context(), route.TeamToken, true); err != nil {
		writeSiteError(w, err)
		return
	}
	release, ok := s.expBuf.acquire(r.Context(), s.bufWait)
	if !ok {
		exportBusy(w)
		return
	}
	defer release()
	ps, err := s.site.TeamPosts(r.Context(), route.TeamToken)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	list := protocol.TeamPostList{Posts: ps}
	if err := list.Clean(); err != nil {
		writeError(w, http.StatusBadGateway, "site_unavailable")
		return
	}
	// 本文が長いと 1 MiB を超えうるので、後ろ（古い投稿）から落として収める
	b, _, err := protocol.MarshalTeamPostList(list, protocol.MaxJSONBytes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal")
		return
	}
	writeRawJSON(w, http.StatusOK, b)
}

// publicTeam は公開を確かめたチームを返す（useCache なら覚えた結果を使う）。公開でなければ siteclient.ErrNotFound。
func (s *Server) publicTeam(ctx context.Context, token string, useCache bool) (siteclient.SiteTeam, error) {
	key := teamCacheKey(token)
	if useCache {
		if e, found := s.public.get(key); found {
			if !e.public {
				return siteclient.SiteTeam{}, siteclient.ErrNotFound
			}
			return e.team, nil
		}
	}
	release, ok := s.expBuf.acquire(ctx, s.bufWait)
	if !ok {
		return siteclient.SiteTeam{}, errBusy
	}
	defer release()
	t, err := s.site.PublicTeam(ctx, token)
	switch {
	case err == nil:
		s.public.putEntry(key, true, pubEntry{team: t})
		return t, nil
	case errors.Is(err, siteclient.ErrNotFound):
		s.public.putEntry(key, false, pubEntry{})
		return siteclient.SiteTeam{}, err
	}
	return siteclient.SiteTeam{}, err
}

// ---- 利用者向け ----

// nodeTeam は相手のチームに、どの鯖のものかを足したもの。
type nodeTeam struct {
	protocol.Team
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

// aggTeamItem は集めた一覧の 1 件（並べるための時刻付き）。
type aggTeamItem struct {
	v nodeTeam
	t time.Time
}

// newerTeamItem は新しい順（同じ時刻ならノード ID・トークンの順）で a が先か。
func newerTeamItem(a, b aggTeamItem) bool {
	if !a.t.Equal(b.t) {
		return a.t.After(b.t)
	}
	if a.v.NodeID != b.v.NodeID {
		return a.v.NodeID < b.v.NodeID
	}
	return a.v.Token < b.v.Token
}

// teamsBytes は Clean したチームの一覧が持つメモリの見積もり（videosBytes と同じ考え方）。
func teamsBytes(ts []protocol.Team) int64 {
	n := int64(listEntryOverhead) + int64(cap(ts))*teamHeaderBytes
	for i := range ts {
		n += int64(len(ts[i].Token) + len(ts[i].Name) + len(ts[i].Description) + len(ts[i].CreatedAt))
	}
	return n
}

// teamsEnabled はこの鯖の利用者がほかの鯖のチームを見られるか（4.15.5 の status.teams.enabled）：
// 全体が有効 ∧ 孤立していない ∧ teams_view_enabled。
func teamsEnabled(st *edgeStatus) bool {
	return st.Settings.Enabled && !st.Isolation.Isolated && st.Settings.TeamsViewEnabled
}

// teamsViewable はこの鯖の利用者が相手 p のチームを見てよいか（4.15.1 の「見る」条件。オンラインかは問わない）。
func teamsViewable(st *edgeStatus, p edgePeer) bool {
	return teamsEnabled(st) && p.Enabled && !p.Quarantined && p.active() && p.AllowTeamsView && p.RemoteTeams
}

// viewableTeamPeer は相手 node のチームを見てよいときだけ、その相手を返す（だめなら edge に送らず 404）。
func (s *Server) viewableTeamPeer(ctx context.Context, node string) (edgePeer, bool) {
	st, err := s.status.get(ctx)
	if err != nil {
		return edgePeer{}, false
	}
	p, ok := st.peer(node)
	if !ok || !teamsViewable(st, p) {
		return edgePeer{}, false
	}
	return p, true
}

// fetchTeamList は相手のチームの一覧を edge から読み、確かめる（fetchList のチーム版）。
func (s *Server) fetchTeamList(ctx context.Context, node, q string) ([]protocol.Team, func(), int, string) {
	var list protocol.TeamList
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindTeamList}, q, func(data []byte) error {
		l, err := protocol.DecodeTeamList(data)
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
	return list.Teams, release, http.StatusOK, ""
}

// GET /api/aurora/teams?q=
//
// /api/aurora/videos と同じ作り（aggSlots・listFlights・listBudget を分け合う）。相手の 403（見せるのをやめたばかり）は
// errors に入れず黙って飛ばす。使えないときは {"teams":[],"errors":[]}。
func (s *Server) handleAllTeams(w http.ResponseWriter, r *http.Request) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	val := func(it *aggTeamItem) any { return &it.v }
	errs := []peerError{}
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	if !teamsEnabled(st) {
		writeAggregateOf(w, "teams", []aggTeamItem(nil), val, errs)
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
		if p.Online && teamsViewable(st, p) {
			if len(targets) >= aggregateMaxPeers {
				errs = append(errs, peerError{p.NodeID, "skipped"})
				continue
			}
			targets = append(targets, p)
		}
	}
	results := s.gatherLists(r.Context(), listKindTeam, targets, q)
	defer s.releaseResults(results)

	per := make([][]aggTeamItem, 0, len(targets))
	for i, p := range targets {
		if results[i].err == "forbidden" {
			// 相手が見せるのをやめたばかり（心拍で remote_teams が false になる前）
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
		ts := results[i].list.teams
		list := make([]aggTeamItem, 0, len(ts))
		for _, t := range ts {
			ct, _ := time.Parse(time.RFC3339, t.CreatedAt)
			list = append(list, aggTeamItem{nodeTeam{t, p.NodeID, p.Name}, ct})
		}
		per = append(per, list)
	}
	writeAggregateOf(w, "teams", fairMergeBy(per, aggregateMaxVideos, newerTeamItem), val, errs)
}

// GET /api/aurora/peers/{node}/teams?q=
func (s *Server) handlePeerTeams(w http.ResponseWriter, r *http.Request) {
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
	peer, ok := s.viewableTeamPeer(ctx, node)
	if !ok {
		notFound(w, r)
		return
	}
	ts, release, code, msg := s.fetchTeamList(ctx, node, q)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	defer release()
	out := make([]nodeTeam, 0, len(ts))
	for _, t := range ts {
		out = append(out, nodeTeam{t, node, peer.Name})
	}
	writeJSON(w, http.StatusOK, map[string][]nodeTeam{"teams": out})
}

// teamPathToken は {token} を確かめる。
func teamPathToken(r *http.Request) (string, bool) {
	token := r.PathValue("token")
	return token, protocol.TeamTokenRe.MatchString(token)
}

// GET /api/aurora/peers/{node}/teams/{token}
func (s *Server) handlePeerTeam(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	token, tok := teamPathToken(r)
	if !ok || !tok {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	peer, ok := s.viewableTeamPeer(ctx, node)
	if !ok {
		notFound(w, r)
		return
	}
	var t protocol.Team
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindTeamDetail, TeamToken: token}, "",
		func(data []byte) error { return decodeJSONValue(data, &t) })
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer release()
	if err := t.Clean(); err != nil || t.Token != token {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, nodeTeam{t, node, peer.Name})
}

// GET /api/aurora/peers/{node}/teams/{token}/posts
func (s *Server) handlePeerTeamPosts(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	token, tok := teamPathToken(r)
	if !ok || !tok {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	if _, ok := s.viewableTeamPeer(ctx, node); !ok {
		notFound(w, r)
		return
	}
	var list protocol.TeamPostList
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindTeamPosts, TeamToken: token}, "",
		func(data []byte) error {
			l, err := protocol.DecodeTeamPostList(data)
			if err != nil {
				return err
			}
			list = l
			return nil
		})
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer release()
	if err := list.Clean(); err != nil {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, list)
}
