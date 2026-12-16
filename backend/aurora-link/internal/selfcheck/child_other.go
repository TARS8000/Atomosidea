//go:build !linux

package selfcheck

import "errors"

type childResult struct {
	code     int
	signal   int
	timedOut bool
	err      error
}

func runChild(string, []string) childResult {
	return childResult{err: errors.New("not supported on this OS")}
}

func landlockABI() int { return 0 }

func sandboxChild([]string) int { return sbUnsupported }

func compatSocketChild() int { return childUnsupported }

func compatMmapChild() int { return childUnsupported }
