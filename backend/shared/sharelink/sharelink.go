// Package sharelink は「リンクを知っている人だけ」に見せる作品（プライベートリンク）の共通部品。
//
// 仕組み:
//   - videos / games / static_sites の share_token 列が NULL なら今までどおり（全体公開かチーム限定）。
//     値があれば「リンク限定」で、どの一覧（全体・チーム・検索・Aurora-Link）にも出さない。
//   - 詳細 API（GET /api/<種類>/:id）は、投稿者以外には ?share=<share_token> が一致したときだけ返す
//     （一致しなければ存在を明かさないよう 404）。チーム限定の作品でも、投稿者が渡したリンクがあれば見られる。
//   - 投稿者は PUT /api/<種類>/:id/share でリンク限定の入り切りと、リンクの作り直し（古いリンクを無効にする）ができる。
//
// 注意: 動画の HLS・ゲームと静的サイトのサブドメイン・サムネイルは nginx が MinIO から直接配信しており、
// ここでは守れない（チーム限定と同じ。作品 ID を知っていれば中身は取れる）。リンクを作り直しても、
// すでに作品 ID を知っている人が中身を取るのは止められない。
package sharelink

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"regexp"
)

// SchemaSQL は share_token 列を足す SQL。share_token を読むサービスが起動時に流す（何度流してもよい）。
// 3 つのテーブルすべてに足すのは、どのサービスが先に起動しても一覧の条件（share_token IS NULL）が通るようにするため。
var SchemaSQL = []string{
	`ALTER TABLE public.videos ADD COLUMN IF NOT EXISTS share_token VARCHAR(64)`,
	`ALTER TABLE public.games ADD COLUMN IF NOT EXISTS share_token VARCHAR(64)`,
	`ALTER TABLE public.static_sites ADD COLUMN IF NOT EXISTS share_token VARCHAR(64)`,
}

// tokenBytes はトークンの乱数の長さ（192 ビット。base64url で 32 文字）。
const tokenBytes = 24

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

// NewToken は新しい共有トークンを作る。
func NewToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("sharelink: failed to read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Matches は、保存しているトークン stored（NULL なら nil）と、閲覧者が渡した given が一致するかを返す。
// stored が無い・given の形が違うときは false。比較は一定時間で行う。
func Matches(stored *string, given string) bool {
	if stored == nil || *stored == "" || !tokenPattern.MatchString(given) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(*stored), []byte(given)) == 1
}

// WantsPrivate はアップロードのフォームの visibility の値がリンク限定を表すかを返す。
func WantsPrivate(visibility string) bool {
	return visibility == "private"
}

// Request は PUT /api/<種類>/:id/share の本文。
//   - Private: true でリンク限定にする（まだトークンが無ければ作る）。false で解除する（トークンを消す）。
//   - Regenerate: true ならトークンを作り直す（古いリンクは使えなくなる）。Private が true のときだけ効く。
type Request struct {
	Private    *bool `json:"private"`
	Regenerate bool  `json:"regenerate"`
}

// Response は PUT /api/<種類>/:id/share の応答。
type Response struct {
	IsPrivate  bool   `json:"is_private"`
	ShareToken string `json:"share_token,omitempty"`
}

// NextToken は current（今のトークン。無ければ nil）と依頼 req から、保存すべきトークンを返す（nil なら NULL にする）。
func NextToken(current *string, req Request) (*string, error) {
	if req.Private == nil || !*req.Private {
		return nil, nil
	}
	if current != nil && *current != "" && !req.Regenerate {
		return current, nil
	}
	t, err := NewToken()
	if err != nil {
		return nil, err
	}
	return &t, nil
}
