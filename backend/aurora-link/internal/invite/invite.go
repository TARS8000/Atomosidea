// Package invite は Aurora-Link の招待コード（ノードの公開鍵と接続先を、そのノードの Ed25519 で署名したもの）を扱う。
//
// 形：  "aurora1." + base64url(JSON) + "." + base64url(Ed25519 署名)   （パディングなし）
// 署名の対象は "aurora-link/invite/v1\n" + base64url(JSON) のバイト列。
// 招待は「相手を自分の側に登録してよい」という意思表示で、両方が相手の招待を取り込んだときだけトンネルがつながる。
// 秘密は含まない（漏れても、こちらが相手を登録しない限り何もできない）が、取り込む側は表示されたノード ID を
// 別の手段（電話・対面など）で確かめるのが望ましい。
//
// 公開カード（自動公開モード）は同じ中身を別の頭と別の署名の文脈で作る。
// 形：  "auroracard1." + base64url(JSON) + "." + base64url(Ed25519 署名)
// 署名の対象は "aurora-link/card/v1\n" + base64url(JSON)。文脈が違うので、カードを招待として、
// 招待をカードとして読ませることはできない。期限は 24 時間ちょうど（CardTTL）。
package invite

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
)

const (
	Prefix       = "aurora1."
	MaxCodeLen   = 4096
	MaxEndpoints = 4
	DefaultTTL   = 7 * 24 * time.Hour
	MaxTTL       = 30 * 24 * time.Hour

	// Version は招待の形の版。
	Version = 1
	// SignContext は署名の対象の前につける文字列。
	SignContext = "aurora-link/invite/v1\n"
	// MinTTL は招待の期限の下限（秒に丸めても期限が発行より後になるように）。
	MinTTL = time.Minute
	// MaxClockSkew は発行時刻が未来にずれていてもよい幅。
	MaxClockSkew = 5 * time.Minute
	// MaxEndpointLen は接続先 1 つの長さの上限（"tcp://" + [IPv6] か 253 文字のホスト名 + ":65535"）。
	MaxEndpointLen = 270
	// MaxHostnameLen はホスト名の長さの上限（RFC 1123）。
	MaxHostnameLen = 253

	// CardPrefix は公開カードの頭。
	CardPrefix = "auroracard1."
	// CardSignContext は公開カードの署名の対象の前につける文字列（招待の SignContext とは別）。
	CardSignContext = "aurora-link/card/v1\n"
	// CardTTL は公開カードの期限（作るときはちょうどこの長さ。読むときはこれより長いものを断る）。
	CardTTL = 24 * time.Hour
)

// codeKind は招待と公開カードの違い（頭・署名の文脈・期限の幅）。ほかの決まりは同じ。
type codeKind struct {
	prefix      string
	signContext string
	minTTL      time.Duration
	maxTTL      time.Duration
}

var (
	inviteKind = codeKind{prefix: Prefix, signContext: SignContext, minTTL: MinTTL, maxTTL: MaxTTL}
	cardKind   = codeKind{prefix: CardPrefix, signContext: CardSignContext, minTTL: CardTTL, maxTTL: CardTTL}
)

// ErrInvalid は招待コード・接続先の形が違うときの誤り（errors.Is で判定する）。
var ErrInvalid = errors.New("invite: invalid")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, a...)...)
}

// Invite は招待の中身。
type Invite struct {
	Version   int      `json:"v"` // 1
	Name      string   `json:"name"`
	NodeID    string   `json:"node_id"`
	EdPub     string   `json:"ed"` // 標準 base64
	WGPub     string   `json:"wg"` // 標準 base64
	Endpoints []string `json:"ep"` // "udp://host:port" / "tcp://host:port"。空なら「こちらからつなぎに行く」（NAT の内側など）
	IssuedAt  int64    `json:"iat"`
	ExpiresAt int64    `json:"exp"`
}

// Create は招待コードを作る。name は SanitizeText で整え、endpoints は ValidateEndpoint で確かめる。
// ttl が 0 なら DefaultTTL、MaxTTL を超えれば誤り（MinTTL 未満・負も誤り）。同じ接続先が重なれば 1 つにまとめる。
func Create(id *identity.Identity, name string, endpoints []string, ttl time.Duration, now time.Time) (string, error) {
	if ttl == 0 {
		ttl = DefaultTTL
	}
	return create(inviteKind, id, name, endpoints, ttl, now)
}

