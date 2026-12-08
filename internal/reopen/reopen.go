// Package reopen opens a client's streams again after they ended because the manager went away (a manager replaced
// by an upgrade or after a crash, or a lost connection to it), with growing pauses between attempts. Events streams
// resume after the last cursor they delivered.
package reopen

import (
	"cmp"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Pauses between attempts, the same as a replica's: the first pause is MinPause, and each failed attempt doubles it
// up to MaxPause. After DefaultGiveUp without a working stream, the attempts stop.
const (
	MinPause      = 100 * time.Millisecond
	MaxPause      = 5 * time.Second
	DefaultGiveUp = 2 * time.Minute
)

// GaveUp reports a server that stayed unreachable for the whole give-up time.
func GaveUp(after time.Duration) error {
	return gaveUpError{e: api.Errorf(api.CodeUnavailable, "the server stayed unreachable for %v", after)}
}

// Final reports an error after which a stream is not opened again: the in-process server was shut down for good
// (api.CodeClosed), or the attempts gave up.
func Final(err error) bool {
	return errors.Is(err, api.CodeClosed) || errors.Is(err, errGaveUp)
}

// errGaveUp marks the error of GaveUp for Final.
var errGaveUp = errors.New("gave up")

type gaveUpError struct{ e *api.Error }

func (g gaveUpError) Error() string   { return g.e.Error() }
func (g gaveUpError) Unwrap() []error { return []error{g.e, errGaveUp} }

// Worth reports whether a stream that ended with end, or failed with err when end is nil, is worth opening again:
// the server shut down, the client fell behind or missed its heartbeats, or the connection or the server failed in a
// way a new attempt may overcome. A stream the client closed, whose session or group is gone, or whose credential
// stopped counting is not.
func Worth(end *api.End, err error) bool {
	if end != nil {
		switch end.Reason {
		case api.EndShutdown, api.EndTooSlow, api.EndHeartbeat:
			return true
		case api.EndError:
			return end.Error != nil && Retryable(end.Error)
		}
		return false
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return Retryable(err)
}

// Retryable reports failures that opening a stream again may overcome: transport failures (which arrive as internal
// errors), a server that is shutting down or cannot be reached, full limits, and timeouts.
func Retryable(err error) bool {
	e := api.AsError(err)
	if e == nil {
		return false
	}
	switch e.Class {
	case api.ClassInternal, api.ClassUnavailable, api.ClassLimit, api.ClassTimeout:
		return e.Code != api.CodeDamaged && e.Code != api.CodeClosed
	}
	return false
}

// Backoff is the growing pause between attempts. GiveUp bounds the time from the first pause after a Reset; zero
// means DefaultGiveUp. The zero value is ready to use.
type Backoff struct {
	GiveUp time.Duration
	next   time.Duration
	since  time.Time
}

// Wait pauses for the next pause and doubles it. It returns nil after the pause, ctx's error when ctx ended first,
// and the GaveUp error once GiveUp has passed since the first pause.
func (b *Backoff) Wait(ctx context.Context) error {
	giveUp := cmp.Or(b.GiveUp, DefaultGiveUp)
	now := time.Now()
	if b.since.IsZero() {
		b.since = now
	}
	left := giveUp - now.Sub(b.since)
	if left <= 0 {
		return GaveUp(giveUp)
	}
	if b.next == 0 {
		b.next = MinPause
	}
	t := time.NewTimer(min(b.next, left))
	defer t.Stop()
	b.next = min(2*b.next, MaxPause)
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reset starts the pauses and the give-up time over, after a stream worked again.
func (b *Backoff) Reset() { b.next, b.since = 0, time.Time{} }

// Events is an events stream that opens itself again when Worth says so, with Since set to the last cursor it
// delivered. What the new stream sends follows on the same Recv: a synced frame when the server resumed after that
// cursor, else a resync and a fresh snapshot. Recv returns an end frame only for an end not worth reopening.
type Events struct {
	svc wisp.Service
	f   api.EventFilter
	ctx context.Context // the life of the stream; Close cancels it

	cancel context.CancelFunc
	mu     sync.Mutex
	cur    wisp.EventStream
	closed bool
	cursor string
	back   Backoff
}

// Options tune OpenEvents.
type Options struct {
	// GiveUp is how long attempts go on without a working stream; zero means DefaultGiveUp.
	GiveUp time.Duration
}

var _ wisp.EventStream = (*Events)(nil)

// OpenEvents opens an events stream with filter f on svc. Its first opening fails as svc.Events does; later ones
// are retried until ctx ends, Close is called, an attempt fails for a reason not worth retrying (api.CodeClosed
// among them), or o.GiveUp passed; Recv then returns that error, for which Final reports true in the last two cases.
func OpenEvents(ctx context.Context, svc wisp.Service, f api.EventFilter, o Options) (*Events, error) {
	s, err := svc.Events(ctx, f)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	e := &Events{svc: svc, f: f, ctx: life, cancel: func() { stop(); cancel() }, cur: s, cursor: f.Since,
		back: Backoff{GiveUp: o.GiveUp}}
	return e, nil
}

// Recv returns the next frame of the current stream, opening the stream again first when it ended worth reopening.
func (e *Events) Recv(ctx context.Context) (api.Frame, error) {
	for {
		e.mu.Lock()
		cur, closed := e.cur, e.closed
		e.mu.Unlock()
		if cur == nil {
			if closed {
				return nil, io.EOF
			}
			if err := e.reopen(ctx); err != nil {
				return nil, err
			}
			continue
		}
		f, err := cur.Recv(ctx)
		if err != nil {
			if ctx.Err() == nil && e.ctx.Err() == nil && Worth(nil, err) {
				e.drop(cur)
				continue
			}
			return nil, err
		}
		switch v := f.(type) {
		case api.End:
			if e.ctx.Err() == nil && Worth(&v, nil) {
				e.drop(cur)
				continue
			}
		case api.Upsert:
			e.note(v.Cursor)
		case api.Gone:
			e.note(v.Cursor)
		case api.Happened:
			e.note(v.Cursor)
		case api.Synced:
			e.note(v.Cursor)
			e.back.Reset()
		}
		return f, nil
	}
}

func (e *Events) note(cursor string) {
	if cursor != "" {
		e.mu.Lock()
		e.cursor = cursor
		e.mu.Unlock()
	}
}

// drop forgets a stream that ended, so the next Recv opens another.
func (e *Events) drop(s wisp.EventStream) {
	_ = s.Close(context.WithoutCancel(e.ctx))
	e.mu.Lock()
	if e.cur == s {
		e.cur = nil
	}
	e.mu.Unlock()
}

// reopen opens the stream again after a pause, until it opens, ctx or the stream's life ends, or an attempt fails
// for a reason not worth retrying.
func (e *Events) reopen(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(e.ctx, cancel)
	defer stop()
	for {
		if err := e.back.Wait(ctx); err != nil {
			if e.ctx.Err() != nil {
				return io.EOF // closed
			}
			return err
		}
		e.mu.Lock()
		f := e.f
		f.Since = e.cursor
		e.mu.Unlock()
		s, err := e.svc.Events(ctx, f)
		if err == nil {
			e.mu.Lock()
			if e.closed {
				e.mu.Unlock()
				_ = s.Close(context.WithoutCancel(ctx))
				return io.EOF
			}
			e.cur = s
			e.mu.Unlock()
			return nil
		}
		if ctx.Err() != nil {
			continue
		}
		if !Retryable(err) {
			return err
		}
	}
}

// Close ends the stream and stops opening it again. A Recv waiting in another goroutine returns.
func (e *Events) Close(ctx context.Context) error {
	e.mu.Lock()
	e.closed = true
	cur := e.cur
	e.cur = nil
	e.mu.Unlock()
	e.cancel()
	if cur != nil {
		return cur.Close(ctx)
	}
	return nil
}
