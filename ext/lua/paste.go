package lua

import (
	"context"

	rt "github.com/arnodel/golua/runtime"
)

// Paste delivers text the person pasted, like Key delivers a key: to the "*" binding of layer (when nonzero, open,
// and modal), else to the window's "*" binding. The action's event has source "key" and the pasted text as text, and
// no key. It reports whether an action took the paste.
func (x *Runtime) Paste(ctx context.Context, text string, layer int) (bool, error) {
	var handled bool
	var runErr error
	err := x.do(ctx, func() {
		if x.disabled != nil {
			runErr = x.disabled
			return
		}
		id := ""
		if s, ok := x.surfaces[layer]; ok && layer != 0 && s.layer && s.spec.Modal {
			id = s.keys["*"]
		}
		if id == "" && layer == 0 {
			id = x.bindings["*"]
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
			setField(x.r, ev, "text", rt.StringValue(text))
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
