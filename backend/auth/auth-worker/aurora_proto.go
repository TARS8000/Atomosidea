package main

// 共通ログイン（Docs/AuroraLogin.md）の決まりのうち、DB・Redis を使わない部分（証明の署名と確かめ、確認コード、表示名）。
// 安全に関わる部分なので aurora_test.go で確かめる。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// assertionPrefix は証明の頭。署名の文脈は招待（aurora-link/invite/v1）・カード（aurora-link/card/v1）と別にする。
	assertionPrefix      = "auroralogin1."
	assertionSignContext = "aurora-link/login/v1\n"
	assertionMaxLen      = 2048
	// assertionSkew は時計のずれとして許す幅。
	assertionSkew = 60 * time.Second
	// assertionMaxLife は証明の iat から exp までの上限（設定の AURORA_LOGIN_ASSERTION_TTL_SECONDS もこれ以下）。
	assertionMaxLife = 5 * time.Minute

	// loginCodeAlphabet は確認コードの字（I・O・0・1 を除く 32 文字。8 文字で 40 ビット）。
	loginCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	loginCodeLen      = 8

	// displayHomeNameRunes は表示名の「@」の後ろ（ホーム鯖の名前）の長さ、displayUserNameRunes は前の長さ。
	displayHomeNameRunes = 20
	displayUserNameRunes = 30
)

