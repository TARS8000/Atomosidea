// Package identity は Aurora-Link のノードの身元（鍵）を扱う。
//
// ノードは 2 つの鍵を持つ。
//   - Ed25519：ノードの身元。ノード ID（公開鍵の SHA-256 の先頭 20 バイトを小文字 base32 にした 32 文字）と、
//     トンネルの中の mTLS の証明書に使う。
//   - X25519（WireGuard）：トンネルの鍵。トンネルの中のアドレス（fd61:7572:6f72::/48 の中の /128）は
//     この公開鍵から決まるので、ノード同士でアドレスを相談しなくてよい。
//
// 鍵は DataDir/identity.json（0600）に保存する。消すと別のノードになる（相手に招待し直してもらう）。
package identity

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// FileName は DataDir の中の鍵ファイルの名前。
const FileName = "identity.json"

// TunnelPrefix はトンネルの中のアドレスの範囲（ULA。"aur" "ora" の ASCII）。
// アドレスはトンネルの中（ユーザー空間のネットワークスタック）でだけ使い、ホストの経路表には載らない。
var TunnelPrefix = netip.MustParsePrefix("fd61:7572:6f72::/48")

var nodeIDRe = regexp.MustCompile(`^[a-z2-7]{32}$`)

var nodeIDEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Identity はノードの鍵一式。
type Identity struct {
	NodeID   string
	EdPriv   ed25519.PrivateKey
	EdPub    ed25519.PublicKey
	WGPriv   [32]byte
	WGPub    [32]byte
	TunnelIP netip.Addr
}

type fileFormat struct {
	Version     int    `json:"v"`
	Ed25519Seed string `json:"ed25519_seed"`
	WGPrivate   string `json:"wg_private"`
	CreatedAt   int64  `json:"created_at"`
}

// Generate は新しい鍵を作る。
func Generate() (*Identity, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("identity: random: %w", err)
	}
	var wg [32]byte
	if _, err := rand.Read(wg[:]); err != nil {
		return nil, fmt.Errorf("identity: random: %w", err)
	}
	return FromSecrets(seed, wg)
}

// FromSecrets は Ed25519 の seed（32 バイト）と WireGuard の秘密鍵から Identity を組み立てる。
func FromSecrets(edSeed []byte, wgPriv [32]byte) (*Identity, error) {
	if len(edSeed) != ed25519.SeedSize {
		return nil, errors.New("identity: bad ed25519 seed size")
	}
	clampX25519(&wgPriv)
	wgPub, err := WGPublicKey(wgPriv)
	if err != nil {
		return nil, err
	}
	edPriv := ed25519.NewKeyFromSeed(edSeed)
	edPub := edPriv.Public().(ed25519.PublicKey)
	return &Identity{
		NodeID:   NodeIDFromEdPub(edPub),
		EdPriv:   edPriv,
		EdPub:    edPub,
		WGPriv:   wgPriv,
		WGPub:    wgPub,
		TunnelIP: TunnelIPFromWGPub(wgPub),
	}, nil
}

// LoadOrCreate は dir/identity.json を読む。無ければ作って保存する。created は新しく作ったとき true。
func LoadOrCreate(dir string) (id *Identity, created bool, err error) {
	path := filepath.Join(dir, FileName)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		id, err := Generate()
		if err != nil {
			return nil, false, err
		}
		if err := id.Save(dir); err != nil {
			return nil, false, err
		}
		return id, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("identity: read %s: %w", path, err)
	}
	var f fileFormat
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, false, fmt.Errorf("identity: parse %s: %w", path, err)
	}
	if f.Version != 1 {
		return nil, false, fmt.Errorf("identity: unsupported version %d", f.Version)
	}
	seed, err := base64.StdEncoding.DecodeString(f.Ed25519Seed)
	if err != nil {
		return nil, false, fmt.Errorf("identity: bad ed25519 seed: %w", err)
	}
	wg, err := DecodeKey32(f.WGPrivate)
	if err != nil {
		return nil, false, fmt.Errorf("identity: bad wg key: %w", err)
	}
	id, err = FromSecrets(seed, wg)
	return id, false, err
}

// Save は dir/identity.json に 0600 で書く（一時ファイル → rename）。
func (id *Identity) Save(dir string) error {
	f := fileFormat{
		Version:     1,
		Ed25519Seed: base64.StdEncoding.EncodeToString(id.EdPriv.Seed()),
		WGPrivate:   EncodeKey(id.WGPriv[:]),
		CreatedAt:   time.Now().Unix(),
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, FileName), b, 0o600)
}

// WriteFileAtomic は同じディレクトリの一時ファイルに書いて fsync し、rename で置き換える。
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func clampX25519(k *[32]byte) {
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
}

// WGPublicKey は WireGuard（X25519）の秘密鍵から公開鍵を求める。
func WGPublicKey(priv [32]byte) ([32]byte, error) {
	var out [32]byte
	clampX25519(&priv)
	k, err := ecdh.X25519().NewPrivateKey(priv[:])
	if err != nil {
		return out, fmt.Errorf("identity: x25519: %w", err)
	}
	copy(out[:], k.PublicKey().Bytes())
	return out, nil
}

// NodeIDFromEdPub はノード ID（小文字 base32、32 文字）を求める。
func NodeIDFromEdPub(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return nodeIDEncoding.EncodeToString(sum[:20])
}

