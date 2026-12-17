//go:build !linux

package selfcheck

// probeSyscalls は Linux でだけ意味がある（コンテナの seccomp）。
func probeSyscalls() map[string]string {
	return map[string]string{"unsupported_os": "not checked"}
}
