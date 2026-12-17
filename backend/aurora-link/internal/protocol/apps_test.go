package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseAppPathValid(t *testing.T) {
	cases := []struct {
		in, ext string
		encoded bool
		ct      string
	}{
		{"index.html", "html", false, "text/html"},
		{"a.HTM", "htm", false, "text/html"},
		{"Build/game.wasm.gz", "wasm", true, "application/wasm"},
		{"Build/game.data.br", "data", true, "application/octet-stream"},
		{"Build/game.framework.js.gz", "js", true, "text/javascript"},
		{"Build/x.unityweb", "unityweb", false, "application/octet-stream"},
		{"TemplateData/logo.png", "png", false, "image/png"},
		{"img/Photo.JPG", "jpg", false, "image/jpeg"},
		{"font.woff2", "woff2", false, "font/woff2"},
		{"a_b-c+d@e.txt", "txt", false, "text/plain"},
		{"-x.css", "css", false, "text/css"},
		{"m.mjs", "mjs", false, "text/javascript"},
		{"x.json.gz", "json", true, "application/json"},
		{strings.Repeat("a/", 15) + "b.js", "js", false, "text/javascript"},
		{strings.Repeat("a", 96) + ".css", "css", false, "text/css"},
	}
	for _, c := range cases {
		p, ok := ParseAppPath(c.in)
		if !ok || p.Ext != c.ext || p.Encoded != c.encoded || p.Path != c.in {
			t.Errorf("ParseAppPath(%q) = %+v %v", c.in, p, ok)
			continue
		}
		if got := p.ContentType(c.encoded); got != c.ct {
			t.Errorf("%q content type %q, want %q", c.in, got, c.ct)
		}
	}
	// 印の無い Encoded のファイルは octet-stream
	if p, _ := ParseAppPath("g.wasm.gz"); p.ContentType(false) != "application/octet-stream" {
		t.Error("unmarked encoded file should be octet-stream")
	}
}

func TestParseAppPathInvalid(t *testing.T) {
	long := strings.Repeat("a/", 16) + "b.js" // 17 段
	cases := []string{
		"", "/", "/a.js", "a.js/", "a//b.js", "../a.js", "a/../b.js", "./a.js", "a/./b.js", ".env", ".hidden.js",
		"a..js", "a.js.", "a/.", "%2e%2e/a.js", "a%20b.js", "a\\b.js", "a b.js", "a?.js", "a#.js", "日本.js", "a:b.js",
		"noext", "a.exe", "a.php", "a.html.gz", "a.js.zip", "a.gz", "a.br", "a.png.gz", "a.mjs.gz", "x.svg.br",
		long, strings.Repeat("a", 101) + ".js" /* 101 バイトの段 */, strings.Repeat("a/", 200) + strings.Repeat("b", 100) + ".js",
		strings.Repeat(strings.Repeat("a", 100)+"/", 5) + "abcde.js", // 513 バイト（6 段）
		"a.js\x00", "a\n.js", "~a.js", "a~.js",
	}
	for _, c := range cases {
		if p, ok := ParseAppPath(c); ok {
			t.Errorf("ParseAppPath(%q) accepted: %+v", c, p)
		}
	}
	if _, ok := ParseAppPath(strings.Repeat(strings.Repeat("a", 100)+"/", 5) + "abcd.js"); !ok {
		t.Error("512-byte path rejected")
	}
}

func FuzzParseAppPath(f *testing.F) {
	for _, s := range []string{"index.html", "Build/a.wasm.gz", "../x", "a/./b.js", "%2e", "a//b", "x.js.br"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, ok := ParseAppPath(s)
		if !ok {
			return
		}
		if p.Path != s || len(s) > MaxAppPathBytes || strings.Contains(s, "..") || strings.Contains(s, "//") ||
			strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.ContainsAny(s, "%\\?# \x00") {
			t.Fatalf("bad path accepted: %q", s)
		}
		for _, seg := range strings.Split(s, "/") {
			if seg == "" || seg[0] == '.' || strings.HasSuffix(seg, ".") || len(seg) > MaxAppSegmentBytes {
				t.Fatalf("bad segment accepted: %q", s)
			}
		}
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				t.Fatalf("non-ASCII accepted: %q", s)
			}
		}
		if p.ContentType(true) == "" || p.ContentType(false) == "" {
			t.Fatalf("no content type: %q", s)
		}
	})
}

