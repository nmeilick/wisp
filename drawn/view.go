package drawn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/ext"
	lua "github.com/nmeilick/wisp/ext/lua"
	"github.com/nmeilick/wisp/internal/reopen"
)

// Z orders of what the view stacks: sessions, then bands, extension layers, boxes, and the view's own lines.
const (
	zPane     = 0
	zBand     = 10
	zLayer    = 20 // plus the layer's own z, kept within 0 to 999
	zBackdrop = 1100
	zShadow   = 1105
	zBox      = 1110
	zLine     = 1200
	zMenu     = 1300
)

// escWait is how long a lone Esc waits for the rest of a sequence before it counts as the Esc key.
const escWait = 30 * time.Millisecond

// Input modes the view sets while it runs.
const (
	pasteOn  = "\x1b[?2004h"
	mouseOn  = "\x1b[?1000h\x1b[?1002h\x1b[?1006h"
	mouseOff = "\x1b[?1006l\x1b[?1002l\x1b[?1000l"
)

// view is one drawn view on a terminal.
//
// The view's goroutine (run) owns the compositor, the screen, the panes, the boxes, and the input decoder. The
// fields under mu are shared with the extensions' goroutines, which call the extUI methods.
type view struct {
	ctx    context.Context
	cancel context.CancelFunc
	svc    wisp.Service
	con    *Console
	o      Options
	log    *slog.Logger
	label  string
	detach string // the detach key's name

	lastFocus focusState // what had the keyboard when the extensions last heard of it

	mu           sync.Mutex
	winCols      int
	winRows      int
	areaShared   compose.Rect
	boxKeys      bool
	memberIDs    map[string]api.ID // member name ("" for a single session) to its session
	places       map[string]ext.Placement
	focusLayer   *surface
	wantFront    string
	frontShared  string
	othersShared []other // the other sessions as the watch of all sessions last saw them
	surfaces     []*surface
	closed       []*surface // closed by their extension; their layers leave the compositor
	order        int
	layoutDirty  bool
	replaceDue   time.Time  // the area changed under framed panes: they are not resized until placed again or then
	placing      *extension // its callback placed members; Redraw at its end lets framed panes resize
	wake         chan struct{}

	notes         chan note
	exts          []*extension
	native        []*nativeExtension
	animationNext time.Time
	boxExt        *extension
	extWG         sync.WaitGroup

	cols, rows int
	comp       *compose.Compositor
	scr        *compose.Screen
	area       compose.Rect
	panes      map[api.ID]*pane
	members    map[string]api.SessionInfo
	front      string
	endWith    api.ID
	boxes      boxSet
	dec        decoder
	escAt      time.Time
	mouse      bool // mouse reports are on in the person's terminal
	cursorKeys bool
	focusEv    bool
	events     wisp.EventStream
	resynced   map[api.ID]bool  // during a resync of the events stream: the sessions its snapshot showed
	othersES   wisp.EventStream // every session's events: the attention line, the list, BellOthers, BackgroundNotify
	result     *Result
	barLayer   *compose.Layer
	lineLayer  *compose.Layer
	menuLayer  *compose.Layer
	cardLayer  *compose.Layer // the help card
	dropLayer  *compose.Layer // the frozen backdrop of the open box
	asked      map[api.ID][2]int
	firstFrame bool
	later      chan func(*view) // what requests made off the view's goroutine bring back
	pending    []byte           // what the next frame writes after the picture, such as a clipboard copy

	menu        menuState
	pal         palette // the menu's search, or the launcher's list
	copy        copyMode
	ov          overview
	menuHits    []menuHit
	notice      string
	noticeUntil time.Time
	barMode     BarMode
	barUntil    time.Time
	recording   bool
	detachRaw   []byte    // what the terminal sent for the detach key, which the menu's s types
	tapAt       time.Time // the first press of the detach key with TapToSend, while a second may follow
	ownRelease  map[string]bool
	kitty       int    // the kitty keyboard flags the view pushed onto the terminal's stack
	title       string // the window title the view set

	gate      focusGate
	gateLayer *surface // the layer that had the keys at the last frame
	personAt  time.Time

	customLayout bool // the last layout shows something other than the front member filling the area
	normal       bool // drawing on the terminal's normal screen
	screenSet    bool // the screen to draw on was chosen
	handedOver   bool // the terminal was handed to another program and taken back
	altSaved     bool // the view went to the alternate screen from its picture on the normal screen
	altWhy       string
	lines        compose.Lines // rows that left the session's screen, for the terminal's scrollback
	sbID         api.ID
	sbEntered    int64
	sbStarted    bool
	sbWrapped    bool
	sbShape      [4]int // the session's size, resyncs, and reconnects at the last look
	lastFrame    *compose.Canvas

	caps        compose.Caps   // what the terminal shows
	theme       *compose.Theme // the look that follows from caps and Options.Theme and Glyphs
	themeShared *compose.Theme // theme, under mu, for the extensions' goroutines
	motion      motion

	others   []other // the other sessions, as the watch of all sessions last saw them
	overlay  overlay
	listSel  int
	listHits []other       // the sessions the list shows, row by row
	listTop  int           // the index of the list's first row shown
	recs     []api.Command // the command records the records panel shows; nil while they load
	recsErr  string
	recsFor  api.ID

	frames     paneFrames           // the frames around panes placed with one
	entered    bool                 // the view took the terminal: it gives it back as it ends
	unfoldNext time.Time            // when the box that unfolds shows its next step; zero when none does
	lineNext   time.Time            // when a movement of the view's lines shows its next step; zero when none does
	motionView                      // where the bar's parts are, and the toast and the tab glide
	boxRetry   map[api.ID]time.Time // boxes the view could not follow, and when it tries again
	// takesColors reports that the server takes the colors of the view's terminal (feature acquire.colors).
	takesColors bool
}

