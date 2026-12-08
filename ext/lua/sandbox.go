package lua

import (
	"errors"
	"fmt"
	"strings"

	"github.com/arnodel/golua/lib/base"
	"github.com/arnodel/golua/lib/coroutine"
	"github.com/arnodel/golua/lib/mathlib"
	"github.com/arnodel/golua/lib/stringlib"
	"github.com/arnodel/golua/lib/tablelib"
	"github.com/arnodel/golua/lib/utf8lib"
	rt "github.com/arnodel/golua/runtime"
)

// openLibs installs the safe standard library: base without file access, binary chunks, or the collector; string
// without dump; table, math, utf8, and coroutine; and os with only clock and time. There is no io, package, or
// debug, and require loads only the extension's own modules.
func (x *Runtime) openLibs() {
	r := x.r
	env := r.GlobalEnv()
	base.Load(r)
	for _, name := range []string{"dofile", "loadfile", "collectgarbage"} {
		r.SetEnv(env, name, rt.NilValue)
	}
	r.SetEnv(env, "_VERSION", rt.StringValue("Lua 5.4"))
	x.setFn(env, "print", x.luaPrint, 0, true)
	x.setFn(env, "load", x.luaLoad, 4, false)
	x.setFn(env, "setmetatable", x.luaSetmetatable, 2, false)
	x.setFn(env, "require", x.luaRequire, 1, false)
	x.setFn(env, "pcall", luaPcall, 1, true)
	x.setFn(env, "xpcall", luaXpcall, 2, true)

	libs := []struct {
		name string
		load func(*rt.Runtime) (rt.Value, func())
	}{
		{"coroutine", coroutine.LibLoader.Load},
		{"string", stringlib.LibLoader.Load},
		{"table", tablelib.LibLoader.Load},
		{"math", mathlib.LibLoader.Load},
		{"utf8", utf8lib.LibLoader.Load},
	}
	for _, l := range libs {
		v, _ := l.load(r)
		r.SetEnv(env, l.name, v)
	}
	if s, ok := env.Get(rt.StringValue("string")).TryTable(); ok {
		r.SetTable(s, rt.StringValue("dump"), rt.NilValue)
	}
	x.sealBuiltins()
	if co, ok := env.Get(rt.StringValue("coroutine")).TryTable(); ok {
		x.setFn(co, "create", x.luaCreate, 1, false)
		if clo, err := r.CompileAndLoadLuaChunk("wrap", []byte(wrapSource), rt.TableValue(env)); err == nil {
			_, _ = rt.Call1(x.main, rt.FunctionValue(clo))
		}
	}
	os := x.r.NewTable()
	x.setFn(os, "clock", x.luaClock, 0, false)
	x.setFn(os, "time", x.luaTime, 1, false)
	r.SetEnv(env, "os", rt.TableValue(os))
}

func (x *Runtime) luaPrint(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	parts := make([]string, 0, c.NArgs())
	for _, v := range c.Etc() {
		s, err := base.ToString(t, v)
		if err != nil {
			return nil, err
		}
		parts = append(parts, s)
	}
	x.log.Info(clip(strings.Join(parts, "\t")), "source", "lua")
	return c.Next(), nil
}

// luaLoad is load restricted to text chunks given as strings: binary chunks would bypass the compiler's checks.
func (x *Runtime) luaLoad(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	src, ok := c.Arg(0).TryString()
	if !ok {
		return nil, errors.New("load takes the chunk as a string")
	}
	name := "=(load)"
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		if name, ok = c.Arg(1).TryString(); !ok {
			return nil, errors.New("load: the chunk name must be a string")
		}
		if len(name) > 256 {
			name = name[:256]
		}
	}
	if c.NArgs() > 2 && !c.Arg(2).IsNil() {
		if mode, _ := c.Arg(2).TryString(); mode != "t" {
			return nil, errors.New(`load: only text chunks (mode "t") are allowed`)
		}
	}
	env := rt.TableValue(t.GlobalEnv())
	if c.NArgs() > 3 {
		env = c.Arg(3)
	}
	if strings.HasPrefix(src, "\x1b") {
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue("attempt to load a binary chunk")), nil
	}
	t.LinearRequire(10, uint64(len(src)))
	clo, err := x.r.CompileAndLoadLuaChunk(name, []byte(src), env)
	if err != nil {
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue(err.Error())), nil
	}
	return c.PushingNext1(x.r, rt.FunctionValue(clo)), nil
}

