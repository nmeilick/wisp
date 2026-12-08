// Package abi runs calls into one translated engine instance safely: it owns
// the instance's off-heap memory, marshals values in and out of it, keeps
// Close from releasing memory while engine code still runs, and turns engine
// traps into errors.
//
// An Instance is not safe for concurrent use. Calls may nest on one goroutine
// (an engine callback may call back into the engine), which Do tracks.
package abi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime/debug"

	"github.com/nmeilick/wisp/vt/internal/engine"
	"github.com/nmeilick/wisp/vt/internal/offmem"
)

// ErrClosed reports use of a closed instance.
var ErrClosed = errors.New("vt: closed")

// ErrOutOfMemory reports that the engine could not allocate memory, usually
// because its memory cap is reached.
var ErrOutOfMemory = errors.New("vt: out of engine memory")

// ErrReentrant reports a call the engine does not allow from where it was
// made: a write into a terminal from inside one of its callbacks, or any call
// from inside a writer or reader callback.
var ErrReentrant = errors.New("vt: call not allowed from inside a callback")

// ErrTooLarge reports a value too large to pass into engine memory.
var ErrTooLarge = errors.New("vt: value too large for engine memory")

// maxAlloc is the largest scratch allocation; sizes stay far from int32
// overflow after rounding.
const maxAlloc = math.MaxInt32 - 8

// TrapError reports that engine code trapped: an out-of-bounds access, an
// unreachable instruction, or another fault. The instance is unusable
// afterwards; every later call returns the same error.
type TrapError struct {
	Value any    // what the engine panicked with
	Stack []byte // Go stack at the trap
}

func (e *TrapError) Error() string { return fmt.Sprintf("vt: engine trap: %v", e.Value) }

// PageSize is the size of one engine memory page.
const PageSize = offmem.PageSize

const arenaSize = 64 << 10

// Instance is one translated engine module with its own memory.
type Instance struct {
	m     *engine.Module
	mem   *offmem.Memory
	view  *[]byte
	depth int

	busy    bool  // inside Exclusive: no engine calls allowed
	closing bool  // Close was called during a call; release when it unwinds
	closed  bool  // memory released
	err     error // sticky failure after a trap

	arena, top int32
	spills     []spill
}

type spill struct{ p, n int32 }

type env struct{ mem *offmem.Memory }

func (e env) Xmemory() engine.Memory { return e.mem }

// trapPanic carries a trap already recorded by a nested call up through the
// outer engine frames.
type trapPanic struct{ err error }

// callbackPanic carries a panic raised by host code inside an engine callback
// up to the outermost call, which re-raises the original value.
type callbackPanic struct{ value any }

// New creates an instance whose memory may grow to capBytes.
func New(capBytes int64) (*Instance, error) {
	if min := int64(engine.MinPages) * PageSize; capBytes < min+arenaSize {
		return nil, fmt.Errorf("vt: memory cap %d is below the engine's minimum of %d bytes", capBytes, min+arenaSize)
	}
	mem, err := offmem.New(engine.MinPages, capBytes)
	if err != nil {
		return nil, err
	}
	in := &Instance{mem: mem, view: mem.Slice()}
	err = in.Do(func(*engine.Module) error {
		in.m = engine.New(env{mem})
		in.arena = in.m.Xghostty_wasm_alloc(arenaSize)
		if in.arena == 0 {
			return ErrOutOfMemory
		}
		return nil
	})
	in.top = in.arena // after Do, which restores the scratch top on return
	if err != nil {
		in.closed = true
		_ = mem.Close()
		return nil, err
	}
	return in, nil
}

// Do runs f with the engine module. Calls nest: f may trigger engine
// callbacks that call Do again. Scratch memory from Alloc is released when
// the Do that allocated it returns.
//
// A panic inside the engine becomes a *TrapError and leaves the instance
// unusable. A panic raised by host code inside an engine callback also leaves
// the instance unusable, and is re-raised once the outermost Do unwinds.
func (in *Instance) Do(f func(m *engine.Module) error) (err error) {
	if in.err != nil {
		return in.err
	}
	if in.closed || in.closing {
		return ErrClosed
	}
	if in.busy {
		return ErrReentrant
	}
	in.depth++
	top, nspill := in.top, len(in.spills)
	done := false
	defer func() {
		r := recover()
		in.depth--
		if !done && r == nil {
			// runtime.Goexit unwound through the engine.
			in.fail(&TrapError{Value: "goroutine exited inside an engine call"})
		}
		if r == nil && in.err != nil {
			// A nested call trapped and host code recovered the panic; the
			// engine frames below must still not continue.
			r = trapPanic{in.err}
		}
		if r != nil {
			switch p := r.(type) {
			case trapPanic:
				// Already recorded by a nested call.
			case callbackPanic:
				in.fail(&TrapError{Value: fmt.Sprintf("panic in a callback: %v", p.value)})
			default:
				in.fail(&TrapError{Value: r, Stack: debug.Stack()})
			}
		}
		if in.err == nil {
			in.releaseScratch(top, nspill)
		}
		if in.depth > 0 {
			if r != nil {
				if cp, ok := r.(callbackPanic); ok {
					panic(cp)
				}
				panic(trapPanic{in.err})
			}
			return
		}
		if in.closing {
			in.release()
		}
		if r != nil {
			if cp, ok := r.(callbackPanic); ok {
				panic(cp.value)
			}
			err = in.err
		}
	}()
	err = f(in.m)
	done = true
	return err
}

