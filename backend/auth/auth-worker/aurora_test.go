package main

// 共通ログイン（Docs/AuroraLogin.md）の安全に関わる部分のテスト：署名・確かめ・期限・宛先・管理者の除外・
// 1 回だけ使えること・回数の上限。Redis を使うテストは AURORA_TEST_REDIS（例 127.0.0.1:16379）があるときだけ動く。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	testHome = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testSelf = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testEvil = "cccccccccccccccccccccccccccccccc"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func testAssertion(pub ed25519.PublicKey, rid string, now time.Time) auroraAssertion {
	return auroraAssertion{
		Iss: testHome, Aud: testSelf, Kid: kidOf(pub), Rid: rid, Gid: uuid.NewString(), Sub: uuid.NewString(),
		Name: "たろう", Iat: now.Unix(), Exp: now.Add(2 * time.Minute).Unix(), Jti: uuid.NewString(),
	}
}

// signRaw は任意の中身に署名する（signAssertion を通さない、壊れた証明を作るため）。
func signRaw(priv ed25519.PrivateKey, payload []byte) string {
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(priv, []byte(assertionSignContext+p))
	return assertionPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAssertionSignAndVerify(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Now()
	rid := uuid.NewString()
	a := testAssertion(pub, rid, now)
	tok, err := signAssertion(priv, a)
	if err != nil {
		t.Fatal(err)
	}
	want := assertionExpect{Iss: testHome, Aud: testSelf, Rid: rid, Kid: kidOf(pub)}
	got, err := verifyAssertion(tok, pub, want, now)
	if err != nil {
		t.Fatalf("valid assertion rejected: %v", err)
	}
	if got.Sub != a.Sub || got.Gid != a.Gid || got.Adm == nil || *got.Adm {
		t.Fatalf("bad decoded assertion: %+v", got)
	}

	// 宛先・出どころ・要求・鍵の指紋が違えば断る
	for name, w := range map[string]assertionExpect{
		"audience (another server)": {Iss: testHome, Aud: testEvil, Rid: rid, Kid: kidOf(pub)},
		"issuer":                    {Iss: testEvil, Aud: testSelf, Rid: rid, Kid: kidOf(pub)},
		"request id":                {Iss: testHome, Aud: testSelf, Rid: uuid.NewString(), Kid: kidOf(pub)},
	} {
		if _, err := verifyAssertion(tok, pub, w, now); err == nil {
			t.Errorf("%s mismatch accepted", name)
		}
	}

	// 別の鍵（控えと違う鍵）で署名したもの
	pub2, priv2 := testKey(t)
	a2 := testAssertion(pub2, rid, now)
	tok2, _ := signAssertion(priv2, a2)
	if _, err := verifyAssertion(tok2, pub, want, now); err != errAssertionKid {
		t.Errorf("assertion from a changed key: got %v, want errAssertionKid", err)
	}
	// 指紋だけ控えのものを名乗っても、署名が合わない
	a2.Kid = kidOf(pub)
	tok3, _ := signAssertion(priv2, a2)
	if _, err := verifyAssertion(tok3, pub, want, now); err == nil {
		t.Error("assertion signed by another key but claiming the pinned kid accepted")
	}
}

func TestAssertionTamperAndFormat(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Now()
	rid := uuid.NewString()
	want := assertionExpect{Iss: testHome, Aud: testSelf, Rid: rid, Kid: kidOf(pub)}
	tok, _ := signAssertion(priv, testAssertion(pub, rid, now))

	// 中身を 1 文字変える
	body := tok[len(assertionPrefix):strings.LastIndex(tok, ".")]
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	tampered := bytes.Replace(raw, []byte(testSelf), []byte(testEvil), 1)
	bad := assertionPrefix + base64.RawURLEncoding.EncodeToString(tampered) + tok[strings.LastIndex(tok, "."):]
	if _, err := verifyAssertion(bad, pub, assertionExpect{Iss: testHome, Aud: testEvil, Rid: rid, Kid: kidOf(pub)}, now); err == nil {
		t.Error("tampered assertion accepted")
	}
	// 招待など、別の文脈の署名は使えない
	p := base64.RawURLEncoding.EncodeToString(raw)
	sig := ed25519.Sign(priv, []byte("aurora-link/invite/v1\n"+p))
	other := assertionPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	if _, err := verifyAssertion(other, pub, want, now); err == nil {
		t.Error("signature with another context accepted")
	}
	for _, s := range []string{"", "auroralogin1.", "auroralogin2." + p + ".x", tok + ".x", strings.Repeat("a", 3000)} {
		if _, err := verifyAssertion(s, pub, want, now); err == nil {
			t.Errorf("malformed %q accepted", s[:min(len(s), 20)])
		}
	}
	// 知らない項目・後ろのごみ
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["extra"] = 1
	withExtra, _ := json.Marshal(m)
	if _, err := verifyAssertion(signRaw(priv, withExtra), pub, want, now); err == nil {
		t.Error("unknown field accepted")
	}
	if _, err := verifyAssertion(signRaw(priv, append(append([]byte{}, raw...), []byte(" {}")...)), pub, want, now); err == nil {
		t.Error("trailing data accepted")
	}
}

func TestAssertionExpiry(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Now()
	rid := uuid.NewString()
	want := assertionExpect{Iss: testHome, Aud: testSelf, Rid: rid, Kid: kidOf(pub)}
	cases := map[string]struct {
		iat, exp time.Duration
		at       time.Duration // 確かめる時刻（now から）
		ok       bool
	}{
		"fresh":                  {0, 2 * time.Minute, 0, true},
		"just before expiry":     {0, 2 * time.Minute, 2 * time.Minute, true},
		"expired":                {0, 2 * time.Minute, 2*time.Minute + 2*assertionSkew, false},
		"issued in the future":   {5 * time.Minute, 7 * time.Minute, 0, false},
		"too long a lifetime":    {0, assertionMaxLife + time.Minute, 0, false},
		"exp before iat":         {0, -time.Second, 0, false},
		"long ago, long expired": {-time.Hour, -time.Hour + time.Minute, 0, false},
	}
	for name, tc := range cases {
		a := testAssertion(pub, rid, now)
		a.Iat, a.Exp = now.Add(tc.iat).Unix(), now.Add(tc.exp).Unix()
		tok, _ := signAssertion(priv, a)
		_, err := verifyAssertion(tok, pub, want, now.Add(tc.at))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestAssertionAdminExcluded(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Now()
	rid := uuid.NewString()
	want := assertionExpect{Iss: testHome, Aud: testSelf, Rid: rid, Kid: kidOf(pub)}

	// signAssertion は管理者の印を必ず false にする
	a := testAssertion(pub, rid, now)
	tr := true
	a.Adm = &tr
	tok, _ := signAssertion(priv, a)
	if got, err := verifyAssertion(tok, pub, want, now); err != nil || *got.Adm {
		t.Fatalf("signAssertion did not force adm=false: %v", err)
	}
	// 鯖A がおかしく、adm を true にした・付けなかった証明は鯖B が断る
	base := testAssertion(pub, rid, now)
	base.V, base.Typ = 1, "aurora-login"
	for name, adm := range map[string]*bool{"adm true": &tr, "adm missing": nil} {
		base.Adm = adm
		payload, _ := json.Marshal(base)
		if adm == nil {
			var m map[string]any
			_ = json.Unmarshal(payload, &m)
			delete(m, "adm")
			payload, _ = json.Marshal(m)
		}
		if _, err := verifyAssertion(signRaw(priv, payload), pub, want, now); err != errAssertionAdmin {
			t.Errorf("%s: got %v, want errAssertionAdmin", name, err)
		}
	}

	// 鯖A：管理者・active でない人には証明を出さない
	if homeEligible(true, "active") != "admin" || homeEligible(false, "suspended") != "disabled" ||
		homeEligible(false, "pending") != "disabled" || homeEligible(false, "active") != "" {
		t.Error("homeEligible")
	}

	// 鯖B：ほかの鯖のアカウントの JWT は管理者にならず、home が入る
	jwtSecret = []byte(strings.Repeat("k", 32))
	s, _, _, err := generateAuroraJWT(uuid.New(), "たろう@鯖A", uuid.New(), now, testHome)
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(s, claims, func(*jwt.Token) (any, error) { return jwtSecret, nil }); err != nil {
		t.Fatal(err)
	}
	if claims["isAdmin"] != false || claims["home"] != testHome {
		t.Errorf("aurora jwt claims: isAdmin=%v home=%v", claims["isAdmin"], claims["home"])
	}
	if _, _, _, err := generateAuroraJWT(uuid.New(), "x", uuid.New(), now, ""); err == nil {
		t.Error("aurora jwt without home")
	}
}

func TestLoginCode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c, err := newLoginCode()
		if err != nil || len(c) != loginCodeLen {
			t.Fatalf("code %q %v", c, err)
		}
		for _, r := range c {
			if !strings.ContainsRune(loginCodeAlphabet, r) {
				t.Fatalf("bad rune in %q", c)
			}
		}
		seen[c] = true
	}
	if len(seen) < 199 {
		t.Error("codes repeat")
	}
	for in, want := range map[string]string{
		"KDPF-7QXM": "KDPF7QXM",
		"kdpf 7qxm": "KDPF7QXM",
		"ＫＤＰＦ－７ＱＸＭ": "KDPF7QXM",
		"KDPFー7QXM": "KDPF7QXM",
	} {
		if got, ok := normalizeLoginCode(in); !ok || got != want {
			t.Errorf("normalize %q = %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "KDPF7QX", "KDPF7QXMA", "KDPF7QX0", "KDPF7QXI", "KDPF7QXé"} {
		if _, ok := normalizeLoginCode(in); ok {
			t.Errorf("normalize %q accepted", in)
		}
	}
	if loginCodeHash("KDPF7QXM") == loginCodeHash("KDPF7QXN") || len(loginCodeHash("A")) != 64 {
		t.Error("code hash")
	}
	if formatLoginCode("KDPF7QXM") != "KDPF-7QXM" {
		t.Error("format")
	}
}

func TestDisplayNameAndIDs(t *testing.T) {
	if got := auroraDisplayName("たろう\u202e", "鯖@A"); got != "たろう@鯖A" {
		t.Errorf("display name %q", got)
	}
	// 名前の側の「@」「＠」も消す（区切りは 1 つだけ）
	if got := auroraDisplayName("a@b＠c", "鯖＠A"); got != "abc@鯖A" {
		t.Errorf("at sign in name: %q", got)
	}
	if got := auroraDisplayName("@＠", "@"); got != "user@aurora" {
		t.Errorf("only at signs: %q", got)
	}
	if got := auroraDisplayName("", ""); got != "user@aurora" {
		t.Errorf("empty display name %q", got)
	}
	if got := auroraDisplayName(strings.Repeat("あ", 50), strings.Repeat("い", 50)); len([]rune(got)) != displayUserNameRunes+1+displayHomeNameRunes {
		t.Errorf("long display name %d runes", len([]rune(got)))
	}
	if _, err := auroraProviderID("bad", uuid.NewString()); err == nil {
		t.Error("bad home accepted")
	}
	if id, err := auroraProviderID(testHome, "00000000-0000-0000-0000-000000000001"); err != nil || id != testHome+":00000000-0000-0000-0000-000000000001" {
		t.Errorf("provider id %q %v", id, err)
	}
	if usernameProblem("taro@鯖A") == "" || usernameProblem("taro＠a") == "" {
		t.Error("'@' accepted in a local display name")
	}
	if cleanOrigin("https://a.example:8443") != "https://a.example:8443" || cleanOrigin("javascript:alert(1)") != "" ||
		cleanOrigin("https://u:p@a.example") != "" || cleanOrigin("https://a.example/x") != "" {
		t.Error("cleanOrigin")
	}
	if _, err := parseSigningSeed("xyz"); err == nil {
		t.Error("bad seed accepted")
	}
	k, err := parseSigningSeed(strings.Repeat("ab", 32))
	if err != nil || len(kidOf(k.Public().(ed25519.PublicKey))) != 16 {
		t.Error("seed")
	}
}

// TestPeerListenerAuth：鯖どうし用の待ち受けは core の鍵と相手の印が無ければ答えない。
func TestPeerListenerAuth(t *testing.T) {
	_, priv := testKey(t)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), signKey: priv, codeTTL: 10 * time.Minute}
	h := peerHandler(peerLoginKey)
	for name, tc := range map[string]struct {
		key, peer string
		want      int
	}{
		"no key":    {"", testSelf, http.StatusUnauthorized},
		"wrong key": {strings.Repeat("t", 40), testSelf, http.StatusUnauthorized},
		"no peer":   {strings.Repeat("s", 40), "", http.StatusBadRequest},
		"bad peer":  {strings.Repeat("s", 40), "ZZZ", http.StatusBadRequest},
		"ok":        {strings.Repeat("s", 40), testSelf, http.StatusOK},
	} {
		r := httptest.NewRequest(http.MethodGet, "/aurora/v1/peer/login/key", nil)
		if tc.key != "" {
			r.Header.Set("X-Aurora-Auth-Key", tc.key)
		}
		if tc.peer != "" {
			r.Header.Set("X-Aurora-Peer", tc.peer)
		}
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
	// 鍵の無い鯖はホーム鯖になれない
	aurora.signKey = nil
	r := httptest.NewRequest(http.MethodGet, "/aurora/v1/peer/login/key", nil)
	r.Header.Set("X-Aurora-Auth-Key", strings.Repeat("s", 40))
	r.Header.Set("X-Aurora-Peer", testSelf)
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("non-home server answered %d", w.Code)
	}
}

// testRedis は AURORA_TEST_REDIS の Redis を使う（無ければ飛ばす）。テストごとに DB 15 を空にする。
func testRedis(t *testing.T) context.Context {
	t.Helper()
	addr := os.Getenv("AURORA_TEST_REDIS")
	if addr == "" {
		t.Skip("AURORA_TEST_REDIS is not set")
	}
	redisClient = redis.NewClient(&redis.Options{Addr: addr, DB: 15})
	ctx := context.Background()
	if err := redisClient.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func peerCall(h http.HandlerFunc, method, path, peer string, body any) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	r := httptest.NewRequest(method, path, rd)
	r.Header.Set("X-Aurora-Auth-Key", aurora.authKey)
	r.Header.Set("X-Aurora-Peer", peer)
	if _, rid, ok := strings.Cut(path, "/requests/"); ok {
		r.SetPathValue("rid", rid)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// TestRequestOneTimeAndAudience：鯖A は許可した証明を 1 回だけ、その要求を送った相手にだけ渡す。
func TestRequestOneTimeAndAudience(t *testing.T) {
	ctx := testRedis(t)
	_, priv := testKey(t)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), signKey: priv, codeTTL: 10 * time.Minute,
		pendingHome: 50, pendingAll: 500}
	rid := uuid.NewString()
	code := "KDPF7QXM"
	req := map[string]any{"v": 1, "rid": rid, "code_hash": loginCodeHash(code), "exp": time.Now().Add(5 * time.Minute).Unix()}
	create := peerHandler(peerCreateRequest)
	get := peerHandler(peerGetRequest)
	if w := peerCall(create, "POST", "/aurora/v1/peer/login/requests", testSelf, req); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// 同じコードは別の要求に使えない（ぶつかり）
	req2 := map[string]any{"v": 1, "rid": uuid.NewString(), "code_hash": loginCodeHash(code), "exp": req["exp"]}
	if w := peerCall(create, "POST", "/aurora/v1/peer/login/requests", testEvil, req2); w.Code != http.StatusConflict {
		t.Errorf("same code twice: %d", w.Code)
	}
	// 許可の前は pending
	path := "/aurora/v1/peer/login/requests/" + rid
	if w := peerCall(get, "GET", path, testSelf, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "pending") {
		t.Fatalf("pending: %d %s", w.Code, w.Body)
	}
	// 許可した（approveHandler と同じく要求に証明を付ける）
	v, ok, err := loadAReq(ctx, testSelf, rid)
	if err != nil || !ok {
		t.Fatal("request not stored", err)
	}
	v.State, v.Assertion = "approved", "auroralogin1.x.y"
	if err := saveAReq(ctx, v); err != nil {
		t.Fatal(err)
	}
	// 決まったあとの 2 回目の許可・拒否は書けない（先に決まったほうが残る）
	v2 := v
	v2.State, v2.Assertion = "denied", ""
	if err := saveAReq(ctx, v2); !errors.Is(err, errAReqDecided) {
		t.Errorf("second decision: %v", err)
	}
	// ほかの鯖は同じ rid を聞いても見えない（宛先）
	if w := peerCall(get, "GET", path, testEvil, nil); w.Code != http.StatusNotFound {
		t.Errorf("other peer got %d", w.Code)
	}
	if w := peerCall(get, "GET", path, testSelf, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "auroralogin1.x.y") {
		t.Fatalf("approved: %d %s", w.Code, w.Body)
	}
	// 2 回目は無い
	if w := peerCall(get, "GET", path, testSelf, nil); w.Code != http.StatusNotFound {
		t.Errorf("assertion handed out twice: %d %s", w.Code, w.Body)
	}
	// 消えた（渡し終えた・取り消した）要求にも書けない（書き戻して生き返らせない）
	if err := saveAReq(ctx, v); !errors.Is(err, errAReqDecided) {
		t.Errorf("save after delete: %v", err)
	}
	// 鯖B 側：同じ証明（jti）は 1 回だけ
	jti := uuid.NewString()
	if ok, err := claimAssertionJTI(ctx, jti, time.Now().Add(time.Minute)); err != nil || !ok {
		t.Fatal("first use refused", err)
	}
	if ok, _ := claimAssertionJTI(ctx, jti, time.Now().Add(time.Minute)); ok {
		t.Error("assertion jti accepted twice")
	}
	// 形の悪い要求・長すぎる期限は断る
	for name, b := range map[string]map[string]any{
		"long exp":   {"v": 1, "rid": uuid.NewString(), "code_hash": loginCodeHash("AAAAAAAA"), "exp": time.Now().Add(time.Hour).Unix()},
		"past exp":   {"v": 1, "rid": uuid.NewString(), "code_hash": loginCodeHash("AAAAAAAB"), "exp": time.Now().Add(-time.Minute).Unix()},
		"bad rid":    {"v": 1, "rid": "x", "code_hash": loginCodeHash("AAAAAAAC"), "exp": req["exp"]},
		"extra":      {"v": 1, "rid": uuid.NewString(), "code_hash": loginCodeHash("AAAAAAAD"), "exp": req["exp"], "user": "x"},
		"no version": {"rid": uuid.NewString(), "code_hash": loginCodeHash("AAAAAAAE"), "exp": req["exp"]},
	} {
		if w := peerCall(create, "POST", "/aurora/v1/peer/login/requests", testSelf, b); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
}

// TestRateLimits：待ちの要求の数・コードの間違い・start の回数。
func TestRateLimits(t *testing.T) {
	ctx := testRedis(t)
	_, priv := testKey(t)
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), signKey: priv, codeTTL: 10 * time.Minute,
		pendingHome: 3, pendingAll: 5, codeFailUser: 5, codeFailSite: 8, startIP: 4, startHome: 5}
	create := peerHandler(peerCreateRequest)
	exp := time.Now().Add(5 * time.Minute).Unix()
	codes := 0
	send := func(peer string) int {
		codes++
		c := strings.Repeat("A", 7) + string(loginCodeAlphabet[codes])
		return peerCall(create, "POST", "/aurora/v1/peer/login/requests", peer,
			map[string]any{"v": 1, "rid": uuid.NewString(), "code_hash": loginCodeHash(c), "exp": exp}).Code
	}
	for i := 0; i < 3; i++ {
		if c := send(testSelf); c != http.StatusCreated {
			t.Fatalf("request %d: %d", i, c)
		}
	}
	if c := send(testSelf); c != http.StatusTooManyRequests {
		t.Errorf("4th pending from one peer: %d", c)
	}
	if c := send(testEvil); c != http.StatusCreated {
		t.Errorf("another peer: %d", c)
	}
	if c := send(testEvil); c != http.StatusCreated {
		t.Errorf("another peer 2: %d", c)
	}
	if c := send(testHome); c != http.StatusTooManyRequests {
		t.Errorf("total pending limit: %d", c)
	}

	// コードの間違い：本人ごと 5 回で止まり、ほかの人は止まらない。鯖全体で 8 回で全員止まる
	u1, u2 := uuid.New(), uuid.New()
	for i := 0; i < 5; i++ {
		if locked, _ := codeLockedOut(ctx, u1, "ip1"); locked {
			t.Fatalf("locked after %d failures", i)
		}
		recordCodeFailure(ctx, u1, "ip1")
	}
	if locked, _ := codeLockedOut(ctx, u1, "ip1"); !locked {
		t.Error("not locked after 5 failures")
	}
	if locked, _ := codeLockedOut(ctx, u2, "ip2"); locked {
		t.Error("another user locked")
	}
	for i := 0; i < 3; i++ {
		recordCodeFailure(ctx, u2, "ip2")
	}
	if locked, _ := codeLockedOut(ctx, uuid.New(), "ip3"); !locked {
		t.Error("site-wide limit not applied")
	}
	if ttl := redisClient.TTL(ctx, aCodeFailKey(u1.String())).Val(); ttl <= 0 || ttl > 15*time.Minute {
		t.Errorf("per-user lockout ttl %v", ttl)
	}

	// start：接続元ごとに 4 回、ホーム鯖ごとに 5 回
	now := time.Now()
	for i := 0; i < 4; i++ {
		if msg, err := startAllowed(ctx, "ip1", testHome, now); err != nil || msg != "" {
			t.Fatalf("start %d refused: %q %v", i, msg, err)
		}
	}
	if msg, _ := startAllowed(ctx, "ip1", testHome, now); msg == "" {
		t.Error("5th start from one IP allowed")
	}
	if msg, _ := startAllowed(ctx, "ip2", testHome, now); msg != "" {
		t.Errorf("another IP refused: %q", msg)
	}
	if msg, _ := startAllowed(ctx, "ip3", testHome, now); msg == "" {
		t.Error("per-home limit not applied (6th start)")
	}
}