// CreateCard は公開カードを作る（期限は CardTTL ちょうど。ほかは Create と同じ）。
func CreateCard(id *identity.Identity, name string, endpoints []string, now time.Time) (string, error) {
	return create(cardKind, id, name, endpoints, CardTTL, now)
}

func create(k codeKind, id *identity.Identity, name string, endpoints []string, ttl time.Duration, now time.Time) (string, error) {
	if id == nil || len(id.EdPriv) != ed25519.PrivateKeySize || len(id.EdPub) != ed25519.PublicKeySize {
		return "", errors.New("invite: no identity")
	}
	if identity.NodeIDFromEdPub(id.EdPub) != id.NodeID {
		return "", errors.New("invite: identity node id does not match its key")
	}
	if !bytes.Equal(id.EdPriv.Public().(ed25519.PublicKey), id.EdPub) {
		return "", errors.New("invite: identity keys do not match")
	}
	if id.WGPub == [32]byte{} {
		return "", errors.New("invite: zero wireguard key")
	}
	if ttl < k.minTTL || ttl > k.maxTTL {
		return "", fmt.Errorf("invite: ttl must be between %s and %s", k.minTTL, k.maxTTL)
	}
	clean := protocol.SanitizeText(name, protocol.MaxNameRunes, false)
	if clean == "" {
		return "", errors.New("invite: empty name")
	}
	eps := make([]string, 0, len(endpoints))
	seen := make(map[string]bool, len(endpoints))
	for _, ep := range endpoints {
		if err := ValidateEndpoint(ep); err != nil {
			return "", err
		}
		if seen[ep] {
			continue
		}
		seen[ep] = true
		eps = append(eps, ep)
	}
	if len(eps) > MaxEndpoints {
		return "", fmt.Errorf("invite: too many endpoints (max %d)", MaxEndpoints)
	}
	inv := Invite{
		Version:   Version,
		Name:      clean,
		NodeID:    id.NodeID,
		EdPub:     identity.EncodeKey(id.EdPub),
		WGPub:     identity.EncodeKey(id.WGPub[:]),
		Endpoints: eps,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
	}
	if inv.IssuedAt <= 0 {
		return "", errors.New("invite: bad clock")
	}
	payload, err := json.Marshal(&inv)
	if err != nil {
		return "", fmt.Errorf("invite: encode: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(id.EdPriv, []byte(k.signContext+payloadB64))
	code := k.prefix + payloadB64 + "." + base64.RawURLEncoding.EncodeToString(sig)
	if len(code) > MaxCodeLen {
		return "", errors.New("invite: code too long")
	}
	return code, nil
}

// Parse は招待コードを読み、署名・ノード ID と鍵の一致・期限・各項目の形を確かめる。
// 前後の空白・改行（貼り付けたときに付くもの）は無視する。返す Invite の Name は SanitizeText 済み。
func Parse(code string, now time.Time) (*Invite, error) {
	return parse(inviteKind, code, now)
}

// ParseCard は公開カードを読む。確かめることは Parse と同じで、期限の幅は CardTTL まで。
// 招待コードはカードとして読めない（頭と署名の文脈が違う）。
func ParseCard(code string, now time.Time) (*Invite, error) {
	return parse(cardKind, code, now)
}

func parse(k codeKind, code string, now time.Time) (*Invite, error) {
	if len(code) > MaxCodeLen {
		return nil, invalid("code too long")
	}
	code = strings.Trim(code, " \t\r\n")
	if !strings.HasPrefix(code, k.prefix) {
		return nil, invalid("missing %q prefix", k.prefix)
	}
	parts := strings.Split(code[len(k.prefix):], ".")
	if len(parts) != 2 {
		return nil, invalid("code must have 3 dot-separated parts")
	}
	payloadB64, sigB64 := parts[0], parts[1]
	if !isB64URL(payloadB64) || !isB64URL(sigB64) {
		return nil, invalid("bad base64url")
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(payloadB64)
	if err != nil {
		return nil, invalid("bad payload encoding")
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, invalid("bad signature encoding")
	}

	// 項目の名前は大文字・小文字まで正確に、1 回ずつだけ（Go の encoding/json は大文字・小文字を区別せず、
	// 同じ名前は後のものを使うので、"node_id" と "NODE_ID" を両方入れると、ブラウザー（JSON.parse）と edge で
	// 読む値が食い違う。画面で確かめたノード ID と違う鍵を登録させないよう、そういう招待は断る）
	if err := checkPayloadKeys(payload); err != nil {
		return nil, err
	}
	var inv Invite
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&inv); err != nil {
		return nil, invalid("bad payload json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid("trailing data after payload json")
	}
	if inv.Version != Version {
		return nil, invalid("unsupported version %d", inv.Version)
	}

	// 署名を確かめるまで、ほかの項目は信用しない
	ed, err := identity.DecodeEdPub(inv.EdPub)
	if err != nil || identity.EncodeKey(ed) != inv.EdPub {
		return nil, invalid("bad ed25519 key")
	}
	if !ed25519.Verify(ed, []byte(k.signContext+payloadB64), sig) {
		return nil, invalid("bad signature")
	}
	if !identity.ValidNodeID(inv.NodeID) || identity.NodeIDFromEdPub(ed) != inv.NodeID {
		return nil, invalid("node id does not match ed25519 key")
	}
	wg, err := identity.DecodeKey32(inv.WGPub)
	if err != nil || identity.EncodeKey(wg[:]) != inv.WGPub {
		return nil, invalid("bad wireguard key")
	}
	if wg == [32]byte{} {
		return nil, invalid("zero wireguard key")
	}

	inv.Name = protocol.SanitizeText(inv.Name, protocol.MaxNameRunes, false)
	if inv.Name == "" {
		return nil, invalid("empty name")
	}
	if len(inv.Endpoints) > MaxEndpoints {
		return nil, invalid("too many endpoints (max %d)", MaxEndpoints)
	}
	seen := make(map[string]bool, len(inv.Endpoints))
	for _, ep := range inv.Endpoints {
		if err := ValidateEndpoint(ep); err != nil {
			return nil, err
		}
		if seen[ep] {
			return nil, invalid("duplicate endpoint")
		}
		seen[ep] = true
	}
	if inv.Endpoints == nil {
		inv.Endpoints = []string{}
	}

	// 期限（両方とも正なので引き算はあふれない）
	nowUnix := now.Unix()
	if inv.IssuedAt <= 0 || inv.ExpiresAt <= 0 {
		return nil, invalid("bad timestamps")
	}
	if inv.IssuedAt > nowUnix+int64(MaxClockSkew/time.Second) {
		return nil, invalid("issued in the future")
	}
	if inv.ExpiresAt <= nowUnix {
		return nil, invalid("expired")
	}
	if inv.ExpiresAt <= inv.IssuedAt || inv.ExpiresAt-inv.IssuedAt > int64(k.maxTTL/time.Second) {
		return nil, invalid("bad validity period")
	}
	return &inv, nil
}

// payloadKeys は招待の JSON の項目の名前（Invite の json タグと同じ）。
var payloadKeys = map[string]bool{"v": true, "name": true, "node_id": true, "ed": true, "wg": true, "ep": true, "iat": true, "exp": true}

// checkPayloadKeys は招待の JSON がオブジェクト 1 つで、項目の名前が payloadKeys のどれかと正確に同じで、
// 重なっていないことを確かめる（値の形は後の Decode が確かめる）。
func checkPayloadKeys(payload []byte) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return invalid("bad payload json")
	}
	seen := make(map[string]bool, len(payloadKeys))
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return invalid("bad payload json")
		}
		k, ok := t.(string)
		if !ok || !payloadKeys[k] {
			return invalid("bad payload json: unknown field")
		}
		if seen[k] {
			return invalid("bad payload json: duplicate field")
		}
		seen[k] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return invalid("bad payload json")
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return invalid("bad payload json")
	}
	if _, err := dec.Token(); err != io.EOF {
		return invalid("trailing data after payload json")
	}
	return nil
}

