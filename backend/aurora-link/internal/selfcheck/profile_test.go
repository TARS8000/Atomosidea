package selfcheck

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// seccomp/aurora.json の形の決まり（コンテナを動かさずに、守りが緩むような書き換えを見つける）。
type seccompProfile struct {
	DefaultAction string `json:"defaultAction"`
	ArchMap       []struct {
		Architecture     string   `json:"architecture"`
		SubArchitectures []string `json:"subArchitectures"`
	} `json:"archMap"`
	Architectures []string `json:"architectures"`
	Syscalls      []struct {
		Names  []string `json:"names"`
		Action string   `json:"action"`
		Args   []struct {
			Index uint   `json:"index"`
			Value uint64 `json:"value"`
			Op    string `json:"op"`
		} `json:"args"`
	} `json:"syscalls"`
}

func loadProfile(t *testing.T) seccompProfile {
	t.Helper()
	b, err := os.ReadFile("../../seccomp/aurora.json")
	if err != nil {
		t.Fatal(err)
	}
	var p seccompProfile
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// 32 ビットの互換 ABI（x86・x32・arm）を入れない。入れると int $0x80 の socketcall・old_mmap で
// socket の AF_INET だけ・mmap の PROT_EXEC 不可の決まりが効かなくなる。
func TestProfileHasNoCompatArchitectures(t *testing.T) {
	p := loadProfile(t)
	if p.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("defaultAction %q", p.DefaultAction)
	}
	if len(p.Architectures) != 0 {
		t.Fatalf("architectures must not be listed separately: %v", p.Architectures)
	}
	var arches []string
	for _, a := range p.ArchMap {
		arches = append(arches, a.Architecture)
		if len(a.SubArchitectures) != 0 {
			t.Fatalf("%s has sub-architectures %v (compat ABI bypasses the argument filters)", a.Architecture, a.SubArchitectures)
		}
	}
	slices.Sort(arches)
	if !slices.Equal(arches, []string{"SCMP_ARCH_AARCH64", "SCMP_ARCH_X86_64"}) {
		t.Fatalf("archMap %v", arches)
	}
}

func TestProfileSyscallRules(t *testing.T) {
	p := loadProfile(t)
	unconditional := map[string]bool{}
	for _, r := range p.Syscalls {
		if r.Action != "SCMP_ACT_ALLOW" {
			continue
		}
		for _, n := range r.Names {
			switch n {
			case "socketcall", "personality", "ptrace", "memfd_create", "execveat", "process_vm_writev", "process_vm_readv",
				"kill", "ioctl", "bpf", "userfaultfd", "io_uring_setup", "unshare", "setns", "mount", "dup3", "socketpair":
				t.Fatalf("%s must not be allowed", n)
			case "prctl":
				// PR_SET_VMA（名前付け）と PR_SET_NO_NEW_PRIVS(1) だけ
				ok := len(r.Args) == 2 && r.Args[0].Index == 0 && r.Args[1].Index == 1 &&
					((r.Args[0].Value == 0x53564d41 && r.Args[1].Value == 0) || (r.Args[0].Value == 38 && r.Args[1].Value == 1))
				if !ok {
					t.Fatalf("prctl rule too wide: %+v", r.Args)
				}
			case "mmap", "mprotect":
				if len(r.Args) != 1 || r.Args[0].Index != 2 || r.Args[0].Value != 4 || r.Args[0].Op != "SCMP_CMP_MASKED_EQ" {
					t.Fatalf("%s must refuse PROT_EXEC: %+v", n, r.Args)
				}
			}
			if len(r.Args) == 0 {
				unconditional[n] = true
			}
		}
	}
	// Landlock（起動の直後に自分を閉じ込める）と、selfcheck が子を待つ wait4
	for _, n := range []string{"landlock_create_ruleset", "landlock_add_rule", "landlock_restrict_self", "wait4", "execve"} {
		if !unconditional[n] {
			t.Fatalf("%s must be allowed", n)
		}
	}
}
