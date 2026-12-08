package lua

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp/api"
)

// Runtime runs one extension. Create it with New, then call Run, which runs every Lua callback on its goroutine
// until the context ends or the extension is disabled. The methods that deliver input and ask for drawing are safe
// to call from any goroutine while Run runs.
type Runtime struct {
	cfg    Config
	budget Budget
	log    *slog.Logger
	clock  Clock
	start  time.Time

	jobs    chan func()
	stopped chan struct{}
	started atomic.Bool
	focus   atomic.Bool // a focus event is queued
	// areaQueued: an area event is queued.
	areaQueued atomic.Bool

	paletteMu sync.Mutex
	palette   []PaletteAction // the actions with a palette label, for the view's goroutine

	// Everything below is owned by the goroutine running Run.
	ctx        context.Context
	r          *rt.Runtime
	main       *rt.Thread
	api        *rt.Table
	cur        *callback
	deferred   []func()
	drawing    bool // a draw function runs: what it does needs no redraw
	suspended  map[*callback]struct{}
	violations []time.Time
	disabled   *Error
	lastCheck  time.Time

	modules map[string]*rt.Closure
	loaded  map[string]rt.Value
	loading map[string]bool

	nextID   int
	handlers map[string][]*handler
	actions  map[string]*action
	order    []string
	bindings map[string]string
	timers   map[int]*timer
	surfaces map[int]*surface
	spans    map[int][]span
	boxFrame rt.Value

	members  *memberCache
	topics   *topicLink
	state    *rt.Table
	stateRaw string
	stateBad bool
	launcher *launcherState

	arrayMeta  *rt.Table
	sealKey    rt.Value
	origKey    rt.Value
	forwarders map[string]rt.Value
	coroutines map[*rt.Thread]struct{}
	disabledAt atomic.Pointer[Error]
	watch      atomic.Pointer[watchEntry]
	abandoned  chan struct{}
}

// callback is one run of Lua code on its own coroutine: an event handler, a timer, an action, a draw, or the main
// chunk. Its budget spans every segment it runs between waits.
type callback struct {
	what   string
	fn     rt.Callable
	thread *rt.Thread
	// sync callbacks (drawing) never suspend: calls that wait for a server block within the budget instead.
	sync  bool
	spent rt.RuntimeResources // CPU and memory; the time is wall
	// wall is the wall time of the callback's finished segments, and began when the running one started. golua's
	// clock reads the wall time only every so many VM ticks, so it may miss or (after a blocking Go call) catch up on
	// time; the runtime measures each segment itself and charges it once.
	wall   time.Duration
	began  time.Time
	work   func(ctx context.Context) func() []rt.Value
	resume func() []rt.Value
	done   func(out []rt.Value, err error)
}

// New prepares an extension: it checks the config, builds the sandbox, and compiles the main module. Lua code runs
// only once Run is called.
func New(cfg Config) (*Runtime, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	x := &Runtime{
		cfg:        cfg,
		budget:     cfg.Budget.withDefaults(),
		log:        cfg.Logger,
		clock:      cfg.Clock,
		jobs:       make(chan func(), 64),
		stopped:    make(chan struct{}),
		abandoned:  make(chan struct{}),
		suspended:  map[*callback]struct{}{},
		modules:    map[string]*rt.Closure{},
		loaded:     map[string]rt.Value{},
		loading:    map[string]bool{},
		handlers:   map[string][]*handler{},
		actions:    map[string]*action{},
		bindings:   map[string]string{},
		timers:     map[int]*timer{},
		surfaces:   map[int]*surface{},
		spans:      map[int][]span{},
		coroutines: map[*rt.Thread]struct{}{},
	}
	if x.log == nil {
		x.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	x.log = x.log.With("extension", cfg.Name)
	if x.clock == nil {
		x.clock = realClock{}
	}
	if x.cfg.IdleAfter <= 0 {
		x.cfg.IdleAfter = 5 * time.Second
	}
	x.start = x.clock.Now()
	x.r = rt.New(io.Discard)
	x.r.SetWarner(warner{x})
	x.main = x.r.MainThread()
	x.members = newMemberCache(x)
	x.openLibs()
	x.openAPI()
	// Modules compile here, outside any budget: compiling a large module takes longer than one callback may run.
	for _, m := range cfg.Modules {
		name := moduleName(m.Name)
		clo, err := x.r.CompileAndLoadLuaChunk(name, []byte(m.Source), rt.TableValue(x.r.GlobalEnv()))
		if err != nil {
			return nil, &Error{Extension: cfg.Name, Callback: "compile " + name, Kind: ErrScript, Message: err.Error()}
		}
		x.modules[name] = clo
	}
	return x, nil
}

// logFailure logs a failed request of the runtime's own: a warning, unless the runtime is stopping, its session or
// group is gone, or its in-process server was shut down, which is no surprise.
func (x *Runtime) logFailure(what string, err error) {
	if x.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, api.CodeNoSession) ||
		errors.Is(err, api.CodeNoGroup) || errors.Is(err, api.CodeClosed) {
		x.log.Debug(what, "error", err)
		return
	}
	x.log.Warn(what, "error", err)
}

