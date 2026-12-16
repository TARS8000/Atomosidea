package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

const vid = "abc0123456"

func TestParsePeerPathValid(t *testing.T) {
	tests := []struct {
		rest string
		want Route
	}{
		{"hello", Route{Kind: KindHello}},
		{"videos", Route{Kind: KindVideoList}},
		{"signals", Route{Kind: KindSignals}},
		{"videos/" + vid, Route{Kind: KindVideoDetail, VideoID: vid}},
		{"videos/" + vid + "/thumbnail", Route{Kind: KindThumbnail, VideoID: vid}},
		{"videos/" + vid + "/hls/playlist.m3u8", Route{Kind: KindPlaylist, VideoID: vid, HLSPath: "playlist.m3u8"}},
		{"videos/" + vid + "/hls/360p/playlist.m3u8", Route{Kind: KindPlaylist, VideoID: vid, HLSPath: "360p/playlist.m3u8"}},
		{"videos/" + vid + "/hls/1080p/playlist.m3u8", Route{Kind: KindPlaylist, VideoID: vid, HLSPath: "1080p/playlist.m3u8"}},
		{"videos/" + vid + "/hls/360p/segment000.ts", Route{Kind: KindSegment, VideoID: vid, HLSPath: "360p/segment000.ts"}},
		{"videos/" + vid + "/hls/1080p/segment1234.ts", Route{Kind: KindSegment, VideoID: vid, HLSPath: "1080p/segment1234.ts"}},
		{"videos/" + vid + "/hls/2160p/segment999999.ts", Route{Kind: KindSegment, VideoID: vid, HLSPath: "2160p/segment999999.ts"}},
		{"videos/0000000000", Route{Kind: KindVideoDetail, VideoID: "0000000000"}},
		{"videos/zzzzzzzzzz/thumbnail", Route{Kind: KindThumbnail, VideoID: "zzzzzzzzzz"}},
	}
	for _, tc := range tests {
		got, ok := ParsePeerPath(tc.rest)
		if !ok || got != tc.want {
			t.Errorf("ParsePeerPath(%q) = %+v, %v; want %+v", tc.rest, got, ok, tc.want)
			continue
		}
		if got.Rest() != tc.rest || got.Path() != PathPrefix+tc.rest {
			t.Errorf("Rest/Path of %q: %q %q", tc.rest, got.Rest(), got.Path())
		}
	}
}

func TestParsePeerPathInvalid(t *testing.T) {
	bad := []string{
		"",
		"/",
		"hello/",
		"/hello",
		"Hello",
		"HELLO",
		"hello ",
		" hello",
		"hello\n",
		"hello\x00",
		"hello?x=1",
		"hello#x",
		"videos/",
		"videos//",
		"videos?q=x",
		"videos/ABC0123456",
		"videos/abc012345",
		"videos/abc01234567",
		"videos/abc-123456",
		"videos/abc_123456",
		"videos/abc012345é",
		"videos/" + vid + "/",
		"videos/" + vid + "//thumbnail",
		"videos/" + vid + "/thumbnail/",
		"videos/" + vid + "/thumbnail.png",
		"videos/" + vid + "/Thumbnail",
		"videos/" + vid + "/hls",
		"videos/" + vid + "/hls/",
		"videos/" + vid + "/hls//playlist.m3u8",
		"videos/" + vid + "/hls/./playlist.m3u8",
		"videos/" + vid + "/hls/../playlist.m3u8",
		"videos/" + vid + "/hls/360p/../playlist.m3u8",
		"videos/" + vid + "/hls/360p/../../../etc/passwd",
		"videos/" + vid + "/hls/360p//playlist.m3u8",
		"videos/" + vid + "/hls/360p/playlist.m3u8/",
		"videos/" + vid + "/hls/360p/playlist.m3u8\n",
		"videos/" + vid + "/hls/360p/playlist.m3u8\x00",
		"videos/" + vid + "/hls/360p/playlist.m3u8?x",
		"videos/" + vid + "/hls/360p/playlist.m3u8#x",
		"videos/" + vid + "/hls/%2e%2e/playlist.m3u8",
		"videos/" + vid + "/hls/360p%2fplaylist.m3u8",
		"videos/" + vid + "/hls/360p\\playlist.m3u8",
		"videos/" + vid + "/hls/36p/playlist.m3u8",
		"videos/" + vid + "/hls/10800p/playlist.m3u8",
		"videos/" + vid + "/hls/360P/playlist.m3u8",
		"videos/" + vid + "/hls/360p/segment00.ts",
		"videos/" + vid + "/hls/360p/segment0000000.ts",
		"videos/" + vid + "/hls/360p/segment000.TS",
		"videos/" + vid + "/hls/360p/segment000.mp4",
		"videos/" + vid + "/hls/segment000.ts",
		"videos/" + vid + "/hls/360p/init.mp4",
		"videos/" + vid + "/hls/360p/playlist.m3u",
		"videos/" + vid + "/hls/http://evil/playlist.m3u8",
		"videos/" + vid + "/hls/360p/segment000.ts/../../x",
		"videos/" + vid + "/hls/" + strings.Repeat("1", 100) + "p/playlist.m3u8",
		"videos/" + vid + "/other",
		"signals/x",
		"signal",
		"../hello",
		"./hello",
		"aurora/v1/hello",
		"/aurora/v1/hello",
		"videos/" + vid + strings.Repeat("/", 200),
		strings.Repeat("a", 129),
	}
	for _, s := range bad {
		if r, ok := ParsePeerPath(s); ok {
			t.Errorf("ParsePeerPath(%q) accepted: %+v", s, r)
		} else if r != (Route{}) {
			t.Errorf("ParsePeerPath(%q) returned non-zero route on failure", s)
		}
	}
}