// ValidNodeID はノード ID の形（^[a-z2-7]{32}$）を確かめる。
func ValidNodeID(s string) bool { return nodeIDRe.MatchString(s) }

// FormatNodeID は表示用に 4 文字ずつ "-" で区切る。
func FormatNodeID(id string) string {
	var parts []string
	for i := 0; i < len(id); i += 4 {
		end := i + 4
		if end > len(id) {
			end = len(id)
		}
		parts = append(parts, id[i:end])
	}
	return strings.Join(parts, "-")
}

// TunnelIPFromWGPub はトンネルの中のアドレスを WireGuard の公開鍵から決める。
func TunnelIPFromWGPub(pub [32]byte) netip.Addr {
	h := sha256.New()
	h.Write([]byte("aurora-link/tunnel/v1"))
	h.Write(pub[:])
	sum := h.Sum(nil)
	var a [16]byte
	p := TunnelPrefix.Addr().As16()
	copy(a[:6], p[:6])
	copy(a[6:], sum[:10])
	return netip.AddrFrom16(a)
}

// EncodeKey は鍵を標準 base64 にする（WireGuard の表記と同じ）。
func EncodeKey(k []byte) string { return base64.StdEncoding.EncodeToString(k) }

// DecodeKey32 は標準 base64 の 32 バイトの鍵を読む。
func DecodeKey32(s string) ([32]byte, error) {
	var out [32]byte
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return out, err
	}
	if len(b) != 32 {
		return out, errors.New("identity: key must be 32 bytes")
	}
	copy(out[:], b)
	return out, nil
}

// DecodeEdPub は標準 base64 の Ed25519 公開鍵を読む。小さな位数の点・正規でない表記（ValidEdPub）は誤り。
func DecodeEdPub(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(b) != ed25519.PublicKeySize {
		return nil, errors.New("identity: ed25519 public key must be 32 bytes")
	}
	if !ValidEdPub(b) {
		return nil, ErrWeakEdPub
	}
	return ed25519.PublicKey(b), nil
}

// ErrWeakEdPub は身元に使えない Ed25519 公開鍵（小さな位数の点か、正規でない表記）。
var ErrWeakEdPub = errors.New("identity: weak or non-canonical ed25519 public key")

// smallOrderY は位数が 8 以下の点（ねじれの部分群）の y 座標の表記（符号ビットを除く。libsodium の
// blocklist と同じ）。y=0（位数 4）、y=1（単位元）、2 つの位数 8 の点、y=p-1（位数 2）と、
// 正規でない表記 y=p（=0）・y=p+1（=1）。
var smallOrderY = [][32]byte{
	{},
	{0x01},
	{0x26, 0xe8, 0x95, 0x8f, 0xc2, 0xb2, 0x27, 0xb0, 0x45, 0xc3, 0xf4, 0x89, 0xf2, 0xef, 0x98, 0xf0,
		0xd5, 0xdf, 0xac, 0x05, 0xd3, 0xc6, 0x33, 0x39, 0xb1, 0x38, 0x02, 0x88, 0x6d, 0x53, 0xfc, 0x05},
	{0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f,
		0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a},
	edY(0xec), // p-1
	edY(0xed), // p
	edY(0xee), // p+1
}

// edY は 0x?? ff ff ... ff 7f（p 付近の y）の表記を作る。
func edY(first byte) [32]byte {
	var b [32]byte
	for i := range b {
		b[i] = 0xff
	}
	b[0] = first
	b[31] = 0x7f
	return b
}

// ValidEdPub は身元に使ってよい Ed25519 公開鍵の表記か：32 バイトで、y 座標が正規（p 未満）、
// 小さな位数の点（とその符号ビット違い・正規でない表記）でないこと。
// 小さな位数の鍵は、どの文にも通る署名を作れてしまう（招待・mTLS の鍵のピン留めで使わせない）。
func ValidEdPub(pub []byte) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}
	var y [32]byte
	copy(y[:], pub)
	y[31] &= 0x7f // 符号ビットを除く
	for _, bad := range smallOrderY {
		if y == bad {
			return false
		}
	}
	// y < p = 2^255 - 19（リトルエンディアン。上から比べる）
	p := edY(0xed)
	for i := 31; i >= 0; i-- {
		if y[i] != p[i] {
			return y[i] < p[i]
		}
	}
	return false // y == p
}

// TLSCertificate はトンネルの中の mTLS 用の自己署名証明書（Ed25519、CN=ノード ID）を作る。
// 相手の確かめ方は証明書の連鎖ではなく、公開鍵そのものの一致（ピン留め）なので、期限は長くしてある。
func (id *Identity) TLSCertificate() (tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: id.NodeID},
		DNSNames:              []string{id.NodeID + ".aurora"},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, id.EdPub, id.EdPriv)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: id.EdPriv, Leaf: leaf}, nil
}

// EdPubFromCert は相手の証明書から Ed25519 公開鍵を取り出す（Ed25519 以外は誤り）。
func EdPubFromCert(cert *x509.Certificate) (ed25519.PublicKey, error) {
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("identity: peer certificate is not ed25519")
	}
	if !ValidEdPub(pub) {
		return nil, ErrWeakEdPub
	}
	return pub, nil
}
