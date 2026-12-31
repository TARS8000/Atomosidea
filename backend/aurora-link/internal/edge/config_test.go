package edge

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/store"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfigFromEnvDefaults(t *testing.T) {
	cfg, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/data" || cfg.NodeName != "Atomosidea" || cfg.UDPPort != 51820 || cfg.TCPPort != 7443 ||
		cfg.InternalListen != ":8080" || cfg.CoreExportURL != "http://aurora-core:8081" || cfg.HeartbeatInterval != 30*time.Second ||
		cfg.MTU != 1280 || strings.Join(cfg.Tripwires, ",") != "internal_auth,core_violation,file" || len(cfg.PublicEndpoints) != 0 ||
		cfg.AllowLoopbackEndpoints {
		t.Fatalf("defaults %+v", cfg)
	}
}

// AURORA_ALLOW_LOOPBACK_ENDPOINTS は 1 のときだけ有効（試験だけ）。ほかの値は起動しない。
func TestConfigFromEnvAllowLoopback(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "1": true, " 1 ": true} {
		cfg, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_ALLOW_LOOPBACK_ENDPOINTS": v}))
		if err != nil || cfg.AllowLoopbackEndpoints != want {
			t.Fatalf("%q: allow=%v err=%v", v, cfg.AllowLoopbackEndpoints, err)
		}
	}
	for _, v := range []string{"true", "yes", "2"} {
		if _, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_ALLOW_LOOPBACK_ENDPOINTS": v})); err == nil {
			t.Fatalf("%q accepted", v)
		}
	}
}

// AURORA_LOGIN_REDIRECT は 1 のときだけ有効（ID 鯖だけ。Docs/AuroraLoginIdServer.md 1.5.1）。ほかの値は起動しない。
func TestConfigFromEnvLoginRedirect(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "1": true, " 1 ": true} {
		cfg, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_LOGIN_REDIRECT": v}))
		if err != nil || cfg.LoginRedirect != want {
			t.Fatalf("%q: login_redirect=%v err=%v", v, cfg.LoginRedirect, err)
		}
	}
	for _, v := range []string{"true", "yes", "2"} {
		if _, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_LOGIN_REDIRECT": v})); err == nil {
			t.Fatalf("%q accepted", v)
		}
	}
}

func TestConfigFromEnvValues(t *testing.T) {
	cfg, err := ConfigFromEnv(envFrom(map[string]string{
		"AURORA_LINK_KEY":         testKey,
		"AURORA_NODE_NAME":        " Home\u202e ",
		"AURORA_UDP_PORT":         "0",
		"AURORA_TCP_PORT":         "8443",
		"AURORA_PUBLIC_ENDPOINTS": " tcp://203.0.113.5:7443 , ,udp://[2001:db8::1]:51820",
		"AURORA_HEARTBEAT":        "45s",
		"AURORA_TRIPWIRES":        "none",
		"AURORA_MTU":              "1400",
		"AURORA_CORE_EXPORT_URL":  "http://core:9000/",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NodeName != "Home" || cfg.UDPPort != 0 || cfg.TCPPort != 8443 || len(cfg.PublicEndpoints) != 2 ||
		cfg.PublicEndpoints[1] != "udp://[2001:db8::1]:51820" || cfg.HeartbeatInterval != 45*time.Second ||
		len(cfg.Tripwires) != 0 || cfg.Tripwires == nil || cfg.MTU != 1400 || cfg.CoreExportURL != "http://core:9000/" {
		t.Fatalf("values %+v", cfg)
	}
}

func TestConfigFromEnvRejects(t *testing.T) {
	bad := []map[string]string{
		{},
		{"AURORA_LINK_KEY": strings.Repeat("a", 31)},
		{"AURORA_LINK_KEY": strings.Repeat("a", 20) + " " + strings.Repeat("a", 20)},
		{"AURORA_LINK_KEY": strings.Repeat("a", 40) + "\t"},
		{"AURORA_LINK_KEY": strings.Repeat("a", 40) + "\n"},
		{"AURORA_LINK_KEY": strings.Repeat("あ", 40)},
		{"AURORA_LINK_KEY": strings.Repeat("a", 600)},
		{"AURORA_LINK_KEY": testKey, "AURORA_UDP_PORT": "70000"},
		{"AURORA_LINK_KEY": testKey, "AURORA_TCP_PORT": "-1"},
		{"AURORA_LINK_KEY": testKey, "AURORA_HEARTBEAT": "1s"},
		{"AURORA_LINK_KEY": testKey, "AURORA_HEARTBEAT": "soon"},
		{"AURORA_LINK_KEY": testKey, "AURORA_TRIPWIRES": "internal_auth,bogus"},
		{"AURORA_LINK_KEY": testKey, "AURORA_MTU": "576"},
		{"AURORA_LINK_KEY": testKey, "AURORA_PUBLIC_ENDPOINTS": "http://x:1"},
		{"AURORA_LINK_KEY": testKey, "AURORA_PUBLIC_ENDPOINTS": "udp://a:1,udp://b:1,udp://c:1,udp://d:1,udp://e:1"},
		{"AURORA_LINK_KEY": testKey, "AURORA_CORE_EXPORT_URL": "ftp://core"},
		{"AURORA_LINK_KEY": testKey, "AURORA_CORE_EXPORT_URL": "http://user:pw@core"},
		{"AURORA_LINK_KEY": testKey, "AURORA_CORE_EXPORT_URL": "http://core/x"},
		{"AURORA_LINK_KEY": testKey, "AURORA_CORE_EXPORT_URL": "http://core?x=1"},
	}
	for i, env := range bad {
		_, err := ConfigFromEnv(envFrom(env))
		if err == nil {
			t.Fatalf("case %d accepted: %v", i, env)
		}
		if k := env["AURORA_LINK_KEY"]; len(k) > 0 && strings.Contains(err.Error(), k) {
			t.Fatalf("case %d: error leaks key", i)
		}
	}
}

func TestParseTripwires(t *testing.T) {
	got, err := ParseTripwires(" FILE , internal_auth,file ")
	if err != nil || strings.Join(got, ",") != "file,internal_auth" {
		t.Fatalf("%v %v", got, err)
	}
	if got, _ := ParseTripwires("None"); got == nil || len(got) != 0 {
		t.Fatalf("none %v", got)
	}
}

func TestConfigLogValueHidesKey(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	cfg, _ := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey}))
	log.Info("cfg", "config", cfg)
	if strings.Contains(buf.String(), testKey) || !strings.Contains(buf.String(), "aurora-core") {
		t.Fatalf("log: %s", buf.String())
	}
}