func TestParsePeerPathApps(t *testing.T) {
	id := "abc0123456"
	ok := []struct {
		rest string
		kind Kind
		app  string
	}{
		{"games", KindAppList, ""},
		{"sites", KindAppList, ""},
		{"games/" + id, KindAppDetail, AppGame},
		{"sites/" + id, KindAppDetail, AppSite},
		{"games/" + id + "/thumbnail", KindAppThumbnail, AppGame},
		{"sites/" + id + "/files/index.html", KindAppFile, AppSite},
		{"games/" + id + "/files/Build/g.wasm.gz", KindAppFile, AppGame},
		{"games/" + id + "/files/" + strings.Repeat("a/", 15) + strings.Repeat("b", 90) + ".js", KindAppFile, AppGame},
	}
	for _, c := range ok {
		r, good := ParsePeerPath(c.rest)
		if !good || r.Kind != c.kind {
			t.Errorf("ParsePeerPath(%q) = %+v %v", c.rest, r, good)
			continue
		}
		if c.app != "" && (r.App != c.app || r.AppID != id) {
			t.Errorf("ParsePeerPath(%q) app %q id %q", c.rest, r.App, r.AppID)
		}
		if !c.kind.IsApp() {
			t.Errorf("%v should be an app kind", c.kind)
		}
		if c.kind != KindAppList && r.Rest() != c.rest {
			t.Errorf("Rest() = %q, want %q", r.Rest(), c.rest)
		}
	}
	if r, _ := ParsePeerPath("games"); r.App != AppGame || r.Rest() != "games" {
		t.Errorf("games list: %+v %q", r, r.Rest())
	}
	if r, _ := ParsePeerPath("sites"); r.App != AppSite || r.Rest() != "sites" {
		t.Errorf("sites list: %+v %q", r, r.Rest())
	}
	if r, _ := ParsePeerPath("games/" + id + "/files/Build/g.wasm.gz"); !r.Encoded || r.FilePath != "Build/g.wasm.gz" ||
		r.MaxBytes() != MaxAppFileBytes || r.ContentType() != "application/octet-stream" /* 印が無ければ */ {
		t.Errorf("file route: %+v", r)
	}
	bad := []string{
		"games/", "games/ABC0123456", "games/abc012345", "games/abc01234567", "games/" + id + "/",
		"games/" + id + "/files", "games/" + id + "/files/", "games/" + id + "/files/../../x", "games/" + id + "/files/.env",
		"games/" + id + "/files/a.exe", "games/" + id + "/thumbnail/x", "games/" + id + "/x", "game/" + id, "apps",
		"games/" + id + "/files/" + strings.Repeat("a/", 16) + "b.js",
		"games/" + id + "/files/" + strings.Repeat("a", 101) + ".js",
		"games/" + id + "/files/%2e%2e/a.js", "games?x", "sites/" + id + "/files/a//b.js",
		"games/" + id + "/files/" + strings.Repeat("a/", 300) + "b.js", // 640 バイトを超える
		// 128 バイトの上限は files/ の形のほかは変わらない
		"videos/" + strings.Repeat("a", 200),
	}
	for _, c := range bad {
		if r, good := ParsePeerPath(c); good {
			t.Errorf("ParsePeerPath(%q) accepted: %+v", c, r)
		}
	}
}

func TestAppLabel(t *testing.T) {
	node := strings.Repeat("a", 32)
	l := AppLabel(AppGame, "abc0123456", node)
	if l != "g-abc0123456-"+node || len(l) != 45 {
		t.Fatalf("label %q", l)
	}
	app, id, n, ok := ParseAppLabel(l)
	if !ok || app != AppGame || id != "abc0123456" || n != node {
		t.Fatal("round trip")
	}
	if app, _, _, _ := ParseAppLabel("s-abc0123456-" + node); app != AppSite {
		t.Fatal("site label")
	}
	for _, bad := range []string{"x-abc0123456-" + node, "G-abc0123456-" + node, "g-abc0123456-" + node + "a",
		"g-abc012345-" + node, "g-abc0123456-" + strings.Repeat("1", 32), "g_abc0123456_" + node} {
		if _, _, _, ok := ParseAppLabel(bad); ok {
			t.Errorf("label %q accepted", bad)
		}
	}
	if AppLabel("video", "abc0123456", node) != "" || AppLabel(AppGame, "ABC0123456", node) != "" {
		t.Fatal("bad label built")
	}
}

