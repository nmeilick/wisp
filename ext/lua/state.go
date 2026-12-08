package lua

import (
	"context"
	"errors"
	"time"
	"unsafe"

	rt "github.com/arnodel/golua/runtime"
)

// loadState fills wisp.state from the host's store before the main module runs. Without one, a group's extension
// keeps its state as a retained push on the group's topics (see awaitState), and any other extension keeps it in
// memory only.
func (x *Runtime) loadState(ctx context.Context) {
	if x.cfg.State == nil {
		return
	}
	data, err := x.cfg.State.Load(ctx)
	if err != nil {
		x.log.Warn("loading the extension's state", "error", err)
		return
	}
	x.setState(data)
}

// setState replaces wisp.state with a stored or pushed JSON object.
func (x *Runtime) setState(data []byte) {
	if len(data) == 0 || len(data) > maxStateBytes {
		return
	}
	v, err := x.fromJSON(data)
	if err != nil {
		x.log.Warn("the extension's stored state is not JSON", "error", err)
		return
	}
	src, ok := v.TryTable()
	if !ok {
		return
	}
	// The table is updated in place, so references the extension holds to wisp.state see the new values.
	cur, ok := x.api.Get(rt.StringValue("state")).TryTable()
	if !ok {
		cur = x.r.NewTable()
		setField(x.r, x.api, "state", rt.TableValue(cur))
	}
	var keys []rt.Value
	for k, _, more := cur.Next(rt.NilValue); more && !k.IsNil(); k, _, more = cur.Next(k) {
		keys = append(keys, k)
	}
	for _, k := range keys {
		x.r.SetTable(cur, k, rt.NilValue)
	}
	for k, val, more := src.Next(rt.NilValue); more && !k.IsNil(); k, val, more = src.Next(k) {
		x.r.SetTable(cur, k, val)
	}
	x.state = cur
	x.stateRaw = string(data)
}

// saveState writes wisp.state when it changed. A state that is not JSON or too large is not saved, and the
// extension is told so in the log.
func (x *Runtime) saveState() {
	if t, ok := x.api.Get(rt.StringValue("state")).TryTable(); ok {
		x.state = t
	}
	// This runs between callbacks, outside any budget, so the encoding stops at the state's size limit.
	data, err := x.toJSONMax(rt.TableValue(x.state), maxStateBytes)
	if err == nil && len(data) > maxStateBytes {
		err = errors.New("larger than 64 KiB")
	}
	if err != nil {
		if !x.stateBad {
			x.log.Warn("wisp.state cannot be saved", "error", err)
		}
		x.stateBad = true
		return
	}
	x.stateBad = false
	if string(data) == x.stateRaw {
		return
	}
	if x.stateOnTopics() {
		// Only the display holding the keyboard writes the state; the others take what it pushes.
		if l := x.topics; l.keyboard {
			select {
			case <-l.stateCh:
			default:
			}
			l.stateCh <- data
			x.stateRaw = string(data)
		}
		return
	}
	if x.cfg.State == nil {
		x.stateRaw = string(data)
		return
	}
	x.stateRaw = string(data)
	if x.ctx == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(x.ctx), 5*time.Second)
	defer cancel()
	if err := x.cfg.State.Save(ctx, data); err != nil {
		x.log.Warn("saving the extension's state", "error", err)
	}
}

// checkRetained estimates what the extension keeps between callbacks, at most once a second, and disables it when
// that exceeds Budget.Retained. The estimate walks everything reachable from the globals and the runtime's own
// references (handlers, timers, actions, surfaces); values reachable only from suspended coroutines are not counted.
func (x *Runtime) checkRetained() {
	now := x.clock.Now()
	pressed := len(x.coroutines) > maxCoroutines/2
	if !pressed && !x.lastCheck.IsZero() && now.Sub(x.lastCheck) < time.Second {
		return
	}
	x.lastCheck = now
	w := walker{seen: map[unsafe.Pointer]bool{}, threads: map[*rt.Thread]bool{}, limit: x.budget.Retained}
	w.value(rt.TableValue(x.r.GlobalEnv()))
	for _, hs := range x.handlers {
		for _, h := range hs {
			w.value(h.fn)
		}
	}
	for _, tm := range x.timers {
		w.value(tm.fn)
	}
	for _, a := range x.actions {
		w.value(a.fn)
	}
	for _, s := range x.surfaces {
		w.value(s.draw)
		w.value(s.onClose)
	}
	for _, v := range x.loaded {
		w.value(v)
	}
	if w.size <= x.budget.Retained {
		x.reapCoroutines(w.threads)
	}
	if w.size > x.budget.Retained {
		x.disable(&Error{Extension: x.cfg.Name, Callback: "retained memory", Kind: ErrMemoryBudget,
			Message: "the extension keeps more than its retained memory budget"})
	}
}

type walker struct {
	seen    map[unsafe.Pointer]bool
	threads map[*rt.Thread]bool
	size    uint64
	limit   uint64
}

func (w *walker) value(v rt.Value) {
	if w.size > w.limit {
		return
	}
	switch v.Type() {
	case rt.StringType:
		w.size += uint64(len(v.AsString())) + 16
	case rt.TableType:
		t := v.AsTable()
		p := unsafe.Pointer(t)
		if w.seen[p] {
			return
		}
		w.seen[p] = true
		w.size += 64
		if m := t.Metatable(); m != nil {
			w.value(rt.TableValue(m))
		}
		for k, val, ok := t.Next(rt.NilValue); ok && !k.IsNil(); k, val, ok = t.Next(k) {
			w.size += 32
			w.value(k)
			w.value(val)
			if w.size > w.limit {
				return
			}
		}
	case rt.FunctionType:
		clo, ok := v.TryClosure()
		if !ok {
			return
		}
		p := unsafe.Pointer(clo)
		if w.seen[p] {
			return
		}
		w.seen[p] = true
		w.size += 64
		for i := range clo.Upvalues {
			w.value(clo.GetUpvalue(i))
		}
	case rt.ThreadType:
		w.threads[v.AsThread()] = true
		w.size += 2 << 10
	default:
		w.size += 16
	}
}

// reapCoroutines closes suspended coroutines nothing reachable refers to any more, such as a generator a loop left
// with break. golua keeps a goroutine for each until it is closed. While a callback waits, its stack may hold
// coroutines the walk cannot see, so nothing is reaped then.
func (x *Runtime) reapCoroutines(reachable map[*rt.Thread]bool) {
	if len(x.suspended) > 0 {
		return
	}
	for co := range x.coroutines {
		switch {
		case co.Status() == rt.ThreadDead:
			delete(x.coroutines, co)
		case !reachable[co] && co.Status() == rt.ThreadSuspended:
			x.closeThread(&callback{thread: co, spent: rt.RuntimeResources{Memory: x.budget.Memory / 2}})
			delete(x.coroutines, co)
		}
	}
}
