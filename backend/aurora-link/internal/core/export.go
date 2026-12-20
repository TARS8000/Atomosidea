package core

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const exportPrefix = "/export/v1/"

// ExportHandler は :8081 の handler（edge からだけ。X-Aurora-Key と X-Aurora-Peer が要る。GET だけ）。
//
// 返すステータス：200、400（X-Aurora-Peer・?q= の形が違う）、401（鍵が違う）、404（無い・公開でない・
// 外に出せない中身）、405（GET 以外）、502（この鯖の API に届かない・おかしな応答）、
// 503（この鯖の nginx が混んでいる：429・503。core の匿名の依頼は全部 1 つの IP から来るので、
// nginx の IP ごとの上限に当たりやすい。混み具合は相手の不正ではないので、相手の edge は点数にしない）。
func (s *Server) ExportHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !s.checkKey(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		peers := r.Header.Values(headerPeer)
		if len(peers) != 1 || !protocol.NodeIDRe.MatchString(peers[0]) {
			writeError(w, http.StatusBadRequest, "bad_peer")
			return
		}
		if cleanRequestPath(r) && strings.HasPrefix(r.URL.Path, exportPrefix+protocol.LoginPathPrefix) {
			// 共通ログイン（login.go）：相手の依頼を auth-service に取り次ぐ（POST・DELETE もある）
			s.exportLogin(w, r, peers[0], r.URL.Path[len(exportPrefix):])
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if !cleanRequestPath(r) || !strings.HasPrefix(r.URL.Path, exportPrefix) {
			notFound(w, r)
			return
		}
		route, ok := protocol.ParsePeerPath(r.URL.Path[len(exportPrefix):])
		if !ok {
			notFound(w, r)
			return
		}
		switch route.Kind {
		case protocol.KindVideoList:
			s.exportList(w, r)
		case protocol.KindVideoDetail:
			s.exportDetail(w, r, route)
		case protocol.KindThumbnail:
			s.exportThumbnail(w, r, route)
		case protocol.KindPlaylist, protocol.KindSegment:
			s.exportHLS(w, r, route)
		case protocol.KindAppList, protocol.KindAppDetail, protocol.KindAppThumbnail, protocol.KindAppFile:
			s.exportApps(w, r, route)
		case protocol.KindTeamList, protocol.KindTeamDetail, protocol.KindTeamPosts:
			s.exportTeams(w, r, route)
		case protocol.KindMusicList, protocol.KindMusicDetail, protocol.KindMusicCover, protocol.KindMusicPlaylist, protocol.KindMusicSegment:
			s.exportMusic(w, r, route)
		default:
			// hello は edge が自分で答える。signals は core には来ない
			notFound(w, r)
		}
	})
}

// writeSiteError はこの鯖の API の誤りを edge への応答にする。
// nginx の回数・同時の数の上限（429）と 503 は「混んでいる」（503 busy）にし、ほかは 502。
func writeSiteError(w http.ResponseWriter, err error) {
	// 上限より大きい中身（5 MiB を超えるサムネイルなど）は相手に出さない。502 にすると相手が何度も取りに来るので 404
	if errors.Is(err, siteclient.ErrNotFound) || errors.Is(err, siteclient.ErrTooLarge) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if siteBusy(err) || errors.Is(err, errBusy) {
		exportBusy(w)
		return
	}
	writeError(w, http.StatusBadGateway, "site_unavailable")
}

// siteBusy はこの鯖の nginx が混んでいるという応答（429・503）か。
func siteBusy(err error) bool {
	var se *siteclient.StatusError
	return errors.As(err, &se) && (se.Code == http.StatusTooManyRequests || se.Code == http.StatusServiceUnavailable)
}

// exportBusy は丸ごと読む枠が空かないとき（503 busy。相手の edge は点数にしない）。
func exportBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeError(w, http.StatusServiceUnavailable, "busy")
}

func (s *Server) exportList(w http.ResponseWriter, r *http.Request) {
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
	vs, err := s.site.ListPublic(r.Context(), q)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	list := protocol.VideoList{Videos: vs}
	if err := list.Clean(); err != nil {
		writeError(w, http.StatusBadGateway, "site_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) exportDetail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sv, err := s.publicVideo(r.Context(), route.VideoID, false)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	v, err := sv.ToProtocol()
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) exportThumbnail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sv, err := s.publicVideo(r.Context(), route.VideoID, true)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	if !siteclient.ValidThumbnailPath(sv.ThumbnailPath) {
		notFound(w, r)
		return
	}
	body, size, err := s.site.OpenThumbnail(r.Context(), sv.ThumbnailPath)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()
	// 丸ごと読まず、先頭で種類を確かめてから流す（5 MiB の画像を重ねて読ませない）
	prefix, ok := readMediaPrefix(body, imageSniffLen)
	if !ok {
		writeSiteError(w, errors.New("thumbnail read failed"))
		return
	}
	ct, ok := sniffImage(prefix)
	if !ok || len(prefix) == 0 {
		// 画像でないもの（SVG・HTML など）は外に出さない
		notFound(w, r)
		return
	}
	setMediaHeaders(w.Header(), ct, size)
	w.WriteHeader(http.StatusOK)
	// 残りに HTML・SVG の印があれば途中で切る（相手の edge は途中で切れた応答を点数にしない）
	streamBody(w, prefix, markupGuard(prefix, body), protocol.MaxThumbnailBytes, size)
}

func (s *Server) exportHLS(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	// HLS は ID を知っていれば nginx から読めてしまうので、必ず先に公開を確かめる
	if _, err := s.publicVideo(r.Context(), route.VideoID, true); err != nil {
		writeSiteError(w, err)
		return
	}
	if route.Kind == protocol.KindPlaylist {
		release, ok := s.expBuf.acquire(r.Context(), s.bufWait)
		if !ok {
			exportBusy(w)
			return
		}
		defer release()
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	body, size, err := s.site.OpenHLS(ctx, route.VideoID, route.HLSPath)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()

	if route.Kind == protocol.KindPlaylist {
		data, err := siteclient.ReadCappedLen(body, protocol.MaxPlaylistBytes, size)
		if err != nil {
			writeSiteError(w, err)
			return
		}
		pl, err := validatePlaylist(data, route.HLSPath)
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
