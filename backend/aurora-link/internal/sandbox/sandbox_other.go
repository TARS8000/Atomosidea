//go:build !linux

package sandbox

// ABI は Linux 以外では使えない。
func ABI() (int, error) { return 0, ErrUnsupported }

// Apply は Linux 以外では何もできない（ErrUnsupported）。
func Apply(Options) (int, error) { return 0, ErrUnsupported }
