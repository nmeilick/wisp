// Package offmem provides WebAssembly linear memory that lives outside the Go
// heap. It implements the Memory interface wasm2go generates for a module that
// imports its memory:
//
//	type Memory = interface {
//		Slice() *[]byte
//		Grow(delta, max int64) int64
//	}
//
// The whole cap is reserved as inaccessible address space up front; Grow makes
// further pages accessible in place, so the slice never moves and nothing is
// copied. Only accessible pages count against the system's commit limit.
// Close returns the memory to the operating system at once, without the
// garbage collector.
package offmem

import (
	"errors"
	"fmt"
)

// PageSize is the WebAssembly page size in bytes.
const PageSize = 64 << 10

// MaxPages is the largest number of pages a 32-bit WebAssembly memory has.
const MaxPages = 65536

// Memory is one off-heap linear memory. It is not safe for concurrent use; the
// module that owns it serializes all access.
type Memory struct {
	buf      []byte // accessible prefix of res: what the module sees
	res      []byte // the whole reservation
	maxPages int64
}

// New reserves capBytes of address space, rounded up to whole pages and
// limited to MaxPages, and makes the first initialPages pages accessible and
// zeroed. A reservation the system refuses (for example under RLIMIT_AS) fails
// here rather than later.
func New(initialPages, capBytes int64) (*Memory, error) {
	if initialPages < 0 || capBytes <= 0 {
		return nil, fmt.Errorf("offmem: invalid sizes: initial %d pages, cap %d bytes", initialPages, capBytes)
	}
	maxPages := min((capBytes+PageSize-1)/PageSize, MaxPages)
	if initialPages > maxPages {
		return nil, fmt.Errorf("offmem: initial size of %d pages exceeds the cap of %d pages", initialPages, maxPages)
	}
	res, err := reserve(int(maxPages * PageSize))
	if err != nil {
		return nil, fmt.Errorf("offmem: reserve %d bytes: %w", maxPages*PageSize, err)
	}
	m := &Memory{res: res, buf: res[:0], maxPages: maxPages}
	if initialPages > 0 {
		if err := commit(res, 0, int(initialPages*PageSize)); err != nil {
			_ = release(res)
			return nil, fmt.Errorf("offmem: commit initial pages: %w", err)
		}
		m.buf = res[:initialPages*PageSize]
	}
	return m, nil
}

// Slice returns the address of the slice the module reads memory through.
// The module reads it again after every call that may grow memory.
func (m *Memory) Slice() *[]byte { return &m.buf }

// Grow adds delta pages and returns the previous size in pages, or -1 if the
// result would exceed max (the module's declared maximum) or the reservation,
// if the system refuses to commit, or after Close. Failure leaves the memory
// unchanged, as memory.grow requires.
func (m *Memory) Grow(delta, max int64) int64 {
	if m.res == nil || delta < 0 {
		return -1
	}
	old := int64(len(m.buf) / PageSize)
	if delta == 0 {
		return old
	}
	n := old + delta
	if n < old || n > max || n > m.maxPages {
		return -1
	}
	if err := commit(m.res, int(old*PageSize), int(n*PageSize)); err != nil {
		return -1
	}
	m.buf = m.res[:n*PageSize]
	return old
}

// Pages returns the current size in pages.
func (m *Memory) Pages() int64 { return int64(len(m.buf) / PageSize) }

// CapPages returns the reservation size in pages: the hard cap.
func (m *Memory) CapPages() int64 { return m.maxPages }

// errClosed reports a second Close.
var errClosed = errors.New("offmem: already closed")

// Close releases the reservation. Afterwards Slice points at an empty slice,
// so a stray module call fails a bounds check instead of touching released
// memory, and Grow returns -1. Closing twice returns an error.
//
// Close must not run while module code that may hold the old slice is still
// executing.
func (m *Memory) Close() error {
	if m.res == nil {
		return errClosed
	}
	res := m.res
	m.res, m.buf = nil, nil
	return release(res)
}
