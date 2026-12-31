package edge

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/invite"
	"aurora-link/internal/protocol"
	"aurora-link/internal/tcpbind"
	"aurora-link/internal/tunnel"
)

// 設定の範囲。
const (
	minHeartbeat = 5 * time.Second
	maxHeartbeat = 10 * time.Minute
	minMTU       = 1280
	maxMTU       = 9000
	maxEndpoints = 4 // invite.MaxEndpoints と同じ

	minPublicExchange = 10 * time.Second
	maxPublicExchange = time.Hour
)

// ValidateKey は AURORA_LINK_KEY を確かめる（32 文字以上、空白・制御文字・ASCII 以外を含まない）。
// 誤りの文に鍵そのものは入れない。
func ValidateKey(key string) error {
	if len(key) < MinKeyLen {
		return fmt.Errorf("edge: AURORA_LINK_KEY must be at least %d characters", MinKeyLen)
	}
	if len(key) > MaxKeyLen {
		return fmt.Errorf("edge: AURORA_LINK_KEY must be at most %d characters", MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c <= ' ' || c >= 0x7f {
			return errors.New("edge: AURORA_LINK_KEY must not contain whitespace, control or non-ASCII characters")
		}
	}
	return nil
}

// ParseTripwires は AURORA_TRIPWIRES を読む。空なら既定、"none" なら全部無効（空のスライス）。
func ParseTripwires(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return append([]string(nil), DefaultTripwires...), nil
	}
	if strings.EqualFold(s, "none") {
		return []string{}, nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		switch name {
		case TripwireInternalAuth, TripwireCoreViolation, TripwireFile:
		default:
			return nil, fmt.Errorf("edge: unknown tripwire %q (internal_auth, core_violation, file, none)", protocol.SanitizeText(name, 32, false))
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// ConfigFromEnv は環境変数（Docs/AuroraLink.md §4.2）から Config を作る。getenv は os.Getenv を渡す。
// Logger と Version は呼び出し側が入れる。
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	get := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}
	var cfg Config
	var err error
	cfg.InternalKey = getenv("AURORA_LINK_KEY")
	if err := ValidateKey(cfg.InternalKey); err != nil {
		return Config{}, err
	}
	cfg.NodeName = get("AURORA_NODE_NAME", DefaultNodeName)
	if cfg.UDPPort, err = parsePort(get("AURORA_UDP_PORT", strconv.Itoa(DefaultUDPPort))); err != nil {
		return Config{}, fmt.Errorf("edge: AURORA_UDP_PORT: %w", err)
	}
	if cfg.TCPPort, err = parsePort(get("AURORA_TCP_PORT", strconv.Itoa(DefaultTCPPort))); err != nil {
		return Config{}, fmt.Errorf("edge: AURORA_TCP_PORT: %w", err)
	}
	cfg.PublicEndpoints = SplitEndpoints(getenv("AURORA_PUBLIC_ENDPOINTS"))
	cfg.PublicSeeds = SplitEndpoints(getenv("AURORA_PUBLIC_SEEDS"))
	if cfg.PublicExchange, err = time.ParseDuration(get("AURORA_PUBLIC_EXCHANGE", DefaultPublicExchange.String())); err != nil {
		return Config{}, fmt.Errorf("edge: AURORA_PUBLIC_EXCHANGE: %w", err)
	}
	if cfg.PublicExchange <= 0 {
		// 0 は normalized で既定に戻るので、ここで断る（範囲の外は起動しない）
		return Config{}, fmt.Errorf("edge: AURORA_PUBLIC_EXCHANGE must be %s-%s", minPublicExchange, maxPublicExchange)
	}
	cfg.DataDir = get("AURORA_DATA_DIR", DefaultDataDir)
	cfg.InternalListen = get("AURORA_INTERNAL_LISTEN", DefaultInternalListen)
	cfg.CoreExportURL = get("AURORA_CORE_EXPORT_URL", DefaultCoreExportURL)
	if cfg.HeartbeatInterval, err = time.ParseDuration(get("AURORA_HEARTBEAT", DefaultHeartbeat.String())); err != nil {
		return Config{}, fmt.Errorf("edge: AURORA_HEARTBEAT: %w", err)
	}
	if cfg.Tripwires, err = ParseTripwires(getenv("AURORA_TRIPWIRES")); err != nil {
		return Config{}, err
	}
	if cfg.MTU, err = strconv.Atoi(get("AURORA_MTU", strconv.Itoa(DefaultMTU))); err != nil {
		return Config{}, fmt.Errorf("edge: AURORA_MTU: %w", err)
	}
	cfg.InternalClients = SplitEndpoints(getenv("AURORA_INTERNAL_CLIENTS"))
	cfg.WSListen = strings.TrimSpace(getenv("AURORA_WS_LISTEN"))
	cfg.WSPath = strings.TrimSpace(getenv("AURORA_WS_PATH"))
	cfg.WSTrustedProxies = SplitEndpoints(getenv("AURORA_WS_TRUSTED_PROXIES"))
	if v := strings.TrimSpace(getenv("AURORA_PEER_MAX_BYTES_PER_SEC")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return Config{}, errors.New("edge: AURORA_PEER_MAX_BYTES_PER_SEC must be a non-negative integer (0 = no limit)")
		}
		if n == 0 {
			n = -1
		}
		cfg.PeerMaxBytesPerSec = n
	}
	switch v := strings.TrimSpace(getenv("AURORA_ALLOW_LOOPBACK_ENDPOINTS")); v {
	case "", "0":
	case "1":
		cfg.AllowLoopbackEndpoints = true
	default:
		return Config{}, errors.New("edge: AURORA_ALLOW_LOOPBACK_ENDPOINTS must be 0 or 1")
	}
	switch v := strings.TrimSpace(getenv("AURORA_LOGIN_REDIRECT")); v {
	case "", "0":
	case "1":
		cfg.LoginRedirect = true
	default:
		return Config{}, errors.New("edge: AURORA_LOGIN_REDIRECT must be 0 or 1")
	}
	return cfg.normalized()
}