func newView(ctx context.Context, svc wisp.Service, con *Console, o Options) (*view, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Label == "" {
		o.Label = "drawn"
	}
	key := o.DetachKey
	if key == "" {
		key = DefaultDetachKey
	}
	name, ok := parseKeySpec(key)
	if !ok {
		return nil, fmt.Errorf("drawn: %q cannot be the detach key", key)
	}
	vctx, cancel := context.WithCancel(ctx)
	v := &view{
		ctx: vctx, cancel: cancel, svc: svc, con: con, o: o, log: o.Logger, label: o.Label, detach: name,
		memberIDs: map[string]api.ID{}, places: map[string]ext.Placement{}, wake: make(chan struct{}, 1),
		notes: make(chan note, 64), panes: map[api.ID]*pane{}, members: map[string]api.SessionInfo{},
		barLayer: &compose.Layer{Own: true, Z: zLine}, lineLayer: &compose.Layer{Own: true, Z: zLine},
		menuLayer: &compose.Layer{Own: true, Z: zMenu}, cardLayer: &compose.Layer{Own: true, Z: zMenu, Hidden: true},
		dropLayer: &compose.Layer{Z: zBackdrop, Faded: true}, asked: map[api.ID][2]int{}, firstFrame: true,
		later: make(chan func(*view), 16), ownRelease: map[string]bool{}, barMode: o.Bar,
	}
	switch {
	case o.NoBar:
		v.barMode = BarOff
	case o.Bar == "":
		v.barMode = BarAuto
	}
	v.barUntil = time.Now().Add(barAutoFor)
	v.motion.off = o.Motion == "off"
	return v, nil
}

func (v *view) wakeLocked() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

func (v *view) wakeUp() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

// run runs the view until it ends and gives the terminal back.
func (v *view) run() (res Result, err error) {
	defer v.cancel()
	cols, rows, err := v.con.Size()
	if err != nil {
		return Result{}, fmt.Errorf("drawn: the terminal's size: %w", err)
	}
	query := v.startCaps()
	v.setSize(cols, rows)
	if err := v.start(); err != nil {
		v.closeAll()
		return Result{}, err
	}
	restore, err := v.con.Raw()
	if err != nil {
		v.closeAll()
		return Result{}, fmt.Errorf("drawn: raw mode: %w", err)
	}
	v.entered = true
	if _, err := v.con.Write(append(v.enterBytes(true), query...)); err != nil {
		_ = restore()
		v.closeAll()
		return Result{}, err
	}
	defer func() {
		if r := recover(); r != nil {
			_, _ = v.con.Write(append(v.resetBytes(), "\r\n"...))
			_ = restore()
			panic(r)
		}
	}()
	res, err = v.loop()
	inPlace := err == nil && res.inPlace
	if err == nil && !inPlace {
		v.drawLast(res)
	}
	v.finish(res)
	var out []byte
	switch {
	case inPlace && v.screenSet && !v.normal:
		// The next view draws on the alternate screen from the start, without a flash of the normal one.
		out = []byte(resetKeys + resetRest)
		res.onAlt = true
	default:
		out = v.leaveBytes()
	}
	if v.o.Title && v.o.launcher == nil && !inPlace {
		out = append(out, titlePop...)
	}
	_, werr := v.con.Write(out)
	if rerr := restore(); err == nil && rerr != nil {
		err = rerr
	}
	if err == nil && werr != nil {
		err = werr
	}
	if !v.o.Quiet && err == nil && v.o.launcher == nil && !inPlace {
		_, _ = v.con.Write(append(v.endLineBytes(res), "\r\n"...))
	}
	return res, err
}

// endLineBytes is endLine in the theme's tone for how the view ended: muted for a detach, green or red for an exit.
func (v *view) endLineBytes(r Result) []byte {
	text := endLine(r)
	if v.theme == nil || v.theme.Mode == compose.ThemeMono && v.caps.NoColor {
		return []byte(text)
	}
	th := v.theme
	tok := compose.TokMuted
	switch {
	case r.How == HowExited || r.How == HowEnded:
		if r.Code != 0 {
			tok = compose.TokError
		} else {
			tok = compose.TokOK
		}
	case r.How == HowLost || r.How == HowUnreachable || r.How == HowRemoved:
		tok = compose.TokAttention
	}
	st := th.Style(tok)
	if tok != compose.TokMuted {
		st.Bold = true
	}
	b := compose.AppendSGR(nil, st, v.caps)
	b = append(b, text...)
	return append(b, "\x1b[0m"...)
}

// endLine is the line the view writes after it ends.
func endLine(r Result) string {
	who := "#" + strconv.Itoa(r.Number)
	if r.Name != "" {
		who += " " + r.Name
	}
	switch r.How {
	case HowExited, HowEnded:
		if r.Exit != nil && r.Exit.Signal != "" {
			return fmt.Sprintf("wisp: %s killed by %s", who, r.Exit.Signal)
		}
		return fmt.Sprintf("wisp: %s exited with code %d", who, r.Code)
	case HowRemoved:
		return fmt.Sprintf("wisp: %s was removed", who)
	case HowSwitch:
		return "wisp: left " + who
	case HowLost:
		return fmt.Sprintf("wisp: %s was lost", who)
	case HowUnreachable:
		if errors.Is(r.Err, api.CodeClosed) {
			return fmt.Sprintf("wisp: the server of %s shut down", who)
		}
		if refusedAccess(r.Err) {
			return fmt.Sprintf("wisp: the server refused access to %s: %s", who, errText(r.Err))
		}
		return fmt.Sprintf("wisp: lost the server of %s: %s", who, errText(r.Err))
	}
	return "wisp: detached from " + who
}

// start finds the sessions to show, opens their panes and the events stream, and starts the extensions.
func (v *view) start() error {
	ctx := v.ctx
	if d, err := v.svc.Discover(ctx); err == nil {
		v.takesColors = d.HasFeature(api.FeatureAcquireColors)
	}
	filter := api.EventFilter{}
	switch {
	case v.o.launcher != nil:
		// The launcher shows no session of its own.
	case v.o.Group != "":
		list, err := v.svc.List(ctx, api.Filter{Group: v.o.Group})
		if err != nil {
			return err
		}
		for _, in := range list {
			v.members[in.Member] = in
		}
		if len(list) == 0 {
			if _, err := v.svc.Group(ctx, v.o.Group); err != nil {
				return err
			}
		}
		v.front = v.pickFront(v.o.Front)
		if v.o.EndWith != "" {
			id, err := v.svc.Resolve(ctx, v.o.EndWith)
			if err != nil {
				return err
			}
			v.endWith = id
		}
		filter.Group = v.o.Group
	default:
		id, err := v.svc.Resolve(ctx, v.o.Session)
		if err != nil {
			return err
		}
		in, err := v.svc.Session(id).Status(ctx)
		if err != nil {
			return err
		}
		in.Member = ""
		v.members[""] = in
		filter.Sessions = []api.ID{id}
	}
	v.mu.Lock()
	for m, in := range v.members {
		v.memberIDs[m] = in.ID
	}
	v.frontShared = v.front
	v.mu.Unlock()
	if v.o.launcher == nil {
		// Both events streams open again after the manager went away, resuming where they were.
		es, err := reopen.OpenEvents(ctx, v.svc, filter, reopen.Options{GiveUp: v.o.ReconnectFor})
		if err != nil {
			return err
		}
		v.events = es
		go v.followEvents(es)
		if others, err := reopen.OpenEvents(ctx, v.svc, api.EventFilter{}, reopen.Options{GiveUp: v.o.ReconnectFor}); err == nil {
			v.othersES = others
			go v.watchOthers(others)
		} else {
			v.log.Debug("watching the other sessions failed", "err", err)
		}
		if err := v.showFront(); err != nil {
			return err
		}
		in := v.members[v.front]
		if v.o.switched {
			v.gate.move(true, false, false, time.Now())
		}
		if v.prod(in) {
			v.gate.hold(prodHold, time.Now())
		}
		if v.o.zoomFrom != nil {
			v.startZoom(*v.o.zoomFrom)
		}
		if p := v.frontPane(); p != nil && v.o.Group == "" && in.Attention != nil {
			v.lookSummary(p, in.Attention.Seen.Seq)
		}
	}
	return v.startExtensions()
}

