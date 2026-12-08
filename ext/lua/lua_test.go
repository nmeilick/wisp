package lua

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

func TestInfiniteLoopIsAbortedWithinBudget(t *testing.T) {
	x, _ := start(t, script(`
		wisp.action("spin", function() pcall(function() while true do end end) end)
		wisp.bind("F2", "spin")
	`))
	began := time.Now()
	_, err := x.Key(context.Background(), "F2", 0)
	if !errors.Is(err, ErrTimeBudget) {
		t.Fatalf("Key: %v, want a time budget error", err)
	}
	// The budget is 50 ms; the bound only catches a loop the budget never stopped, with room for a loaded machine.
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("the loop ran %v", d)
	}
}

func TestMemoryBombIsAborted(t *testing.T) {
	cfg := script(`
		wisp.action("bomb", function()
			local t = {}
			pcall(function() for i = 1, 1e9 do t[i] = string.rep("x", 1000) .. i end end)
		end)
		wisp.action("rep", function() return #string.rep("x", 1 << 34) end)
		wisp.bind("F2", "bomb")
		wisp.bind("F3", "rep")
	`)
	cfg.Budget.Time = time.Minute // only memory may stop these; wall time varies with the machine's load
	x, _ := start(t, cfg)
	for _, key := range []string{"F2", "F3"} {
		if _, err := x.Key(context.Background(), key, 0); !errors.Is(err, ErrMemoryBudget) {
			t.Fatalf("%s: %v, want a memory budget error", key, err)
		}
	}
}

func TestRepeatedViolationsDisableTheExtension(t *testing.T) {
	disabled := make(chan error, 1)
	cfg := script(`
		wisp.action("spin", function() while true do end end)
		wisp.bind("F2", "spin")
		wisp.every(20, function() end)
	`)
	cfg.Budget = Budget{Time: 5 * time.Millisecond}
	cfg.OnDisable = func(err error) { disabled <- err }
	x, done := start(t, cfg)
	for range 3 {
		_, _ = x.Key(context.Background(), "F2", 0)
	}
	if err := <-done; !errors.Is(err, ErrDisabled) || !errors.Is(err, ErrTimeBudget) {
		t.Fatalf("Run: %v, want disabled after time budget violations", err)
	}
	if err := <-disabled; !errors.Is(err, ErrDisabled) {
		t.Fatalf("OnDisable: %v", err)
	}
	if len(x.timers) != 0 {
		t.Fatalf("%d timers survived the disable", len(x.timers))
	}
}

func TestSandboxRefusesEscapes(t *testing.T) {
	x, _ := start(t, script(``))
	checks := map[string]string{
		`return io`:                    "nil",
		`return os.execute`:            "nil",
		`return os.getenv`:             "nil",
		`return debug`:                 "nil",
		`return package`:               "nil",
		`return dofile`:                "nil",
		`return loadfile`:              "nil",
		`return collectgarbage`:        "nil",
		`return string.dump`:           "nil",
		`return (load("\27Lua\84\0"))`: "nil",
		`return select(2, pcall(load, "x=1", "c", "b"))`: `load: only text chunks (mode "t") are allowed`,
		`return (load("return 1+1", "c", "t"))()`:        "2",
		// Metatables are sealed copies without __close or __gc, so no handler can run when a coroutine ends.
		`local mt = {__close = function() while true do end end}
		 local ok, err = pcall(function() local x <close> = setmetatable({}, mt) end)
		 return ok`: "false",
		`local mt = {}; local t = setmetatable({}, mt); mt.__close = print
		 return getmetatable(t) == mt and not pcall(function() local x <close> = t end)`: "true",
		`getmetatable("").__close = print; return pcall(function() local s <close> = "x" end)`: "false",
		`function string.shout(s) return s:upper() end; return ("hi"):shout()`:                 "HI",
		`local mt = {}; local o = setmetatable({}, mt); mt.__index = function(_, k) return k .. "!" end
		 local C = setmetatable({}, {}); getmetatable(C).__call = function(_, a) return a * 2 end
		 return o.hey .. C(21)`: "hey!42",
		`return getmetatable(wisp)`:                  "locked",
		`return pcall(require, "nothere")`:           "false",
		`return type(os.clock()) .. type(os.time())`: "numbernumber",
	}
	for src, want := range checks {
		got := eval(t, x, src)
		if len(got) == 0 || !strings.HasSuffix(got[0], want) {
			t.Errorf("%s: got %v, want %s", src, got, want)
		}
	}
}