// PublicKeys は Parse 済みの招待の鍵（Ed25519 と WireGuard）を返す。
func (inv *Invite) PublicKeys() (ed25519.PublicKey, [32]byte, error) {
	var zero [32]byte
	ed, err := identity.DecodeEdPub(inv.EdPub)
	if err != nil {
		return nil, zero, invalid("bad ed25519 key")
	}
	wg, err := identity.DecodeKey32(inv.WGPub)
	if err != nil {
		return nil, zero, invalid("bad wireguard key")
	}
	return ed, wg, nil
}

// TunnelIP は招待の相手のトンネルの中のアドレス（WireGuard の鍵から決まる）。
func (inv *Invite) TunnelIP() (netip.Addr, error) {
	_, wg, err := inv.PublicKeys()
	if err != nil {
		return netip.Addr{}, err
	}
	return identity.TunnelIPFromWGPub(wg), nil
}

// isB64URL は s が空でなく、base64url（パディングなし）の文字だけか確かめる
// （標準の復号器は改行を読み飛ばすので、先に弾く）。
func isB64URL(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ValidateEndpoint は "udp://host:port" / "tcp://host:port" の形を確かめる
// （host は IPv4・[IPv6]・ホスト名（RFC 1123、253 文字まで）、port は 1〜65535）。
// 利用者情報・パス・クエリ・フラグメント・IPv6 のゾーンは誤り。宛先にならないアドレス
// （0.0.0.0・::・マルチキャスト・255.255.255.255）も誤り。ホスト名のいちばん右のラベルは英字で始まること
// （"127.1" や "1.0x1" のように、解決器によって IP と読まれる名前を弾く）。
//
// "wss://host[:port]/path" も受ける（https の入口の後ろの WebSocket。Docs/AuroraLink.md 4.3.1）。port の既定は 443、
// path は "/" で始まる 128 文字までで、区切りごとに英数字と "-" "." "_" "~"（空の区切り・"."・".."・末尾の "/"・クエリなし）。
// host と port の決まりは上と同じ。
func ValidateEndpoint(ep string) error {
	if len(ep) > MaxEndpointLen {
		return invalid("endpoint too long")
	}
	if rest, ok := strings.CutPrefix(ep, "wss://"); ok {
		i := strings.IndexByte(rest, '/')
		if i <= 0 {
			return invalid("wss endpoint needs host and path")
		}
		hostport, path := rest[:i], rest[i:]
		if !validWSPath(path) {
			return invalid("bad wss path")
		}
		switch {
		case strings.HasPrefix(hostport, "["):
			if strings.HasSuffix(hostport, "]") {
				hostport += ":443"
			}
		case strings.IndexByte(hostport, ':') < 0:
			hostport += ":443"
		}
		return ValidateEndpoint("tcp://" + hostport)
	}
	var hostport string
	switch {
	case strings.HasPrefix(ep, "udp://"):
		hostport = ep[len("udp://"):]
	case strings.HasPrefix(ep, "tcp://"):
		hostport = ep[len("tcp://"):]
	default:
		return invalid("endpoint scheme must be udp://, tcp:// or wss://")
	}
	if strings.ContainsAny(hostport, "/?#@%\\ ") {
		return invalid("endpoint must be host:port only")
	}

	var host, port string
	if strings.HasPrefix(hostport, "[") {
		end := strings.IndexByte(hostport, ']')
		if end < 0 || end+1 >= len(hostport) || hostport[end+1] != ':' {
			return invalid("bad bracketed ipv6 endpoint")
		}
		host, port = hostport[1:end], hostport[end+2:]
		a, err := netip.ParseAddr(host)
		if err != nil || !a.Is6() || a.Zone() != "" {
			return invalid("bad ipv6 address")
		}
		if err := checkAddr(a); err != nil {
			return err
		}
	} else {
		i := strings.LastIndexByte(hostport, ':')
		if i < 0 {
			return invalid("endpoint without port")
		}
		host, port = hostport[:i], hostport[i+1:]
		if strings.IndexByte(host, ':') >= 0 {
			return invalid("ipv6 address must be in brackets")
		}
		if a, err := netip.ParseAddr(host); err == nil {
			if !a.Is4() {
				return invalid("bad ipv4 address")
			}
			if err := checkAddr(a); err != nil {
				return err
			}
		} else if !validHostname(host) {
			return invalid("bad host name")
		}
	}

	if len(port) == 0 || len(port) > 5 || port[0] == '0' {
		return invalid("bad port")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return invalid("bad port")
		}
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return invalid("bad port")
	}
	return nil
}

// checkAddr は宛先にならないアドレスを弾く。
func checkAddr(a netip.Addr) error {
	a = a.Unmap()
	if a.IsUnspecified() || a.IsMulticast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return invalid("endpoint address is not a unicast address")
	}
	return nil
}

// validHostname は RFC 1123 のホスト名（ラベルは英数字とハイフン、1〜63 文字、端はハイフンでない、
// 全体で 253 文字まで、末尾の "." なし）で、いちばん右のラベルが英字で始まるかを確かめる。
func validHostname(h string) bool {
	if h == "" || len(h) > MaxHostnameLen {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	top := labels[len(labels)-1][0]
	return top >= 'a' && top <= 'z' || top >= 'A' && top <= 'Z'
}

// validWSPath は wss の接続先のパスの形（tcpbind.ValidWSPath と同じ決まり）。
func validWSPath(p string) bool {
	if len(p) < 2 || len(p) > 128 || p[0] != '/' {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
				return false
			}
		}
	}
	return true
}
