package main

// 引っ越し（Docs/AuroraLoginMove.md 4 章）の決まりのうち、DB・Redis を使わない部分：引っ越し証明の署名と確かめ、証明の鎖の確かめ。
// 安全に関わる部分なので aurora_move_test.go で確かめる。

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// moveCertPrefix は引っ越し証明の頭。署名の文脈はログインの証明（aurora-link/login/v1）と分ける
	// （引っ越し証明をログインの証明として使えず、その逆もできない）。
	moveCertPrefix      = "auroramove1."
	moveCertSignContext = "aurora-link/move/v1\n"
	// moveCertMaxLen は証明 1 つの長さの上限（protocol.MaxMoveCertLen と同じ）、moveChainMax は鎖の長さの上限（4.9 の 3）。
	moveCertMaxLen = 1536
	moveChainMax   = 4
)

// moveCert は引っ越し証明の中身（鯖A → 鯖C。4.4）。期限は無い（鯖A が閉じたあとも使う）。
// 表示名・ログイン ID・許可していた鯖の一覧は入れない（鯖B 全部に見せるため）。
type moveCert struct {
	V     int    `json:"v"`
	Typ   string `json:"typ"`
	Iss   string `json:"iss"`    // 引っ越し元（鯖A）のノード ID
	Kid   string `json:"kid"`    // 鯖A のログインの鍵の指紋
	Mid   string `json:"mid"`    // 引っ越しの ID（鯖A の auth_aurora_moves.id）
	Sub   string `json:"sub"`    // 鯖A の users.id
	To    string `json:"to"`     // 引っ越し先（鯖C）のノード ID
	ToKid string `json:"to_kid"` // 鯖C のログインの鍵の指紋
	ToPub string `json:"to_pub"` // 鯖C のログインの鍵の公開部分（標準 base64）。次の証明を確かめるのに使う
	ToSub string `json:"to_sub"` // 鯖C の users.id
	Iat   int64  `json:"iat"`
	Eff   int64  `json:"eff"` // 決まった時刻（これより前の証明は断る）
}

// signMoveCert は引っ越し証明を作る。
func signMoveCert(priv ed25519.PrivateKey, c moveCert) (string, error) {
	c.V, c.Typ = 1, "aurora-move"
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(priv, []byte(moveCertSignContext+p))
	tok := moveCertPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(tok) > moveCertMaxLen {
		return "", errors.New("move cert: too long")
	}
	return tok, nil
}

// parseMoveCert は証明を署名を確かめずに読む（形・知らない項目・後ろのごみを断る）。署名の対象と署名も返す。
func parseMoveCert(tok string) (moveCert, []byte, []byte, error) {
	var c moveCert
	if len(tok) > moveCertMaxLen || !strings.HasPrefix(tok, moveCertPrefix) {
		return c, nil, nil, errors.New("move cert: bad format")
	}
	p, s, ok := strings.Cut(tok[len(moveCertPrefix):], ".")
	if !ok || p == "" || s == "" || strings.Contains(s, ".") {
		return c, nil, nil, errors.New("move cert: bad format")
	}
	sig, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return c, nil, nil, errors.New("move cert: bad signature encoding")
	}
	payload, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return c, nil, nil, errors.New("move cert: bad payload encoding")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, nil, nil, errors.New("move cert: bad json")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return c, nil, nil, errors.New("move cert: trailing data")
	}
	switch {
	case c.V != 1 || c.Typ != "aurora-move":
		return c, nil, nil, errors.New("move cert: bad version or type")
	case !nodeIDRe.MatchString(c.Iss) || !nodeIDRe.MatchString(c.To) || c.Iss == c.To:
		return c, nil, nil, errors.New("move cert: bad node id")
	case !kidRe.MatchString(c.Kid) || !kidRe.MatchString(c.ToKid):
		return c, nil, nil, errors.New("move cert: bad key id")
	case !uuidRe.MatchString(c.Mid) || !uuidRe.MatchString(c.Sub) || !uuidRe.MatchString(c.ToSub):
		return c, nil, nil, errors.New("move cert: bad id")
	case c.Iat <= 0 || c.Eff <= 0:
		return c, nil, nil, errors.New("move cert: bad time")
	}
	pub, err := base64.StdEncoding.DecodeString(c.ToPub)
	if err != nil || len(pub) != ed25519.PublicKeySize || kidOf(pub) != c.ToKid {
		return c, nil, nil, errors.New("move cert: to_pub does not match to_kid")
	}
	return c, []byte(moveCertSignContext + p), sig, nil
}

// encodePub は鍵の公開部分を証明に入れる形（標準 base64）にする。
func encodePub(pub []byte) string { return base64.StdEncoding.EncodeToString(pub) }

// toPub は証明に入った次の鯖の鍵。
func (c moveCert) toPub() ed25519.PublicKey {
	pub, _ := base64.StdEncoding.DecodeString(c.ToPub)
	return pub
}