var (
	nodeIDRe = regexp.MustCompile(`^[a-z2-7]{32}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	kidRe    = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// auroraAssertion は証明の中身（鯖A → 鯖B）。ログイン ID・メールアドレスは入れない。
type auroraAssertion struct {
	V    int    `json:"v"`
	Typ  string `json:"typ"`
	Iss  string `json:"iss"` // 鯖A（ホーム鯖）のノード ID
	Aud  string `json:"aud"` // 鯖B（入る鯖）のノード ID
	Kid  string `json:"kid"` // 鯖A のログインの鍵の指紋
	Rid  string `json:"rid"` // 要求の ID（鯖B が作った）
	Gid  string `json:"gid"` // 許可の ID（鯖A の auth_aurora_grants.id）
	Sub  string `json:"sub"` // 鯖A の users.id
	Name string `json:"name"`
	// Adm は「管理者でない」の印。無い・true なら鯖B は断る（鯖A は管理者に出さない）
	Adm *bool  `json:"adm"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Jti string `json:"jti"`
	// Ret は「ID 鯖のログイン画面へ飛んで戻る」形（Docs/AuroraLoginIdServer.md 1.5）のときだけ：鯖A がブラウザーに持たせた
	// 戻りの値の SHA-256（returnHash）。鯖B はブラウザーが運んできた戻りの値と合うときだけログインを出す。コードの形では無い
	Ret string `json:"ret,omitempty"`
}

// assertionExpect は鯖B が確かめるときに合っていなければならない値。
type assertionExpect struct {
	Iss string // 要求を送った相手（＝中継の相手）
	Aud string // 自分のノード ID
	Rid string // このブラウザーの待ちの要求
	Kid string // 控えた鍵の指紋
	// Ret は飛んで戻る形のとき、ブラウザーが運んできた戻りの値の SHA-256（returnHash）。コードの形なら空（証明に ret があれば断る）
	Ret string
}

// errAssertionKid は署名した鍵が控えと違う（鍵が変わった。Docs/AuroraLogin.md 6.7）。
var errAssertionKid = errors.New("assertion: key id differs from the pinned key")

// errAssertionReturn は、飛んで戻る形で、ブラウザーの運んだ戻りの値が証明の ret と合わない。
var errAssertionReturn = errors.New("assertion: return value differs")

// errAssertionAdmin は「管理者でない」の印が無い・true（鯖A がおかしい）。
var errAssertionAdmin = errors.New("assertion: admin flag missing or true")

// kidOf はログインの鍵の指紋（公開鍵の SHA-256 の先頭 8 バイトの 16 進）。
func kidOf(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// formatKid は指紋を画面に出す形（4 文字ずつ）。
func formatKid(kid string) string {
	var parts []string
	for i := 0; i+4 <= len(kid); i += 4 {
		parts = append(parts, kid[i:i+4])
	}
	return strings.Join(parts, "-")
}

// signAssertion は証明を作る（Adm は必ず false にする）。
func signAssertion(priv ed25519.PrivateKey, a auroraAssertion) (string, error) {
	f := false
	a.V, a.Typ, a.Adm = 1, "aurora-login", &f
	payload, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(priv, []byte(assertionSignContext+p))
	tok := assertionPrefix + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(tok) > assertionMaxLen {
		return "", errors.New("assertion: too long")
	}
	return tok, nil
}

// verifyAssertion は証明を確かめる（署名・形・宛先・出どころ・要求・期限・管理者でないこと）。
// 1 回だけ使えること（jti）は呼び出し側が Redis で確かめる。
func verifyAssertion(tok string, pub ed25519.PublicKey, want assertionExpect, now time.Time) (auroraAssertion, error) {
	var a auroraAssertion
	if len(tok) > assertionMaxLen || !strings.HasPrefix(tok, assertionPrefix) {
		return a, errors.New("assertion: bad format")
	}
	p, s, ok := strings.Cut(tok[len(assertionPrefix):], ".")
	if !ok || p == "" || s == "" || strings.Contains(s, ".") {
		return a, errors.New("assertion: bad format")
	}
	sig, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return a, errors.New("assertion: bad signature encoding")
	}
	payload, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return a, errors.New("assertion: bad payload encoding")
	}
	// 中身を読む前に、指紋を見て鍵が変わったかだけを分ける（署名を確かめられないので、指紋の値はまだ信じない）
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, []byte(assertionSignContext+p), sig) {
		var peek struct {
			Kid string `json:"kid"`
		}
		if json.Unmarshal(payload, &peek) == nil && peek.Kid != "" && peek.Kid != want.Kid {
			return a, errAssertionKid
		}
		return a, errors.New("assertion: bad signature")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, errors.New("assertion: bad json")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return a, errors.New("assertion: trailing data")
	}
	switch {
	case a.V != 1 || a.Typ != "aurora-login":
		return a, errors.New("assertion: bad version or type")
	case a.Kid != want.Kid:
		return a, errAssertionKid
	case a.Iss != want.Iss || !nodeIDRe.MatchString(a.Iss):
		return a, errors.New("assertion: issuer differs")
	case a.Aud != want.Aud:
		return a, errors.New("assertion: audience differs")
	case a.Rid != want.Rid:
		return a, errors.New("assertion: request differs")
	case a.Adm == nil || *a.Adm:
		return a, errAssertionAdmin
	case !uuidRe.MatchString(a.Sub) || !uuidRe.MatchString(a.Gid) || !uuidRe.MatchString(a.Jti):
		return a, errors.New("assertion: bad id")
	case want.Ret == "" && a.Ret != "":
		// コードの形の要求に、飛んで戻る形の証明は使わせない
		return a, errors.New("assertion: unexpected return binding")
	case want.Ret != "" && (!hexRe64.MatchString(a.Ret) || subtle.ConstantTimeCompare([]byte(a.Ret), []byte(want.Ret)) != 1):
		// 戻りの値が合わない（このブラウザーが ID 鯖から戻ってきたのではない）
		return a, errAssertionReturn
	}
	iat, exp := time.Unix(a.Iat, 0), time.Unix(a.Exp, 0)
	switch {
	case iat.After(now.Add(assertionSkew)):
		return a, errors.New("assertion: issued in the future")
	case !exp.After(now.Add(-assertionSkew)):
		return a, errors.New("assertion: expired")
	case !exp.After(iat) || exp.Sub(iat) > assertionMaxLife:
		return a, errors.New("assertion: bad lifetime")
	}
	a.Name = cleanDisplayText(a.Name, displayUserNameRunes)
	if a.Name == "" {
		a.Name = "user"
	}
	return a, nil
}

// newLoginCode は確認コード（8 文字）を作る。
func newLoginCode() (string, error) {
	return randomFromAlphabet(loginCodeAlphabet, loginCodeLen)
}

