package stream

import "sync"

// Ring keeps the newest discrete events (bells, notifications, alert hits, command records) for any number of
// readers, each at its own position. Appending never blocks; a reader that falls a full ring behind learns how many
// events it missed and sends resync.
//
// Events are numbered from 1 in the order appended; a reader passes the number of the last event it handled.
type Ring[T any] struct {
	mu   sync.Mutex
	buf  []T
	head int    // index of the oldest event in buf
	n    int    // events held
	next uint64 // number of the next event appended
	wake chan struct{}
}

// NewRing returns a ring holding up to size events.
func NewRing[T any](size int) *Ring[T] {
	return &Ring[T]{buf: make([]T, max(size, 1)), next: 1, wake: make(chan struct{})}
}

// Append adds v, dropping the oldest event when the ring is full, and returns v's number.
func (r *Ring[T]) Append(v T) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := (r.head + r.n) % len(r.buf)
	r.buf[i] = v
	if r.n < len(r.buf) {
		r.n++
	} else {
		r.head = (r.head + 1) % len(r.buf)
	}
	seq := r.next
	r.next++
	close(r.wake)
	r.wake = make(chan struct{})
	return seq
}

// Last returns the number of the newest event, 0 before the first.
func (r *Ring[T]) Last() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next - 1
}

// Read returns up to limit events numbered above after, oldest first (all of them when limit is 0), and the number
// of the last one returned (after itself when none). missed counts events above after that the ring no longer
// holds; the events returned then start at the oldest one held.
func (r *Ring[T]) Read(after uint64, limit int) (events []T, last uint64, missed uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	oldest := r.next - uint64(r.n)
	from := after + 1
	if from < oldest {
		missed = oldest - from
		from = oldest
	}
	if from >= r.next {
		return nil, max(after, from-1), missed
	}
	count := int(r.next - from)
	if limit > 0 && count > limit {
		count = limit
	}
	events = make([]T, count)
	start := r.head + int(from-oldest)
	for i := range count {
		events[i] = r.buf[(start+i)%len(r.buf)]
	}
	return events, from + uint64(count) - 1, missed
}

// Changed returns a channel that is closed by the next Append. Take it before Read so no event slips between.
func (r *Ring[T]) Changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wake
}