// pickFront returns the member to show in front: the one asked for when it runs (a member name or a session
// reference), else the running member with the lowest number, and with KeepEnded, when none runs, the ended one with
// the lowest number.
func (v *view) pickFront(want string) string {
	if want != "" {
		if _, ok := v.members[want]; ok {
			return want
		}
		for m, in := range v.members {
			if string(in.ID) == want || in.Name == want || strconv.Itoa(in.Number) == want {
				return m
			}
		}
	}
	var best, ended string
	bestN, endedN := -1, -1
	for m, in := range v.members {
		switch {
		case running(in):
			if bestN < 0 || in.Number < bestN {
				best, bestN = m, in.Number
			}
		case endedN < 0 || in.Number < endedN:
			ended, endedN = m, in.Number
		}
	}
	if best == "" && v.o.KeepEnded {
		return ended
	}
	return best
}

func running(in api.SessionInfo) bool {
	return in.Process != nil && (in.Process.State == api.StateRunning || in.Process.State == api.StatePending)
}

// followEvents passes the events stream's frames to the view.
func (v *view) followEvents(es wisp.EventStream) {
	for {
		f, err := es.Recv(v.ctx)
		if err != nil {
			if reopen.Final(err) && v.ctx.Err() == nil {
				// The server was shut down for good, or stayed unreachable: the view cannot go on.
				select {
				case v.later <- func(v *view) {
					if v.result == nil {
						v.end(HowUnreachable, "", nil)
						v.result.Err = err
					}
				}:
				case <-v.ctx.Done():
				}
			}
			return
		}
		select {
		case v.notes <- note{frame: f}:
		case <-v.ctx.Done():
			return
		}
	}
}

// startExtensions starts the extensions a group declares and the host's, and, in a single session's view, the
// built-in assistant script; the built-in box frame script starts with the first box.
func (v *view) startExtensions() error {
	exts := v.o.Extensions
	if v.o.Group != "" && v.o.launcher == nil {
		exts = append(v.declaredExtensions(exts), exts...)
		exts = append(exts, builtinGroupExtensions(exts)...)
	}
	if v.o.launcher != nil {
		exts = []Extension{{Name: "launcher", Modules: []lua.Module{{Name: "launcher", Source: lua.LauncherSource()}}}}
	} else if v.o.Group == "" {
		// In a group's view the script would compete for the group's keyboard with the group's own extensions.
		keys, err := v.o.AssistantKeys.module(v.detach)
		if err != nil {
			return err
		}
		exts = append(slices.Clone(exts), Extension{Name: "assistant",
			Modules: []lua.Module{{Name: "assistant", Source: lua.AssistSource()}, keys}})
	}
	for _, e := range exts {
		x, err := v.startExtension(e, false)
		if err != nil {
			return err
		}
		v.exts = append(v.exts, x)
	}
	return nil
}

// declaredExtensions returns the extensions the group declares, which the server hands its displays, other than those
// the host passes under the same name. A server that hands none, or refuses the display, leaves the host's alone.
func (v *view) declaredExtensions(host []Extension) []Extension {
	ts, err := v.svc.Topics(v.ctx, v.o.Group, api.TopicOptions{Role: api.TopicDisplay, Label: v.o.Label, Extensions: true})
	if err != nil {
		v.log.Debug("reading the group's extensions failed", "group", v.o.Group, "err", err)
		return nil
	}
	declared := ts.Ready().Extensions
	_ = ts.Close(context.WithoutCancel(v.ctx))
	var out []Extension
	for _, e := range declared {
		if slices.ContainsFunc(host, func(h Extension) bool { return h.Name == e.Name }) {
			continue
		}
		out = append(out, Extension{Name: e.Name, Modules: []lua.Module{{Name: e.Name, Source: e.Source}}})
	}
	return out
}

// newExtension starts one extension in the view.
func (v *view) newExtension(name string, mods []lua.Module, builtin bool) (*extension, error) {
	return v.startExtension(Extension{Name: name, Modules: mods}, builtin)
}

// startExtension starts e in the view; builtin marks the box frame script, which reaches no session.
func (v *view) startExtension(e Extension, builtin bool) (*extension, error) {
	name, mods := e.Name, e.Modules
	x := &extension{name: name, builtin: builtin, local: e.local}
	if e.Native != nil {
		return v.startNative(x, e.Native)
	}
	auth := v.o.Authorizer
	if auth == nil {
		auth = allowAll{}
	}
	cfg := lua.Config{
		Name: name, Modules: mods, Service: v.svc, Authorizer: auth, Principal: v.o.Principal,
		UI: &extUI{v: v, x: x}, Logger: v.log, Front: v.front,
		OnDisable:    func(err error) { v.extensionDisabled(name, err) },
		ReconnectFor: v.o.ReconnectFor,
	}
	switch {
	case builtin:
	case v.o.launcher != nil:
		cfg.Launcher, cfg.Budget = v.o.launcher, launcherBudget
	case v.o.Group != "":
		cfg.Group, cfg.Keyboard, cfg.NoTopics = v.o.Group, !e.local, e.local
	default:
		cfg.Session = v.members[""].ID
	}
	if v.o.State != nil && !builtin && !e.local {
		cfg.State = v.o.State(name)
	}
	rt, err := lua.New(cfg)
	if err != nil {
		return nil, err
	}
	x.rt = rt
	v.extWG.Add(1)
	go func() {
		defer v.extWG.Done()
		if err := rt.Run(v.ctx); err != nil && v.ctx.Err() == nil {
			v.log.Warn("an extension stopped", "extension", name, "err", err)
			if v.o.launcher != nil && !builtin {
				v.o.launcher.quit(1, err)
			}
		}
	}()
	return x, nil
}

