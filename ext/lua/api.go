package lua

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// APIVersion is the extension API's version, wisp.api; it rises only for changes that break extensions.
const APIVersion = 1

// features are what wisp.has reports.
func features() []string { return []string{"scripts", "wait", "topics", "assistant"} }

// openAPI installs the wisp table.
func (x *Runtime) openAPI() {
	r := x.r
	w := x.r.NewTable()
	x.api = w
	fns := []struct {
		name string
		fn   rt.GoFunctionFunc
		n    int
		etc  bool
	}{
		{"has", x.luaHas, 1, false},
		{"now", x.luaNow, 0, false},
		{"width", x.luaWidth, 1, false},
		{"icon", x.luaIcon, 1, false},
		{"truncate", x.luaTruncate, 3, false},
		{"match", x.luaMatch, 4, false},
		{"array", x.luaArray, 1, false},
		{"require", x.luaRequire, 1, false},
		{"on", x.luaOn, 3, false},
		{"after", x.luaTimer(false), 2, false},
		{"every", x.luaTimer(true), 2, false},
		{"action", x.luaAction, 3, false},
		{"actions", x.luaActions, 0, false},
		{"bind", x.luaBind, 2, false},
		{"window", x.luaWindow, 0, false},
		{"area", x.luaArea, 0, false},
		{"focused", x.luaFocused, 0, false},
		{"focus", x.luaFocus, 1, false},
		{"pass_key", x.luaPassKey, 1, false},
		{"place", x.luaPlace, 3, false},
		{"unplace", x.luaUnplace, 1, false},
		{"band", x.luaBand, 1, false},
		{"layer", x.luaLayer, 1, false},
		{"box_frame", x.luaBoxFrame, 1, false},
		{"members", x.luaMembers, 0, false},
		{"status", x.luaStatus, 1, false},
		{"boxes", x.luaBoxes, 1, false},
		{"screen", x.luaScreen(false), 2, false},
		{"scrollback", x.luaScreen(true), 2, false},
		{"input", x.luaInput, 2, false},
		{"wait", x.luaWait, 2, false},
		{"start", x.luaStart, 1, false},
		{"respawn", x.luaRespawn, 1, false},
		{"stop", x.luaStop, 1, false},
		{"remove", x.luaRemove, 2, false},
		{"ack", x.luaAck, 2, false},
		{"suggest", x.luaSuggest, 2, false},
		{"pause", x.luaPause, 2, false},
		{"reduce", x.luaReduce, 1, false},
		{"pushed", x.luaPushed, 1, false},
		{"emit", x.luaEmit, 2, false},
		{"call", x.luaCall, 3, false},
	}
	for _, f := range fns {
		x.setFn(w, f.name, f.fn, f.n, f.etc)
	}
	setField(r, w, "api", rt.IntValue(APIVersion))
	if x.cfg.Group != "" {
		setField(r, w, "group", rt.StringValue(x.cfg.Group))
	}
	x.state = x.r.NewTable()
	x.stateRaw = "{}"
	setField(r, w, "state", rt.TableValue(x.state))
	// keyboard and allow change while the extension runs, so they are computed on every read.
	meta := x.r.NewTable()
	x.setFn(meta, "__index", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		k, _ := c.Arg(1).TryString()
		switch k {
		case "keyboard":
			return c.PushingNext1(x.r, rt.BoolValue(x.keyboard())), nil
		case "allow":
			return c.PushingNext1(x.r, x.allowTable()), nil
		}
		return c.PushingNext1(x.r, rt.NilValue), nil
	}, 2, false)
	setField(r, meta, "__metatable", rt.StringValue("locked"))
	w.SetMetatable(meta)
	env := r.GlobalEnv()
	setField(r, env, "wisp", rt.TableValue(w))
	if x.cfg.Launcher != nil {
		x.openLauncher()
	}
}

// authorize asks the authorizer whether the extension may perform a on t.
func (x *Runtime) authorize(ctx context.Context, a api.Action, t api.Target) error {
	return x.cfg.Authorizer.Authorize(ctx, x.cfg.Principal, a, t)
}

func (x *Runtime) luaHas(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	return c.PushingNext1(x.r, rt.BoolValue(slices.Contains(features(), name))), nil
}

func (x *Runtime) luaNow(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	return c.PushingNext1(x.r, rt.IntValue(x.clock.Now().Sub(x.start).Milliseconds())), nil
}