func goodApp(kind, id string) App {
	return App{ID: id, Kind: kind, Title: "t", Description: "d", CreatedAt: "2026-01-02T03:04:05Z", Entry: "index.html",
		Width: 960, Height: 600, Scale: 1.5, OffsetX: 3, OffsetY: -4, HasThumbnail: true}
}

func TestAppClean(t *testing.T) {
	g := goodApp(AppGame, "abc0123456")
	if err := g.Clean(AppGame); err != nil || g.Width != 960 || g.Scale != 1.5 || g.OffsetY != -4 {
		t.Fatalf("game: %v %+v", err, g)
	}
	s := goodApp(AppSite, "abc0123456")
	s.Entry = "docs/start.htm"
	if err := s.Clean(AppSite); err != nil || s.Width != 0 || s.Scale != 0 || s.OffsetX != 0 {
		t.Fatalf("site: %v %+v", err, s)
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "width") || strings.Contains(string(b), "scale") {
		t.Fatalf("site JSON has game fields: %s", b)
	}
	// 範囲の外は直す
	g = goodApp(AppGame, "abc0123456")
	g.Width, g.Height, g.Scale, g.OffsetX, g.OffsetY = 99999, -1, 1e9, 1e6, -1e6
	g.Title = "  <b>\x00x"
	if err := g.Clean(AppGame); err != nil || g.Width != 0 || g.Height != 0 || g.Scale != 1 || g.OffsetX != MaxAppOffset || g.OffsetY != -MaxAppOffset {
		t.Fatalf("clamp: %v %+v", err, g)
	}
	g = goodApp(AppGame, "abc0123456")
	g.Title = ""
	if err := g.Clean(AppGame); err != nil || g.Title == "" {
		t.Fatal("empty title should get a placeholder")
	}
	g = goodApp(AppGame, "abc0123456")
	g.CreatedAt = "2099-01-01T00:00:00Z"
	if err := g.Clean(AppGame); err != nil || strings.HasPrefix(g.CreatedAt, "2099") {
		t.Fatalf("future date: %v %q", err, g.CreatedAt)
	}
	bad := []func(*App){
		func(a *App) { a.Kind = AppSite },
		func(a *App) { a.ID = "ABC0123456" },
		func(a *App) { a.ID = "abc" },
		func(a *App) { a.Entry = "../x.html" },
		func(a *App) { a.Entry = "https://evil.example/" },
		func(a *App) { a.Entry = "a/./b.html" },
		func(a *App) { a.Entry = "x.js" },
		func(a *App) { a.Entry = "" },
		func(a *App) { a.Entry = "/index.html" },
		func(a *App) { a.CreatedAt = "yesterday" },
	}
	for i, f := range bad {
		a := goodApp(AppGame, "abc0123456")
		f(&a)
		if err := a.Clean(AppGame); err == nil {
			t.Errorf("bad app %d accepted: %+v", i, a)
		}
	}
	a := goodApp(AppGame, "abc0123456")
	if err := a.Clean("video"); err == nil {
		t.Error("bad kind accepted")
	}
}

func TestAppListClean(t *testing.T) {
	mk := func(n int) []App {
		var as []App
		for i := 0; i < n; i++ {
			as = append(as, goodApp(AppGame, fmt.Sprintf("a%09d", i)))
		}
		return as
	}
	l := AppList{Apps: mk(100)}
	if err := l.Clean(AppGame); err != nil || len(l.Apps) != 100 {
		t.Fatalf("100 items: %v", err)
	}
	l = AppList{Apps: mk(101)}
	if err := l.Clean(AppGame); err == nil {
		t.Fatal("101 items accepted")
	}
	l = AppList{Apps: append(mk(2), goodApp(AppGame, "a000000000"))}
	if err := l.Clean(AppGame); err == nil {
		t.Fatal("duplicate accepted")
	}
	l = AppList{Apps: append(mk(2), goodApp(AppSite, "s000000000"))}
	if err := l.Clean(AppGame); err == nil {
		t.Fatal("mixed kinds accepted")
	}
	fut := mk(3)
	fut[1].CreatedAt = "2099-01-01T00:00:00Z"
	l = AppList{Apps: fut}
	if err := l.Clean(AppGame); err != nil || len(l.Apps) != 2 {
		t.Fatalf("future item should be dropped: %v %d", err, len(l.Apps))
	}
	l = AppList{}
	if err := l.Clean(AppSite); err != nil || l.Apps == nil {
		t.Fatal("empty list")
	}
}

