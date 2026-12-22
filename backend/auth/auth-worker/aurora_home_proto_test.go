package main

// ホームの証明（Docs/AuroraLoginMultiHome.md 3.4・13 章「ホームの証明の署名」）の試験。DB は使わない。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func addCertBody(a, c testServer, hid, aSub, cSub string) homeCert {
	return homeCert{Act: "add", Iss: a.node, Kid: a.kid(), Hid: hid, Sub: aSub, To: c.node, ToKid: c.kid(), ToPub: c.b64(), ToSub: cSub,
		Iat: moveNow().Unix(), Eff: moveNow().Unix()}
}

func TestHomeCertSignVerify(t *testing.T) {
	a, c, z := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'z')
	hid, aSub, cSub := uuid.NewString(), uuid.NewString(), uuid.NewString()
	tok, err := signHomeCert(a.priv, addCertBody(a, c, hid, aSub, cSub))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "aurorahome1.") || len(tok) > 1024 {
		t.Fatalf("format: %d %q", len(tok), tok[:20])
	}
	hc, err := verifyHomeCert(tok, a.node, a.kid(), a.pub)
	if err != nil || hc.Act != "add" || hc.Hid != hid || hc.Sub != aSub || hc.ToSub != cSub || hc.V != 1 || hc.Typ != "aurora-home" {
		t.Fatalf("verify: %+v %v", hc, err)
	}
	if err := expectAddCert(hc, hid, c.node, c.kid(), cSub, aSub, moveNow().Unix()); err != nil {
		t.Fatal(err)
	}
	// 相手の users.id を知らないとき（鯖C）は sub を見ない
	if err := expectAddCert(hc, hid, c.node, c.kid(), cSub, "", moveNow().Unix()); err != nil {
		t.Fatal(err)
	}
	// 別の鍵・別の鯖の名前・控えと違う kid
	if _, err := verifyHomeCert(tok, a.node, z.kid(), z.pub); err == nil {
		t.Fatal("verified with another key")
	}
	if _, err := verifyHomeCert(tok, z.node, a.kid(), a.pub); err == nil {
		t.Fatal("verified as another issuer")
	}
	forged, _ := signHomeCert(z.priv, func() homeCert { b := addCertBody(a, c, hid, aSub, cSub); return b }())
	if _, err := verifyHomeCert(forged, a.node, a.kid(), a.pub); err == nil {
		t.Fatal("verified a certificate signed with another key but claiming the issuer's kid")
	}
	// 書き換え（本体の 1 文字・署名）
	p, s, _ := strings.Cut(strings.TrimPrefix(tok, "aurorahome1."), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(p)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["to_sub"] = uuid.NewString()
	b, _ := json.Marshal(m)
	if _, err := verifyHomeCert("aurorahome1."+base64.RawURLEncoding.EncodeToString(b)+"."+s, a.node, a.kid(), a.pub); err == nil {
		t.Fatal("verified a modified payload")
	}
	// 合わないもの：別の組・別のあて先・別の時刻・別の相手の users.id
	for name, err := range map[string]error{
		"hid":  expectAddCert(hc, uuid.NewString(), c.node, c.kid(), cSub, aSub, moveNow().Unix()),
		"to":   expectAddCert(hc, hid, z.node, c.kid(), cSub, aSub, moveNow().Unix()),
		"kid":  expectAddCert(hc, hid, c.node, z.kid(), cSub, aSub, moveNow().Unix()),
		"sub":  expectAddCert(hc, hid, c.node, c.kid(), uuid.NewString(), aSub, moveNow().Unix()),
		"peer": expectAddCert(hc, hid, c.node, c.kid(), cSub, uuid.NewString(), moveNow().Unix()),
		"eff":  expectAddCert(hc, hid, c.node, c.kid(), cSub, aSub, moveNow().Unix()+1),
	} {
		if err == nil {
			t.Errorf("expectAddCert accepted another %s", name)
		}
	}
	// 外す証明は足す証明として使えない
	leave, err := signHomeCert(a.priv, homeCert{Act: "leave", Iss: a.node, Kid: a.kid(), Hid: hid, Sub: aSub, Iat: 1, Eff: 1})
	if err != nil {
		t.Fatal(err)
	}
	lc, err := verifyHomeCert(leave, a.node, a.kid(), a.pub)
	if err != nil || lc.Act != "leave" || lc.To != "" {
		t.Fatalf("leave: %+v %v", lc, err)
	}
	if expectAddCert(lc, hid, c.node, c.kid(), cSub, aSub, 1) == nil {
		t.Fatal("a leave certificate passed as an add certificate")
	}
}

