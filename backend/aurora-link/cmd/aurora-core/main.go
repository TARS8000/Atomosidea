// Command aurora-core は Aurora-Link の core（この鯖の中だけにいるコンテナ）。
//
//	aurora-core [serve]      core を動かす（既定）
//	aurora-core healthcheck  GET http://127.0.0.1:<port>/api/aurora/healthz（3 秒まで）。正常なら終了コード 0
//	aurora-core selfcheck    コンテナの守り（uid・capability・seccomp・読み取り専用・シェルなし）を中から確かめて
//	                         JSON で出す（core はどこにも書けないこと）。守られていれば終了コード 0
//
// 設定は環境変数（Docs/AuroraLink.md §4.2）。AURORA_LINK_KEY が短い・空なら起動しない。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"aurora-link/internal/core"
	"aurora-link/internal/sandbox"
	"aurora-link/internal/selfcheck"
)

// version はビルド時に -ldflags "-X main.version=..." で入れる。
var version = "dev"

func main() {
	// selfcheck が自分を子として動かしたとき（互換 ABI・Landlock の試し）
	if code, ok := selfcheck.ChildMain(os.Args[1:]); ok {
		os.Exit(code)
	}
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		os.Exit(serve())
	case "healthcheck":
		os.Exit(healthcheck())
	case "selfcheck":
		os.Exit(runSelfcheck())
	default:
		fmt.Fprintln(os.Stderr, "usage: aurora-core [serve|healthcheck|selfcheck]")
		os.Exit(2)
	}
}

func serve() int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	cfg := core.Config{
		Listen:       os.Getenv("AURORA_CORE_LISTEN"),
		ExportListen: os.Getenv("AURORA_EXPORT_LISTEN"),
		EdgeURL:      os.Getenv("AURORA_EDGE_URL"),
		InternalKey:  os.Getenv("AURORA_LINK_KEY"),
		SiteURL:      os.Getenv("AURORA_SITE_URL"),
		SiteHost:     os.Getenv("AURORA_SITE_HOST"),
		// 管理者の確かめの行き先（空なら AURORA_SITE_URL。メンテナンス中も確かめられるよう compose は auth-service へ直接）
		AdminCheckURL: os.Getenv("AURORA_ADMIN_CHECK_URL"),
		// ゲーム・静的サイト（Docs/AuroraLink.md 4.13。AURORA_APPS_ORIGIN が空なら機能は無い）
		AppsListen:       os.Getenv("AURORA_APPS_LISTEN"),
		AppsOrigin:       os.Getenv("AURORA_APPS_ORIGIN"),
		MainOrigin:       os.Getenv("AURORA_MAIN_ORIGIN"),
		StaticSiteDomain: os.Getenv("AURORA_STATIC_SITE_DOMAIN"),
		// nip.io・sslip.io などは、ちょうど "true" のときだけ（Docs/AuroraLink.md 4.13.1・§5）
		AppsAllowPublicDNS: os.Getenv("AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS") == "true",
		// 共通ログインの中継（Docs/AuroraLogin.md 2.2。AURORA_AUTH_KEY が空なら無い）
		AuthListen: os.Getenv("AURORA_AUTH_LISTEN"),
		AuthURL:    os.Getenv("AURORA_AUTH_URL"),
		AuthKey:    os.Getenv("AURORA_AUTH_KEY"),
		Version:    version,
		Logger:     logger,
	}
	if len(cfg.InternalKey) < core.MinKeyLength {
		logger.Error("AURORA_LINK_KEY is missing or too short", "min_length", core.MinKeyLength)
		return 1
	}
	// Landlock：core はどこにも書けず、何も実行できない（/proc/self/mem も書き込みで開けない）
	mode, err := sandbox.ParseMode(os.Getenv("AURORA_LANDLOCK"))
	if err != nil {
		logger.Error("refusing to start: bad configuration", "err", err.Error())
		return 1
	}
	if err := sandbox.Enforce(mode, sandbox.Options{}, logger); err != nil {
		logger.Error("refusing to start: landlock sandbox could not be applied (set AURORA_LANDLOCK=best-effort on kernels without landlock)", "err", err.Error())
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := core.Run(ctx, cfg); err != nil {
		logger.Error("aurora-core failed", "err", err.Error())
		return 1
	}
	return 0
}

// runSelfcheck はコンテナの守りを中から確かめる（core が書ける場所は無い）。
func runSelfcheck() int {
	r := selfcheck.Run(selfcheck.Options{})
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
	if !r.OK {
		return 1
	}
	return 0
}

// healthcheck は自分の :8080 の healthz を見る（FROM scratch なので curl の代わり）。
func healthcheck() int {
	listen := os.Getenv("AURORA_CORE_LISTEN")
	if listen == "" {
		listen = core.DefaultListen
	}
	port, err := listenPort(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/api/aurora/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck: unreachable")
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return 1
	}
	return 0
}

// listenPort は ":8080" や "0.0.0.0:8080" からポート番号を取り出す。
func listenPort(listen string) (int, error) {
	_, p, err := net.SplitHostPort(listen)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 || n > 65535 {
		return 0, errors.New("bad port in AURORA_CORE_LISTEN")
	}
	return n, nil
}