// launcherBudget is the time budget of the built-in launcher's callbacks. The default of 50 ms counts wall time, so a
// busy machine or a garbage collection stops callbacks that take a millisecond, and three such stops disable the
// launcher, which ends it; the launcher is wisp's own code and needs that guard less than a group's extensions do.
var launcherBudget = lua.Budget{Time: 500 * time.Millisecond}

// extensionDisabled tells the host and the person that an extension was disabled. The runtime calls it from its own
// goroutine or its watchdog's, which the view's goroutine may be waiting on, so it hands over and never blocks.
func (v *view) extensionDisabled(name string, err error) {
	v.extWG.Add(1)
	go func() {
		defer v.extWG.Done()
		if v.o.OnExtensionDisabled != nil {
			v.o.OnExtensionDisabled(name, err)
		}
		why := "it broke its budgets"
		switch {
		case errors.Is(err, lua.ErrTimeBudget):
			why = "it ran too long"
		case errors.Is(err, lua.ErrMemoryBudget):
			why = "it used too much memory"
		}
		select {
		case v.later <- func(v *view) { v.setNotice("extension " + name + " disabled: " + why) }:
		case <-v.ctx.Done():
		}
	}()
}

// showFront opens the pane of the member in front and gives it the keyboard.
func (v *view) showFront() error {
	in, ok := v.members[v.front]
	if !ok {
		return nil
	}
	p, err := v.paneFor(in.ID, v.front)
	if err != nil {
		return err
	}
	if !running(in) {
		return nil
	}
	if err := p.attach(v.ctx, v.label, v.notes); err != nil {
		return err
	}
	if v.o.ReadOnly {
		return nil
	}
	cols, rows := v.fitFor(v.front)
	err = p.acquire(v.ctx, v.label, v.o.Force, cols, rows, v.termColors())
	if e := api.AsError(err); e != nil && (e.Code == api.CodeBusy || e.Code == api.CodeRefused) && !v.o.refuseBusy {
		v.log.Debug("showing the session read-only", "err", err)
		return nil
	}
	return err
}

// fitFor returns the size the member's session should take, or zeros to leave it alone.
func (v *view) fitFor(member string) (int, int) {
	if v.o.NoResize {
		return 0, 0
	}
	v.mu.Lock()
	pl, placed := v.places[member]
	v.mu.Unlock()
	if placed && (pl.Resize == "keep" || pl.LastRows > 0) {
		return 0, 0
	}
	r := v.paneRect(member, pl, placed)
	return r.Cols, r.Rows
}

func (v *view) paneFor(id api.ID, member string) (*pane, error) {
	if p := v.panes[id]; p != nil {
		return p, nil
	}
	history := 0
	if v.o.launcher == nil && member == v.front && !v.sbStarted {
		history = v.o.History
	}
	p, err := openPane(v.ctx, v.svc.Session(id), member, history, v.log, v.o.ReconnectFor, v.wakeUp)
	if err != nil {
		return nil, err
	}
	// A switch during layout can open a pane after this frame refreshed the others.
	// Its first picture and mode must be available together, before extensions draw.
	p.refresh()
	v.panes[id] = p
	return p, nil
}

// loop runs until the view ends.
func (v *view) loop() (Result, error) {
	in, inErr, rest := v.con.input()
	resized := v.con.Resized()
	var calls chan func(*view)
	if v.o.launcher != nil {
		calls = v.o.launcher.calls
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	v.mu.Lock()
	v.lastFocus = focusState{front: v.frontShared, layer: v.focusLayer, box: v.boxKeys}
	v.mu.Unlock()
	if len(rest) > 0 {
		v.input(rest)
	}
	v.wakeUp()
	for v.result == nil {
		if err := v.frame(); err != nil {
			return Result{}, err
		}
		if v.result != nil {
			break
		}
		next := v.nextDeadline()
		timer.Reset(next)
		select {
		case <-v.ctx.Done():
			v.end(HowCanceled, "", nil)
		case b := <-in:
			v.input(b)
		case <-inErr:
			v.end(HowDetached, "", nil)
		case <-resized:
			if c, r, err := v.con.Size(); err == nil {
				v.setSize(c, r)
			}
		case <-v.wake:
		case n := <-v.notes:
			v.handleNote(n)
		case call := <-calls:
			call(v)
		case call := <-v.later:
			call(v)
		case <-timer.C:
		}
		v.tapExpired(time.Now())
		if v.result != nil {
			break
		}
		v.drain()
		v.tellFocus()
	}
	return *v.result, nil
}

// focusState is what has the view's keyboard: the member in front, an extension's layer, or a box.
type focusState struct {
	front string
	layer *surface
	box   bool
}

// tellFocus tells the extensions when what has the keyboard changed since they last heard.
func (v *view) tellFocus() {
	v.mu.Lock()
	now := focusState{front: v.frontShared, layer: v.focusLayer, box: v.boxKeys}
	v.mu.Unlock()
	if now == v.lastFocus {
		return
	}
	v.lastFocus = now
	for _, x := range v.exts {
		x.rt.FocusMoved()
	}
}

// drain handles what else waits, so a burst costs one frame.
func (v *view) drain() {
	for range 64 {
		select {
		case n := <-v.notes:
			v.handleNote(n)
		case <-v.wake:
		default:
			return
		}
	}
}

func (v *view) nextDeadline() time.Duration {
	now := time.Now()
	d := time.Hour
	if v.dec.pending() {
		d = min(d, max(v.dec.wait()-now.Sub(v.escAt), 0))
	}
	if !v.tapAt.IsZero() {
		d = min(d, max(DoubleTapWindow-now.Sub(v.tapAt), time.Millisecond))
	}
	v.mu.Lock()
	replaceDue := v.replaceDue
	v.mu.Unlock()
	for _, t := range []time.Time{v.noticeUntil, v.barUntil, v.gate.droppedUntil, v.typingUntil(now), v.unfoldNext,
		v.lineNext, v.ov.deadline(), replaceDue} {
		if t.After(now) {
			d = min(d, t.Sub(now))
		}
	}
	for _, t := range []time.Time{v.boxes.deadline(), v.gate.deadline(), v.animationNext} {
		if !t.IsZero() {
			d = min(d, max(t.Sub(now), time.Millisecond))
		}
	}
	return d
}

func (v *view) setSize(cols, rows int) {
	cols, rows = max(cols, 1), max(rows, 1)
	v.cols, v.rows = cols, rows
	if v.comp == nil {
		v.areaShared = compose.Rect{Cols: cols, Rows: rows}
		v.comp = compose.New(cols, rows)
		v.scr = compose.NewScreen(cols, rows)
		v.scr.NoLinks = v.o.Withhold&PassLinks != 0
		v.scr.SetCaps(v.caps)
		v.comp.Add(v.barLayer)
		v.comp.Add(v.lineLayer)
		v.comp.Add(v.menuLayer)
		v.comp.Add(v.cardLayer)
		v.comp.Add(v.dropLayer)
	} else {
		v.comp.Resize(cols, rows)
		v.scr.Resize(cols, rows)
	}
	v.mu.Lock()
	v.winCols, v.winRows = cols, rows
	v.layoutDirty = true
	for _, s := range v.surfaces {
		s.dirty = true
	}
	v.mu.Unlock()
	v.boxes.reopen()
}

// end records how the view ended; the first end counts.
func (v *view) end(how How, id api.ID, exit *api.Exit) {
	if v.result != nil {
		return
	}
	r := Result{How: how, Exit: exit}
	if id == "" {
		id = v.members[v.front].ID
	}
	r.Session = id
	for _, in := range v.members {
		if in.ID == id {
			r.Number, r.Name = in.Number, in.Name
		}
	}
	switch how {
	case HowDetached, HowSwitch:
	case HowExited, HowEnded:
		r.Code = exitCode(exit)
	case HowLost:
		r.Code = 4
	default:
		r.Code = 1
	}
	v.result = &r
}

// finish releases everything once the loop ended: stops the sessions with Stop, closes the panes, the events
// stream, and the extensions.
func (v *view) finish(res Result) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if v.o.Stop && (res.How == HowDetached || res.How == HowCanceled) {
		for _, in := range v.members {
			if running(in) {
				if err := v.svc.Session(in.ID).Stop(ctx, api.StopOptions{}); err != nil {
					v.log.Debug("stopping a session failed", "session", in.ID, "err", err)
				}
			}
		}
	}
	for _, p := range v.panes {
		p.release(ctx)
	}
	v.closeAll()
}

