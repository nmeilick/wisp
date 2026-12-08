package lua

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	rt "github.com/arnodel/golua/runtime"
	"golang.org/x/text/width"

	"github.com/nmeilick/wisp/api"
)

const (
	maxSurfaces = 64
	maxSpans    = 4096
)

// surface is a band or a layer.
type surface struct {
	id      int
	layer   bool
	band    BandSpec
	spec    LayerSpec
	draw    rt.Value
	keys    map[string]string
	onClose rt.Value
	open    bool
	obj     rt.Value
}

// span is a clickable piece of text drawn in the last Draw of a surface.
type span struct {
	action string
	arg    rt.Value
}

// canvas is the Lua side of a Canvas; it stops working when its Draw call returns.
type canvas struct {
	c     Canvas
	id    int
	valid bool
}

func (x *Runtime) ui() UI { return x.cfg.UI }

// uiFail turns a refusal by the view into the Lua failure values.
func uiFail(c *rt.GoCont, r *rt.Runtime, err error) (rt.Cont, error) {
	return c.PushingNext(r, fail("refused", err.Error())...), nil
}

func (x *Runtime) luaBand(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	opts, err := c.TableArg(0)
	if err != nil {
		return nil, err
	}
	edge, _ := field(opts, "edge").TryString()
	switch edge {
	case "top", "bottom", "left", "right":
	default:
		return nil, errors.New(`a band's edge is "top", "bottom", "left", or "right"`)
	}
	size, ok := field(opts, "size").TryInt()
	if !ok {
		size = 1
	}
	if size < 1 || size > 1000 {
		return nil, errors.New("a band's size is 1 to 1000 cells")
	}
	s, err := x.newSurface(false)
	if err != nil {
		return nil, err
	}
	s.band = BandSpec{Edge: edge, Size: int(size)}
	if ui := x.ui(); ui != nil {
		if err := ui.OpenBand(s.id, s.band); err != nil {
			delete(x.surfaces, s.id)
			return uiFail(c, x.r, err)
		}
	}
	return c.PushingNext1(x.r, s.obj), nil
}

func (x *Runtime) luaLayer(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	opts := x.r.NewTable()
	if c.NArgs() > 0 {
		var err error
		if opts, err = c.TableArg(0); err != nil {
			return nil, err
		}
	}
	spec, err := layerSpec(opts)
	if err != nil {
		return nil, err
	}
	s, err := x.newSurface(true)
	if err != nil {
		return nil, err
	}
	s.spec = spec
	if fn := field(opts, "on_close"); !fn.IsNil() {
		if _, ok := fn.TryCallable(); !ok {
			return nil, errors.New("on_close must be a function")
		}
		s.onClose = fn
	}
	if ui := x.ui(); ui != nil {
		if err := ui.OpenLayer(s.id, spec); err != nil {
			delete(x.surfaces, s.id)
			return uiFail(c, x.r, err)
		}
	}
	return c.PushingNext1(x.r, s.obj), nil
}

func (x *Runtime) newSurface(layer bool) (*surface, error) {
	if len(x.surfaces) >= maxSurfaces {
		return nil, fmt.Errorf("an extension has at most %d bands and layers", maxSurfaces)
	}
	x.nextID++
	s := &surface{id: x.nextID, layer: layer, open: true, keys: map[string]string{}}
	s.obj = rt.UserDataValue(rt.NewUserData(s, x.surfaceMeta()))
	x.surfaces[s.id] = s
	return s, nil
}

func layerSpec(opts *rt.Table) (LayerSpec, error) {
	var l LayerSpec
	if z, ok := field(opts, "z").TryInt(); ok {
		l.Z = int(z)
	}
	l.Modal = field(opts, "modal").AsBool()
	if a := field(opts, "anchor"); !a.IsNil() {
		s, ok := a.TryString()
		if !ok || !validAnchor(s) {
			return l, errors.New(`anchor is "center", an edge, or a corner such as "top-left"`)
		}
		l.Anchor = s
	}
	var err error
	for _, f := range []struct {
		name string
		dst  *Extent
	}{{"col", &l.Col}, {"row", &l.Row}, {"cols", &l.Cols}, {"rows", &l.Rows}} {
		if *f.dst, err = extent(field(opts, f.name), f.name); err != nil {
			return l, err
		}
	}
	return l, nil
}

