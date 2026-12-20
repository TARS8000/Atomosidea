package main

// 音楽（music-api。Docs/AuroraLink.md 4.16）。本物と同じパス・同じ形で返す：
//
//	GET /api/music?q=&aurora=1              一覧（匿名なので公開・チームなしだけ。題かアーティストの部分一致。新しい順 50 件。
//	                                        aurora=1 なら印の付いたものだけ）
//	GET /api/music/{id}                     詳細（匿名：公開・チームなし以外は 404。印が無くても 200）
//	GET /api/music/{id}/stream/{path...}    HLS（nginx → MinIO と同じく、公開でない曲のものも返す）
//	GET /api/music/{id}/cover/{name}        ジャケット（nginx → MinIO。同じく公開を確かめない）
//
// HLS は music-api の transcode.go と同じ形（マスター → "<kbps>k/playlist.m3u8" → "<kbps>k/segment%03d.ts"）。
// FAKESITE_MODE が evil の鯖は曲を持たない。

import (
	_ "embed"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// siteMusic は 1 曲と、そのファイル一式。
type siteMusic struct {
	Slot        string
	ID          string
	Title       string
	Artist      string
	Desc        string
	Status      string
	Team        string
	CreatedAt   time.Time
	Duration    float64
	CoverPath   string // "" ならジャケットなし
	Cover       *file
	AuroraShare bool // 起動時の印（manifest 用。今の値は site.share）
	Files       map[string]*file
}

// musicProfiles は fakesite が作る音質（music-api の 64k/128k/256k のうち 2 つ）。
var musicProfiles = []int{64, 128}

// 曲の中身は本物の音（tone/ の 2 つのセグメント。ブラウザで鳴らして確かめられるように）。8 秒の 2 音を交互に鳴らす音で、
// music-api と同じ AAC-LC・ステレオ・44.1 kHz の MPEG-TS（小さくするため 32 kbps。両方の音質・全部の曲で同じバイト）。
// 作り方（music-api のイメージの ffmpeg）：
//
//	ffmpeg -f lavfi -i "aevalsrc=0.2*sin(2*PI*(440+110*lt(mod(t\,2)\,1))*t):s=44100:d=8,afade=t=in:d=0.05,afade=t=out:st=7.3:d=0.7" \
//	  -c:a aac -profile:a aac_low -ac 2 -ar 44100 -b:a 32k -map_metadata -1 \
//	  -f hls -hls_time 6 -hls_playlist_type vod -hls_segment_filename "segment%03d.ts" playlist.m3u8
var (
	//go:embed tone/segment000.ts
	toneSegment0 []byte
	//go:embed tone/segment001.ts
	toneSegment1 []byte
)

// musicMediaPlaylist は上の ffmpeg が書いたプレイリストそのもの。
const musicMediaPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
	"#EXTINF:6.013967,\nsegment000.ts\n#EXTINF:2.009444,\nsegment001.ts\n#EXT-X-ENDLIST\n"

const musicDuration = 8.023411

func musicID(name, slot string) string { return videoID(name, "music/"+slot) }

// musicHLS は music-api の形の HLS 一式（中身は tone/ の本物の音）。
func musicHLS() map[string]*file {
	var master strings.Builder
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	files := map[string]*file{}
	for _, kbps := range musicProfiles {
		dir := fmt.Sprintf("%dk", kbps)
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=\"mp4a.40.2\"\n%s/playlist.m3u8\n", kbps*1000, dir)
		files[dir+"/playlist.m3u8"] = m3u8(musicMediaPlaylist)
		files[dir+"/segment000.ts"] = ts(toneSegment0)
		files[dir+"/segment001.ts"] = ts(toneSegment1)
	}
	files["playlist.m3u8"] = m3u8(master.String())
	return files
}

// json は music-api の Music と同じ形（外に出してはいけない項目も入れる：core が落とすかを見る）。
func (m *siteMusic) json(share bool, admin bool) map[string]any {
	details := ""
	if admin {
		details = "internal: minio music/" + m.ID
	}
	return map[string]any{
		"id": m.ID, "title": m.Title, "artist": m.Artist, "description": m.Desc,
		"uploader_id": "00000000-0000-4000-8000-000000000001", "team_id": m.Team, "status": m.Status,
		"processing_details": details, "playlist_path": "/api/music/" + m.ID + "/stream/playlist.m3u8",
		"cover_path": m.CoverPath, "duration_seconds": m.Duration, "cover_scanning": false,
		"created_at": m.CreatedAt, "aurora_share": share,
	}
}

