// Package sandbox は、動き出した aurora-edge・aurora-core が自分自身を Landlock で閉じ込める。
//
// seccomp（seccomp/aurora.json）は PROT_EXEC の mmap・mprotect を断るが、それだけでは「実行できるメモリを
// 作らせない」ことにならない：
//   - /proc/self/mem を O_RDWR で開けば、読み取り専用の自分のコード（.text）を書き換えられる（FOLL_FORCE）。
//   - edge の /data（名前付きボリューム、noexec にできない）に ELF を書けば execve で動かせる
//     （execve は runc と docker exec のために seccomp で許している）。
//
// そこで起動の直後に Landlock を掛ける（全部のスレッドに。syscall.AllThreadsSyscall）：
//   - 実行（EXECUTE）はどこでも不可。
//   - 書き込み（WRITE_FILE・作る・消す・名前を変える・切り詰める）は Writable の下だけ（edge は /data、core はどこも不可）。
//     /proc/self/mem を書き込みで開くことも、これで断られる。
//   - 読むことは制限しない（Go の実行時・CA 証明書・/proc を読む）。
//
// docker exec で動かすもの（healthcheck・selfcheck・isolate など）はサーバーの子ではないので、これに縛られない。
package sandbox

import (
	"errors"
	"log/slog"
)

// Options は閉じ込め方。
type Options struct {
	// Writable はファイルを書いてよいディレクトリ（その下全部）。存在していること。
	Writable []string
}

// ErrUnsupported はカーネルが Landlock を使えない（古い・無効）。
var ErrUnsupported = errors.New("sandbox: landlock is not supported by this kernel")

// Mode は AURORA_LANDLOCK の値。
type Mode string

const (
	// ModeRequired は Landlock を掛けられなければ起動しない（既定）。
	ModeRequired Mode = "required"
	// ModeBestEffort は掛けられなければ警告だけ出して動く（Landlock の無い古いカーネル用）。
	ModeBestEffort Mode = "best-effort"
)

// ParseMode は AURORA_LANDLOCK を読む（空なら required）。
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", ModeRequired:
		return ModeRequired, nil
	case ModeBestEffort:
		return ModeBestEffort, nil
	}
	return "", errors.New("sandbox: AURORA_LANDLOCK must be required or best-effort")
}

// Enforce は mode に従って Apply する。required で掛けられなければ誤り（起動しない）、
// best-effort なら警告を出して続ける。
func Enforce(mode Mode, opts Options, log *slog.Logger) error {
	abi, err := Apply(opts)
	if err == nil {
		log.Info("landlock sandbox applied", "abi", abi, "writable", opts.Writable)
		return nil
	}
	if mode == ModeBestEffort {
		log.Warn("landlock sandbox NOT applied (AURORA_LANDLOCK=best-effort); running without it", "err", err.Error())
		return nil
	}
	return err
}