func validAnchor(s string) bool {
	switch s {
	case "center", "top", "bottom", "left", "right", "top-left", "top-right", "bottom-left", "bottom-right":
		return true
	}
	return false
}

// extent reads a cell count or an "N%" share.
func extent(v rt.Value, what string) (Extent, error) {
	if v.IsNil() {
		return Extent{}, nil
	}
	if n, ok := v.TryInt(); ok && v.Type() == rt.IntType {
		if n < 0 || n > 10000 {
			return Extent{}, fmt.Errorf("%s is out of range", what)
		}
		return Extent{N: int(n)}, nil
	}
	if s, ok := v.TryString(); ok && strings.HasSuffix(s, "%") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "%"))
		if err == nil && n >= 0 && n <= 100 {
			return Extent{N: n, Percent: true}, nil
		}
	}
	return Extent{}, fmt.Errorf(`%s is a cell count or a share such as "50%%"`, what)
}

// surfaceMeta is the metatable shared by bands and layers.
func (x *Runtime) surfaceMeta() *rt.Table {
	const key = "wisp.surface"
	if t, ok := x.r.Registry(rt.StringValue(key)).TryTable(); ok {
		return t
	}
	methods := x.r.NewTable()
	x.setFn(methods, "draw", x.surfaceDraw, 2, false)
	x.setFn(methods, "close", x.surfaceClose, 1, false)
	x.setFn(methods, "is_open", x.surfaceIsOpen, 1, false)
	x.setFn(methods, "bind", x.surfaceBind, 3, false)
	x.setFn(methods, "move", x.surfaceMove, 2, false)
	x.setFn(methods, "on_close", x.surfaceOnClose, 2, false)
	meta := x.r.NewTable()
	setField(x.r, meta, "__index", rt.TableValue(methods))
	setField(x.r, meta, "__metatable", rt.StringValue("locked"))
	setField(x.r, meta, "__name", rt.StringValue("surface"))
	x.r.SetRegistry(rt.StringValue(key), rt.TableValue(meta))
	return meta
}

func surfaceArg(c *rt.GoCont, wantLayer bool) (*surface, error) {
	u, err := c.UserDataArg(0)
	if err != nil {
		return nil, err
	}
	s, ok := u.Value().(*surface)
	if !ok {
		return nil, errors.New("not a band or layer")
	}
	if wantLayer && !s.layer {
		return nil, errors.New("only layers have this method")
	}
	return s, nil
}

func (x *Runtime) surfaceDraw(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, false)
	if err != nil {
		return nil, err
	}
	fn, err := c.CallableArg(1)
	if err != nil {
		return nil, err
	}
	s.draw = rt.FunctionValue(fn)
	return c.Next(), nil
}

func (x *Runtime) surfaceClose(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, false)
	if err != nil {
		return nil, err
	}
	x.closeSurface(s, true)
	return c.Next(), nil
}

// closeSurface closes a band or layer once; a layer's on_close runs after the current callback.
func (x *Runtime) closeSurface(s *surface, tellUI bool) {
	if !s.open {
		return
	}
	s.open = false
	delete(x.surfaces, s.id)
	delete(x.spans, s.id)
	if ui := x.ui(); ui != nil && tellUI {
		_ = ui.Close(s.id)
	}
	if !s.onClose.IsNil() {
		x.invoke("on_close", s.onClose, []rt.Value{s.obj}, false, nil)
	}
}

func (x *Runtime) closeSurfaces() {
	for _, s := range x.surfaces {
		s.open = false
		if ui := x.ui(); ui != nil {
			_ = ui.Close(s.id)
		}
	}
	clear(x.surfaces)
	clear(x.spans)
}

func (x *Runtime) surfaceIsOpen(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, false)
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(x.r, rt.BoolValue(s.open)), nil
}