// formatLoginCode は画面に出す形（XXXX-XXXX）。
func formatLoginCode(code string) string {
	if len(code) != loginCodeLen {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// normalizeLoginCode は打ち込まれたコードを整える：全角を半角に、小文字を大文字に、空白・「-」のたぐいを落とす。
// 形が違えば ok=false（間違いとして数えない）。
func normalizeLoginCode(s string) (string, bool) {
	if len(s) > 64 {
		return "", false
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E: // 全角の英数字・記号
			r -= 0xFEE0
		case r == 0x3000:
			r = ' '
		}
		switch r {
		case ' ', '\t', '-', 0x2010, 0x2011, 0x2012, 0x2013, 0x2014, 0x2212, 0x30FC:
			continue
		}
		r = unicode.ToUpper(r)
		if r > unicode.MaxASCII || !strings.ContainsRune(loginCodeAlphabet, r) {
			return "", false
		}
		b.WriteRune(r)
	}
	out := b.String()
	return out, len(out) == loginCodeLen
}

// loginCodeHash は鯖A が要求を引く値（コードそのものは送らない・置かない）。
func loginCodeHash(code string) string {
	sum := sha256.Sum256([]byte("aurora-login-code\n" + code))
	return hex.EncodeToString(sum[:])
}

// 飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5）の値。どれも 32 バイトの乱数の base64url（43 文字）。
//   - 行きの値（handle）：鯖B が作り、ブラウザーの URL のフラグメント（#h=）で ID 鯖へ運ぶ。ID 鯖は redirectHandleHash で要求を引く。
//     コードとは頭の文字を変えたハッシュなので、打ち込んだコード（lookup）で飛んで戻る形の要求は引けず、逆もできない。
//   - 戻りの値（ret）：ID 鯖が許可のたびに作り、フラグメント（#r=）で鯖B へ運ぶ。証明には returnHash だけを入れる。
var handleRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// hexRe64 は 16 進 64 文字（SHA-256）。
var hexRe64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// redirectHandleHash は飛んで戻る形の要求を ID 鯖が引く値（POST login/requests の code_hash に入れる）。
func redirectHandleHash(handle string) string {
	sum := sha256.Sum256([]byte("aurora-login-redirect\n" + handle))
	return hex.EncodeToString(sum[:])
}

// returnHash は戻りの値の SHA-256（証明の ret）。
func returnHash(ret string) string {
	sum := sha256.Sum256([]byte("aurora-login-return\n" + ret))
	return hex.EncodeToString(sum[:])
}

// homeEligible は鯖A がこの人に証明を出してよいか（管理者・active でない人には出さない）。空なら出してよい。
func homeEligible(isAdmin bool, status string) string {
	switch {
	case isAdmin:
		return "admin"
	case status != "active":
		return "disabled"
	}
	return ""
}

// invisibleRune は見えない文字か：書式文字（ゼロ幅スペース・向きの制御など）・字形を選ぶ文字（U+FE00〜FE0F、U+E0100〜）・
// そのほかの Default_Ignorable_Code_Point（U+034F、ハングルの埋め字 U+115F・U+1160・U+3164・U+FFA0 など）。
// 名前に入ると、管理者と同じ見た目の名前や、空に見える名前が作れるので、断るか消す（D-2・1.6）。
// 点字の空白 U+2800 は Default_Ignorable ではないが、空に見える名前が作れるので同じ扱いにする（PR #53 再見直し）。
func invisibleRune(r rune) bool {
	return r == 0x2800 || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// emojiSelector は絵文字に付く字形を選ぶ印（U+FE0E テキスト・U+FE0F 絵文字）。名前からは断らずに黙って消す
// （スマホで「❤️」と打つと付く。消しても「❤」として見える。オーナーの決定）。
func emojiSelector(r rune) bool { return r == 0xFE0E || r == 0xFE0F }

// emojiLike は絵文字として使われる文字か（だいたいの範囲。絵文字のつなぎ U+200D の前後を見るためだけに使う）。
func emojiLike(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF, r >= 0x2600 && r <= 0x27BF, r >= 0x2190 && r <= 0x21FF,
		r >= 0x2300 && r <= 0x23FF, r >= 0x25A0 && r <= 0x25FF, r >= 0x2B00 && r <= 0x2BFF:
		return true
	}
	switch r {
	case 0x00A9, 0x00AE, 0x203C, 0x2049, 0x2122, 0x2139, 0x24C2, 0x3030, 0x303D, 0x3297, 0x3299:
		return true
	}
	return false
}

// emojiJoinerAt は rs[i] が絵文字どうしをつなぐ U+200D か（「❤‍🔥」「👨‍👩‍👧」など。前後に絵文字があるときだけ。
// 字形を選ぶ印は飛ばして見る）。それ以外の U+200D は見えない文字として断る・消す。
func emojiJoinerAt(rs []rune, i int) bool {
	if rs[i] != 0x200D {
		return false
	}
	p := i - 1
	for p >= 0 && emojiSelector(rs[p]) {
		p--
	}
	n := i + 1
	for n < len(rs) && emojiSelector(rs[n]) {
		n++
	}
	return p >= 0 && n < len(rs) && emojiLike(rs[p]) && emojiLike(rs[n])
}

// stripEmojiSelectors は名前から字形を選ぶ印（U+FE0E・U+FE0F）を消し、前後の空白を取る（表示名を受け取るところで、
// usernameProblem の前に通す）。
func stripEmojiSelectors(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if emojiSelector(r) {
			return -1
		}
		return r
	}, s))
}