func TestAbandonedGeneratorsAreReaped(t *testing.T) {
	x, _ := start(t, script(`
		function gen() return coroutine.wrap(function() for i = 1, 10 do coroutine.yield(i) end end) end
		function run() for v in gen() do if v == 2 then break end end end
	`))
	for range 3 {
		eval(t, x, `for i = 1, 30 do run() end`)
	}
	if n := len(x.coroutines); n > maxCoroutines {
		t.Fatalf("%d coroutines kept", n)
	}
}

func TestRetainedMemoryDisablesTheExtension(t *testing.T) {
	cfg := script(`hoard = {} for i = 1, 64 do hoard[i] = string.rep("x", 32 * 1024) .. i end`)
	cfg.Budget.Retained = 1 << 20
	cfg.Budget.Time = time.Minute
	_, done := start(t, cfg)
	if err := <-done; !errors.Is(err, ErrDisabled) || !errors.Is(err, ErrMemoryBudget) {
		t.Fatalf("Run: %v, want disabled for retained memory", err)
	}
}

func TestRequireLoadsOnlyTheExtensionsModules(t *testing.T) {
	cfg := Config{Modules: []Module{
		{Name: "main", Source: `lib = require("lib.lua"); again = wisp.require("lib")`},
		{Name: "lib.lua", Source: `count = (count or 0) + 1; return {n = 42}`},
	}}
	x, _ := start(t, cfg)
	if got := eval(t, x, `return lib.n, count, lib == again`); strings.Join(got, ",") != "42,1,true" {
		t.Fatalf("got %v", got)
	}
}

func TestMembersStatusAndScreen(t *testing.T) {
	svc := newFakeService("dev", "web", "db")
	svc.group.Members = []api.MemberSpec{{Member: "db", Program: api.Program{Argv: []string{"psql"}}}}
	svc.sessions["s1"].screenDelay = 120 * time.Millisecond // longer than the time budget: waiting costs none
	cfg := script(``)
	cfg.Service, cfg.Group, cfg.Front = svc, "dev", "web"
	x, _ := start(t, cfg)
	got := eval(t, x, `
		local m = wisp.members()
		local st = wisp.status()
		local ok, text = pcall(wisp.screen, "web")
		return table.concat(m, ","), st.member, st.state, st.cols, text, wisp.status("nope")
	`)
	want := "db,web|web|running|80|screen of web|nil"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestActingNeedsKeyboardAndAuthorization(t *testing.T) {
	svc := newFakeService("dev", "web")
	cfg := script(``)
	cfg.Service, cfg.Group = svc, "dev"
	cfg.Authorizer = deny(api.ActionStop)
	x, _ := start(t, cfg)
	if got := eval(t, x, `return wisp.input("web", {paste = "ls"})`); strings.Join(got, ",") != "nil,refused,this view does not hold the group's keyboard" {
		t.Fatalf("without keyboard: %v", got)
	}
	svc.topics.in <- api.GroupState{Displays: 1, Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })

	if got := eval(t, x, `return wisp.input("web", {paste = "ls"})`); got[0] != "1" {
		t.Fatalf("input: %v", got)
	}
	b := svc.sessions["s1"].inputs[0]
	if b.Steps[0].Paste != "ls" {
		t.Fatalf("batch %+v", b)
	}
	if got := eval(t, x, `return wisp.stop("web")`); strings.Join(got, ",") != "nil,forbidden,stop is not allowed" {
		t.Fatalf("stop: %v", got)
	}
	if svc.sessions["s1"].stopped {
		t.Fatal("a refused stop stopped the session")
	}
}