func (x *Runtime) luaArray(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	tb := x.r.NewTable()
	if c.NArgs() > 0 && !c.Arg(0).IsNil() {
		var err error
		if tb, err = c.TableArg(0); err != nil {
			return nil, err
		}
		if m := tb.Metatable(); m != nil && m != x.arrayMeta {
			return nil, errors.New("wisp.array: the table already has a metatable")
		}
	}
	x.markArray(tb)
	return c.PushingNext1(x.r, rt.TableValue(tb)), nil
}

// luaMatch is wisp.match(pattern, text [, init [, {icase = true}]]): a regular expression in linear time (RE2
// syntax). It returns the 1-based start and end of the match and its captures, or nil.
func (x *Runtime) luaMatch(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	pat, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	text, err := stringArg(c, 1)
	if err != nil {
		return nil, err
	}
	init := int64(1)
	if c.NArgs() > 2 && !c.Arg(2).IsNil() {
		if init, err = c.IntArg(2); err != nil {
			return nil, err
		}
	}
	if c.NArgs() > 3 && !c.Arg(3).IsNil() {
		opts, err := c.TableArg(3)
		if err != nil {
			return nil, err
		}
		if field(opts, "icase").AsBool() {
			pat = "(?i)" + pat
		}
	}
	if len(pat) > 4096 {
		return nil, errors.New("wisp.match: the pattern is longer than 4096 bytes")
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, fmt.Errorf("wisp.match: %v", err)
	}
	if init < 0 {
		init = max(int64(len(text))+init+1, 1)
	}
	if init < 1 {
		init = 1
	}
	if init > int64(len(text))+1 {
		return c.PushingNext1(x.r, rt.NilValue), nil
	}
	t.RequireCPU(uint64(len(text)-int(init)+1) * uint64(len(pat)+1))
	loc := re.FindStringSubmatchIndex(text[init-1:])
	if loc == nil {
		return c.PushingNext1(x.r, rt.NilValue), nil
	}
	off := int(init) - 1
	out := []rt.Value{rt.IntValue(int64(loc[0] + off + 1)), rt.IntValue(int64(loc[1] + off))}
	for i := 2; i+1 < len(loc); i += 2 {
		if loc[i] < 0 {
			out = append(out, rt.NilValue)
		} else {
			out = append(out, rt.StringValue(text[off+loc[i]:off+loc[i+1]]))
		}
	}
	return c.PushingNext(x.r, out...), nil
}

// keyboard reports whether this view may act: it holds the group's keyboard, or it shows a single session.
func (x *Runtime) keyboard() bool {
	if x.cfg.Group == "" {
		return x.cfg.Session != ""
	}
	return x.topics != nil && x.topics.keyboard
}

func (x *Runtime) allowTable() rt.Value {
	p := x.members.policy
	t := x.r.NewTable()
	for _, f := range []struct{ k, v, def string }{
		{"start", p.Start, "listed"}, {"read", p.Read, "screen"}, {"type", p.Type, "free"},
		{"manage", p.Manage, "remove"}, {"clipboard", string(p.Clipboard), "strip"},
	} {
		v := f.v
		if v == "" {
			v = f.def
		}
		setField(x.r, t, f.k, rt.StringValue(v))
	}
	return rt.TableValue(t)
}

func (x *Runtime) isMember(name string) bool {
	return slices.Contains(x.members.names(), name)
}

func (x *Runtime) luaMembers(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	list := x.r.NewTable()
	x.markArray(list)
	for i, n := range x.members.names() {
		x.r.SetTable(list, rt.IntValue(int64(i+1)), rt.StringValue(n))
	}
	return c.PushingNext1(x.r, rt.TableValue(list)), nil
}

// memberArg reads an optional member name; without one it is the front member (or the one session).
func (x *Runtime) memberArg(c *rt.GoCont, i int) (string, error) {
	if c.NArgs() > i && !c.Arg(i).IsNil() {
		return stringArg(c, i)
	}
	if x.cfg.Session != "" {
		if m := x.members.byID[x.cfg.Session]; m != nil {
			return m.name(), nil
		}
		return string(x.cfg.Session), nil
	}
	return x.cfg.Front, nil
}

func (x *Runtime) luaStatus(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := x.memberArg(c, 0)
	if err != nil {
		return nil, err
	}
	m := x.members.find(name)
	if m == nil {
		return c.PushingNext1(x.r, rt.NilValue), nil
	}
	return c.PushingNext1(x.r, x.members.status(m)()), nil
}

