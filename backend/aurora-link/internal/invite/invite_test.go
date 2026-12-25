package invite

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
)

var testNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// testIdentity は決まった鍵のノード（seed の 1 バイト目で区別する）。
func testIdentity(t testing.TB, n byte) *identity.Identity {
	t.Helper()
	seed := bytes.Repeat([]byte{n}, ed25519.SeedSize)
	var wg [32]byte
	for i := range wg {
		wg[i] = n + byte(i)
	}
	id, err := identity.FromSecrets(seed, wg)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// payloadOf は id の正しい招待の中身（変えて試すための元）。
func payloadOf(id *identity.Identity) map[string]any {
	return map[string]any{
		"v":       1,
		"name":    "Node A",
		"node_id": id.NodeID,
		"ed":      identity.EncodeKey(id.EdPub),
		"wg":      identity.EncodeKey(id.WGPub[:]),
		"ep":      []string{"udp://203.0.113.5:51820", "tcp://node-a.example.com:7443"},
		"iat":     testNow.Unix(),
		"exp":     testNow.Add(DefaultTTL).Unix(),
	}
}

// signRaw は任意の中身を signer の鍵で署名したコードを作る（形の検査を署名と切り離して試す）。
func signRaw(t testing.TB, signer *identity.Identity, payload []byte) string {
	t.Helper()
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(signer.EdPriv, []byte(SignContext+p))
	return Prefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signMap(t testing.TB, signer *identity.Identity, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return signRaw(t, signer, b)
}

func splitCode(t testing.TB, code string) (payload, sig string) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(code, Prefix), ".")
	if len(parts) != 2 {
		t.Fatalf("bad code %q", code)
	}
	return parts[0], parts[1]
}

