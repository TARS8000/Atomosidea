// Package invite は Aurora-Link の招待コード（ノードの公開鍵と接続先を、そのノードの Ed25519 で署名したもの）を扱う。
//
// 形：  "aurora1." + base64url(JSON) + "." + base64url(Ed25519 署名)   （パディングなし）
// 署名の対象は "aurora-link/invite/v1\n" + base64url(JSON) のバイト列。
// 招待は「相手を自分の側に登録してよい」という意思表示で、両方が相手の招待を取り込んだときだけトンネルがつながる。
// 秘密は含まない（漏れても、こちらが相手を登録しない限り何もできない）が、取り込む側は表示されたノード ID を
// 別の手段（電話・対面など）で確かめるのが望ましい。
package invite

import (
	"time"

	"aurora-link/internal/identity"
)

const (
	Prefix     = "aurora1."
	MaxCodeLen = 4096
	MaxEndpoints = 4
	DefaultTTL = 7 * 24 * time.Hour
	MaxTTL     = 30 * 24 * time.Hour
)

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
// ttl が 0 なら DefaultTTL、MaxTTL を超えれば誤り。
func Create(id *identity.Identity, name string, endpoints []string, ttl time.Duration, now time.Time) (string, error) {
	panic("TODO")
}

// Parse は招待コードを読み、署名・ノード ID と鍵の一致・期限・各項目の形を確かめる。
func Parse(code string, now time.Time) (*Invite, error) {
	panic("TODO")
}

// ValidateEndpoint は "udp://host:port" / "tcp://host:port" の形を確かめる
// （host は IPv4・[IPv6]・ホスト名（RFC 1123、253 文字まで）、port は 1〜65535）。
func ValidateEndpoint(ep string) error {
	panic("TODO")
}
