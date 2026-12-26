package main

// 引っ越し証明と鎖の試験（Docs/AuroraLoginMove.md 11 章の「引っ越し証明の署名」「鎖」）。DB を使わない。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// testServer は試験の鯖（ノード ID とログインの鍵）。
type testServer struct {
	node string
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

func newTestServer(t *testing.T, c byte) testServer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testServer{node: strings.Repeat(string(rune(c)), 32), priv: priv, pub: pub}
}

func (s testServer) kid() string       { return kidOf(s.pub) }
func (s testServer) pinned() pinnedKey { return pinnedKey{Kid: s.kid(), Pub: s.pub} }
func (s testServer) b64() string       { return base64.StdEncoding.EncodeToString(s.pub) }
func moveNow() time.Time               { return time.Unix(1_800_000_000, 0) }
func certFor(t *testing.T, from testServer, fromSub string, to testServer, toSub string, eff int64) string {
	t.Helper()
	tok, err := signMoveCert(from.priv, moveCert{Iss: from.node, Kid: from.kid(), Mid: uuid.NewString(), Sub: fromSub,
		To: to.node, ToKid: to.kid(), ToPub: to.b64(), ToSub: toSub, Iat: eff - 259200, Eff: eff})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestMoveCertSignAndParse(t *testing.T) {
	a, c := newTestServer(t, 'a'), newTestServer(t, 'c')
	x, y := uuid.NewString(), uuid.NewString()
	tok := certFor(t, a, x, c, y, moveNow().Unix())
	if len(tok) > 900 {
		t.Fatalf("certificate is %d bytes (design: under 1 KiB)", len(tok))
	}
	cert, msg, sig, err := parseMoveCert(tok)
	if err != nil || cert.Sub != x || cert.ToSub != y || !ed25519.Verify(a.pub, msg, sig) {
		t.Fatalf("parse: %+v %v", cert, err)
	}
	// 文脈：引っ越し証明はログインの証明として通らない、ログインの証明は引っ越し証明として通らない
	if _, err := verifyAssertion(tok, a.pub, assertionExpect{Iss: a.node, Kid: a.kid()}, moveNow()); err == nil {
		t.Fatal("move certificate accepted as a login assertion")
	}
	login, err := signAssertion(a.priv, auroraAssertion{Iss: a.node, Aud: c.node, Kid: a.kid(), Rid: uuid.NewString(), Gid: uuid.NewString(),
		Sub: x, Name: "t", Iat: moveNow().Unix(), Exp: moveNow().Unix() + 60, Jti: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := parseMoveCert(login); err == nil {
		t.Fatal("login assertion parsed as a move certificate")
	}
	// ログインの証明の本体を、引っ越しの頭で包んでも署名の文脈が違うので通らない
	swapped := moveCertPrefix + strings.TrimPrefix(login, assertionPrefix)
	if _, err := verifyMoveChain([]string{swapped}, c.node, y, c.kid(), map[string]pinnedKey{a.node: a.pinned()}, moveNow()); err == nil {
		t.Fatal("login assertion body accepted in the move context")
	}

	p, s, _ := strings.Cut(strings.TrimPrefix(tok, moveCertPrefix), ".")
	payload, _ := base64.RawURLEncoding.DecodeString(p)
	reencode := func(mut func(m map[string]any)) string {
		var m map[string]any
		_ = json.Unmarshal(payload, &m)
		mut(m)
		b, _ := json.Marshal(m)
		return moveCertPrefix + base64.RawURLEncoding.EncodeToString(b) + "." + s
	}
	for name, bad := range map[string]string{
		"unknown field": reencode(func(m map[string]any) { m["name"] = "taro" }),
		"type":          reencode(func(m map[string]any) { m["typ"] = "aurora-login" }),
		"to_pub/kid":    reencode(func(m map[string]any) { m["to_kid"] = "0000000000000000" }),
		"same node":     reencode(func(m map[string]any) { m["to"] = m["iss"] }),
		"trailing":      moveCertPrefix + base64.RawURLEncoding.EncodeToString(append(append([]byte{}, payload...), []byte(" {}")...)) + "." + s,
		"no signature":  moveCertPrefix + p,
		"too long":      moveCertPrefix + strings.Repeat("A", moveCertMaxLen) + "." + s,
	} {
		if _, _, _, err := parseMoveCert(bad); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	// 書き換え（形は正しいが署名が合わない）
	tampered := reencode(func(m map[string]any) { m["to_sub"] = uuid.NewString() })
	cert2, _, _, _ := parseMoveCert(tampered)
	if _, err := verifyMoveChain([]string{tampered}, c.node, cert2.ToSub, c.kid(), map[string]pinnedKey{a.node: a.pinned()}, moveNow()); err == nil {
		t.Fatal("tampered certificate accepted")
	}
}

func TestVerifyMoveChain(t *testing.T) {
	a, c, d, e, other := newTestServer(t, 'a'), newTestServer(t, 'c'), newTestServer(t, 'd'), newTestServer(t, 'e'), newTestServer(t, 'z')
	x, y, z, w := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := moveNow()
	eff := now.Unix() - 10
	ac := certFor(t, a, x, c, y, eff)
	cd := certFor(t, c, y, d, z, eff)
	keysA := map[string]pinnedKey{a.node: a.pinned(), c.node: c.pinned(), d.node: d.pinned()}

	// 1 つ：鯖A の控えた鍵で確かめ、引っ越し元は (A, x)
	res, err := verifyMoveChain([]string{ac}, c.node, y, c.kid(), keysA, now)
	if err != nil || len(res.Sources) != 1 || res.Sources[0] != [2]string{a.node, x} {
		t.Fatalf("one: %+v %v", res, err)
	}
	// 2 つ：鯖B が鯖C を控えていなくても、1 つ目の to_pub で 2 つ目を確かめる（2 つ目はつなぐだけ。付け替えの元は (A, x)）
	res, err = verifyMoveChain([]string{ac, cd}, d.node, z, d.kid(), map[string]pinnedKey{a.node: a.pinned(), d.node: d.pinned()}, now)
	if err != nil || len(res.Links) != 2 || len(res.Sources) != 1 || res.Sources[0] != [2]string{a.node, x} {
		t.Fatalf("two via to_pub: %+v %v", res, err)
	}
	// 鯖C も控えていれば、(C, y) も付け替えの元になる
	res, err = verifyMoveChain([]string{ac, cd}, d.node, z, d.kid(), keysA, now)
	if err != nil || len(res.Sources) != 2 {
		t.Fatalf("two pinned: %+v %v", res, err)
	}
	// 見直し M-1：鯖B とつながっている悪い鯖M が、自分の証明の to_pub に「鯖A の鍵」をでっち上げ、その鍵で鯖A の証明を作っても、
	// 鯖A の人 (A, victim) は付け替えの元にならない（鯖B は鯖A の鍵を控えている）
	m := newTestServer(t, 'm')
	victim, mx, my := uuid.NewString(), uuid.NewString(), uuid.NewString()
	fakeA := testServer{node: a.node}
	fakeA.pub, fakeA.priv, _ = ed25519.GenerateKey(rand.Reader)
	evil1 := certFor(t, m, mx, fakeA, victim, eff)
	evil2 := certFor(t, fakeA, victim, m, my, eff)
	keysM := map[string]pinnedKey{a.node: a.pinned(), m.node: m.pinned()}
	res, err = verifyMoveChain([]string{evil1, evil2}, m.node, my, m.kid(), keysM, now)
	if err == nil {
		for _, src := range res.Sources {
			if src[0] == a.node {
				t.Fatalf("forged key of A accepted as a source: %+v", res)
			}
		}
	}
	// 鯖A の偽の証明 1 つだけ（前が無い）は断る
	if _, err := verifyMoveChain([]string{evil2}, m.node, my, m.kid(), keysM, now); err == nil {
		t.Fatal("forged certificate of A accepted")
	}
	// 控えていない鯖から始まる鎖：確かめられる後ろだけを使う（鯖B は鯖A を知らないが、鯖C を控えている）
	res, err = verifyMoveChain([]string{ac, cd}, d.node, z, d.kid(), map[string]pinnedKey{c.node: c.pinned(), d.node: d.pinned()}, now)
	if err != nil || len(res.Sources) != 1 || res.Sources[0] != [2]string{c.node, y} {
		t.Fatalf("suffix: %+v %v", res, err)
	}
	// どれも控えていない：断る
	if _, err := verifyMoveChain([]string{ac}, c.node, y, c.kid(), map[string]pinnedKey{other.node: other.pinned()}, now); err == nil {
		t.Fatal("unpinned issuer accepted")
	}
	// 控えた鍵と違う鍵（鯖A が鍵を替えた）：key_changed
	if _, err := verifyMoveChain([]string{ac}, c.node, y, c.kid(), map[string]pinnedKey{a.node: other.pinned()}, now); !errors.Is(err, errMoveKeyChanged) {
		t.Fatalf("changed key: %v", err)
	}
	// つながりの誤り：最後の to がログインの証明の iss と違う・to_sub が違う・前後が切れている
	if _, err := verifyMoveChain([]string{ac}, d.node, y, c.kid(), keysA, now); err == nil {
		t.Fatal("to differs from the login issuer")
	}
	if _, err := verifyMoveChain([]string{ac}, c.node, z, c.kid(), keysA, now); err == nil {
		t.Fatal("to_sub differs from the login subject")
	}
	ce := certFor(t, c, w, d, z, eff) // 1 つ目の to_sub（y）と 2 つ目の sub（w）が違う
	if _, err := verifyMoveChain([]string{ac, ce}, d.node, z, d.kid(), keysA, now); err == nil {
		t.Fatal("broken link accepted")
	}
	// 最後の to_kid と、鯖B が控えた今のホーム鯖の鍵が違う
	if _, err := verifyMoveChain([]string{ac}, c.node, y, other.kid(), keysA, now); !errors.Is(err, errMoveToKid) {
		t.Fatalf("to_kid: %v", err)
	}
	// eff より前（まだ決まっていない）
	future := certFor(t, a, x, c, y, now.Unix()+3600)
	if _, err := verifyMoveChain([]string{future}, c.node, y, c.kid(), keysA, now); err == nil {
		t.Fatal("certificate before eff accepted")
	}
	// 時計のずれ（60 秒）は許す
	soon := certFor(t, a, x, c, y, now.Unix()+30)
	if _, err := verifyMoveChain([]string{soon}, c.node, y, c.kid(), keysA, now); err != nil {
		t.Fatalf("within skew: %v", err)
	}
	// 5 つ以上
	five := []string{ac, ac, ac, ac, ac}
	if _, err := verifyMoveChain(five, c.node, y, c.kid(), keysA, now); err == nil {
		t.Fatal("five certificates accepted")
	}
	// 同じ鯖に戻る（A → C → A）：今のホーム鯖の組 (A, x) は引っ越し元から除く
	ca := certFor(t, c, y, a, x, eff)
	res, err = verifyMoveChain([]string{ac, ca}, a.node, x, a.kid(), keysA, now)
	if err != nil || len(res.Sources) != 1 || res.Sources[0] != [2]string{c.node, y} {
		t.Fatalf("return: %+v %v", res, err)
	}
	// 鯖C が鍵を替えたあと：1 つ目の to_pub（古い鍵）では 2 つ目を確かめられない。鯖B が鯖C の新しい鍵を控えていれば通す
	c2 := testServer{node: c.node}
	c2.pub, c2.priv, _ = ed25519.GenerateKey(rand.Reader)
	cd2 := certFor(t, c2, y, d, z, eff)
	if res, err := verifyMoveChain([]string{ac, cd2}, d.node, z, d.kid(), map[string]pinnedKey{a.node: a.pinned(), d.node: d.pinned()}, now); err == nil {
		t.Fatalf("rotated key without a pin: %+v", res)
	}
	if res, err := verifyMoveChain([]string{ac, cd2}, d.node, z, d.kid(), map[string]pinnedKey{a.node: a.pinned(), c.node: c2.pinned(), d.node: d.pinned()}, now); err != nil || len(res.Sources) != 2 {
		t.Fatalf("rotated key with a pin: %+v %v", res, err)
	}
	// 4 つまで縮める
	if got := trimMoveChain([]string{"1", "2", "3", "4", "5"}); len(got) != 4 || got[0] != "2" {
		t.Fatalf("trim: %v", got)
	}
	_ = e
}