func TestTypingPolicyPromptGuardsInput(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.group.Policy.Type = "prompt"
	cfg := script(``)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })
	if got := eval(t, x, `return wisp.input("web", {text = "rm -rf /\n"})`); got[1] != "refused" {
		t.Fatalf("free text under prompt policy: %v", got)
	}
	eval(t, x, `return wisp.input("web", {paste = "ls"})`)
	if r := svc.sessions["s1"].inputs[0].Require; r.Prompt != 7 || r.HiddenInput == nil || *r.HiddenInput {
		t.Fatalf("require %+v", r)
	}
}

func TestMemberEvents(t *testing.T) {
	svc := newFakeService("dev", "web")
	cfg := script(`
		seen = {}
		for _, e in ipairs{"added", "status", "ended", "removed"} do
			wisp.on(e, function(st, member) seen[#seen + 1] = e .. ":" .. member .. ":" .. tostring(st.state) end)
		end
	`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	info := svc.sessions["s1"].info
	svc.live <- api.Upsert{ID: "s2", Session: api.SessionInfo{ID: "s2", Number: 2, Group: "dev", Member: "db",
		Process: &api.ProcessInfo{State: api.StateRunning}}}
	ended := info
	ended.Process = &api.ProcessInfo{State: api.StateEnded}
	svc.live <- api.Upsert{ID: "s1", Session: ended}
	svc.live <- api.Gone{ID: "s2", Reason: api.GoneRemoved}
	want := "added:db:running,ended:web:ended,removed:db:running"
	var got string
	waitFor(t, func() bool {
		got = eval(t, x, `return table.concat(seen, ",")`)[0]
		return got == want || len(got) > len(want)
	})
	if got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}

func TestTimersRunOnTheClock(t *testing.T) {
	clock := newFakeClock()
	cfg := script(`
		ticks, once = 0, 0
		local cancel = wisp.every(100, function() ticks = ticks + 1 end)
		wisp.after(250, function() once = once + 1; cancel() end)
	`)
	cfg.Clock = clock
	x, _ := start(t, cfg)
	for range 5 {
		clock.Advance(50 * time.Millisecond)
		eval(t, x, `return 1`) // let the fired timers run
	}
	if got := eval(t, x, `return ticks, once, wisp.now()`); strings.Join(got, ",") != "2,1,250" {
		t.Fatalf("ticks, once, now = %v", got)
	}
}

func TestTopicsPushCallAndEmit(t *testing.T) {
	svc := newFakeService("dev", "web")
	cfg := script(`
		got = nil
		wisp.on("push", "status", function(data) got = data.ready end)
		wisp.on("call", "sum", function(data) return {sum = data.a + data.b} end)
	`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	if got := eval(t, x, `return wisp.emit("hello", {})`); got[1] != "refused" {
		t.Fatalf("emit without keyboard: %v", got)
	}
	svc.topics.in <- api.GroupState{Keyboard: "me", Controllers: 1}
	svc.topics.in <- api.Push{Topic: "status", Data: jsontext.Value(`{"ready":true}`)}
	waitFor(t, func() bool { return eval(t, x, `return got, (wisp.pushed("status") or {}).ready`)[0] == "true" })

	svc.topics.in <- api.Call{Topic: "sum", ID: 9, Data: jsontext.Value(`{"a":2,"b":3}`)}
	r := (<-svc.topics.sent).(api.Reply)
	if r.ReplyTo != 9 || string(r.Data) != `{"sum":5}` {
		t.Fatalf("reply %+v", r)
	}
	if got := eval(t, x, `return wisp.emit("hello", wisp.array())`); got[0] != "true" {
		t.Fatalf("emit: %v", got)
	}
	if e := (<-svc.topics.sent).(api.Emit); e.Topic != "hello" || string(e.Data) != `[]` {
		t.Fatalf("emit frame %+v", e)
	}
}

func TestStateRoundTripsThroughTheStore(t *testing.T) {
	store := &memStore{data: []byte(`{"front":"db","n":[1,2]}`)}
	cfg := script(`wisp.state.count = (wisp.state.count or 0) + 1`)
	cfg.State = store
	x, _ := start(t, cfg)
	if got := eval(t, x, `return wisp.state.front, #wisp.state.n`); strings.Join(got, ",") != "db,2" {
		t.Fatalf("loaded state %v", got)
	}
	if got := string(store.get()); got != `{"count":1,"front":"db","n":[1,2]}` {
		t.Fatalf("saved %s", got)
	}
}

func TestLayersDrawBindAndClick(t *testing.T) {
	ui := newFakeUI()
	cfg := script(`
		picked = nil
		local list
		wisp.action("open", function()
			list = wisp.layer{anchor = "center", cols = 20, rows = 3, modal = true,
				on_close = function() picked = picked or "closed" end}
			list:draw(function(c)
				c:text(1, 1, "pick", "bold")
				c:text(2, 1, "one", "plain", "pick", "one")
			end)
			list:bind("Enter", "enter")
		end)
		wisp.action("pick", function(ev) picked = ev.arg .. "@" .. ev.row; list:close() end)
		wisp.action("enter", function(ev) picked = ev.key end)
		wisp.bind("F12", "open")
	`)
	cfg.UI = ui
	x, _ := start(t, cfg)
	ctx := context.Background()
	if ok, err := x.Key(ctx, "f12", 0); !ok || err != nil {
		t.Fatalf("F12: %v %v", ok, err)
	}
	id := ui.lastLayer
	c := newFakeCanvas(20, 3)
	if err := x.Draw(ctx, id, c); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.String(), "pick\none") || c.spans[1] != "one" {
		t.Fatalf("canvas %q spans %v", c.String(), c.spans)
	}
	if ok, _ := x.Key(ctx, "enter", id); !ok || eval(t, x, `return picked`)[0] != "enter" {
		t.Fatal("the layer's Enter binding did not run")
	}
	if err := x.Click(ctx, id, 1, 2, 3); err != nil {
		t.Fatal(err)
	}
	if got := eval(t, x, `return picked`); got[0] != "one@2" {
		t.Fatalf("picked %v", got)
	}
	if !ui.closed[id] {
		t.Fatal("layer:close did not close the layer in the view")
	}
}

// A draw function's own run asks for no redraw, so the view keeps every redraw it is asked for: one a callback asks
// for while the view still finishes a draw is never taken for the draw's own.
func TestDrawAsksForNoRedraw(t *testing.T) {
	ui := newFakeUI()
	cfg := script(``)
	cfg.UI = ui
	x, _ := start(t, cfg)
	eval(t, x, `l = wisp.layer{anchor = "center", cols = 5, rows = 1}; l:draw(function(c) c:text(1, 1, "x", "plain") end)`)
	before := ui.redraws.Load()
	if err := x.Draw(context.Background(), ui.lastLayer, newFakeCanvas(5, 1)); err != nil {
		t.Fatal(err)
	}
	if n := ui.redraws.Load() - before; n != 0 {
		t.Fatalf("a draw asked for %d redraws", n)
	}
	eval(t, x, `return 1`)
	if ui.redraws.Load() == before {
		t.Fatal("a callback after the draw asked for no redraw")
	}
}

func TestBoxFrameScriptDrawsTheBorder(t *testing.T) {
	cfg := Config{Modules: []Module{{Name: "box", Source: BoxSource()}}}
	x, _ := start(t, cfg)
	c := newFakeCanvas(30, 4)
	ok, err := x.DrawBoxFrame(context.Background(), c, BoxInfo{Title: "build", State: "running", Cols: 30, Rows: 4})
	if !ok || err != nil {
		t.Fatalf("DrawBoxFrame: %v %v", ok, err)
	}
	lines := strings.Split(c.String(), "\n")
	if !strings.HasPrefix(lines[0], "╭─ build ─") || !strings.HasSuffix(lines[0], "╮") ||
		!strings.Contains(lines[3], " running ") || !strings.HasPrefix(lines[1], "│") {
		t.Fatalf("frame:\n%s", c.String())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not hold")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLauncherListsSessionsAndQuits(t *testing.T) {
	svc := newFakeService("dev", "web", "db")
	svc.sessions["s1"].info.Name = "dev/web"
	ui := newFakeUI()
	host := &fakeLauncher{}
	cfg := Config{Name: "launcher", Modules: []Module{{Name: "launcher", Source: LauncherSource()}},
		Service: svc, UI: ui, Launcher: host}
	x, _ := start(t, cfg)
	ctx := context.Background()
	var text string
	waitFor(t, func() bool {
		eval(t, x, `return 1`)
		var all []string
		for _, id := range slices.Clone(ui.layers) {
			c := newFakeCanvas(80, 24)
			if err := x.Draw(ctx, id, c); err != nil {
				t.Fatalf("draw %d: %v", id, err)
			}
			all = append(all, c.String())
		}
		text = strings.Join(all, "\n")
		return strings.Contains(text, "dev/web")
	})
	if !strings.Contains(text, "2 sessions · 2 running") {
		t.Fatalf("launcher shows:\n%s", text)
	}
	if ok, err := x.Key(ctx, "q", 0); !ok || err != nil {
		t.Fatalf("q: %v %v", ok, err)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.quit != 0 {
		t.Fatalf("quit code %d", host.quit)
	}
}

func TestLauncherSortsSessionsByUrgencyWithMembersUnderTheirGroup(t *testing.T) {
	svc := newFakeService("dev", "web", "db")
	svc.group.Declared = true
	svc.sessions["s2"].info.Attention = &api.AttentionInfo{Assistant: api.AssistantInfo{Suggestion: &api.Suggestion{}}}
	svc.add("s3", "", "", 3).info.Shell = nil
	yes, zero, one, two := true, 0, 1, 2
	svc.add("s4", "", "", 4).info.Terminal.HiddenInput = &yes
	svc.add("s5", "", "", 5).info.Process = &api.ProcessInfo{State: api.StateEnded, Exit: &api.Exit{Code: &two}}
	svc.add("s6", "", "", 6).info.Shell.LastExit = &one
	svc.add("s7", "", "", 7).info.Process = &api.ProcessInfo{State: api.StateEnded, Exit: &api.Exit{Code: &zero}}
	cfg := Config{Name: "launcher", Modules: []Module{{Name: "launcher", Source: LauncherSource()}},
		Service: svc, UI: newFakeUI(), Launcher: &fakeLauncher{}}
	x, _ := start(t, cfg)
	got := eval(t, x, `
		local rows = launcher.pick(launcher.sessions(), launcher.groups(), "")
		local out = {}
		for _, r in ipairs(rows) do
			out[#out + 1] = tostring(r.key) .. (r.member and "m" or "") .. (r.s and (":" .. r.s.word) or "")
		end
		return table.concat(out, " ")`)
	want := "4:password? g:dev 2m:approve? 1m:prompt 5:failed 2 6:cmd ✗ 1 3:running 7:done"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("rows %q, want %q", got, want)
	}
}

func TestSessionLabelSaysWhatAnUnnamedSessionIs(t *testing.T) {
	numbers := map[api.ID]int{"under": 1}
	for _, tc := range []struct {
		in   api.SessionInfo
		want string
		auto bool
	}{
		{api.SessionInfo{Name: "api", Process: &api.ProcessInfo{Argv: []string{"bash"}}}, "api", false},
		{api.SessionInfo{Over: &api.OverInfo{Under: &api.Box{Session: "under"}}}, "box of #1", true},
		{api.SessionInfo{Process: &api.ProcessInfo{Argv: []string{"/usr/bin/htop", "-d", "5"}}}, "htop", true},
		{api.SessionInfo{}, "", false},
	} {
		if got, auto := sessionLabel(tc.in, numbers); got != tc.want || auto != tc.auto {
			t.Errorf("%+v: got %q %v, want %q %v", tc.in, got, auto, tc.want, tc.auto)
		}
	}
}

func TestBlockingInANestedCoroutineCountsAgainstTheBudget(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.sessions["s1"].screenDelay = 30 * time.Millisecond
	cfg := script(`
		wisp.action("read", function()
			coroutine.wrap(function() for i = 1, 4 do wisp.screen("web") end end)()
		end)
		wisp.bind("F2", "read")
	`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	if _, err := x.Key(context.Background(), "F2", 0); !errors.Is(err, ErrTimeBudget) {
		t.Fatalf("Key: %v, want a time budget error", err)
	}
}

func TestBlockedTimeIsChargedOnce(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.sessions["s1"].screenDelay = 110 * time.Millisecond
	cfg := script(`
		wisp.action("read", function()
			coroutine.wrap(function() wisp.screen("web") end)() -- blocks: charged
			for i = 1, 50000 do end -- enough VM ticks for golua's clock to see the block too
			wisp.screen("web") -- suspends: free
			coroutine.wrap(function() wisp.screen("web") end)()
			done = true
		end)
		wisp.bind("F2", "read")
	`)
	cfg.Service, cfg.Group = svc, "dev"
	cfg.Budget.Time = 300 * time.Millisecond // two blocks fit; counted twice, the first would leave too little
	x, _ := start(t, cfg)
	if _, err := x.Key(context.Background(), "F2", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return eval(t, x, `return done`)[0] == "true" })
}

func TestStateIsAStateTopicPush(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.group.Topics = []string{api.StateTopicPrefix + "test"}
	svc.group.Extensions = []api.ExtensionInfo{{Name: "test"}}
	svc.topics.in <- api.Push{Topic: api.StateTopicPrefix + "test", Data: jsontext.Value(`{"front":"web"}`)}
	cfg := script(`front = wisp.state.front`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	if got := eval(t, x, `return front`); got[0] != "web" {
		t.Fatalf("state at start: %v", got)
	}
	// A state another display pushes updates the table in place, so aliases see it.
	eval(t, x, `alias = wisp.state`)
	svc.topics.in <- api.Push{Topic: api.StateTopicPrefix + "test", Data: jsontext.Value(`{"front":"other"}`)}
	waitFor(t, func() bool { return eval(t, x, `return alias.front`)[0] == "other" })
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })
	eval(t, x, `wisp.state.front = "db"`)
	p := (<-svc.topics.sent).(api.Push)
	if p.Topic != api.StateTopicPrefix+"test" || string(p.Data) != `{"front":"db"}` {
		t.Fatalf("pushed %+v", p)
	}
}

func TestARefusedStatePushIsSentAgainWithTheKeyboard(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.group.Topics = []string{api.StateTopicPrefix + "test"}
	svc.group.Extensions = []api.ExtensionInfo{{Name: "test"}}
	cfg := script(``)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })
	eval(t, x, `wisp.state.front = "db"`)
	<-svc.topics.sent
	// The server refused the push before this view heard that the keyboard moved, and the keyboard comes back.
	svc.topics.in <- api.ErrorFrame{Error: api.Errorf(api.CodeRefused, "not the keyboard")}
	svc.topics.in <- api.GroupState{Keyboard: "other"}
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	select {
	case f := <-svc.topics.sent:
		if p, ok := f.(api.Push); !ok || string(p.Data) != `{"front":"db"}` {
			t.Fatalf("pushed %+v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refused state was never pushed again")
	}
}