// SplitEndpoints はカンマ区切りの接続先を分ける（前後の空白と空の項目は捨てる）。
func SplitEndpoints(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 0 || p > 65535 {
		return 0, errors.New("must be 0-65535")
	}
	return p, nil
}

// normalized は既定値を入れ、範囲を確かめた複製を返す。
// 接続先の細かい形は Run で invite.ValidateEndpoint が確かめる。
func (c Config) normalized() (Config, error) {
	if err := ValidateKey(c.InternalKey); err != nil {
		return Config{}, err
	}
	if c.DataDir == "" {
		c.DataDir = DefaultDataDir
	}
	c.NodeName = protocol.SanitizeText(c.NodeName, protocol.MaxNameRunes, false)
	if c.NodeName == "" {
		c.NodeName = DefaultNodeName
	}
	if c.UDPPort < 0 || c.UDPPort > 65535 || c.TCPPort < 0 || c.TCPPort > 65535 {
		return Config{}, errors.New("edge: port must be 0-65535")
	}
	if len(c.PublicEndpoints) > maxEndpoints {
		return Config{}, fmt.Errorf("edge: AURORA_PUBLIC_ENDPOINTS: at most %d endpoints", maxEndpoints)
	}
	eps := make([]string, 0, len(c.PublicEndpoints))
	for _, ep := range c.PublicEndpoints {
		ep = strings.TrimSpace(ep)
		if !strings.HasPrefix(ep, "udp://") && !strings.HasPrefix(ep, "tcp://") && !strings.HasPrefix(ep, tcpbind.WSScheme) {
			return Config{}, fmt.Errorf("edge: AURORA_PUBLIC_ENDPOINTS: %q must start with udp://, tcp:// or wss://", protocol.SanitizeText(ep, 80, false))
		}
		eps = append(eps, ep)
	}
	c.PublicEndpoints = eps
	if err := c.normalizeSeeds(); err != nil {
		return Config{}, err
	}
	if c.PublicExchange == 0 {
		c.PublicExchange = DefaultPublicExchange
	}
	if c.PublicExchange < minPublicExchange || c.PublicExchange > maxPublicExchange {
		return Config{}, fmt.Errorf("edge: AURORA_PUBLIC_EXCHANGE must be %s-%s", minPublicExchange, maxPublicExchange)
	}
	if c.InternalListen == "" {
		c.InternalListen = DefaultInternalListen
	}
	if c.CoreExportURL == "" {
		c.CoreExportURL = DefaultCoreExportURL
	}
	if _, err := parseCoreURL(c.CoreExportURL); err != nil {
		return Config{}, err
	}
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = DefaultHeartbeat
	}
	if c.HeartbeatInterval < minHeartbeat || c.HeartbeatInterval > maxHeartbeat {
		return Config{}, fmt.Errorf("edge: AURORA_HEARTBEAT must be %s-%s", minHeartbeat, maxHeartbeat)
	}
	if c.Tripwires == nil {
		c.Tripwires = append([]string(nil), DefaultTripwires...)
	} else {
		tw, err := ParseTripwires(strings.Join(c.Tripwires, ","))
		if err != nil {
			return Config{}, err
		}
		if len(c.Tripwires) == 0 {
			tw = []string{}
		}
		c.Tripwires = tw
	}
	if c.MTU == 0 {
		c.MTU = DefaultMTU
	}
	if len(c.InternalClients) > maxInternalClients {
		return Config{}, fmt.Errorf("edge: AURORA_INTERNAL_CLIENTS: at most %d entries", maxInternalClients)
	}
	for _, cl := range c.InternalClients {
		if _, err := parseInternalClient(cl); err != nil {
			return Config{}, fmt.Errorf("edge: AURORA_INTERNAL_CLIENTS: %w", err)
		}
	}
	if err := c.normalizeWS(); err != nil {
		return Config{}, err
	}
	if c.PeerMaxBytesPerSec == 0 {
		c.PeerMaxBytesPerSec = DefaultPeerMaxBytesPerSec
	}
	if c.PeerMaxBytesPerSec > 0 && c.PeerMaxBytesPerSec < minPeerBytesPerSec {
		return Config{}, fmt.Errorf("edge: AURORA_PEER_MAX_BYTES_PER_SEC must be 0 or at least %d", minPeerBytesPerSec)
	}
	if c.MTU < minMTU || c.MTU > maxMTU {
		return Config{}, fmt.Errorf("edge: AURORA_MTU must be %d-%d", minMTU, maxMTU)
	}
	c.Version = protocol.SanitizeText(c.Version, protocol.MaxVersionRunes, false)
	if c.Version == "" {
		c.Version = "dev"
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}
	return c, nil
}