func expectInvalid(t *testing.T, code string, now time.Time, want string) {
	t.Helper()
	inv, err := Parse(code, now)
	if err == nil {
		t.Fatalf("accepted: %+v", inv)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error does not wrap ErrInvalid: %v", err)
	}
	if inv != nil {
		t.Fatalf("invite returned with error")
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func TestCreateParseRoundTrip(t *testing.T) {
	id := testIdentity(t, 1)
	eps := []string{"udp://203.0.113.5:51820", "tcp://[2001:db8::5]:7443", "tcp://node-a.example.com:7443"}
	code, err := Create(id, "  Node\u202e A\x00 ", eps, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code, Prefix) || len(code) > MaxCodeLen || strings.ContainsAny(code, "=+/ \n") {
		t.Fatalf("bad code form: %q", code)
	}
	inv, err := Parse(code, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Version != 1 || inv.Name != "Node A" || inv.NodeID != id.NodeID ||
		inv.EdPub != identity.EncodeKey(id.EdPub) || inv.WGPub != identity.EncodeKey(id.WGPub[:]) ||
		strings.Join(inv.Endpoints, ",") != strings.Join(eps, ",") ||
		inv.IssuedAt != testNow.Unix() || inv.ExpiresAt != testNow.Add(DefaultTTL).Unix() {
		t.Fatalf("unexpected invite: %+v", inv)
	}
	ed, wg, err := inv.PublicKeys()
	if err != nil || !ed.Equal(id.EdPub) || wg != id.WGPub {
		t.Fatalf("PublicKeys: %v", err)
	}
	ip, err := inv.TunnelIP()
	if err != nil || ip != id.TunnelIP {
		t.Fatalf("TunnelIP: %v %v", ip, err)
	}

	// 貼り付けで付く前後の空白は無視する
	if _, err := Parse("\r\n  "+code+" \n", testNow); err != nil {
		t.Fatalf("whitespace: %v", err)
	}
	// 期限の直前まで通る・期限で切れる
	exp := time.Unix(inv.ExpiresAt, 0)
	if _, err := Parse(code, exp.Add(-time.Second)); err != nil {
		t.Fatalf("before expiry: %v", err)
	}
	expectInvalid(t, code, exp, "expired")
	expectInvalid(t, code, exp.Add(time.Hour), "expired")
	// 時計が 5 分まで遅れていても通る
	if _, err := Parse(code, testNow.Add(-MaxClockSkew)); err != nil {
		t.Fatalf("clock skew: %v", err)
	}
	expectInvalid(t, code, testNow.Add(-MaxClockSkew-time.Second), "future")
}

func TestCreateOptions(t *testing.T) {
	id := testIdentity(t, 2)

	// 接続先なし（NAT の内側）
	code, err := Create(id, "n", nil, time.Hour, testNow)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := Parse(code, testNow)
	if err != nil || inv.Endpoints == nil || len(inv.Endpoints) != 0 {
		t.Fatalf("no endpoints: %v %#v", err, inv)
	}
	if inv.ExpiresAt-inv.IssuedAt != 3600 {
		t.Fatalf("ttl: %d", inv.ExpiresAt-inv.IssuedAt)
	}

	// MaxTTL ちょうどは通る（端数の秒があっても）
	code, err = Create(id, "n", nil, MaxTTL, testNow.Add(999*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(code, testNow); err != nil {
		t.Fatalf("max ttl: %v", err)
	}

	// 重なった接続先は 1 つにまとめる
	code, err = Create(id, "n", []string{"udp://198.51.100.1:1", "udp://198.51.100.1:1", "tcp://198.51.100.1:2", "udp://a.example:3", "tcp://b.example:4"}, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if inv, err := Parse(code, testNow); err != nil || len(inv.Endpoints) != 4 {
		t.Fatalf("dedupe: %v %v", err, inv)
	}

	// 長い名前は 64 文字で切る
	code, err = Create(id, strings.Repeat("あ", 100), nil, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if inv, err := Parse(code, testNow); err != nil || inv.Name != strings.Repeat("あ", protocol.MaxNameRunes) {
		t.Fatalf("long name: %v", err)
	}

	bad := []struct {
		name string
		id   *identity.Identity
		node string
		eps  []string
		ttl  time.Duration
		now  time.Time
	}{
		{"nil identity", nil, "n", nil, 0, testNow},
		{"empty name", id, "", nil, 0, testNow},
		{"control-only name", id, "\x00\u202e\u200b \t", nil, 0, testNow},
		{"ttl too long", id, "n", nil, MaxTTL + time.Second, testNow},
		{"ttl negative", id, "n", nil, -time.Hour, testNow},
		{"ttl too short", id, "n", nil, time.Second, testNow},
		{"bad endpoint", id, "n", []string{"http://example.com:80"}, 0, testNow},
		{"too many endpoints", id, "n", []string{"udp://a.example:1", "udp://a.example:2", "udp://a.example:3", "udp://a.example:4", "udp://a.example:5"}, 0, testNow},
		{"clock before 1970", id, "n", nil, 0, time.Unix(-10, 0)},
	}
	for _, tc := range bad {
		if code, err := Create(tc.id, tc.node, tc.eps, tc.ttl, tc.now); err == nil {
			t.Errorf("%s: accepted: %s", tc.name, code)
		}
	}

	// 鍵とノード ID が食い違う Identity では作らない
	broken := *id
	broken.NodeID = testIdentity(t, 3).NodeID
	if _, err := Create(&broken, "n", nil, 0, testNow); err == nil {
		t.Error("mismatched identity accepted")
	}
	broken = *id
	broken.EdPub = testIdentity(t, 3).EdPub
	broken.NodeID = identity.NodeIDFromEdPub(broken.EdPub)
	if _, err := Create(&broken, "n", nil, 0, testNow); err == nil {
		t.Error("identity with foreign public key accepted")
	}
}

func TestParseStructure(t *testing.T) {
	id := testIdentity(t, 4)
	code, err := Create(id, "n", nil, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	p, s := splitCode(t, code)

	tests := []struct {
		name string
		code string
	}{
		{"empty", ""},
		{"prefix only", Prefix},
		{"no prefix", p + "." + s},
		{"other version prefix", "aurora2." + p + "." + s},
		{"upper prefix", "AURORA1." + p + "." + s},
		{"two parts", Prefix + p},
		{"four parts", code + "." + s},
		{"empty payload", Prefix + "." + s},
		{"empty signature", Prefix + p + "."},
		{"padding", Prefix + p + "==." + s},
		{"std base64 chars", Prefix + strings.ReplaceAll(strings.ReplaceAll(p, "-", "+"), "_", "/") + "." + s + "+/"},
		{"newline inside payload", Prefix + p[:10] + "\n" + p[10:] + "." + s},
		{"space inside", Prefix + p[:10] + " " + p[10:] + "." + s},
		{"short signature", Prefix + p + "." + s[:len(s)-4]},
		{"long signature", Prefix + p + "." + s + "AAAA"},
		{"too long", code + strings.Repeat("A", MaxCodeLen)},
		{"too long whitespace", code + strings.Repeat(" ", MaxCodeLen)},
		{"nul", code + "\x00"},
		{"non-ascii", Prefix + p + "." + s + "あ"},
		{"payload not json", signRaw(t, id, []byte("hello"))},
		{"payload json array", signRaw(t, id, []byte(`[1,2,3]`))},
		{"payload json null", signRaw(t, id, []byte(`null`))},
		{"payload empty object", signRaw(t, id, []byte(`{}`))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { expectInvalid(t, tc.code, testNow, "") })
	}

	// 署名の最後の文字の使われないビット（最下位）を変えた、正規でない base64 も誤り
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	idx := strings.IndexByte(alphabet, s[len(s)-1])
	nonCanon := s[:len(s)-1] + string(alphabet[idx^1])
	dec, err := base64.RawURLEncoding.DecodeString(nonCanon)
	orig, _ := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !bytes.Equal(dec, orig) {
		t.Fatalf("test setup: non-canonical signature does not decode to the same bytes")
	}
	expectInvalid(t, Prefix+p+"."+nonCanon, testNow, "")
}

func TestParseTampering(t *testing.T) {
	a := testIdentity(t, 5)
	b := testIdentity(t, 6)
	code, err := Create(a, "Node A", []string{"udp://203.0.113.5:51820"}, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	pa, sa := splitCode(t, code)
	payload, err := base64.RawURLEncoding.DecodeString(pa)
	if err != nil {
		t.Fatal(err)
	}
	codeB, err := Create(b, "Node B", nil, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	pb, sb := splitCode(t, codeB)

	// 中身の各項目を変えて署名し直さない → 署名違い
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	changes := map[string]any{
		"v":       2,
		"name":    "Evil",
		"node_id": b.NodeID,
		"ed":      identity.EncodeKey(b.EdPub),
		"wg":      identity.EncodeKey(b.WGPub[:]),
		"ep":      []string{"udp://198.51.100.66:51820"},
		"iat":     testNow.Unix() - 1,
		"exp":     testNow.Add(MaxTTL).Unix(),
	}
	for k, v := range changes {
		t.Run("field "+k, func(t *testing.T) {
			mm := map[string]any{}
			for kk, vv := range m {
				mm[kk] = vv
			}
			mm[k] = v
			raw, _ := json.Marshal(mm)
			expectInvalid(t, Prefix+base64.RawURLEncoding.EncodeToString(raw)+"."+sa, testNow, "")
		})
	}

	t.Run("signature swap", func(t *testing.T) {
		expectInvalid(t, Prefix+pa+"."+sb, testNow, "signature")
		expectInvalid(t, Prefix+pb+"."+sa, testNow, "signature")
	})
	t.Run("bit flip in signature", func(t *testing.T) {
		sig, _ := base64.RawURLEncoding.DecodeString(sa)
		for _, i := range []int{0, 31, 32, 63} {
			s2 := bytes.Clone(sig)
			s2[i] ^= 1
			expectInvalid(t, Prefix+pa+"."+base64.RawURLEncoding.EncodeToString(s2), testNow, "")
		}
	})
	t.Run("bit flip in payload", func(t *testing.T) {
		for i := 0; i < len(payload); i += 7 {
			p2 := bytes.Clone(payload)
			p2[i] ^= 0x20
			expectInvalid(t, Prefix+base64.RawURLEncoding.EncodeToString(p2)+"."+sa, testNow, "")
		}
	})
	t.Run("signature over other context", func(t *testing.T) {
		sig := ed25519.Sign(a.EdPriv, []byte(pa)) // 前置きなし
		expectInvalid(t, Prefix+pa+"."+base64.RawURLEncoding.EncodeToString(sig), testNow, "signature")
		sig = ed25519.Sign(a.EdPriv, payload) // JSON そのもの
		expectInvalid(t, Prefix+pa+"."+base64.RawURLEncoding.EncodeToString(sig), testNow, "signature")
	})
	t.Run("other node's key, signed by a", func(t *testing.T) {
		mm := payloadOf(a)
		mm["ed"] = identity.EncodeKey(b.EdPub)
		mm["node_id"] = b.NodeID
		expectInvalid(t, signMap(t, a, mm), testNow, "signature")
	})
	t.Run("other node's id with own key", func(t *testing.T) {
		mm := payloadOf(a)
		mm["node_id"] = b.NodeID
		expectInvalid(t, signMap(t, a, mm), testNow, "node id")
	})
	t.Run("other node's wg key is allowed only if signed", func(t *testing.T) {
		// 署名した本人が別の WireGuard 鍵を載せるのは本人の自由（トンネルの所で一致を確かめる）
		mm := payloadOf(a)
		mm["wg"] = identity.EncodeKey(b.WGPub[:])
		if _, err := Parse(signMap(t, a, mm), testNow); err != nil {
			t.Fatal(err)
		}
	})
}

// TestParseFields は正しく署名された（＝署名では弾けない）中身の各項目の検査を確かめる。
func TestParseFields(t *testing.T) {
	a := testIdentity(t, 7)
	b := testIdentity(t, 8)
	now := testNow.Unix()
	with := func(k string, v any) map[string]any {
		m := payloadOf(a)
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	if _, err := Parse(signMap(t, a, payloadOf(a)), testNow); err != nil {
		t.Fatalf("base payload invalid: %v", err)
	}

	tests := []struct {
		name string
		m    map[string]any
		want string
	}{
		{"version 2", with("v", 2), "version"},
		{"version 0", with("v", 0), "version"},
		{"version missing", with("v", nil), "version"},
		{"version string", with("v", "1"), "json"},
		{"unknown field", func() map[string]any { m := payloadOf(a); m["admin"] = true; return m }(), "json"},
		{"name empty", with("name", ""), "name"},
		{"name controls only", with("name", "\u202e\u2066\x01\x7f\u200b"), "name"},
		{"name missing", with("name", nil), "name"},
		{"name number", with("name", 5), "json"},
		{"node id missing", with("node_id", nil), "node id"},
		{"node id upper", with("node_id", strings.ToUpper(a.NodeID)), "node id"},
		{"node id other", with("node_id", b.NodeID), "node id"},
		{"ed missing", with("ed", nil), "ed25519"},
		{"ed 31 bytes", with("ed", identity.EncodeKey(a.EdPub[:31])), "ed25519"},
		{"ed 33 bytes", with("ed", identity.EncodeKey(append(bytes.Clone(a.EdPub), 0))), "ed25519"},
		{"ed url alphabet", with("ed", "-"+identity.EncodeKey(a.EdPub)[1:]), "ed25519"},
		{"ed no padding", with("ed", base64.RawStdEncoding.EncodeToString(a.EdPub)), "ed25519"},
		{"wg missing", with("wg", nil), "wireguard"},
		{"wg 31 bytes", with("wg", identity.EncodeKey(a.WGPub[:31])), "wireguard"},
		{"wg 33 bytes", with("wg", identity.EncodeKey(append(a.WGPub[:], 1))), "wireguard"},
		{"wg zero", with("wg", identity.EncodeKey(make([]byte, 32))), "zero"},
		{"wg not base64", with("wg", "!!!!"), "wireguard"},
		{"wg newline", with("wg", identity.EncodeKey(a.WGPub[:])[:20]+"\n"+identity.EncodeKey(a.WGPub[:])[20:]), "wireguard"},
		{"endpoints 5", with("ep", []string{"udp://a.example:1", "udp://a.example:2", "udp://a.example:3", "udp://a.example:4", "udp://a.example:5"}), "too many"},
		{"endpoint bad scheme", with("ep", []string{"http://203.0.113.5:80"}), "scheme"},
		{"endpoint path", with("ep", []string{"tcp://203.0.113.5:7443/x"}), ""},
		{"endpoint duplicate", with("ep", []string{"udp://a.example:1", "udp://a.example:1"}), "duplicate"},
		{"endpoint empty string", with("ep", []string{""}), ""},
		{"endpoint unspecified", with("ep", []string{"udp://0.0.0.0:51820"}), "unicast"},
		{"endpoints object", with("ep", map[string]string{"a": "b"}), "json"},
		{"iat missing", with("iat", nil), "timestamps"},
		{"iat negative", with("iat", -1), "timestamps"},
		{"iat future 6m", with("iat", now+6*60), "future"},
		{"iat far future", with("iat", int64(1)<<62), "future"},
		{"exp missing", with("exp", nil), "timestamps"},
		{"exp past", with("exp", now-1), "expired"},
		{"exp now", with("exp", now), "expired"},
		{"exp before iat", func() map[string]any { m := with("iat", now+240); m["exp"] = now + 120; return m }(), "period"},
		{"ttl over max", with("exp", now+int64(MaxTTL/time.Second)+1), "period"},
		{"old iat long ttl", func() map[string]any { m := with("iat", now-int64(MaxTTL/time.Second)); m["exp"] = now + 60; return m }(), "period"},
		{"exp max int", with("exp", int64(1<<63-1)), "period"},
		{"iat float", with("iat", 1.5), "json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { expectInvalid(t, signMap(t, a, tc.m), testNow, tc.want) })
	}

	t.Run("trailing data", func(t *testing.T) {
		raw, _ := json.Marshal(payloadOf(a))
		expectInvalid(t, signRaw(t, a, append(bytes.Clone(raw), []byte(` {}`)...)), testNow, "trailing")
		expectInvalid(t, signRaw(t, a, append(bytes.Clone(raw), []byte(`x`)...)), testNow, "trailing")
		// 末尾の空白だけなら JSON として同じなので通す
		if _, err := Parse(signRaw(t, a, append(bytes.Clone(raw), ' ', '\n')), testNow); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("iat within skew", func(t *testing.T) {
		if _, err := Parse(signMap(t, a, with("iat", now+5*60)), testNow); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ttl exactly max", func(t *testing.T) {
		if _, err := Parse(signMap(t, a, with("exp", now+int64(MaxTTL/time.Second))), testNow); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("name sanitized", func(t *testing.T) {
		inv, err := Parse(signMap(t, a, with("name", "\u202eevil\u202c <b>x</b>\nname\x00")), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Name != "evil <b>x</b> name" {
			t.Fatalf("name %q", inv.Name)
		}
	})
	t.Run("null endpoints", func(t *testing.T) {
		inv, err := Parse(signMap(t, a, with("ep", nil)), testNow)
		if err != nil || inv.Endpoints == nil || len(inv.Endpoints) != 0 {
			t.Fatalf("%v %#v", err, inv)
		}
	})
}

func TestValidateEndpoint(t *testing.T) {
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61) // 253
	good := []string{
		"udp://203.0.113.5:51820",
		"tcp://203.0.113.5:7443",
		"udp://100.124.167.100:51820",
		"udp://192.168.1.10:1",
		"tcp://[2001:db8::1]:7443",
		"udp://[::ffff:203.0.113.5]:65535",
		"tcp://example.com:7443",
		"tcp://Node-A.Example.COM:7443",
		"udp://aurora-edge-b:51820",
		"udp://a:1",
		"udp://xn--r8jz45g.jp:443",
		"udp://1a.example:1",
		"udp://" + long + ":1",
		"udp://127.0.0.1:51820",
		"udp://[::1]:51820",
		"udp://localhost:51820",
		"wss://atomosidea-id.tail1234.ts.net/aurora-link/v1/tunnel",
		"wss://example.com:8443/a",
		"wss://203.0.113.5/x/y_z~1.2-3",
		"wss://[2001:db8::1]/t",
		"wss://[2001:db8::1]:9443/t",
	}
	for _, ep := range good {
		if err := ValidateEndpoint(ep); err != nil {
			t.Errorf("ValidateEndpoint(%q): %v", ep, err)
		}
	}
	bad := []string{
		"",
		"wss://host",
		"wss://host/",
		"wss:///a",
		"wss://host/a/",
		"wss://host/a//b",
		"wss://host/../a",
		"wss://host/a?b",
		"wss://host/a#b",
		"wss://u@host/a",
		"wss://host:0/a",
		"wss://2001:db8::1/a",
		"wss://host/%2e",
		"wss://0.0.0.0/a",
		"wss://host/" + strings.Repeat("a", 129),
		"ws://host/a",
		"203.0.113.5:51820",
		"http://203.0.113.5:80",
		"https://example.com:443",
		"UDP://203.0.113.5:51820",
		"udp:/203.0.113.5:51820",
		"udp:203.0.113.5:51820",
		"udp://",
		"udp://:51820",
		"udp://203.0.113.5",
		"udp://203.0.113.5:",
		"udp://203.0.113.5:0",
		"udp://203.0.113.5:65536",
		"udp://203.0.113.5:99999",
		"udp://203.0.113.5:123456",
		"udp://203.0.113.5:080",
		"udp://203.0.113.5:-1",
		"udp://203.0.113.5:+80",
		"udp://203.0.113.5:80a",
		"udp://203.0.113.5:8 0",
		"udp://203.0.113.5:0x50",
		"udp://user@203.0.113.5:51820",
		"udp://user:pass@example.com:51820",
		"udp://203.0.113.5:51820/",
		"udp://203.0.113.5:51820/path",
		"udp://203.0.113.5:51820?x=1",
		"udp://203.0.113.5:51820#f",
		"udp://203.0.113.5:51820\n",
		"udp://203.0.113.5:51820 ",
		" udp://203.0.113.5:51820",
		"udp://exa%6dple.com:1",
		"udp://example.com\\@evil:1",
		"udp://[fe80::1%25eth0]:51820",
		"udp://[fe80::1%eth0]:51820",
		"udp://2001:db8::1:51820",
		"udp://::1:51820",
		"udp://[2001:db8::1]",
		"udp://[2001:db8::1]:",
		"udp://[2001:db8::1]51820",
		"udp://[2001:db8::1:51820",
		"udp://[203.0.113.5]:51820",
		"udp://[example.com]:51820",
		"udp://[]:1",
		"udp://0.0.0.0:51820",
		"udp://[::]:51820",
		"udp://[::ffff:0.0.0.0]:51820",
		"udp://224.0.0.1:51820",
		"udp://239.255.255.250:1900",
		"udp://255.255.255.255:51820",
		"udp://[ff02::1]:51820",
		"udp://[::ffff:224.0.0.1]:1",
		"udp://127.1:51820",
		"udp://0x7f.0.0.1:51820",
		"udp://1.0x1:51820",
		"udp://2130706433:51820",
		"udp://01.2.3.4:51820",
		"udp://999.1.1.1:51820",
		"udp://1.2.3:51820",
		"udp://1.2.3.4.5:51820",
		"udp://example.123:1",
		"udp://-example.com:1",
		"udp://example-.com:1",
		"udp://example..com:1",
		"udp://.example.com:1",
		"udp://example.com.:1",
		"udp://exa_mple.com:1",
		"udp://exa mple.com:1",
		"udp://例え.jp:1",
		"udp://example.com\x00:1",
		"udp://" + strings.Repeat("a", 64) + ".com:1",
		"udp://" + long + "e:1",
		"udp://" + strings.Repeat("a", 300) + ":1",
		"tcp://example.com:7443:7443",
	}
	for _, ep := range bad {
		err := ValidateEndpoint(ep)
		if err == nil {
			t.Errorf("ValidateEndpoint(%q) accepted", ep)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("ValidateEndpoint(%q): error does not wrap ErrInvalid: %v", ep, err)
		}
	}
}

func FuzzInviteParse(f *testing.F) {
	a := testIdentity(f, 9)
	code, err := Create(a, "Fuzz Node", []string{"udp://203.0.113.5:51820", "tcp://[2001:db8::1]:7443", "tcp://fuzz.example:7443"}, 0, testNow)
	if err != nil {
		f.Fatal(err)
	}
	p, s := splitCode(f, code)
	f.Add(code)
	f.Add(Prefix + p + "." + s + "." + s)
	f.Add(Prefix + p)
	f.Add("aurora1..")
	f.Add("")
	f.Add(signMap(f, a, map[string]any{"v": 1, "name": "x"}))
	f.Add(signRaw(f, a, []byte(`{"v":1,"name":"\u202ex","node_id":"`+a.NodeID+`","ed":"`+identity.EncodeKey(a.EdPub)+`","wg":"AAAA","ep":null,"iat":1,"exp":2}`)))
	f.Fuzz(func(t *testing.T, code string) {
		inv, err := Parse(code, testNow)
		if err != nil {
			if inv != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("bad error result: %v", err)
			}
			return
		}
		// 通ったものは全項目が正しい形
		if !identity.ValidNodeID(inv.NodeID) || inv.Version != Version {
			t.Fatalf("bad invite: %+v", inv)
		}
		ed, wg, err := inv.PublicKeys()
		if err != nil || identity.NodeIDFromEdPub(ed) != inv.NodeID || wg == [32]byte{} {
			t.Fatalf("bad keys: %v", err)
		}
		if inv.Name == "" || inv.Name != protocol.SanitizeText(inv.Name, protocol.MaxNameRunes, false) {
			t.Fatalf("bad name %q", inv.Name)
		}
		if len(inv.Endpoints) > MaxEndpoints {
			t.Fatal("too many endpoints")
		}
		for _, ep := range inv.Endpoints {
			if ValidateEndpoint(ep) != nil {
				t.Fatalf("bad endpoint %q", ep)
			}
		}
		if inv.ExpiresAt <= testNow.Unix() || inv.IssuedAt > testNow.Unix()+300 || inv.ExpiresAt-inv.IssuedAt > int64(MaxTTL/time.Second) {
			t.Fatalf("bad times %d %d", inv.IssuedAt, inv.ExpiresAt)
		}
	})
}

func FuzzValidateEndpoint(f *testing.F) {
	for _, s := range []string{"udp://203.0.113.5:51820", "tcp://[2001:db8::1]:7443", "tcp://example.com:7443", "udp://127.1:1", "udp://[fe80::1%eth0]:1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ep string) {
		if ValidateEndpoint(ep) != nil {
			return
		}
		if len(ep) > MaxEndpointLen || !(strings.HasPrefix(ep, "udp://") || strings.HasPrefix(ep, "tcp://")) {
			t.Fatalf("accepted %q", ep)
		}
		for i := 0; i < len(ep); i++ {
			c := ep[i]
			if c <= ' ' || c >= 0x7f || strings.IndexByte("/?#@%\\", c) >= 0 && i >= len("udp://") {
				t.Fatalf("accepted %q with byte %q", ep, c)
			}
		}
	})
}

// FuzzInviteSignedPayload は正しく署名した任意の中身を読ませ、署名の後ろの検査（項目の形・期限）を揺さぶる。
func FuzzInviteSignedPayload(f *testing.F) {
	a := testIdentity(f, 10)
	base, err := json.Marshal(payloadOf(a))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(base)
	f.Add([]byte(`{"v":1}`))
	f.Add([]byte(`{"v":1,"name":"x","node_id":"` + a.NodeID + `","ed":"` + identity.EncodeKey(a.EdPub) + `","wg":"` + identity.EncodeKey(a.WGPub[:]) + `","ep":["udp://[::1]:1","tcp://a.b:2"],"iat":1797508800,"exp":1797512400}`))
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > MaxCodeLen {
			return
		}
		code := signRaw(t, a, payload)
		inv, err := Parse(code, testNow)
		if err != nil {
			if inv != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("bad error result: %v", err)
			}
			return
		}
		if inv.NodeID != a.NodeID || inv.EdPub != identity.EncodeKey(a.EdPub) || inv.Version != Version {
			t.Fatalf("accepted foreign identity: %+v", inv)
		}
		if inv.Name == "" || len(inv.Endpoints) > MaxEndpoints {
			t.Fatalf("bad invite: %+v", inv)
		}
		for _, ep := range inv.Endpoints {
			if ValidateEndpoint(ep) != nil {
				t.Fatalf("bad endpoint %q", ep)
			}
		}
		if inv.ExpiresAt <= testNow.Unix() || inv.IssuedAt <= 0 || inv.IssuedAt > testNow.Unix()+300 ||
			inv.ExpiresAt <= inv.IssuedAt || inv.ExpiresAt-inv.IssuedAt > int64(MaxTTL/time.Second) {
			t.Fatalf("bad times %d %d", inv.IssuedAt, inv.ExpiresAt)
		}
	})
}
