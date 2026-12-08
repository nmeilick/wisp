package stream

import (
	"context"
	"sync"
	"time"
)

// Change is a key's coalesced state change: the sections that changed since its last change was taken, in the order
// they first changed.
type Change[K comparable, S comparable] struct {
	Key      K
	Sections []S
}

// Coalescer merges state changes per key (a session) and releases each key's changes at most once per interval:
// the events stream's "changed sections at most ten times a second". Marks never block and never queue more than
// one pending set of sections per key.
type Coalescer[K comparable, S comparable] struct {
	interval time.Duration
	clock    Clock

	mu      sync.Mutex
	pending map[K][]S
	order   []K // pending keys in the order they became pending
	last    map[K]time.Time
	wake    chan struct{}
}

// NewCoalescer returns a coalescer that releases each key's changes at most once per interval.
func NewCoalescer[K comparable, S comparable](interval time.Duration, c Clock) *Coalescer[K, S] {
	return &Coalescer[K, S]{
		interval: interval,
		clock:    clockOr(c),
		pending:  map[K][]S{},
		last:     map[K]time.Time{},
		wake:     make(chan struct{}, 1),
	}
}

// Mark records that sections of key changed.
func (c *Coalescer[K, S]) Mark(key K, sections ...S) {
	c.mu.Lock()
	cur, ok := c.pending[key]
	if !ok {
		c.order = append(c.order, key)
	}
	for _, s := range sections {
		if !contains(cur, s) {
			cur = append(cur, s)
		}
	}
	c.pending[key] = cur
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func contains[S comparable](list []S, s S) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Forget drops key's pending changes and its rate state, for a key that is gone.
func (c *Coalescer[K, S]) Forget(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.pending[key]; ok {
		delete(c.pending, key)
		for i, k := range c.order {
			if k == key {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
	}
	delete(c.last, key)
}

// Take returns, without blocking, the pending changes of every key whose interval has passed at now, oldest first,
// and starts their next interval.
func (c *Coalescer[K, S]) Take(now time.Time) []Change[K, S] {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Change[K, S]
	kept := c.order[:0]
	for _, k := range c.order {
		if t, ok := c.last[k]; ok && now.Sub(t) < c.interval {
			kept = append(kept, k)
			continue
		}
		out = append(out, Change[K, S]{Key: k, Sections: c.pending[k]})
		delete(c.pending, k)
		c.last[k] = now
	}
	clear(c.order[len(kept):])
	c.order = kept
	for k, t := range c.last {
		if _, ok := c.pending[k]; !ok && now.Sub(t) >= c.interval {
			delete(c.last, k)
		}
	}
	return out
}

// Next returns when the earliest pending key becomes due; ok is false when nothing is pending.
func (c *Coalescer[K, S]) Next() (at time.Time, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range c.order {
		t, seen := c.last[k]
		if !seen {
			return time.Time{}, true
		}
		if due := t.Add(c.interval); !ok || due.Before(at) {
			at, ok = due, true
		}
	}
	return at, ok
}

// Wait returns the next due changes, waiting until some key has changes and its interval has passed, or ctx ends.
func (c *Coalescer[K, S]) Wait(ctx context.Context) ([]Change[K, S], error) {
	for {
		now := c.clock.Now()
		if out := c.Take(now); len(out) > 0 {
			return out, nil
		}
		var fired chan struct{}
		var timer Timer
		if at, ok := c.Next(); ok {
			fired = make(chan struct{})
			timer = c.clock.AfterFunc(max(at.Sub(now), 0), func() { close(fired) })
		}
		select {
		case <-c.wake:
		case <-fired:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}
