package invite

import (
	"encoding/base64"
	"fmt"
	"testing"

	"aurora-link/internal/identity"
)

// 大文字・小文字の違う項目名・同じ項目名の繰り返しで、ブラウザーの JSON.parse（大文字・小文字を区別し、
// "node_id" を読む）と Go の encoding/json（区別せず、後の値を使う）に別のノード ID を読ませる招待は断る。
func TestParseRejectsCaseFoldedAndDuplicateKeys(t *testing.T) {
	alice := testIdentity(t, 1)
	mallory := testIdentity(t, 2)
	ed := identity.EncodeKey(mallory.EdPub)
	wg := identity.EncodeKey(mallory.WGPub[:])
	iat, exp := testNow.Unix(), testNow.Add(DefaultTTL).Unix()
	payloads := map[string]string{
		"case-folded node_id": fmt.Sprintf(`{"v":1,"name":"Alice","node_id":%q,"NODE_ID":%q,"ed":%q,"wg":%q,"ep":["udp://alice.example:51820"],"EP":["udp://mallory.example:51820"],"iat":%d,"exp":%d}`,
			alice.NodeID, mallory.NodeID, ed, wg, iat, exp),
		"duplicate node_id": fmt.Sprintf(`{"v":1,"name":"Alice","node_id":%q,"node_id":%q,"ed":%q,"wg":%q,"ep":[],"iat":%d,"exp":%d}`,
			alice.NodeID, mallory.NodeID, ed, wg, iat, exp),
		"upper-case only": fmt.Sprintf(`{"v":1,"name":"Alice","Node_Id":%q,"ed":%q,"wg":%q,"ep":[],"iat":%d,"exp":%d}`,
			mallory.NodeID, ed, wg, iat, exp),
		"duplicate ep": fmt.Sprintf(`{"v":1,"name":"Alice","node_id":%q,"ed":%q,"wg":%q,"ep":["udp://alice.example:51820"],"ep":["udp://mallory.example:51820"],"iat":%d,"exp":%d}`,
			mallory.NodeID, ed, wg, iat, exp),
		"not an object": `[1,2]`,
	}
	for name, p := range payloads {
		t.Run(name, func(t *testing.T) {
			expectInvalid(t, signRaw(t, mallory, []byte(p)), testNow, "")
		})
	}
	// 同じ中身を正しい名前で 1 回ずつ書けば通る（項目の順番・空白は問わない）
	ok := fmt.Sprintf(`{ "exp":%d, "iat":%d, "ep":[], "wg":%q, "ed":%q, "node_id":%q, "name":"Mallory", "v":1 }`,
		exp, iat, wg, ed, mallory.NodeID)
	inv, err := Parse(signRaw(t, mallory, []byte(ok)), testNow)
	if err != nil || inv.NodeID != mallory.NodeID {
		t.Fatalf("well-formed payload rejected: %v", err)
	}
}

// 小さな位数の Ed25519 鍵を載せた招待は、署名がどうであれ断る。
func TestParseRejectsSmallOrderEdKey(t *testing.T) {
	a := testIdentity(t, 1)
	weak := make([]byte, 32)
	weak[0] = 1 // 単位元
	m := payloadOf(a)
	m["ed"] = identity.EncodeKey(weak)
	m["node_id"] = identity.NodeIDFromEdPub(weak)
	code := signMap(t, a, m)
	// 単位元の鍵なら R=単位元・S=0 の署名がどの文にも通る
	payload, _ := splitCode(t, code)
	sig := make([]byte, 64)
	sig[0] = 1
	forged := Prefix + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	expectInvalid(t, forged, testNow, "ed25519")
}
