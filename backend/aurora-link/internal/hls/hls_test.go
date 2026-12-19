package hls

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"aurora-link/internal/protocol"
)

// ffmpegMedia は video-upload-api と同じ引数（-hls_time 10 -hls_playlist_type vod
// -hls_segment_filename segment%03d.ts）で ffmpeg 8.1.4 が実際に書いたメディアの再生リスト。
const ffmpegMedia = "#EXTM3U\n" +
	"#EXT-X-VERSION:3\n" +
	"#EXT-X-TARGETDURATION:11\n" +
	"#EXT-X-MEDIA-SEQUENCE:0\n" +
	"#EXT-X-PLAYLIST-TYPE:VOD\n" +
	"#EXTINF:11.200000,\n" +
	"segment000.ts\n" +
	"#EXTINF:9.600000,\n" +
	"segment001.ts\n" +
	"#EXTINF:4.200000,\n" +
	"segment002.ts\n" +
	"#EXT-X-ENDLIST\n"

// ffmpegMediaShort は 0.3 秒の動画から同じ引数で作ったもの（TARGETDURATION が 0 になる）。
const ffmpegMediaShort = "#EXTM3U\n" +
	"#EXT-X-VERSION:3\n" +
	"#EXT-X-TARGETDURATION:0\n" +
	"#EXT-X-MEDIA-SEQUENCE:0\n" +
	"#EXT-X-PLAYLIST-TYPE:VOD\n" +
	"#EXTINF:0.320000,\n" +
	"segment000.ts\n" +
	"#EXT-X-ENDLIST\n"

// realMaster は video-upload-api の convertToHLS と同じ書き方のマスター。
func realMaster(heights ...int) string {
	bitrates := map[int][2]int{360: {800, 96}, 480: {1200, 128}, 720: {2000, 128}, 1080: {4000, 192}}
	s := "#EXTM3U\n#EXT-X-VERSION:3\n"
	for _, h := range heights {
		br := bitrates[h]
		s += fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%s\n%s/playlist.m3u8\n",
			(br[0]+br[1])*1000, fmt.Sprintf("%dx%d", (h*16)/9, h), fmt.Sprintf("%dp", h))
	}
	return s
}

