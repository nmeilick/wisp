package replica

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
)

// follower applies one attach stream's frames to the replica. It belongs to the goroutine that reads the stream.
type follower struct {
	r   *Replica
	att wisp.Attachment

	// pic is the picture a reset started, while its redraw bytes arrive; left counts the bytes still to come.
	pic     *term.Terminal
	reset   api.Reset
	left    int
	resetAt uint64 // the session seq of the latest reset; resize frames at or below it are already in the picture
	// broken is set when the engine failed on output or a redraw; output is skipped until the reset asked for
	// arrives, and the count of output bytes no longer matches a picture, so the next attach must not resume.
	broken    bool
	installed bool // a picture was installed from this stream
	progress  bool // the stream delivered terminal frames, so the next reconnect starts with a short pause
}

// localError is a failure of the replica itself, such as an engine that cannot be created for a reset's size.
// Attaching again would fail the same way, so it stops following.
type localError struct{ err error }

func (e localError) Error() string { return e.err.Error() }
func (e localError) Unwrap() error { return e.err }

// discard drops a picture that was still being drawn.
func (f *follower) discard() {
	if f.pic != nil {
		f.pic.Close()
		f.pic = nil
	}
}

// apply applies one frame. It fails with a localError when a reset's picture cannot be created, and with the
// stream's error when a redraw cannot be asked for, or is refused, after the engine failed.
func (f *follower) apply(ctx context.Context, fr api.Frame) error {
	r := f.r
	switch fr.(type) {
	case api.Reset, api.Redraw, api.Output:
		f.progress = true
	}
	switch fr := fr.(type) {
	case api.Reset:
		f.discard()
		t, err := r.newTerminal(fr)
		if err != nil {
			return localError{fmt.Errorf("replica: create a %dx%d picture: %w", fr.Cols, fr.Rows, err)}
		}
		f.pic, f.reset, f.left, f.resetAt, f.broken = t, fr, fr.Redraw, fr.Seq, false
		if fr.Resync {
			r.log.Debug("replica fell behind; rebuilding its picture", "offset", fr.Offset)
		}
		if f.left <= 0 {
			f.finishPicture()
		}
	case api.Redraw:
		if f.pic == nil {
			return nil
		}
		if err := f.pic.Write(fr.Data); err != nil {
			r.log.Warn("replica engine failed on a redraw; asking for a new one", "err", err)
			f.discard()
			f.broken = true
			return f.requestRedraw(ctx)
		}
		f.left -= len(fr.Data)
		if f.left <= 0 {
			f.finishPicture()
		}
	case api.Output:
		if f.pic != nil {
			// The redraw came up short of what its reset announced; output continues after it regardless.
			f.finishPicture()
		}
		return f.output(ctx, fr.Data, fr.Offset)
	case api.Resized:
		if fr.Seq != 0 && fr.Seq <= f.resetAt {
			return nil
		}
		f.locked(func(t *term.Terminal) {
			if err := t.Resize(fr.Cols, fr.Rows); err != nil {
				r.log.Warn("replica could not resize", "cols", fr.Cols, "rows", fr.Rows, "err", err)
			}
		})
	case api.Mode:
		f.locked(func(t *term.Terminal) {
			r.hidden, r.tty = fr.HiddenInput, fr.TTY
			t.SetHiddenInput(fr.HiddenInput)
			t.SetTTY(fr.TTY)
		})
	case api.Exited:
		f.locked(func(t *term.Terminal) {
			exit := fr.Exit
			r.exit, r.ended = &exit, true
			t.SetEnded()
		})
	case api.Respawned:
		f.locked(func(t *term.Terminal) {
			if fr.Session != nil {
				r.ready.Session = fr.Session
			}
			r.restartedLocked()
		})
	case api.ErrorFrame:
		if f.broken {
			// The session refused the redraw asked for, so no reset will come and the picture would stay frozen:
			// the stream is given up, and the next attach starts from a fresh reset.
			return fmt.Errorf("replica: the session refused a redraw: %v", fr.Error)
		}
	}
	return nil
}

// finishPicture installs the picture whose redraw is complete.
func (f *follower) finishPicture() {
	f.r.install(f.pic, f.reset)
	f.pic = nil
	f.installed = true
}

// output applies program output that ends at the session's output offset end; zero means the stream did not say,
// and the bytes are counted instead.
func (f *follower) output(ctx context.Context, p []byte, end uint64) error {
	r := f.r
	failed := false
	f.locked(func(t *term.Terminal) {
		if end != 0 {
			r.offset = end
		} else {
			r.offset += uint64(len(p))
			r.counted = true
		}
		if f.broken {
			return
		}
		if err := t.Write(p); err != nil {
			r.log.Warn("replica engine failed on output; asking for a new picture", "err", err)
			f.broken, failed = true, true
		}
		r.scheduleTickLocked()
	})
	if failed {
		return f.requestRedraw(ctx)
	}
	return nil
}

// locked runs fn on the current picture with the lock held and notifies waiters. Frames that arrive without a
// picture (which a well-formed stream never sends) are ignored.
func (f *follower) locked(fn func(t *term.Terminal)) {
	r := f.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.t == nil {
		return
	}
	fn(r.t)
	r.notifyLocked()
}