func (x *Runtime) surfaceBind(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, true)
	if err != nil {
		return nil, err
	}
	key, err := stringArg(c, 1)
	if err != nil {
		return nil, err
	}
	id := ""
	if c.NArgs() > 2 && !c.Arg(2).IsNil() {
		if id, err = stringArg(c, 2); err != nil {
			return nil, err
		}
	}
	if len(key) > 64 || len(id) > maxIDBytes {
		return nil, errors.New("a key name is at most 64 bytes and an action's id at most 128")
	}
	if key == "*" {
		if !s.spec.Modal {
			return nil, errors.New(`only modal layers bind "*"`)
		}
	} else {
		key = normalKey(key)
	}
	if id == "" {
		delete(s.keys, key)
	} else {
		if len(s.keys) >= maxActions {
			return nil, errors.New("too many keys bound on this layer")
		}
		s.keys[key] = id
	}
	return c.Next(), nil
}

func (x *Runtime) surfaceMove(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, true)
	if err != nil {
		return nil, err
	}
	opts, err := c.TableArg(1)
	if err != nil {
		return nil, err
	}
	spec, err := layerSpec(opts)
	if err != nil {
		return nil, err
	}
	spec.Z, spec.Modal = s.spec.Z, s.spec.Modal
	if field(opts, "anchor").IsNil() {
		spec.Anchor = ""
	}
	s.spec = spec
	if ui := x.ui(); ui != nil && s.open {
		if err := ui.MoveLayer(s.id, spec); err != nil {
			return uiFail(c, x.r, err)
		}
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) surfaceOnClose(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := surfaceArg(c, true)
	if err != nil {
		return nil, err
	}
	s.onClose = rt.NilValue
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		fn, err := c.CallableArg(1)
		if err != nil {
			return nil, err
		}
		s.onClose = rt.FunctionValue(fn)
	}
	return c.Next(), nil
}

// canvasMeta is the metatable of canvases: cols and rows as fields, text, fill, and width as methods.
func (x *Runtime) canvasMeta() *rt.Table {
	const key = "wisp.canvas"
	if t, ok := x.r.Registry(rt.StringValue(key)).TryTable(); ok {
		return t
	}
	methods := x.r.NewTable()
	x.setFn(methods, "text", x.canvasText, 7, false)
	x.setFn(methods, "fill", x.canvasFill, 7, false)
	x.setFn(methods, "width", x.canvasWidth, 2, false)
	x.setFn(methods, "box", x.canvasBox, 7, false)
	meta := x.r.NewTable()
	index := x.goFn(func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		cv, err := canvasArg(c)
		if err != nil {
			return nil, err
		}
		k, _ := c.Arg(1).TryString()
		switch k {
		case "cols", "rows":
			cols, rows := cv.c.Size()
			n := cols
			if k == "rows" {
				n = rows
			}
			return c.PushingNext1(t.Runtime, rt.IntValue(int64(n))), nil
		}
		return c.PushingNext1(t.Runtime, methods.Get(c.Arg(1))), nil
	}, "__index", 2, false)
	setField(x.r, meta, "__index", rt.FunctionValue(index))
	setField(x.r, meta, "__metatable", rt.StringValue("locked"))
	setField(x.r, meta, "__name", rt.StringValue("canvas"))
	x.r.SetRegistry(rt.StringValue(key), rt.TableValue(meta))
	return meta
}

func canvasArg(c *rt.GoCont) (*canvas, error) {
	u, err := c.UserDataArg(0)
	if err != nil {
		return nil, err
	}
	cv, ok := u.Value().(*canvas)
	if !ok {
		return nil, errors.New("not a canvas")
	}
	if !cv.valid {
		return nil, errors.New("a canvas works only during its draw call")
	}
	return cv, nil
}

