package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const (
	aggregateConcurrency = 8
	aggregatePeerTimeout = 8 * time.Second
	aggregateTimeout     = 20 * time.Second
	aggregateMaxPeers    = 32
	aggregateMaxVideos   = 200
)

// PublicHandler は :8080 の handler（/api/aurora/... だけ。ほかは 404）。
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/aurora/healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/aurora/status", s.handleStatus)
	mux.HandleFunc("GET /api/aurora/peers", s.handlePeers)
	mux.HandleFunc("GET /api/aurora/videos", s.handleAllVideos)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos", s.handlePeerVideos)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}", s.handlePeerVideo)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}/thumbnail", func(w http.ResponseWriter, r *http.Request) {
		s.handleMedia(w, r, false)
	})
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}", func(w http.ResponseWriter, r *http.Request) {
		s.handleMedia(w, r, true)
	})
	// {path...} があると ServeMux は末尾の / の無い形をリダイレクトするので、404 にしておく
	mux.HandleFunc("/api/aurora/peers/{node}/videos/{id}/hls", notFound)
	s.registerAdmin(mux)
	mux.HandleFunc("/", notFound)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !strings.HasPrefix(r.URL.Path, "/api/aurora/") || !cleanRequestPath(r) {
			notFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeRawJSON(w, http.StatusOK, []byte(`{"ok":true}`))
}

// GET /api/aurora/status
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.status.get(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]bool{"enabled": false, "available": false})
		return
	}
	online := 0
	for _, p := range st.Peers {
		if p.Online && p.viewable() {
			online++
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Available   bool   `json:"available"`
		Enabled     bool   `json:"enabled"`
		Isolated    bool   `json:"isolated"`
		Name        string `json:"name"`
		PeersOnline int    `json:"peers_online"`
	}{true, st.Settings.Enabled, st.Isolation.Isolated, st.Name, online})
}

type publicPeer struct {
	NodeID        string `json:"node_id"`
	NodeIDDisplay string `json:"node_id_display"`
	Name          string `json:"name"`
	Online        bool   `json:"online"`
}

// GET /api/aurora/peers
func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	peers := make([]publicPeer, 0, len(st.Peers))
	for _, p := range st.Peers {
		if !p.viewable() {
			continue
		}
		peers = append(peers, publicPeer{p.NodeID, identity.FormatNodeID(p.NodeID), p.Name, p.Online && st.Settings.Enabled && !st.Isolation.Isolated})
	}
	writeJSON(w, http.StatusOK, map[string][]publicPeer{"peers": peers})
}

// nodeVideo は相手の動画に、どの鯖のものかを足したもの。
type nodeVideo struct {
	protocol.Video
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

type peerError struct {
	NodeID string `json:"node_id"`
	Error  string `json:"error"`
}

// queryParam は ?q= を整える（長すぎれば ok=false）。
func queryParam(r *http.Request) (string, bool) {
	return protocol.CleanQuery(r.URL.Query().Get("q"))
}

// fetchList は相手の一覧を edge から読み、確かめる。誤りは利用者に見せる短い理由。
func (s *Server) fetchList(ctx context.Context, node, q string) ([]protocol.Video, int, string) {
	route := protocol.Route{Kind: protocol.KindVideoList}
	var list protocol.VideoList
	if err := s.fetchJSON(ctx, node, route, q, &list); err != nil {
		code, msg := mapEdgeError(err)
		return nil, code, msg
	}
	if err := list.Clean(); err != nil {
		return nil, http.StatusBadGateway, "bad_response"
	}
	return list.Videos, http.StatusOK, ""
}

// fetchJSON は edge の取り次ぎで JSON を読む（200 以外は *edgeHTTPError）。
func (s *Server) fetchJSON(ctx context.Context, node string, route protocol.Route, q string, dst any) error {
	resp, err := s.edge.fetch(ctx, node, route, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		drain(resp.Body)
		return &edgeHTTPError{Code: resp.StatusCode}
	}
	max := route.MaxBytes()
	if resp.ContentLength > max {
		return siteclient.ErrTooLarge
	}
	data, err := siteclient.ReadCapped(resp.Body, max)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return errors.New("bad json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("bad json")
	}
	return nil
}

// peerName は相手の名前（分からなければ空）。
func (s *Server) peerName(ctx context.Context, node string) string {
	st, err := s.status.get(ctx)
	if err != nil {
		return ""
	}
	p, _ := st.peer(node)
	return p.Name
}

// GET /api/aurora/videos?q=
func (s *Server) handleAllVideos(w http.ResponseWriter, r *http.Request) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	out := struct {
		Videos []nodeVideo `json:"videos"`
		Errors []peerError `json:"errors"`
	}{Videos: []nodeVideo{}, Errors: []peerError{}}
	if !st.Settings.Enabled || st.Isolation.Isolated {
		writeJSON(w, http.StatusOK, out)
		return
	}
	var targets []edgePeer
	for _, p := range st.Peers {
		if p.Online && p.viewable() {
			if len(targets) >= aggregateMaxPeers {
				out.Errors = append(out.Errors, peerError{p.NodeID, "skipped"})
				continue
			}
			targets = append(targets, p)
		}
	}

	type result struct {
		videos []protocol.Video
		err    string
	}
	results := make([]result, len(targets))
	ctx, cancel := context.WithTimeout(r.Context(), aggregateTimeout)
	defer cancel()
	sem := make(chan struct{}, aggregateConcurrency)
	var wg sync.WaitGroup
	for i, p := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i].err = "timeout"
				return
			}
			defer func() { <-sem }()
			pctx, pcancel := context.WithTimeout(ctx, aggregatePeerTimeout)
			defer pcancel()
			vs, _, msg := s.fetchList(pctx, p.NodeID, q)
			results[i] = result{videos: vs, err: msg}
		}()
	}
	wg.Wait()

	type item struct {
		v nodeVideo
		t time.Time
	}
	var items []item
	for i, p := range targets {
		if results[i].err != "" {
			out.Errors = append(out.Errors, peerError{p.NodeID, results[i].err})
			continue
		}
		for _, v := range results[i].videos {
			t, _ := time.Parse(time.RFC3339, v.CreatedAt)
			items = append(items, item{nodeVideo{v, p.NodeID, p.Name}, t})
		}
	}
	sort.SliceStable(items, func(a, b int) bool {
		if !items[a].t.Equal(items[b].t) {
			return items[a].t.After(items[b].t)
		}
		if items[a].v.NodeID != items[b].v.NodeID {
			return items[a].v.NodeID < items[b].v.NodeID
		}
		return items[a].v.ID < items[b].v.ID
	})
	if len(items) > aggregateMaxVideos {
		items = items[:aggregateMaxVideos]
	}
	for _, it := range items {
		out.Videos = append(out.Videos, it.v)
	}
	writeJSON(w, http.StatusOK, out)
}