// requestRedraw asks the session for a fresh reset. When the request cannot be sent, the stream is given up, so
// the replica attaches again and starts from a fresh reset.
func (f *follower) requestRedraw(ctx context.Context) error {
	if err := f.att.Send(ctx, api.RedrawRequest{}); err != nil {
		f.broken = true
		return fmt.Errorf("replica: ask for a redraw: %w", err)
	}
	return nil
}

// run reads the stream until it ends. It returns the end frame, or the error that cut the stream off.
func (f *follower) run(ctx context.Context) (*api.End, error) {
	for {
		fr, err := f.att.Recv(ctx)
		if err != nil {
			return nil, err
		}
		if end, ok := fr.(api.End); ok {
			return &end, nil
		}
		if err := f.apply(ctx, fr); err != nil {
			return nil, err
		}
	}
}

// verdict is what follows a stream's end.
type verdict int

const (
	verdictStop  verdict = iota // following is over
	verdictRetry                // attach again
)

// follow reads streams until following is over, attaching again after streams that dropped.
func (r *Replica) follow(ctx context.Context, f *follower) {
	defer close(r.done)
	pause := r.opts.MinBackoff
	for {
		end, err := f.run(ctx)
		f.discard()
		closeAttachment(f.att)
		v, stopErr := r.judge(ctx, end, err)
		if v == verdictStop {
			r.stop(stopErr)
			return
		}
		if f.progress {
			pause = r.opts.MinBackoff
		}
		var att wisp.Attachment
		att, pause, err = r.reattach(ctx, !f.broken, pause)
		if att == nil {
			r.stop(err)
			return
		}
		f = &follower{r: r, att: att}
	}
}

// judge decides what follows a stream that ended with end or was cut off with err.
func (r *Replica) judge(ctx context.Context, end *api.End, err error) (verdict, error) {
	if ctx.Err() != nil {
		return verdictStop, nil
	}
	if le, ok := errors.AsType[localError](err); ok {
		return verdictStop, le.err
	}
	if end == nil {
		r.log.Info("replica lost its attach stream; attaching again", "err", err)
		return verdictRetry, nil
	}
	switch end.Reason {
	case api.EndExited:
		r.markEnded(false)
		return verdictStop, nil
	case api.EndRemoved:
		r.markEnded(true)
		return verdictStop, nil
	case api.EndShutdown, api.EndTooSlow, api.EndHeartbeat:
		r.log.Info("replica's attach stream ended; attaching again", "reason", end.Reason)
		return verdictRetry, nil
	case api.EndError:
		if end.Error != nil && errors.Is(end.Error, api.CodeNoSession) {
			r.markEnded(true)
			return verdictStop, nil
		}
		if end.Error != nil && retryable(end.Error) {
			return verdictRetry, nil
		}
	}
	return verdictStop, endError(*end, "the attach stream ended")
}

// markEnded records the program's end, or the session's removal, which ends it too.
func (r *Replica) markEnded(gone bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended = true
	r.gone = r.gone || gone
	if r.t != nil {
		r.t.SetEnded()
	}
	r.notifyLocked()
}

// reattach attaches again, with growing pauses, until it succeeds, the session is gone, an attach fails for a reason
// that retrying would not fix, or ctx is canceled. It resumes at the applied offset unless resume is false (the
// picture is broken and needs a fresh reset) or the offset was counted from output frames without offsets, which
// can lag the session's; the session replays the output and size changes from there, or starts with a reset when it
// no longer holds them. It starts with a pause
// and returns the pause for the next reconnect, which keeps growing until a stream delivers terminal frames. A nil
// attachment means following is over, with the error to report.
func (r *Replica) reattach(ctx context.Context, resume bool, pause time.Duration) (
	att wisp.Attachment, next time.Duration, err error) {
	for {
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, pause, nil
		case <-timer.C:
		}
		var from *uint64
		r.mu.Lock()
		if resume && !r.counted {
			off := r.offset
			from = &off
		}
		r.mu.Unlock()
		att, err = r.s.Attach(ctx, r.attachOptions(from))
		if err == nil {
			r.setReady(att.Ready())
			r.mu.Lock()
			r.reconnects++
			r.mu.Unlock()
			r.log.Info("replica attached again", "resumed", from != nil)
			return att, min(2*pause, r.opts.MaxBackoff), nil
		}
		e := api.AsError(err)
		switch {
		case ctx.Err() != nil:
			return nil, pause, nil
		case errors.Is(e, api.CodeNoSession):
			r.markEnded(true)
			return nil, pause, nil
		case !retryable(e):
			return nil, pause, err
		}
		r.log.Debug("replica could not attach yet", "err", err, "pause", pause)
		pause = min(2*pause, r.opts.MaxBackoff)
	}
}

// retryable reports failures that attaching again may overcome: transport failures (which arrive as internal
// errors), a server that is shutting down or cannot reach the session's holder, full limits, and timeouts; never an
// in-process server that was shut down for good (closed).
func retryable(e *api.Error) bool {
	switch e.Class {
	case api.ClassInternal, api.ClassUnavailable, api.ClassLimit, api.ClassTimeout:
		return e.Code != api.CodeDamaged && e.Code != api.CodeClosed
	}
	return false
}

// endError turns an end frame into the error it reports.
func endError(end api.End, what string) error {
	if end.Error != nil {
		return end.Error
	}
	return fmt.Errorf("replica: %s (reason %s)", what, end.Reason)
}

// closeAttachment ends a stream that is no longer read.
func closeAttachment(att wisp.Attachment) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = att.Close(ctx)
}
