package invite

import (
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

// signCardRaw は任意の中身を signer の鍵でカードとして署名する。
func signCardRaw(t testing.TB, signer *identity.Identity, payload []byte) string {
	t.Helper()
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(signer.EdPriv, []byte(CardSignContext+p))
	return CardPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signCardMap(t testing.TB, signer *identity.Identity, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return signCardRaw(t, signer, b)
}

func expectCardInvalid(t *testing.T, code string, now time.Time, want string) {
	t.Helper()
	inv, err := ParseCard(code, now)
	if err == nil {
		t.Fatalf("accepted: %+v", inv)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error does not wrap ErrInvalid: %v", err)
	}
	if inv != nil {
		t.Fatalf("card returned with error")
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func TestCardRoundTrip(t *testing.T) {
	id := testIdentity(t, 21)
	eps := []string{"tcp://203.0.113.7:7443", "udp://[2001:db8::7]:51820", "tcp://203.0.113.7:7443"}
	code, err := CreateCard(id, "  Card\u202e Node ", eps, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code, CardPrefix) || len(code) > MaxCodeLen || strings.ContainsAny(code, "=+/ \n") {
		t.Fatalf("bad card form: %q", code)
	}
	inv, err := ParseCard(code, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Version != Version || inv.Name != "Card Node" || inv.NodeID != id.NodeID ||
		inv.EdPub != identity.EncodeKey(id.EdPub) || inv.WGPub != identity.EncodeKey(id.WGPub[:]) ||
		strings.Join(inv.Endpoints, ",") != "tcp://203.0.113.7:7443,udp://[2001:db8::7]:51820" ||
		inv.IssuedAt != testNow.Unix() || inv.ExpiresAt != testNow.Add(CardTTL).Unix() {
		t.Fatalf("unexpected card: %+v", inv)
	}
	// 接続先なしも作れる（空の配列で返る）
	code2, err := CreateCard(id, "Card Node", nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	inv2, err := ParseCard("\r\n "+code2+" \n", testNow)
	if err != nil || inv2.Endpoints == nil || len(inv2.Endpoints) != 0 {
		t.Fatalf("no endpoints: %+v %v", inv2, err)
	}

	// 期限：24 時間ちょうど
	exp := testNow.Add(CardTTL)
	if _, err := ParseCard(code, exp.Add(-time.Second)); err != nil {
		t.Fatalf("before expiry: %v", err)
	}
	expectCardInvalid(t, code, exp, "expired")
	expectCardInvalid(t, code, exp.Add(time.Hour), "expired")
	if _, err := ParseCard(code, testNow.Add(-MaxClockSkew)); err != nil {
		t.Fatalf("clock skew: %v", err)
	}
	expectCardInvalid(t, code, testNow.Add(-MaxClockSkew-time.Second), "future")
}

func TestCardCreateErrors(t *testing.T) {
	id := testIdentity(t, 22)
	if _, err := CreateCard(nil, "x", nil, testNow); err == nil {
		t.Fatal("nil identity accepted")
	}
	if _, err := CreateCard(id, " \u200b ", nil, testNow); err == nil {
		t.Fatal("empty name accepted")
	}
	if _, err := CreateCard(id, "x", []string{"http://203.0.113.1:1"}, testNow); err == nil {
		t.Fatal("bad endpoint accepted")
	}
	five := []string{"tcp://203.0.113.1:1", "tcp://203.0.113.1:2", "tcp://203.0.113.1:3", "tcp://203.0.113.1:4", "tcp://203.0.113.1:5"}
	if _, err := CreateCard(id, "x", five, testNow); err == nil {
		t.Fatal("too many endpoints accepted")
	}
	if _, err := CreateCard(id, "x", nil, time.Unix(0, 0)); err == nil {
		t.Fatal("bad clock accepted")
	}
}

// 招待とカードは取り違えられない（頭を付け替えても署名の文脈が違うので通らない）。
func TestCardInviteCrossParse(t *testing.T) {
	id := testIdentity(t, 23)
	card, err := CreateCard(id, "Node", []string{"tcp://203.0.113.9:7443"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := Create(id, "Node", []string{"tcp://203.0.113.9:7443"}, CardTTL, testNow)
	if err != nil {
		t.Fatal(err)
	}
	expectInvalid(t, card, testNow, "prefix")
	expectCardInvalid(t, inv, testNow, "prefix")

	// 頭だけ付け替えたもの
	cardAsInvite := Prefix + strings.TrimPrefix(card, CardPrefix)
	inviteAsCard := CardPrefix + strings.TrimPrefix(inv, Prefix)
	expectInvalid(t, cardAsInvite, testNow, "bad signature")
	expectCardInvalid(t, inviteAsCard, testNow, "bad signature")

	// 片方の頭の中にもう片方の頭（"auroracard1.aurora1." など）
	expectInvalid(t, Prefix+card, testNow, "")
	expectCardInvalid(t, CardPrefix+inv, testNow, "")
}

func TestCardParseRejects(t *testing.T) {
	a := testIdentity(t, 24)
	b := testIdentity(t, 25)
	card, err := CreateCard(a, "Node", []string{"tcp://203.0.113.9:7443"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	p, s := func() (string, string) {
		parts := strings.Split(strings.TrimPrefix(card, CardPrefix), ".")
		return parts[0], parts[1]
	}()

	// 改ざん：中身・署名の 1 文字、ほかの鍵での署名
	flip := func(str string, i int) string {
		c := byte('A')
		if str[i] == 'A' {
			c = 'B'
		}
		return str[:i] + string(c) + str[i+1:]
	}
	expectCardInvalid(t, CardPrefix+flip(p, 10)+"."+s, testNow, "")
	expectCardInvalid(t, CardPrefix+p+"."+flip(s, 5), testNow, "")
	m := payloadOf(a)
	m["exp"] = testNow.Add(CardTTL).Unix()
	expectCardInvalid(t, signCardMap(t, b, m), testNow, "bad signature")

	// 構造
	expectCardInvalid(t, CardPrefix+p, testNow, "3 dot-separated")
	expectCardInvalid(t, CardPrefix+p+"."+s+"."+s, testNow, "3 dot-separated")
	expectCardInvalid(t, CardPrefix+p+"=."+s, testNow, "base64url")
	expectCardInvalid(t, CardPrefix+strings.Repeat("A", MaxCodeLen), testNow, "too long")

	// 正しく署名した中身（期限の幅を除いて招待と同じ確かめ）
	ok := payloadOf(a)
	ok["exp"] = testNow.Add(CardTTL).Unix()
	if _, err := ParseCard(signCardMap(t, a, ok), testNow); err != nil {
		t.Fatalf("valid card payload: %v", err)
	}
	long := payloadOf(a) // 招待の期限（7 日）はカードとしては長すぎる
	expectCardInvalid(t, signCardMap(t, a, long), testNow, "validity period")
	over := payloadOf(a)
	over["exp"] = testNow.Add(CardTTL + time.Second).Unix()
	expectCardInvalid(t, signCardMap(t, a, over), testNow, "validity period")
	other := payloadOf(a)
	other["exp"] = testNow.Add(CardTTL).Unix()
	other["node_id"] = b.NodeID
	expectCardInvalid(t, signCardMap(t, a, other), testNow, "node id")
	extra := payloadOf(a)
	extra["exp"] = testNow.Add(CardTTL).Unix()
	extra["x"] = 1
	expectCardInvalid(t, signCardMap(t, a, extra), testNow, "unknown field")
	eps := payloadOf(a)
	eps["exp"] = testNow.Add(CardTTL).Unix()
	eps["ep"] = []string{"tcp://a.example:1", "tcp://a.example:1"}
	expectCardInvalid(t, signCardMap(t, a, eps), testNow, "duplicate endpoint")
	ver := payloadOf(a)
	ver["exp"] = testNow.Add(CardTTL).Unix()
	ver["v"] = 2
	expectCardInvalid(t, signCardMap(t, a, ver), testNow, "version")
}

func FuzzCardParse(f *testing.F) {
	a := testIdentity(f, 26)
	code, err := CreateCard(a, "Fuzz Card", []string{"tcp://203.0.113.5:7443", "udp://[2001:db8::1]:51820"}, testNow)
	if err != nil {
		f.Fatal(err)
	}
	inv, err := Create(a, "Fuzz Card", nil, 0, testNow)
	if err != nil {
		f.Fatal(err)
	}
	parts := strings.Split(strings.TrimPrefix(code, CardPrefix), ".")
	f.Add(code)
	f.Add(inv)
	f.Add(Prefix + parts[0] + "." + parts[1])
	f.Add(CardPrefix + parts[0])
	f.Add("auroracard1..")
	f.Add("")
	f.Add(signCardMap(f, a, map[string]any{"v": 1, "name": "x"}))
	f.Fuzz(func(t *testing.T, code string) {
		inv, err := ParseCard(code, testNow)
		if err != nil {
			if inv != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("bad error result: %v", err)
			}
			return
		}
		// カードとして通ったものは招待としては通らない
		if _, err := Parse(code, testNow); err == nil {
			t.Fatalf("card also parsed as invite: %q", code)
		}
		if !identity.ValidNodeID(inv.NodeID) || inv.Version != Version {
			t.Fatalf("bad card: %+v", inv)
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
		if inv.ExpiresAt <= testNow.Unix() || inv.IssuedAt > testNow.Unix()+300 || inv.ExpiresAt-inv.IssuedAt > int64(CardTTL/time.Second) {
			t.Fatalf("bad times %d %d", inv.IssuedAt, inv.ExpiresAt)
		}
	})
}

// FuzzCardSignedPayload は正しくカードとして署名した任意の中身を読ませる。
func FuzzCardSignedPayload(f *testing.F) {
	a := testIdentity(f, 27)
	m := payloadOf(a)
	m["exp"] = testNow.Add(CardTTL).Unix()
	base, err := json.Marshal(m)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(base)
	f.Add([]byte(`{"v":1}`))
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > MaxCodeLen {
			return
		}
		code := signCardRaw(t, a, payload)
		inv, err := ParseCard(code, testNow)
		if err != nil {
			if inv != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("bad error result: %v", err)
			}
			return
		}
		if inv.NodeID != a.NodeID || inv.EdPub != identity.EncodeKey(a.EdPub) || inv.Version != Version {
			t.Fatalf("accepted foreign identity: %+v", inv)
		}
		if inv.ExpiresAt <= testNow.Unix() || inv.IssuedAt <= 0 || inv.IssuedAt > testNow.Unix()+300 ||
			inv.ExpiresAt <= inv.IssuedAt || inv.ExpiresAt-inv.IssuedAt > int64(CardTTL/time.Second) {
			t.Fatalf("bad times %d %d", inv.IssuedAt, inv.ExpiresAt)
		}
	})
}