func (x *Runtime) canvasText(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	cv, err := canvasArg(c)
	if err != nil {
		return nil, err
	}
	row, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	col, err := c.IntArg(2)
	if err != nil {
		return nil, err
	}
	text, err := stringArg(c, 3)
	if err != nil {
		return nil, err
	}
	tone, err := optString(c, 4, "plain")
	if err != nil {
		return nil, err
	}
	sp := 0
	if c.NArgs() > 5 && !c.Arg(5).IsNil() {
		id, err := stringArg(c, 5)
		if err != nil {
			return nil, err
		}
		if len(x.spans[cv.id]) >= maxSpans {
			return nil, errors.New("too many clickable spans in one draw")
		}
		arg := rt.NilValue
		if c.NArgs() > 6 {
			arg = c.Arg(6)
		}
		x.spans[cv.id] = append(x.spans[cv.id], span{action: id, arg: arg})
		sp = len(x.spans[cv.id])
	}
	t.RequireCPU(uint64(len(text)))
	next := cv.c.Text(clampInt(row), clampInt(col), text, tone, sp)
	return c.PushingNext1(x.r, rt.IntValue(int64(next))), nil
}

func (x *Runtime) canvasFill(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	cv, err := canvasArg(c)
	if err != nil {
		return nil, err
	}
	var n [4]int64
	for i := range n {
		if n[i], err = c.IntArg(i + 1); err != nil {
			return nil, err
		}
	}
	tone, err := optString(c, 5, "plain")
	if err != nil {
		return nil, err
	}
	ch := ' '
	if s, err := optString(c, 6, " "); err != nil {
		return nil, err
	} else if r, size := utf8.DecodeRuneInString(s); size > 0 {
		ch = r
	}
	cols, rows := cv.c.Size()
	t.RequireCPU(uint64(min(max(n[2], 0), int64(rows)) * min(max(n[3], 0), int64(cols))))
	cv.c.Fill(clampInt(n[0]), clampInt(n[1]), clampInt(n[2]), clampInt(n[3]), tone, ch)
	return c.Next(), nil
}

// canvasBox is canvas:box(row, col, rows, cols [, tone [, kind]]).
func (x *Runtime) canvasBox(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	cv, err := canvasArg(c)
	if err != nil {
		return nil, err
	}
	var n [4]int64
	for i := range n {
		if n[i], err = c.IntArg(i + 1); err != nil {
			return nil, err
		}
	}
	tone, err := optString(c, 5, "plain")
	if err != nil {
		return nil, err
	}
	kind, err := optString(c, 6, "rounded")
	if err != nil {
		return nil, err
	}
	switch kind {
	case "rounded", "heavy", "dashed":
	default:
		return nil, fmt.Errorf("box kind %q is not rounded, heavy, or dashed", kind)
	}
	cols, rows := cv.c.Size()
	t.RequireCPU(uint64(2 * (min(max(n[2], 0), int64(rows)) + min(max(n[3], 0), int64(cols)))))
	cv.c.Box(clampInt(n[0]), clampInt(n[1]), clampInt(n[2]), clampInt(n[3]), tone, kind)
	return c.Next(), nil
}

// luaIcon is wisp.icon(name): the symbol in the glyphs the person's terminal shows, "" for an unknown name.
func (x *Runtime) luaIcon(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	icon := ""
	if ui := x.ui(); ui != nil && len(name) <= 32 {
		icon = ui.Icon(name)
	}
	return c.PushingNext1(x.r, rt.StringValue(icon)), nil
}

func (x *Runtime) canvasWidth(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	cv, err := canvasArg(c)
	if err != nil {
		return nil, err
	}
	s, err := stringArg(c, 1)
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(x.r, rt.IntValue(int64(cv.c.Width(s)))), nil
}

func optString(c *rt.GoCont, i int, def string) (string, error) {
	if c.NArgs() <= i || c.Arg(i).IsNil() {
		return def, nil
	}
	return stringArg(c, i)
}

func clampInt(n int64) int { return int(min(max(n, -1<<20), 1<<20)) }

// Draw paints band or layer id onto c by running its draw function. It returns nil when the surface has no draw
// function, and the callback's error when it failed.
func (x *Runtime) Draw(ctx context.Context, id int, c Canvas) error {
	var runErr error
	err := x.do(ctx, func() {
		s, ok := x.surfaces[id]
		if !ok || s.draw.IsNil() {
			return
		}
		x.spans[id] = nil
		runErr = x.drawWith(s.draw, c, id, nil)
	})
	if err != nil {
		return err
	}
	return runErr
}