func TestReduceLowersThePolicy(t *testing.T) {
	svc := newFakeService("dev", "web")
	cfg := script(`allowed = nil; wisp.on("allow", function(a) allowed = a.type end)`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })
	if got := eval(t, x, `return wisp.reduce{type = "prompt"}`); got[0] != "true" {
		t.Fatalf("reduce: %v", got)
	}
	waitFor(t, func() bool { return eval(t, x, `return allowed, wisp.allow.type`)[0] == "prompt" })
}

func TestWatchdogAbandonsAStuckCallback(t *testing.T) {
	svc := newFakeService("dev", "web")
	ui := &blockingUI{fakeUI: newFakeUI(), release: make(chan struct{})}
	cfg := script(`wisp.action("place", function() wisp.place("web") end); wisp.bind("F2", "place")`)
	cfg.Service, cfg.Group, cfg.UI = svc, "dev", ui
	cfg.Budget.Stuck = 100 * time.Millisecond
	x, done := start(t, cfg)
	began := time.Now()
	if _, err := x.Key(context.Background(), "F2", 0); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Key: %v, want the extension abandoned", err)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("Key returned after %v", d)
	}
	close(ui.release)
	if err := <-done; !errors.Is(err, ErrDisabled) {
		t.Fatalf("Run: %v", err)
	}
}