func (v *view) closeAll() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v.cancel()
	for _, n := range v.native {
		if n.cb.Close != nil {
			n.cb.Close()
		}
	}
	for id, p := range v.panes {
		p.close(ctx)
		delete(v.panes, id)
	}
	for _, b := range v.boxes.list {
		if b.pane != nil {
			b.pane.close(ctx)
		}
	}
	if v.othersES != nil {
		_ = v.othersES.Close(ctx)
	}
	if v.events != nil {
		_ = v.events.Close(ctx)
	}
	v.extWG.Wait()
}

// paneLost handles a pane whose attach could not be opened again. Only the session in front lost for good (an
// in-process server shut down, or the attempts gave up) ends the view; a box is dropped, and a member, the one in
// front included, is handled as removed (in a single session's view that ends the view as removed).
func (v *view) paneLost(p *pane, err error) {
	if i := slices.IndexFunc(v.boxes.list, func(x *clientBox) bool { return x.pane == p }); i >= 0 {
		x := v.boxes.list[i]
		v.boxRefused(x.id, api.SessionInfo{Name: x.title}, err, time.Now())
		v.boxes.remove(x.id, time.Now())
		p.close(v.ctx)
		v.syncBoxKeys()
		return
	}
	if p == v.frontPane() && (reopen.Final(err) || refusedAccess(err)) {
		// Lost for good, or the server refuses this client now (its credential stopped counting): either way the
		// session is still there, so the view does not say it was removed.
		if v.result == nil {
			v.end(HowUnreachable, p.id, nil)
			v.result.Err = err
		}
		return
	}
	v.handleNote(note{frame: api.Gone{ID: p.id, Reason: api.GoneRemoved}})
}

// Pauses before the view tries again to show a box it could not follow, the second after a refusal of access.
const (
	boxRetryPause   = 5 * time.Second
	boxRefusedPause = time.Minute
)

// boxRefused keeps the view from following a box again at once, on every news of the session underneath, after
// following it failed; a refusal of access says so once.
func (v *view) boxRefused(id api.ID, in api.SessionInfo, err error, now time.Time) {
	if v.boxRetry == nil {
		v.boxRetry = map[api.ID]time.Time{}
	}
	if !refusedAccess(err) {
		v.boxRetry[id] = now.Add(boxRetryPause)
		return
	}
	if _, told := v.boxRetry[id]; !told {
		title := in.Name
		if in.Over != nil && in.Over.Under != nil && in.Over.Under.Title != "" {
			title = in.Over.Under.Title
		}
		if title == "" {
			title = "a box"
		}
		v.setNotice(title + " cannot be shown: " + errText(err))
	}
	v.boxRetry[id] = now.Add(boxRefusedPause)
}

// refusedAccess reports an error that says the server no longer lets this client see a session.
func refusedAccess(err error) bool {
	e := api.AsError(err)
	return e != nil && (e.Code == api.CodeForbidden || e.Code == api.CodeUnauthorized)
}

// handleNote takes a frame from the events stream or a pane's attach.
func (v *view) handleNote(n note) {
	switch f := n.frame.(type) {
	case paneLost:
		v.paneLost(n.pane, f.err)
	case api.Resync:
		// The events stream starts over with a snapshot (it opened again after the manager went away and the
		// server no longer had its cursor): members the snapshot leaves out are gone.
		v.resynced = map[api.ID]bool{}
	case api.Synced:
		if seen := v.resynced; seen != nil {
			v.resynced = nil
			for _, in := range v.members {
				if !seen[in.ID] {
					v.handleNote(note{frame: api.Gone{ID: in.ID, Reason: api.GoneRemoved}})
				}
			}
		}
	case api.Upsert:
		if v.resynced != nil {
			v.resynced[f.ID] = true
		}
		v.upsert(f)
	case api.Gone:
		for m, in := range v.members {
			if in.ID == f.ID {
				delete(v.members, m)
				v.mu.Lock()
				delete(v.memberIDs, m)
				v.mu.Unlock()
				if p := v.panes[f.ID]; p != nil {
					p.close(v.ctx)
					delete(v.panes, f.ID)
				}
				if m == v.front {
					next := v.pickFront("")
					if v.o.Group == "" || next == "" && v.o.KeepEnded && v.endWith == "" {
						v.end(HowRemoved, f.ID, nil)
						return
					}
					v.switchFront(next)
				}
			}
		}
		if v.endWith == f.ID {
			v.end(HowRemoved, f.ID, nil)
		}
	case api.Writer:
		v.wakeUp()
	case nil:
		// A pane has what its program sent for the terminal; the frame writes it.
	case api.Exited:
		if n.pane != nil {
			v.sessionEnded(n.pane.id, &f.Exit)
		}
	case api.End:
		if n.pane != nil && f.Reason == api.EndRemoved {
			v.wakeUp()
		}
		if n.pane != nil && f.Reason == api.EndExited {
			v.reshowFront()
		}
	}
}

