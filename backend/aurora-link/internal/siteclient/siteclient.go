// Package siteclient は、この鯖の Atomosidea の「誰でも見られる」API だけを使って、公開動画を読む。
//
// aurora-core は DB・MinIO・Redis の鍵を持たない。frontend（nginx）の公開 API に匿名で問い合わせるので、
// Aurora-Link で外に出せるのは「ログインしていない人に見えるもの」だけになる。
//   - 一覧：GET /api/videos?q=        （video-worker が status='public' かつ team_id IS NULL だけを返す）
//   - 詳細：GET /api/videos/<id>      （匿名なら public かつチームなしだけ。違えば 404）
//   - HLS ：GET /api/videos/<id>/stream/<path>（nginx → MinIO。ID を知っていれば読めてしまうので、必ず先に詳細で公開を確かめる）
//   - サムネイル：thumbnail_path（"/videos/thumbnails/<id>" の形だけ）
//   - 管理者の確認：GET /api/auth/me（利用者の Authorization ヘッダーをそのまま付ける）
package siteclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"aurora-link/internal/protocol"
)

// ErrNotFound は公開されていない・無い動画。
var ErrNotFound = errors.New("siteclient: not found")

// SiteVideo は video-worker の応答のうち使う項目。
type SiteVideo struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	ThumbnailPath string    `json:"thumbnail_path"`
	TeamID        string    `json:"team_id"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
}

// Me は /api/auth/me の応答のうち使う項目。
type Me struct {
	ID      string `json:"id"`
	IsAdmin bool   `json:"isAdmin"`
	Status  string `json:"status"`
}

// Client はこの鯖の公開 API の利用者。
type Client struct {
	BaseURL string // 例 "http://frontend:80"
	Host    string // Host ヘッダー（nginx の default_server に当たる名前。既定 "localhost"）
	HTTP    *http.Client
}

// New は Client を作る。
func New(baseURL, host string) *Client { panic("TODO") }

// ListPublic は公開動画の一覧（protocol.Video に詰め直し、status と team_id をもう一度確かめる）。
func (c *Client) ListPublic(ctx context.Context, q string) ([]protocol.Video, error) { panic("TODO") }

// PublicVideo は公開動画 1 本（公開でなければ ErrNotFound）。
func (c *Client) PublicVideo(ctx context.Context, id string) (SiteVideo, error) { panic("TODO") }

// OpenHLS は HLS のファイルを開く（呼び出し側が先に PublicVideo で確かめること）。size は分からなければ -1。
func (c *Client) OpenHLS(ctx context.Context, id, hlsPath string) (body io.ReadCloser, size int64, err error) {
	panic("TODO")
}

// OpenThumbnail はサムネイルを開く（thumbnailPath は "/videos/thumbnails/..." の形だけ）。
func (c *Client) OpenThumbnail(ctx context.Context, thumbnailPath string) (body io.ReadCloser, size int64, err error) {
	panic("TODO")
}

// Me は利用者の Authorization ヘッダーで /api/auth/me を呼ぶ（401 なら ErrNotFound 以外の誤り）。
func (c *Client) Me(ctx context.Context, authorization string) (Me, error) { panic("TODO") }