// Run runs the extension: it connects to the group's events and topics, runs the main module, and then runs
// callbacks as events, timers, and input arrive. It returns nil when ctx ends, an *Error with kind ErrDisabled when
// the extension was disabled, and an *Error with kind ErrScript when the main module failed.
func (x *Runtime) Run(ctx context.Context) error {
	if !x.started.CompareAndSwap(false, true) {
		return errors.New("extension runtime already ran")
	}
	ctx, cancel := context.WithCancel(ctx)
	x.ctx = ctx
	defer func() {
		cancel()
		x.shutdown()
		close(x.stopped)
	}()
	if ctx.Err() != nil {
		// The host gave up before the runtime started (a view that ended at once): nothing to connect to.
		return nil
	}
	x.loadState(ctx)
	x.members.connect(ctx)
	x.connectTopics(ctx)
	if x.cfg.Launcher != nil {
		x.followSessions(ctx)
	}
	var mainErr error
	x.invoke("main", rt.FunctionValue(x.goFn(x.runMain, "main", 0, false)), nil, false,
		func(_ []rt.Value, err error) { mainErr = err })
	go x.watchdog(ctx)
	for {
		select {
		case <-x.abandoned:
			x.disable(x.disabledAt.Load().Cause)
		default:
		}
		if x.disabled != nil {
			return x.disabled
		}
		if mainErr != nil {
			return mainErr
		}
		select {
		case <-ctx.Done():
			return nil
		case job := <-x.jobs:
			job()
		}
	}
}

func (x *Runtime) runMain(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name := moduleName(x.cfg.Modules[0].Name)
	v, err := x.require(t, name)
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(x.r, v), nil
}

// shutdown stops what the extension started; the Lua state is dropped with the Runtime.
func (x *Runtime) shutdown() {
	for id, tm := range x.timers {
		tm.t.Stop()
		delete(x.timers, id)
	}
	for cb := range x.suspended {
		x.closeThread(cb)
		delete(x.suspended, cb)
	}
	x.closeSurfaces()
	x.saveState()
}

// do runs f on the runtime's goroutine and waits for it. Once f has started, do waits for it to finish even if ctx
// ends, because f may be using the caller's values (a canvas).
func (x *Runtime) do(ctx context.Context, f func()) error {
	var state atomic.Int32 // 0 queued, 1 running, 2 abandoned
	done := make(chan struct{})
	job := func() {
		if state.CompareAndSwap(0, 1) {
			f()
		}
		close(done)
	}
	select {
	case x.jobs <- job:
	case <-ctx.Done():
		return ctx.Err()
	case <-x.stopped:
		return ErrClosed
	case <-x.abandoned:
		return x.Err()
	}
	select {
	case <-done:
		return nil
	case <-x.stopped:
		return ErrClosed
	case <-x.abandoned:
		return x.Err()
	case <-ctx.Done():
		if state.CompareAndSwap(0, 2) {
			return ctx.Err()
		}
		select {
		case <-done:
		case <-x.abandoned:
			return x.Err()
		}
		return nil
	}
}

// post queues f to run on the runtime's goroutine; it reports false once the runtime has stopped.
func (x *Runtime) post(f func()) bool {
	select {
	case x.jobs <- f:
		return true
	case <-x.stopped:
		return false
	case <-x.abandoned:
		return false
	}
}

// watchEntry is the callback the watchdog watches: what runs and since when.
type watchEntry struct {
	what  string
	since time.Time
}

