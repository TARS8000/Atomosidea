package protocol

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

const testMusicID = "0a1b2c3d4e"

func TestMusicRoutes(t *testing.T) {
	for _, c := range []struct {
		rest string
		want Route
	}{
		{"music", Route{Kind: KindMusicList}},
		{"music/" + testMusicID, Route{Kind: KindMusicDetail, MusicID: testMusicID}},
		{"music/" + testMusicID + "/cover", Route{Kind: KindMusicCover, MusicID: testMusicID}},
		{"music/" + testMusicID + "/hls/playlist.m3u8", Route{Kind: KindMusicPlaylist, MusicID: testMusicID, HLSPath: "playlist.m3u8"}},
		{"music/" + testMusicID + "/hls/64k/playlist.m3u8", Route{Kind: KindMusicPlaylist, MusicID: testMusicID, HLSPath: "64k/playlist.m3u8"}},
		{"music/" + testMusicID + "/hls/256k/segment000.ts", Route{Kind: KindMusicSegment, MusicID: testMusicID, HLSPath: "256k/segment000.ts"}},
		{"music/" + testMusicID + "/hls/1024k/segment123456.ts", Route{Kind: KindMusicSegment, MusicID: testMusicID, HLSPath: "1024k/segment123456.ts"}},
	} {
		r, ok := ParsePeerPath(c.rest)
		if !ok || r != c.want {
			t.Fatalf("%s: %+v %v", c.rest, r, ok)
		}
		if r.Rest() != c.rest || r.Path() != PathPrefix+c.rest || r.Method() != "GET" || !r.Kind.IsMusic() || r.MaxBytes() <= 0 {
			t.Fatalf("%s: rest %q", c.rest, r.Rest())
		}
		if r.Kind.IsApp() || r.Kind.IsTeam() {
			t.Fatalf("%s: wrong family", c.rest)
		}
	}
	for _, bad := range []string{
		"music/", "music/ABCDEFGHIJ", "music/0a1b2c3d4", "music/0a1b2c3d4e5", "music/" + testMusicID + "/",
		"music/" + testMusicID + "/thumbnail", "music/" + testMusicID + "/hls/360p/playlist.m3u8",
		"music/" + testMusicID + "/hls/64k/segment1.ts", "music/" + testMusicID + "/hls/64K/segment000.ts",
		"music/" + testMusicID + "/hls/../playlist.m3u8", "music/" + testMusicID + "/hls/64k/../x.ts",
		"music/" + testMusicID + "/hls/k/playlist.m3u8", "music/" + testMusicID + "/hls/12345k/playlist.m3u8",
		"music/" + testMusicID + "/cover/x", "musics", "music/" + testMusicID + "/hls/%2e%2e/x",
	} {
		if r, ok := ParsePeerPath(bad); ok {
			t.Fatalf("accepted %q: %+v", bad, r)
		}
	}
	// 種類ごとの決まり
	if (Route{Kind: KindMusicList}).ContentType() != "application/json; charset=utf-8" ||
		(Route{Kind: KindMusicPlaylist}).ContentType() != "application/vnd.apple.mpegurl" ||
		(Route{Kind: KindMusicSegment}).ContentType() != "video/mp2t" ||
		(Route{Kind: KindMusicCover}).ContentType() != "" {
		t.Fatal("content types")
	}
	if (Route{Kind: KindMusicCover}).MaxBytes() != MaxThumbnailBytes || (Route{Kind: KindMusicSegment}).MaxBytes() != MaxSegmentBytes ||
		(Route{Kind: KindMusicPlaylist}).MaxBytes() != MaxPlaylistBytes || (Route{Kind: KindMusicList}).MaxBytes() != MaxJSONBytes {
		t.Fatal("max bytes")
	}
	for k, s := range map[Kind]string{KindMusicList: "music_list", KindMusicDetail: "music_detail", KindMusicCover: "music_cover",
		KindMusicPlaylist: "music_playlist", KindMusicSegment: "music_segment"} {
		if k.String() != s {
			t.Fatalf("%d: %s", k, k.String())
		}
	}
	if KindVideoList.IsMusic() || KindSegment.IsMusic() {
		t.Fatal("video is not music")
	}
}