func TestRouteProperties(t *testing.T) {
	tests := []struct {
		rest   string
		method string
		max    int64
		ct     string
		kind   string
	}{
		{"hello", "GET", MaxJSONBytes, "application/json; charset=utf-8", "hello"},
		{"videos", "GET", MaxJSONBytes, "application/json; charset=utf-8", "video_list"},
		{"signals", "POST", MaxJSONBytes, "application/json; charset=utf-8", "signals"},
		{"videos/" + vid, "GET", MaxJSONBytes, "application/json; charset=utf-8", "video_detail"},
		{"videos/" + vid + "/thumbnail", "GET", MaxThumbnailBytes, "", "thumbnail"},
		{"videos/" + vid + "/hls/playlist.m3u8", "GET", MaxPlaylistBytes, "application/vnd.apple.mpegurl", "playlist"},
		{"videos/" + vid + "/hls/360p/segment001.ts", "GET", MaxSegmentBytes, "video/mp2t", "segment"},
	}
	for _, tc := range tests {
		r, ok := ParsePeerPath(tc.rest)
		if !ok {
			t.Fatalf("%q rejected", tc.rest)
		}
		if r.Method() != tc.method || r.MaxBytes() != tc.max || r.ContentType() != tc.ct || r.Kind.String() != tc.kind {
			t.Errorf("%q: method %s max %d ct %q kind %s", tc.rest, r.Method(), r.MaxBytes(), r.ContentType(), r.Kind)
		}
	}
	var zero Route
	if zero.Rest() != "" || zero.MaxBytes() != 0 || zero.ContentType() != "" || zero.Kind.String() != "invalid" || Kind(99).String() != "invalid" {
		t.Error("zero route properties")
	}
}

func TestSanitizeText(t *testing.T) {
	tests := []struct {
		in    string
		max   int
		keep  bool
		want  string
		label string
	}{
		{"  hello  ", 10, false, "hello", "trim"},
		{"a\nb\tc", 10, false, "a b c", "newline to space"},
		{"a\nb\tc", 10, true, "a\nb\tc", "keep newline"},
		{"a\r\nb", 10, true, "a\nb", "drop cr"},
		{"a\x00b\x07c\x1bd\x7fe", 10, false, "abcde", "controls"},
		{"a\u0085b", 10, false, "ab", "c1 control"},
		{"\u202eevil\u202c", 10, false, "evil", "bidi override"},
		{"x\u2066y\u2069z\u200e\u200f\u061c", 10, false, "xyz", "bidi isolates and marks"},
		{"\ufeffa\u200bb", 10, false, "ab", "bom and zero width space"},
		{"abc\xffdef", 10, false, "abc\ufffddef", "invalid utf-8"},
		{"あいうえお", 3, false, "あいう", "rune limit"},
		{"日本語の題", 100, false, "日本語の題", "japanese"},
		{"<script>alert(1)</script>", 100, false, "<script>alert(1)</script>", "html is kept as text"},
		{"", 10, false, "", "empty"},
		{"\x00\u202e", 10, false, "", "only removed chars"},
	}
	for _, tc := range tests {
		if got := SanitizeText(tc.in, tc.max, tc.keep); got != tc.want {
			t.Errorf("%s: SanitizeText(%q) = %q, want %q", tc.label, tc.in, got, tc.want)
		}
	}
}