func TestHealthcheckURL(t *testing.T) {
	cases := map[string]string{
		":8080":         "http://127.0.0.1:8080/internal/v1/healthz",
		"0.0.0.0:9000":  "http://127.0.0.1:9000/internal/v1/healthz",
		"[::]:8080":     "http://127.0.0.1:8080/internal/v1/healthz",
		"10.1.2.3:8080": "http://10.1.2.3:8080/internal/v1/healthz",
	}
	for in, want := range cases {
		got, err := HealthcheckURL(in)
		if err != nil || got != want {
			t.Fatalf("%s → %s %v", in, got, err)
		}
	}
	for _, bad := range []string{"8080", ":0", ":x", "host"} {
		if _, err := HealthcheckURL(bad); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestCLIRequestFilesAndStatusSummary(t *testing.T) {
	dir := t.TempDir()
	if err := WriteIsolateRequest(dir, "ids\u202e alert"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, IsolateRequestFile))
	if err != nil {
		t.Fatal(err)
	}
	var req map[string]string
	if json.Unmarshal(b, &req) != nil || req["reason"] != "ids alert" {
		t.Fatalf("request %s", b)
	}
	if err := WriteReleaseRequest(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ReleaseRequestFile)); err != nil {
		t.Fatal(err)
	}

	id, _, err := identity.LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	peerID, _ := identity.Generate()
	code := newReleaseCode()
	st := store.State{
		Version: 1,
		Settings: store.Settings{Enabled: true, ShareEnabled: false, NodeName: "Home", AlertPolicy: "auto",
			AlertThreshold: 2, QuarantineThreshold: 100},
		Peers: []store.Peer{{NodeID: peerID.NodeID, Name: "Friend\x1b[31m", EdPub: identity.EncodeKey(peerID.EdPub),
			WGPub: identity.EncodeKey(peerID.WGPub[:]), Endpoints: []string{"udp://192.0.2.1:51820"}, Enabled: true,
			Quarantined: true, QuarantineReason: "点数 120", QuarantinedAt: 1}},
		Isolation: store.Isolation{Isolated: true, Reason: "admin button", Source: "admin", Since: 100, ReleaseCodeHash: hashReleaseCode(code)},
	}
	sb, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, store.FileName), sb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ReleaseCodeFile), []byte(code+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := StatusSummary(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{identity.FormatNodeID(id.NodeID), "Home", code, "admin button", identity.FormatNodeID(peerID.NodeID), "隔離中"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
	idFile, _ := os.ReadFile(filepath.Join(dir, identity.FileName))
	var raw map[string]any
	_ = json.Unmarshal(idFile, &raw)
	for _, k := range []string{"ed25519_seed", "wg_private"} {
		if s, _ := raw[k].(string); s == "" || strings.Contains(out, s) {
			t.Fatalf("summary leaks %s", k)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatal("control characters not removed")
	}
	// JSON の形（docker exec <edge> /aurora-edge status --json）：試験・道具は isolation.release_code を読む
	js, err := ReadCLIStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	jb, _ := json.Marshal(js)
	var parsed struct {
		NodeID    string `json:"node_id"`
		Isolation struct {
			Isolated    bool   `json:"isolated"`
			ReleaseCode string `json:"release_code"`
		} `json:"isolation"`
		Peers []struct {
			Name        string `json:"name"`
			Quarantined bool   `json:"quarantined"`
		} `json:"peers"`
	}
	if err := json.Unmarshal(jb, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.NodeID != id.NodeID || !parsed.Isolation.Isolated || parsed.Isolation.ReleaseCode != code ||
		len(parsed.Peers) != 1 || !parsed.Peers[0].Quarantined || strings.Contains(parsed.Peers[0].Name, "\x1b") {
		t.Fatalf("json status %s", jb)
	}
	for _, k := range []string{"ed25519_seed", "wg_private"} {
		if s, _ := raw[k].(string); strings.Contains(string(jb), s) {
			t.Fatalf("json status leaks %s", k)
		}
	}
	if strings.Contains(string(jb), "release_code_hash") || strings.Contains(string(jb), hashReleaseCode(code)) {
		t.Fatal("json status leaks the release code hash")
	}
	// コードが合わなければ出さない
	_ = os.WriteFile(filepath.Join(dir, ReleaseCodeFile), []byte("AAAAA-AAAAA\n"), 0o600)
	out, _ = StatusSummary(dir)
	if strings.Contains(out, "AAAAA-AAAAA") {
		t.Fatal("mismatched code printed")
	}
	if js, _ := ReadCLIStatus(dir); js.Isolation.ReleaseCode != "" {
		t.Fatal("mismatched code in json status")
	}
	if _, err := StatusSummary(t.TempDir()); err == nil {
		t.Fatal("missing state accepted")
	}
}

// AURORA_INTERNAL_CLIENTS（内部 API の接続元）と AURORA_PEER_MAX_BYTES_PER_SEC（相手ごとの帯域）。
func TestConfigFromEnvInternalClientsAndPeerBytes(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{"AURORA_LINK_KEY": testKey}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return envFrom(m)
	}
	cfg, err := ConfigFromEnv(env())
	if err != nil || len(cfg.InternalClients) != 0 || cfg.PeerMaxBytesPerSec != DefaultPeerMaxBytesPerSec {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	cfg, err = ConfigFromEnv(env("AURORA_INTERNAL_CLIENTS", "aurora-core, 172.30.0.0/16", "AURORA_PEER_MAX_BYTES_PER_SEC", "0"))
	if err != nil || len(cfg.InternalClients) != 2 || cfg.PeerMaxBytesPerSec != -1 {
		t.Fatalf("values: %+v %v", cfg, err)
	}
	cfg, err = ConfigFromEnv(env("AURORA_PEER_MAX_BYTES_PER_SEC", "1048576"))
	if err != nil || cfg.PeerMaxBytesPerSec != 1<<20 {
		t.Fatalf("1 MiB/s: %+v %v", cfg, err)
	}
	for _, kv := range [][2]string{
		{"AURORA_INTERNAL_CLIENTS", "bad host!"},
		{"AURORA_INTERNAL_CLIENTS", "10.0.0.0/33"},
		{"AURORA_PEER_MAX_BYTES_PER_SEC", "-5"},
		{"AURORA_PEER_MAX_BYTES_PER_SEC", "1000"},
		{"AURORA_PEER_MAX_BYTES_PER_SEC", "x"},
	} {
		if _, err := ConfigFromEnv(env(kv[0], kv[1])); err == nil {
			t.Errorf("%s=%q accepted", kv[0], kv[1])
		}
	}
}

// AURORA_PUBLIC_SEEDS・AURORA_PUBLIC_EXCHANGE（自動公開モード。4.14.4・4.14.5）。
func TestConfigFromEnvPublic(t *testing.T) {
	cfg, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey}))
	if err != nil || len(cfg.PublicSeeds) != 0 || cfg.PublicExchange != 5*time.Minute {
		t.Fatalf("defaults seeds=%v exchange=%v err=%v", cfg.PublicSeeds, cfg.PublicExchange, err)
	}
	cfg, err = ConfigFromEnv(envFrom(map[string]string{
		"AURORA_LINK_KEY":        testKey,
		"AURORA_PUBLIC_SEEDS":    " tcp://seed.example:7443 , tcp://203.0.113.9:7443,tcp://seed.example:7443",
		"AURORA_PUBLIC_EXCHANGE": "10s",
	}))
	if err != nil || strings.Join(cfg.PublicSeeds, ",") != "tcp://seed.example:7443,tcp://203.0.113.9:7443" || cfg.PublicExchange != 10*time.Second {
		t.Fatalf("values seeds=%v exchange=%v err=%v", cfg.PublicSeeds, cfg.PublicExchange, err)
	}
	if cfg, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_PUBLIC_EXCHANGE": "1h"})); err != nil || cfg.PublicExchange != time.Hour {
		t.Fatalf("1h: %v %v", cfg.PublicExchange, err)
	}
	// ループバックは試験の設定（AURORA_ALLOW_LOOPBACK_ENDPOINTS=1）のときだけ
	if _, err := ConfigFromEnv(envFrom(map[string]string{"AURORA_LINK_KEY": testKey, "AURORA_ALLOW_LOOPBACK_ENDPOINTS": "1", "AURORA_PUBLIC_SEEDS": "tcp://127.0.0.1:7443"})); err != nil {
		t.Fatalf("loopback seed with allow: %v", err)
	}
	nine := []string{}
	for i := 0; i < 9; i++ {
		nine = append(nine, "tcp://s"+string(rune('a'+i))+".example:7443")
	}
	bad := []map[string]string{
		{"AURORA_PUBLIC_SEEDS": "udp://seed.example:51820"},
		{"AURORA_PUBLIC_SEEDS": "seed.example:7443"},
		{"AURORA_PUBLIC_SEEDS": "tcp://seed.example"},
		{"AURORA_PUBLIC_SEEDS": "tcp://0.0.0.0:7443"},
		{"AURORA_PUBLIC_SEEDS": "tcp://127.0.0.1:7443"},
		{"AURORA_PUBLIC_SEEDS": "tcp://169.254.169.254:80"},
		{"AURORA_PUBLIC_SEEDS": "tcp://bad host:7443"},
		{"AURORA_PUBLIC_SEEDS": strings.Join(nine, ",")},
		{"AURORA_PUBLIC_EXCHANGE": "9s"},
		{"AURORA_PUBLIC_EXCHANGE": "61m"},
		{"AURORA_PUBLIC_EXCHANGE": "0s"},
		{"AURORA_PUBLIC_EXCHANGE": "-1m"},
		{"AURORA_PUBLIC_EXCHANGE": "often"},
	}
	for i, env := range bad {
		env["AURORA_LINK_KEY"] = testKey
		if _, err := ConfigFromEnv(envFrom(env)); err == nil {
			t.Fatalf("case %d accepted: %v", i, env)
		}
	}
	// Config を直接作るとき（試験・Run）も同じ決まり
	c := Config{InternalKey: testKey, PublicSeeds: []string{"udp://x:1"}}
	if _, err := c.normalized(); err == nil {
		t.Fatal("normalized accepted a udp seed")
	}
	c = Config{InternalKey: testKey, PublicExchange: time.Second}
	if _, err := c.normalized(); err == nil {
		t.Fatal("normalized accepted a 1s exchange")
	}
}

