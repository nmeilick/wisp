package stream

import (
	"context"
	"errors"
	"sync"

	"github.com/nmeilick/wisp/api"
)

// Overflow says what a [Queue] does when a push would take it over its byte budget.
type Overflow int

// Overflow policies.
const (
	// OverflowResync drops every queued droppable item, discards droppable pushes until the consumer has taken the
	// resync marker, and hands the consumer a resync marker where the dropped items were: the consumer then sends a
	// fresh picture (an attach reset with resync:true). Used by attach streams and by live recordings in gap mode.
	OverflowResync Overflow = iota
	// OverflowEnd fails the queue: queued items are discarded and the consumer gets ErrOverflow, so the stream ends
	// with too_slow instead of skipping anything.
	OverflowEnd
	// OverflowRetain is OverflowResync for a queue that must never fail: when the items that are never dropped alone
	// would exceed twice the budget, they are dropped too, and the resync marker tells the consumer that something
	// was lost. Used by live recordings, whose budget is the session's live retention.
	OverflowRetain
)

// ErrOverflow is returned by a [Queue] that failed on overflow.
var ErrOverflow = errors.New("stream: queue overflowed")

// QueueOptions configure a [Queue].
type QueueOptions[T any] struct {
	// MaxBytes is the budget of queued items' sizes; zero means 1 MiB. Items that are never dropped still count, and
	// when they alone exceed twice the budget the queue fails, or with OverflowRetain drops them too.
	MaxBytes int
	// Size returns an item's cost; nil counts every item as 1.
	Size func(T) int
	// Droppable reports whether an item may be dropped on overflow (terminal output); nil makes every item
	// droppable. Control items (mode changes, marks, pongs, exit, end) must never be droppable.
	Droppable func(T) bool
	// Overflow is the policy when a push would exceed MaxBytes.
	Overflow Overflow
}

// Queue is a bounded outbound queue for one stream: producers push without ever blocking, one consumer pops. On
// overflow it resyncs or fails as its policy says (see [Overflow]).
//
// With OverflowResync, the consumer builds the fresh picture when it pops the marker, from state that already
// includes every droppable item pushed while the marker was pending. Items pushed after that pop may also be in the
// picture, so the consumer must take its snapshot under the producers' lock, or skip items the picture already
// covers (attach output carries offsets for that).
type Queue[T any] struct {
	max       int
	size      func(T) int
	droppable func(T) bool
	policy    Overflow

	mu      sync.Mutex
	items   []slot[T]
	head    int
	bytes   int
	pending bool // a resync marker is queued and not yet popped
	dropped uint64
	failed  bool
	closed  bool
	wake    chan struct{}
}

type slot[T any] struct {
	v      T
	resync bool
	size   int
}

// NewQueue returns an empty queue.
func NewQueue[T any](o QueueOptions[T]) *Queue[T] {
	q := &Queue[T]{max: o.MaxBytes, size: o.Size, droppable: o.Droppable, policy: o.Overflow, wake: make(chan struct{}, 1)}
	if q.max <= 0 {
		q.max = 1 << 20
	}
	if q.size == nil {
		q.size = func(T) int { return 1 }
	}
	if q.droppable == nil {
		q.droppable = func(T) bool { return true }
	}
	return q
}

// Push queues v. It never blocks. It returns ErrOverflow once the queue failed and ErrClosed after Close; a dropped
// item is not an error.
func (q *Queue[T]) Push(v T) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.failed:
		return ErrOverflow
	case q.closed:
		return ErrClosed
	}
	n, drop := q.size(v), q.droppable(v)
	if drop && q.pending {
		q.dropped++
		return nil
	}
	if q.bytes+n > q.max {
		if !drop && q.bytes+n <= 2*q.max {
			q.add(slot[T]{v: v, size: n})
			return nil
		}
		if !drop && q.policy == OverflowRetain {
			q.dropped += uint64(len(q.items) - q.head)
			clear(q.items)
			q.items, q.head, q.bytes = q.items[:0], 0, 0
			q.add(slot[T]{resync: true})
			q.pending = true
			q.add(slot[T]{v: v, size: n})
			return nil
		}
		if q.policy == OverflowEnd || !drop {
			q.fail()
			return ErrOverflow
		}
		q.dropDroppable()
		q.dropped++
		q.add(slot[T]{resync: true})
		q.pending = true
		return nil
	}
	q.add(slot[T]{v: v, size: n})
	return nil
}

