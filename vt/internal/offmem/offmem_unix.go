//go:build linux || darwin

package offmem

import "syscall"

// reserve maps n bytes of inaccessible anonymous memory. PROT_NONE pages are
// not charged against the commit limit even under strict overcommit, and
// MAP_NORESERVE keeps them out of swap accounting under the other modes.
func reserve(n int) ([]byte, error) {
	return syscall.Mmap(-1, 0, n, syscall.PROT_NONE, syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_NORESERVE)
}

// commit makes res[from:to] readable and writable. Pages of an anonymous
// mapping read as zero until written, as WebAssembly requires.
func commit(res []byte, from, to int) error {
	return syscall.Mprotect(res[from:to], syscall.PROT_READ|syscall.PROT_WRITE)
}

func release(res []byte) error { return syscall.Munmap(res) }
