package main

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// RFC 6238 付録 B のテスト値（SHA-1、8 桁の下 6 桁）
func TestTOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, tc := range cases {
		if got := totpAt(secret, tc.unix/totpPeriod); got != tc.want {
			t.Errorf("T=%d: got %s want %s", tc.unix, got, tc.want)
		}
	}
}

func TestVerifyTOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	cur := now.Unix() / totpPeriod

	if _, ok := verifyTOTP(secret, totpAt(secret, cur), now, 0); !ok {
		t.Fatal("current code should pass")
	}
	if _, ok := verifyTOTP(secret, totpAt(secret, cur-1), now, 0); !ok {
		t.Fatal("previous step should pass (clock skew)")
	}
	if _, ok := verifyTOTP(secret, totpAt(secret, cur-2), now, 0); ok {
		t.Fatal("two steps old should fail")
	}
	// 使った枠以前は通らない
	if _, ok := verifyTOTP(secret, totpAt(secret, cur), now, cur); ok {
		t.Fatal("replayed step should fail")
	}
	// 空白・ハイフンは無視する
	code := totpAt(secret, cur)
	if _, ok := verifyTOTP(secret, code[:3]+" "+code[3:], now, 0); !ok {
		t.Fatal("code with space should pass")
	}
	if _, ok := verifyTOTP(secret, "12345", now, 0); ok {
		t.Fatal("short code should fail")
	}
}

func TestMFASecretEncryption(t *testing.T) {
	t.Setenv("MFA_ENCRYPTION_KEY", strings.Repeat("k", 40))
	u1, u2 := uuid.New(), uuid.New()
	secret := []byte("abcdefghijklmnopqrst")
	enc, err := encryptMFASecret(u1, secret)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decryptMFASecret(u1, enc)
	if err != nil || string(got) != string(secret) {
		t.Fatalf("roundtrip failed: %v", err)
	}
	if _, err := decryptMFASecret(u2, enc); err == nil {
		t.Fatal("decrypt with another user id must fail")
	}
	t.Setenv("MFA_ENCRYPTION_KEY", strings.Repeat("x", 40))
	if _, err := decryptMFASecret(u1, enc); err == nil {
		t.Fatal("decrypt with another key must fail")
	}
	t.Setenv("MFA_ENCRYPTION_KEY", "short")
	if mfaAvailable() {
		t.Fatal("short key must disable MFA")
	}
}

func TestTOTPURI(t *testing.T) {
	uri := totpURI([]byte("12345678901234567890"), "a b@example.com")
	if !strings.HasPrefix(uri, "otpauth://totp/Atomosidea:a%20b@example.com?") {
		t.Fatalf("unexpected uri: %s", uri)
	}
	if !strings.Contains(uri, "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ") || !strings.Contains(uri, "issuer=Atomosidea") {
		t.Fatalf("unexpected uri: %s", uri)
	}
}

func TestRecoveryCodes(t *testing.T) {
	u := uuid.New()
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c, err := newRecoveryCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != 11 || c[5] != '-' {
			t.Fatalf("bad format %q", c)
		}
		for _, r := range strings.ReplaceAll(c, "-", "") {
			if !strings.ContainsRune(recoveryAlphabet, r) {
				t.Fatalf("bad char in %q", c)
			}
		}
		if seen[c] {
			t.Fatalf("duplicate %q", c)
		}
		seen[c] = true
	}
	code := "abcde-fghjk"
	h := recoveryCodeHash(u, code)
	if string(h) != string(recoveryCodeHash(u, " ABCDE FGHJK ")) {
		t.Fatal("hash should ignore case, spaces and hyphens")
	}
	if string(h) == string(recoveryCodeHash(uuid.New(), code)) {
		t.Fatal("hash must depend on user id")
	}
}

func TestSplitRefreshToken(t *testing.T) {
	id := uuid.New()
	secret := strings.Repeat("A", 43)
	got, s, ok := splitRefreshToken(id.String() + "." + secret)
	if !ok || got != id || s != secret {
		t.Fatal("valid token should parse")
	}
	for _, bad := range []string{"", "x.y", id.String(), id.String() + ".short", "nope." + secret, strings.Repeat("a", 300)} {
		if _, _, ok := splitRefreshToken(bad); ok {
			t.Fatalf("%q should not parse", bad)
		}
	}
}

func TestPasswordAndUsernameRules(t *testing.T) {
	if passwordProblem("short", "") == "" {
		t.Error("short password should fail")
	}
	if passwordProblem("あいうえおかきく", "") != "" {
		t.Error("8 Japanese characters should pass")
	}
	if passwordProblem(strings.Repeat("a", 73), "") == "" {
		t.Error("over 72 bytes should fail")
	}
	if passwordProblem("User@Example.com", "user@example.com") == "" {
		t.Error("password equal to email should fail")
	}
	if usernameProblem("") == "" || usernameProblem(strings.Repeat("あ", 31)) == "" || usernameProblem("a\nb") == "" {
		t.Error("bad usernames should fail")
	}
	if usernameProblem("たろう") != "" {
		t.Error("normal username should pass")
	}
}

func TestValidEmail(t *testing.T) {
	for _, ok := range []string{"a@example.com", "a.b+c@sub.example.jp"} {
		if !validEmail(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "a", "a@b", "@example.com", "a@.com", "a@example.", "a b@example.com", "a@b@example.com"} {
		if validEmail(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestRandomFromAlphabet(t *testing.T) {
	p, err := newTempPassword()
	if err != nil || len(p) != 14 {
		t.Fatalf("temp password: %q %v", p, err)
	}
	for _, r := range p {
		if !strings.ContainsRune(tempPasswordAlphabet, r) {
			t.Fatalf("bad char %q", r)
		}
	}
}

func TestValidEmailRejectsLookalikes(t *testing.T) {
	for _, e := range []string{
		"\u0430dmin@example.com", // キリル文字の а
		"admin\u200b@example.com",
		"a@ex..com",
		"a@-ex.com",
		"a@ex-.com",
		"a\x00b@ex.com",
		"a b@ex.com",
		"a@example",
	} {
		if validEmail(e) {
			t.Errorf("validEmail(%q) = true, want false", e)
		}
	}
	for _, e := range []string{"user.name+tag@example.co.jp", "a_b@sub-domain.example.com"} {
		if !validEmail(e) {
			t.Errorf("validEmail(%q) = false, want true", e)
		}
	}
	if lookupableEmail("a\x00b@ex.com") || lookupableEmail(string([]byte{0xff})) || !lookupableEmail("a@b.c") {
		t.Error("lookupableEmail wrong")
	}
}

func TestUsernameRejectsInvisible(t *testing.T) {
	for _, n := range []string{"admin\u200b", "\u202eevil", "\ufeffname", "a\u2028b", "x\ue000"} {
		if usernameProblem(n) == "" {
			t.Errorf("usernameProblem(%q) accepted", n)
		}
	}
	if usernameProblem("やまだ 太郎") != "" {
		t.Error("normal Japanese name rejected")
	}
}

func TestNormalizeCodeFullWidth(t *testing.T) {
	if got := normalizeCode("１２３　４５６"); got != "123456" {
		t.Errorf("normalizeCode full-width = %q", got)
	}
	if got := normalizeCode("ＡＢＣＤＥ－ｆｇｈｊｋ"); got != "ABCDEfghjk" {
		t.Errorf("normalizeCode recovery full-width = %q", got)
	}
}
