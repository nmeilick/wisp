package lua

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext"
)

// eventNames are the events wisp.on accepts.
func eventNames() []string {
	return []string{
		"status", "ended", "idle", "active", "added", "removed", "box", // members
		"keyboard", "allow", "controller", "focus", "area", // the group and the view
		"push", "call", // topics
	}
}

const (
	maxHandlers = 256
	maxTimers   = 256
	maxActions  = 512
	minInterval = 16 * time.Millisecond
)

type handler struct {
	id    int
	event string
	topic string
	fn    rt.Value
}

type timer struct {
	fn    rt.Value
	every time.Duration
	t     Timer
}

type action struct {
	id      string
	desc    string
	palette string
	fn      rt.Value
}

// fire runs the handlers of an event, each in its own callback; topic selects push and call handlers.
func (x *Runtime) fire(event, topic string, args func() []rt.Value) {
	for _, h := range slices.Clone(x.handlers[event]) {
		if h.topic != "" && h.topic != topic {
			continue
		}
		x.invokeLazy("event "+event, h.fn, args, false, nil)
	}
}

// invokeLazy is invoke with arguments built inside the callback's budget.
func (x *Runtime) invokeLazy(what string, fn rt.Value, args func() []rt.Value, sync bool, done func([]rt.Value, error)) {
	if args == nil {
		x.invoke(what, fn, nil, sync, done)
		return
	}
	if x.cur != nil {
		x.deferred = append(x.deferred, func() { x.invokeLazy(what, fn, args, sync, done) })
		return
	}
	if done == nil {
		done = func([]rt.Value, error) {}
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
	x.step(&callback{what: what, fn: f, sync: sync, done: done, resume: args}, nil)
	x.after()
}

// luaOn is wisp.on(event, [topic,] fn): it registers a handler and returns a function that removes it.
func (x *Runtime) luaOn(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	event, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(eventNames(), event) {
		return nil, fmt.Errorf("unknown event %q (known: %s)", event, strings.Join(eventNames(), ", "))
	}
	topic := ""
	fnArg := 1
	if c.NArgs() > 2 {
		if topic, err = stringArg(c, 1); err != nil {
			return nil, err
		}
		if event != "push" && event != "call" {
			return nil, fmt.Errorf("only push and call handlers take a topic")
		}
		if err := api.CheckTopic(topic); err != nil {
			return nil, err
		}
		fnArg = 2
	}
	fn, err := c.CallableArg(fnArg)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, hs := range x.handlers {
		total += len(hs)
	}
	if total >= maxHandlers {
		return nil, fmt.Errorf("an extension has at most %d handlers", maxHandlers)
	}
	x.nextID++
	h := &handler{id: x.nextID, event: event, topic: topic, fn: rt.FunctionValue(fn)}
	x.handlers[event] = append(x.handlers[event], h)
	unsub := x.goFn(func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		x.handlers[event] = slices.DeleteFunc(x.handlers[event], func(o *handler) bool { return o == h })
		return c.Next(), nil
	}, "unsubscribe", 0, false)
	return c.PushingNext1(x.r, rt.FunctionValue(unsub)), nil
}

// luaTimer is wisp.after(ms, fn) and wisp.every(ms, fn); both return a function that cancels the timer.
func (x *Runtime) luaTimer(repeat bool) rt.GoFunctionFunc {
	return func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		ms, err := c.IntArg(0)
		if err != nil {
			return nil, err
		}
		fn, err := c.CallableArg(1)
		if err != nil {
			return nil, err
		}
		if len(x.timers) >= maxTimers {
			return nil, fmt.Errorf("an extension has at most %d timers", maxTimers)
		}
		d := max(time.Duration(ms)*time.Millisecond, minInterval)
		x.nextID++
		id := x.nextID
		tm := &timer{fn: rt.FunctionValue(fn)}
		if repeat {
			tm.every = d
		}
		x.timers[id] = tm
		x.arm(id, tm, d)
		cancel := x.goFn(func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
			if cur, ok := x.timers[id]; ok && cur == tm {
				tm.t.Stop()
				delete(x.timers, id)
			}
			return c.Next(), nil
		}, "cancel", 0, false)
		return c.PushingNext1(x.r, rt.FunctionValue(cancel)), nil
	}
}

func (x *Runtime) arm(id int, tm *timer, d time.Duration) {
	tm.t = x.clock.AfterFunc(d, func() {
		x.post(func() {
			if cur, ok := x.timers[id]; !ok || cur != tm {
				return
			}
			if tm.every > 0 {
				x.arm(id, tm, tm.every)
			} else {
				delete(x.timers, id)
			}
			x.invoke("timer", tm.fn, nil, false, nil)
		})
	})
}