// pathNode は {node} を確かめる。
func pathNode(r *http.Request) (string, bool) {
	node := r.PathValue("node")
	return node, protocol.NodeIDRe.MatchString(node)
}

// GET /api/aurora/peers/{node}/videos?q=
func (s *Server) handlePeerVideos(w http.ResponseWriter, r *http.Request) {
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
	vs, code, msg := s.fetchList(ctx, node, q)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	name := s.peerName(ctx, node)
	out := make([]nodeVideo, 0, len(vs))
	for _, v := range vs {
		out = append(out, nodeVideo{v, node, name})
	}
	writeJSON(w, http.StatusOK, map[string][]nodeVideo{"videos": out})
}

// GET /api/aurora/peers/{node}/videos/{id}
func (s *Server) handlePeerVideo(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.VideoIDRe.MatchString(id) {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	var v protocol.Video
	if err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindVideoDetail, VideoID: id}, "", &v); err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	if err := v.Clean(); err != nil || v.ID != id {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, nodeVideo{v, node, s.peerName(ctx, node)})
}

// mediaRoute は thumbnail・hls のパスを protocol の決まりで読む。
func mediaRoute(r *http.Request, isHLS bool) (string, protocol.Route, bool) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.VideoIDRe.MatchString(id) {
		return "", protocol.Route{}, false
	}
	rest := "videos/" + id + "/thumbnail"
	if isHLS {
		p := r.PathValue("path")
		if !protocol.HLSPathRe.MatchString(p) {
			return "", protocol.Route{}, false
		}
		rest = "videos/" + id + "/hls/" + p
	}
	route, ok := protocol.ParsePeerPath(rest)
	if !ok || (route.Kind != protocol.KindThumbnail && route.Kind != protocol.KindPlaylist && route.Kind != protocol.KindSegment) {
		return "", protocol.Route{}, false
	}
	return node, route, true
}

func mediaTimeout(route protocol.Route) time.Duration {
	if route.Kind == protocol.KindSegment {
		return 120 * time.Second
	}
	return 30 * time.Second
}

// GET /api/aurora/peers/{node}/videos/{id}/thumbnail と .../hls/{path...}
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request, isHLS bool) {
	node, route, ok := mediaRoute(r, isHLS)
	if !ok {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mediaTimeout(route))
	defer cancel()
	resp, err := s.edge.fetch(ctx, node, route, "")
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		drain(resp.Body)
		code, msg := mapEdgeStatus(resp.StatusCode)
		writeError(w, code, msg)
		return
	}
	max := route.MaxBytes()
	if resp.ContentLength > max {
		writeError(w, http.StatusBadGateway, "too_large")
		return
	}

	switch route.Kind {
	case protocol.KindThumbnail:
		// edge の言う種類が許す画像で、中身もその種類のときだけ返す
		ct := allowedImageType(resp.Header.Get("Content-Type"))
		if ct == "" {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		data, err := siteclient.ReadCapped(resp.Body, max)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		sniffed, ok := sniffImage(data)
		if !ok || sniffed != ct {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), ct, int64(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case protocol.KindPlaylist:
		data, err := siteclient.ReadCapped(resp.Body, max)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		pl, err := validatePlaylist(data, route.HLSPath)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), route.ContentType(), int64(len(pl)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pl)

	case protocol.KindSegment:
		prefix := make([]byte, tsPrefixLen)
		n, err := io.ReadFull(resp.Body, prefix)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		prefix = prefix[:n]
		if checkTSPrefix(prefix) != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), route.ContentType(), resp.ContentLength)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		streamBody(w, prefix, resp.Body, max, resp.ContentLength)
	}
}

// streamBody は先頭と残りを流す。上限を超えた・途中で切れた・長さが合わないときは接続を切る
// （途中まで送ったものを正しいものとして受け取らせない）。
func streamBody(w http.ResponseWriter, prefix []byte, rest io.Reader, max, want int64) {
	if _, err := w.Write(prefix); err != nil {
		panic(http.ErrAbortHandler)
	}
	r := &siteclient.CapReader{R: rest, N: max - int64(len(prefix))}
	n, err := io.Copy(w, r)
	if err != nil || (want >= 0 && n+int64(len(prefix)) != want) {
		panic(http.ErrAbortHandler)
	}
}