// luaPcall is pcall without a nested runtime context. golua's own pcall runs its function in a nested context, but
// contexts form one stack per Lua state: a callback that suspends inside pcall (waiting for a server) would leave
// that context pushed while other callbacks run. Without it a budget breach unwinds past every pcall to the
// callback, as budgets demand. Pending to-be-closed values of the frames an error unwinds are closed when the
// callback ends rather than at the pcall.
func luaPcall(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	next := c.Next()
	res := rt.NewTerminationWith(c, 0, true)
	if err := rt.Call(t, c.Arg(0), c.Etc(), res); err != nil {
		t.Push1(next, rt.BoolValue(false))
		t.Push1(next, rt.ErrorValue(err))
		return next, nil
	}
	t.Push1(next, rt.BoolValue(true))
	t.Push(next, res.Etc()...)
	return next, nil
}

// luaXpcall is xpcall on the same terms as luaPcall; the message handler runs after the error unwound.
func luaXpcall(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(2); err != nil {
		return nil, err
	}
	next := c.Next()
	res := rt.NewTerminationWith(c, 0, true)
	err := rt.Call(t, c.Arg(0), c.Etc(), res)
	if err == nil {
		t.Push1(next, rt.BoolValue(true))
		t.Push(next, res.Etc()...)
		return next, nil
	}
	v := rt.ErrorValue(err)
	if !c.Arg(1).IsNil() {
		if h, herr := rt.Call1(t, c.Arg(1), v); herr != nil {
			v = rt.ErrorValue(herr)
		} else {
			v = h
		}
	}
	t.Push1(next, rt.BoolValue(false))
	t.Push1(next, v)
	return next, nil
}

// luaSetmetatable installs a sealed copy of the metatable: its metamethods without __gc and __close, and
// __metatable pointing at the original, so getmetatable still returns what the script passed. Lua code never holds
// the copy, so it can never gain __close (whose handlers golua runs when a coroutine ends, outside any budget) or
// __gc. __index, __newindex, and __call that the original lacks at that moment are looked up in it when used, so
// filling a metatable after setmetatable works for them; other metamethods added later do not take effect.
func (x *Runtime) luaSetmetatable(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(2); err != nil {
		return nil, err
	}
	tbl, err := c.TableArg(0)
	if err != nil {
		return nil, err
	}
	if cur := tbl.Metatable(); cur != nil && cur != x.arrayMeta {
		if protected, _ := rt.RawGet(cur, x.sealKey).TryBool(); protected || rt.RawGet(cur, x.sealKey).IsNil() {
			return nil, errors.New("cannot change a protected metatable")
		}
	}
	if c.Arg(1).IsNil() {
		tbl.SetMetatable(nil)
		return c.PushingNext1(t.Runtime, c.Arg(0)), nil
	}
	meta, err := c.TableArg(1)
	if err != nil {
		return nil, err
	}
	sealed := x.r.NewTable()
	n := uint64(0)
	for k, v, ok := meta.Next(rt.NilValue); ok && !k.IsNil(); k, v, ok = meta.Next(k) {
		n++
		name, isString := k.TryString()
		if !isString || !strings.HasPrefix(name, "__") || name == "__gc" || name == "__close" {
			continue
		}
		x.r.SetTable(sealed, k, v)
	}
	t.RequireCPU(n)
	protected := !rt.RawGet(meta, rt.StringValue("__metatable")).IsNil()
	if !protected {
		x.r.SetTable(sealed, rt.StringValue("__metatable"), rt.TableValue(meta))
	}
	x.r.SetTable(sealed, x.sealKey, rt.BoolValue(protected))
	x.r.SetTable(sealed, x.origKey, rt.TableValue(meta))
	for name, fwd := range x.forwarders {
		if rt.RawGet(sealed, rt.StringValue(name)).IsNil() {
			x.r.SetTable(sealed, rt.StringValue(name), fwd)
		}
	}
	tbl.SetMetatable(sealed)
	return c.PushingNext1(t.Runtime, c.Arg(0)), nil
}

