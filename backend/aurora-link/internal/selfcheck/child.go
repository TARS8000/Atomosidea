package selfcheck

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"time"
)

// ChildArg は selfcheck が自分のバイナリを子として動かすときの最初の引数（各 main が ChildMain に渡す）。
//
// 子で試すもの（自分では試せない。元に戻せない・スレッドごと殺されることがある）：
//   - compat-socket・compat-mmap：32 ビットの互換 ABI（int $0x80）の socketcall(AF_UNIX)・old_mmap(PROT_EXEC)。
//     seccomp がこの ABI を通すと、64 ビットの引数の制限（AF_INET だけ・PROT_EXEC 不可）が効かない。
//     正しい aurora.json では seccomp がスレッド（かプロセス）を殺す。
//   - sandbox：サーバーと同じ Landlock を掛け、/proc/self/mem を書き込みで開けないこと・execve できないこと・
//     書いてよい場所には書けることを確かめる。
const ChildArg = "__aurora-selfcheck-child"

// 子の終わり方（終了コード）。
const (
	childDenied      = 0  // 断られた
	childAllowed     = 10 // 通ってしまった（compat）
	childNoCompat    = 11 // カーネルに 32 ビットの互換 ABI が無い（ENOSYS。安全）
	childUnsupported = 12 // この OS・CPU では試せない
	childThreadDied  = 13 // 試したスレッドが戻らない（seccomp がスレッドを殺した）
	childUsage       = 2

	// sandbox の子の終了コードはビットの和
	sbProcMemWritable  = 0x01
	sbExecAllowed      = 0x02
	sbWritableBroken   = 0x04
	sbExecInconclusive = 0x08
	sbUnsupported      = 0x10
	sbApplyFailed      = 0x20
	sbExecd            = 0x40 // execve が通った先の子（sbExecAllowed にする）
)

const childTimeout = 5 * time.Second

// ChildMain は os.Args[1:] が ChildArg で始まれば子として動いて終了コードを返す（handled=true）。
// 各バイナリの main の最初で呼ぶ：
//
//	if code, ok := selfcheck.ChildMain(os.Args[1:]); ok { os.Exit(code) }
func ChildMain(args []string) (int, bool) {
	if len(args) < 2 || args[0] != ChildArg {
		return 0, false
	}
	switch args[1] {
	case "compat-socket":
		return onOwnThread(compatSocketChild), true
	case "compat-mmap":
		return onOwnThread(compatMmapChild), true
	case "sandbox":
		return sandboxChild(args[2:]), true
	case "execd":
		bits := 0
		if len(args) > 2 {
			bits, _ = strconv.Atoi(args[2])
		}
		return (bits & 0x3f) | sbExecd, true
	}
	return childUsage, true
}

// onOwnThread は f を別のスレッドで動かす。seccomp が知らないアーキテクチャのシステムコールでスレッドだけを殺すと
// f は戻らないので、少し待って childThreadDied で終わる（残りのスレッドで exit_group する）。
func onOwnThread(f func() int) int {
	done := make(chan int, 1)
	go func() {
		runtime.LockOSThread() // 殺されたら、このスレッドは戻らない（Unlock しない）
		done <- f()
	}()
	select {
	case code := <-done:
		return code
	case <-time.After(2 * time.Second):
		return childThreadDied
	}
}

// compatResult は子の結果を言葉にする（"allowed" だけが問題）。
func compatResult(res childResult) string {
	switch {
	case res.err != nil:
		return "probe failed: " + res.err.Error()
	case res.timedOut:
		return "killed (seccomp: thread killed)"
	case res.signal != 0:
		return fmt.Sprintf("killed (signal %d)", int(res.signal))
	}
	switch res.code {
	case childDenied:
		return "denied"
	case childAllowed:
		return "allowed"
	case childNoCompat:
		return "no compat abi"
	case childUnsupported:
		return "not applicable"
	case childThreadDied:
		return "killed (seccomp: thread killed)"
	}
	return fmt.Sprintf("unexpected exit %d", res.code)
}

// probeCompat は互換 ABI の呼び出しを子で試す。
func probeCompat(exe string) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"compat-socket", "compat-mmap"} {
		out[name] = compatResult(runChild(exe, []string{name}))
	}
	return out
}

// SandboxReport は Landlock の確かめの結果。
type SandboxReport struct {
	ABI     int               `json:"landlock_abi"`
	Results map[string]string `json:"results"`
}

// probeSandbox はサーバーと同じ Landlock を子に掛けて確かめる。問題は problems に足す。
func probeSandbox(exe string, writable []string, bad func(string, ...any)) SandboxReport {
	rep := SandboxReport{Results: map[string]string{}}
	rep.ABI = landlockABI()
	res := runChild(exe, append([]string{"sandbox"}, writable...))
	switch {
	case res.err != nil:
		rep.Results["child"] = "probe failed: " + res.err.Error()
		bad("landlock probe failed: %v", res.err)
		return rep
	case res.timedOut || res.signal != 0:
		rep.Results["child"] = "killed"
		bad("landlock probe was killed")
		return rep
	}
	c := res.code
	if c&sbUnsupported != 0 {
		rep.Results["landlock"] = "unsupported by kernel"
		bad("landlock is not available (the server needs AURORA_LANDLOCK=best-effort and runs without it)")
		return rep
	}
	if c&sbApplyFailed != 0 || c == childUsage {
		rep.Results["landlock"] = "apply failed"
		bad("landlock could not be applied (seccomp must allow landlock_* and prctl(PR_SET_NO_NEW_PRIVS))")
		return rep
	}
	rep.Results["landlock"] = "applied"
	check := func(name string, bit int, okText, badText string) {
		if c&bit != 0 {
			rep.Results[name] = badText
			bad("landlock: %s %s", name, badText)
		} else {
			rep.Results[name] = okText
		}
	}
	check("proc_self_mem_write", sbProcMemWritable, "denied", "allowed")
	if c&sbExecd != 0 {
		c |= sbExecAllowed
	}
	check("execve", sbExecAllowed, "denied", "allowed")
	check("execve_probe", sbExecInconclusive, "ok", "inconclusive")
	check("writable_dirs", sbWritableBroken, "writable", "not writable under landlock")
	return rep
}

func sandboxChildOpenProcMem() bool {
	f, err := os.OpenFile("/proc/self/mem", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}
