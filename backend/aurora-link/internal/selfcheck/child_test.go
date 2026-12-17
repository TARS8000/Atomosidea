package selfcheck

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 試験のバイナリも selfcheck の子として動けるようにする（Run は自分のバイナリを子として動かす）。
func TestMain(m *testing.M) {
	if code, ok := ChildMain(os.Args[1:]); ok {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestChildMainDispatch(t *testing.T) {
	if _, ok := ChildMain([]string{"serve"}); ok {
		t.Fatal("ordinary args must not be handled")
	}
	if code, ok := ChildMain([]string{ChildArg, "nope"}); !ok || code != childUsage {
		t.Fatalf("unknown probe: %d %v", code, ok)
	}
	if code, ok := ChildMain([]string{ChildArg, "execd", "1"}); !ok || code != sbExecd|sbProcMemWritable {
		t.Fatalf("execd: %d %v", code, ok)
	}
}

// 互換 ABI の結果の読み方：通ったものと、確かめられなかったものだけが問題。
func TestCompatResult(t *testing.T) {
	cases := []struct {
		res  childResult
		want string
	}{
		{childResult{code: childDenied}, "denied"},
		{childResult{code: childAllowed}, "allowed"},
		{childResult{code: childNoCompat}, "no compat abi"},
		{childResult{timedOut: true}, "killed (seccomp: thread killed)"},
		{childResult{code: 99}, "unexpected exit 99"},
		{childResult{err: errors.New("x")}, "probe failed: x"},
	}
	for _, c := range cases {
		if got := compatResult(c.res); got != c.want {
			t.Errorf("%+v: %q want %q", c.res, got, c.want)
		}
	}
}

// 試験の環境（Docker の既定の seccomp。x86 の互換 ABI を通す）では、int $0x80 の socketcall(AF_UNIX) が
// 通ってしまうことを見つけられる（aurora.json の archMap に x86 が戻ったら selfcheck が問題にする）。
func TestCompatProbeFindsOpenABI(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("x86_64 only")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	got := probeCompat(exe)
	for name, res := range got {
		switch res {
		case "allowed", "no compat abi":
		default:
			t.Errorf("%s: %q (want allowed under the default docker profile, or no compat abi)", name, res)
		}
	}
	if got["compat-socket"] == "allowed" {
		r := Run(Options{})
		if !strings.Contains(strings.Join(r.Problems, "\n"), "32-bit compat syscall not blocked by seccomp: compat-socket") {
			t.Fatalf("open compat ABI not reported: %v", r.Problems)
		}
	}
}

// Landlock の子：掛けられれば /proc/self/mem・execve が断られ、書いてよい場所には書ける。
// cgo のある試験のバイナリ（-race）では AllThreadsSyscall が使えず "apply failed" になる（問題として出る）。
func TestSandboxProbe(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	if landlockABI() == 0 {
		t.Skip("landlock not available")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var problems []string
	rep := probeSandbox(exe, []string{t.TempDir()}, func(f string, a ...any) { problems = append(problems, f) })
	if rep.ABI < 1 {
		t.Fatalf("abi %d", rep.ABI)
	}
	switch rep.Results["landlock"] {
	case "applied":
		for k, want := range map[string]string{"proc_self_mem_write": "denied", "execve": "denied", "writable_dirs": "writable"} {
			if rep.Results[k] != want {
				t.Errorf("%s = %q want %q (%v)", k, rep.Results[k], want, rep.Results)
			}
		}
		if len(problems) != 0 {
			t.Errorf("problems: %v", problems)
		}
	case "apply failed":
		if len(problems) == 0 {
			t.Fatal("apply failure must be a problem")
		}
		t.Logf("landlock could not be applied in this test binary (cgo?): %v", rep.Results)
	default:
		t.Fatalf("unexpected: %v %v", rep.Results, problems)
	}
}

// 戻らない試し（seccomp がスレッドを殺した）でも、子は自分で終わる。
func TestOnOwnThreadThreadDied(t *testing.T) {
	if got := onOwnThread(func() int { return childDenied }); got != childDenied {
		t.Fatalf("normal: %d", got)
	}
	block := make(chan struct{})
	defer close(block)
	start := time.Now()
	if got := onOwnThread(func() int { <-block; return 0 }); got != childThreadDied {
		t.Fatalf("stuck: %d", got)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("took too long")
	}
	if compatResult(childResult{code: childThreadDied}) != "killed (seccomp: thread killed)" {
		t.Fatal("thread died must read as killed")
	}
}