// sealBuiltins protects the metatables Lua code could otherwise reach and change: the strings' (getmetatable("")
// returns a stand-in whose __index is the string library, so adding string methods still works) and the arrays'.
func (x *Runtime) sealBuiltins() {
	x.sealKey = rt.UserDataValue(rt.NewUserData(&x.sealKey, nil))
	x.origKey = rt.UserDataValue(rt.NewUserData(&x.origKey, nil))
	x.forwarders = map[string]rt.Value{
		"__index":    rt.FunctionValue(x.goFn(x.forwardIndex, "__index", 2, false)),
		"__newindex": rt.FunctionValue(x.goFn(x.forwardNewIndex, "__newindex", 3, false)),
		"__call":     rt.FunctionValue(x.goFn(x.forwardCall, "__call", 1, true)),
	}
	if meta := x.r.RawMetatable(rt.StringValue("")); meta != nil {
		stand := x.r.NewTable()
		x.r.SetTable(stand, rt.StringValue("__index"), rt.RawGet(meta, rt.StringValue("__index")))
		x.r.SetTable(meta, rt.StringValue("__metatable"), rt.TableValue(stand))
	}
	x.arrayMeta = x.r.NewTable()
	x.r.SetTable(x.arrayMeta, rt.StringValue("__name"), rt.StringValue("array"))
	x.r.SetTable(x.arrayMeta, rt.StringValue("__metatable"), rt.StringValue("array"))
}

// original returns the metamethod name of the metatable a script passed to setmetatable for t.
func (x *Runtime) original(t rt.Value, name string) rt.Value {
	tbl, ok := t.TryTable()
	if !ok || tbl.Metatable() == nil {
		return rt.NilValue
	}
	orig, ok := rt.RawGet(tbl.Metatable(), x.origKey).TryTable()
	if !ok {
		return rt.NilValue
	}
	return rt.RawGet(orig, rt.StringValue(name))
}

func (x *Runtime) forwardIndex(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	h := x.original(c.Arg(0), "__index")
	if h.IsNil() {
		return c.PushingNext1(t.Runtime, rt.NilValue), nil
	}
	if _, ok := h.TryTable(); !ok {
		return callThrough(t, c, h, []rt.Value{c.Arg(0), c.Arg(1)})
	}
	v, err := rt.Index(t, h, c.Arg(1))
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(t.Runtime, v), nil
}

func (x *Runtime) forwardNewIndex(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	h := x.original(c.Arg(0), "__newindex")
	switch _, isTable := h.TryTable(); {
	case h.IsNil():
		tbl, err := c.TableArg(0)
		if err != nil {
			return nil, err
		}
		if err := x.r.SetTableCheck(tbl, c.Arg(1), c.Arg(2)); err != nil {
			return nil, err
		}
	case isTable:
		if err := rt.SetIndex(t, h, c.Arg(1), c.Arg(2)); err != nil {
			return nil, err
		}
	default:
		return callThrough(t, c, h, []rt.Value{c.Arg(0), c.Arg(1), c.Arg(2)})
	}
	return c.Next(), nil
}

func (x *Runtime) forwardCall(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	h := x.original(c.Arg(0), "__call")
	if h.IsNil() {
		return nil, errors.New("attempt to call a table value")
	}
	return callThrough(t, c, h, append([]rt.Value{c.Arg(0)}, c.Etc()...))
}

