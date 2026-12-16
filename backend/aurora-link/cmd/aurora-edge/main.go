// Command aurora-edge は Aurora-Link の外に開いた唯一のコンテナ（トンネル・相手の検査・隔離・自分の孤立化）。
//
// サブコマンド：
//
//	serve（既定）          edge を動かす（環境変数は Docs/AuroraLink.md §4.2）
//	isolate [--reason R]   孤立の要求（$AURORA_DATA_DIR/isolate.request）を書いて終わる。edge が 2 秒以内に孤立する
//	release                孤立の解除の要求（$AURORA_DATA_DIR/release.request）を書いて終わる
//	status [--json]        state.json と release-code.txt から要約を出す（秘密鍵は出さない）。--json は
//	                       機械が読む形（孤立中なら isolation.release_code に解除コード）
//	healthcheck            内部 API の healthz を 3 秒まで待つ（0 = 正常、1 = 異常）
//	selfcheck              コンテナの守り（uid・capability・seccomp・読み取り専用・シェルなし）を中から確かめて
//	                       JSON で出す（docker exec <edge> /aurora-edge selfcheck。0 = 守られている）
//	version                版を出す
//
// 版はビルドのときに -ldflags "-X main.version=..." で入れる。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"aurora-link/internal/edge"
	"aurora-link/internal/sandbox"
	"aurora-link/internal/selfcheck"
)

var version = "dev"

func main() {
	// selfcheck が自分を子として動かしたとき（互換 ABI・Landlock の試し）
	if code, ok := selfcheck.ChildMain(os.Args[1:]); ok {
		os.Exit(code)
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		switch args[0] {
		case "-h", "-help", "--help", "help":
			usage(stdout)
			return 0
		case "-version", "--version", "version":
			fmt.Fprintln(stdout, version)
			return 0
		}
		if !strings.HasPrefix(args[0], "-") {
			cmd, args = args[0], args[1:]
		}
	}
	switch cmd {
	case "serve":
		return serve(args, stderr)
	case "isolate":
		return isolate(args, stdout, stderr)
	case "release":
		return release(args, stdout, stderr)
	case "status":
		return status(args, stdout, stderr)
	case "healthcheck":
		return healthcheck(args, stderr)
	case "selfcheck":
		return runSelfcheck(args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "unknown command %q\n", cmd)
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprintln(w, `usage: aurora-edge [serve | isolate [--reason R] | release | status [--json] | healthcheck | selfcheck | version]`)
}

func dataDir() string {
	if d := strings.TrimSpace(os.Getenv("AURORA_DATA_DIR")); d != "" {
		return d
	}
	return edge.DefaultDataDir
}

func noArgs(name string, args []string, stderr io.Writer) bool {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "%s: unexpected arguments\n", name)
		return false
	}
	return true
}