// watchdog abandons the extension when one callback is stuck for Budget.Stuck. The budgets stop Lua code; a
// callback stuck where they cannot reach, in a host call such as a UI method or the authorizer, keeps the runtime's
// goroutine. Abandoning makes every host call return the error at once, so the view stays usable; the stuck
// goroutine finishes on its own, and Run then returns.
func (x *Runtime) watchdog(ctx context.Context) {
	tick := time.NewTicker(max(x.budget.Stuck/20, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-x.stopped:
			return
		case <-tick.C:
		}
		w := x.watch.Load()
		if w == nil || time.Since(w.since) < x.budget.Stuck {
			continue
		}
		cause := &Error{Extension: x.cfg.Name, Callback: w.what, Kind: ErrTimeBudget,
			Message: fmt.Sprintf("stuck in one callback for %v", x.budget.Stuck)}
		e := &Error{Extension: x.cfg.Name, Callback: "extension", Kind: ErrDisabled, Cause: cause}
		x.disabledAt.Store(e)
		close(x.abandoned)
		x.log.Error("extension abandoned", "error", cause)
		if x.cfg.OnDisable != nil {
			x.cfg.OnDisable(e)
		}
		return
	}
}

// invoke runs fn(args...) as a callback on a fresh coroutine. Called while another callback runs (layer:close
// calling on_close), it runs after that callback instead, because coroutines resume from the top level only.
func (x *Runtime) invoke(what string, fn rt.Value, args []rt.Value, sync bool, done func([]rt.Value, error)) {
	if done == nil {
		done = func([]rt.Value, error) {}
	}
	if x.cur != nil {
		x.deferred = append(x.deferred, func() { x.invoke(what, fn, args, sync, done) })
		return
	}
	if x.disabled != nil {
		done(nil, x.disabled)
		return
	}
	f, ok := fn.TryCallable()
	if !ok {
		done(nil, &Error{Extension: x.cfg.Name, Callback: what, Kind: ErrScript, Message: "not a function"})
		return
	}
	x.step(&callback{what: what, fn: f, sync: sync, done: done}, args)
	x.after()
}

// step runs a callback until it ends, fails, or waits for a server.
//
// golua counts memory per context and refuses to release more than the context took, while a coroutine's frames
// and goroutine are released in whichever segment they end. Each segment therefore starts by taking what the
// callback holds from earlier segments, and the memory limit applies to that running total.
func (x *Runtime) step(cb *callback, args []rt.Value) {
	limits := x.remaining(cb)
	limits.Memory = x.budget.Memory
	var out []rt.Value
	x.cur = cb
	cb.began = time.Now()
	x.watch.Store(&watchEntry{what: cb.what, since: cb.began})
	defer x.watch.Store(nil)
	ctx, err := x.main.CallContext(rt.RuntimeContextDef{HardLimits: limits}, func() error {
		x.main.RequireMem(cb.spent.Memory)
		if cb.thread == nil {
			cb.thread = rt.NewThread(x.r)
			cb.thread.Start(cb.fn)
		}
		if cb.resume != nil {
			args = cb.resume()
			cb.resume = nil
		}
		var err error
		out, err = cb.thread.Resume(x.main, args)
		return err
	})
	x.cur = nil
	var used rt.RuntimeResources
	if ctx != nil {
		used = ctx.UsedResources()
	}
	cb.wall += time.Since(cb.began)
	cb.spent = rt.RuntimeResources{
		Cpu:    cb.spent.Cpu + used.Cpu,
		Memory: used.Memory,
	}
	if verr := x.budgetError(cb, err, used, limits); verr != nil {
		x.closeThread(cb)
		x.log.Warn("callback aborted", "callback", cb.what, "error", verr.Message)
		cb.done(nil, verr)
		x.violation(verr)
		return
	}
	if err != nil {
		e := &Error{Extension: x.cfg.Name, Callback: cb.what, Kind: ErrScript, Message: err.Error()}
		x.log.Warn("callback failed", "callback", cb.what, "error", e.Message)
		cb.done(nil, e)
		return
	}
	if cb.work != nil && cb.thread.Status() == rt.ThreadSuspended {
		work := cb.work
		cb.work = nil
		x.suspended[cb] = struct{}{}
		go func() {
			res := work(x.ctx)
			x.post(func() {
				if _, ok := x.suspended[cb]; !ok {
					return
				}
				delete(x.suspended, cb)
				if x.disabled != nil {
					return
				}
				cb.resume = res
				x.step(cb, nil)
				x.after()
			})
		}()
		return
	}
	if cb.thread.Status() != rt.ThreadDead {
		x.closeThread(cb)
		cb.done(nil, &Error{Extension: x.cfg.Name, Callback: cb.what, Kind: ErrScript,
			Message: "coroutine.yield outside a coroutine"})
		return
	}
	cb.done(out, nil)
}