// luaBoxes is wisp.boxes([member]): the IDs of the boxes over a member, or over every member.
func (x *Runtime) luaBoxes(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	list := x.r.NewTable()
	x.markArray(list)
	var only string
	if c.NArgs() > 0 && !c.Arg(0).IsNil() {
		var err error
		if only, err = stringArg(c, 0); err != nil {
			return nil, err
		}
	}
	n := int64(0)
	for _, name := range x.members.names() {
		if only != "" && name != only {
			continue
		}
		m := x.members.find(name)
		if m == nil || m.info.Over == nil {
			continue
		}
		for _, id := range m.info.Over.Boxes {
			n++
			e := x.r.NewTable()
			setField(x.r, e, "id", rt.StringValue(string(id)))
			setField(x.r, e, "member", rt.StringValue(name))
			x.r.SetTable(list, rt.IntValue(n), rt.TableValue(e))
		}
	}
	return c.PushingNext1(x.r, rt.TableValue(list)), nil
}

// await runs work off the runtime's goroutine and continues the Lua call with the values its result returns. In
// the callback's own coroutine the callback suspends, so other callbacks run and the wait costs no budget; in a
// nested coroutine or while drawing it blocks within the callback's time budget.
func (x *Runtime) await(t *rt.Thread, c *rt.GoCont, work func(ctx context.Context) func() []rt.Value) (rt.Cont, error) {
	cb := x.cur
	if cb != nil && !cb.sync && cb.thread == t {
		if len(x.suspended) >= maxWaits {
			return c.PushingNext(x.r, fail("limit", fmt.Sprintf("an extension waits for at most %d answers at once", maxWaits))...), nil
		}
		cb.work = work
		vals, err := t.Yield(nil)
		if err != nil {
			cb.work = nil
			return nil, err
		}
		return c.PushingNext(x.r, vals...), nil
	}
	// Blocking here is part of the segment's wall time, which is charged once when the segment ends; golua cannot stop
	// a Go call, so the wait is bounded by what is left of the budget and the callback stopped once it is gone.
	used := func() time.Duration {
		if cb == nil {
			return 0
		}
		return cb.wall + time.Since(cb.began)
	}
	left := x.budget.Time - used()
	if left <= 0 {
		t.TerminateContext("time limit of %d exceeded", x.budget.Time.Milliseconds())
	}
	ctx, cancel := context.WithTimeout(x.ctx, left)
	defer cancel()
	res := work(ctx)
	if used() >= x.budget.Time {
		t.TerminateContext("time limit of %d exceeded", x.budget.Time.Milliseconds())
	}
	return c.PushingNext(x.r, res()...), nil
}

// maxWaits bounds the callbacks of one extension that wait for a server at the same time.
const maxWaits = 32

// act prepares a call on a member's session: it resolves the member, checks the keyboard (when acting) and the
// authorizer, and returns the session, or the Lua failure values.
func (x *Runtime) act(ctx context.Context, name string, a api.Action, acting bool) (wisp.Session, *member, []rt.Value) {
	if x.cfg.Service == nil {
		return nil, nil, fail("unsupported", "the extension has no service")
	}
	m := x.members.find(name)
	if m == nil {
		return nil, nil, fail("no_session", fmt.Sprintf("%q is not a member", name))
	}
	if acting && !x.keyboard() {
		return nil, nil, fail("refused", "this view does not hold the group's keyboard")
	}
	if err := x.authorize(ctx, a, api.Target{Session: m.info.ID, Group: m.info.Group}); err != nil {
		return nil, nil, failErr(err)
	}
	return x.cfg.Service.Session(m.info.ID), m, nil
}

func (x *Runtime) luaScreen(scrollback bool) rt.GoFunctionFunc {
	return func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		name, err := stringArg(c, 0)
		if err != nil {
			return nil, err
		}
		var v api.ViewSpec
		if c.NArgs() > 1 && !c.Arg(1).IsNil() {
			if err := x.decodeArg(c.Arg(1), &v); err != nil {
				return nil, err
			}
		}
		v.Scrollback = v.Scrollback || scrollback
		if x.members.policy.Read == "none" {
			return c.PushingNext(x.r, fail("refused", "the group's policy forbids reading screens")...), nil
		}
		s, _, f := x.act(x.ctx, name, api.ActionRead, false)
		if f != nil {
			return c.PushingNext(x.r, f...), nil
		}
		return x.await(t, c, func(ctx context.Context) func() []rt.Value {
			scr, err := s.Screen(ctx, v)
			return func() []rt.Value {
				if err != nil {
					return failErr(err)
				}
				if v.Format == api.FormatGrid {
					return ok1(x.encodeResult(scr))
				}
				return ok1(rt.StringValue(scr.Text))
			}
		})
	}
}