// luaAction is wisp.action(id, fn [, {desc = "...", palette = "..."}]).
func (x *Runtime) luaAction(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	id, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if id == "" || len(id) > maxIDBytes {
		return nil, errors.New("an action's id is 1 to 128 bytes")
	}
	fn, err := c.CallableArg(1)
	if err != nil {
		return nil, err
	}
	desc, label := "", ""
	if c.NArgs() > 2 {
		opts, err := c.TableArg(2)
		if err != nil {
			return nil, err
		}
		if d := field(opts, "desc"); !d.IsNil() {
			if desc, err = stringValue(d, "desc"); err != nil {
				return nil, err
			}
			desc = desc[:min(len(desc), maxIDBytes*2)]
		}
		if p := field(opts, "palette"); !p.IsNil() {
			if label, err = stringValue(p, "palette"); err != nil {
				return nil, err
			}
			label = paletteLabel(label)
		}
	}
	if _, ok := x.actions[id]; !ok {
		if len(x.actions) >= maxActions {
			return nil, fmt.Errorf("an extension has at most %d actions", maxActions)
		}
		x.order = append(x.order, id)
	}
	x.actions[id] = &action{id: id, desc: desc, palette: label, fn: rt.FunctionValue(fn)}
	x.syncPalette()
	return c.Next(), nil
}

// PaletteAction is an action an extension offers in the view's command palette: wisp.action with a palette label.
type PaletteAction = ext.PaletteAction

