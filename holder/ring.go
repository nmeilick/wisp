package holder

import "sync"

// DefaultRingBytes is the size of a holder's raw output ring when Config leaves it at zero.
const DefaultRingBytes = 1 << 20

// MaxRingBytes is the largest raw output ring; larger sizes are lowered to it.
const MaxRingBytes = 1 << 30

// Ring keeps the newest raw output of a session in a fixed buffer, labelled by output offset: the count of raw
// bytes since the session started. Appending never blocks and never fails; the oldest bytes fall out. Readers that
// ask for bytes that already fell out learn the exact range they missed, so a holder reports an explicit gap
// instead of losing output silently.
//
// A byte at offset o lives at position o modulo the buffer size, so the wrap position follows from the offsets
// alone and a ring rebuilt from its bytes and its end offset (after a self-upgrade) lines up exactly.
//
// Ring is safe for concurrent use. Its Append, End, Oldest, and Since methods match the session package's ring
// hook, so a holder's session writes straight into it.
type Ring struct {
	mu  sync.Mutex
	buf []byte
	// start is the offset of the first byte ever appended; nothing before it is held.
	start   uint64
	end     uint64
	changed chan struct{}
}

// NewRing returns an empty ring of size bytes whose first byte will have offset start. A size below 1 means
// DefaultRingBytes; a size above MaxRingBytes means MaxRingBytes.
func NewRing(size int, start uint64) *Ring {
	if size < 1 {
		size = DefaultRingBytes
	}
	size = min(size, MaxRingBytes)
	return &Ring{buf: make([]byte, size), start: start, end: start, changed: make(chan struct{})}
}

// RestoreRing returns a ring of size bytes holding data, whose last byte has offset end-1. When data is longer than
// the ring, only its newest bytes are kept.
func RestoreRing(size int, end uint64, data []byte) *Ring {
	if uint64(len(data)) > end {
		data = data[uint64(len(data))-end:]
	}
	r := NewRing(size, end-uint64(len(data)))
	r.Append(data)
	return r
}

// Size returns the ring's capacity in bytes.
func (r *Ring) Size() int { return len(r.buf) }

// Append adds output that starts at offset End.
func (r *Ring) Append(p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	size := uint64(len(r.buf))
	if uint64(len(p)) > size {
		r.end += uint64(len(p)) - size
		p = p[uint64(len(p))-size:]
	}
	for len(p) > 0 {
		n := copy(r.buf[r.end%size:], p)
		r.end += uint64(n)
		p = p[n:]
	}
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
}

// End returns the offset after the newest byte.
func (r *Ring) End() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.end
}

// Oldest returns the offset of the oldest byte held.
func (r *Ring) Oldest() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.oldest()
}

func (r *Ring) oldest() uint64 {
	if r.end > r.start+uint64(len(r.buf)) {
		return r.end - uint64(len(r.buf))
	}
	return r.start
}

// Since returns a copy of the output from offset off to End, and false when the ring no longer holds all of it or
// off lies beyond End.
func (r *Ring) Since(off uint64) ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if off < r.oldest() || off > r.end {
		return nil, false
	}
	return r.copyFrom(off, int(r.end-off)), true
}

// Read returns a copy of at most max bytes starting at off. When off lies before the oldest byte held, Read
// returns no data and gap is the offset reading can continue from: the bytes in [off, gap) are lost. An off
// beyond End is treated as End.
func (r *Ring) Read(off uint64, max int) (data []byte, gap uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old := r.oldest(); off < old {
		return nil, old
	}
	if off >= r.end {
		return nil, 0
	}
	return r.copyFrom(off, int(min(r.end-off, uint64(max)))), 0
}

// copyFrom copies n bytes starting at off, which the caller checked lie in the ring.
func (r *Ring) copyFrom(off uint64, n int) []byte {
	out := make([]byte, n)
	i := off % uint64(len(r.buf))
	c := copy(out, r.buf[i:])
	copy(out[c:], r.buf)
	return out
}

// Contents returns a copy of every byte held and the offset of the first one.
func (r *Ring) Contents() (start uint64, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	start = r.oldest()
	return start, r.copyFrom(start, int(r.end-start))
}

// Changed returns a channel that is closed by the next Append. Take it before reading so no output slips between.
func (r *Ring) Changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}
