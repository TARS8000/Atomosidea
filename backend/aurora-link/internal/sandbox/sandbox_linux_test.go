//go:build linux

package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// Landlock は元に戻せないので、試験は自分（試験のバイナリ）を子として動かし、子の中で掛けて試す。
const (
	childArg = "__sandbox-test-child"
	execdArg = "__sandbox-test-execd"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case childArg:
			os.Exit(childMain(os.Args[2:]))
		case execdArg:
			fmt.Println(`{"execd":"yes"}`)
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// childMain は Landlock を掛けてから試し、結果を JSON で出す。args: mode（thread・all） writable other
func childMain(args []string) int {
	mode, writable, other := args[0], args[1], args[2]
	res := map[string]string{}
	emit := func() int {
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
		return 0
	}
	var err error
	if mode == "thread" {
		runtime.LockOSThread() // 閉じ込めるのはこのスレッドだけ。試すこともこのスレッドで
		_, err = applyThread(Options{Writable: []string{writable}})
	} else {
		_, err = Apply(Options{Writable: []string{writable}})
	}
	if err != nil {
		res["apply"] = err.Error()
		if errors.Is(err, ErrUnsupported) {
			res["apply"] = "unsupported"
		}
		return emit()
	}
	res["apply"] = "ok"
	probe := func(prefix string) {
		res[prefix+"proc_mem_rw"] = errText(openClose("/proc/self/mem", os.O_RDWR))
		res[prefix+"proc_mem_ro"] = errText(openClose("/proc/self/mem", os.O_RDONLY))
		res[prefix+"write_other"] = errText(os.WriteFile(filepath.Join(other, "x"), []byte("x"), 0o600))
		_, rerr := os.ReadFile(filepath.Join(other, "readme"))
		res[prefix+"read_other"] = errText(rerr)
		p := filepath.Join(writable, "a")
		werr := os.WriteFile(p, []byte("x"), 0o600)
		if werr == nil {
			werr = os.Rename(p, filepath.Join(writable, prefix+"b"))
		}
		if werr == nil {
			werr = os.MkdirAll(filepath.Join(writable, prefix+"d", "e"), 0o700)
		}
		if werr == nil {
			werr = os.RemoveAll(filepath.Join(writable, prefix+"d"))
		}
		res[prefix+"write_allowed"] = errText(werr)
		res[prefix+"truncate_other"] = errText(os.Truncate(filepath.Join(other, "readme"), 0))
		res[prefix+"symlink_allowed_dir"] = errText(os.Symlink("/", filepath.Join(writable, prefix+"ln")))
	}
	probe("")
	if mode == "all" {
		// 掛けたあとに別のスレッドで動くゴルーチンも閉じ込められている
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			probe("thread2_")
		}()
		wg.Wait()
	}
	exe, _ := os.Executable()
	err = syscall.Exec(exe, []string{exe, execdArg}, os.Environ())
	res["execve"] = errText(err)
	return emit()
}

func openClose(p string, flag int) error {
	f, err := os.OpenFile(p, flag, 0)
	if err == nil {
		f.Close()
	}
	return err
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	var en syscall.Errno
	if errors.As(err, &en) {
		return en.Error()
	}
	return err.Error()
}

func runChild(t *testing.T, mode string) map[string]string {
	t.Helper()
	if _, err := ABI(); err != nil {
		t.Skipf("landlock not available here: %v", err)
	}
	writable, other := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "readme"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(os.Args[0], childArg, mode, writable, other).Output()
	if err != nil {
		t.Fatalf("child: %v (%s)", err, out)
	}
	var res map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &res); err != nil {
		t.Fatalf("child output %q: %v", out, err)
	}
	return res
}

func checkSandboxed(t *testing.T, res map[string]string, prefix string) {
	t.Helper()
	want := map[string]string{
		"proc_mem_rw":         "permission denied", // /proc/self/mem で自分のコードを書き換えられない
		"proc_mem_ro":         "ok",                // 読むことは制限しない
		"write_other":         "permission denied",
		"read_other":          "ok",
		"write_allowed":       "ok",
		"truncate_other":      "permission denied",
		"symlink_allowed_dir": "permission denied", // 書いてよい場所でも、普通のファイルとディレクトリだけ
	}
	for k, v := range want {
		if got := res[prefix+k]; got != v {
			t.Errorf("%s%s = %q, want %q (all: %v)", prefix, k, got, v, res)
		}
	}
}

// 決まりの中身：実行できない・/proc/self/mem を書けない・書けるのは Writable の下の普通のファイルとディレクトリだけ。
func TestLandlockPolicyThread(t *testing.T) {
	res := runChild(t, "thread")
	if res["apply"] != "ok" {
		t.Fatalf("apply: %v", res)
	}
	checkSandboxed(t, res, "")
	if res["execve"] != "permission denied" {
		t.Fatalf("execve must be refused: %v", res)
	}
}

// Apply は全部のスレッドに掛かる（1 つのスレッドだけだと、ほかのスレッドから execve・/proc/self/mem を使える）。
// cgo のあるバイナリ（-race）では AllThreadsSyscall が使えないので、そのときは誤りになることだけを確かめる。
func TestLandlockApplyAllThreads(t *testing.T) {
	res := runChild(t, "all")
	if res["apply"] != "ok" {
		if strings.Contains(res["apply"], "not supported") || strings.Contains(res["apply"], "operation not supported") {
			t.Skipf("AllThreadsSyscall unavailable in this (cgo) test binary: %v", res["apply"])
		}
		t.Fatalf("apply: %v", res)
	}
	checkSandboxed(t, res, "")
	checkSandboxed(t, res, "thread2_")
	if res["execve"] != "permission denied" {
		t.Fatalf("execve must be refused: %v", res)
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeRequired, "required": ModeRequired, "best-effort": ModeBestEffort} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"off", "Required", "0"} {
		if _, err := ParseMode(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestAccessMasks(t *testing.T) {
	for abi := 1; abi <= 7; abi++ {
		h, w := handledAccess(abi), writableAccess(abi)
		if w&^h != 0 {
			t.Fatalf("abi %d: writable access %x not subset of handled %x", abi, w, h)
		}
		if h&accessExecute == 0 || w&accessExecute != 0 {
			t.Fatalf("abi %d: execute must be handled and never granted", abi)
		}
		if w&(accessMakeSym|accessMakeSock|accessMakeFifo|accessMakeChar|accessMakeBlock) != 0 {
			t.Fatalf("abi %d: special files must not be creatable", abi)
		}
	}
	if handledAccess(1)&(accessRefer|accessTruncate) != 0 || handledAccess(3)&accessTruncate == 0 {
		t.Fatal("abi-dependent rights wrong")
	}
}
