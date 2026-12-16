//go:build linux

package selfcheck

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"time"

	"aurora-link/internal/sandbox"
)

// childResult は子の終わり方。
type childResult struct {
	code     int
	signal   syscall.Signal
	timedOut bool
	err      error
}

// runChild は自分のバイナリを ChildArg 付きで動かし、終わるのを待つ（childTimeout を過ぎたら SIGKILL）。
// os/exec は使わない（dup3・pidfd・kill は seccomp が断る。fd 0・1・2 はそのまま渡し、子は何も書かない）。
func runChild(exe string, args []string) childResult {
	argv := append([]string{exe, ChildArg}, args...)
	pid, err := syscall.ForkExec(exe, argv, &syscall.ProcAttr{Env: []string{}, Files: []uintptr{0, 1, 2}})
	if err != nil {
		return childResult{err: err}
	}
	type waited struct {
		ws  syscall.WaitStatus
		err error
	}
	ch := make(chan waited, 1)
	go func() {
		for {
			var ws syscall.WaitStatus
			_, err := syscall.Wait4(pid, &ws, 0, nil)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			ch <- waited{ws, err}
			return
		}
	}()
	timedOut := false
	var w waited
	select {
	case w = <-ch:
	case <-time.After(childTimeout):
		// seccomp がスレッドだけを殺すと、残りのスレッドが待ち続ける。プロセスごと止める（kill は seccomp が断るので、
		// 生きているスレッド全部に tgkill。殺された先頭のスレッドに送っても届かない）
		timedOut = true
		killAllThreads(pid)
		select {
		case w = <-ch:
		case <-time.After(childTimeout):
			return childResult{err: errors.New("child did not exit")}
		}
	}
	if w.err != nil {
		return childResult{err: w.err}
	}
	switch {
	case timedOut:
		return childResult{timedOut: true}
	case w.ws.Signaled():
		return childResult{signal: w.ws.Signal()}
	}
	return childResult{code: w.ws.ExitStatus()}
}

// killAllThreads は pid のスレッド全部に SIGKILL を送る（/proc/<pid>/task を読む）。
func killAllThreads(pid int) {
	_ = syscall.Tgkill(pid, pid, syscall.SIGKILL)
	entries, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return
	}
	for _, e := range entries {
		if tid, err := strconv.Atoi(e.Name()); err == nil {
			_ = syscall.Tgkill(pid, tid, syscall.SIGKILL)
		}
	}
}

func landlockABI() int {
	abi, err := sandbox.ABI()
	if err != nil {
		return 0
	}
	return abi
}

// sandboxChild はサーバーと同じ Landlock を自分に掛けてから、断られるはずのことを試す（終了コードはビットの和）。
func sandboxChild(writable []string) int {
	if _, err := sandbox.Apply(sandbox.Options{Writable: writable}); err != nil {
		if errors.Is(err, sandbox.ErrUnsupported) {
			return sbUnsupported
		}
		return sbApplyFailed
	}
	bits := 0
	if sandboxChildOpenProcMem() {
		bits |= sbProcMemWritable
	}
	for _, d := range writable {
		if tryWrite(d) != "writable" {
			bits |= sbWritableBroken
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return bits | sbExecInconclusive
	}
	// 通ってしまえば execd の子になり、sbExecd 付きで終わる
	err = syscall.Exec(exe, []string{exe, ChildArg, "execd", strconv.Itoa(bits)}, []string{})
	if errors.Is(err, syscall.EACCES) {
		return bits
	}
	return bits | sbExecInconclusive
}