// DrawBoxFrame paints a box's frame with the extension's wisp.box_frame function. It reports false when the
// extension draws no box frames.
func (x *Runtime) DrawBoxFrame(ctx context.Context, c Canvas, b BoxInfo) (bool, error) {
	var drawn bool
	var runErr error
	err := x.do(ctx, func() {
		if x.boxFrame.IsNil() || x.disabled != nil {
			return
		}
		drawn = true
		x.spans[0] = nil
		runErr = x.drawWith(x.boxFrame, c, 0, func() rt.Value {
			t := x.r.NewTable()
			for _, f := range []struct{ k, v string }{
				{"title", b.Title}, {"grab", b.Grab}, {"state", b.State}, {"phase", b.Phase}, {"behind", b.Behind},
				{"hint", b.Hint}, {"short_hint", b.ShortHint}, {"count", b.Count},
			} {
				if f.v != "" {
					setField(x.r, t, f.k, rt.StringValue(f.v))
				}
			}
			if len(b.AsideKeys) > 0 {
				keys := x.r.NewTable()
				for i, k := range b.AsideKeys {
					keys.Set(rt.IntValue(int64(i+1)), rt.StringValue(k))
				}
				setField(x.r, t, "aside_keys", rt.TableValue(keys))
			}
			setField(x.r, t, "cols", rt.IntValue(int64(b.Cols)))
			setField(x.r, t, "rows", rt.IntValue(int64(b.Rows)))
			return rt.TableValue(t)
		})
	})
	if err != nil {
		return false, err
	}
	return drawn, runErr
}

// drawWith runs a draw function as a callback that never suspends; the canvas stops working when it returns.
func (x *Runtime) drawWith(fn rt.Value, c Canvas, id int, extra func() rt.Value) error {
	cv := &canvas{c: c, id: id, valid: true}
	defer func() { cv.valid = false }()
	x.drawing = true
	defer func() { x.drawing = false }()
	var runErr error
	x.invokeLazy("draw", fn, func() []rt.Value {
		args := []rt.Value{rt.UserDataValue(rt.NewUserData(cv, x.canvasMeta()))}
		if extra != nil {
			args = append(args, extra())
		}
		return args
	}, true, func(_ []rt.Value, err error) { runErr = err })
	return runErr
}

// Click reports a click on span of band or layer id at row and col (relative to the surface); the span's action
// runs before Click returns.
func (x *Runtime) Click(ctx context.Context, id, spanID, row, col int) error {
	var runErr error
	err := x.do(ctx, func() {
		spans := x.spans[id]
		if spanID < 1 || spanID > len(spans) {
			return
		}
		sp := spans[spanID-1]
		a, ok := x.actions[sp.action]
		if !ok {
			return
		}
		returned := false
		x.invokeLazy("action "+sp.action, a.fn, func() []rt.Value {
			ev := x.r.NewTable()
			setField(x.r, ev, "source", rt.StringValue("click"))
			setField(x.r, ev, "id", rt.StringValue(sp.action))
			setField(x.r, ev, "row", rt.IntValue(int64(row)))
			setField(x.r, ev, "col", rt.IntValue(int64(col)))
			setField(x.r, ev, "arg", sp.arg)
			return []rt.Value{rt.TableValue(ev)}
		}, false, func(_ []rt.Value, err error) {
			if !returned {
				runErr = err
			}
		})
		returned = true
	})
	if err != nil {
		return err
	}
	return runErr
}

// LayerClosed tells the extension that the view closed layer id (the person pressed the view's close key); the
// layer's on_close runs.
func (x *Runtime) LayerClosed(ctx context.Context, id int) error {
	return x.do(ctx, func() {
		if s, ok := x.surfaces[id]; ok && s.layer {
			x.closeSurface(s, false)
			x.after()
		}
	})
}