// upsert takes a session's change from the events stream.
func (v *view) upsert(f api.Upsert) {
	m := f.Session.Member
	if v.o.Group == "" {
		m = ""
	}
	in, known := v.members[m]
	if !known && v.o.Group == "" {
		return
	}
	mergeInfo(&in, f.Session)
	in.ID = f.ID
	v.members[m] = in
	if !known {
		v.mu.Lock()
		v.memberIDs[m] = f.ID
		v.layoutDirty = true
		v.mu.Unlock()
		if v.front == "" {
			v.switchFront(v.pickFront(v.o.Front))
		}
	}
	if !running(in) && in.Process != nil {
		v.sessionEnded(f.ID, in.Process.Exit)
	}
	if m == v.front {
		v.reshowFront()
	}
	if m == v.front {
		v.syncBoxes(in)
	}
}

// mergeInfo copies the sections an upsert carries over the view's copy.
func mergeInfo(dst *api.SessionInfo, src api.SessionInfo) {
	dst.ID, dst.Number, dst.Name, dst.Group, dst.Member = src.ID, src.Number, src.Name, src.Group, src.Member
	if src.Process != nil {
		dst.Process = src.Process
	}
	if src.Terminal != nil {
		dst.Terminal = src.Terminal
	}
	if src.Over != nil {
		dst.Over = src.Over
	}
	if src.Clients != nil {
		dst.Clients = src.Clients
	}
	if src.Attention != nil {
		dst.Attention = src.Attention
	}
	if src.Activity != nil {
		dst.Activity = src.Activity
	}
}

// sessionEnded acts on the end of a session the view shows or ends with.
func (v *view) sessionEnded(id api.ID, exit *api.Exit) {
	if v.boxes.get(id) != nil {
		return
	}
	if id == v.endWith {
		v.end(HowEnded, id, exit)
		return
	}
	if v.members[v.front].ID != id {
		return
	}
	how := HowExited
	if exit != nil && exit.EndedBy == api.EndedByLost {
		how = HowLost
	}
	if v.o.Group == "" {
		v.end(how, id, exit)
		return
	}
	if v.o.KeepEnded {
		return
	}
	if next := v.pickFront(""); next != "" && next != v.front {
		v.switchFront(next)
		return
	}
	if v.endWith == "" {
		v.end(how, id, exit)
	}
}

// reshowFront attaches again, once, to the member in front when it runs while its pane's attach ended with an
// earlier program: it was started again. The upsert that says it runs and the end of the old attach may come in
// either order, so both ask.
func (v *view) reshowFront() {
	in := v.members[v.front]
	p := v.panes[in.ID]
	if p == nil || !running(in) || !p.takeExited() {
		return
	}
	if err := v.showFront(); err != nil {
		v.log.Warn("showing a member failed", "member", v.front, "err", err)
	}
}

// switchFront moves the keyboard to another member.
func (v *view) switchFront(member string) {
	if member == v.front || member == "" && len(v.members) > 0 {
		return
	}
	moved := v.front != "" && v.o.launcher == nil
	if old := v.members[v.front]; old.ID != "" {
		if p := v.panes[old.ID]; p != nil {
			if p.info.Terminal.Modes.FocusEvents {
				p.send(v.ctx, []byte("\x1b[O"))
			}
			p.release(v.ctx)
		}
	}
	if moved {
		v.gate.move(time.Since(v.personAt) < personWindow, false, false, time.Now())
		v.glideFrom(v.front)
	}
	if v.prod(v.members[member]) && v.o.launcher == nil {
		v.gate.hold(prodHold, time.Now())
	}
	v.front = member
	v.mu.Lock()
	v.frontShared = member
	v.layoutDirty = true
	v.mu.Unlock()
	for _, b := range v.boxes.list {
		if b.pane != nil {
			b.pane.close(v.ctx)
		}
	}
	v.boxes = boxSet{}
	if err := v.showFront(); err != nil {
		v.log.Warn("showing a member failed", "member", member, "err", err)
	}
	if p := v.frontPane(); moved && p != nil && p.info.Terminal.Modes.FocusEvents {
		p.send(v.ctx, []byte("\x1b[I"))
	}
	v.syncBoxes(v.members[member])
}

// syncBoxes brings the boxes the view knows to the over section of the session in front.
func (v *view) syncBoxes(in api.SessionInfo) {
	var ids []api.ID
	if in.Over != nil {
		ids = in.Over.Boxes
	}
	now := time.Now()
	for _, b := range slices.Clone(v.boxes.list) {
		if !slices.Contains(ids, b.id) {
			v.boxes.remove(b.id, now)
			if b.pane != nil {
				b.pane.close(v.ctx)
			}
			v.wakeUp()
		}
	}
	for _, id := range ids {
		if v.boxes.get(id) != nil || now.Before(v.boxRetry[id]) {
			continue
		}
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		bin, err := v.svc.Session(id).Status(ctx)
		cancel()
		if err != nil || bin.Over == nil || bin.Over.Under == nil || !running(bin) {
			continue
		}
		p, err := openPane(v.ctx, v.svc.Session(id), "", 0, v.log, v.o.ReconnectFor, v.wakeUp)
		if err != nil {
			v.log.Debug("following a box failed", "box", id, "err", err)
			v.boxRefused(id, bin, err, now)
			continue
		}
		u := bin.Over.Under
		title := u.Title
		if title == "" {
			title = bin.Name
		}
		if title == "" {
			title = "#" + strconv.Itoa(bin.Number)
		}
		x := &clientBox{id: id, title: title, grab: u.Grab, backdrop: u.Backdrop, pane: p}
		x.elsewhere = bin.Clients != nil && bin.Clients.Writer != nil
		v.boxes.add(x)
		if x.grab == api.GrabPause && v.prod(in) {
			// Over production a box waits to be opened rather than taking the keyboard when typing pauses (the
			// default grab); only one that asks for the keyboard at once (grab now) takes it.
			x.phase = phaseAside
		}
		if !x.takesKeys() {
			v.showBox(x)
		}
		if v.o.Withhold&PassBell == 0 {
			v.pending = append(v.pending, '\a')
		}
	}
}