// Callback runs host code inside an engine callback. A panic in f is carried
// to the outermost Do, which re-raises it after the instance is marked
// unusable; engine frames in between never see a Go panic they could
// mistake for a trap.
func (in *Instance) Callback(f func()) {
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case trapPanic, callbackPanic:
				panic(r)
			}
			panic(callbackPanic{r})
		}
	}()
	f()
	if in.err != nil {
		panic(trapPanic{in.err})
	}
}

// Exclusive runs host code during which the engine must not be called, such
// as a writer or reader callback; Do fails with ErrReentrant meanwhile.
func (in *Instance) Exclusive(f func()) {
	prev := in.busy
	in.busy = true
	defer func() { in.busy = prev }()
	f()
}

func (in *Instance) fail(err error) {
	if in.err == nil {
		in.err = err
	}
}

// Active reports whether an engine call is running.
func (in *Instance) Active() bool { return in.depth > 0 }

// Err returns the sticky trap error, if any.
func (in *Instance) Err() error { return in.err }

// Close releases the instance's memory. Called during an engine call (from a
// callback), it only marks the instance closed; the memory is released when
// the outermost call returns, because running engine code still holds it.
// Close is idempotent.
func (in *Instance) Close() error {
	if in.closed {
		return nil
	}
	if in.depth > 0 {
		in.closing = true
		return nil
	}
	return in.release()
}

func (in *Instance) release() error {
	in.closed, in.closing = true, false
	in.m = nil
	in.spills = nil
	return in.mem.Close()
}

// Closed reports whether Close was called.
func (in *Instance) Closed() bool { return in.closed || in.closing }

// Pages returns the current memory size in pages.
func (in *Instance) Pages() int64 { return in.mem.Pages() }

// CapPages returns the memory cap in pages.
func (in *Instance) CapPages() int64 { return in.mem.CapPages() }

// Alloc returns n bytes of zeroed scratch memory, 8-byte aligned, valid until
// the enclosing Do returns.
func (in *Instance) Alloc(n int32) (int32, error) {
	if n < 0 || n > maxAlloc {
		return 0, ErrTooLarge
	}
	n = (n + 7) &^ 7
	if n <= in.arena+arenaSize-in.top {
		p := in.top
		in.top += n
		clear((*in.view)[p : p+n])
		return p, nil
	}
	p := in.m.Xghostty_wasm_alloc(n)
	if p == 0 {
		return 0, ErrOutOfMemory
	}
	clear((*in.view)[p : p+n])
	in.spills = append(in.spills, spill{p, n})
	return p, nil
}

func (in *Instance) releaseScratch(top int32, nspill int) {
	in.top = top
	for _, s := range in.spills[nspill:] {
		in.m.Xghostty_wasm_free(s.p, s.n)
	}
	in.spills = in.spills[:nspill]
}

// AllocBytes copies b into scratch memory and returns its address.
func (in *Instance) AllocBytes(b []byte) (int32, error) {
	if len(b) >= maxAlloc {
		return 0, ErrTooLarge
	}
	p, err := in.Alloc(int32(len(b)) + 1)
	if err != nil {
		return 0, err
	}
	copy((*in.view)[p:p+int32(len(b))], b)
	return p, nil
}

// AllocN returns scratch memory for count elements of elem bytes each.
func (in *Instance) AllocN(count, elem int) (int32, error) {
	if count < 0 || elem < 0 || (elem > 0 && count > maxAlloc/elem) {
		return 0, ErrTooLarge
	}
	return in.Alloc(int32(count * elem))
}

// AllocString copies s into scratch memory and returns its address.
func (in *Instance) AllocString(s string) (int32, error) {
	if len(s) >= maxAlloc {
		return 0, ErrTooLarge
	}
	p, err := in.Alloc(int32(len(s)) + 1)
	if err != nil {
		return 0, err
	}
	copy((*in.view)[p:p+int32(len(s))], s)
	return p, nil
}