func (x *Runtime) luaBoxFrame(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if c.NArgs() == 0 || c.Arg(0).IsNil() {
		x.boxFrame = rt.NilValue
	} else {
		fn, err := c.CallableArg(0)
		if err != nil {
			return nil, err
		}
		x.boxFrame = rt.FunctionValue(fn)
	}
	if ui := x.ui(); ui != nil {
		ui.CustomBoxFrames(!x.boxFrame.IsNil())
	}
	return c.Next(), nil
}

// placeTarget reads what wisp.place and wisp.unplace show: a member, or for the launcher a session number.
func (x *Runtime) placeTarget(c *rt.GoCont) (name string, number int64, failed []rt.Value, err error) {
	if id, n, ok := x.placeRef(c.Arg(0)); ok {
		return id, n, nil, nil
	}
	if name, err = stringArg(c, 0); err != nil {
		return "", 0, nil, err
	}
	if !x.isMember(name) {
		return "", 0, fail("no_session", fmt.Sprintf("%q is not a member", name)), nil
	}
	return name, 0, nil, nil
}

func (x *Runtime) luaPlace(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, number, f, err := x.placeTarget(c)
	if err != nil {
		return nil, err
	}
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	var p Placement
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		rect, err := c.TableArg(1)
		if err != nil {
			return nil, err
		}
		for _, f := range []struct {
			name string
			dst  *Extent
		}{{"col", &p.Col}, {"row", &p.Row}, {"cols", &p.Cols}, {"rows", &p.Rows}} {
			if *f.dst, err = extent(field(rect, f.name), f.name); err != nil {
				return nil, err
			}
		}
	}
	if c.NArgs() > 2 && !c.Arg(2).IsNil() {
		opts, err := c.TableArg(2)
		if err != nil {
			return nil, err
		}
		if v := field(opts, "resize"); !v.IsNil() {
			s, _ := v.TryString()
			if s != "auto" && s != "keep" {
				return nil, errors.New(`resize is "auto" or "keep"`)
			}
			p.Resize = s
		}
		p.Frame = field(opts, "frame").AsBool()
		if v := field(opts, "rows"); !v.IsNil() {
			s, _ := v.TryString()
			n, err := strconv.Atoi(strings.TrimPrefix(s, "last:"))
			if !strings.HasPrefix(s, "last:") || err != nil || n < 1 || n > 1000 {
				return nil, errors.New(`rows is "last:N"`)
			}
			p.LastRows = n
		}
	}
	ui := x.ui()
	if ui == nil {
		return c.PushingNext(x.r, fail("unsupported", "no drawn view")...), nil
	}
	err = ui.Place(name, p)
	if number != 0 {
		x.launcher.noteRefusal(number, err)
	}
	if err != nil {
		return uiFail(c, x.r, err)
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) luaUnplace(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, _, f, err := x.placeTarget(c)
	if err != nil {
		return nil, err
	}
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	ui := x.ui()
	if ui == nil {
		return c.PushingNext(x.r, fail("unsupported", "no drawn view")...), nil
	}
	if err := ui.Unplace(name); err != nil {
		return uiFail(c, x.r, err)
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) luaFocus(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	member, layer := "", 0
	if u, ok := c.Arg(0).TryUserData(); ok {
		s, ok := u.Value().(*surface)
		if !ok || !s.layer {
			return nil, errors.New("focus takes a member or a layer")
		}
		if !s.open {
			return c.PushingNext(x.r, fail("refused", "the layer is closed")...), nil
		}
		layer = s.id
	} else {
		name, err := stringArg(c, 0)
		if err != nil {
			return nil, err
		}
		if !x.isMember(name) {
			return c.PushingNext(x.r, fail("no_session", fmt.Sprintf("%q is not a member", name))...), nil
		}
		member = name
	}
	ui := x.ui()
	if ui == nil {
		return c.PushingNext(x.r, fail("unsupported", "no drawn view")...), nil
	}
	if err := ui.Focus(member, layer); err != nil {
		return uiFail(c, x.r, err)
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) luaFocused(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	ui := x.ui()
	if ui == nil {
		return c.PushingNext(x.r, rt.NilValue, rt.NilValue), nil
	}
	kind, member, layer := ui.Focused()
	switch kind {
	case "member":
		return c.PushingNext(x.r, rt.StringValue(member), rt.StringValue(kind)), nil
	case "layer":
		if s, ok := x.surfaces[layer]; ok {
			return c.PushingNext(x.r, s.obj, rt.StringValue(kind)), nil
		}
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue(kind)), nil
	case "box":
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue(kind)), nil
	}
	return c.PushingNext(x.r, rt.NilValue, rt.NilValue), nil
}

