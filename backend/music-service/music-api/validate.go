package main

// validate.go：入力の検証（音声・画像の先頭バイトでの判定、文字数の確認、表示用のファイル名、LIKE のエスケープ）。
// どれも外部に触れない純粋な関数なので、validate_test.go で確かめる。

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// 入力の文字数の上限（Docs/Music.md 8 章。title・artist は VARCHAR(255) に合わせる）。
const (
	maxTitleRunes       = 255
	maxArtistRunes      = 255
	maxDescriptionRunes = 5000
	// maxTeamIDLen は team_id（VARCHAR(24)）の長さの上限。
	maxTeamIDLen = 24
	// maxQueryRunes は一覧の検索語 q の上限。
	maxQueryRunes = 255
)

// isAudioHeader はファイルの先頭のバイトが、受け付ける音声の形式か（Docs/Music.md 6 章）を返す。
// 申告の Content-Type や拡張子は信じず、ここで判定したものだけを受け付ける。
func isAudioHeader(b []byte) bool {
	switch {
	// ID3 タグ付きの MP3（など）
	case bytes.HasPrefix(b, []byte("ID3")):
		return true
	// MPEG のフレーム同期（0xFF と次のバイトの上位 3 ビット。タグ無しの MP3 / AAC ADTS）
	case len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0:
		return true
	// FLAC
	case bytes.HasPrefix(b, []byte("fLaC")):
		return true
	// Ogg（Vorbis / Opus）
	case bytes.HasPrefix(b, []byte("OggS")):
		return true
	// WAV（RIFF....WAVE）
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE")):
		return true
	// AIFF / AIFC（FORM....AIFF / FORM....AIFC）
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("FORM")) && (bytes.Equal(b[8:12], []byte("AIFF")) || bytes.Equal(b[8:12], []byte("AIFC"))):
		return true
	// M4A / MP4（4 バイト目からの ftyp）
	case len(b) >= 8 && bytes.Equal(b[4:8], []byte("ftyp")):
		return true
	// WebM / Matroska（EBML ヘッダー）
	case bytes.HasPrefix(b, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return true
	}
	return false
}

// imageInputFormats は受け付ける画像の MIME タイプ（先頭 512 バイトから判定）と、ffmpeg に読ませるときの入力形式（-f）。
// 形式を決めて読ませることで、画像のふりをした別の形式（プレイリストなど）を ffmpeg に解釈させない。
var imageInputFormats = map[string]string{
	"image/jpeg": "jpeg_pipe",
	"image/png":  "png_pipe",
	"image/gif":  "gif",
	"image/webp": "webp_pipe",
}

// imageExtensions は受け付ける画像の MIME タイプと、SFSP へ送るときのファイル名の拡張子。
var imageExtensions = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

// detectImage は先頭のバイトから画像の形式を判定し、受け付ける形式（JPEG / PNG / GIF / WebP）なら MIME タイプと true を返す。
func detectImage(head []byte) (string, bool) {
	ct := http.DetectContentType(head)
	if _, ok := imageInputFormats[ct]; !ok {
		return ct, false
	}
	return ct, true
}

// validateText は 1 つの入力欄を確かめ、問題があれば利用者に返す文言を返す（無ければ空文字）。
// 文字数は Unicode の文字（rune）で数える（PostgreSQL の VARCHAR(n) と同じ数え方）。
// 不正な UTF-8 と NUL は PostgreSQL が受け付けないので、ここで 400 にする。
func validateText(field, value string, maxRunes int) string {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return field + " contains invalid characters"
	}
	if utf8.RuneCountInString(value) > maxRunes {
		return field + " is too long"
	}
	return ""
}

// validateMusicText は曲名・アーティスト・説明を確かめ、問題があれば利用者に返す文言を返す（無ければ空文字）。
// 曲名は必須（空白だけも不可）。呼び出し側で前後の空白を除いた値を渡す。
func validateMusicText(title, artist, description string) string {
	if title == "" {
		return "title is required"
	}
	if msg := validateText("title", title, maxTitleRunes); msg != "" {
		return msg
	}
	if msg := validateText("artist", artist, maxArtistRunes); msg != "" {
		return msg
	}
	return validateText("description", description, maxDescriptionRunes)
}

// displayFilename はユーザーのファイル名からディレクトリ部分と制御文字を除き、VARCHAR(255) に収まるよう切り詰める。
// ローカルのファイル名や MinIO のキーには使わない（DB の表示用と SFSP へのフォーム用）。
func displayFilename(name string) string {
	name = strings.ToValidUTF8(name, "")
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "audio"
	}
	return truncateRunes(name, 255)
}

// truncateRunes は s を先頭から limit 文字（rune）までに切り詰める。
func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	n := 0
	for i := range s {
		if n == limit {
			return s[:i]
		}
		n++
	}
	return s
}

// sanitizeTag はファイルのタグ（artist など）を DB に入れられる形にする。
// 不正な UTF-8・制御文字を除き、前後の空白を落とし、limit 文字に切り詰める。
func sanitizeTag(s string, limit int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return truncateRunes(strings.TrimSpace(s), limit)
}

// escapeLike は LIKE / ILIKE のパターンに入れる文字列の \ % _ をエスケープする
// （PostgreSQL の LIKE の既定のエスケープ文字は \）。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// nullIfEmpty は空文字なら nil（SQL の NULL）、そうでなければ s を返す。
func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}
