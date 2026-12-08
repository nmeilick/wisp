package drawn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
)

// Snapshot timing: the picture is read once the view's drawing stayed still snapshotQuiet, at most snapshotWait after
// the view started.
const (
	snapshotQuiet = 250 * time.Millisecond
	snapshotWait  = 5 * time.Second
)

// Snapshot draws a view once at cols×rows without a terminal and returns the picture as spec renders it: the
// sessions, the extensions' bands and layers, and the boxes, as an attach of o.Session or o.Group shows them, without
// the menu or the bar. It never writes: the view is read-only, leaves the session's size alone, and takes no keys.
// It reads the picture once the drawing stayed still for a moment, so extensions' timers that fire later are not
// part of it.
func Snapshot(ctx context.Context, svc wisp.Service, o Options, cols, rows int, spec api.ViewSpec) (api.Screen, error) {
	if cols < 1 || rows < 1 || cols > api.MaxCols || rows > api.MaxRows {
		return api.Screen{}, api.Invalid("size", "%dx%d is outside 1x1 to %dx%d", cols, rows, api.MaxCols, api.MaxRows)
	}
	emu, err := term.New(term.Options{Cols: cols, Rows: rows})
	if err != nil {
		return api.Screen{}, err
	}
	defer emu.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	vt := &virtualTerm{emu: emu, cols: cols, rows: rows, done: ctx.Done(), wrote: make(chan struct{}, 1)}
	o.ReadOnly, o.NoResize, o.NoMenu, o.NoBar, o.Bar, o.AltScreen, o.Quiet, o.Title = true, true, true, true, BarOff,
		true, true, false
	o.Stop, o.Pager, o.History = false, nil, 0
	type result struct {
		res Result
		err error
	}
	ended := make(chan result, 1)
	go func() {
		res, err := Attach(ctx, svc, vt, o)
		ended <- result{res, err}
	}()
	deadline := time.NewTimer(snapshotWait)
	defer deadline.Stop()
	quiet := time.NewTimer(time.Hour)
	defer quiet.Stop()
	finished := false
	var endErr error
	var how How
wait:
	for {
		select {
		case <-vt.wrote:
			quiet.Reset(snapshotQuiet)
		case <-quiet.C:
			break wait
		case <-deadline.C:
			break wait
		case r := <-ended:
			finished, endErr, how = true, r.err, r.res.How
			break wait
		case <-ctx.Done():
			break wait
		}
	}
	vt.mu.Lock()
	drew := vt.drew
	scr, err := emu.Screen(spec)
	vt.frozen = true
	vt.mu.Unlock()
	// Before this function's own cancel, an error means the caller's ctx ended.
	canceled := ctx.Err()
	cancel()
	if !finished {
		// The view writes nothing more (frozen) and ends now; the emulator closes only after it.
		<-ended
	}
	switch {
	case canceled != nil:
		return api.Screen{}, canceled
	case endErr != nil:
		return api.Screen{}, endErr
	case finished:
		// The view ended by itself and gave the terminal back: what it drew is gone.
		return api.Screen{}, fmt.Errorf("drawn: the view ended (%s) before its picture was read", how)
	case !drew:
		return api.Screen{}, errors.New("drawn: the view ended before it drew")
	}
	return scr, err
}

// virtualTerm is the terminal of a snapshot: it has a fixed size, no keys, and an emulator for a screen.
type virtualTerm struct {
	emu        *term.Terminal
	cols, rows int
	done       <-chan struct{}
	wrote      chan struct{}

	mu sync.Mutex
	// frozen drops what the view writes after the picture was read, such as leaving the alternate screen.
	frozen bool
	// drew reports that the view wrote something.
	drew bool
}

func (t *virtualTerm) Read([]byte) (int, error) {
	<-t.done
	return 0, io.EOF
}

func (t *virtualTerm) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.frozen {
		return len(p), nil
	}
	if err := t.emu.Write(p); err != nil {
		return 0, err
	}
	t.drew = true
	select {
	case t.wrote <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (t *virtualTerm) Size() (int, int, error)    { return t.cols, t.rows, nil }
func (t *virtualTerm) Resized() <-chan struct{}   { return nil }
func (t *virtualTerm) Raw() (func() error, error) { return func() error { return nil }, nil }
