package drawn

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"sync"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// LaunchOptions configure the launcher. Every field is optional; actions without their hook report that they are
// not available.
type LaunchOptions struct {
	// DetachKey is the key that ends an attach the launcher opened and returns to it; empty means DefaultDetachKey.
	DetachKey string
	// Only shows just the session with this number (0: all).
	Only int
	// Self is the session this terminal is, when the launcher runs inside one; Nested is its number, to warn about
	// nested attaches.
	Self   api.ID
	Nested int
	// NoKeys shows the sessions without acting on keys, except the detach key.
	NoKeys bool
	// LastDetached lists the numbers ("#3") of the sessions this terminal was attached to, most recent first.
	LastDetached func() []string

	// Attach is the template of the attaches the launcher opens; its Session, Group, Force, and DetachKey are set
	// per attach.
	Attach Options
	// Shell is the program of a new shell session ("n"); empty refuses.
	Shell []string
	// History shows a session's history, such as in a pager, on the terminal.
	History func(ctx context.Context, id api.ID) error
	// Play plays a recording file on the terminal and returns its exit code.
	Play func(ctx context.Context, path string) (int, error)
	// Entries and Start list and start what the start file can start.
	Entries func() ([]lua.StartEntry, error)
	Start   func(ctx context.Context, id string) (int, error)

	// Authorizer decides the launcher's calls as Principal; nil allows everything the service allows.
	Authorizer wisp.Authorizer
	Principal  api.Principal
	// Logger receives diagnostics; nil discards them. Like Options.Logger, it must not write to the terminal.
	Logger *slog.Logger
}

// Launch runs the launcher on the host's terminal: the sessions, newest first, and the groups, with a live preview,
// in the built-in launcher script. Attaching from it opens a drawn view on the same terminal and returns to the
// launcher when that view ends. It returns the exit code the launcher quit with.
func Launch(ctx context.Context, svc wisp.Service, t Terminal, o LaunchOptions) (int, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	con, own := consoleFor(t)
	if own {
		defer con.pause()
	}
	h := &launcherHost{svc: svc, con: con, o: o, calls: make(chan func(*view), 4)}
	vo := Options{launcher: h, Authorizer: o.Authorizer, Principal: o.Principal, Logger: o.Logger,
		DetachKey: o.DetachKey, NoBar: true, Quiet: true, Theme: o.Attach.Theme, Glyphs: o.Attach.Glyphs,
		Motion: o.Attach.Motion, Getenv: o.Attach.Getenv, ProdEnv: o.Attach.ProdEnv, Colors: o.Attach.Colors}
	if err := checkLook(vo); err != nil {
		return 1, err
	}
	v, err := newView(ctx, svc, con, vo)
	if err != nil {
		return 1, err
	}
	h.ctx = v.ctx
	res, err := v.run()
	if err != nil {
		return 1, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return 1, h.err
	}
	if res.How == HowCanceled {
		return 1, ctx.Err()
	}
	return h.code, nil
}

// launcherHost is the lua.Launcher of the built-in launcher, and the launcher's part of its view.
type launcherHost struct {
	svc   wisp.Service
	con   *Console
	o     LaunchOptions
	ctx   context.Context
	calls chan func(*view)

	mu    sync.Mutex
	quitV bool
	code  int
	err   error
}

var _ lua.Launcher = (*launcherHost)(nil)

func (h *launcherHost) Info() lua.LauncherInfo {
	key := h.o.DetachKey
	if key == "" {
		key = DefaultDetachKey
	}
	name, _ := parseKeySpec(key)
	return lua.LauncherInfo{Only: h.o.Only, Self: h.o.Self, NoKeys: h.o.NoKeys, DetachKey: name, Nested: h.o.Nested,
		ASCII: h.o.Attach.Glyphs == "ascii", ProdEnv: prodEnvs(h.o.Attach.ProdEnv)}
}

func (h *launcherHost) LastDetached() []string {
	if h.o.LastDetached == nil {
		return nil
	}
	return h.o.LastDetached()
}