// luaInput is wisp.input([member], step): one input step ({text = ...}, {paste = ...}, {keys = {...}}, ...) with the
// guards the group's typing policy asks for; without a member it types into the one in front. It returns the
// input_seq.
func (x *Runtime) luaInput(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	stepAt := 1
	if _, isTable := c.Arg(0).TryTable(); isTable && c.NArgs() == 1 {
		stepAt = 0
	}
	name := ""
	var err error
	if stepAt == 0 {
		name, err = x.memberArg(c, c.NArgs())
	} else {
		name, err = x.memberArg(c, 0)
	}
	if err != nil {
		return nil, err
	}
	var step api.Step
	if err := x.decodeArg(c.Arg(stepAt), &step); err != nil {
		return nil, err
	}
	s, m, f := x.act(x.ctx, name, api.ActionInput, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	// A runtime that serves a group is one of its displays; one that serves a single session is not.
	b := api.Batch{Steps: []api.Step{step}, Display: x.cfg.Group != "" && x.cfg.Session == ""}
	no := false
	switch x.members.policy.Type {
	case "none":
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids typing")...), nil
	case "prompt":
		sh := m.info.Shell
		if step.Paste == "" || strings.ContainsAny(step.Paste, "\r\n") || sh == nil || sh.State != api.ShellPrompt {
			return c.PushingNext(x.r, fail("refused", "the group's policy allows one pasted line at a shell prompt")...), nil
		}
		b.Require = api.Require{Prompt: sh.PromptSeq, HiddenInput: &no}
	case "keys":
		seq := uint64(0)
		if m.info.Activity != nil {
			seq = m.info.Activity.InputSeq
		}
		b.Require = api.Require{InputSeq: &seq, HiddenInput: &no}
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		res, err := s.Input(ctx, b)
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			return ok1(rt.IntValue(int64(res.InputSeq)))
		}
	})
}

// luaWait is wisp.wait(member, until): it waits for a condition (the until body of the wire API) and returns the
// wait result. Under the read policy none it refuses a wait that asks for the screen, matches its text, or names the
// foreground program, and the result keeps only the outcome and the counters: no screen, command record, or alert
// hits.
func (x *Runtime) luaWait(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	var u api.Until
	if err := x.decodeArg(c.Arg(1), &u); err != nil {
		return nil, err
	}
	if x.members.policy.Read == "none" && readsScreen(u) {
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids reading screens")...), nil
	}
	s, _, f := x.act(x.ctx, name, api.ActionRead, false)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		res, err := s.Wait(ctx, u)
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			if x.members.policy.Read == "none" {
				// The policy may have been lowered while the wait ran.
				res.Screen, res.Command, res.Hits = nil, nil, nil
			}
			return ok1(x.encodeResult(res))
		}
	})
}

// readsScreen reports whether a wait asks for the screen or for what the program reports about itself: a view, or a
// condition on text or on the foreground program, whose outcome alone tells what status tables leave out.
func readsScreen(u api.Until) bool {
	if u.View != nil {
		return true
	}
	for _, c := range u.Any {
		for _, leaf := range append([]api.Condition{c}, c.All...) {
			if leaf.Text != "" || leaf.Regex != "" || leaf.Foreground != "" {
				return true
			}
		}
	}
	return false
}

// luaStart is wisp.start(member): it starts a listed member that is not running, or runs an ended one again.
func (x *Runtime) luaStart(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	spec, listed := x.members.listedSpec(name)
	switch {
	case x.cfg.Group == "" || !listed:
		return c.PushingNext(x.r, fail("refused", fmt.Sprintf("%q is not a listed member", name))...), nil
	case x.members.policy.Start == "none":
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids starting members")...), nil
	case x.cfg.Service == nil:
		return c.PushingNext(x.r, fail("unsupported", "the extension has no service")...), nil
	case !x.keyboard():
		return c.PushingNext(x.r, fail("refused", "this view does not hold the group's keyboard")...), nil
	}
	if m := x.members.find(name); m != nil {
		if running(m) {
			return c.PushingNext(x.r, fail("running", fmt.Sprintf("%q runs", name))...), nil
		}
		return x.luaRespawn(t, c)
	}
	if err := x.authorize(x.ctx, api.ActionRespawn, api.Target{Group: x.cfg.Group}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	svc, group := x.cfg.Service, x.cfg.Group
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		s, err := svc.Start(ctx, api.Spec{Group: group, Member: name, Program: spec.Program, Cols: spec.Cols, Rows: spec.Rows})
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			return ok1(rt.StringValue(string(s.ID())))
		}
	})
}