// serve は edge を動かす。設定の誤り（短い鍵など）は起動しない。
func serve(args []string, stderr io.Writer) int {
	if !noArgs("serve", args, stderr) {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := edge.ConfigFromEnv(os.Getenv)
	if err != nil {
		log.Error("refusing to start: bad configuration", "err", err)
		return 1
	}
	cfg.Version = version
	cfg.Logger = log
	if err := enforceSandbox(cfg.DataDir, log); err != nil {
		log.Error("refusing to start: landlock sandbox could not be applied (set AURORA_LANDLOCK=best-effort on kernels without landlock)", "err", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := edge.Run(ctx, cfg); err != nil {
		log.Error("aurora-edge stopped with error", "err", err)
		return 1
	}
	return 0
}

// enforceSandbox は Landlock を掛ける：書けるのは dataDir の下だけ、何も実行できない
// （/data に書いた ELF も、/proc/self/mem での自分のコードの書き換えも断られる）。
func enforceSandbox(dataDir string, log *slog.Logger) error {
	mode, err := sandbox.ParseMode(os.Getenv("AURORA_LANDLOCK"))
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	// 決まりはあるディレクトリにしか付けられないので、先に作る（edge.Run も同じものを作る）
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	return sandbox.Enforce(mode, sandbox.Options{Writable: []string{dir}}, log)
}

// isolate は孤立の要求ファイルを書く（edge が 2 秒ごとに見る）。
func isolate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("isolate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reason := fs.String("reason", "", "孤立の理由（200 文字まで。相手の鯖にも知らせる）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "isolate: unexpected arguments (use --reason \"...\")")
		return 2
	}
	tw, err := edge.ParseTripwires(os.Getenv("AURORA_TRIPWIRES"))
	if err != nil {
		fmt.Fprintln(stderr, "isolate:", err)
		return 1
	}
	if !slices.Contains(tw, edge.TripwireFile) {
		fmt.Fprintln(stderr, "isolate: AURORA_TRIPWIRES で file が無効なので、edge は isolate.request を読みません。管理画面の「今すぐ孤立する」を使ってください。")
		return 1
	}
	r := strings.TrimSpace(*reason)
	if r == "" {
		r = "aurora-edge isolate"
	}
	if err := edge.WriteIsolateRequest(dataDir(), r); err != nil {
		fmt.Fprintln(stderr, "isolate: could not write request:", err)
		return 1
	}
	fmt.Fprintln(stdout, "孤立の要求を書きました。edge が 2 秒以内に全部の相手へ知らせてから、すべてのトンネルを切ります。")
	fmt.Fprintln(stdout, "解除コードは `aurora-edge status` か docker logs で確かめてください。")
	return 0
}

// release は孤立の解除の要求ファイルを書く。
func release(args []string, stdout, stderr io.Writer) int {
	if !noArgs("release", args, stderr) {
		return 2
	}
	if err := edge.WriteReleaseRequest(dataDir()); err != nil {
		fmt.Fprintln(stderr, "release: could not write request:", err)
		return 1
	}
	fmt.Fprintln(stdout, "解除の要求を書きました。edge が 2 秒以内に孤立を解き、有効な相手とつなぎ直します。")
	fmt.Fprintln(stdout, "相手の鯖の側でこの鯖が隔離されている場合は、相手の管理者の解除も要ります。")
	return 0
}

// status は state.json と release-code.txt の要約を出す（--json なら JSON）。
func status(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "JSON で出す（isolation.release_code に解除コード）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !noArgs("status", fs.Args(), stderr) {
		return 2
	}
	if *asJSON {
		st, err := edge.ReadCLIStatus(dataDir())
		if err != nil {
			fmt.Fprintln(stderr, "status:", err)
			return 1
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			fmt.Fprintln(stderr, "status:", err)
			return 1
		}
		return 0
	}
	s, err := edge.StatusSummary(dataDir())
	if err != nil {
		fmt.Fprintln(stderr, "status:", err)
		return 1
	}
	fmt.Fprint(stdout, s)
	return 0
}

// runSelfcheck はコンテナの守りを中から確かめる（書けてよいのは AURORA_DATA_DIR だけ）。
func runSelfcheck(args []string, stdout, stderr io.Writer) int {
	if !noArgs("selfcheck", args, stderr) {
		return 2
	}
	r := selfcheck.Run(selfcheck.Options{Writable: []string{dataDir()}})
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
	if !r.OK {
		return 1
	}
	return 0
}

// healthcheck は内部 API の healthz を確かめる（鍵は要らない）。
func healthcheck(args []string, stderr io.Writer) int {
	if !noArgs("healthcheck", args, stderr) {
		return 2
	}
	listen := strings.TrimSpace(os.Getenv("AURORA_INTERNAL_LISTEN"))
	if listen == "" {
		listen = edge.DefaultInternalListen
	}
	url, err := edge.HealthcheckURL(listen)
	if err != nil {
		fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 8 << 10},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	defer resp.Body.Close()
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(stderr, "healthcheck: bad response")
		return 1
	}
	if resp.StatusCode != http.StatusOK || !body.OK {
		fmt.Fprintf(stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