// remaining is what is left of the budget for a callback's next segment.
func (x *Runtime) remaining(cb *callback) rt.RuntimeResources {
	left := func(total, spent uint64) uint64 {
		if spent >= total {
			return 1
		}
		return total - spent
	}
	return rt.RuntimeResources{
		Millis: left(uint64(x.budget.Time.Milliseconds()), uint64(cb.wall.Milliseconds())),
		Cpu:    left(x.budget.CPU, cb.spent.Cpu),
		Memory: left(x.budget.Memory, cb.spent.Memory),
	}
}

// budgetError reports a budget violation: the context ended the callback, or library code refused to allocate at
// the memory limit with an error the script could catch.
func (x *Runtime) budgetError(cb *callback, err error, used, limits rt.RuntimeResources) *Error {
	e := &Error{Extension: x.cfg.Name, Callback: cb.what}
	var term rt.ContextTerminationError
	switch {
	case errors.As(err, &term):
		e.Message = term.Error()
		if strings.HasPrefix(e.Message, "memory") {
			e.Kind = ErrMemoryBudget
		} else {
			e.Kind = ErrTimeBudget
		}
	case used.Memory >= limits.Memory-limits.Memory/100 && limits.Memory > 0:
		e.Kind = ErrMemoryBudget
		e.Message = fmt.Sprintf("allocated %d bytes of %d", cb.spent.Memory, x.budget.Memory)
	default:
		return nil
	}
	return e
}

// violation counts a budget violation and disables the extension after too many within the window.
func (x *Runtime) violation(e *Error) {
	now := x.clock.Now()
	keep := x.violations[:0]
	for _, t := range x.violations {
		if now.Sub(t) < x.budget.Window {
			keep = append(keep, t)
		}
	}
	x.violations = append(keep, now)
	if len(x.violations) >= x.budget.Violations {
		x.disable(e)
	}
}

// disable stops the extension for good: timers, waits, bands, and layers end, and Run returns the error.
func (x *Runtime) disable(cause error) {
	if x.disabled != nil {
		return
	}
	x.disabled = &Error{Extension: x.cfg.Name, Callback: "extension", Kind: ErrDisabled, Cause: cause}
	x.log.Error("extension disabled", "error", cause)
	for id, tm := range x.timers {
		tm.t.Stop()
		delete(x.timers, id)
	}
	for cb := range x.suspended {
		x.closeThread(cb)
		delete(x.suspended, cb)
	}
	x.deferred = nil
	x.closeSurfaces()
	if x.cfg.UI != nil {
		x.cfg.UI.CustomBoxFrames(false)
		x.cfg.UI.Redraw()
	}
	select {
	case <-x.abandoned:
		x.disabled = x.disabledAt.Load() // the watchdog reported it already
		return
	default:
	}
	x.disabledAt.Store(x.disabled)
	if x.cfg.OnDisable != nil {
		x.cfg.OnDisable(x.disabled)
	}
}

// closeThread ends a coroutine that will not be resumed, running its pending to-be-closed values under a small
// budget, so its goroutine exits.
func (x *Runtime) closeThread(cb *callback) {
	if cb.thread == nil || cb.thread.Status() != rt.ThreadSuspended {
		return
	}
	limits := rt.RuntimeResources{Millis: 10, Cpu: 1_000_000, Memory: x.budget.Memory}
	_, _ = x.main.CallContext(rt.RuntimeContextDef{HardLimits: limits}, func() error {
		x.main.RequireMem(cb.spent.Memory)
		_, err := cb.thread.Close(x.main)
		return err
	})
}

// after runs what callbacks deferred, then the checks that follow every callback.
func (x *Runtime) after() {
	if x.cur != nil {
		return
	}
	// A draw function changes nothing the view shows, but callbacks it deferred may.
	quiet := x.drawing
	for len(x.deferred) > 0 && x.disabled == nil {
		quiet = false
		f := x.deferred[0]
		x.deferred = x.deferred[1:]
		f()
	}
	if x.disabled != nil {
		return
	}
	x.checkRetained()
	x.saveState()
	if x.cfg.UI != nil && !quiet {
		x.cfg.UI.Redraw()
	}
}

// Err returns the error that disabled the extension, or nil.
func (x *Runtime) Err() error {
	if e := x.disabledAt.Load(); e != nil {
		return e
	}
	return nil
}

type warner struct{ x *Runtime }

func (w warner) Warn(msgs ...string) {
	w.x.log.Warn(clip(strings.Join(msgs, "")), "source", "lua")
}

func clip(s string) string {
	const max = 4 << 10
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
