package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"aurora-link/internal/apps"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

// 相手向けのゲーム・静的サイト（/export/v1/{games,sites}...。Docs/AuroraLink.md 4.13.6）。edge が見せる条件
// （4.13.1）を確かめてから送ってくる。ここはこの鯖の匿名の公開 API で読めるものだけを返す。

const (
	// exportAppStreamsMax は相手向けに同時に流すアプリのファイルの数（core 全体）。
	exportAppStreamsMax = 64
	// exportAppFileWriteTimeout は相手向けのファイル 1 つの書き込みの上限（export のサーバーの WriteTimeout を延ばす）。
	exportAppFileWriteTimeout = 300 * time.Second
)

// appCacheKey は publicCache のキー（動画の ID と重ならないよう "g:"・"s:" を付ける）。
func appCacheKey(kind, id string) string { return protocol.AppLabelLetter(kind) + ":" + id }

func (s *Server) exportApps(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	switch route.Kind {
	case protocol.KindAppList:
		s.exportAppList(w, r, route)
	case protocol.KindAppDetail:
		s.exportAppDetail(w, r, route)
	case protocol.KindAppThumbnail:
		s.exportAppThumbnail(w, r, route)
	case protocol.KindAppFile:
		s.exportAppFile(w, r, route)
	default:
		notFound(w, r)
	}
}

func (s *Server) exportAppList(w http.ResponseWriter, r *http.Request, route protocol.Route) {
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
	as, err := s.site.ListApps(r.Context(), route.App, q)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	list := protocol.AppList{Apps: as}
	if err := list.Clean(route.App); err != nil {
		writeError(w, http.StatusBadGateway, "site_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) exportAppDetail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sa, err := s.publicApp(r.Context(), route.App, route.AppID, false)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	a, err := sa.ToProtocol()
	if err != nil {
		notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (s *Server) exportAppThumbnail(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	sa, err := s.publicApp(r.Context(), route.App, route.AppID, true)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	if !sa.HasThumbnail() {
		notFound(w, r)
		return
	}
	body, size, err := s.site.OpenAppThumbnail(r.Context(), route.App, sa.ThumbnailPath)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()
	prefix, ok := readMediaPrefix(body, imageSniffLen)
	if !ok {
		writeSiteError(w, errors.New("thumbnail read failed"))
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

func (s *Server) exportAppFile(w http.ResponseWriter, r *http.Request, route protocol.Route) {
	ap, ok := route.AppPath()
	if !ok {
		notFound(w, r)
		return
	}
	// 公開を確かめる（ファイルは nginx の server 1 が ID だけで探すので、ID を知っていれば非公開のものも読めてしまう）
	if _, err := s.publicApp(r.Context(), route.App, route.AppID, true); err != nil {
		writeSiteError(w, err)
		return
	}
	release, ok := s.exportAppStreams.acquire(r.Context(), 0)
	if !ok {
		exportBusy(w)
		return
	}
	defer release()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(exportAppFileWriteTimeout))
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	body, size, gz, err := s.site.OpenAppFile(ctx, route.AppID, ap)
	if err != nil {
		writeSiteError(w, err)
		return
	}
	defer body.Close()
	prefix, ok := readMediaPrefix(body, apps.PrefixLen)
	if !ok {
		writeSiteError(w, errors.New("app file read failed"))
		return
	}
	// この鯖の利用者が上げた「png という名前の HTML」などは外に出さない
	if apps.CheckPrefix(ap, gz, prefix) != nil {
		notFound(w, r)
		return
	}
	setMediaHeaders(w.Header(), ap.ContentType(gz), size)
	if gz {
		w.Header().Set(protocol.HeaderAppEncoding, protocol.AppEncodingGzip)
	}
	w.WriteHeader(http.StatusOK)
	var rest io.Reader = body
	if apps.ScanMarkup(ap, gz) {
		rest = markupGuard(prefix, body)
	}
	streamBody(w, prefix, rest, protocol.MaxAppFileBytes, size)
}

// publicApp は公開を確かめたゲーム・静的サイトを返す（覚えていればそれを使う）。公開でなければ siteclient.ErrNotFound。
func (s *Server) publicApp(ctx context.Context, kind, id string, useCache bool) (siteclient.SiteApp, error) {
	key := appCacheKey(kind, id)
	if useCache {
		if e, found := s.public.get(key); found {
			if !e.public {
				return siteclient.SiteApp{}, siteclient.ErrNotFound
			}
			return e.app, nil
		}
	}
	release, ok := s.expBuf.acquire(ctx, s.bufWait)
	if !ok {
		return siteclient.SiteApp{}, errBusy
	}
	defer release()
	a, err := s.site.PublicApp(ctx, kind, id)
	switch {
	case err == nil:
		s.public.putApp(key, true, a)
		return a, nil
	case errors.Is(err, siteclient.ErrNotFound):
		s.public.putApp(key, false, siteclient.SiteApp{})
		return siteclient.SiteApp{}, err
	}
	return siteclient.SiteApp{}, err
}
