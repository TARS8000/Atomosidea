//go:build linux && !amd64

package selfcheck

// 32 ビットの互換 ABI の試しは x86_64 だけ（aarch64 の AArch32 は aurora.json の archMap に無い）。
func compatSocketChild() int { return childUnsupported }

func compatMmapChild() int { return childUnsupported }