// 文脈を分ける：ホームの証明は引っ越し証明・ログインの証明として通らず、その逆もできない。
func TestHomeCertContext(t *testing.T) {
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	hid, aSub, cSub := uuid.NewString(), uuid.NewString(), uuid.NewString()
	tok, _ := signHomeCert(a.priv, addCertBody(a, c, hid, aSub, cSub))
	if _, _, _, err := parseMoveCert(tok); err == nil {
		t.Fatal("a home certificate parsed as a move certificate")
	}
	move := certFor(t, a, aSub, c, cSub, moveNow().Unix())
	if _, _, _, err := parseHomeCert(move); err == nil {
		t.Fatal("a move certificate parsed as a home certificate")
	}
	// 頭だけ替えても、署名の文脈が違うので通らない
	swapped := "aurorahome1." + strings.TrimPrefix(move, "auroramove1.")
	if _, err := verifyHomeCert(swapped, a.node, a.kid(), a.pub); err == nil {
		t.Fatal("a move certificate with a home prefix verified")
	}
	// 中身を足す証明にして、引っ越しの文脈で署名したもの
	body, _ := json.Marshal(func() homeCert { h := addCertBody(a, c, hid, aSub, cSub); h.V, h.Typ = 1, "aurora-home"; return h }())
	p := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519Sign(a, moveCertSignContext+p)
	if _, err := verifyHomeCert("aurorahome1."+p+"."+sig, a.node, a.kid(), a.pub); err == nil {
		t.Fatal("verified with the move signing context")
	}
	sig = ed25519Sign(a, homeCertSignContext+p)
	if _, err := verifyHomeCert("aurorahome1."+p+"."+sig, a.node, a.kid(), a.pub); err != nil {
		t.Fatalf("control: %v", err)
	}
}

func TestHomeCertShape(t *testing.T) {
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	hid, aSub, cSub := uuid.NewString(), uuid.NewString(), uuid.NewString()
	sign := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		p := base64.RawURLEncoding.EncodeToString(b)
		return "aurorahome1." + p + "." + ed25519Sign(a, homeCertSignContext+p)
	}
	good := func() map[string]any {
		return map[string]any{"v": 1, "typ": "aurora-home", "act": "add", "iss": a.node, "kid": a.kid(), "hid": hid, "sub": aSub,
			"to": c.node, "to_kid": c.kid(), "to_pub": c.b64(), "to_sub": cSub, "iat": 1, "eff": 1}
	}
	if _, err := verifyHomeCert(sign(good()), a.node, a.kid(), a.pub); err != nil {
		t.Fatalf("control: %v", err)
	}
	for name, mod := range map[string]func(m map[string]any){
		"unknown field":  func(m map[string]any) { m["name"] = "たろう" },
		"version":        func(m map[string]any) { m["v"] = 2 },
		"type":           func(m map[string]any) { m["typ"] = "aurora-move" },
		"act":            func(m map[string]any) { m["act"] = "remove" },
		"self pair":      func(m map[string]any) { m["to"] = a.node },
		"to_pub/to_kid":  func(m map[string]any) { m["to_pub"] = a.b64() },
		"no eff":         func(m map[string]any) { delete(m, "eff") },
		"bad hid":        func(m map[string]any) { m["hid"] = "x" },
		"leave with to":  func(m map[string]any) { m["act"] = "leave" },
		"add without to": func(m map[string]any) { delete(m, "to"); delete(m, "to_kid"); delete(m, "to_pub"); delete(m, "to_sub") },
	} {
		m := good()
		mod(m)
		if _, err := verifyHomeCert(sign(m), a.node, a.kid(), a.pub); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	tok := sign(good())
	for name, bad := range map[string]string{
		"trailing dot": tok + ".",
		"no signature": strings.SplitN(tok, ".", 3)[0] + "." + strings.SplitN(tok, ".", 3)[1],
		"too long":     tok + strings.Repeat("A", 1100),
		"other prefix": "aurorahome2." + strings.TrimPrefix(tok, "aurorahome1."),
		"trailing json": func() string {
			b, _ := json.Marshal(good())
			p := base64.RawURLEncoding.EncodeToString(append(b, []byte(" {}")...))
			return "aurorahome1." + p + "." + ed25519Sign(a, homeCertSignContext+p)
		}(),
	} {
		if _, err := verifyHomeCert(bad, a.node, a.kid(), a.pub); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func ed25519Sign(s testServer, msg string) string {
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.priv, []byte(msg)))
}
