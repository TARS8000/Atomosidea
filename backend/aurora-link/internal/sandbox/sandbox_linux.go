//go:build linux

package sandbox

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// Landlock のシステムコールの番号（全部のアーキテクチャで同じ）と定数（include/uapi/linux/landlock.h）。
const (
	sysLandlockCreateRuleset = 444
	sysLandlockAddRule       = 445
	sysLandlockRestrictSelf  = 446

	createRulesetVersion = 1 << 0
	rulePathBeneath      = 1

	prSetNoNewPrivs = 38
	oPath           = 0x200000 // O_PATH（syscall には無い。x86_64・aarch64 で同じ）

	accessExecute    = 1 << 0
	accessWriteFile  = 1 << 1
	accessRemoveDir  = 1 << 4
	accessRemoveFile = 1 << 5
	accessMakeChar   = 1 << 6
	accessMakeDir    = 1 << 7
	accessMakeReg    = 1 << 8
	accessMakeSock   = 1 << 9
	accessMakeFifo   = 1 << 10
	accessMakeBlock  = 1 << 11
	accessMakeSym    = 1 << 12
	accessRefer      = 1 << 13 // ABI 2
	accessTruncate   = 1 << 14 // ABI 3
)

// ABI は Landlock の版（1 以上）。使えなければ ErrUnsupported。
func ABI() (int, error) {
	r, _, e := syscall.Syscall(sysLandlockCreateRuleset, 0, 0, createRulesetVersion)
	switch {
	case e == syscall.ENOSYS || e == syscall.EOPNOTSUPP:
		return 0, ErrUnsupported
	case e == syscall.EPERM:
		return 0, errors.New("sandbox: landlock_create_ruleset refused (seccomp?)")
	case e != 0:
		return 0, fmt.Errorf("sandbox: landlock_create_ruleset: %w", e)
	}
	if int(r) < 1 {
		return 0, ErrUnsupported
	}
	return int(r), nil
}

// handledAccess は Landlock に見張らせる操作（読むことは見張らない）。
func handledAccess(abi int) uint64 {
	h := uint64(accessExecute | accessWriteFile | accessRemoveDir | accessRemoveFile | accessMakeChar |
		accessMakeDir | accessMakeReg | accessMakeSock | accessMakeFifo | accessMakeBlock | accessMakeSym)
	if abi >= 2 {
		h |= accessRefer
	}
	if abi >= 3 {
		h |= accessTruncate
	}
	return h
}

// writableAccess は Writable の下で許す操作（普通のファイルとディレクトリを書く・作る・消す・名前を変える）。
// 実行・デバイス・ソケット・FIFO・シンボリックリンクを作ることは許さない。
func writableAccess(abi int) uint64 {
	a := uint64(accessWriteFile | accessRemoveDir | accessRemoveFile | accessMakeDir | accessMakeReg)
	if abi >= 2 {
		a |= accessRefer
	}
	if abi >= 3 {
		a |= accessTruncate
	}
	return a
}

// prepare は決まりの集まり（ruleset）を作る。返した fd は呼び出し側が閉じる。
func prepare(opts Options) (int, int, error) {
	abi, err := ABI()
	if err != nil {
		return -1, 0, err
	}
	var attr [8]byte // struct landlock_ruleset_attr の handled_access_fs だけ（古い版の大きさ）
	binary.NativeEndian.PutUint64(attr[:], handledAccess(abi))
	r, _, e := syscall.Syscall(sysLandlockCreateRuleset, uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)), 0)
	if e != 0 {
		return -1, 0, fmt.Errorf("sandbox: landlock_create_ruleset: %w", e)
	}
	fd := int(r)
	for _, dir := range opts.Writable {
		if err := addWritable(fd, dir, writableAccess(abi)); err != nil {
			syscall.Close(fd)
			return -1, 0, err
		}
	}
	return fd, abi, nil
}

func addWritable(rulesetFd int, dir string, access uint64) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("sandbox: writable dir must be absolute: %q", dir)
	}
	pfd, err := syscall.Open(dir, oPath|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("sandbox: open %s: %w", dir, err)
	}
	defer syscall.Close(pfd)
	// struct landlock_path_beneath_attr { __u64 allowed_access; __s32 parent_fd; } __attribute__((packed))
	var rule [12]byte
	binary.NativeEndian.PutUint64(rule[0:8], access)
	binary.NativeEndian.PutUint32(rule[8:12], uint32(int32(pfd)))
	_, _, e := syscall.Syscall6(sysLandlockAddRule, uintptr(rulesetFd), rulePathBeneath, uintptr(unsafe.Pointer(&rule[0])), 0, 0, 0)
	if e != 0 {
		return fmt.Errorf("sandbox: landlock_add_rule %s: %w", dir, e)
	}
	return nil
}

// Apply はこのプロセスの全部のスレッドを閉じ込め、Landlock の版を返す（元には戻せない）。
// cgo を使うバイナリ（-race の試験など）では syscall.AllThreadsSyscall が使えないので誤りになる。
func Apply(opts Options) (int, error) {
	fd, abi, err := prepare(opts)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(fd)
	// Landlock は no_new_privs が要る（compose の no-new-privileges で既に 1。念のため全部のスレッドに）
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0); e != 0 && !noNewPrivsSet() {
		return 0, fmt.Errorf("sandbox: prctl(PR_SET_NO_NEW_PRIVS): %w", e)
	}
	if _, _, e := syscall.AllThreadsSyscall(sysLandlockRestrictSelf, uintptr(fd), 0, 0); e != 0 {
		return 0, fmt.Errorf("sandbox: landlock_restrict_self: %w", e)
	}
	return abi, nil
}

// applyThread は今のスレッドだけを閉じ込める（試験で、cgo のあるバイナリの中で決まりの中身を確かめる用。
// 呼び出し側が runtime.LockOSThread しておくこと）。
func applyThread(opts Options) (int, error) {
	fd, abi, err := prepare(opts)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(fd)
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 && !noNewPrivsSet() {
		return 0, fmt.Errorf("sandbox: prctl(PR_SET_NO_NEW_PRIVS): %w", e)
	}
	if _, _, e := syscall.RawSyscall(sysLandlockRestrictSelf, uintptr(fd), 0, 0); e != 0 {
		return 0, fmt.Errorf("sandbox: landlock_restrict_self: %w", e)
	}
	return abi, nil
}

// noNewPrivsSet は /proc/thread-self/status の NoNewPrivs が 1 か。
func noNewPrivsSet() bool {
	b, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		return false
	}
	return bytes.Contains(b, []byte("\nNoNewPrivs:\t1"))
}