// callThrough calls f and continues the Go function's caller with f's results.
func callThrough(t *rt.Thread, c *rt.GoCont, f rt.Value, args []rt.Value) (rt.Cont, error) {
	res := rt.NewTerminationWith(c, 0, true)
	if err := rt.Call(t, f, args, res); err != nil {
		return nil, err
	}
	next := c.Next()
	t.Push(next, res.Etc()...)
	return next, nil
}

// maxCoroutines bounds the coroutines an extension keeps alive; the retained-memory estimate cannot see into
// their stacks.
const maxCoroutines = 64

// luaCreate is coroutine.create with a cap on live coroutines.
func (x *Runtime) luaCreate(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	f, err := c.CallableArg(0)
	if err != nil {
		return nil, err
	}
	for co := range x.coroutines {
		if co.Status() == rt.ThreadDead {
			delete(x.coroutines, co)
		}
	}
	if len(x.coroutines) >= maxCoroutines {
		return nil, fmt.Errorf("an extension keeps at most %d coroutines alive", maxCoroutines)
	}
	co := rt.NewThread(t.Runtime)
	co.Start(f)
	x.coroutines[co] = struct{}{}
	return c.PushingNext1(t.Runtime, rt.ThreadValue(co)), nil
}

// wrapSource replaces coroutine.wrap so that it creates its coroutine through the capped coroutine.create.
const wrapSource = `local create, resume, pack, unpack, err = coroutine.create, coroutine.resume, table.pack, table.unpack, error
coroutine.wrap = function(f)
  local co = create(f)
  return function(...)
    local r = pack(resume(co, ...))
    if not r[1] then err(r[2], 0) end
    return unpack(r, 2, r.n)
  end
end`

func (x *Runtime) luaClock(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	return c.PushingNext1(x.r, rt.FloatValue(x.clock.Now().Sub(x.start).Seconds())), nil
}

func (x *Runtime) luaTime(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if c.NArgs() > 0 && !c.Arg(0).IsNil() {
		return nil, errors.New("os.time takes no arguments here")
	}
	return c.PushingNext1(x.r, rt.IntValue(x.clock.Now().Unix())), nil
}

// moduleName is a module's name without a ".lua" suffix.
func moduleName(name string) string { return strings.TrimSuffix(name, ".lua") }

func (x *Runtime) luaRequire(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	v, err := x.require(t, moduleName(name))
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(x.r, v), nil
}

// require runs one of the extension's modules once and returns what it returned (true when nothing).
func (x *Runtime) require(t *rt.Thread, name string) (rt.Value, error) {
	if v, ok := x.loaded[name]; ok {
		return v, nil
	}
	clo, ok := x.modules[name]
	if !ok {
		return rt.NilValue, fmt.Errorf("module %q is not part of this extension", name)
	}
	if x.loading[name] {
		return rt.NilValue, fmt.Errorf("module %q requires itself", name)
	}
	x.loading[name] = true
	defer delete(x.loading, name)
	v, err := rt.Call1(t, rt.FunctionValue(clo), rt.StringValue(name))
	if err != nil {
		return rt.NilValue, err
	}
	if v.IsNil() {
		v = rt.BoolValue(true)
	}
	x.loaded[name] = v
	return v, nil
}

// safe is the compliance every Go function of the sandbox declares: it charges CPU and memory to the callback's
// context and does no IO, so it may run under budgets.
const safe = rt.ComplyCpuSafe | rt.ComplyMemSafe | rt.ComplyTimeSafe | rt.ComplyIoSafe

func (x *Runtime) goFn(f rt.GoFunctionFunc, name string, nArgs int, etc bool) *rt.GoFunction {
	g := x.r.NewGoFunction(f, name, nArgs, etc)
	g.SolemnlyDeclareCompliance(safe)
	return g
}

func (x *Runtime) setFn(t *rt.Table, name string, f rt.GoFunctionFunc, nArgs int, etc bool) {
	x.r.SetEnv(t, name, rt.FunctionValue(x.goFn(f, name, nArgs, etc)))
}