func TestBindingsTakeBothKeyNotations(t *testing.T) {
	cfg := script(`
		hit = ""
		wisp.action("a", function(ev) hit = hit .. ev.key .. ";" end)
		wisp.bind("C-u", "a")
		wisp.bind("Ctrl-B", "a")
		wisp.bind("<F2>", "a")
	`)
	cfg.UI = newFakeUI()
	x, _ := start(t, cfg)
	ctx := context.Background()
	for _, k := range []string{"Ctrl-U", "C-b", "F2"} {
		if ok, err := x.Key(ctx, k, 0); !ok || err != nil {
			t.Fatalf("%s: %v %v", k, ok, err)
		}
	}
	if got := eval(t, x, `return hit`)[0]; got != "Ctrl-U;C-b;F2;" {
		t.Fatalf("hit %q", got)
	}
	if ok, _ := x.Key(ctx, "Ctrl-X", 0); ok {
		t.Fatal("an unbound key ran an action")
	}
}

func TestAssistScriptAcceptsSuggestionsAndPauses(t *testing.T) {
	svc := newFakeService("", "web")
	sess := svc.sessions["s1"]
	// A bell is pending too, which turns the status table's attention into a word.
	sess.info.Attention = &api.AttentionInfo{Bells: 1, Assistant: api.AssistantInfo{
		Suggestion: &api.Suggestion{Text: "make test", By: "helper", At: time.Unix(1, 0)}}}
	ui := newFakeUI()
	cfg := Config{Name: "assistant", Modules: []Module{{Name: "assistant", Source: AssistSource()}}, Service: svc,
		Session: "s1", UI: ui}
	x, _ := start(t, cfg)
	c := newFakeCanvas(60, 1)
	if err := x.Draw(context.Background(), ui.lastLayer, c); err != nil || !strings.Contains(c.String(), "helper suggests: make test") {
		t.Fatalf("bar %q, %v", c.String(), err)
	}
	if ok, err := x.Key(context.Background(), "F9", 0); !ok || err != nil {
		t.Fatalf("accept key: %v %v", ok, err)
	}
	waitFor(t, func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return len(sess.inputs) == 1 && len(sess.patches) == 1
	})
	if in, p := sess.inputs[0], sess.patches[0]; in.Steps[0].Paste != "make test" || in.Assistant ||
		!p.Suggestion.Set || p.Suggestion.Value != (api.Suggestion{}) {
		t.Fatalf("accept typed %+v and patched %+v", in, p)
	}
	if ok, err := x.Key(context.Background(), "F12", 0); !ok || err != nil {
		t.Fatalf("pause key: %v %v", ok, err)
	}
	waitFor(t, func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return len(sess.patches) == 2 && sess.patches[1].Paused.Set && sess.patches[1].Paused.Value
	})
}

