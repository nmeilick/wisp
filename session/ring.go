package session

// Ring keeps the newest raw output of a session, labelled by output offset (raw bytes since the session started),
// so attach streams can resume from an offset without a reset. A session calls it only from its own goroutine. A
// holder replaces the default in-memory ring with its own, which also survives engine rebuilds.
type Ring interface {
	// Append adds output that starts at offset End().
	Append(p []byte)
	// End returns the offset after the newest byte.
	End() uint64
	// Oldest returns the offset of the oldest byte held.
	Oldest() uint64
	// Since returns the output from offset off to End, and false when the ring no longer holds all of it or off
	// lies beyond End.
	Since(off uint64) ([]byte, bool)
}

// memRing is a Ring of fixed size in memory.
type memRing struct {
	buf   []byte
	end   uint64 // offset after the newest byte
	start uint64 // offset of the oldest byte held
}

// NewRing returns an in-memory Ring that keeps the newest size bytes, starting at offset start.
func NewRing(size int, start uint64) Ring {
	return &memRing{buf: make([]byte, max(size, 1)), end: start, start: start}
}

func (r *memRing) Append(p []byte) {
	n := len(r.buf)
	if len(p) >= n {
		r.end += uint64(len(p))
		p = p[len(p)-n:]
		copy(r.buf, p)
		// The byte at offset end-n sits at index (end-n) mod n; rotate so indexes follow offsets.
		r.rotate()
		r.start = r.end - uint64(n)
		return
	}
	at := int(r.end % uint64(n))
	k := copy(r.buf[at:], p)
	copy(r.buf, p[k:])
	r.end += uint64(len(p))
	if r.end-r.start > uint64(n) {
		r.start = r.end - uint64(n)
	}
}

// rotate places the whole buffer, which holds the n bytes before end in order from index 0, at its offsets.
func (r *memRing) rotate() {
	n := len(r.buf)
	shift := int((r.end - uint64(n)) % uint64(n))
	if shift == 0 {
		return
	}
	tmp := make([]byte, n)
	for i := range n {
		tmp[(i+shift)%n] = r.buf[i]
	}
	copy(r.buf, tmp)
}

func (r *memRing) End() uint64 { return r.end }

func (r *memRing) Oldest() uint64 { return r.start }

func (r *memRing) Since(off uint64) ([]byte, bool) {
	if off < r.start || off > r.end {
		return nil, false
	}
	n := uint64(len(r.buf))
	out := make([]byte, 0, r.end-off)
	for o := off; o < r.end; {
		i := o % n
		j := min(n, i+(r.end-o))
		out = append(out, r.buf[i:j]...)
		o += j - i
	}
	return out, true
}