// luaPassKey is wisp.pass_key(key): it types a key into the focused member, as any input: it needs the keyboard, a
// typing policy that allows keys, and the authorizer's input action on that member.
func (x *Runtime) luaPassKey(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	key, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	ui := x.ui()
	if ui == nil {
		return c.PushingNext(x.r, fail("unsupported", "no drawn view")...), nil
	}
	kind, member, _ := ui.Focused()
	if kind != "member" {
		return c.PushingNext(x.r, fail("refused", "no member has the keyboard")...), nil
	}
	if p := x.members.policy.Type; p == "none" || p == "prompt" {
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids typing keys")...), nil
	}
	if _, _, f := x.act(x.ctx, member, api.ActionInput, true); f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	if err := ui.PassKey(key); err != nil {
		return uiFail(c, x.r, err)
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) luaWindow(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	cols, rows := 0, 0
	if ui := x.ui(); ui != nil {
		cols, rows = ui.Window()
	}
	return c.PushingNext(x.r, rt.IntValue(int64(cols)), rt.IntValue(int64(rows))), nil
}

func (x *Runtime) luaArea(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var a Rect
	if ui := x.ui(); ui != nil {
		a = ui.Area()
	}
	tb := x.r.NewTable()
	setField(x.r, tb, "col", rt.IntValue(int64(a.Col)))
	setField(x.r, tb, "row", rt.IntValue(int64(a.Row)))
	setField(x.r, tb, "cols", rt.IntValue(int64(a.Cols)))
	setField(x.r, tb, "rows", rt.IntValue(int64(a.Rows)))
	return c.PushingNext1(x.r, rt.TableValue(tb)), nil
}

// width measures text with the view's rules, or without a view by Unicode's East Asian width.
func (x *Runtime) width(s string) int {
	if ui := x.ui(); ui != nil {
		return ui.Width(s)
	}
	return textWidth(s)
}

// textWidth is a display width without a view: wide and fullwidth characters and emoji take two cells, marks and
// format characters none.
func textWidth(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
		case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) || r == 0x200d || (r >= 0xfe00 && r <= 0xfe0f):
		case r >= 0x1f300 && r <= 0x1faff:
			n += 2
		default:
			switch width.LookupRune(r).Kind() {
			case width.EastAsianWide, width.EastAsianFullwidth:
				n += 2
			default:
				n++
			}
		}
	}
	return n
}

func (x *Runtime) luaWidth(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	t.RequireCPU(uint64(len(s)))
	return c.PushingNext1(x.r, rt.IntValue(int64(x.width(s)))), nil
}

// luaTruncate is wisp.truncate(text, max_cols [, ellipsis]): text cut at a character boundary to fit, with the
// ellipsis (default "…") where it was cut.
func (x *Runtime) luaTruncate(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	s, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	maxCols, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	ell, err := optString(c, 2, "…")
	if err != nil {
		return nil, err
	}
	t.RequireCPU(uint64(len(s)))
	if int64(x.width(s)) <= maxCols {
		return c.PushingNext1(x.r, rt.StringValue(s)), nil
	}
	room := maxCols - int64(x.width(ell))
	if room < 0 {
		return c.PushingNext1(x.r, rt.StringValue("")), nil
	}
	used := int64(0)
	cut := 0
	for i, r := range s {
		w := int64(x.width(string(r)))
		if used+w > room {
			break
		}
		used += w
		cut = i + utf8.RuneLen(r)
	}
	return c.PushingNext1(x.r, rt.StringValue(s[:cut]+ell)), nil
}
