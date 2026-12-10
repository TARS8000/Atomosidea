package main

// 二段階認証（TOTP、RFC 6238）と、その鍵の暗号化。外部ライブラリは使わず標準ライブラリだけで書いている。
//
// - 鍵は 20 バイトの乱数。認証アプリには base32 で渡す（SHA-1・6 桁・30 秒。Google Authenticator などの既定）。
// - DB には AES-256-GCM で暗号化して置く。暗号化の鍵は MFA_ENCRYPTION_KEY（.env）から SHA-256 で作る。
//   追加データにユーザー ID を入れるので、暗号文を別のユーザーの行に写しても復号できない。
// - 同じ 30 秒の枠のコードは 2 回使えない（auth_mfa.last_step より新しい枠だけ受け付ける）。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // TOTP（RFC 6238）の既定は HMAC-SHA1。認証アプリの互換性のためこれを使う
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

const totpPeriod = 30
const totpDigits = 6
const totpIssuer = "Atomosidea"

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

var errMFAKeyMissing = errors.New("MFA_ENCRYPTION_KEY is not set")

// mfaKey は MFA_ENCRYPTION_KEY から AES-256 の鍵を作る。32 文字未満なら使わない。
func mfaKey() ([]byte, error) {
	v := os.Getenv("MFA_ENCRYPTION_KEY")
	if len(v) < 32 {
		return nil, errMFAKeyMissing
	}
	sum := sha256.Sum256([]byte("atomosidea-mfa-v1:" + v))
	return sum[:], nil
}

func mfaAvailable() bool {
	_, err := mfaKey()
	return err == nil
}

func newTOTPSecret() ([]byte, error) {
	s := make([]byte, 20)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	return s, nil
}

func encryptMFASecret(userID uuid.UUID, secret []byte) ([]byte, error) {
	key, err := mfaKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, secret, userID[:]), nil
}

func decryptMFASecret(userID uuid.UUID, enc []byte) ([]byte, error) {
	key, err := mfaKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(enc) < gcm.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}
	return gcm.Open(nil, enc[:gcm.NonceSize()], enc[gcm.NonceSize():], userID[:])
}

// totpAt は time step（Unix 秒 / 30）のコードを返す。
func totpAt(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	h := hmac.New(sha1.New, secret)
	h.Write(msg[:])
	sum := h.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := (uint32(sum[off])&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
	return fmt.Sprintf("%0*d", totpDigits, v%1000000)
}

// normalizeCode は入力から空白とハイフンを除く。
func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		// 日本語入力のまま打った全角の数字・英字・ハイフンは半角にする
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		if r == ' ' || r == '-' || r == '　' || r == 'ー' || r == '−' {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
}

// verifyTOTP は前後 1 枠（±30 秒）までのずれを許して照合する。lastStep 以前の枠は受け付けない（使い回し防止）。
// 合えば、その枠の番号を返す。
func verifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code = normalizeCode(code)
	if len(code) != totpDigits {
		return 0, false
	}
	cur := now.Unix() / totpPeriod
	for _, step := range []int64{cur - 1, cur, cur + 1} {
		if step <= lastStep {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(totpAt(secret, step)), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

// totpURI は認証アプリに読ませる otpauth:// の URI を作る。
func totpURI(secret []byte, account string) string {
	label := url.PathEscape(totpIssuer + ":" + account)
	q := url.Values{}
	q.Set("secret", b32.EncodeToString(secret))
	q.Set("issuer", totpIssuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(totpDigits))
	q.Set("period", fmt.Sprint(totpPeriod))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// ---- 予備コード（スマホをなくしたとき用、1 回ずつ使える） ----

const recoveryCodeCount = 10

// 紛らわしい文字（0/o、1/l/i）を抜いた小文字と数字
const recoveryAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// newRecoveryCode は "xxxxx-xxxxx"（10 文字、約 49 ビット）を作る。
func newRecoveryCode() (string, error) {
	s, err := randomFromAlphabet(recoveryAlphabet, 10)
	if err != nil {
		return "", err
	}
	return s[:5] + "-" + s[5:], nil
}

// recoveryCodeHash はユーザー ID と合わせて HMAC-SHA256 にする（コード自体が十分ランダムなので bcrypt は使わない）。
// HMAC の鍵は MFA_ENCRYPTION_KEY から作るので、DB だけが漏れても予備コードを総当たりで割り出せない。
// MFA_ENCRYPTION_KEY を変えると、それまでの予備コードも使えなくなる（6 桁のコードと同じ）。
func recoveryCodeHash(userID uuid.UUID, code string) []byte {
	code = strings.ToLower(normalizeCode(code))
	key := sha256.Sum256([]byte("atomosidea-recovery-v1:" + os.Getenv("MFA_ENCRYPTION_KEY")))
	h := hmac.New(sha256.New, key[:])
	h.Write(userID[:])
	h.Write([]byte(code))
	return h.Sum(nil)
}
