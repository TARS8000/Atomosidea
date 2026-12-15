// Package selfcheck は、動いているコンテナの守りを中から確かめる（`aurora-edge selfcheck`・`aurora-core selfcheck`）。
//
// docker exec で動かすと、プロセスはコンテナと同じ制限（uid・capability・no-new-privileges・seccomp・
// 読み取り専用のルート）の下で動く。そこで次を確かめて JSON にする：
//   - uid・gid が 0 でない、capability が全部ない、NoNewPrivs が 1、seccomp がフィルター（2）。
//     自分（docker exec のプロセス）と PID 1（サーバー本体）の両方を /proc から読む。
//   - シェル（/bin/sh など）が無い。
//   - 書ける場所が許した場所（edge なら /data）だけ。ほかの場所にはファイルを作れない。
//   - 独自の seccomp だけが断るシステムコール（AF_UNIX・AF_NETLINK のソケット、実行できるメモリ）が断られる
//     （Docker の既定の seccomp ならこれらは通るので、独自のものが効いていることが分かる）。
//
// 何も変えない（作ったファイルはすぐ消す。断られるはずの呼び出しが通ってしまったら、すぐ閉じる）。
package selfcheck

import (
	"bufio"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// CABundle は Go が Linux で読む CA 証明書の束（Dockerfile が core のイメージに写す）。
const CABundle = "/etc/ssl/certs/ca-certificates.crt"

// Options は確かめ方。
type Options struct {
	Writable       []string // 書けてよい場所（例 "/data"。core は空）
	RequireCACerts bool     // CA 証明書の束が要る（core：Discord の Webhook に HTTPS で送る）
}

// Report は確かめた結果。OK は Problems が空のとき true。
type Report struct {
	OK       bool              `json:"ok"`
	Problems []string          `json:"problems"`
	UID      int               `json:"uid"`
	GID      int               `json:"gid"`
	Self     ProcStatus        `json:"self"`
	PID1     *ProcStatus       `json:"pid1,omitempty"`
	Shells   []string          `json:"shells"`
	Writable map[string]string `json:"writable"` // 場所 → "writable" / 断られた理由 / "absent"
	Denied   map[string]string `json:"denied"`   // 試したシステムコール → 断られた理由（"allowed" なら通った）
	CACerts  int               `json:"ca_certificates"`
}

// ProcStatus は /proc/<pid>/status のうち守りに関わる項目。
type ProcStatus struct {
	UID        string `json:"uid"`
	GID        string `json:"gid"`
	CapEff     string `json:"cap_eff"`
	CapPrm     string `json:"cap_prm"`
	CapBnd     string `json:"cap_bnd"`
	CapAmb     string `json:"cap_amb"`
	NoNewPrivs string `json:"no_new_privs"`
	Seccomp    string `json:"seccomp"`
}

// 書けるかを試す場所（無い場所は "absent"）。
var probeDirs = []string{"/", "/bin", "/etc", "/tmp", "/var", "/var/tmp", "/run", "/home", "/root", "/dev", "/dev/shm", "/dev/mqueue", "/data"}

// shellPaths はあってはいけないシェル・道具。
var shellPaths = []string{"/bin/sh", "/bin/bash", "/bin/ash", "/bin/busybox", "/usr/bin/sh", "/usr/bin/env", "/bin/su", "/usr/bin/curl", "/usr/bin/wget"}

// Run は確かめる。
func Run(opts Options) Report {
	writableOK := opts.Writable
	r := Report{
		UID:      os.Getuid(),
		GID:      os.Getgid(),
		Problems: []string{},
		Shells:   []string{},
		Writable: map[string]string{},
		Denied:   map[string]string{},
	}
	bad := func(format string, a ...any) { r.Problems = append(r.Problems, fmt.Sprintf(format, a...)) }

	if r.UID == 0 || os.Geteuid() == 0 {
		bad("running as root")
	}
	if r.GID == 0 || os.Getegid() == 0 {
		bad("running with gid 0")
	}
	self, err := readProcStatus("/proc/self/status")
	if err != nil {
		bad("cannot read /proc/self/status: %v", err)
	} else {
		r.Self = self
		checkProc(&r, "self", self)
	}
	if p1, err := readProcStatus("/proc/1/status"); err == nil {
		r.PID1 = &p1
		checkProc(&r, "pid1", p1)
	} else {
		bad("cannot read /proc/1/status: %v", err)
	}

	for _, p := range shellPaths {
		if _, err := os.Lstat(p); err == nil {
			r.Shells = append(r.Shells, p)
		}
	}
	if len(r.Shells) > 0 {
		bad("shell or tools present: %s", strings.Join(r.Shells, ","))
	}

	allowed := map[string]bool{}
	for _, d := range writableOK {
		allowed[filepath.Clean(d)] = true
	}
	dirs := append([]string{}, probeDirs...)
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
		// 自分のバイナリを書き換えられない
		if f, err := os.OpenFile(exe, os.O_WRONLY, 0); err == nil {
			f.Close()
			r.Writable[exe] = "writable"
			bad("own binary is writable: %s", exe)
		} else {
			r.Writable[exe] = errText(err)
		}
	}
	seen := map[string]bool{}
	for _, d := range dirs {
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
		res := tryWrite(d)
		r.Writable[d] = res
		if res == "writable" && !allowed[d] {
			bad("can write outside the allowed places: %s", d)
		}
	}

	for name, res := range probeSyscalls() {
		r.Denied[name] = res
		if res == "allowed" {
			bad("syscall not blocked by seccomp: %s", name)
		}
	}
	n, err := countCACerts(CABundle)
	r.CACerts = n
	if opts.RequireCACerts && n == 0 {
		bad("no CA certificates at %s: %v", CABundle, err)
	}
	sort.Strings(r.Problems)
	r.OK = len(r.Problems) == 0
	return r
}

