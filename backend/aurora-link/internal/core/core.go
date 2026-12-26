// Package core は aurora-core（この鯖の中だけにいるコンテナ）の本体。
//
//   - :8080（nginx から /api/aurora/...）：利用者向け（つながっている鯖の動画の一覧・再生）と、管理者向け（設定）。
//     管理者かどうかは利用者のトークンで /api/auth/me を呼んで確かめる（siteclient.Me）。
//   - :8081（edge からだけ、X-Aurora-Key）：/export/v1/...。相手の鯖からの依頼を、この鯖の公開 API
//     （siteclient）で答える。
//
// core は edge の内部 API（/internal/v1/...）を通してだけ相手とやり取りする。
// 詳しくは Docs/AuroraLink.md。
package core

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aurora-link/internal/siteclient"
)

// Config は core の設定（cmd/aurora-core が環境変数から作る）。
type Config struct {
	Listen       string // AURORA_CORE_LISTEN（既定 ":8080"）
	ExportListen string // AURORA_EXPORT_LISTEN（既定 ":8081"）
	EdgeURL      string // AURORA_EDGE_URL（既定 "http://aurora-edge:8080"）
	InternalKey  string // AURORA_LINK_KEY
	SiteURL      string // AURORA_SITE_URL（既定 "http://frontend:80"）
	SiteHost     string // AURORA_SITE_HOST（既定 "localhost"）
	// AdminCheckURL は管理者の確かめ（GET /api/auth/me）の行き先（AURORA_ADMIN_CHECK_URL。空なら SiteURL）。
	// compose では auth-service へ直接向ける（http://auth-service:8080）。nginx を通すと、メンテナンス中（MAINTENANCE_MODE）は
	// この問い合わせも 503 になり、合言葉で通ったオーナーでも /admin/aurora が使えないため（Docs/AuroraLoginIdServer.md 11 章の 7）。
	// 利用者から /api/aurora/admin/ への依頼は、これまでどおり nginx のメンテナンスの門（合言葉のクッキー）を通ってから core に来る。
	AdminCheckURL string
	// ゲーム・静的サイト（Docs/AuroraLink.md 4.13）
	AppsListen       string // AURORA_APPS_LISTEN（既定 ":8082"）
	AppsOrigin       string // AURORA_APPS_ORIGIN（空なら機能は無い）
	MainOrigin       string // AURORA_MAIN_ORIGIN（この鯖の画面のオリジン。AppsOrigin があれば要る）
	StaticSiteDomain string // AURORA_STATIC_SITE_DOMAIN（既定 "localhost"）
	// AppsAllowPublicDNS は AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true（AppsOrigin に nip.io などを使ってよい。§5）
	AppsAllowPublicDNS bool
	// 共通ログインの中継（Docs/AuroraLogin.md 2.2）。AuthKey が空なら中継は無い（相手のログインの依頼は 503）
	AuthListen string // AURORA_AUTH_LISTEN（既定 ":8083"。auth-service からだけ）
	AuthURL    string // AURORA_AUTH_URL（既定 "http://auth-service:8090"。auth-service の鯖どうし用の待ち受け）
	AuthKey    string // AURORA_AUTH_KEY（auth-service と core の鍵。AURORA_LINK_KEY とは別の値）
	Version    string
	Logger     *slog.Logger
}

// MinKeyLength は AURORA_LINK_KEY の最短の長さ。
const MinKeyLength = 32

// 既定値。
const (
	DefaultListen       = ":8080"
	DefaultExportListen = ":8081"
	DefaultEdgeURL      = "http://aurora-edge:8080"
	DefaultSiteURL      = "http://frontend:80"
	DefaultSiteHost     = "localhost"
	DefaultAppsListen   = ":8082"
	DefaultStaticDomain = "localhost"
	DefaultAuthListen   = ":8083"
	DefaultAuthURL      = "http://auth-service:8090"
)