// cleanDisplayText は相手から来た表示用の文字列を整える（壊れた UTF-8・制御文字・向きの制御・見えない文字を落とし、
// 前後の空白を取り、maxRunes で切る）。
func cleanDisplayText(s string, maxRunes int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	n := 0
	rs := []rune(s)
	for i, r := range rs {
		if n >= maxRunes {
			break
		}
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			r = ' '
		case emojiJoinerAt(rs, i):
			// 絵文字どうしのつなぎは残す（「❤‍🔥」が 2 つに分かれないように）
		case unicode.IsControl(r), invisibleRune(r), unicode.Is(unicode.Co, r),
			r == 0x2028 || r == 0x2029:
			continue
		}
		b.WriteRune(r)
		n++
	}
	// maxRunes で切ると、最後に絵文字のつなぎ U+200D だけが残ることがある（つなぐ先の絵文字が切れた）。
	// 見えない文字が名前の最後に残らないよう落とす（PR #53 3 回目の見直し 1）
	return strings.TrimSpace(strings.TrimRightFunc(b.String(), func(r rune) bool { return r == 0x200D || unicode.IsSpace(r) }))
}

// auroraDisplayName は鯖B でのひもづいたアカウントの表示名：<鯖A での表示名>@<鯖B が付けた鯖A の名前>。
func auroraDisplayName(name, home string) string {
	// 「@」は名前と鯖の区切りなので、どちらの側にも入れない（全角の「＠」も、見分けにくいので消す）
	noAt := strings.NewReplacer("@", "", "＠", "")
	name = strings.TrimSpace(noAt.Replace(cleanDisplayText(name, displayUserNameRunes)))
	if name == "" {
		name = "user"
	}
	home = strings.TrimSpace(noAt.Replace(cleanDisplayText(home, displayHomeNameRunes)))
	if home == "" {
		home = "aurora"
	}
	return name + "@" + home
}

// auroraProviderID はひもづいたアカウントの users.provider_id（と email の列）：<鯖A のノード ID>:<鯖A の users.id>。
func auroraProviderID(home, sub string) (string, error) {
	if !nodeIDRe.MatchString(home) || !uuidRe.MatchString(sub) {
		return "", fmt.Errorf("aurora: bad home %q or sub", home)
	}
	return home + ":" + sub, nil
}

// parseSigningSeed は AURORA_LOGIN_SIGNING_KEY（16 進 64 文字の種）を読む。
func parseSigningSeed(s string) (ed25519.PrivateKey, error) {
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return nil, errors.New("AURORA_LOGIN_SIGNING_KEY must be 64 hex characters")
	}
	seed, err := hex.DecodeString(s)
	if err != nil {
		return nil, errors.New("AURORA_LOGIN_SIGNING_KEY must be 64 hex characters")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