// longMedia は n セグメントの VOD（ffmpeg の書き方。1000 本目からは 4 桁）。
func longMedia(n int, dur string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "#EXTINF:%s,\nsegment%03d.ts\n", dur, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func mustValid(t *testing.T, in string, kind PlaylistKind) string {
	t.Helper()
	out, err := ValidatePlaylist([]byte(in), kind)
	if err != nil {
		t.Fatalf("ValidatePlaylist(%s) error: %v\ninput:\n%s", kind, err, in)
	}
	again, err := ValidatePlaylist(out, kind)
	if err != nil {
		t.Fatalf("normalized output does not re-validate: %v\noutput:\n%s", err, out)
	}
	if !bytes.Equal(out, again) {
		t.Fatalf("normalization is not idempotent:\n%s\n---\n%s", out, again)
	}
	if !bytes.HasSuffix(out, []byte("\n")) || bytes.Contains(out, []byte("\r")) || bytes.Contains(out, []byte("\n\n")) {
		t.Fatalf("output is not canonical LF text: %q", out)
	}
	return string(out)
}

func TestValidatePlaylistValid(t *testing.T) {
	tests := []struct {
		name string
		kind PlaylistKind
		in   string
		want string // 空なら入力と同じ
	}{
		{name: "real master 4 variants", kind: Master, in: realMaster(360, 480, 720, 1080)},
		{name: "real master 1 variant", kind: Master, in: realMaster(360)},
		{name: "real master 2 variants", kind: Master, in: realMaster(360, 480)},
		// 先に 360p だけで公開し、後から残りの画質を足したマスターで上書きする（足す順は決まっていない）
		{name: "real master 360p then added variants out of order", kind: Master, in: realMaster(360, 1080, 720, 480)},
		{name: "real master 360p and 720p only", kind: Master, in: realMaster(360, 720)},
		{name: "ffmpeg media", kind: Media, in: ffmpegMedia},
		{name: "ffmpeg short media (targetduration 0)", kind: Media, in: ffmpegMediaShort},
		{name: "3 hours of segments (4 digit names)", kind: Media, in: longMedia(1080, "10.000000")},
		{name: "crlf", kind: Media, in: strings.ReplaceAll(ffmpegMedia, "\n", "\r\n"), want: ffmpegMedia},
		{name: "crlf master", kind: Master, in: strings.ReplaceAll(realMaster(360, 720), "\n", "\r\n"), want: realMaster(360, 720)},
		{name: "no trailing newline", kind: Media, in: strings.TrimSuffix(ffmpegMedia, "\n"), want: ffmpegMedia},
		{name: "empty lines dropped", kind: Media, in: strings.ReplaceAll(ffmpegMedia, "\n", "\n\n"), want: ffmpegMedia},
		{
			name: "extinf title dropped",
			kind: Media,
			in:   strings.Replace(ffmpegMedia, "#EXTINF:9.600000,", "#EXTINF:9.600000,some title, with comma", 1),
			want: ffmpegMedia,
		},
		{
			name: "integers normalized",
			kind: Media,
			in:   strings.Replace(strings.Replace(ffmpegMedia, "VERSION:3", "VERSION:03", 1), "SEQUENCE:0", "SEQUENCE:0000", 1),
			want: ffmpegMedia,
		},
		{
			name: "ffmpeg independent_segments + discont_start order",
			kind: Media,
			in: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
				"#EXT-X-DISCONTINUITY\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXTINF:10.000000,\nsegment000.ts\n" +
				"#EXT-X-DISCONTINUITY\n#EXTINF:5,\nsegment001.ts\n#EXT-X-ENDLIST\n",
			want: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
				"#EXT-X-DISCONTINUITY\n#EXTINF:10.000000,\nsegment000.ts\n" +
				"#EXT-X-DISCONTINUITY\n#EXTINF:5,\nsegment001.ts\n#EXT-X-ENDLIST\n",
		},
		{
			name: "event without endlist",
			kind: Media,
			in:   "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXTINF:10,\nsegment000.ts\n",
		},
		{
			name: "minimal media",
			kind: Media,
			in:   "#EXTM3U\n#EXT-X-TARGETDURATION:3600\n#EXTINF:3600.000000,\nsegment999999.ts\n",
		},
		{
			name: "master all attributes reordered",
			kind: Master,
			in: "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
				"#EXT-X-STREAM-INF:FRAME-RATE=29.970,CODECS=\"avc1.4d401f,mp4a.40.2\",RESOLUTION=640x360,AVERAGE-BANDWIDTH=800000,BANDWIDTH=0896000\n360p/playlist.m3u8\n",
			want: "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=896000,AVERAGE-BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.4d401f,mp4a.40.2\",FRAME-RATE=29.970\n360p/playlist.m3u8\n",
		},
		{
			name: "master without version",
			kind: Master,
			in:   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n2160p/playlist.m3u8\n",
		},
		{
			name: "master tags in any order before variants",
			kind: Master,
			in:   "#EXTM3U\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/playlist.m3u8\n",
			want: "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/playlist.m3u8\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mustValid(t, tc.in, tc.kind)
			want := tc.want
			if want == "" {
				want = tc.in
			}
			if got != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestValidatePlaylistInvalid(t *testing.T) {
	m := ffmpegMedia
	ma := realMaster(360, 480)
	replace := func(s, old, new string) string {
		if !strings.Contains(s, old) {
			panic("test: " + old + " not found")
		}
		return strings.Replace(s, old, new, 1)
	}
	seg := func(uri string) string { return replace(m, "segment001.ts", uri) }
	vari := func(uri string) string { return replace(ma, "480p/playlist.m3u8", uri) }
	streamInf := func(attrs string) string {
		return "#EXTM3U\n#EXT-X-STREAM-INF:" + attrs + "\n360p/playlist.m3u8\n"
	}
	beforeEnd := func(tag string) string { return replace(m, "#EXT-X-ENDLIST\n", tag+"\n#EXT-X-ENDLIST\n") }
	afterHeader := func(tag string) string {
		return replace(m, "#EXT-X-PLAYLIST-TYPE:VOD\n", "#EXT-X-PLAYLIST-TYPE:VOD\n"+tag+"\n")
	}

	tests := []struct {
		name string
		kind PlaylistKind
		in   string
	}{
		// 種類・大きさ
		{"kind 0", 0, m},
		{"kind 3", 3, m},
		{"empty", Media, ""},
		{"only newline", Media, "\n"},
		{"too large", Media, m + strings.Repeat("\n", protocol.MaxPlaylistBytes)},
		{"20001 segments", Media, longMedia(20001, "1")},
		{"master as media", Media, ma},
		{"media as master", Master, m},
		{"only extm3u", Media, "#EXTM3U\n"},
		{"only extm3u master", Master, "#EXTM3U\n"},

		// 1 行目・バイト
		{"no extm3u", Media, strings.TrimPrefix(m, "#EXTM3U\n")},
		{"empty line before extm3u", Media, "\n" + m},
		{"space before extm3u", Media, " " + m},
		{"lowercase extm3u", Media, "#extm3u" + strings.TrimPrefix(m, "#EXTM3U")},
		{"bom", Media, "\xef\xbb\xbf" + m},
		{"utf16 bom", Media, "\xff\xfe" + m},
		{"nul byte in uri", Media, seg("segment001.ts\x00")},
		{"nul byte line", Media, replace(m, "#EXT-X-ENDLIST", "\x00\n#EXT-X-ENDLIST")},
		{"tab", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.600000,\t")},
		{"del", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.600000,\x7f")},
		{"utf-8 title", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.600000,日本語")},
		{"cr only line endings", Media, strings.ReplaceAll(m, "\n", "\r")},
		{"cr inside line", Media, replace(m, "segment001.ts", "segment001.ts\rsegment009.ts")},
		{"lone cr at eof", Media, strings.TrimSuffix(m, "\n") + "\r"},
		{"very long line", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.600000,"+strings.Repeat("a", MaxLineBytes))},
		{"very long uri line", Media, seg(strings.Repeat("a", 100000))},
		{"leading space", Media, replace(m, "#EXTINF:9.600000,", " #EXTINF:9.600000,")},
		{"trailing space", Media, seg("segment001.ts ")},
		{"space only line", Media, replace(m, "#EXT-X-ENDLIST", "   \n#EXT-X-ENDLIST")},

		// URI（メディア）
		{"absolute http", Media, seg("http://evil.example/segment001.ts")},
		{"absolute https", Media, seg("https://evil.example/segment001.ts")},
		{"scheme relative", Media, seg("//evil.example/segment001.ts")},
		{"root relative", Media, seg("/segment001.ts")},
		{"file", Media, seg("file:///etc/passwd")},
		{"data", Media, seg("data:video/mp2t;base64,AAAA")},
		{"javascript", Media, seg("javascript:alert(1)")},
		{"dotdot", Media, seg("../segment001.ts")},
		{"dotdot variant dir", Media, seg("../480p/segment001.ts")},
		{"percent dotdot", Media, seg("%2e%2e/segment001.ts")},
		{"percent in name", Media, seg("segment%30%30%31.ts")},
		{"backslash", Media, seg("..\\segment001.ts")},
		{"query", Media, seg("segment001.ts?token=x")},
		{"fragment", Media, seg("segment001.ts#x")},
		{"upper case ext", Media, seg("segment001.TS")},
		{"two digits", Media, seg("segment01.ts")},
		{"seven digits", Media, seg("segment0000001.ts")},
		{"m3u8 in media", Media, seg("playlist.m3u8")},
		{"variant path in media", Media, seg("360p/segment001.ts")},
		{"mp4 segment", Media, seg("segment001.mp4")},
		{"duplicate uri", Media, seg("segment000.ts")},
		{"uri without extinf", Media, replace(m, "segment002.ts\n", "segment002.ts\nsegment003.ts\n")},

		// URI（マスター）
		{"master absolute", Master, vari("http://evil.example/480p/playlist.m3u8")},
		{"master scheme relative", Master, vari("//evil.example/480p/playlist.m3u8")},
		{"master dotdot", Master, vari("../480p/playlist.m3u8")},
		{"master dotdot inside", Master, vari("480p/../playlist.m3u8")},
		{"master percent", Master, vari("480p%2fplaylist.m3u8")},
		{"master upper p", Master, vari("480P/playlist.m3u8")},
		{"master short height", Master, vari("48p/playlist.m3u8")},
		{"master 5 digit height", Master, vari("10800p/playlist.m3u8")},
		{"master segment uri", Master, vari("480p/segment000.ts")},
		{"master self", Master, vari("playlist.m3u8")},
		{"master duplicate", Master, vari("360p/playlist.m3u8")},
		{"master uri without stream-inf", Master, ma + "720p/playlist.m3u8\n"},
		{"master stream-inf at end", Master, ma + "#EXT-X-STREAM-INF:BANDWIDTH=1\n"},
		{"master two stream-inf", Master, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n#EXT-X-STREAM-INF:BANDWIDTH=2\n360p/playlist.m3u8\n"},

		// 許さないタグ
		{"ext-x-key", Media, afterHeader(`#EXT-X-KEY:METHOD=AES-128,URI="http://evil.example/key"`)},
		{"ext-x-key none", Media, afterHeader(`#EXT-X-KEY:METHOD=NONE`)},
		{"ext-x-map", Media, afterHeader(`#EXT-X-MAP:URI="init.mp4"`)},
		{"ext-x-byterange", Media, replace(m, "#EXTINF:9.600000,\n", "#EXTINF:9.600000,\n#EXT-X-BYTERANGE:100@0\n")},
		{"program date time", Media, replace(m, "#EXTINF:9.600000,", "#EXT-X-PROGRAM-DATE-TIME:2026-12-16T00:00:00Z\n#EXTINF:9.600000,")},
		{"gap", Media, replace(m, "#EXTINF:9.600000,", "#EXT-X-GAP\n#EXTINF:9.600000,")},
		{"daterange", Media, afterHeader(`#EXT-X-DATERANGE:ID="x",START-DATE="2026-12-16T00:00:00Z",X-COM-URL="http://evil"`)},
		{"allow cache", Media, afterHeader("#EXT-X-ALLOW-CACHE:YES")},
		{"i-frames only", Media, afterHeader("#EXT-X-I-FRAMES-ONLY")},
		{"start", Media, afterHeader("#EXT-X-START:TIME-OFFSET=0")},
		{"define", Media, afterHeader(`#EXT-X-DEFINE:NAME="x",VALUE="http://evil"`)},
		{"preload hint", Media, afterHeader(`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="http://evil"`)},
		{"session-data", Master, replace(ma, "#EXT-X-VERSION:3\n", "#EXT-X-VERSION:3\n#EXT-X-SESSION-DATA:DATA-ID=\"x\",URI=\"http://evil\"\n")},
		{"session-key", Master, replace(ma, "#EXT-X-VERSION:3\n", "#EXT-X-VERSION:3\n#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"http://evil\"\n")},
		{"ext-x-media with uri", Master, replace(ma, "#EXT-X-VERSION:3\n", "#EXT-X-VERSION:3\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"x\",URI=\"http://evil/a.m3u8\"\n")},
		{"ext-x-media without uri", Master, replace(ma, "#EXT-X-VERSION:3\n", "#EXT-X-VERSION:3\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"x\"\n")},
		{"i-frame-stream-inf", Master, ma + "#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"http://evil\"\n"},
		{"content steering", Master, ma + "#EXT-X-CONTENT-STEERING:SERVER-URI=\"http://evil\"\n"},
		{"comment", Media, replace(m, "#EXT-X-ENDLIST", "# just a comment\n#EXT-X-ENDLIST")},
		{"hash only", Media, replace(m, "#EXT-X-ENDLIST", "#\n#EXT-X-ENDLIST")},
		{"lowercase tag", Media, replace(m, "#EXTINF:9.600000,", "#extinf:9.600000,")},
		{"unknown x tag", Media, afterHeader("#EXT-X-FOO")},
		{"duplicate extm3u", Media, replace(m, "#EXT-X-VERSION:3", "#EXTM3U\n#EXT-X-VERSION:3")},
		{"extinf in master", Master, replace(ma, "#EXT-X-STREAM-INF", "#EXTINF:10,\n#EXT-X-STREAM-INF")},
		{"targetduration in master", Master, replace(ma, "#EXT-X-VERSION:3", "#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10")},
		{"endlist in master", Master, ma + "#EXT-X-ENDLIST\n"},
		{"stream-inf in media", Media, afterHeader("#EXT-X-STREAM-INF:BANDWIDTH=1")},

		// 値
		{"version 0", Media, replace(m, "VERSION:3", "VERSION:0")},
		{"version 11", Media, replace(m, "VERSION:3", "VERSION:11")},
		{"version negative", Media, replace(m, "VERSION:3", "VERSION:-3")},
		{"version empty", Media, replace(m, "VERSION:3", "VERSION:")},
		{"version text", Media, replace(m, "VERSION:3", "VERSION:three")},
		{"version duplicate", Media, replace(m, "#EXT-X-VERSION:3", "#EXT-X-VERSION:3\n#EXT-X-VERSION:3")},
		{"independent with value", Media, afterHeader("#EXT-X-INDEPENDENT-SEGMENTS:YES")},
		{"independent duplicate", Media, afterHeader("#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-INDEPENDENT-SEGMENTS")},
		{"targetduration missing", Media, replace(m, "#EXT-X-TARGETDURATION:11\n", "")},
		{"targetduration too big", Media, replace(m, "TARGETDURATION:11", "TARGETDURATION:3601")},
		{"targetduration negative", Media, replace(m, "TARGETDURATION:11", "TARGETDURATION:-1")},
		{"targetduration decimal", Media, replace(m, "TARGETDURATION:11", "TARGETDURATION:10.5")},
		{"targetduration huge", Media, replace(m, "TARGETDURATION:11", "TARGETDURATION:99999999999999999999")},
		{"targetduration duplicate", Media, afterHeader("#EXT-X-TARGETDURATION:11")},
		{"media sequence too big", Media, replace(m, "SEQUENCE:0", "SEQUENCE:9999999999")},
		{"media sequence 11 digits", Media, replace(m, "SEQUENCE:0", "SEQUENCE:00000000000")},
		{"media sequence duplicate", Media, afterHeader("#EXT-X-MEDIA-SEQUENCE:0")},
		{"playlist type live", Media, replace(m, "TYPE:VOD", "TYPE:LIVE")},
		{"playlist type lowercase", Media, replace(m, "TYPE:VOD", "TYPE:vod")},
		{"playlist type duplicate", Media, afterHeader("#EXT-X-PLAYLIST-TYPE:VOD")},
		{"header after first segment", Media, replace(m, "segment000.ts\n", "segment000.ts\n#EXT-X-MEDIA-SEQUENCE:5\n")},
		{"version after first variant", Master, ma + "#EXT-X-VERSION:3\n"},
		{"extinf no comma", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.600000")},
		{"extinf empty", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:,")},
		{"extinf no value", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF")},
		{"extinf negative", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:-9.6,")},
		{"extinf too long", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:3600.5,")},
		{"extinf 5 digits", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:10000,")},
		{"extinf exponent", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:1e3,")},
		{"extinf nan", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:NaN,")},
		{"extinf inf", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:Inf,")},
		{"extinf hex", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:0x10,")},
		{"extinf leading dot", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:.5,")},
		{"extinf trailing dot", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:5.,")},
		{"extinf too many decimals", Media, replace(m, "#EXTINF:9.600000,", "#EXTINF:9.6000000000,")},
		{"extinf then tag", Media, replace(m, "#EXTINF:9.600000,\n", "#EXTINF:9.600000,\n#EXT-X-DISCONTINUITY\n")},
		{"two extinf", Media, replace(m, "#EXTINF:9.600000,\n", "#EXTINF:9.600000,\n#EXTINF:9.600000,\n")},
		{"extinf at end", Media, replace(m, "#EXT-X-ENDLIST\n", "#EXTINF:1,\n")},
		{"segment after endlist", Media, m + "#EXTINF:1,\nsegment003.ts\n"},
		{"uri after endlist", Media, m + "segment003.ts\n"},
		{"endlist twice", Media, m + "#EXT-X-ENDLIST\n"},
		{"endlist with value", Media, replace(m, "#EXT-X-ENDLIST", "#EXT-X-ENDLIST:1")},
		{"discontinuity at end", Media, beforeEnd("#EXT-X-DISCONTINUITY")},
		{"discontinuity at eof", Media, strings.TrimSuffix(m, "#EXT-X-ENDLIST\n") + "#EXT-X-DISCONTINUITY\n"},
		{"discontinuity twice", Media, replace(m, "#EXTINF:9.600000,", "#EXT-X-DISCONTINUITY\n#EXT-X-DISCONTINUITY\n#EXTINF:9.600000,")},
		{"discontinuity value", Media, replace(m, "#EXTINF:9.600000,", "#EXT-X-DISCONTINUITY:1\n#EXTINF:9.600000,")},
		{"no segments", Media, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-ENDLIST\n"},

		// STREAM-INF の属性
		{"stream-inf empty", Master, streamInf("")},
		{"stream-inf no bandwidth", Master, streamInf("RESOLUTION=640x360")},
		{"stream-inf audio group", Master, streamInf(`BANDWIDTH=1,AUDIO="aac"`)},
		{"stream-inf uri attribute", Master, streamInf(`BANDWIDTH=1,URI="http://evil"`)},
		{"stream-inf subtitles", Master, streamInf(`BANDWIDTH=1,SUBTITLES="s"`)},
		{"stream-inf closed captions", Master, streamInf(`BANDWIDTH=1,CLOSED-CAPTIONS=NONE`)},
		{"stream-inf hdcp", Master, streamInf(`BANDWIDTH=1,HDCP-LEVEL=NONE`)},
		{"stream-inf lowercase name", Master, streamInf(`bandwidth=1`)},
		{"stream-inf duplicate", Master, streamInf(`BANDWIDTH=1,BANDWIDTH=2`)},
		{"stream-inf trailing comma", Master, streamInf(`BANDWIDTH=1,`)},
		{"stream-inf leading comma", Master, streamInf(`,BANDWIDTH=1`)},
		{"stream-inf double comma", Master, streamInf(`BANDWIDTH=1,,RESOLUTION=1x1`)},
		{"stream-inf no equals", Master, streamInf(`BANDWIDTH`)},
		{"stream-inf empty value", Master, streamInf(`BANDWIDTH=`)},
		{"bandwidth 11 digits", Master, streamInf(`BANDWIDTH=12345678901`)},
		{"bandwidth negative", Master, streamInf(`BANDWIDTH=-1`)},
		{"bandwidth decimal", Master, streamInf(`BANDWIDTH=1.5`)},
		{"bandwidth quoted", Master, streamInf(`BANDWIDTH="1"`)},
		{"average bandwidth text", Master, streamInf(`BANDWIDTH=1,AVERAGE-BANDWIDTH=x`)},
		{"resolution 3 parts", Master, streamInf(`BANDWIDTH=1,RESOLUTION=1x2x3`)},
		{"resolution 6 digits", Master, streamInf(`BANDWIDTH=1,RESOLUTION=100000x1`)},
		{"resolution upper x", Master, streamInf(`BANDWIDTH=1,RESOLUTION=640X360`)},
		{"resolution quoted", Master, streamInf(`BANDWIDTH=1,RESOLUTION="640x360"`)},
		{"codecs unquoted", Master, streamInf(`BANDWIDTH=1,CODECS=avc1.4d401f`)},
		{"codecs empty", Master, streamInf(`BANDWIDTH=1,CODECS=""`)},
		{"codecs too long", Master, streamInf(`BANDWIDTH=1,CODECS="` + strings.Repeat("a", 101) + `"`)},
		{"codecs injection", Master, streamInf(`BANDWIDTH=1,CODECS="avc1"",URI="http://evil"`)},
		{"codecs unterminated", Master, streamInf(`BANDWIDTH=1,CODECS="avc1`)},
		{"codecs space", Master, streamInf(`BANDWIDTH=1,CODECS="avc1, mp4a"`)},
		{"codecs slash", Master, streamInf(`BANDWIDTH=1,CODECS="http://evil"`)},
		{"codecs junk after quote", Master, streamInf(`BANDWIDTH=1,CODECS="avc1"x`)},
		{"frame rate text", Master, streamInf(`BANDWIDTH=1,FRAME-RATE=abc`)},
		{"frame rate negative", Master, streamInf(`BANDWIDTH=1,FRAME-RATE=-30`)},
		{"frame rate exponent", Master, streamInf(`BANDWIDTH=1,FRAME-RATE=3e1`)},
		{"stream-inf no value", Master, "#EXTM3U\n#EXT-X-STREAM-INF\n360p/playlist.m3u8\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ValidatePlaylist([]byte(tc.in), tc.kind)
			if err == nil {
				t.Fatalf("expected error, got:\n%s", out)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("error does not wrap ErrInvalid: %v", err)
			}
			if out != nil {
				t.Fatalf("output on error: %q", out)
			}
		})
	}
}

// TestURICountLimits は大きさの上限を外して、URI の数の上限だけを確かめる。
func TestURICountLimits(t *testing.T) {
	big := 4 << 20
	if _, err := validatePlaylist([]byte(longMedia(MaxMediaURIs, "1")), Media, big); err != nil {
		t.Fatalf("%d segments: %v", MaxMediaURIs, err)
	}
	if _, err := validatePlaylist([]byte(longMedia(MaxMediaURIs+1, "1")), Media, big); err == nil || !strings.Contains(err.Error(), "too many uris") {
		t.Fatalf("%d segments: want too many uris, got %v", MaxMediaURIs+1, err)
	}
	// 本来の上限（256 KiB）では 20001 本はそもそも大きすぎる
	if _, err := ValidatePlaylist([]byte(longMedia(MaxMediaURIs+1, "1")), Media); err == nil {
		t.Fatal("20001 segments accepted")
	}

	master := func(n int) string {
		s := "#EXTM3U\n#EXT-X-VERSION:3\n"
		for i := 0; i < n; i++ {
			s += fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d\n%dp/playlist.m3u8\n", 1000+i, 100+i)
		}
		return s
	}
	mustValid(t, master(MaxMasterURIs), Master)
	if _, err := ValidatePlaylist([]byte(master(MaxMasterURIs+1)), Master); err == nil {
		t.Fatalf("%d variants accepted", MaxMasterURIs+1)
	}
}

func TestValidatePlaylistLargestRealistic(t *testing.T) {
	// ffmpeg の書き方で 256 KiB に収まるだけのセグメント（約 7000 本 = 19 時間超）は通る
	n := 0
	for len(longMedia(n+1, "10.000000")) <= protocol.MaxPlaylistBytes {
		n += 100
	}
	n -= 100
	mustValid(t, longMedia(n, "10.000000"), Media)
	if n < 6000 {
		t.Fatalf("only %d segments fit", n)
	}
}

// canonicalMediaOfLen は正規の形（末尾の改行つき）でちょうど n バイトのメディアの再生リストを作る。
func canonicalMediaOfLen(t *testing.T, n int) string {
	t.Helper()
	const head = "#EXTM3U\n#EXT-X-TARGETDURATION:10\n"
	var segs []string
	size := len(head)
	for i := 0; size < n-40; i++ {
		e := fmt.Sprintf("#EXTINF:1,\nsegment%03d.ts\n", i)
		segs = append(segs, e)
		size += len(e)
	}
	// 足りない分は秒数の小数（"1" → "1.1" で 2 バイト、"1.111111111" で 10 バイト）で埋める
	d := n - size
	for i := 0; d > 0; i++ {
		x := min(d, 10)
		if d-x == 1 {
			x--
		}
		segs[i] = strings.Replace(segs[i], "#EXTINF:1,", "#EXTINF:1."+strings.Repeat("1", x-1)+",", 1)
		d -= x
	}
	s := head + strings.Join(segs, "")
	if len(s) != n {
		t.Fatalf("test setup: len %d, want %d", len(s), n)
	}
	if out, err := validatePlaylist([]byte(s), Media, n); err != nil || string(out) != s {
		t.Fatalf("test setup: not canonical: %v", err)
	}
	return s
}

func TestOutputNeverExceedsLimit(t *testing.T) {
	// 末尾の改行がない入力を正規化すると 1 バイト増える。正規の形から改行だけを抜いた、上限ちょうどの入力では
	// 出力が上限を超えるので誤りにする（上限を超えたものを返さない）。
	limit := protocol.MaxPlaylistBytes
	in := strings.TrimSuffix(canonicalMediaOfLen(t, limit+1), "\n")
	if len(in) != limit {
		t.Fatalf("test setup: input len %d", len(in))
	}
	if out, err := ValidatePlaylist([]byte(in), Media); err == nil {
		t.Fatalf("expected error, got %d bytes", len(out))
	}
	// 正規化しても上限に収まるものは通る
	for _, s := range []string{canonicalMediaOfLen(t, limit), strings.TrimSuffix(canonicalMediaOfLen(t, limit), "\n")} {
		out, err := ValidatePlaylist([]byte(s), Media)
		if err != nil || len(out) != limit {
			t.Fatalf("at limit: %v (%d bytes)", err, len(out))
		}
	}
}

func TestKindForPath(t *testing.T) {
	tests := []struct {
		path string
		want PlaylistKind
	}{
		{"playlist.m3u8", Master},
		{"360p/playlist.m3u8", Media},
		{"1080p/playlist.m3u8", Media},
		{"360p/segment000.ts", 0},
		{"segment000.ts", 0},
		{"", 0},
		{"../playlist.m3u8", 0},
		{"360p/../playlist.m3u8", 0},
		{"x/playlist.m3u8", 0},
		{"playlist.m3u8\n", 0},
		{"/playlist.m3u8", 0},
	}
	for _, tc := range tests {
		if got := KindForPath(tc.path); got != tc.want {
			t.Errorf("KindForPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	if Master.String() != "master" || Media.String() != "media" || PlaylistKind(0).String() != "invalid" {
		t.Error("PlaylistKind.String")
	}
}

func tsPackets(n int) []byte {
	b := make([]byte, n*188)
	for i := 0; i < n; i++ {
		b[i*188] = 0x47
		b[i*188+1] = 0x40
	}
	return b
}

func TestCheckTSPrefix(t *testing.T) {
	real, err := os.ReadFile("testdata/ffmpeg-segment-prefix.ts")
	if err != nil {
		t.Fatal(err)
	}
	if len(real) != 188*3 {
		t.Fatalf("testdata length %d", len(real))
	}
	ok := map[string][]byte{
		"real ffmpeg prefix": real,
		"1 packet file":      tsPackets(1),
		"2 packet file":      tsPackets(2),
		"3 packets":          tsPackets(3),
		"prefix of 10":       tsPackets(10)[:1000],
		"prefix 564+1":       tsPackets(4)[:565],
		"whole 100 packets":  tsPackets(100),
	}
	for name, b := range ok {
		if err := CheckTSPrefix(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	bad := map[string][]byte{
		"empty":            nil,
		"1 byte":           {0x47},
		"187 bytes":        tsPackets(1)[:187],
		"189 bytes":        append(tsPackets(1), 0x47),
		"563 bytes":        tsPackets(3)[:563],
		"html":             []byte("<html><script>alert(1)</script></html>" + strings.Repeat(" ", 600)),
		"m3u8":             []byte(ffmpegMedia),
		"second sync bad":  func() []byte { b := tsPackets(3); b[188] = 0; return b }(),
		"third sync bad":   func() []byte { b := tsPackets(3); b[376] = 0x48; return b }(),
		"fourth sync bad":  func() []byte { b := tsPackets(4)[:600]; b[564] = 0; return b }(),
		"first sync bad":   func() []byte { b := tsPackets(3); b[0] = 0; return b }(),
		"m2ts 192 packets": func() []byte { b := make([]byte, 192*3); b[4], b[196], b[388] = 0x47, 0x47, 0x47; return b }(),
	}
	for name, b := range bad {
		err := CheckTSPrefix(b)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error does not wrap ErrInvalid: %v", name, err)
		}
	}
}

func encodeImage(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 4, 4), []color.Color{color.Black, color.White})
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "gif":
		err = gif.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSniffImage(t *testing.T) {
	webp := append([]byte("RIFF\x24\x00\x00\x00WEBPVP8 "), make([]byte, 32)...)
	ok := []struct {
		name string
		b    []byte
		want string
	}{
		{"png", encodeImage(t, "png"), "image/png"},
		{"jpeg", encodeImage(t, "jpeg"), "image/jpeg"},
		{"gif89a", encodeImage(t, "gif"), "image/gif"},
		{"gif87a", []byte("GIF87a\x01\x00\x01\x00"), "image/gif"},
		{"webp", webp, "image/webp"},
		{"jpeg minimal", []byte{0xFF, 0xD8, 0xFF, 0xE0}, "image/jpeg"},
		{"png header only", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"), "image/png"},
		{"webp lossless", append([]byte("RIFF\x24\x00\x00\x00WEBPVP8L"), make([]byte, 32)...), "image/webp"},
	}
	for _, tc := range ok {
		ct, good := SniffImage(tc.b)
		if !good || ct != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.name, ct, good, tc.want)
		}
	}
	bad := map[string][]byte{
		"empty":         nil,
		"svg":           []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`),
		"svg with xml":  []byte(`<?xml version="1.0"?><svg/>`),
		"html":          []byte("<!DOCTYPE html><html><script>alert(1)</script>"),
		"bom svg":       []byte("\xef\xbb\xbf<svg/>"),
		"jpeg 2 bytes":  {0xFF, 0xD8},
		"png truncated": []byte("\x89PNG\r\n\x1a"),
		"png lf only":   []byte("\x89PNG\n\x1a\n\x00\x00"),
		"gif88a":        []byte("GIF88a\x01\x00"),
		"riff wave":     []byte("RIFF\x24\x00\x00\x00WAVEfmt "),
		"riff short":    []byte("RIFF\x00\x00\x00\x00WEB"),
		"webp no riff":  []byte("RIFX\x24\x00\x00\x00WEBPVP8 "),
		"ts":            tsPackets(3),
		"pdf":           []byte("%PDF-1.7"),
		"bmp":           []byte("BM\x00\x00\x00\x00"),
		"ico":           {0x00, 0x00, 0x01, 0x00},
		"text":          []byte("hello"),
		"json":          []byte(`{"a":1}`),
		// 画像のマジックで始まるが、形が違う・HTML などの印がある（画像と HTML の両方として読める）
		"jpeg 3 bytes":       {0xFF, 0xD8, 0xFF},
		"jpeg no marker":     []byte("\xFF\xD8\xFF<html>"),
		"png no ihdr":        []byte("\x89PNG\r\n\x1a\n<html><script>alert(1)</script></html>"),
		"png+html polyglot":  append(encodeImage(t, "png")[:33:33], []byte("\x00\x00\x00\x30tEXtComment\x00<HTML><Script>alert(document.cookie)</script>")...),
		"jpeg+svg polyglot":  append(encodeImage(t, "jpeg")[:20:20], []byte("<svg onload=alert(1)>")...),
		"gif+js polyglot":    []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00/*JavaScript:alert(1)*/"),
		"gif short":          []byte("GIF89a\x01\x00"),
		"webp unknown chunk": append([]byte("RIFF\x24\x00\x00\x00WEBPXXXX"), make([]byte, 32)...),
	}
	for name, b := range bad {
		if ct, good := SniffImage(b); good || ct != "" {
			t.Errorf("%s: got %q %v", name, ct, good)
		}
	}
}

func TestMarkupScanner(t *testing.T) {
	img := encodeImage(t, "png")
	// 印がチャンクの境目をまたいでも見つける（1 バイトずつ・いくつかの大きさに分けて・まとめて）
	body := append(append([]byte{}, img...), []byte("....<sCrIpT>alert(1)</script>")...)
	for _, chunk := range []int{1, 3, 7, 10, 11, 64, len(body)} {
		var s MarkupScanner
		found := false
		for off := 0; off < len(body) && !found; off += chunk {
			found = s.Scan(body[off:min(off+chunk, len(body))])
		}
		if !found {
			t.Errorf("chunk %d: markup not found", chunk)
		}
	}
	// 本物の画像（PNG・JPEG・GIF）には印が無い
	for _, kind := range []string{"png", "jpeg", "gif"} {
		b := encodeImage(t, kind)
		var s MarkupScanner
		for off := 0; off < len(b); off += 5 {
			if s.Scan(b[off:min(off+5, len(b))]) {
				t.Errorf("%s: false positive at %d", kind, off)
				break
			}
		}
	}
	// MarkupReader は印を見たら ErrMarkup（ErrInvalid でもある）
	r := &MarkupReader{R: bytes.NewReader(append(make([]byte, 100000), []byte("<iframe src=x>")...))}
	if _, err := io.Copy(io.Discard, r); !errors.Is(err, ErrMarkup) || !errors.Is(err, ErrInvalid) {
		t.Fatalf("MarkupReader: %v", err)
	}
	r = &MarkupReader{R: bytes.NewReader(img)}
	if n, err := io.Copy(io.Discard, r); err != nil || n != int64(len(img)) {
		t.Fatalf("MarkupReader on a real PNG: %d %v", n, err)
	}
}

func FuzzValidatePlaylist(f *testing.F) {
	seeds := []string{
		ffmpegMedia,
		ffmpegMediaShort,
		realMaster(360, 480, 720, 1080),
		realMaster(360),
		longMedia(30, "10.000000"),
		strings.ReplaceAll(ffmpegMedia, "\n", "\r\n"),
		"#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:10\n#EXT-X-DISCONTINUITY\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXTINF:10.0,x\nsegment000.ts\n#EXT-X-ENDLIST",
		"#EXTM3U\n#EXT-X-STREAM-INF:FRAME-RATE=29.970,CODECS=\"avc1.4d401f,mp4a.40.2\",RESOLUTION=640x360,AVERAGE-BANDWIDTH=1,BANDWIDTH=2\n360p/playlist.m3u8\n",
		"#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"http://evil\"\n",
		"#EXTM3U\n#EXTINF:10,\n../segment000.ts\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	f.Fuzz(func(t *testing.T, data []byte, master bool) {
		kind := Media
		if master {
			kind = Master
		}
		out, err := ValidatePlaylist(data, kind)
		if err != nil {
			if !errors.Is(err, ErrInvalid) || out != nil {
				t.Fatalf("bad error result: %v %q", err, out)
			}
			return
		}
		if len(out) > protocol.MaxPlaylistBytes || !bytes.HasSuffix(out, []byte("\n")) || !bytes.HasPrefix(out, []byte("#EXTM3U\n")) {
			t.Fatalf("bad output: %q", out)
		}
		again, err := ValidatePlaylist(out, kind)
		if err != nil {
			t.Fatalf("output does not re-validate: %v\n%q", err, out)
		}
		if !bytes.Equal(out, again) {
			t.Fatalf("not idempotent:\n%q\n%q", out, again)
		}
		// URI の行はすべて相対で、決まった形
		for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
			if strings.HasPrefix(line, "#") {
				continue
			}
			if !protocol.HLSPathRe.MatchString(line) && !protocol.HLSPathRe.MatchString("360p/"+line) {
				t.Fatalf("bad uri line %q", line)
			}
			if strings.Contains(line, "..") || strings.Contains(line, ":") || strings.HasPrefix(line, "/") {
				t.Fatalf("unsafe uri line %q", line)
			}
		}
		for _, c := range out {
			if c != '\n' && (c < 0x20 || c > 0x7e) {
				t.Fatalf("bad byte 0x%02x in output", c)
			}
		}
	})
}

func FuzzCheckTSPrefix(f *testing.F) {
	f.Add(tsPackets(3))
	f.Add(tsPackets(1))
	f.Add([]byte("<html>"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if err := CheckTSPrefix(b); err == nil {
			if len(b) == 0 || (len(b) < 564 && len(b)%188 != 0) {
				t.Fatalf("accepted %d bytes", len(b))
			}
			for i := 0; i < len(b); i += 188 {
				if b[i] != 0x47 {
					t.Fatalf("accepted without sync at %d", i)
				}
			}
		}
		if ct, ok := SniffImage(b); ok != (ct != "") || (ok && !strings.HasPrefix(ct, "image/")) {
			t.Fatalf("SniffImage: %q %v", ct, ok)
		}
	})
}

// 秒数の正規表現と ParseFloat の食い違いがないこと（例：0 埋め）。
func TestDurationForms(t *testing.T) {
	for _, s := range []string{"0", "0.0", "10", "10.000000", "0010.5", "3600", "3600.000000000"} {
		if !validDuration(s) {
			t.Errorf("validDuration(%q) = false", s)
		}
	}
	for _, s := range []string{"", "3600.000000001", "-1", "+1", "1e1", " 1", "1 ", "1,0", "１"} {
		if validDuration(s) {
			t.Errorf("validDuration(%q) = true", s)
		}
	}
	if _, ok := parseInt(strconv.Itoa(1<<31), 0, 1<<31-1); ok {
		t.Error("parseInt overflow accepted")
	}
}