// ApplyDefaults は空の項目に既定値を入れる。
func (c *Config) ApplyDefaults() {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.ExportListen == "" {
		c.ExportListen = DefaultExportListen
	}
	if c.EdgeURL == "" {
		c.EdgeURL = DefaultEdgeURL
	}
	if c.SiteURL == "" {
		c.SiteURL = DefaultSiteURL
	}
	if c.SiteHost == "" {
		c.SiteHost = DefaultSiteHost
	}
	if c.AppsListen == "" {
		c.AppsListen = DefaultAppsListen
	}
	if c.StaticSiteDomain == "" {
		c.StaticSiteDomain = DefaultStaticDomain
	}
	if c.AuthListen == "" {
		c.AuthListen = DefaultAuthListen
	}
	if c.AuthURL == "" {
		c.AuthURL = DefaultAuthURL
	}
	if c.Version == "" {
		c.Version = "dev"
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// Server は core の本体（Run が使う。試験では Handler を直接呼ぶ）。
type Server struct {
	cfg      Config
	log      *slog.Logger
	keyHash  [32]byte
	edge     *edgeClient
	site     *siteclient.Client
	adminMe  *siteclient.Client // 管理者の確かめ（/api/auth/me）だけに使う（AdminCheckURL）
	status   *statusCache
	admins   *authCache   // 管理者と確かめたトークン（30 秒、確かめ直さない）
	known    *authCache   // 管理者と確かめたことのあるトークン（12 時間、回数の上限に掛けない）
	unauth   *authCache   // /api/auth/me が受け付けなかったトークン（30 秒）
	denied   *authCache   // 管理者でない・有効でないトークン（30 秒）
	lookups  *tokenBucket // 覚えていないトークンの確かめ（core 全体）
	ipLook   *ipLimiter   // 同じ（接続元ごと）
	jsonBuf  *byteGate    // 利用者向けの JSON を丸ごと読む枠（バイト）
	plBuf    *byteGate    // 利用者向けの再生リストを丸ごと読む枠（バイト。JSON とは別）
	lists    *listFlights // 集めた一覧の相手ごとの問い合わせ（同じものはまとめ、?q= なしだけ少し覚える。listBudget まで）
	aggSlots gate         // 同時に動く集めた一覧（/api/aurora/videos）の数（aggregateSlots）
	expBuf   gate
	bufWait  time.Duration
	public   *publicCache
	now      func() time.Time

	// ゲーム・静的サイト（4.13）
	apps             *appsOrigin // AURORA_APPS_ORIGIN（nil なら機能は無い）
	appStreams       gate        // :8082 で同時に流すファイル（appStreamsMax）
	exportAppStreams gate        // 相手向けに同時に流すファイル（exportAppStreamsMax）

	// 共通ログインの中継（login.go。nil なら無い）
	auth *authRelay
}

// New は設定を確かめて Server を作る（鍵が短い・URL の形が違えば誤り）。
func New(cfg Config) (*Server, error) {
	cfg.ApplyDefaults()
	if len(cfg.InternalKey) < MinKeyLength {
		return nil, fmt.Errorf("core: AURORA_LINK_KEY must be at least %d characters", MinKeyLength)
	}
	if !printable(cfg.InternalKey) {
		return nil, errors.New("core: AURORA_LINK_KEY has invalid characters")
	}
	edge, err := newEdgeClient(cfg.EdgeURL, cfg.InternalKey)
	if err != nil {
		return nil, err
	}
	site := siteclient.New(cfg.SiteURL, cfg.SiteHost)
	if err := site.CheckConfig(); err != nil {
		return nil, fmt.Errorf("core: AURORA_SITE_URL / AURORA_SITE_HOST: %w", err)
	}
	adminMe := site
	if cfg.AdminCheckURL != "" {
		adminMe = siteclient.New(cfg.AdminCheckURL, cfg.SiteHost)
		if err := adminMe.CheckConfig(); err != nil {
			return nil, fmt.Errorf("core: AURORA_ADMIN_CHECK_URL: %w", err)
		}
	}
	appsCfg, err := parseAppsOrigin(cfg.AppsOrigin, cfg.MainOrigin, cfg.StaticSiteDomain, cfg.AppsAllowPublicDNS)
	if err != nil {
		return nil, err
	}
	if appsCfg != nil {
		site.AppDomain = strings.ToLower(cfg.StaticSiteDomain)
	}
	s := &Server{
		cfg:     cfg,
		log:     cfg.Logger,
		keyHash: sha256.Sum256([]byte(cfg.InternalKey)),
		edge:    edge,
		site:    site,
		adminMe: adminMe,
		now:     time.Now,
		apps:    appsCfg,
	}
	s.appStreams = newGate(appStreamsMax)
	s.exportAppStreams = newGate(exportAppStreamsMax)
	s.status = &statusCache{edge: edge, now: s.nowTime}
	s.admins = newAuthCache(adminCacheMax, adminCacheTTL, s.nowTime)
	s.known = newAuthCache(adminCacheMax, knownAdminTTL, s.nowTime)
	s.unauth = newAuthCache(deniedCacheMax, deniedCacheTTL, s.nowTime)
	s.denied = newAuthCache(deniedCacheMax, deniedCacheTTL, s.nowTime)
	s.lookups = newTokenBucket(adminLookupRate, adminLookupBurst, s.nowTime)
	s.ipLook = newIPLimiter(adminLookupIPRate, adminLookupIPBurst, adminLookupIPMax, s.nowTime)
	s.jsonBuf = newByteGate(userJSONBudget)
	s.plBuf = newByteGate(userPlaylistBudget)
	s.lists = newListFlights(listBudget, s.nowTime)
	s.aggSlots = newGate(aggregateSlots)
	s.expBuf = newGate(exportBufSlots)
	s.bufWait = bufWait
	s.public = newPublicCache(publicCacheMax, s.nowTime)
	if cfg.AuthKey != "" {
		ar, err := newAuthRelay(cfg.AuthURL, cfg.AuthKey, cfg.InternalKey)
		if err != nil {
			return nil, err
		}
		s.auth = ar
	}
	return s, nil
}

func (s *Server) nowTime() time.Time { return s.now() }

// Run は ctx が終わるまで core を動かす。
func Run(ctx context.Context, cfg Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	return s.Run(ctx)
}

// Run は 3 つの待ち受け（利用者向け・相手向け・アプリの配信口）を動かし、ctx が終わったら止める。
func (s *Server) Run(ctx context.Context) error {
	pubLn, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("core: listen %s: %w", s.cfg.Listen, err)
	}
	expLn, err := net.Listen("tcp", s.cfg.ExportListen)
	if err != nil {
		pubLn.Close()
		return fmt.Errorf("core: listen %s: %w", s.cfg.ExportListen, err)
	}
	// アプリの配信口は AURORA_APPS_ORIGIN が無くても待ち受ける（nginx の auth_request に 403、ほかは 404 で答える）
	appsLn, err := net.Listen("tcp", s.cfg.AppsListen)
	if err != nil {
		pubLn.Close()
		expLn.Close()
		return fmt.Errorf("core: listen %s: %w", s.cfg.AppsListen, err)
	}
	errLog := slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)
	pubSrv := newHTTPServer(s.PublicHandler(), errLog)
	expSrv := newHTTPServer(s.ExportHandler(), errLog)
	appsSrv := newAppsHTTPServer(s.AppsHandler(), errLog)
	// 共通ログインの中継の待ち受け（auth-service からだけ。AURORA_AUTH_KEY があるときだけ）
	var authSrv *http.Server
	var authLn net.Listener
	if s.auth != nil {
		authLn, err = net.Listen("tcp", s.cfg.AuthListen)
		if err != nil {
			pubLn.Close()
			expLn.Close()
			appsLn.Close()
			return fmt.Errorf("core: listen %s: %w", s.cfg.AuthListen, err)
		}
		authSrv = newHTTPServer(s.AuthHandler(), errLog)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 4)
	go func() { errc <- pubSrv.Serve(pubLn) }()
	go func() { errc <- expSrv.Serve(expLn) }()
	go func() { errc <- appsSrv.Serve(appsLn) }()
	if authSrv != nil {
		go func() { errc <- authSrv.Serve(authLn) }()
		s.log.Info("aurora-core login relay enabled", "auth_listen", s.cfg.AuthListen)
	}
	s.log.Info("aurora-core started", "listen", s.cfg.Listen, "export_listen", s.cfg.ExportListen,
		"apps_listen", s.cfg.AppsListen, "apps", s.apps != nil, "version", s.cfg.Version)
	if s.apps == nil {
		s.log.Info("AURORA_APPS_ORIGIN is empty; peer games/sites are off")
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
		if errors.Is(runErr, http.ErrServerClosed) {
			runErr = nil
		}
	}
	cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	_ = pubSrv.Shutdown(sctx)
	_ = expSrv.Shutdown(sctx)
	_ = appsSrv.Shutdown(sctx)
	if authSrv != nil {
		_ = authSrv.Shutdown(sctx)
	}
	s.log.Info("aurora-core stopped")
	return runErr
}