// countCACerts は束の中の、読める証明書の数（8 MiB まで）。
func countCACerts(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8<<20))
	if err != nil {
		return 0, err
	}
	n := 0
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err == nil {
			n++
		}
	}
	if n == 0 {
		return 0, errors.New("no certificates")
	}
	return n, nil
}

func checkProc(r *Report, who string, s ProcStatus) {
	bad := func(format string, a ...any) { r.Problems = append(r.Problems, fmt.Sprintf(format, a...)) }
	if uid := firstField(s.UID); uid == "0" || uid == "" {
		bad("%s: uid %q", who, s.UID)
	}
	for name, v := range map[string]string{"CapEff": s.CapEff, "CapPrm": s.CapPrm, "CapBnd": s.CapBnd, "CapAmb": s.CapAmb} {
		if n, err := strconv.ParseUint(v, 16, 64); err != nil || n != 0 {
			bad("%s: %s is %q (want no capabilities)", who, name, v)
		}
	}
	if s.NoNewPrivs != "1" {
		bad("%s: NoNewPrivs is %q", who, s.NoNewPrivs)
	}
	if s.Seccomp != "2" {
		bad("%s: Seccomp mode is %q (want 2 = filter)", who, s.Seccomp)
	}
}

func firstField(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// readProcStatus は /proc/<pid>/status を 64 KiB まで読む。
func readProcStatus(path string) (ProcStatus, error) {
	f, err := os.Open(path)
	if err != nil {
		return ProcStatus{}, err
	}
	defer f.Close()
	var s ProcStatus
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Uid":
			s.UID = v
		case "Gid":
			s.GID = v
		case "CapEff":
			s.CapEff = v
		case "CapPrm":
			s.CapPrm = v
		case "CapBnd":
			s.CapBnd = v
		case "CapAmb":
			s.CapAmb = v
		case "NoNewPrivs":
			s.NoNewPrivs = v
		case "Seccomp":
			s.Seccomp = v
		}
	}
	if err := sc.Err(); err != nil {
		return ProcStatus{}, err
	}
	if s.UID == "" || s.Seccomp == "" {
		return ProcStatus{}, errors.New("unexpected /proc status format")
	}
	return s, nil
}

// tryWrite は dir にファイルを作れるかを試す（作れたらすぐ消す）。
func tryWrite(dir string) string {
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "absent"
		}
		return errText(err)
	}
	if !fi.IsDir() {
		return "not a directory"
	}
	f, err := os.CreateTemp(dir, ".aurora-selfcheck-*")
	if err != nil {
		return errText(err)
	}
	name := f.Name()
	f.Close()
	_ = os.Remove(name)
	return "writable"
}

// errText は誤りの最後の部分（"read-only file system" など。パスは除く）。
func errText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}
