package drawn

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext"
)

// viewRuntime is the view's side of both extension runtimes. Lua dispatches to its script
// goroutine. Native callbacks run right here, without the view lock held.
type viewRuntime interface {
	FocusMoved()
	AreaMoved()
	Key(context.Context, string, int) (bool, error)
	Paste(context.Context, string, int) (bool, error)
	Click(context.Context, int, int, int, int) error
	LayerClosed(context.Context, int) error
	Draw(context.Context, int, ext.Canvas) error
	DrawBoxFrame(context.Context, ext.Canvas, ext.BoxInfo) (bool, error)
	PaletteActions() []ext.PaletteAction
	RunAction(context.Context, string, string) (bool, error)
}

// Embed only the shared interface so that even a type assertion cannot reach Lua's PassKey.
type nativeView struct {
	ext.View
	request func()
}

func (u *nativeView) Redraw() { u.request() }

type nativeExtension struct {
	ui      *extUI
	cb      ext.Callbacks
	last    ext.State
	pending atomic.Bool
}

func (n *nativeExtension) request() {
	if !n.pending.Swap(true) {
		n.ui.v.wakeUp()
	}
}

func (v *view) startNative(x *extension, start ext.Native) (*extension, error) {
	n := &nativeExtension{ui: &extUI{v: v, x: x}}
	n.pending.Store(true)
	cb, err := start(v.ctx, &nativeView{View: n.ui, request: n.request})
	if err != nil {
		return nil, fmt.Errorf("drawn: starting %q: %w", x.name, err)
	}
	n.cb = cb
	v.native = append(v.native, n)
	if err := n.register(); err != nil {
		return nil, fmt.Errorf("drawn: extension %q: %w", x.name, err)
	}
	x.rt, x.frames = n, cb.DrawBoxFrame != nil
	return x, nil
}

// Normalize both names in a binding lookup. The decoder uses "Ctrl-C" and "M-pgup"
// where a host might register "Ctrl-c" and "M-pageup".
func bindingName(key string) (string, bool) {
	if name, ok := parseKeySpec(key); ok && windowKey(name) {
		return name, true
	}
	k, err := api.ParseKey(key)
	if err != nil || !k.Alt || k.Super {
		return "", false
	}
	if k.Shift && !k.Ctrl && unicode.IsLetter(k.Rune) {
		k.Shift, k.Rune = false, unicode.ToUpper(k.Rune)
	}
	return k.String(), true
}

func (n *nativeExtension) register() error {
	if len(n.cb.Bindings) > 512 || len(n.cb.Palette) > 512 {
		return fmt.Errorf("at most 512 window keys and 512 palette actions")
	}
	bindings := make(map[string]func(), len(n.cb.Bindings))
	for key, fn := range n.cb.Bindings {
		if fn == nil || len(key) > 64 {
			return fmt.Errorf("invalid window binding %q", key)
		}
		name, ok := bindingName(key)
		if !ok || bindings[name] != nil {
			return fmt.Errorf("invalid or duplicate window binding %q", key)
		}
		bindings[name] = fn
	}
	n.cb.Bindings = bindings
	n.cb.Palette = slices.Clone(n.cb.Palette)
	for _, a := range n.cb.Palette {
		if n.cb.RunAction == nil || a.ID == "" || len(a.ID) > 128 || a.Label == "" ||
			utf8.RuneCountInString(a.Label) > 64 || strings.IndexFunc(a.Label, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid palette action %q", a.ID)
		}
	}
	return nil
}

func (v *view) updateNative() {
	if len(v.native) == 0 {
		return
	}
	state := ext.State{Member: v.front}
	if p := v.frontPane(); p != nil {
		state.Session, state.Writer = p.id, p.isWriter()
		state.Cursor, state.AltScreen = p.info.Cursor, p.info.Terminal.AltScreen
		if h := p.info.Terminal.HiddenInput; h != nil {
			state.HiddenInput, state.HiddenInputKnown = *h, true
		}
	}
	for _, n := range v.native {
		if !n.pending.Swap(false) && (n.cb.Update == nil || state == n.last) {
			continue
		}
		n.last = state
		if n.cb.Update != nil {
			n.cb.Update(state)
		}
		// Invalidate the canvases without requesting another Update.
		n.ui.invalidate()
	}
}

func (n *nativeExtension) FocusMoved() { n.request() }
func (n *nativeExtension) AreaMoved()  { n.request() }

func (n *nativeExtension) Key(_ context.Context, key string, layer int) (bool, error) {
	if layer == 0 {
		name, ok := bindingName(key)
		fn := n.cb.Bindings[name]
		if !ok || fn == nil {
			return false, nil
		}
		fn()
	} else if n.cb.Key != nil {
		n.cb.Key(key, layer)
	}
	n.request()
	return true, nil
}

func (n *nativeExtension) Paste(_ context.Context, text string, layer int) (bool, error) {
	if n.cb.Paste != nil {
		n.cb.Paste(text, layer)
		n.request()
	}
	return true, nil
}

func (n *nativeExtension) Click(_ context.Context, id, span, row, col int) error {
	if n.cb.Click != nil {
		n.cb.Click(id, span, row, col)
		n.request()
	}
	return nil
}

func (n *nativeExtension) LayerClosed(_ context.Context, id int) error {
	if n.cb.LayerClosed != nil {
		n.cb.LayerClosed(id)
	}
	n.request()
	return nil
}

func (n *nativeExtension) Draw(_ context.Context, id int, c ext.Canvas) error {
	if n.cb.Draw != nil {
		n.cb.Draw(id, c)
	}
	return nil
}

func (n *nativeExtension) DrawBoxFrame(_ context.Context, c ext.Canvas, b ext.BoxInfo) (bool, error) {
	return n.cb.DrawBoxFrame(c, b), nil
}

func (n *nativeExtension) PaletteActions() []ext.PaletteAction { return n.cb.Palette }

func (n *nativeExtension) RunAction(_ context.Context, id, arg string) (bool, error) {
	if n.cb.RunAction == nil || !n.cb.RunAction(id, arg) {
		return false, nil
	}
	n.request()
	return true, nil
}
