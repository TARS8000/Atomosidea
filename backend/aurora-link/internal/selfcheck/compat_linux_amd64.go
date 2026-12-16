//go:build linux && amd64

package selfcheck

import (
	"encoding/binary"
	"syscall"
	"unsafe"
)

// int80 は 32 ビットの互換 ABI（int $0x80）でシステムコールを呼ぶ（compat_linux_amd64.s）。返り値は EAX。
//
//go:noescape
func int80(trap, a1, a2, a3 uintptr) int32

const (
	i386SocketCall = 102 // socketcall
	i386OldMmap    = 90  // old_mmap（引数は構造体へのポインター）
	sysSocket      = 1   // socketcall の SYS_SOCKET
)

// low32Page は 4 GiB より下のページ（int $0x80 ではポインターが 32 ビットに切られる）。
func low32Page() ([]byte, bool) {
	b, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_32BIT)
	if err != nil || uintptr(unsafe.Pointer(&b[0])) > 0xffff0000 {
		return nil, false
	}
	return b, true
}

// compatResultCode は EAX を子の終了コードにする（-4095..-1 は errno）。
func compatResultCode(r int32) (int, bool) {
	if r < 0 && r >= -4095 {
		if syscall.Errno(-r) == syscall.ENOSYS {
			return childNoCompat, false
		}
		return childDenied, false
	}
	return childAllowed, true
}

// compatSocketChild は socketcall(SYS_SOCKET, {AF_UNIX, SOCK_STREAM, 0}) を EDX=0 で呼ぶ。
func compatSocketChild() int {
	page, ok := low32Page()
	if !ok {
		return childUnsupported
	}
	binary.LittleEndian.PutUint32(page[0:], syscall.AF_UNIX)
	binary.LittleEndian.PutUint32(page[4:], syscall.SOCK_STREAM)
	binary.LittleEndian.PutUint32(page[8:], 0)
	r := int80(i386SocketCall, sysSocket, uintptr(unsafe.Pointer(&page[0])), 0)
	code, opened := compatResultCode(r)
	if opened {
		syscall.Close(int(r))
	}
	return code
}

// compatMmapChild は old_mmap({prot: RWX}) を呼ぶ（seccomp の PROT_EXEC の制限は 64 ビットの mmap にしか効かない）。
func compatMmapChild() int {
	page, ok := low32Page()
	if !ok {
		return childUnsupported
	}
	// struct mmap_arg_struct { addr, len, prot, flags, fd, offset }（32 ビットずつ）
	args := []uint32{0, 4096, syscall.PROT_READ | syscall.PROT_WRITE | syscall.PROT_EXEC,
		syscall.MAP_PRIVATE | syscall.MAP_ANON, 0xffffffff, 0}
	for i, v := range args {
		binary.LittleEndian.PutUint32(page[i*4:], v)
	}
	r := int80(i386OldMmap, uintptr(unsafe.Pointer(&page[0])), 0, 0)
	code, mapped := compatResultCode(r)
	if mapped {
		_, _, _ = syscall.Syscall(syscall.SYS_MUNMAP, uintptr(uint32(r)), 4096, 0)
	}
	return code
}