// AURORA_WS_LISTEN・AURORA_WS_PATH・AURORA_WS_TRUSTED_PROXIES と、wss:// の招待の接続先（4.3.1）。
func TestConfigFromEnvWebSocket(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{"AURORA_LINK_KEY": testKey}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return envFrom(m)
	}
	cfg, err := ConfigFromEnv(env())
	if err != nil || cfg.WSListen != "" || cfg.WSPath != "/aurora-link/v1/tunnel" || len(cfg.WSTrustedProxies) != 0 {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	cfg, err = ConfigFromEnv(env("AURORA_WS_LISTEN", ":7444", "AURORA_WS_PATH", "/x/tunnel", "AURORA_WS_TRUSTED_PROXIES", "frontend, 10.0.0.0/8",
		"AURORA_PUBLIC_ENDPOINTS", "wss://atomosidea-id.example.ts.net/aurora-link/v1/tunnel,tcp://203.0.113.5:7443"))
	if err != nil || cfg.WSListen != ":7444" || cfg.WSPath != "/x/tunnel" || len(cfg.WSTrustedProxies) != 2 || len(cfg.PublicEndpoints) != 2 {
		t.Fatalf("values: %+v %v", cfg, err)
	}
	for _, kv := range [][2]string{
		{"AURORA_WS_LISTEN", "7444"},
		{"AURORA_WS_LISTEN", ":0"},
		{"AURORA_WS_LISTEN", ":99999"},
		{"AURORA_WS_PATH", "x"},
		{"AURORA_WS_PATH", "/a/../b"},
		{"AURORA_WS_PATH", "/a?b"},
		{"AURORA_WS_TRUSTED_PROXIES", "bad host!"},
		{"AURORA_PUBLIC_ENDPOINTS", "ws://host/a"},
	} {
		if _, err := ConfigFromEnv(env(kv[0], kv[1])); err == nil {
			t.Errorf("%s=%q accepted", kv[0], kv[1])
		}
	}
}