func (m *siteMusic) anonymous() bool { return m.Status == statusPublic && m.Team == "" }

func (s *site) newMusic() {
	s.musicByID = map[string]*siteMusic{}
	if s.mode != modeNormal {
		return
	}
	n := s.name
	type musicDef struct {
		slot, title, artist, desc, status, team string
		share, cover                            bool
		age                                     time.Duration
	}
	defs := []musicDef{
		{slot: "mpub", title: n + " 公開の曲", artist: n + " バンド", desc: n + " の曲です。\n二行目。", status: statusPublic, share: true, cover: true, age: time.Hour},
		{slot: "mpub2", title: n + " 夕焼けの歌", artist: "Sunset", status: statusPublic, share: true, age: 2 * time.Hour},
		{slot: "mnoshare", title: n + " 見せない曲", artist: n + " バンド", desc: "印なし", status: statusPublic, share: false, cover: true, age: 30 * time.Minute},
		{slot: "mpriv", title: n + " 非公開の曲", artist: "secret", status: statusPrivate, share: true, cover: true, age: 3 * time.Hour},
		{slot: "mteam", title: n + " チームの曲", artist: "team", status: statusPublic, team: teamID, share: true, age: 4 * time.Hour},
	}
	for _, d := range defs {
		id := musicID(n, d.slot)
		m := &siteMusic{
			Slot: d.slot, ID: id, Title: d.title, Artist: d.artist, Desc: d.desc, Status: d.status, Team: d.team,
			CreatedAt: baseTime.Add(-d.age), Duration: musicDuration, AuroraShare: d.share, Files: musicHLS(),
		}
		if d.cover {
			m.CoverPath = "/api/music/" + id + "/cover/" + videoID(n, "cover/"+d.slot) + "012345.jpg"
			m.Cover = rawFile("image/jpeg", photoJPEG(n+"/music/"+id))
		}
		if !d.share {
			s.share.set("music", id, false)
		}
		s.music = append(s.music, m)
		s.musicByID[id] = m
	}
	sort.SliceStable(s.music, func(i, j int) bool { return s.music[i].CreatedAt.After(s.music[j].CreatedAt) })
}

func (s *site) handleMusicList(w http.ResponseWriter, r *http.Request) {
	lq := strings.ToLower(r.URL.Query().Get("q"))
	only := wantsShared(r)
	out := []any{}
	for _, m := range s.music {
		if !m.anonymous() {
			continue
		}
		share := s.share.shared("music", m.ID)
		if only && !share {
			continue
		}
		if lq != "" && !strings.Contains(strings.ToLower(m.Title), lq) && !strings.Contains(strings.ToLower(m.Artist), lq) {
			continue
		}
		out = append(out, m.json(share, false))
		if len(out) == 50 {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *site) handleMusicDetail(w http.ResponseWriter, r *http.Request) {
	m := s.musicByID[r.PathValue("id")]
	if m == nil || (!m.anonymous() && !isAdmin(r)) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "music not found"})
		return
	}
	writeJSON(w, http.StatusOK, m.json(s.share.shared("music", m.ID), isAdmin(r)))
}

func (s *site) handleMusicStream(w http.ResponseWriter, r *http.Request) {
	m := s.musicByID[r.PathValue("id")]
	if m == nil {
		minioNotFound(w)
		return
	}
	f := m.Files[r.PathValue("path")]
	if f == nil {
		minioNotFound(w)
		return
	}
	serveFile(w, r, f)
}

func (s *site) handleMusicCover(w http.ResponseWriter, r *http.Request) {
	m := s.musicByID[r.PathValue("id")]
	if m == nil || m.Cover == nil || r.URL.Path != m.CoverPath {
		minioNotFound(w)
		return
	}
	serveFile(w, r, m.Cover)
}
