package hls

import (
	"strings"
	"testing"
)

// music-api（backend/music-service/music-api/transcode.go の masterPlaylist と ffmpeg の -hls_playlist_type vod）が作る形。
const (
	musicMasterSrc = "#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.2\"\n64k/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\n128k/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=256000,CODECS=\"mp4a.40.2\"\n256k/playlist.m3u8\n"
	musicMediaSrc = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:6.000000,\nsegment000.ts\n#EXTINF:6.000000,\nsegment001.ts\n#EXTINF:2.345000,\nsegment002.ts\n#EXT-X-ENDLIST\n"
)

func TestMusicPlaylists(t *testing.T) {
	out, err := ValidatePlaylist([]byte(musicMasterSrc), MusicKindForPath("playlist.m3u8"))
	if err != nil || !strings.Contains(string(out), "256k/playlist.m3u8") {
		t.Fatalf("master: %v %s", err, out)
	}
	if again, err := ValidatePlaylist(out, MusicMaster); err != nil || string(again) != string(out) {
		t.Fatal("not idempotent")
	}
	out, err = ValidatePlaylist([]byte(musicMediaSrc), MusicKindForPath("128k/playlist.m3u8"))
	if err != nil || !strings.Contains(string(out), "segment002.ts") {
		t.Fatalf("media: %v %s", err, out)
	}
	// 動画のマスターに音楽の音質、音楽のマスターに動画の画質は入らない
	if _, err := ValidatePlaylist([]byte(musicMasterSrc), Master); err == nil {
		t.Fatal("music variants accepted as a video master")
	}
	for _, bad := range []string{
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/playlist.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n../64k/playlist.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://evil/64k/playlist.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n64k/segment000.ts\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,URI=\"x\"\n64k/playlist.m3u8\n",
		"#EXTM3U\n",
	} {
		if _, err := ValidatePlaylist([]byte(bad), MusicMaster); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	for path, want := range map[string]PlaylistKind{
		"playlist.m3u8": MusicMaster, "64k/playlist.m3u8": Media, "1024k/playlist.m3u8": Media,
		"64k/segment000.ts": 0, "360p/playlist.m3u8": 0, "../playlist.m3u8": 0, "": 0,
	} {
		if got := MusicKindForPath(path); got != want {
			t.Errorf("MusicKindForPath(%q) = %v want %v", path, got, want)
		}
	}
	if MusicMaster.String() != "music_master" {
		t.Error("String")
	}
}