// showBox attaches to a box as a viewer, which marks it shown.
func (v *view) showBox(x *clientBox) {
	if x.shown {
		return
	}
	x.shown = true
	if err := x.pane.attach(v.ctx, v.label, v.notes); err != nil {
		v.log.Debug("showing a box failed", "box", x.id, "err", err)
		if refusedAccess(err) {
			v.boxRefused(x.id, api.SessionInfo{Name: x.title}, err, time.Now())
			v.boxes.remove(x.id, time.Now())
			x.pane.close(v.ctx)
			v.syncBoxKeys()
		}
	}
}

// boxAside gives back the writer role of a box set aside, so another client may type into it, and forgets its
// backdrop, which is taken again when it opens.
func (v *view) boxAside(x *clientBox) {
	x.frozen = nil
	if x.writer {
		x.writer = false
		x.pane.release(v.ctx)
	}
}

// boxKeys gives the open box the keyboard once it has it: the view takes its writer role, which marks it held.
func (v *view) boxKeysNow(x *clientBox) {
	if x.writer || v.o.ReadOnly {
		return
	}
	cols, rows := 0, 0
	if !v.o.NoResize {
		bc, br := x.pane.size()
		maxC, maxR := max(v.area.Cols-4, 1), max(v.area.Rows-4, 1)
		if bc > maxC || br > maxR {
			cols, rows = min(bc, maxC), min(br, maxR)
		}
	}
	if err := x.pane.acquire(v.ctx, v.label, false, cols, rows, v.termColors()); err != nil {
		// Another client holds the box's writer role; the next frame asks again.
		v.log.Debug("taking a box's keyboard failed", "box", x.id, "err", err)
		return
	}
	x.writer = true
}

// input decodes the person's bytes and acts on each event.
func (v *view) input(b []byte) {
	now := time.Now()
	evs := v.dec.feed(b)
	if v.dec.pending() {
		v.escAt = now
	}
	for _, ev := range evs {
		v.handle(ev, now)
		if v.result != nil {
			return
		}
	}
}

// handle acts on one event of the person's input.
func (v *view) handle(ev event, now time.Time) {
	if ev.kind == evReply {
		v.learnCaps(ev.raw)
		return
	}
	if l := v.o.launcher; l != nil {
		if v.pal.pick != nil {
			v.palKey(ev, now)
			return
		}
		l.handle(v, ev)
		return
	}
	if ev.kind == evReport {
		v.motion.noteReport(now)
		if v.gate.report(ev.row, ev.col, now) || v.boxes.report(ev.row, ev.col, now) {
			v.wakeUp()
		}
		return
	}
	if ev.kind == evKey && !ev.release || ev.kind == evMouse && !ev.mouse.motion && !ev.mouse.release {
		v.personAt = now
	}
	if ev.kind == evKey && ev.release && v.ownRelease[ev.key] {
		// The release of a key the view took itself.
		delete(v.ownRelease, ev.key)
		return
	}
	if ev.kind == evKey && ev.release && ev.alt != "" && v.ownRelease[ev.alt] {
		delete(v.ownRelease, ev.alt)
		return
	}
	if v.menu != menuClosed {
		if ev.kind == evKey {
			v.ownRelease[ev.key] = true
		}
		v.menuKey(ev, now)
		return
	}
	if v.ov.open {
		if ev.kind == evKey {
			v.ownRelease[ev.key] = true
		}
		v.ovKey(ev, now)
		return
	}
	if v.copy.on {
		if ev.kind == evKey {
			v.ownRelease[ev.key] = true
		}
		v.copyKey(ev)
		return
	}
	if v.overlay != overlayNone {
		if ev.kind == evKey {
			v.ownRelease[ev.key] = true
		}
		v.overlayKey(ev)
		return
	}
	if ev.kind == evKey && ev.key == v.detach {
		v.ownRelease[ev.key] = true
		v.detachRaw = ev.raw
		v.pressDetach(now)
		return
	}
	if !v.tapAt.IsZero() && (ev.kind == evKey && !ev.release || ev.kind == evPaste) {
		// The person goes on typing after a single press: the press meant to detach.
		v.tapAt = time.Time{}
		v.detachNow()
		if v.result != nil {
			return
		}
	}
	if open := v.boxes.open; ev.kind == evKey && !ev.release && ev.key == "Esc" && !v.o.KeepBoxOnEsc && v.boxes.escape(now) {
		v.ownRelease[ev.key] = true
		if open != nil && open.phase == phaseAside {
			v.boxAside(open)
		}
		v.syncBoxKeys()
		return
	}
	// A callback can change focus halfway through a single read. Gate the next event before
	// it can reach a different recipient, even if the new picture has yet to be drawn.
	v.mu.Lock()
	focus := v.focusLayer
	v.mu.Unlock()
	v.syncLayerFocus(focus, now)
	if ev.kind == evKey && ev.release {
		// Releases follow their press without counting as typing: to the box that has the keys and got keys, else
		// to the session in front when nothing else has them.
		x := v.boxes.open
		switch {
		case x != nil && x.phase == phaseKeys && x.keyed:
			v.sendTo(x.pane, ev)
		case x == nil && focus == nil && !v.gate.drops(ev, now):
			if p := v.frontPane(); p != nil {
				v.sendTo(p, ev)
			}
		}
		return
	}
	var r keyRoute
	switch ev.kind {
	case evKey, evPaste:
		r = v.boxes.route(now)
	default:
		r = v.boxes.quietRoute(now)
	}
	switch r {
	case routeDrop:
		return
	case routeBox:
		if x := v.boxes.open; x != nil {
			v.sendTo(x.pane, ev)
		}
		return
	}
	if v.gate.drops(ev, now) {
		v.wakeUp()
		return
	}
	if ev.kind == evMouse {
		v.mouseEvent(ev)
		return
	}
	if focus != nil {
		var err error
		switch {
		case ev.kind == evKey && ev.release:
		case ev.kind == evKey && ev.key != "":
			_, err = focus.ext.rt.Key(v.ctx, ev.key, focus.id)
		case ev.kind == evKey && ev.alt != "":
			_, err = focus.ext.rt.Key(v.ctx, ev.alt, focus.id)
		case ev.kind == evPaste:
			_, err = focus.ext.rt.Paste(v.ctx, ev.paste, focus.id)
		}
		if err != nil {
			v.log.Debug("an extension's key action failed", "err", err)
		}
		return
	}
	if name := ev.key; ev.kind == evKey && !ev.release && (windowKey(name) || ev.alt != "") {
		if !windowKey(name) {
			name = ev.alt
		}
		for _, x := range v.exts {
			if x.local {
				continue // the view's own built-ins bind no window keys; a key never waits on them
			}
			handled, err := x.rt.Key(v.ctx, name, 0)
			if err != nil {
				v.log.Debug("an extension's key action failed", "err", err)
			}
			if handled {
				v.ownRelease[name] = true
				return
			}
		}
	}
	if p := v.frontPane(); p != nil {
		v.sendTo(p, ev)
	}
}