func newHTTPServer(h http.Handler, errLog *log.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      150 * time.Second, // TS は 64 MiB まで
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          errLog,
	}
}

// newAppsHTTPServer は :8082 の http.Server（ファイルは 128 MiB まで流すので書き込みの時間が長い。ヘッダーは小さく）。
func newAppsHTTPServer(h http.Handler, errLog *log.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      330 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          errLog,
	}
}

// checkKey は X-Aurora-Key を定数時間で比べる（長さも漏らさないよう SHA-256 どうしで比べる）。
func (s *Server) checkKey(r *http.Request) bool {
	vals := r.Header.Values(headerInternalKey)
	if len(vals) != 1 || len(vals[0]) > 1024 {
		return false
	}
	got := sha256.Sum256([]byte(vals[0]))
	return subtle.ConstantTimeCompare(got[:], s.keyHash[:]) == 1
}

// cleanRequestPath は依頼のパスがそのままの形か（%xx・\・//・. ・.. を含まない）。
func cleanRequestPath(r *http.Request) bool {
	p := r.URL.Path
	if len(p) > 512 || p == "" || p[0] != '/' {
		return false
	}
	if r.URL.RawPath != "" && r.URL.RawPath != p {
		return false
	}
	if strings.ContainsAny(p, "%\\\x00") || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// parseServiceURL は内部のサービスの URL（http(s)://host[:port]、パス・クエリなし）を読む。
func parseServiceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("core: bad service url")
	}
	u.Path = ""
	return u, nil
}

// stripURLError は *url.Error から URL を落とす（内部の URL をログや利用者への誤りに出さない）。
func stripURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("request failed: %w", ue.Err)
	}
	return err
}

// drain は接続を使い回せるよう少しだけ読み捨てる。
func drain(r io.Reader) { _, _ = io.Copy(io.Discard, io.LimitReader(r, 4<<10)) }
