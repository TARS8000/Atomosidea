//go:build linux

package selfcheck

import (
	"errors"
	"syscall"
)

// probeSyscalls は独自の seccomp だけが断るシステムコールを呼ぶ（通ってしまったらすぐ閉じる・外す）。
// Docker の既定の seccomp ではどれも通るので、独自のものが効いているかが分かる。
func probeSyscalls() map[string]string {
	out := map[string]string{}
	sock := func(name string, domain, typ, proto int) {
		fd, err := syscall.Socket(domain, typ|syscall.SOCK_CLOEXEC, proto)
		if err == nil {
			syscall.Close(fd)
			out[name] = "allowed"
			return
		}
		out[name] = errnoText(err)
	}
	sock("socket_af_unix", syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	sock("socket_af_netlink", syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_ROUTE)
	sock("socket_af_packet", syscall.AF_PACKET, syscall.SOCK_RAW, 0)

	b, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_EXEC, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err == nil {
		_ = syscall.Munmap(b)
		out["mmap_prot_exec"] = "allowed"
	} else {
		out["mmap_prot_exec"] = errnoText(err)
	}
	return out
}

func errnoText(err error) string {
	var en syscall.Errno
	if errors.As(err, &en) {
		return en.Error()
	}
	return err.Error()
}