func TestVideoClean(t *testing.T) {
	v := Video{ID: vid, Title: " \u202eTitle\x00 ", Description: "line1\nline2\x07", CreatedAt: "2026-12-16T21:00:00.123+09:00", HasThumbnail: true}
	if err := v.Clean(); err != nil {
		t.Fatal(err)
	}
	if v.Title != "Title" || v.Description != "line1\nline2" || v.CreatedAt != "2026-12-16T12:00:00Z" {
		t.Fatalf("unexpected %+v", v)
	}
	v = Video{ID: vid, Title: "\x00", CreatedAt: "2026-12-16T12:00:00Z"}
	if err := v.Clean(); err != nil || v.Title != "(無題)" {
		t.Fatalf("empty title: %v %q", err, v.Title)
	}
	long := Video{ID: vid, Title: strings.Repeat("あ", 300), Description: strings.Repeat("x", 6000), CreatedAt: "2026-12-16T12:00:00Z"}
	if err := long.Clean(); err != nil || utf8.RuneCountInString(long.Title) != MaxTitleRunes || utf8.RuneCountInString(long.Description) != MaxDescRunes {
		t.Fatalf("long: %v", err)
	}
	for _, bad := range []Video{
		{ID: "ABC0123456", CreatedAt: "2026-12-16T12:00:00Z"},
		{ID: "../../etc", CreatedAt: "2026-12-16T12:00:00Z"},
		{ID: vid, CreatedAt: ""},
		{ID: vid, CreatedAt: "yesterday"},
		{ID: vid, CreatedAt: "2026-12-16 12:00:00"},
	} {
		b := bad
		if err := b.Clean(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestVideoListClean(t *testing.T) {
	var l VideoList
	if err := l.Clean(); err != nil || l.Videos == nil {
		t.Fatalf("nil list: %v", err)
	}
	b, _ := json.Marshal(l)
	if string(b) != `{"videos":[]}` {
		t.Fatalf("json %s", b)
	}
	mk := func(id string) Video { return Video{ID: id, Title: "t", CreatedAt: "2026-12-16T12:00:00Z"} }
	l = VideoList{Videos: []Video{mk("a000000000"), mk("a000000000")}}
	if err := l.Clean(); err == nil {
		t.Error("duplicate accepted")
	}
	l = VideoList{Videos: []Video{mk("a000000000"), mk("BAD")}}
	if err := l.Clean(); err == nil {
		t.Error("bad id accepted")
	}
	many := VideoList{}
	for i := 0; i < MaxListItems+1; i++ {
		many.Videos = append(many.Videos, mk(strings.Repeat("0", 7)+string(rune('a'+i/26%26))+string(rune('a'+i%26))+"0"))
	}
	if err := many.Clean(); err == nil {
		t.Error("too many accepted")
	}
	many.Videos = many.Videos[:MaxListItems]
	if err := many.Clean(); err != nil {
		t.Errorf("max items: %v", err)
	}
	// 落とした項目（created_at が先すぎる）の分、配列の後ろに Clean する前の文字列を残さない（core が覚える一覧の大きさ）
	far := Video{ID: "f000000000", Title: "far", Description: strings.Repeat("d", 4096), CreatedAt: "2999-01-01T00:00:00Z"}
	l = VideoList{Videos: []Video{far, mk("a000000000"), mk("b000000000")}}
	if err := l.Clean(); err != nil || len(l.Videos) != 2 {
		t.Fatalf("future item: %v %d", err, len(l.Videos))
	}
	if tail := l.Videos[:3][2]; tail != (Video{}) {
		t.Fatalf("stale item kept behind the list: %+v", tail.ID)
	}
}

func TestHelloClean(t *testing.T) {
	node := strings.Repeat("a", 32)
	h := Hello{Protocol: ProtocolVersion, NodeID: node, Name: "\u202eN\x00", Version: "v1\n", Status: StatusOK}
	if err := h.Clean(); err != nil || h.Name != "N" || h.Version != "v1" {
		t.Fatalf("%v %+v", err, h)
	}
	h.Status = StatusIsolating
	if err := h.Clean(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Hello{
		{Protocol: 2, NodeID: node, Status: StatusOK},
		{Protocol: ProtocolVersion, NodeID: "short", Status: StatusOK},
		{Protocol: ProtocolVersion, NodeID: strings.Repeat("A", 32), Status: StatusOK},
		{Protocol: ProtocolVersion, NodeID: strings.Repeat("1", 32), Status: StatusOK},
		{Protocol: ProtocolVersion, NodeID: node, Status: "OK"},
		{Protocol: ProtocolVersion, NodeID: node, Status: ""},
	} {
		b := bad
		if err := b.Clean(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestSignalClean(t *testing.T) {
	node := strings.Repeat("b", 32)
	other := strings.Repeat("c", 32)
	s := Signal{Type: SignalHeartbeat, NodeID: node, Status: StatusOK, Reason: "\u202ex", Version: "1",
		Reports: []Report{{NodeID: other, Reason: "bad\x00 peer"}}}
	if err := s.Clean(); err != nil || s.Reason != "x" || s.Reports[0].Reason != "bad peer" {
		t.Fatalf("%v %+v", err, s)
	}
	iso := Signal{Type: SignalIsolating, NodeID: node, Status: StatusIsolating}
	if err := iso.Clean(); err != nil {
		t.Fatal(err)
	}
	reports := make([]Report, MaxReports+1)
	for i := range reports {
		reports[i] = Report{NodeID: other}
	}
	for name, bad := range map[string]Signal{
		"type":              {Type: "hello", NodeID: node, Status: StatusOK},
		"node":              {Type: SignalHeartbeat, NodeID: "x", Status: StatusOK},
		"status":            {Type: SignalHeartbeat, NodeID: node, Status: "bad"},
		"isolating with ok": {Type: SignalIsolating, NodeID: node, Status: StatusOK},
		"too many reports":  {Type: SignalHeartbeat, NodeID: node, Status: StatusOK, Reports: reports},
		"bad report node":   {Type: SignalHeartbeat, NodeID: node, Status: StatusOK, Reports: []Report{{NodeID: "../x"}}},
	} {
		b := bad
		if err := b.Clean(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCleanQuery(t *testing.T) {
	if q, ok := CleanQuery("  猫\u202e "); !ok || q != "猫" {
		t.Fatalf("%q %v", q, ok)
	}
	if _, ok := CleanQuery(strings.Repeat("a", MaxQueryRunes)); !ok {
		t.Error("max runes rejected")
	}
	if _, ok := CleanQuery(strings.Repeat("a", MaxQueryRunes+1)); ok {
		t.Error("too many runes accepted")
	}
	if _, ok := CleanQuery(strings.Repeat("\xff", MaxQueryRunes*4+1)); ok {
		t.Error("too many bytes accepted")
	}
}

func TestRegexps(t *testing.T) {
	for _, s := range []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "abcdefghijklmnopqrstuvwxyz234567"} {
		if !NodeIDRe.MatchString(s) {
			t.Errorf("NodeIDRe rejects %q", s)
		}
	}
	for _, s := range []string{"", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if NodeIDRe.MatchString(s) {
			t.Errorf("NodeIDRe accepts %q", s)
		}
	}
	if VideoIDRe.MatchString(vid+"\n") || HLSPathRe.MatchString("playlist.m3u8\n") {
		t.Error("regexp accepts trailing newline")
	}
}

func FuzzParsePeerPath(f *testing.F) {
	for _, s := range []string{
		"hello", "videos", "signals", "videos/" + vid, "videos/" + vid + "/thumbnail",
		"videos/" + vid + "/hls/playlist.m3u8", "videos/" + vid + "/hls/360p/playlist.m3u8",
		"videos/" + vid + "/hls/1080p/segment1234.ts", "videos/" + vid + "/hls/../playlist.m3u8",
		"videos/" + vid + "/hls/360p/segment000.ts%00", "videos/ABC0123456", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, ok := ParsePeerPath(s)
		if !ok {
			if r != (Route{}) {
				t.Fatalf("non-zero route on failure: %+v", r)
			}
			return
		}
		rest := r.Rest()
		if rest != s {
			t.Fatalf("Rest() = %q, input %q", rest, s)
		}
		r2, ok2 := ParsePeerPath(rest)
		if !ok2 || r2 != r {
			t.Fatalf("round trip: %+v %v vs %+v", r2, ok2, r)
		}
		if r.Kind == KindInvalid || r.MaxBytes() <= 0 || r.Path() != PathPrefix+s {
			t.Fatalf("bad route %+v", r)
		}
		if strings.Contains(s, "..") || strings.Contains(s, "//") || strings.ContainsAny(s, "%\\?#\x00\r\n ") || len(s) > 128 {
			t.Fatalf("unsafe path accepted: %q", s)
		}
		for _, c := range s {
			if c > unicode.MaxASCII || !(c == '/' || c == '.' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
				t.Fatalf("unexpected char %q in %q", c, s)
			}
		}
		switch r.Kind {
		case KindVideoDetail, KindThumbnail, KindPlaylist, KindSegment:
			if !VideoIDRe.MatchString(r.VideoID) {
				t.Fatalf("bad video id %q", r.VideoID)
			}
		default:
			if r.VideoID != "" || r.HLSPath != "" {
				t.Fatalf("unexpected fields %+v", r)
			}
		}
		if r.Kind == KindPlaylist || r.Kind == KindSegment {
			if !HLSPathRe.MatchString(r.HLSPath) || strings.HasSuffix(r.HLSPath, ".m3u8") != (r.Kind == KindPlaylist) {
				t.Fatalf("bad hls path %q", r.HLSPath)
			}
		} else if r.HLSPath != "" {
			t.Fatalf("unexpected hls path %+v", r)
		}
	})
}