func TestMusicClean(t *testing.T) {
	m := Music{ID: testMusicID, Title: " \u202e曲\x00 ", Artist: "歌\n手", Description: "a\r\nb", CreatedAt: "2026-12-01T10:00:00.5+09:00",
		DurationSeconds: math.NaN()}
	if err := m.Clean(); err != nil {
		t.Fatal(err)
	}
	if m.Title != "曲" || m.Artist != "歌 手" || m.Description != "a\nb" || m.CreatedAt != "2026-12-01T01:00:00Z" || m.DurationSeconds != 0 {
		t.Fatalf("%+v", m)
	}
	for _, d := range []float64{-1, math.Inf(1), MaxMusicDurationSeconds + 1} {
		m := Music{ID: testMusicID, CreatedAt: "2026-12-01T10:00:00Z", DurationSeconds: d}
		if m.Clean() != nil || m.DurationSeconds != 0 || m.Title != "(無題)" {
			t.Fatalf("%v: %+v", d, m)
		}
	}
	for _, bad := range []Music{{ID: "BAD", CreatedAt: "2026-12-01T10:00:00Z"}, {ID: testMusicID, CreatedAt: "x"}} {
		if bad.Clean() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	long := Music{ID: testMusicID, Artist: strings.Repeat("あ", MaxArtistRunes+10), CreatedAt: "2026-12-01T10:00:00Z"}
	if long.Clean() != nil || len([]rune(long.Artist)) != MaxArtistRunes {
		t.Fatal("artist not cut")
	}
}

func TestMusicListDecodeCleanMarshal(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	old := nowFunc
	nowFunc = func() time.Time { return now }
	defer func() { nowFunc = old }()
	body := `{"x":1,"music":[{"id":"aaaaaaaaa1","title":"a","created_at":"2026-12-01T00:00:00Z","duration_seconds":12,"has_cover":true,"secret":"s"},` +
		`{"id":"aaaaaaaaa2","title":"b","created_at":"2099-01-01T00:00:00Z"}]}`
	l, err := DecodeMusicList([]byte(body))
	if err != nil || len(l.Music) != 2 {
		t.Fatal(err)
	}
	if err := l.Clean(); err != nil || len(l.Music) != 1 || l.Music[0].ID != "aaaaaaaaa1" {
		t.Fatalf("%v %+v", err, l)
	}
	out, dropped, err := MarshalMusicList(l, MaxJSONBytes)
	if err != nil || dropped != 0 || strings.Contains(string(out), "secret") || !strings.HasPrefix(string(out), `{"music":[{"id":"aaaaaaaaa1"`) {
		t.Fatalf("%s", out)
	}
	var back MusicList
	if json.Unmarshal(out, &back) != nil || back.Music[0].DurationSeconds != 12 || !back.Music[0].HasCover {
		t.Fatalf("%s", out)
	}
	for _, bad := range []string{`[]`, `{"music":[1]}`, `{"music":[],"music":[]}`, `{"music":[` + strings.Repeat(`{},`, MaxMusicListItems) + `{}]}`, `{"music":[]}x`} {
		if _, err := DecodeMusicList([]byte(bad)); err == nil {
			t.Fatalf("accepted %.60q", bad)
		}
	}
	dup := MusicList{Music: []Music{{ID: "aaaaaaaaa1", CreatedAt: "2026-12-01T00:00:00Z"}, {ID: "aaaaaaaaa1", CreatedAt: "2026-12-01T00:00:00Z"}}}
	if dup.Clean() == nil {
		t.Fatal("duplicate accepted")
	}
	empty, err := DecodeMusicList([]byte(`{"music":null}`))
	if err != nil || empty.Music == nil {
		t.Fatal("null list")
	}
}

// 音楽を知らない古い版の相手は music を送らない（false）。新しい版は hello・心拍で送る。
func TestHelloSignalMusic(t *testing.T) {
	s, err := DecodeSignal([]byte(`{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"1","time":1,"music":true}`))
	if err != nil || !s.Music {
		t.Fatalf("%v %+v", err, s)
	}
	s, err = DecodeSignal([]byte(`{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"1","time":1}`))
	if err != nil || s.Music {
		t.Fatalf("old heartbeat: %v %+v", err, s)
	}
	b, _ := json.Marshal(Hello{Protocol: ProtocolVersion, NodeID: strings.Repeat("a", 32), Status: StatusOK})
	if strings.Contains(string(b), "music") {
		t.Fatalf("music should be omitted when false: %s", b)
	}
	b, _ = json.Marshal(Hello{Protocol: ProtocolVersion, NodeID: strings.Repeat("a", 32), Status: StatusOK, Music: true})
	var h Hello
	if json.Unmarshal(b, &h) != nil || h.Clean() != nil || !h.Music {
		t.Fatalf("%s", b)
	}
}