func TestAssistScriptFollowsTheFocusWithItsOwnKeys(t *testing.T) {
	svc := newFakeService("dev", "web", "db")
	svc.sessions["s2"].info.Attention = &api.AttentionInfo{Assistant: api.AssistantInfo{
		Suggestion: &api.Suggestion{Text: "VACUUM", At: time.Unix(1, 0)}}}
	ui := newFakeUI()
	ui.focus = "web"
	cfg := Config{Name: "assistant", Service: svc, Group: "dev", Keyboard: true, UI: ui, Modules: []Module{
		{Name: "assistant", Source: AssistSource()},
		{Name: "assistant_keys", Source: `return {accept = "F7", pause = false}`}}}
	x, _ := start(t, cfg)
	svc.topics.in <- api.GroupState{Keyboard: "me"}
	waitFor(t, func() bool { return eval(t, x, `return wisp.keyboard`)[0] == "true" })
	layers := func() (n int) {
		_ = x.do(context.Background(), func() { n = len(ui.layers) })
		return n
	}
	if n := layers(); n != 0 {
		t.Fatalf("a bar for web, which has no suggestion: %d layers", n)
	}
	eval(t, x, `wisp.focus("db")`)
	x.FocusMoved()
	waitFor(t, func() bool { return layers() == 1 })
	if ok, err := x.Key(context.Background(), "F12", 0); ok || err != nil {
		t.Fatalf("the pause key is off, yet F12 was taken: %v %v", ok, err)
	}
	if ok, err := x.Key(context.Background(), "F7", 0); !ok || err != nil {
		t.Fatalf("the accept key F7: %v %v", ok, err)
	}
}