func TestDecodeAppList(t *testing.T) {
	if l, err := DecodeAppList([]byte(`{"apps":null}`)); err != nil || l.Apps == nil || len(l.Apps) != 0 {
		t.Fatalf("null: %v", err)
	}
	if l, err := DecodeAppList([]byte(`{"x":[1,2],"apps":[{"id":"abc0123456","kind":"game"}]}`)); err != nil || len(l.Apps) != 1 {
		t.Fatalf("one: %v", err)
	}
	many := `{"apps":[` + strings.TrimSuffix(strings.Repeat(`{},`, MaxAppListItems+1), ",") + `]}`
	nums := `{"apps":[` + strings.TrimSuffix(strings.Repeat(`0,`, 1000), ",") + `]}`
	for _, bad := range []string{many, nums, `[]`, `{"apps":{}}`, `{"apps":[],"apps":[]}`, `{"apps":[]} x`, `{"apps":[`, `"x"`} {
		if _, err := DecodeAppList([]byte(bad)); err == nil {
			t.Errorf("accepted %.60q", bad)
		}
	}
}

func TestMarshalAppListFits(t *testing.T) {
	var as []App
	for i := 0; i < 100; i++ {
		a := goodApp(AppGame, fmt.Sprintf("a%09d", i))
		a.Description = strings.Repeat("<", MaxDescRunes)
		as = append(as, a)
	}
	b, dropped, err := MarshalAppList(AppList{Apps: as}, MaxJSONBytes)
	if err != nil || len(b) > MaxJSONBytes || dropped == 0 {
		t.Fatalf("len %d dropped %d err %v", len(b), dropped, err)
	}
	l, err := DecodeAppList(b)
	if err != nil || len(l.Apps)+dropped != 100 {
		t.Fatalf("round trip: %v %d", err, len(l.Apps))
	}
	if err := l.Clean(AppGame); err != nil {
		t.Fatal(err)
	}
}

// apps の無い古い版の Hello・Signal も読める（apps は false）。
func TestOldHelloSignalWithoutApps(t *testing.T) {
	var h Hello
	if err := json.Unmarshal([]byte(`{"protocol":1,"node_id":"x","status":"ok","time":1}`), &h); err != nil || h.Apps {
		t.Fatalf("old hello: %v %+v", err, h)
	}
	s, err := DecodeSignal([]byte(`{"type":"heartbeat","node_id":"x","status":"ok","version":"1","time":1}`))
	if err != nil || s.Apps {
		t.Fatalf("old signal: %v %+v", err, s)
	}
	s, err = DecodeSignal([]byte(`{"type":"heartbeat","node_id":"x","status":"ok","version":"1","time":1,"apps":true}`))
	if err != nil || !s.Apps {
		t.Fatalf("new signal: %v %+v", err, s)
	}
	// 見せていない心拍・hello は今と同じ中身（omitempty）
	b, _ := json.Marshal(Signal{Type: SignalHeartbeat})
	if strings.Contains(string(b), "apps") {
		t.Fatalf("apps should be omitted: %s", b)
	}
	b, _ = json.Marshal(Hello{})
	if strings.Contains(string(b), "apps") {
		t.Fatalf("apps should be omitted: %s", b)
	}
}

func TestValidAppEntry(t *testing.T) {
	for _, ok := range []string{"index.html", "a/b.htm", "Docs/Index.HTML"} {
		if !ValidAppEntry(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"index.js", "a.html.gz", "", "../a.html", "a.svg"} {
		if ValidAppEntry(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