// parseCoreURL は AURORA_CORE_EXPORT_URL を確かめる（http/https、ホストあり、利用者情報・クエリ・フラグメントなし）。
func parseCoreURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.New("edge: AURORA_CORE_EXPORT_URL is not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("edge: AURORA_CORE_EXPORT_URL must be http(s)://host[:port]")
	}
	u.Path = ""
	u.RawPath = ""
	return u, nil
}

// normalizeSeeds は AURORA_PUBLIC_SEEDS を確かめる（4.14.4）：tcp:// だけ、MaxPublicSeeds 個まで、
// invite.ValidateEndpoint の形で、IP で書いたものは送るときに断る宛先（ループバック・未指定・マルチキャスト・
// リンクローカル。tcpbind.CheckDestination、AllowLoopbackEndpoints ならループバックだけ許す）でないこと。
// 同じものは 1 つにまとめる。どれかが違えば起動しない（黙って使わないより、設定の誤りに気づけるように）。
func (c *Config) normalizeSeeds() error {
	if len(c.PublicSeeds) > MaxPublicSeeds {
		return fmt.Errorf("edge: AURORA_PUBLIC_SEEDS: at most %d seeds", MaxPublicSeeds)
	}
	out := make([]string, 0, len(c.PublicSeeds))
	for _, ep := range c.PublicSeeds {
		ep = strings.TrimSpace(ep)
		shown := protocol.SanitizeText(ep, 80, false)
		if !strings.HasPrefix(ep, "tcp://") {
			return fmt.Errorf("edge: AURORA_PUBLIC_SEEDS: %q must start with tcp://", shown)
		}
		if err := invite.ValidateEndpoint(ep); err != nil {
			return fmt.Errorf("edge: AURORA_PUBLIC_SEEDS: %q: %w", shown, err)
		}
		_, host, _, err := tunnel.ParseEndpoint(ep)
		if err != nil {
			return fmt.Errorf("edge: AURORA_PUBLIC_SEEDS: %q: %w", shown, err)
		}
		if ip, err := netip.ParseAddr(host); err == nil && tcpbind.CheckDestination(ip, c.AllowLoopbackEndpoints) != nil {
			return fmt.Errorf("edge: AURORA_PUBLIC_SEEDS: %q is not allowed (loopback, unspecified, multicast and link-local addresses are refused)", shown)
		}
		if !slices.Contains(out, ep) {
			out = append(out, ep)
		}
	}
	c.PublicSeeds = out
	return nil
}

// normalizeWS は WebSocket の待ち受けの設定（AURORA_WS_LISTEN・AURORA_WS_PATH・AURORA_WS_TRUSTED_PROXIES。
// Docs/AuroraLink.md 4.3.1）を確かめる。形が違えば起動しない。
func (c *Config) normalizeWS() error {
	if c.WSPath == "" {
		c.WSPath = tcpbind.DefaultWSPath
	}
	if !tcpbind.ValidWSPath(c.WSPath) {
		return errors.New("edge: AURORA_WS_PATH must look like /aurora-link/v1/tunnel (letters, digits, - . _ ~ between slashes)")
	}
	if c.WSListen != "" {
		_, port, err := net.SplitHostPort(c.WSListen)
		if err != nil {
			return errors.New("edge: AURORA_WS_LISTEN must be [host]:port")
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return errors.New("edge: AURORA_WS_LISTEN: bad port")
		}
	}
	if len(c.WSTrustedProxies) > maxInternalClients {
		return fmt.Errorf("edge: AURORA_WS_TRUSTED_PROXIES: at most %d entries", maxInternalClients)
	}
	for _, p := range c.WSTrustedProxies {
		if _, err := parseInternalClient(p); err != nil {
			return fmt.Errorf("edge: AURORA_WS_TRUSTED_PROXIES: %w", err)
		}
	}
	return nil
}
