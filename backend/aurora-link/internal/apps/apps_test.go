package apps

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"aurora-link/internal/hls"
	"aurora-link/internal/protocol"
)

func path(t *testing.T, p string) protocol.AppPath {
	t.Helper()
	ap, ok := protocol.ParseAppPath(p)
	if !ok {
		t.Fatalf("ParseAppPath(%q) failed", p)
	}
	return ap
}

var (
	pngHead  = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"), make([]byte, 32)...)
	jpgHead  = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 32)...)
	gifHead  = append([]byte("GIF89a"), make([]byte, 32)...)
	webpHead = append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 32)...)
	icoHead  = []byte{0, 0, 1, 0, 1, 0, 16, 16, 0, 0}
	wavHead  = []byte("RIFF\x00\x00\x00\x00WAVEfmt ")
	mp4Head  = []byte("\x00\x00\x00\x18ftypisom")
	gzHead   = []byte{0x1F, 0x8B, 0x08, 0, 0, 0, 0, 0}
	htmlBody = []byte("<!doctype html><script>alert(1)</script>")
)

// 表の全部の拡張子で、正しい先頭が通り、違う先頭（HTML）と空のファイルが断られる（確かめのある種類）。
func TestCheckPrefixEveryType(t *testing.T) {
	cases := []struct {
		path    string
		good    []byte
		checked bool // 中身を確かめる種類か（確かめない種類は何でも通る）
	}{
		{"a.html", htmlBody, false},
		{"a.htm", htmlBody, false},
		{"a.js", []byte("x()"), false},
		{"a.mjs", []byte("x()"), false},
		{"a.css", []byte("a{}"), false},
		{"a.json", []byte("{}"), false},
		{"a.svg", []byte("<svg/>"), false},
		{"a.txt", []byte("hi"), false},
		{"a.xml", []byte("<a/>"), false},
		{"a.data", []byte{1, 2, 3}, false},
		{"a.bin", []byte{1, 2, 3}, false},
		{"a.mem", []byte{1, 2, 3}, false},
		{"a.unityweb", []byte{1, 2, 3}, false},
		{"a.png", pngHead, true},
		{"a.jpg", jpgHead, true},
		{"a.jpeg", jpgHead, true},
		{"a.gif", gifHead, true},
		{"a.webp", webpHead, true},
		{"a.ico", icoHead, true},
		{"a.wasm", []byte("\x00asm\x01\x00\x00\x00"), true},
		{"a.woff", []byte("wOFF\x00\x01"), true},
		{"a.woff2", []byte("wOF2\x00\x01"), true},
		{"a.ttf", []byte{0, 1, 0, 0, 0, 9}, true},
		{"b.ttf", []byte("true\x00\x09"), true},
		{"a.otf", []byte("OTTO\x00\x09"), true},
		{"a.mp3", []byte("ID3\x04\x00"), true},
		{"b.mp3", []byte{0xFF, 0xFB, 0x90, 0x00}, true},
		{"a.ogg", []byte("OggS\x00\x02"), true},
		{"a.wav", wavHead, true},
		{"a.mp4", mp4Head, true},
		{"a.webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F}, true},
	}
	for _, c := range cases {
		ap := path(t, c.path)
		if err := CheckPrefix(ap, false, c.good); err != nil {
			t.Errorf("%s: good prefix rejected: %v", c.path, err)
		}
		if !c.checked {
			continue
		}
		if err := CheckPrefix(ap, false, htmlBody); !errors.Is(err, ErrPrefix) {
			t.Errorf("%s: HTML accepted", c.path)
		}
		if err := CheckPrefix(ap, false, nil); !errors.Is(err, ErrPrefix) {
			t.Errorf("%s: empty file accepted", c.path)
		}
		// 決まった場所のバイトを変えたら通らない（mp4 は 4〜7 バイト目、ほかは 1 バイト目）
		bad := append([]byte{}, c.good...)
		at := 0
		if c.path == "a.mp4" {
			at = 4
		}
		bad[at] ^= 0x55
		if CheckPrefix(ap, false, bad) == nil {
			t.Errorf("%s: changed magic accepted", c.path)
		}
	}
	// 画像の種類が拡張子と違う（png という名前の JPEG）
	if CheckPrefix(path(t, "a.png"), false, jpgHead) == nil {
		t.Error("jpeg named png accepted")
	}
	// 先頭に HTML の印がある ico
	if CheckPrefix(path(t, "a.ico"), false, append(append([]byte{}, icoHead...), []byte("<script>")...)) == nil {
		t.Error("ico with markup accepted")
	}
	// mp3 のフレームの先頭は上 3 ビットが立つ
	if CheckPrefix(path(t, "c.mp3"), false, []byte{0xFF, 0x1B}) == nil {
		t.Error("bad mp3 frame accepted")
	}
}

func TestCheckPrefixGzipRules(t *testing.T) {
	enc := path(t, "Build/g.wasm.gz")
	if err := CheckPrefix(enc, true, gzHead); err != nil {
		t.Fatal("gzip with marker rejected")
	}
	if CheckPrefix(enc, true, []byte("\x00asm")) == nil {
		t.Fatal("gzip marker without 1F 8B 08 accepted")
	}
	if CheckPrefix(enc, true, []byte{0x1F, 0x8B, 0x07}) == nil {
		t.Fatal("non-deflate gzip accepted")
	}
	if CheckPrefix(enc, true, nil) == nil {
		t.Fatal("empty gzip accepted")
	}
	// 印の無い Encoded は octet-stream で確かめない
	if CheckPrefix(enc, false, htmlBody) != nil {
		t.Fatal("unmarked encoded file should not be checked")
	}
	// Encoded でないパスに gzip の印は付けられない
	if CheckPrefix(path(t, "a.js"), true, gzHead) == nil {
		t.Fatal("gzip marker on a non-encoded path accepted")
	}
	if CheckPrefix(path(t, "a.png"), true, gzHead) == nil {
		t.Fatal("gzip marker on an image accepted")
	}
	// br の Encoded も同じ扱い（印は gzip だけ。印の無い br は octet-stream）
	br := path(t, "x.js.br")
	if CheckPrefix(br, false, []byte{1, 2, 3}) != nil || br.ContentType(false) != "application/octet-stream" {
		t.Fatal("unmarked br")
	}
}

func TestScanMarkup(t *testing.T) {
	for _, p := range []string{"a.png", "a.jpg", "a.gif", "a.webp", "a.ico"} {
		if !ScanMarkup(path(t, p), false) {
			t.Errorf("%s should be scanned", p)
		}
	}
	for _, p := range []string{"a.js", "a.html", "a.svg", "a.wasm", "g.wasm.gz", "a.mp4"} {
		if ScanMarkup(path(t, p), false) {
			t.Errorf("%s should not be scanned", p)
		}
	}
	if ScanMarkup(path(t, "g.data.gz"), true) {
		t.Error("gzip should not be scanned")
	}
	// 正しい PNG の 64 KiB 後ろに隠した <script は MarkupReader が見つける
	body := append(append(append([]byte{}, pngHead...), bytes.Repeat([]byte{0x42}, 64<<10)...), []byte("<script>")...)
	ap := path(t, "poly.png")
	prefix := body[:PrefixLen]
	if CheckPrefix(ap, false, prefix) != nil {
		t.Fatal("prefix should pass")
	}
	g := &hls.MarkupReader{R: bytes.NewReader(body[PrefixLen:])}
	g.S.Scan(prefix)
	if _, err := io.Copy(io.Discard, g); !errors.Is(err, hls.ErrMarkup) {
		t.Fatalf("hidden markup not found: %v", err)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestBudgetFiles(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	b := NewBudget(BudgetOptions{Now: c.now})
	k := Key("node", protocol.AppGame, "abc0123456")
	for i := 0; i < protocol.MaxAppFiles; i++ {
		if _, err := b.Begin(k, "f"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+itoa(i)+".js", 10); err != nil {
			t.Fatalf("file %d rejected: %v", i, err)
		}
	}
	// 同じパスは 2 回数えない
	if _, err := b.Begin(k, "fa0.js", 10); err != nil {
		t.Fatal("known path rejected")
	}
	// 超えるまでは Refuses しない（相手に取りに行く）
	if b.Refuses(k, "new.js") {
		t.Fatal("refused before the budget was exceeded")
	}
	if _, err := b.Begin(k, "new.js", 10); !errors.Is(err, ErrBudget) {
		t.Fatal("2001st file accepted")
	}
	files, _, blocked := b.Usage(k)
	if files != protocol.MaxAppFiles || !blocked {
		t.Fatalf("usage %d %v", files, blocked)
	}
	// 断ったあとも覚えたファイルは読める、新しいものは TTL まで断る（相手に取りに行かない）
	if _, err := b.Begin(k, "fa0.js", 10); err != nil {
		t.Fatal("known path rejected after block")
	}
	if b.Refuses(k, "fa0.js") || !b.Refuses(k, "new.js") || !b.Refuses(k, "other.js") {
		t.Fatal("Refuses after block: known paths pass, new paths are refused")
	}
	// ほかのアプリは別
	if b.Refuses(Key("node", protocol.AppGame, "zzz0123456"), "a.js") {
		t.Fatal("unknown app refused")
	}
	if _, err := b.Begin(Key("node", protocol.AppGame, "zzz0123456"), "a.js", 10); err != nil {
		t.Fatal("other app blocked")
	}
	// 24 時間使わなければ忘れる
	c.add(DefaultBudgetTTL)
	if b.Refuses(k, "new.js") {
		t.Fatal("refused after TTL")
	}
	if _, err := b.Begin(k, "new.js", 10); err != nil {
		t.Fatalf("after TTL: %v", err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestBudgetBytes(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	b := NewBudget(BudgetOptions{Now: c.now, MaxBytes: 1000})
	k := Key("n", protocol.AppSite, "abc0123456")
	// Content-Length あり
	if _, err := b.Begin(k, "a.data", 600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Begin(k, "b.data", 500); !errors.Is(err, ErrBudget) {
		t.Fatal("over budget by Content-Length accepted")
	}
	// Content-Length なし：流しながら数える
	b = NewBudget(BudgetOptions{Now: c.now, MaxBytes: 1000})
	tk, err := b.Begin(k, "a.data", -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := tk.Add(900); err != nil {
		t.Fatal(err)
	}
	if err := tk.Add(200); !errors.Is(err, ErrBudget) {
		t.Fatal("over budget while streaming accepted")
	}
	// 同じファイルを読み直しても増えない
	b = NewBudget(BudgetOptions{Now: c.now, MaxBytes: 1000})
	for i := 0; i < 5; i++ {
		tk, err := b.Begin(k, "a.data", 400)
		if err != nil {
			t.Fatalf("reread %d: %v", i, err)
		}
		if err := tk.Add(400); err != nil {
			t.Fatalf("reread %d add: %v", i, err)
		}
	}
	if _, n, _ := b.Usage(k); n != 400 {
		t.Fatalf("bytes %d, want 400", n)
	}
	// 前より大きくなった分だけ足す
	if _, err := b.Begin(k, "a.data", 700); err != nil {
		t.Fatal(err)
	}
	if _, n, _ := b.Usage(k); n != 700 {
		t.Fatalf("bytes %d, want 700", n)
	}
	// nil の Ticket は何もしない
	var nt *Ticket
	if nt.Add(10) != nil {
		t.Fatal("nil ticket")
	}
}

func TestBudgetMaxAppsAndForget(t *testing.T) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	b := NewBudget(BudgetOptions{Now: c.now})
	for i := 0; i < DefaultBudgetMaxApps+10; i++ {
		if _, err := b.Begin(Key("n", "game", itoa(i)), "a.js", 1); err != nil {
			t.Fatal(err)
		}
	}
	if b.Len() != DefaultBudgetMaxApps {
		t.Fatalf("len %d", b.Len())
	}
	// 一番古いものから忘れる
	if f, _, _ := b.Usage(Key("n", "game", "0")); f != 0 {
		t.Fatal("oldest app should be forgotten")
	}
	if f, _, _ := b.Usage(Key("n", "game", itoa(DefaultBudgetMaxApps+9))); f != 1 {
		t.Fatal("newest app missing")
	}
	b.Begin(Key("m", "game", "x"), "a.js", 1)
	b.ForgetPrefix("n/")
	if b.Len() != 1 {
		t.Fatalf("after ForgetPrefix len %d", b.Len())
	}
}
