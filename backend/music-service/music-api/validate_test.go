package main

import (
	"strings"
	"testing"
)

func TestIsAudioHeader(t *testing.T) {
	cases := []struct {
		name string
		head []byte
		want bool
	}{
		{"id3", []byte("ID3\x04\x00\x00\x00\x00\x00\x00"), true},
		{"mpeg frame sync", []byte{0xFF, 0xFB, 0x90, 0x64}, true},
		{"adts", []byte{0xFF, 0xF1, 0x50, 0x80}, true},
		{"flac", []byte("fLaC\x00\x00\x00\x22"), true},
		{"ogg", []byte("OggS\x00\x02"), true},
		{"wav", []byte("RIFF\x24\x08\x00\x00WAVEfmt "), true},
		{"aiff", []byte("FORM\x00\x00\x00\x00AIFFCOMM"), true},
		{"aifc", []byte("FORM\x00\x00\x00\x00AIFCFVER"), true},
		{"m4a", []byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00"), true},
		{"webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F}, true},
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0}, false},
		{"webp (RIFF but not WAVE)", []byte("RIFF\x24\x08\x00\x00WEBPVP8 "), false},
		{"form but not aiff", []byte("FORM\x00\x00\x00\x00ILBM"), false},
		{"html", []byte("<!DOCTYPE html>"), false},
		{"m3u8", []byte("#EXTM3U\n"), false},
		{"short riff", []byte("RIFF"), false},
		{"single 0xff", []byte{0xFF}, false},
		{"empty", nil, false},
	}
	for _, c := range cases {
		if got := isAudioHeader(c.head); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestDetectImage(t *testing.T) {
	cases := []struct {
		name   string
		head   []byte
		wantOK bool
		wantCT string
	}{
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, true, "image/jpeg"},
		{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00"), true, "image/png"},
		{"gif", []byte("GIF89a\x01\x00"), true, "image/gif"},
		{"webp", []byte("RIFF\x24\x08\x00\x00WEBPVP8 "), true, "image/webp"},
		{"svg", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>"), false, ""},
		{"html", []byte("<html><body></body></html>"), false, ""},
	}
	for _, c := range cases {
		ct, ok := detectImage(c.head)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v want %v (ct=%s)", c.name, ok, c.wantOK, ct)
			continue
		}
		if ok && ct != c.wantCT {
			t.Errorf("%s: ct=%s want %s", c.name, ct, c.wantCT)
		}
		if ok && (imageInputFormats[ct] == "" || imageExtensions[ct] == "") {
			t.Errorf("%s: missing input format or extension for %s", c.name, ct)
		}
	}
}

func TestValidateMusicText(t *testing.T) {
	long := func(n int) string { return strings.Repeat("あ", n) }
	cases := []struct {
		name                       string
		title, artist, description string
		ok                         bool
	}{
		{"ok", "曲名", "アーティスト", "説明", true},
		{"empty title", "", "a", "", false},
		{"title 255 runes (multibyte)", long(255), "", "", true},
		{"title 256 runes", long(256), "", "", false},
		{"artist 255 runes", "t", long(255), "", true},
		{"artist 256 runes", "t", long(256), "", false},
		{"description 5000 runes", "t", "", long(5000), true},
		{"description 5001 runes", "t", "", long(5001), false},
		{"invalid utf8", "t\xff", "", "", false},
		{"nul", "t", "a\x00b", "", false},
	}
	for _, c := range cases {
		msg := validateMusicText(c.title, c.artist, c.description)
		if (msg == "") != c.ok {
			t.Errorf("%s: msg=%q ok want %v", c.name, msg, c.ok)
		}
	}
}

func TestEscapeLike(t *testing.T) {
	cases := map[string]string{
		"abc":     "abc",
		"100%":    `100\%`,
		"a_b":     `a\_b`,
		`back\sl`: `back\\sl`,
		`%_\`:     `\%\_\\`,
	}
	for in, want := range cases {
		if got := escapeLike(in); got != want {
			t.Errorf("escapeLike(%q) = %q want %q", in, got, want)
		}
	}
}

func TestDisplayFilename(t *testing.T) {
	cases := map[string]string{
		"song.mp3":               "song.mp3",
		"../../etc/passwd":       "passwd",
		`C:\Users\me\曲.flac`:     "曲.flac",
		"a\x00b\nc.wav":          "abc.wav",
		"":                       "audio",
		"..":                     "audio",
		strings.Repeat("あ", 300): strings.Repeat("あ", 255),
	}
	for in, want := range cases {
		if got := displayFilename(in); got != want {
			t.Errorf("displayFilename(%q) = %q want %q", in, got, want)
		}
	}
}

func TestSanitizeTag(t *testing.T) {
	if got := sanitizeTag("  Artist\x01 Name \n", 255); got != "Artist Name" {
		t.Errorf("got %q", got)
	}
	if got := sanitizeTag(strings.Repeat("x", 300), 255); len(got) != 255 {
		t.Errorf("not truncated: %d", len(got))
	}
	if got := sanitizeTag("ok\xff", 255); got != "ok" {
		t.Errorf("invalid utf8 not removed: %q", got)
	}
}

func TestIsValidMusicID(t *testing.T) {
	for _, id := range []string{"0123456789", "abcdef0123"} {
		if !isValidMusicID(id) {
			t.Errorf("%q should be valid", id)
		}
	}
	for _, id := range []string{"", "upload", "0123456789a", "012345678", "ABCDEF0123", "01234/6789", "ghijklmnop"} {
		if isValidMusicID(id) {
			t.Errorf("%q should be invalid", id)
		}
	}
}