func TestALoweredPolicyReachesARunningExtension(t *testing.T) {
	svc := newFakeService("dev", "web")
	cfg := script(`allowed = nil; wisp.on("allow", function(a) allowed = a.type end)`)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	svc.topics.in <- api.GroupState{Keyboard: "me", Policy: &api.GroupPolicy{Type: "none"}}
	waitFor(t, func() bool { return eval(t, x, `return allowed`)[0] == "none" })
	if got := eval(t, x, `return wisp.input("web", {paste = "ls"})`); got[1] != "refused" {
		t.Fatalf("input under type=none: %v", got)
	}
}

func TestTheWatchdogLeavesTheTimeBudgetFirst(t *testing.T) {
	if b := (Budget{Time: time.Second}).withDefaults(); b.Stuck < 2*time.Second {
		t.Fatalf("Stuck %v would abandon a callback before its %v time budget ends", b.Stuck, b.Time)
	}
}

// goneService knows no session: every events stream fails as for a session that ended and was removed.
type goneService struct{ wisp.Service }

func (goneService) Events(context.Context, api.EventFilter) (wisp.EventStream, error) {
	return nil, api.Errorf(api.CodeNoSession, "no such session")
}

func TestARuntimeOfAGoneSessionLogsNoWarning(t *testing.T) {
	var log bytes.Buffer
	cfg := script(``)
	cfg.Name, cfg.Authorizer, cfg.Service, cfg.Session = "assistant", allowAll(), goneService{}, "s1"
	cfg.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))
	x, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- x.Run(ctx) }()
	if _, err := x.Key(context.Background(), "F2", 0); err != nil {
		t.Fatalf("the runtime does not run: %v", err)
	}
	cancel()
	<-done
	canceled, stop := context.WithCancel(context.Background())
	stop()
	y, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := y.Run(canceled); err != nil {
		t.Fatalf("Run after the host gave up: %v", err)
	}
	if log.Len() > 0 {
		t.Fatalf("logged: %s", log.String())
	}
}