// onTerminal runs fn on the view's goroutine with the terminal handed over: the launcher's view stops drawing and
// reading keys until fn returns, and then draws everything again. With onAlt, fn draws on the alternate screen and
// leaves it there, so the terminal stays on it throughout.
func (h *launcherHost) onTerminal(ctx context.Context, onAlt bool, fn func() error) error {
	done := make(chan error, 1)
	call := func(v *view) {
		if onAlt {
			_, _ = h.con.Write([]byte(resetKeys + resetRest))
		} else {
			_, _ = h.con.Write(v.resetBytes())
		}
		err := fn()
		if onAlt {
			_, _ = h.con.Write([]byte(compose.Enter + pasteOn))
		} else {
			_, _ = h.con.Write([]byte(enterAlt + compose.Enter + pasteOn))
		}
		// The window may have changed while something else had the terminal.
		if cols, rows, serr := h.con.Size(); serr == nil {
			v.setSize(cols, rows)
		}
		v.scr.Invalidate()
		v.firstFrame = true
		v.mu.Lock()
		for _, s := range v.surfaces {
			s.dirty = true
		}
		v.mu.Unlock()
		done <- err
	}
	select {
	case h.calls <- call:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *launcherHost) Attach(ctx context.Context, ref string, r lua.AttachRequest) (lua.Outcome, error) {
	o := h.o.Attach
	o.Session, o.Group, o.Front, o.EndWith = "", "", "", ""
	if r.Group {
		o.Group = ref
	} else {
		o.Session = ref
	}
	o.Force, o.refuseBusy = r.Force, true
	// Give the child the same screen choice as a direct attach. Staying on the launcher's alternate
	// screen would leave the terminal's own page keys with no history to scroll.
	o.DetachKey, o.NoMenu, o.Quiet, o.onAlt = h.o.DetachKey, true, true, o.AltScreen
	if o.Pager == nil {
		o.Pager = h.o.History
	}
	if o.Logger == nil {
		o.Logger = h.o.Logger
	}
	var res Result
	err := h.onTerminal(ctx, o.onAlt, func() error {
		var err error
		res, err = Attach(ctx, h.svc, h.con, o)
		return err
	})
	if e := api.AsError(err); e != nil && (e.Code == api.CodeBusy || e.Code == api.CodeRefused) {
		return lua.Outcome{Kind: "refused", Text: e.Message}, nil
	}
	if err != nil {
		return lua.Outcome{}, err
	}
	switch res.How {
	case HowDetached:
		return lua.Outcome{Kind: "detached"}, nil
	case HowExited, HowEnded, HowRemoved, HowLost, HowUnreachable:
		return lua.Outcome{Kind: "exited", Text: endLine(res)}, nil
	}
	return lua.Outcome{Kind: string(res.How)}, nil
}

func (h *launcherHost) NewShell(ctx context.Context) (api.ID, error) {
	if len(h.o.Shell) == 0 {
		return "", api.Errorf(api.CodeUnsupported, "this launcher starts no shells")
	}
	cols, rows, _ := h.con.Size()
	s, err := h.svc.Start(ctx, api.Spec{Program: api.Program{Argv: h.o.Shell, InheritEnv: true}, Cols: cols, Rows: rows})
	if err != nil {
		return "", err
	}
	return s.ID(), nil
}

// Copy puts a session's screen text on the person's clipboard with OSC 52.
func (h *launcherHost) Copy(ctx context.Context, id api.ID) error {
	scr, err := h.svc.Session(id).Screen(ctx, api.ViewSpec{})
	if err != nil {
		return err
	}
	seq := []byte("\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(scr.Text)) + "\a")
	// The view's goroutine writes, so the sequence never lands inside a frame.
	done := make(chan error, 1)
	select {
	case h.calls <- func(*view) { _, err := h.con.Write(seq); done <- err }:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *launcherHost) History(ctx context.Context, id api.ID) error {
	if h.o.History == nil {
		return api.Errorf(api.CodeUnsupported, "this launcher shows no history")
	}
	return h.onTerminal(ctx, false, func() error { return h.o.History(ctx, id) })
}

func (h *launcherHost) Play(ctx context.Context, path string) (int, error) {
	if h.o.Play == nil {
		return 0, api.Errorf(api.CodeUnsupported, "this launcher plays no recordings")
	}
	var code int
	err := h.onTerminal(ctx, false, func() error {
		var err error
		code, err = h.o.Play(ctx, path)
		return err
	})
	return code, err
}

func (h *launcherHost) Entries() ([]lua.StartEntry, error) {
	if h.o.Entries == nil {
		return nil, nil
	}
	return h.o.Entries()
}

func (h *launcherHost) Start(ctx context.Context, id string) (int, error) {
	if h.o.Start == nil {
		return 0, api.Errorf(api.CodeUnsupported, "this launcher has no start file")
	}
	return h.o.Start(ctx, id)
}

// Pick shows the launcher's list in the view's palette. It never waits: the script calls it from an action the view
// may be waiting on, so a full queue refuses instead.
func (h *launcherHost) Pick(p lua.PickRequest) error {
	select {
	case h.calls <- func(v *view) { v.openPick(p) }:
		return nil
	default:
		return errors.New("the launcher is busy; try again")
	}
}

func (h *launcherHost) Quit(code int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.quitV, h.code = true, code
}

// quit ends the launcher because its script failed.
func (h *launcherHost) quit(code int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.quitV, h.code = true, code
	if h.err == nil {
		h.err = err
	}
}

// step runs once per frame of the launcher's view: it ends the view after Quit.
func (h *launcherHost) step(v *view) {
	h.mu.Lock()
	quit := h.quitV
	h.mu.Unlock()
	if quit {
		v.end(HowDetached, "", nil)
	}
}

// handle passes a unit of the person's input to the launcher: keys to the focused layer or the window, clicks to
// the text under the pointer.
func (h *launcherHost) handle(v *view, ev event) {
	key := ev.key
	switch ev.kind {
	case evMouse:
		if ev.mouse.wheel() && !ev.mouse.release {
			key = map[bool]string{true: "WheelUp", false: "WheelDown"}[ev.mouse.button&1 == 0]
			break
		}
		v.mouseEvent(ev)
		return
	case evKey, evPaste:
	default:
		return
	}
	if key == "" && ev.kind != evPaste {
		return
	}
	v.mu.Lock()
	focus := v.focusLayer
	v.mu.Unlock()
	layer, x := 0, (*extension)(nil)
	if focus != nil {
		layer, x = focus.id, focus.ext
	} else if len(v.exts) > 0 {
		x = v.exts[0]
	}
	if x == nil {
		return
	}
	var err error
	if ev.kind == evPaste {
		_, err = x.rt.Paste(v.ctx, ev.paste, layer)
	} else {
		_, err = x.rt.Key(v.ctx, key, layer)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		v.log.Debug("a launcher key failed", "key", key, "err", err)
	}
}
