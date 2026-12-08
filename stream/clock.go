package stream

import (
	"sync"
	"time"
)

// Clock is the time source of the timers in this package; tests inject a fake one.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine once d has passed, like time.AfterFunc.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a timer started by Clock.AfterFunc; *time.Timer implements it.
type Timer interface {
	Stop() bool
	Reset(d time.Duration) bool
}

// SystemClock returns the Clock of the real time.
func SystemClock() Clock { return systemClock{} }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

func clockOr(c Clock) Clock {
	if c == nil {
		return systemClock{}
	}
	return c
}

// HeartbeatMisses is how many heartbeat intervals may pass without a frame before an end-on-close stream counts as
// closed.
const HeartbeatMisses = 3

// Watchdog calls a function once when no Kick came for a deadline: the heartbeat check of end-on-close streams.
// Kick is cheap (it records the time); the timer re-arms itself lazily.
type Watchdog struct {
	clock    Clock
	deadline time.Duration
	fn       func()

	mu     sync.Mutex
	last   time.Time
	timer  Timer
	done   bool
	paused int
}

// NewWatchdog starts a watchdog that calls fn once deadline passes without a Kick. The deadline counts from now.
func NewWatchdog(c Clock, deadline time.Duration, fn func()) *Watchdog {
	w := &Watchdog{clock: clockOr(c), deadline: deadline, fn: fn}
	w.mu.Lock()
	w.last = w.clock.Now()
	w.timer = w.clock.AfterFunc(deadline, w.check)
	w.mu.Unlock()
	return w
}

// Kick records that the peer is alive.
func (w *Watchdog) Kick() {
	w.mu.Lock()
	w.last = w.clock.Now()
	w.mu.Unlock()
}

// Pause holds the deadline until the matching Resume: the peer counts as alive while the local side is busy, such
// as while a frame waits for a backend that pushes back.
func (w *Watchdog) Pause() {
	w.mu.Lock()
	w.paused++
	w.mu.Unlock()
}

// Resume ends a Pause and counts as a Kick.
func (w *Watchdog) Resume() {
	w.mu.Lock()
	w.paused--
	w.last = w.clock.Now()
	w.mu.Unlock()
}

// Stop stops the watchdog; fn is not called after Stop returns, unless it was already running.
func (w *Watchdog) Stop() {
	w.mu.Lock()
	w.done = true
	w.timer.Stop()
	w.mu.Unlock()
}

func (w *Watchdog) check() {
	w.mu.Lock()
	if w.done {
		w.mu.Unlock()
		return
	}
	if w.paused > 0 {
		w.timer.Reset(w.deadline)
		w.mu.Unlock()
		return
	}
	if left := w.deadline - w.clock.Now().Sub(w.last); left > 0 {
		w.timer.Reset(left)
		w.mu.Unlock()
		return
	}
	w.done = true
	w.mu.Unlock()
	w.fn()
}