// paletteLabel keeps a palette label to one line of printable text of at most 64 runes.
func paletteLabel(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == 64 {
			break
		}
		if r < ' ' || r == 0x7f || r >= 0x80 && r < 0xa0 {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// syncPalette publishes the actions with a palette label for PaletteActions.
func (x *Runtime) syncPalette() {
	var list []PaletteAction
	for _, id := range x.order {
		if a := x.actions[id]; a != nil && a.palette != "" {
			list = append(list, PaletteAction{ID: id, Label: a.palette})
		}
	}
	x.paletteMu.Lock()
	x.palette = list
	x.paletteMu.Unlock()
}

// PaletteActions returns the actions the extension offers in the command palette, in the order it declared them. It
// may be called from any goroutine.
func (x *Runtime) PaletteActions() []PaletteAction {
	x.paletteMu.Lock()
	defer x.paletteMu.Unlock()
	return slices.Clone(x.palette)
}

// RunAction runs the action id as the command palette chose it; arg is the choice's argument, such as an item of a
// list the extension handed the palette. Its event has source "palette", the id, and arg when not empty. It reports
// whether the extension has the action.
func (x *Runtime) RunAction(ctx context.Context, id, arg string) (bool, error) {
	var found bool
	var runErr error
	err := x.do(ctx, func() {
		if x.disabled != nil {
			runErr = x.disabled
			return
		}
		a, ok := x.actions[id]
		if !ok {
			return
		}
		found = true
		returned := false
		x.invokeLazy("action "+id, a.fn, func() []rt.Value {
			ev := x.r.NewTable()
			setField(x.r, ev, "source", rt.StringValue("palette"))
			setField(x.r, ev, "id", rt.StringValue(id))
			if arg != "" {
				setField(x.r, ev, "arg", rt.StringValue(arg))
			}
			return []rt.Value{rt.TableValue(ev)}
		}, false, func(_ []rt.Value, err error) {
			if !returned {
				runErr = err
			}
		})
		returned = true
	})
	if err != nil {
		return false, err
	}
	return found, runErr
}

// luaActions is wisp.actions(): every action with its description and the keys bound to it.
func (x *Runtime) luaActions(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	list := x.r.NewTable()
	x.markArray(list)
	for i, id := range x.order {
		a := x.actions[id]
		e := x.r.NewTable()
		setField(x.r, e, "id", rt.StringValue(id))
		if a.desc != "" {
			setField(x.r, e, "desc", rt.StringValue(a.desc))
		}
		if a.palette != "" {
			setField(x.r, e, "palette", rt.StringValue(a.palette))
		}
		keys := x.r.NewTable()
		x.markArray(keys)
		var bound []string
		for k, aid := range x.bindings {
			if aid == id {
				bound = append(bound, k)
			}
		}
		slices.Sort(bound)
		for j, k := range bound {
			x.r.SetTable(keys, rt.IntValue(int64(j+1)), rt.StringValue(k))
		}
		setField(x.r, e, "keys", rt.TableValue(keys))
		x.r.SetTable(list, rt.IntValue(int64(i+1)), rt.TableValue(e))
	}
	return c.PushingNext1(x.r, rt.TableValue(list)), nil
}

// luaBind is wisp.bind(key, id_or_nil): window-wide bindings take function keys and chords with Ctrl or Alt, so
// plain typing always reaches the sessions.
func (x *Runtime) luaBind(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	key, id, err := bindArgs(c)
	if err != nil {
		return nil, err
	}
	if key == "*" {
		if x.cfg.Launcher == nil {
			return nil, errors.New(`only modal layers bind "*"`)
		}
	} else {
		k, err := parseKey(key)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(k.Name, "f") && !k.Ctrl && !k.Alt && x.cfg.Launcher == nil {
			return nil, fmt.Errorf("window keys are function keys or chords with Ctrl or Alt, not %q", key)
		}
		key = keyName(k)
	}
	if id == "" {
		delete(x.bindings, key)
	} else {
		if _, ok := x.bindings[key]; !ok && len(x.bindings) >= maxActions {
			return nil, fmt.Errorf("an extension binds at most %d keys", maxActions)
		}
		x.bindings[key] = id
	}
	return c.Next(), nil
}

func bindArgs(c *rt.GoCont) (key, id string, err error) {
	if key, err = stringArg(c, 0); err != nil {
		return "", "", err
	}
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		if id, err = stringArg(c, 1); err != nil {
			return "", "", err
		}
	}
	if len(key) > 64 || len(id) > maxIDBytes {
		return "", "", errors.New("a key name is at most 64 bytes and an action's id at most 128")
	}
	return key, id, nil
}

// maxIDBytes bounds action ids; descriptions take twice as much.
const maxIDBytes = 128

// keyString is a key in the notation input batches take.
func keyString(k api.Key) string {
	var b strings.Builder
	for _, m := range []struct {
		on bool
		p  string
	}{{k.Ctrl, "C-"}, {k.Alt, "M-"}, {k.Shift, "S-"}, {k.Super, "D-"}} {
		if m.on {
			b.WriteString(m.p)
		}
	}
	if k.Name != "" {
		b.WriteString(k.Name)
	} else {
		b.WriteRune(k.Rune)
	}
	return b.String()
}

// normalKey is the canonical name of a key the view reports or an extension binds, in either notation; keys
// neither notation reads are kept as given.
func normalKey(key string) string {
	if k, err := parseKey(key); err == nil {
		return keyName(k)
	}
	return key
}

// FocusMoved tells the extension that what has the view's keyboard changed (another member in front, a layer, a box);
// its focus handlers run, and read the new focus with wisp.focused. It returns at once; moves that come faster than
// the handlers run make one event.
func (x *Runtime) FocusMoved() {
	if !x.focus.CompareAndSwap(false, true) {
		return
	}
	go func() {
		_ = x.do(context.Background(), func() {
			x.focus.Store(false)
			x.fire("focus", "", func() []rt.Value { return nil })
			x.after()
		})
	}()
}

// AreaMoved tells the extension that the part of the window left for sessions changed (the window was resized, or a
// band opened or closed); its area handlers run and read the new area with wisp.area. It returns at once; changes
// that come faster than the handlers run make one event.
func (x *Runtime) AreaMoved() {
	if !x.areaQueued.CompareAndSwap(false, true) {
		return
	}
	go func() {
		_ = x.do(context.Background(), func() {
			x.areaQueued.Store(false)
			x.fire("area", "", func() []rt.Value { return nil })
			x.after()
		})
	}()
}

// Key delivers a key the person pressed: to the bindings of layer (when nonzero and open), else to the window
// bindings. It reports whether an action took the key, and the action's error when it failed before it first waited
// for a server; an action that waits finishes later.
func (x *Runtime) Key(ctx context.Context, key string, layer int) (bool, error) {
	var handled bool
	var runErr error
	err := x.do(ctx, func() {
		if x.disabled != nil {
			runErr = x.disabled
			return
		}
		id := ""
		k := normalKey(key)
		if s, ok := x.surfaces[layer]; ok && layer != 0 && s.layer {
			id = s.keys[k]
			if id == "" && s.spec.Modal {
				id = s.keys["*"]
			}
		}
		if id == "" && layer == 0 {
			id = x.bindings[k]
			if id == "" {
				id = x.bindings["*"]
			}
		}
		a, ok := x.actions[id]
		if !ok {
			return
		}
		handled = true
		returned := false
		x.invokeLazy("action "+id, a.fn, func() []rt.Value {
			ev := x.r.NewTable()
			setField(x.r, ev, "source", rt.StringValue("key"))
			setField(x.r, ev, "id", rt.StringValue(id))
			setField(x.r, ev, "key", rt.StringValue(key))
			return []rt.Value{rt.TableValue(ev)}
		}, false, func(_ []rt.Value, err error) {
			if !returned {
				runErr = err
			}
		})
		returned = true
	})
	if err != nil {
		return false, err
	}
	return handled, runErr
}

func stringValue(v rt.Value, what string) (string, error) {
	s, ok := v.TryString()
	if !ok {
		return "", fmt.Errorf("%s must be a string", what)
	}
	return s, nil
}
