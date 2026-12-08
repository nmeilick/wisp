//go:build windows

package offmem

import (
	"syscall"
	"unsafe"
)

// The procedures load lazily on first use; kernel32.dll is a known DLL, so the
// search path cannot substitute it.
var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc = kernel32.NewProc("VirtualAlloc")
	procVirtualFree  = kernel32.NewProc("VirtualFree")
)

const (
	memCommit     = 0x1000
	memReserve    = 0x2000
	memRelease    = 0x8000
	pageNoAccess  = 0x01
	pageReadWrite = 0x04
)

// reserve reserves n bytes of address space without committing any of it.
func reserve(n int) ([]byte, error) {
	addr, _, err := procVirtualAlloc.Call(0, uintptr(n), memReserve, pageNoAccess)
	if addr == 0 {
		return nil, err
	}
	// The reservation is not Go memory, so the garbage collector never moves
	// or frees it; converting through *unsafe.Pointer keeps vet's uintptr
	// check quiet.
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), n), nil
}

// commit commits res[from:to]. Newly committed pages read as zero.
func commit(res []byte, from, to int) error {
	addr, _, err := procVirtualAlloc.Call(uintptr(unsafe.Pointer(&res[from])), uintptr(to-from), memCommit, pageReadWrite)
	if addr == 0 {
		return err
	}
	return nil
}

func release(res []byte) error {
	ok, _, err := procVirtualFree.Call(uintptr(unsafe.Pointer(unsafe.SliceData(res))), 0, memRelease)
	if ok == 0 {
		return err
	}
	return nil
}
