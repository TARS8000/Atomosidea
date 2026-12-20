package protocol

// 音楽（music-service。Docs/AuroraLink.md 4.16）の約束事：パス・JSON の形・上限。
//
// 外に見せるのは「ログインしていない人に見えて、投稿者か管理者がほかの鯖に見せる印（aurora_share）を付けた曲」だけ：
// 題・アーティスト・説明・投稿日・長さ・ジャケットの有無と、ジャケット・HLS（音声）。投稿者 ID・チーム・
// 処理の詳細・ファイル名（cover_path・playlist_path）は出さない。
//
// 音楽は動画の「見せる・見る」（share_enabled・allow_share／allow_view）に従う。音楽を知らない古い版の相手に
// music/... を送ると unknown_path の点数にされるので、相手が hello・心拍で music:true を送ってきたときだけ取りに行く（4.16.1）。

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxMusicListItems は音楽の一覧の件数の上限（動画と同じ）。
	MaxMusicListItems = MaxListItems
	// MaxArtistRunes はアーティスト名の上限。
	MaxArtistRunes = 200
	// MaxMusicDurationSeconds は長さとして受ける上限（範囲の外・NaN は 0 ＝分からない）。
	MaxMusicDurationSeconds = 7 * 24 * 3600
)

var (
	// MusicIDRe は Atomosidea の曲 ID（music-api の generateRandomID は 16 進の小文字 10 文字。nginx の形に合わせて英小文字と数字）。
	MusicIDRe = regexp.MustCompile(`^[a-z0-9]{10}$`)
	// MusicHLSPathRe は曲 ID の下の HLS のファイル（music-api の transcode.go が作る形だけ：マスター playlist.m3u8、
	// 音質ごとの "<kbps>k/playlist.m3u8"・"<kbps>k/segment%03d.ts"）。
	MusicHLSPathRe = regexp.MustCompile(`^(playlist\.m3u8|[0-9]{2,4}k/(playlist\.m3u8|segment[0-9]{3,6}\.ts))$`)
)

// IsMusic は音楽の種類か。
func (k Kind) IsMusic() bool {
	switch k {
	case KindMusicList, KindMusicDetail, KindMusicCover, KindMusicPlaylist, KindMusicSegment:
		return true
	}
	return false
}

// Music は外に見せてよい曲の項目だけ。
type Music struct {
	ID              string  `json:"id"`
	Title           string  `json:"title"`
	Artist          string  `json:"artist"`
	Description     string  `json:"description"`
	CreatedAt       string  `json:"created_at"` // RFC3339
	DurationSeconds float64 `json:"duration_seconds"`
	HasCover        bool    `json:"has_cover"`
}

// MusicList は GET /aurora/v1/music の応答。
type MusicList struct {
	Music []Music `json:"music"`
}

// parseMusicRoute は "music/{id}"・"music/{id}/cover"・"music/{id}/hls/{path}" を読む。music/ の形でなければ isMusic=false。
func parseMusicRoute(rest string) (r Route, ok bool, isMusic bool) {
	const mp = "music/"
	if !strings.HasPrefix(rest, mp) {
		return Route{}, false, false
	}
	tail := rest[len(mp):]
	if len(tail) < 10 || !MusicIDRe.MatchString(tail[:10]) {
		return Route{}, false, true
	}
	id := tail[:10]
	tail = tail[10:]
	switch {
	case tail == "":
		return Route{Kind: KindMusicDetail, MusicID: id}, true, true
	case tail == "/cover":
		return Route{Kind: KindMusicCover, MusicID: id}, true, true
	case strings.HasPrefix(tail, "/hls/"):
		p := tail[len("/hls/"):]
		if !MusicHLSPathRe.MatchString(p) {
			return Route{}, false, true
		}
		if strings.HasSuffix(p, ".m3u8") {
			return Route{Kind: KindMusicPlaylist, MusicID: id, HLSPath: p}, true, true
		}
		return Route{Kind: KindMusicSegment, MusicID: id, HLSPath: p}, true, true
	}
	return Route{}, false, true
}

// Clean は Music を整え（文字列を SanitizeText）、形を確かめる。created_at が MaxFutureSkew より先なら今の時刻に直す。
func (m *Music) Clean() error {
	_, err := m.clean(nowFunc())
	return err
}

func (m *Music) clean(now time.Time) (future bool, err error) {
	if !MusicIDRe.MatchString(m.ID) {
		return false, errors.New("protocol: bad music id")
	}
	m.Title = SanitizeText(m.Title, MaxTitleRunes, false)
	m.Artist = SanitizeText(m.Artist, MaxArtistRunes, false)
	m.Description = SanitizeText(m.Description, MaxDescRunes, true)
	if m.Title == "" {
		m.Title = "(無題)"
	}
	// NaN は比較がすべて偽になるので、範囲の内側にあることを確かめる
	if !(m.DurationSeconds >= 0 && m.DurationSeconds <= MaxMusicDurationSeconds) {
		m.DurationSeconds = 0
	}
	m.CreatedAt, future, err = cleanTime(m.CreatedAt, now)
	return future, err
}

// Clean は一覧の各項目を Clean し、件数の上限と ID の重複を確かめる。どれかが誤りなら一覧全体が誤り。
// created_at が MaxFutureSkew より先の項目は落とす。
func (l *MusicList) Clean() error {
	if len(l.Music) > MaxMusicListItems {
		return errors.New("protocol: too many music")
	}
	now := nowFunc()
	seen := make(map[string]bool, len(l.Music))
	out := l.Music[:0]
	for i := range l.Music {
		m := l.Music[i]
		future, err := m.clean(now)
		if err != nil {
			return err
		}
		if seen[m.ID] {
			return errors.New("protocol: duplicate music id")
		}
		seen[m.ID] = true
		if future {
			continue
		}
		out = append(out, m)
	}
	clear(l.Music[len(out):])
	l.Music = out
	if l.Music == nil {
		l.Music = []Music{}
	}
	return nil
}

// DecodeMusicList は音楽の一覧の JSON を、要素を 1 つずつ読みながら読む（Clean はしない）。
func DecodeMusicList(body []byte) (MusicList, error) {
	ms, err := decodeListObject[Music](body, "music", MaxMusicListItems)
	if err != nil {
		return MusicList{}, err
	}
	return MusicList{Music: ms}, nil
}

// MarshalMusicList は一覧を JSON にし、max バイトに収める（後ろ＝古いものから落とす。MarshalVideoList と同じ）。
func MarshalMusicList(l MusicList, max int) ([]byte, int, error) {
	return marshalListObject("music", l.Music, max)
}