// pinnedKey は鯖B が控えた相手のログインの鍵（auth_aurora_peer_keys の kid・pub。変わった鍵 pending は使わない）。
type pinnedKey struct {
	Kid string
	Pub ed25519.PublicKey
}

// moveLink は確かめた証明 1 つ（引っ越し元の (ノード ID, users.id) と mid）。
type moveLink struct {
	Mid      string
	FromNode string
	FromSub  string
	ToNode   string
	ToSub    string
}

// moveChainResult は鎖を確かめた結果。Links は確かめられた証明（古い順。最後が今のホーム鯖への引っ越し）。
// Sources は引っ越し元の (ノード ID, users.id)（今のホーム鯖の組と同じものは除き、同じ組は 1 回だけ。4.9 の 3）。
type moveChainResult struct {
	Links   []moveLink
	Sources [][2]string
	// Pending：鍵の違いで確かめられなかったが、鎖の中の引っ越し元のアカウントがこの鯖にある（鯖B の管理者が鍵を確かめるまで、
	// 新しいアカウントを作らずに待たせる。見直し S-3）
	Pending bool
	// hops：鎖の証明の (iss, sub, to)（署名を確かめる前の値。古い順）。付け替えのトランザクションで、止めた鯖が無いかをもう一度見る
	hops []moveHop
	// Blocked：鯖B にある元の行のホームから後ろの証明に、鯖B がまとめて止めた鯖がある（付け替えず 403、新しいアカウントも作らない。
	// 4.8。オーナーの決定 2026-12-21）。
	Blocked    bool
	blockedMsg string
	blockErr   error
	block      *chainBlock // 断りの記録（move_blocked。Docs/AuroraLoginMultiHome.md 5.6）
	// certs：確かめた鎖そのもの（選ぶ画面で、選ぶときにもう一度確かめる。M4）
	certs []string
	// offer：同じ人のアカウントが 2 つ以上あって、本人に選ばせるときの、引っ越し元のアカウント（4.9 の 4。M4）
	offer []uuid.UUID
}

// errMoveKeyChanged は証明の鍵が控えと違う（key_changed と同じ扱い。鯖B の管理者が認めてから）。
var errMoveKeyChanged = errors.New("move chain: key differs from the pinned key")

// errMoveToKid は最後の証明の to_kid が、鯖B が控えた今のホーム鯖の鍵と違う（4.4 の 4）。
var errMoveToKid = errors.New("move chain: the key of the new home differs from the key in the certificate")

