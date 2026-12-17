// Package apps はゲーム・静的サイト（アプリ。Docs/AuroraLink.md 4.13）のファイルの中身の確かめ（先頭のマジック・
// 画像の残りの印）と、取り込む側の 1 アプリの予算（ファイルの数と合計の大きさ）をまとめる。
//
// 種類（拡張子 → Content-Type）とパスの決まりは protocol（ParseAppPath・AppPath.ContentType）。ここは
// 「その種類と言ってよい中身か」だけを見る。HTML・JavaScript・CSS・SVG・XML・JSON・テキストは確かめようがない
// （動く中身は、この鯖の画面とは別のサイトと CSP で閉じ込める）。
package apps

import (
	"bytes"
	"errors"

	"aurora-link/internal/hls"
	"aurora-link/internal/protocol"
)

// PrefixLen は先頭を確かめるのに読む長さ（短いファイルは全部）。
const PrefixLen = 512

// ErrPrefix は先頭が種類と合わない（その種類のファイルでない）。
var ErrPrefix = errors.New("apps: content does not match its type")

// gzipMagic は gzip（RFC 1952、deflate）の先頭。
var gzipMagic = []byte{0x1F, 0x8B, 0x08}

// imageTypes は先頭を hls.SniffImage で確かめ、残りも hls.MarkupScanner で確かめる種類。
var imageTypes = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"gif":  "image/gif",
	"webp": "image/webp",
}

// ScanMarkup は本文の残りにも HTML・SVG・スクリプトの印（hls.MarkupScanner）が無いかを確かめる種類か
// （画像と ico。画像と HTML の両方として読める「ポリグロット」を渡さない）。gzip のものは見ない（画像は圧縮の印を付けられない）。
func ScanMarkup(p protocol.AppPath, gzipped bool) bool {
	if gzipped || p.Encoded {
		return false
	}
	_, img := imageTypes[p.Ext]
	return img || p.Ext == "ico"
}

// CheckPrefix はファイルの先頭 prefix（PrefixLen バイトまで。短いファイルは全部）が p の種類と合うかを確かめる。
// gzipped は gzip の印があるか（Encoded のときだけ。印があれば先頭は 1F 8B 08）。印の無い Encoded のファイルは
// application/octet-stream なので確かめない。確かめのある種類は空のファイルを通さない。
func CheckPrefix(p protocol.AppPath, gzipped bool, prefix []byte) error {
	if gzipped {
		if !p.Encoded || !bytes.HasPrefix(prefix, gzipMagic) {
			return ErrPrefix
		}
		return nil
	}
	if p.Encoded {
		return nil
	}
	if want, ok := imageTypes[p.Ext]; ok {
		if ct, ok := hls.SniffImage(prefix); !ok || ct != want {
			return ErrPrefix
		}
		return nil
	}
	ok := true
	switch p.Ext {
	case "ico":
		ok = bytes.HasPrefix(prefix, []byte{0, 0, 1, 0}) && len(prefix) >= 6 && !hls.HasMarkup(prefix)
	case "wasm":
		ok = bytes.HasPrefix(prefix, []byte{0x00, 0x61, 0x73, 0x6D})
	case "woff":
		ok = bytes.HasPrefix(prefix, []byte("wOFF"))
	case "woff2":
		ok = bytes.HasPrefix(prefix, []byte("wOF2"))
	case "ttf":
		ok = bytes.HasPrefix(prefix, []byte{0, 1, 0, 0}) || bytes.HasPrefix(prefix, []byte("true"))
	case "otf":
		ok = bytes.HasPrefix(prefix, []byte("OTTO"))
	case "mp3":
		ok = bytes.HasPrefix(prefix, []byte("ID3")) || (len(prefix) >= 2 && prefix[0] == 0xFF && prefix[1]&0xE0 == 0xE0)
	case "ogg":
		ok = bytes.HasPrefix(prefix, []byte("OggS"))
	case "wav":
		ok = len(prefix) >= 12 && bytes.HasPrefix(prefix, []byte("RIFF")) && bytes.Equal(prefix[8:12], []byte("WAVE"))
	case "mp4":
		ok = len(prefix) >= 8 && bytes.Equal(prefix[4:8], []byte("ftyp"))
	case "webm":
		ok = bytes.HasPrefix(prefix, []byte{0x1A, 0x45, 0xDF, 0xA3})
	}
	if !ok {
		return ErrPrefix
	}
	return nil
}