// Malloc allocates n bytes that outlive the current Do; release them with
// Free.
func (in *Instance) Malloc(n int32) (int32, error) {
	p := in.m.Xghostty_wasm_alloc(n)
	if p == 0 {
		return 0, ErrOutOfMemory
	}
	return p, nil
}

// Free releases memory from Malloc or from an engine function that returns
// memory allocated with the default allocator.
func (in *Instance) Free(p, n int32) {
	if p != 0 {
		in.m.Xghostty_wasm_free(p, n)
	}
}

var le = binary.LittleEndian

// Mem returns the engine's memory. The slice aliases engine memory and must
// not escape the package that called it; it may change length after any
// engine call.
func (in *Instance) Mem() []byte { return *in.view }

// U8 reads a byte at p.
func (in *Instance) U8(p int32) uint8 { return (*in.view)[p] }

// Bool reads a C bool at p.
func (in *Instance) Bool(p int32) bool { return (*in.view)[p] != 0 }

// U16 reads a little-endian uint16 at p.
func (in *Instance) U16(p int32) uint16 { return le.Uint16((*in.view)[p:]) }

// U32 reads a little-endian uint32 at p.
func (in *Instance) U32(p int32) uint32 { return le.Uint32((*in.view)[p:]) }

// I32 reads a little-endian int32 at p.
func (in *Instance) I32(p int32) int32 { return int32(le.Uint32((*in.view)[p:])) }

// U64 reads a little-endian uint64 at p.
func (in *Instance) U64(p int32) uint64 { return le.Uint64((*in.view)[p:]) }

// F64 reads a little-endian float64 at p.
func (in *Instance) F64(p int32) float64 { return math.Float64frombits(le.Uint64((*in.view)[p:])) }

// PutU8 writes a byte at p.
func (in *Instance) PutU8(p int32, v uint8) { (*in.view)[p] = v }

// PutBool writes a C bool at p.
func (in *Instance) PutBool(p int32, v bool) {
	var b uint8
	if v {
		b = 1
	}
	(*in.view)[p] = b
}

// PutU16 writes a little-endian uint16 at p.
func (in *Instance) PutU16(p int32, v uint16) { le.PutUint16((*in.view)[p:], v) }

// PutU32 writes a little-endian uint32 at p.
func (in *Instance) PutU32(p int32, v uint32) { le.PutUint32((*in.view)[p:], v) }

// PutI32 writes a little-endian int32 at p.
func (in *Instance) PutI32(p int32, v int32) { le.PutUint32((*in.view)[p:], uint32(v)) }

// PutU64 writes a little-endian uint64 at p.
func (in *Instance) PutU64(p int32, v uint64) { le.PutUint64((*in.view)[p:], v) }

// PutF64 writes a little-endian float64 at p.
func (in *Instance) PutF64(p int32, v float64) { le.PutUint64((*in.view)[p:], math.Float64bits(v)) }

// PutBytes copies b to p.
func (in *Instance) PutBytes(p int32, b []byte) { copy((*in.view)[p:], b) }

// Bytes returns a copy of n bytes at p.
func (in *Instance) Bytes(p, n int32) []byte {
	if n == 0 {
		return nil
	}
	return append([]byte(nil), (*in.view)[p:p+n]...)
}

// View returns n bytes at p without copying. The slice aliases engine memory
// and must not outlive the current Do.
func (in *Instance) View(p, n int32) []byte { return (*in.view)[p : p+n : p+n] }

// String returns n bytes at p as a string.
func (in *Instance) String(p, n int32) string {
	if n == 0 {
		return ""
	}
	return string((*in.view)[p : p+n])
}

// CString returns the NUL-terminated string at p.
func (in *Instance) CString(p int32) string {
	b := (*in.view)[p:]
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// GhosttyString reads a GhosttyString struct {ptr, len} at p.
func (in *Instance) GhosttyString(p int32) string {
	return in.String(int32(in.U32(p)), int32(in.U32(p+4)))
}

// GhosttyBytes reads a GhosttyString struct {ptr, len} at p as a copy.
func (in *Instance) GhosttyBytes(p int32) []byte {
	return in.Bytes(int32(in.U32(p)), int32(in.U32(p+4)))
}

// PutGhosttyString copies s into scratch memory and writes a GhosttyString
// for it at p.
func (in *Instance) PutGhosttyString(p int32, s string) error {
	d, err := in.AllocString(s)
	if err != nil {
		return err
	}
	in.PutU32(p, uint32(d))
	in.PutU32(p+4, uint32(len(s)))
	return nil
}

// AddFunc adds f to the engine's function table and returns its index.
func (in *Instance) AddFunc(f any) int32 { return in.m.AddFunc(f) }

// Func returns the function-table entry at idx, or nil.
func (in *Instance) Func(idx int32) any { return in.m.Func(idx) }