func TestReadPolicyNoneKeepsWaitsAndStatusFromTheScreen(t *testing.T) {
	svc := newFakeService("dev", "web")
	svc.group.Policy.Read = "none"
	cfg := script(``)
	cfg.Service, cfg.Group = svc, "dev"
	x, _ := start(t, cfg)
	waitFor(t, func() bool { return eval(t, x, `return wisp.allow.read`)[0] == "none" })
	status := `local st = wisp.status("web")
		return st.shell.state, st.shell.last_line, st.title, st.terminal.title, st.terminal.dir, st.process.foreground,
			st.process.argv[1], st.process.dir, st.member`
	for _, until := range []string{`{any = {{ended = true}}, view = {tail = 3}}`, `{any = {{text = "password"}}}`,
		`{any = {{all = {{prompt = true}, {regex = "^x"}}}}}`, `{any = {{foreground = "vim"}}}`} {
		if got := eval(t, x, `return wisp.wait("web", `+until+`)`); len(got) < 2 || got[1] != "refused" {
			t.Fatalf("wait %s under read none: %v", until, got)
		}
	}
	got := eval(t, x, `local r = wisp.wait("web", {any = {{ended = true}}, timeout_ms = 10})
		return r.outcome, r.met, r.seq, r.screen, r.command, r.hits`)
	if strings.Join(got, ",") != "met,0,9,nil,nil,nil" {
		t.Fatalf("a wait under read none returned %v", got)
	}
	if got := eval(t, x, status); strings.Join(got, ",") != "prompt,nil,nil,nil,nil,nil,sh,/srv,web" {
		t.Fatalf("the status under read none: %v", got)
	}
	// Under the default policy the same fields are there.
	other := newFakeService("dev", "web")
	cfg = script(``)
	cfg.Service, cfg.Group = other, "dev"
	y, _ := start(t, cfg)
	waitFor(t, func() bool { return eval(t, y, `return wisp.status("web") ~= nil`)[0] == "true" })
	if got := eval(t, y, status); got[1] != "$ secret" || got[2] != "notes.txt" || got[4] == "nil" || got[5] == "nil" {
		t.Fatalf("the status under read screen: %v", got)
	}
}