func (q *Queue[T]) add(s slot[T]) {
	q.items = append(q.items, s)
	q.bytes += s.size
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue[T]) dropDroppable() {
	kept := q.items[:0]
	for _, s := range q.items[q.head:] {
		if !s.resync && q.droppable(s.v) {
			q.bytes -= s.size
			q.dropped++
			continue
		}
		kept = append(kept, s)
	}
	clear(q.items[len(kept):])
	q.items, q.head = kept, 0
}

func (q *Queue[T]) fail() {
	q.failed = true
	clear(q.items)
	q.items, q.head, q.bytes = nil, 0, 0
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// TryPop takes the oldest item without blocking. resync reports the marker of an overflow, in which case v is the
// zero value. ok is false when the queue is empty. After the queue failed it returns ErrOverflow; after Close and
// once drained, ErrClosed.
func (q *Queue[T]) TryPop() (v T, resync, ok bool, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed {
		return v, false, false, ErrOverflow
	}
	if q.head == len(q.items) {
		if q.closed {
			return v, false, false, ErrClosed
		}
		return v, false, false, nil
	}
	s := q.items[q.head]
	q.items[q.head] = slot[T]{}
	q.head++
	switch {
	case q.head == len(q.items):
		q.items, q.head = q.items[:0], 0
	case q.head >= 64 && q.head > len(q.items)/2:
		// A consumer that never quite catches up would otherwise keep the popped prefix alive forever.
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items, q.head = q.items[:n], 0
	}
	q.bytes -= s.size
	if s.resync {
		q.pending = false
	}
	return s.v, s.resync, true, nil
}

// Pop takes the oldest item, waiting until there is one, the queue fails or is closed and drained, or ctx ends.
func (q *Queue[T]) Pop(ctx context.Context) (v T, resync bool, err error) {
	for {
		v, resync, ok, err := q.TryPop()
		if ok || err != nil {
			return v, resync, err
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return v, false, ctx.Err()
		}
	}
}

// Close stops accepting items; the consumer still pops what was queued.
func (q *Queue[T]) Close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Len returns the number of queued items and their total size.
func (q *Queue[T]) Len() (items, bytes int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) - q.head, q.bytes
}

// Dropped returns how many items the queue has dropped so far.
func (q *Queue[T]) Dropped() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// FrameSize is a QueueOptions.Size for frames: the payload length of binary frames and a small constant for the
// rest.
func FrameSize(f api.Frame) int {
	const control = 64
	switch f := f.(type) {
	case api.Output:
		return len(f.Data) + 1
	case api.Input:
		return len(f.Data) + 1
	case api.TypedLine:
		return (len(f.Data)+len(f.Sealed))*4/3 + len(f.Prompt) + control // base64 in JSON
	case api.Redraw:
		return len(f.Data) + 1
	case Message:
		return len(f.Data)
	}
	return control
}

// AttachDroppable is a QueueOptions.Droppable for attach streams: terminal bytes (output, typed input, redraw) and
// resets are superseded by the resync reset; every other frame is kept.
func AttachDroppable(f api.Frame) bool {
	switch f := f.(type) {
	case api.Output, api.Input, api.TypedLine, api.Redraw, api.Reset:
		return true
	case Message:
		if f.Binary {
			return true
		}
		return f.FrameType() == api.TypeReset
	}
	return false
}