// windowKey reports whether extensions may bind a key for the whole window: function keys and Ctrl chords. Alt
// chords, which have no view name, are bound by their event's alt name.
func windowKey(k string) bool {
	if strings.HasPrefix(k, "Ctrl-") {
		return true
	}
	if len(k) >= 2 && k[0] == 'F' {
		_, err := strconv.Atoi(k[1:])
		return err == nil
	}
	return false
}

func (v *view) frontPane() *pane {
	in, ok := v.members[v.front]
	if !ok {
		return nil
	}
	return v.panes[in.ID]
}

// sendTo passes a key, paste, or focus report to a session as its writer.
func (v *view) sendTo(p *pane, ev event) {
	switch ev.kind {
	case evKey:
		p.send(v.ctx, ev.raw)
	case evPaste:
		text := []byte(ev.paste)
		if p.info.Terminal.Modes.BracketedPaste {
			text = append(append([]byte(pasteStart), text...), pasteEnd...)
		}
		p.send(v.ctx, text)
	case evFocus:
		if p.info.Terminal.Modes.FocusEvents {
			p.send(v.ctx, ev.raw)
		}
	}
}

// pressDetach handles the detach key: boxes first, then an extension's modal layer, then the menu or detaching.
func (v *view) pressDetach(now time.Time) {
	if v.pressBoxes(now) {
		return
	}
	if v.dismissModal() {
		return
	}
	if v.o.NoMenu {
		if v.o.TapToSend {
			if !v.tapAt.IsZero() && now.Sub(v.tapAt) >= DoubleTapWindow {
				// The window passed before the view got to it: the first press detaches.
				v.tapAt = time.Time{}
				v.detachNow()
				return
			}
			if !v.tapAt.IsZero() {
				v.tapAt = time.Time{}
				if p := v.frontPane(); p != nil {
					p.send(v.ctx, v.detachRaw)
				}
				return
			}
			v.tapAt = now
			return
		}
		v.detachNow()
		return
	}
	v.openMenu()
}

// detachNow ends the view as detached, unless NoDetach keeps a writer attached.
func (v *view) detachNow() {
	if p := v.frontPane(); v.o.NoDetach && p != nil && p.isWriter() {
		return
	}
	v.end(HowDetached, "", nil)
}

// tapExpired detaches once the window for a second press of the detach key has passed without one.
func (v *view) tapExpired(now time.Time) {
	if !v.tapAt.IsZero() && now.Sub(v.tapAt) >= DoubleTapWindow {
		v.tapAt = time.Time{}
		v.detachNow()
	}
}

// pressBoxes lets the boxes take the detach key; it reports whether they did.
func (v *view) pressBoxes(now time.Time) bool {
	open := v.boxes.open
	a := v.boxes.press(now)
	if a == pressNone {
		return false
	}
	if a == pressAside && open != nil {
		v.boxAside(open)
	}
	v.syncBoxKeys()
	return true
}

// syncBoxKeys tells the extensions' side whether a box has the keyboard.
func (v *view) syncBoxKeys() {
	v.mu.Lock()
	v.boxKeys = v.boxes.keyboard()
	v.mu.Unlock()
	v.wakeUp()
}

// mouseEvent routes a mouse report: a click on an extension's text runs its action; reports over a session go to
// it when its program asked for them.
func (v *view) mouseEvent(ev event) {
	m := ev.mouse
	h, ok := v.comp.HitTest(m.x, m.y)
	if !ok {
		return
	}
	v.mu.Lock()
	var surf *surface
	for _, s := range v.surfaces {
		if s.layer == h.Layer {
			surf = s
		}
	}
	var spans []spanRect
	if surf != nil {
		spans = surf.spans
	}
	v.mu.Unlock()
	if surf == nil && !m.release && !m.motion && m.button == 0 && v.focusClick(h.Layer) {
		return
	}
	if surf != nil {
		if !m.release && !m.motion && m.button == 0 {
			if id := spanAt(spans, h.X, h.Y); id > 0 {
				if err := surf.ext.rt.Click(v.ctx, surf.id, id, h.Y+1, h.X+1); err != nil {
					v.log.Debug("an extension's click action failed", "err", err)
				}
			}
		}
		return
	}
	for _, p := range v.panes {
		if p.layer != h.Layer || p.mirror || p.info.Terminal.Modes.Mouse == "" || !p.isWriter() {
			continue
		}
		step := mouseStep(m, h.X+1, h.Y+1)
		id := p.id
		go func() {
			ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
			defer cancel()
			if _, err := v.svc.Session(id).Input(ctx, api.Batch{Steps: []api.Step{{Mouse: &step}}}); err != nil {
				v.log.Debug("passing a mouse report failed", "err", err)
			}
		}()
	}
}

func mouseStep(m mouseEvent, x, y int) api.MouseStep {
	s := api.MouseStep{X: x, Y: y, Action: api.MousePress}
	switch {
	case m.wheel():
		s.Button = []api.MouseButton{api.MouseWheelUp, api.MouseWheelDown, api.MouseWheelLeft, api.MouseWheelRight}[min(m.button-64, 3)]
	case m.button == 3:
		s.Button = api.MouseNone
	case m.button >= 128:
		s.Button = api.MouseButton8
		if m.button > 128 {
			s.Button = api.MouseButton9
		}
	default:
		s.Button = []api.MouseButton{api.MouseLeft, api.MouseMiddle, api.MouseRight}[m.button]
	}
	switch {
	case m.release:
		s.Action = api.MouseRelease
	case m.motion:
		s.Action = api.MouseMotion
	}
	for _, mod := range []struct {
		on bool
		m  api.Modifier
	}{{m.shift, api.ModShift}, {m.alt, api.ModAlt}, {m.ctrl, api.ModCtrl}} {
		if mod.on {
			s.Mods = append(s.Mods, mod.m)
		}
	}
	return s
}