func (x *Runtime) luaRespawn(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if x.members.policy.Start == "none" {
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids starting members")...), nil
	}
	s, _, f := x.act(x.ctx, name, api.ActionRespawn, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		_, err := s.Respawn(ctx, api.RespawnOptions{})
		return doneValues(err)
	})
}

func (x *Runtime) luaStop(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if x.members.policy.Manage == "none" {
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids stopping members")...), nil
	}
	s, _, f := x.act(x.ctx, name, api.ActionStop, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		return doneValues(s.Stop(ctx, api.StopOptions{}))
	})
}

func (x *Runtime) luaRemove(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	var o api.RemoveOptions
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		if err := x.decodeArg(c.Arg(1), &o); err != nil {
			return nil, err
		}
	}
	if x.members.policy.Manage == "none" {
		return c.PushingNext(x.r, fail("refused", "the group's policy forbids removing members")...), nil
	}
	s, _, f := x.act(x.ctx, name, api.ActionRemove, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		return doneValues(s.Remove(ctx, o))
	})
}

// luaAck is wisp.ack(member [, shown]): shown holds the counters the view showed (seq, bell_count or bells,
// notification_count or notifications, hit_seq or hit); without it everything is acknowledged.
func (x *Runtime) luaAck(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	var a api.Ack
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		shown, err := c.TableArg(1)
		if err != nil {
			return nil, err
		}
		a = ackFrom(shown)
	}
	s, _, f := x.act(x.ctx, name, api.ActionAck, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		_, err := s.Ack(ctx, a)
		return doneValues(err)
	})
}

func ackFrom(t *rt.Table) api.Ack {
	num := func(names ...string) uint64 {
		for _, n := range names {
			if v, ok := field(t, n).TryInt(); ok && v > 0 {
				return uint64(v)
			}
		}
		return 0
	}
	return api.Ack{
		Seq:           num("seq"),
		Bells:         num("bells", "bell_count"),
		Notifications: num("notifications", "notification_count"),
		Hit:           num("hit", "hit_seq"),
	}
}

// luaReduce is wisp.reduce{start = ..., read = ..., type = ..., manage = ..., clipboard = ...}: it lowers the group's
// policy; a value that would raise it refuses the whole call. clipboard = false (or "off") means "strip". It needs
// the keyboard and the authorizer's control action on the group, and fires the allow event.
func (x *Runtime) luaReduce(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	tb, err := c.TableArg(0)
	if err != nil {
		return nil, err
	}
	var p api.GroupPolicy
	for k, v, ok := tb.Next(rt.NilValue); ok && !k.IsNil(); k, v, ok = tb.Next(k) {
		key, _ := k.TryString()
		if key == "clipboard" && (v.Type() == rt.BoolType && !v.AsBool() || v.Equals(rt.StringValue("off"))) {
			v = rt.StringValue("strip")
		}
		s, isString := v.TryString()
		if !isString {
			return nil, fmt.Errorf("wisp.reduce: %v must be a string", key)
		}
		switch key {
		case "start":
			p.Start = s
		case "read":
			p.Read = s
		case "type":
			p.Type = s
		case "manage":
			p.Manage = s
		case "clipboard":
			p.Clipboard = api.Clipboard(s)
		default:
			return nil, fmt.Errorf("wisp.reduce: unknown key %q", key)
		}
	}
	reducer, ok := x.cfg.Service.(wisp.PolicyReducer)
	switch {
	case x.cfg.Group == "":
		return c.PushingNext(x.r, fail("refused", "the extension has no group")...), nil
	case !ok:
		return c.PushingNext(x.r, fail("unsupported", "the service cannot lower a group's policy")...), nil
	case !x.keyboard():
		return c.PushingNext(x.r, fail("refused", "this view does not hold the group's keyboard")...), nil
	}
	if err := x.authorize(x.ctx, api.ActionControl, api.Target{Group: x.cfg.Group}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	group := x.cfg.Group
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		gi, err := reducer.ReduceGroup(ctx, group, p)
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			x.members.policy = gi.Policy
			x.fire("allow", "", func() []rt.Value { return []rt.Value{x.allowTable()} })
			return ok1(rt.BoolValue(true))
		}
	})
}

func doneValues(err error) func() []rt.Value {
	return func() []rt.Value {
		if err != nil {
			return failErr(err)
		}
		return ok1(rt.BoolValue(true))
	}
}
