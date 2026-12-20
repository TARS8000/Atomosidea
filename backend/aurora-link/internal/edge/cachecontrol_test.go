package edge

import (
	"testing"

	"aurora-link/internal/protocol"
)

// 動画のマスタープレイリストだけは覚えさせない（相手が 360p で先に公開し、あとで画質を足して差し替えるため）。
func TestCacheControlFor(t *testing.T) {
	for _, tc := range []struct {
		route protocol.Route
		want  string
	}{
		{protocol.Route{Kind: protocol.KindPlaylist, HLSPath: "playlist.m3u8"}, "no-cache"},
		{protocol.Route{Kind: protocol.KindPlaylist, HLSPath: "360p/playlist.m3u8"}, "private, max-age=300"},
		{protocol.Route{Kind: protocol.KindSegment, HLSPath: "360p/segment001.ts"}, "private, max-age=300"},
		{protocol.Route{Kind: protocol.KindThumbnail}, "private, max-age=300"},
		{protocol.Route{Kind: protocol.KindVideoList}, "no-store"},
	} {
		if got := cacheControlFor(tc.route); got != tc.want {
			t.Errorf("cacheControlFor(%+v) = %q, want %q", tc.route, got, tc.want)
		}
	}
}