// verifyMoveChain は鯖B がログインの証明に添えられた引っ越し証明の鎖を確かめる（4.4・4.9 の 3）。
//   - home・homeSub・homeKid：確かめ済みのログインの証明の iss・sub と、鯖B が控えた今のホーム鯖の鍵の指紋。
//   - keys：鯖B が控えた相手の鍵（ノード ID → 鍵）。
//
// 鎖は古い順。つながり（前の to・to_sub ＝ 次の iss・sub、最後の to・to_sub ＝ home・homeSub）が切れていれば全体を断る。
// 証明は「鯖B が控えた iss の鍵（指紋が同じ）」か「1 つ前の確かめた証明の to_pub（指紋が同じ）」で確かめる。
// 先頭から続けて確かめられない証明は捨て（鯖B が知らない鯖からの引っ越し）、最後まで続けて確かめられた後ろの部分だけを使う。
// 最後の証明を確かめられなければ誤り（理由を返す）。eff が今（＋60 秒）より後の証明も断る。
//
// 付け替えの元（Sources）にするのは、鯖B が控えた iss の鍵で確かめた証明の (iss, sub) だけ。to_pub で確かめた証明は、
// 鎖をつなぐためだけに使う（見直し M-1：to_pub は 1 つ前の鯖が書いた鍵なので、悪い鯖が「鯖A の鍵」をでっち上げて、
// 鯖A の人のアカウントを自分の鯖に付け替えられてしまう）。鯖B にアカウントがあるホーム鯖の鍵は必ず控えてあるので、
// これで付け替えられるものは減らない（4.9 の 3 の、鯖B が途中の鯖とつながっていない鎖も今までどおり）。
func verifyMoveChain(certs []string, home, homeSub, homeKid string, keys map[string]pinnedKey, now time.Time) (moveChainResult, error) {
	var res moveChainResult
	if len(certs) == 0 {
		return res, errors.New("move chain: empty")
	}
	if len(certs) > moveChainMax {
		return res, fmt.Errorf("move chain: more than %d certificates", moveChainMax)
	}
	type parsed struct {
		c        moveCert
		msg, sig []byte
	}
	ps := make([]parsed, 0, len(certs))
	for i, tok := range certs {
		c, msg, sig, err := parseMoveCert(tok)
		if err != nil {
			return res, fmt.Errorf("move chain[%d]: %w", i, err)
		}
		if time.Unix(c.Eff, 0).After(now.Add(assertionSkew)) {
			return res, fmt.Errorf("move chain[%d]: not effective yet", i)
		}
		ps = append(ps, parsed{c, msg, sig})
	}
	// つながり
	for i := range ps {
		var nextIss, nextSub string
		if i+1 < len(ps) {
			nextIss, nextSub = ps[i+1].c.Iss, ps[i+1].c.Sub
		} else {
			nextIss, nextSub = home, homeSub
		}
		if ps[i].c.To != nextIss || ps[i].c.ToSub != nextSub {
			return res, fmt.Errorf("move chain[%d]: does not link to the next holder", i)
		}
	}
	last := ps[len(ps)-1].c
	if last.ToKid != homeKid {
		return res, errMoveToKid
	}
	// 確かめ（前から。続けて確かめられた最後の区切りから後ろを使う）
	start := -1
	var keyErr error
	pinned := make([]bool, len(ps)) // 控えた iss の鍵で確かめた（付け替えの元にしてよい）
	for i, p := range ps {
		ok := false
		if k, found := keys[p.c.Iss]; found && len(k.Pub) == ed25519.PublicKeySize {
			if k.Kid == p.c.Kid {
				ok = ed25519.Verify(k.Pub, p.msg, p.sig)
				pinned[i] = ok
			} else if keyErr == nil {
				keyErr = errMoveKeyChanged
			}
		}
		if !ok && i > 0 && start >= 0 && ps[i-1].c.ToKid == p.c.Kid {
			ok = ed25519.Verify(ps[i-1].c.toPub(), p.msg, p.sig)
		}
		switch {
		case ok && start < 0:
			start = i
		case !ok:
			start = -1
		}
	}
	if start < 0 {
		if keyErr != nil {
			return res, keyErr
		}
		return res, errors.New("move chain: cannot verify the certificates with pinned keys")
	}
	seen := map[[2]string]bool{{home, homeSub}: true}
	for _, p := range ps[start:] {
		res.Links = append(res.Links, moveLink{Mid: p.c.Mid, FromNode: p.c.Iss, FromSub: p.c.Sub, ToNode: p.c.To, ToSub: p.c.ToSub})
	}
	// 後ろ（新しい）ほうから見て、同じ組は 1 回だけ（A → C → A なら、最後の A の組は今のホーム鯖として除く）。
	// 控えた鍵で確かめた証明だけ（M-1）
	for i := len(res.Links) - 1; i >= 0; i-- {
		k := [2]string{res.Links[i].FromNode, res.Links[i].FromSub}
		if !seen[k] {
			seen[k] = true
			if pinned[start+i] {
				res.Sources = append(res.Sources, k)
			}
		}
	}
	return res, nil
}

// moveHop は鎖の証明 1 つの (iss, sub, to)（署名を確かめる前の値）。
type moveHop struct{ iss, sub, to string }

// parseMoveHops は鎖の証明を読む（署名は確かめない。読めない証明は飛ばす）。
func parseMoveHops(certs []string) []moveHop {
	var out []moveHop
	for _, tok := range certs {
		if c, _, _, err := parseMoveCert(tok); err == nil {
			out = append(out, moveHop{c.Iss, c.Sub, c.To})
		}
	}
	return out
}

// moveNodesFrom は、(node, sub) を元にする証明から後ろの証明の iss・to（付け替えに効く鯖）。
// 同じ (node, sub) が 2 回出る（A → P → A → D）ときは、後ろの出方から（verifyMoveChain の Sources と同じ。付け替えに効くのは
// 後ろの出方の証明で、それより前の鯖は手を出せない）。元の行より前の鯖は入れない（4.8）。見つからなければ全部（見落とさないほうに倒す）。
func moveNodesFrom(hops []moveHop, node, sub string) []string {
	start := 0
	for i, h := range hops {
		if h.iss == node && h.sub == sub {
			start = i
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range hops[start:] {
		for _, n := range []string{h.iss, h.to} {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

// hasSource は (node, sub) が付け替えの元（控えた鍵で確かめた証明）にあるか。
func (r moveChainResult) hasSource(node, sub string) bool {
	for _, s := range r.Sources {
		if s == [2]string{node, sub} {
			return true
		}
	}
	return false
}

// lastMid は鎖の最後（今のホーム鯖への引っ越し）の mid。
func (r moveChainResult) lastMid() string {
	if len(r.Links) == 0 {
		return ""
	}
	return r.Links[len(r.Links)-1].Mid
}

// trimMoveChain は鎖を新しいほうから moveChainMax 個に縮める（5 回目の引っ越しは最初の証明を捨てる。4.9 の 3）。
func trimMoveChain(chain []string) []string {
	if len(chain) <= moveChainMax {
		return chain
	}
	return append([]string(nil), chain[len(chain)-moveChainMax:]...)
}
