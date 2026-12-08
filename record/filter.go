package record

import (
	"log/slog"
	"time"

	"github.com/nmeilick/wisp/api"
)

// Filter applies a recording spec's rules for typed input to a live stream, exactly as a file recording applies
// them: it sees the stream's output and input, holds each typed line until it is decided, and emits the line as
// typed (api.Input, key by key), as a [TypedLine] (marked, or sealed), or as a [Secret] (dropped). It emits nothing
// else; the caller delivers output itself.
type Filter struct{ r *Recorder }

// FilterConfig sets up a [Filter].
type FilterConfig struct {
	Clock  Clock
	Logger *slog.Logger
	// CursorLine is Config.CursorLine: called only from Feed with an input frame.
	CursorLine func() string
	// Emit receives each decided frame, with the filter's lock held: it must not call the filter.
	Emit func(api.Frame)
	// Late runs, without the lock held and on a timer's goroutine, after a timer decided a line and Emit got it.
	Late func()
}

// NewFilter returns a filter for spec, which must already carry the server's policy (api.RecordPolicy.Apply).
func NewFilter(spec api.RecordingSpec, c FilterConfig) (*Filter, error) {
	spec.Format, spec.Input, spec.Path = api.RecordCast, true, ""
	r := New(Config{Clock: c.Clock, Logger: c.Logger, CursorLine: c.CursorLine, onDecide: c.Late})
	a := &active{spec: spec, input: true, cols: 80, rows: 24, enc: emitEnc{c.Emit}, started: r.clock.Now()}
	a.fileStart = a.started
	if err := a.setupSecrets(); err != nil {
		return nil, err
	}
	r.gen++
	r.rec = a
	return &Filter{r: r}, nil
}

// Feed passes one frame of the session's stream: output, redraws, modes, input, and secret steps; other frames are
// ignored.
func (f *Filter) Feed(fr api.Frame) {
	switch fr.(type) {
	case api.Output, api.Redraw, api.Mode, api.Input:
		f.r.Feed(fr)
	case Secret:
		// A secret step is never streamed; it only ends the line typed before it.
		var n notes
		f.r.mu.Lock()
		defer f.r.unlock(&n)
		if a := f.r.rec; a != nil && len(a.pending) > 0 {
			f.r.decideLocked(a, &n)
		}
	}
}

// Close decides a waiting line and stops the filter.
func (f *Filter) Close() {
	r := f.r
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.rec
	if a == nil {
		return
	}
	for _, h := range r.takePending(a) {
		_ = a.enc.frame(0, h.f)
	}
	r.gen++
	r.rec = nil
}

// emitEnc is a Filter's encoder: decided typed input (a Secret here is a dropped line) goes to emit, everything
// else nowhere.
type emitEnc struct{ emit func(api.Frame) }

func (e emitEnc) frame(_ time.Duration, f api.Frame) error {
	switch f.(type) {
	case api.Input, TypedLine, Secret:
		e.emit(f)
	}
	return nil
}

func (emitEnc) finish(time.Duration, api.RecordReason, *api.Exit) error { return nil }

func (emitEnc) bytes() int64 { return 0 }
