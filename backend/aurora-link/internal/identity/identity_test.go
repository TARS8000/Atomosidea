package identity

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		t.Fatalf("bad hex %q", s)
	}
	return b
}

// 小さな位数の点（8 つ）と、その正規でない表記・符号ビット違いは身元の鍵にできない。
func TestValidEdPubRejectsSmallOrderAndNonCanonical(t *testing.T) {
	weak := []string{
		"0000000000000000000000000000000000000000000000000000000000000000", // y=0（位数 4）
		"0000000000000000000000000000000000000000000000000000000000000080", // y=0、符号ビット
		"0100000000000000000000000000000000000000000000000000000000000000", // 単位元
		"0100000000000000000000000000000000000000000000000000000000000080", // 単位元、-0
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05", // 位数 8
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc85",
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a", // 位数 8
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac03fa",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p-1（位数 2）
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p（=0）
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p+1（=1）
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		"f0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // p+3（正規でない）
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
	}
	for _, h := range weak {
		b := mustHex(t, h)
		if ValidEdPub(b) {
			t.Errorf("ValidEdPub(%s) = true", h)
		}
		if _, err := DecodeEdPub(EncodeKey(b)); !errors.Is(err, ErrWeakEdPub) {
			t.Errorf("DecodeEdPub(%s) err = %v", h, err)
		}
	}
	// ふつうの鍵は通る
	for i := 0; i < 64; i++ {
		id, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidEdPub(id.EdPub) {
			t.Fatalf("generated key rejected: %x", []byte(id.EdPub))
		}
		got, err := DecodeEdPub(EncodeKey(id.EdPub))
		if err != nil || !got.Equal(id.EdPub) {
			t.Fatalf("decode generated key: %v", err)
		}
	}
	if ValidEdPub(make([]byte, 31)) {
		t.Fatal("short key accepted")
	}
}

// 小さな位数の鍵なら、どの文にも通る署名が作れてしまう（弾く理由の確認）。
func TestSmallOrderKeyForgesSignatures(t *testing.T) {
	pub := ed25519.PublicKey(mustHex(t, "0100000000000000000000000000000000000000000000000000000000000000"))
	sig := make([]byte, 64)
	sig[0] = 1 // R = 単位元、S = 0
	if !ed25519.Verify(pub, []byte("anything"), sig) && !ed25519.Verify(pub, []byte("other"), sig) {
		t.Skip("this Go version already refuses small-order keys in Verify")
	}
	if ValidEdPub(pub) {
		t.Fatal("small-order key accepted")
	}
}
