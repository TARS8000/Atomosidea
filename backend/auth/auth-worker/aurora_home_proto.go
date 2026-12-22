package main

// ホームの証明（Docs/AuroraLoginMultiHome.md 3.4）のうち、DB・Redis を使わない部分：署名・読み取り・確かめ。
// 引っ越し証明（aurora_move_proto.go）と同じ作りで、頭と署名の文脈を分ける（ログインの証明・引っ越し証明として通らず、その逆もできない）。
// 安全に関わる部分なので aurora_home_proto_test.go で確かめる。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

const (
	homeCertPrefix      = "aurorahome1."
	homeCertSignContext = "aurora-link/home/v1\n"
	// homeCertMaxLen は証明 1 つの長さの上限（protocol.MaxHomeCertLen と同じ）。
	homeCertMaxLen = 1024
)

// homeCert はホームの証明の中身。act は add（足す：iss の sub と to の to_sub は同じ人）か leave（外す：iss がこの組から外れる）。
// 期限は無い（ホームの鯖が閉じたあとも使う）。表示名・ログイン ID・許可していた鯖は入れない（鯖B 全部に見せるため）。
type homeCert struct {
	V     int    `json:"v"`
	Typ   string `json:"typ"`
	Act   string `json:"act"`
	Iss   string `json:"iss"`              // 署名した鯖のノード ID
	Kid   string `json:"kid"`              // 署名した鯖のログインの鍵の指紋
	Hid   string `json:"hid"`              // 組の UUID（許可した鯖が予約のときに作る）
	Sub   string `json:"sub"`              // 署名した鯖の users.id
	To    string `json:"to,omitempty"`     // 相手のノード ID（add だけ）
	ToKid string `json:"to_kid,omitempty"` // 相手のログインの鍵の指紋（add だけ）
	ToPub string `json:"to_pub,omitempty"` // 相手のログインの鍵（標準 base64。add だけ。鯖B は使わない）
	ToSub string `json:"to_sub,omitempty"` // 相手の users.id（add だけ）
	Iat   int64  `json:"iat"`
	Eff   int64  `json:"eff"` // 決まった時刻（これより前は断る）
}

// signHomeCert はホームの証明を作る。
func signHomeCert(priv ed25519.PrivateKey, c homeCert) (string, error) {
	c.V, c.Typ = 1, "aurora-home"
	if c.Act == "leave" {
		c.To, c.ToKid, c.ToPub, c.ToSub = "", "", "", ""
	}
	if err := c.check(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(priv, []byte(homeCertSignContext+p))
	tok := homeCertPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(tok) > homeCertMaxLen {
		return "", errors.New("home cert: too long")
	}
	return tok, nil
}

// check は中身の形を確かめる（署名は見ない）。
func (c homeCert) check() error {
	switch {
	case c.V != 1 || c.Typ != "aurora-home":
		return errors.New("home cert: bad version or type")
	case !nodeIDRe.MatchString(c.Iss) || !kidRe.MatchString(c.Kid):
		return errors.New("home cert: bad issuer")
	case !uuidRe.MatchString(c.Hid) || !uuidRe.MatchString(c.Sub):
		return errors.New("home cert: bad id")
	case c.Iat <= 0 || c.Eff <= 0:
		return errors.New("home cert: bad time")
	}
	switch c.Act {
	case "add":
		if !nodeIDRe.MatchString(c.To) || c.To == c.Iss || !kidRe.MatchString(c.ToKid) || !uuidRe.MatchString(c.ToSub) {
			return errors.New("home cert: bad peer")
		}
		pub, err := base64.StdEncoding.DecodeString(c.ToPub)
		if err != nil || len(pub) != ed25519.PublicKeySize || kidOf(pub) != c.ToKid {
			return errors.New("home cert: to_pub does not match to_kid")
		}
	case "leave":
		if c.To != "" || c.ToKid != "" || c.ToPub != "" || c.ToSub != "" {
			return errors.New("home cert: leave with a peer")
		}
	default:
		return errors.New("home cert: bad act")
	}
	return nil
}

// parseHomeCert は証明を署名を確かめずに読む（形・知らない項目・後ろのごみを断る）。署名の対象と署名も返す。
func parseHomeCert(tok string) (homeCert, []byte, []byte, error) {
	var c homeCert
	if len(tok) > homeCertMaxLen || !strings.HasPrefix(tok, homeCertPrefix) {
		return c, nil, nil, errors.New("home cert: bad format")
	}
	p, s, ok := strings.Cut(tok[len(homeCertPrefix):], ".")
	if !ok || p == "" || s == "" || strings.Contains(s, ".") {
		return c, nil, nil, errors.New("home cert: bad format")
	}
	sig, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return c, nil, nil, errors.New("home cert: bad signature encoding")
	}
	payload, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return c, nil, nil, errors.New("home cert: bad payload encoding")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, nil, nil, errors.New("home cert: bad json")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return c, nil, nil, errors.New("home cert: trailing data")
	}
	if err := c.check(); err != nil {
		return c, nil, nil, err
	}
	return c, []byte(homeCertSignContext + p), sig, nil
}

// verifyHomeCert は証明を、控えた鍵（kid・pub）で確かめる。iss・kid が控えと合わなければ断る。
func verifyHomeCert(tok, iss, kid string, pub ed25519.PublicKey) (homeCert, error) {
	c, msg, sig, err := parseHomeCert(tok)
	if err != nil {
		return c, err
	}
	if c.Iss != iss || len(pub) != ed25519.PublicKeySize || subtle.ConstantTimeCompare([]byte(c.Kid), []byte(kid)) != 1 || kidOf(pub) != kid {
		return c, errors.New("home cert: not signed with the pinned key")
	}
	if !ed25519.Verify(pub, msg, sig) {
		return c, errors.New("home cert: bad signature")
	}
	return c, nil
}

// expectAddCert は、組の相手が署名した足す証明が、この組・この鯖のこの人あてのものか（3.6 の 3）。
// self・selfKid・selfSub はこの鯖のノード ID・鍵の指紋・この人の users.id。peerSub が空なら相手の users.id は見ない
// （鯖C は、鯖A の users.id を鯖A の証明で初めて知る）。
func expectAddCert(c homeCert, hid, self, selfKid, selfSub, peerSub string, eff int64) error {
	switch {
	case c.Act != "add":
		return errors.New("home cert: not an add certificate")
	case c.Hid != hid:
		return errors.New("home cert: another pair")
	case c.To != self || c.ToKid != selfKid || c.ToSub != selfSub:
		return errors.New("home cert: not addressed to this account")
	case peerSub != "" && c.Sub != peerSub:
		return errors.New("home cert: another account of the peer")
	case c.Eff != eff:
		return errors.New("home cert: another effective time")
	}
	return nil
}
