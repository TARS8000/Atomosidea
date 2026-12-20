package siteclient

// 音楽（music-api。Docs/AuroraLink.md 4.16.4）。動画と同じく、この鯖の nginx の匿名の公開 API だけを読む：
//   - 一覧：GET /api/music?aurora=1&q=（匿名なら status='public' かつ team_id なし。aurora=1 で aurora_share の付いたものだけ。新しい順 50 件）
//   - 詳細：GET /api/music/<id>（匿名なら公開・チームなしだけ。違えば 404。aurora_share が付く）
//   - ジャケット：cover_path（"/api/music/<id>/cover/<名前>" の形だけ。nginx → MinIO）
//   - HLS：GET /api/music/<id>/stream/<path>（nginx → MinIO。ID を知っていれば読めてしまうので、必ず先に詳細で確かめる）
//
// 外に出すのは「公開・チームなし・aurora_share が true」の曲だけ（IsPublic）。一覧も各項目をもう一度確かめる。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"aurora-link/internal/protocol"
)

var musicCoverNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ValidMusicCoverPath は cover_path がその曲のジャケットの形（"/api/music/<id>/cover/<名前>"、名前は "."・".." でない）か。
func ValidMusicCoverPath(id, p string) bool {
	if !protocol.MusicIDRe.MatchString(id) {
		return false
	}
	name, ok := strings.CutPrefix(p, "/api/music/"+id+"/cover/")
	return ok && musicCoverNameRe.MatchString(name) && name != "." && name != ".."
}

// SiteMusic は music-api の応答のうち使う項目（uploader_id・processing_details・playlist_path などは読まない）。
type SiteMusic struct {
	ID              string    `json:"id"`
	Title           string    `json:"title"`
	Artist          string    `json:"artist"`
	Description     string    `json:"description"`
	TeamID          string    `json:"team_id"`
	Status          string    `json:"status"`
	CoverPath       string    `json:"cover_path"`
	DurationSeconds float64   `json:"duration_seconds"`
	CreatedAt       time.Time `json:"created_at"`
	// AuroraShare は投稿者か管理者が「ほかの鯖に見せる」印を付けたか（無い版の music-api なら false ＝出さない）
	AuroraShare bool `json:"aurora_share"`
}

// IsPublic はほかの鯖に見せてよい曲か（公開・チームなし・aurora_share）。
func (m SiteMusic) IsPublic() bool {
	return m.Status == StatusPublic && m.TeamID == "" && m.AuroraShare
}

// HasCover は外に出してよい形のジャケットがあるか。
func (m SiteMusic) HasCover() bool { return ValidMusicCoverPath(m.ID, m.CoverPath) }

// ToProtocol は外に見せる項目だけの protocol.Music にし、Clean する。
func (m SiteMusic) ToProtocol() (protocol.Music, error) {
	pm := protocol.Music{
		ID:              m.ID,
		Title:           m.Title,
		Artist:          m.Artist,
		Description:     m.Description,
		CreatedAt:       m.CreatedAt.UTC().Format(time.RFC3339),
		DurationSeconds: m.DurationSeconds,
		HasCover:        m.HasCover(),
	}
	if err := pm.Clean(); err != nil {
		return protocol.Music{}, err
	}
	return pm, nil
}

// ListMusic はほかの鯖に見せてよい曲の一覧（?aurora=1 で読み、各項目の status・team_id・aurora_share をもう一度確かめる。
// 形の違う項目・重複は落とす。100 件そろったら読むのをやめる）。
func (c *Client) ListMusic(ctx context.Context, q string) ([]protocol.Music, error) {
	if len(q) > protocol.MaxQueryRunes*4 || utf8.RuneCountInString(q) > protocol.MaxQueryRunes {
		return nil, errors.New("siteclient: query too long")
	}
	vals := url.Values{"aurora": {"1"}}
	if q != "" {
		vals.Set("q", q)
	}
	out := make([]protocol.Music, 0, 16)
	seen := map[string]bool{}
	err := c.streamArray(ctx, "/api/music", vals, MaxSiteJSONBytes, func(dec *json.Decoder) (bool, error) {
		var sm SiteMusic
		if err := dec.Decode(&sm); err != nil {
			return false, err
		}
		if !sm.IsPublic() || seen[sm.ID] {
			return true, nil
		}
		m, err := sm.ToProtocol()
		if err != nil || seen[m.ID] {
			return true, nil
		}
		seen[m.ID] = true
		out = append(out, m)
		return len(out) < protocol.MaxMusicListItems, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PublicMusic はほかの鯖に見せてよい曲 1 つ（公開でない・チームのもの・印が無い・無いものは ErrNotFound）。
func (c *Client) PublicMusic(ctx context.Context, id string) (SiteMusic, error) {
	if !protocol.MusicIDRe.MatchString(id) {
		return SiteMusic{}, ErrNotFound
	}
	var m SiteMusic
	err := c.getJSON(ctx, "/api/music/"+id, nil, "", MaxSiteJSONBytes, &m)
	var se *StatusError
	if errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusForbidden) {
		return SiteMusic{}, ErrNotFound
	}
	if err != nil {
		return SiteMusic{}, err
	}
	if m.ID != id || !m.IsPublic() {
		return SiteMusic{}, ErrNotFound
	}
	return m, nil
}

// OpenMusicHLS は曲の HLS のファイルを開く（呼び出し側が先に PublicMusic で確かめること）。size は分からなければ -1。
// 本文は上限（再生リスト 256 KiB・TS 64 MiB）を超えて読むと ErrTooLarge になる。
func (c *Client) OpenMusicHLS(ctx context.Context, id, hlsPath string) (body io.ReadCloser, size int64, err error) {
	if !protocol.MusicIDRe.MatchString(id) || !protocol.MusicHLSPathRe.MatchString(hlsPath) {
		return nil, 0, ErrNotFound
	}
	max := int64(protocol.MaxSegmentBytes)
	if strings.HasSuffix(hlsPath, ".m3u8") {
		max = protocol.MaxPlaylistBytes
	}
	return c.openStream(ctx, "/api/music/"+id+"/stream/"+hlsPath, max)
}

// OpenMusicCover は曲のジャケットを開く（coverPath はその曲の "/api/music/<id>/cover/..." の形だけ）。
func (c *Client) OpenMusicCover(ctx context.Context, id, coverPath string) (body io.ReadCloser, size int64, err error) {
	if !ValidMusicCoverPath(id, coverPath) {
		return nil, 0, ErrNotFound
	}
	return c.openStream(ctx, coverPath, protocol.MaxThumbnailBytes)
}
