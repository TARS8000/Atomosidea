package selfcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadProcStatus(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status")
	body := "Name:\taurora-edge\nUid:\t65532\t65532\t65532\t65532\nGid:\t65532\t65532\t65532\t65532\n" +
		"CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\n" +
		"CapBnd:\t0000000000000000\nCapAmb:\t0000000000000000\nNoNewPrivs:\t1\nSeccomp:\t2\nSeccomp_filters:\t1\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := readProcStatus(p)
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	checkProc(&r, "x", s)
	if len(r.Problems) != 0 {
		t.Fatalf("hardened status reported problems: %v", r.Problems)
	}

	// root・capability あり・seccomp なし・NoNewPrivs なしは全部問題
	weak := strings.NewReplacer("Uid:\t65532", "Uid:\t0", "CapEff:\t0000000000000000", "CapEff:\t00000000a80425fb",
		"NoNewPrivs:\t1", "NoNewPrivs:\t0", "Seccomp:\t2", "Seccomp:\t0").Replace(body)
	if err := os.WriteFile(p, []byte(weak), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = readProcStatus(p)
	if err != nil {
		t.Fatal(err)
	}
	r = Report{}
	checkProc(&r, "x", s)
	joined := strings.Join(r.Problems, "\n")
	for _, want := range []string{"uid", "CapEff", "NoNewPrivs", "Seccomp"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing problem %q in %v", want, r.Problems)
		}
	}
	if _, err := readProcStatus(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestTryWrite(t *testing.T) {
	dir := t.TempDir()
	if got := tryWrite(dir); got != "writable" {
		t.Fatalf("temp dir: %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("probe file was not removed")
	}
	if got := tryWrite(filepath.Join(dir, "missing")); got != "absent" {
		t.Fatalf("missing dir: %q", got)
	}
}

// 試験の環境（golang のコンテナ）は守られていないので、問題が見つかること（見落とさないこと）を確かめる。
func TestRunReportsUnhardenedEnvironment(t *testing.T) {
	r := Run(Options{Writable: []string{t.TempDir()}})
	if r.Writable == nil || r.Denied == nil || r.Problems == nil {
		t.Fatal("maps must not be nil")
	}
	if os.Getuid() == 0 && r.OK {
		t.Fatal("root must be reported")
	}
}

func TestCountCACerts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bundle.crt")
	const nl = "\n"
	if n, err := countCACerts(p); n != 0 || err == nil {
		t.Fatalf("missing bundle: %d %v", n, err)
	}
	if err := os.WriteFile(p, []byte("-----BEGIN CERTIFICATE-----"+nl+"not base64"+nl+"-----END CERTIFICATE-----"+nl), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, _ := countCACerts(p); n != 0 {
		t.Fatalf("garbage counted as %d certificates", n)
	}
	// golang のイメージ（試験の環境）には本物の束がある
	if _, err := os.Stat(CABundle); err == nil {
		if n, err := countCACerts(CABundle); n < 10 || err != nil {
			t.Fatalf("system bundle: %d %v", n, err)
		}
	}
}
