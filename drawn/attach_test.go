package drawn

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	lua "github.com/nmeilick/wisp/ext/lua"
	"github.com/nmeilick/wisp/wisptest"
)

func TestAttachShowsTheSessionPassesKeysAndDetaches(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "build", Cols: 40, Rows: 10})
	b.print("hello from the program\r\n")
	m := newMemTerm(t, 40, 11)
	done := attach(t, f.svc, m, Options{Session: "build"})

	m.waitText("hello from the program")
	m.waitText("#1 build")
	m.typeKeys("ls\r")
	b.waitTyped("ls\r")
	// The bar takes one row, so the session is fitted to the rest of the window.
	waitFor(t, "the session fitted to the window", func() bool {
		in, err := b.sess.Status(ctxT(t))
		return err == nil && in.Terminal.Cols == 40 && in.Terminal.Rows == 10
	})

	m.typeKeys("\x11") // Ctrl-q opens the menu
	m.waitText("d detach")
	m.typeKeys("d")
	r := waitResult(t, done)
	if r.How != HowDetached || r.Code != 0 || r.Session != b.sess.ID() || r.Name != "build" {
		t.Fatalf("result %+v", r)
	}
	if !strings.Contains(m.output(), "wisp: detached from #1 build\x1b[0m\r\n") {
		t.Fatalf("no end line after the view: %q", m.output()[max(len(m.output())-80, 0):])
	}
	if in, _ := b.sess.Status(ctxT(t)); in.Clients != nil && in.Clients.Writer != nil {
		t.Fatalf("the writer role stayed: %+v", in.Clients)
	}
}

// colorTerm is a memTerm whose terminal answers the capability query with light colors (OSC 10 and 11), after the
// view took the writer role, as replies usually come.
type colorTerm struct{ *memTerm }

func (c colorTerm) Write(p []byte) (int, error) {
	n, err := c.memTerm.Write(p)
	if bytes.Contains(p, []byte("\x1b]10;?")) {
		c.in <- []byte("\x1b]10;rgb:1010/2020/3030\x1b\\\x1b]11;rgb:f5f5/f5f5/f0f0\x1b\\\x1b[?62;22c")
	}
	return n, err
}

// TestTheViewTellsTheSessionItsTerminalsColors checks that a drawn view passes the colors its terminal reported to
// the session it writes to, which answers the program's color queries with them.
func TestTheViewTellsTheSessionItsTerminalsColors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the program is a POSIX shell script")
	}
	f := newFixture(t)
	// The program asks for the background until the answer is the terminal's, then says so.
	script := `stty -icanon -echo min 0 time 2
while :; do
  printf '\033]11;?\033\\'
  case $(dd bs=64 count=1 2>/dev/null) in *f5f5/f5f5/f0f0*) printf '\nLI%sHT\n' G; exec sleep 30;; esac
done`
	s, err := f.svc.Start(ctxT(t), api.Spec{Name: "s", Cols: 40, Rows: 10, Program: api.Program{Argv: []string{"sh", "-c", script}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background(), api.StopOptions{Kill: true}) })
	m := newMemTerm(t, 40, 11)
	done := attachOn(t, f.svc, colorTerm{m}, Options{Session: "s"})
	m.waitText("LIGHT")
	m.typeKeys("\x11")
	m.waitText("d detach")
	m.typeKeys("d")
	waitResult(t, done)
}

func TestDetachKeyWithoutMenuAndProgramExit(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	m := newMemTerm(t, 30, 8)
	done := attach(t, f.svc, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true, DetachKey: "^B"})
	waitFor(t, "raw mode", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.raw
	})
	m.typeKeys("x\x02")
	b.waitTyped("x")
	if r := waitResult(t, done); r.How != HowDetached {
		t.Fatalf("result %+v", r)
	}
	if strings.Contains(b.typedNow(), "\x02") {
		t.Fatal("the detach key reached the session")
	}

	done = attach(t, f.svc, m, Options{Session: "a", Quiet: true})
	m.waitText("#1 a")
	b.exit(3)
	r := waitResult(t, done)
	if r.How != HowExited || r.Code != 3 {
		t.Fatalf("result after the program exited: %+v", r)
	}
}

func TestTapToSendSendsADoublePressAndDetachesOnOne(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	m := newMemTerm(t, 30, 8)
	done := attach(t, f.svc, m, Options{Session: "a", NoMenu: true, TapToSend: true, NoBar: true, Quiet: true,
		DetachKey: "^B"})
	m.typeKeys("x")
	b.waitTyped("x")
	m.typeKeys("\x02\x02")
	b.waitTyped("x\x02")
	select {
	case r := <-done:
		t.Fatalf("a double press ended the view: %+v", r)
	default:
	}
	m.typeKeys("\x02")
	if r := waitResult(t, done); r.How != HowDetached {
		t.Fatalf("result %+v", r)
	}
	if got := b.typedNow(); got != "x\x02" {
		t.Fatalf("the session got %q", got)
	}
}

func TestADisabledExtensionIsReportedAndNoticed(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "a"})
	m := newMemTerm(t, 80, 8)
	disabled := make(chan string, 1)
	done := attach(t, f.svc, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true,
		Extensions: []Extension{{Name: "spin", Modules: []lua.Module{{Name: "spin",
			Source: `wisp.every(10, function() while true do end end)`}}}},
		OnExtensionDisabled: func(name string, err error) {
			if !errors.Is(err, lua.ErrDisabled) {
				t.Errorf("the error does not say disabled: %v", err)
			}
			disabled <- name
		}})
	select {
	case name := <-disabled:
		if name != "spin" {
			t.Fatalf("disabled %q", name)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the host never heard of the disabled extension")
	}
	m.waitText("extension spin disabled")
	m.typeKeys("\x11")
	waitResult(t, done)
}

func TestEndWithEndsAGroupView(t *testing.T) {
	f := newFixture(t)
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	db := f.bridge(api.Spec{Group: "dev", Member: "db"})
	web.print("WEB\r\n")
	m := newMemTerm(t, 30, 8)
	done := attach(t, f.svc, m, Options{Group: "dev", EndWith: "dev/db", Quiet: true})
	m.waitText("WEB")
	db.exit(7)
	r := waitResult(t, done)
	if r.How != HowEnded || r.Code != 7 || r.Session != db.sess.ID() {
		t.Fatalf("result %+v", r)
	}
}

// KeepEnded keeps a group view on a member that ended, with its end in the bar. A member started again while
// another is in front takes the person's keys once they move back to it, and removing the last member ends the view.
func TestKeepEndedKeepsAGroupViewOnAnEndedMember(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	ctx := ctxT(t)
	start := func(member string) (wisp.Session, *wisptest.Session) {
		s, err := svc.Start(ctx, api.Spec{Group: "dev", Member: member, Program: api.Program{Argv: []string{"ssh", member}}})
		if err != nil {
			t.Fatal(err)
		}
		return s, svc.Script(s.ID())
	}
	ws, web := start("web")
	ds, db := start("db")
	web.Print("WEB\r\n")
	db.Print("DB\r\n")
	src := `
wisp.action("to_db", function() wisp.focus("db") end)
wisp.action("to_web", function() wisp.focus("web") end)
wisp.bind("F2", "to_db")
wisp.bind("F3", "to_web")
`
	m := newMemTerm(t, 40, 8)
	done := attach(t, svc, m, Options{Group: "dev", Front: "web", Quiet: true, KeepEnded: true,
		Extensions: []Extension{{Name: "keys", Modules: []lua.Module{{Name: "keys", Source: src}}}}})
	m.waitText("WEB")
	web.Exit(3)
	m.waitText("failed 3")
	m.typeKeys("\x1bOQ") // F2
	m.waitText("DB")
	if _, err := ws.Respawn(ctx, api.RespawnOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web running", func() bool { return web.Info().Process.State == api.StateRunning })
	m.typeKeys("\x1bOR") // F3
	m.waitScreen("web in front, running", func(scr string) bool {
		return strings.Contains(scr, "WEB") && !strings.Contains(scr, "failed 3")
	})
	m.typeKeys("z")
	waitFor(t, "the key in the started member", func() bool { return strings.Contains(string(web.Typed()), "z") })
	for _, x := range []struct {
		s      wisp.Session
		script *wisptest.Session
	}{{ws, web}, {ds, db}} {
		x.script.Exit(0)
		waitFor(t, "the member ended", func() bool { return x.script.Info().Process.State != api.StateRunning })
		if err := x.s.Remove(ctx, api.RemoveOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if r := waitResult(t, done); r.How != HowRemoved {
		t.Fatalf("result %+v", r)
	}
}

func TestExtensionDrawsABandAndMovesTheKeyboard(t *testing.T) {
	f := newFixture(t)
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	db := f.bridge(api.Spec{Group: "dev", Member: "db"})
	web.print("WEB\r\n")
	db.print("DB\r\n")
	src := `
local band = wisp.band{edge = "top", size = 1}
band:draw(function(c)
  local members = wisp.members()
  table.sort(members)
  c:text(1, 1, "EXT " .. table.concat(members, ","), "bold", "to_web")
end)
wisp.action("to_db", function() wisp.focus("db") end)
wisp.action("to_web", function() wisp.focus("web") end)
wisp.bind("F2", "to_db")
`
	m := newMemTerm(t, 40, 10)
	done := attach(t, f.svc, m, Options{Group: "dev", Front: "web", Quiet: true,
		Extensions: []Extension{{Name: "bar", Modules: []lua.Module{{Name: "bar", Source: src}}}}})
	m.waitText("EXT db,web")
	m.waitText("WEB")
	m.typeKeys("\x1bOQ") // F2
	m.waitText("DB")
	m.typeKeys("q")
	db.waitTyped("q")
	if strings.Contains(web.typedNow(), "q") {
		t.Fatal("the key went to the member that lost the keyboard")
	}
	// A click on the band's text runs its action.
	m.typeKeys("\x1b[<0;2;1M")
	m.waitText("WEB")
	m.typeKeys("w")
	web.waitTyped("w")
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.How != HowDetached || r.Session != web.sess.ID() {
		t.Fatalf("result %+v", r)
	}
}

// Alt chords an extension binds fire in each form a terminal sends them, and never reach the program.
func TestExtensionAltBindingsFire(t *testing.T) {
	f := newFixture(t)
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	db := f.bridge(api.Spec{Group: "dev", Member: "db"})
	web.print("WEB\r\n")
	db.print("DB\r\n")
	src := `
wisp.action("to_db", function() wisp.focus("db") end)
wisp.action("to_web", function() wisp.focus("web") end)
wisp.bind("M-d", "to_db")
wisp.bind("A-w", "to_web")
wisp.bind("C-M-d", "to_db")
wisp.bind("M-up", "to_web")
wisp.bind("M-!", "to_db")
`
	m := newMemTerm(t, 40, 10)
	done := attach(t, f.svc, m, Options{Group: "dev", Front: "web", Quiet: true,
		Extensions: []Extension{{Name: "alt", Modules: []lua.Module{{Name: "alt", Source: src}}}}})
	m.waitText("WEB")
	for _, step := range []struct{ keys, want string }{
		{"\x1bd", "DB"},          // Esc prefix
		{"\x1b[119;3u", "WEB"},   // kitty keyboard protocol
		{"\x1b[27;7;100~", "DB"}, // modifyOtherKeys, with Ctrl
		{"\x1b[1;3A", "WEB"},     // xterm's modifier parameter
		{"\x1b[49:33;4u", "DB"},  // kitty, Alt-Shift-1 with the shifted key
		{"\x1bw", "WEB"},
	} {
		m.typeKeys(step.keys)
		m.waitText(step.want)
	}
	m.typeKeys("q")
	web.waitTyped("q")
	if typed := web.typedNow() + db.typedNow(); strings.ContainsAny(typed, "dw\x1b") {
		t.Fatalf("a bound Alt chord reached a program: %q", typed)
	}
	m.typeKeys("\x11d")
	waitResult(t, done)
}

// The group's Type policy limits what extensions type on the person's behalf, never the person's own typing.
func TestThePersonTypesInAPromptGroup(t *testing.T) {
	f := newFixture(t)
	if _, err := f.svc.PutGroup(ctxT(t), "dev", api.GroupSpec{Policy: api.GroupPolicy{Type: "prompt"}}); err != nil {
		t.Fatal(err)
	}
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	src := `
local said = "-"
wisp.band{edge = "top", size = 1}:draw(function(c) c:text(1, 1, "EXT " .. said) end)
wisp.action("type", function()
  local _, code, msg = wisp.input({text = "e"})
  said = tostring(code) .. " " .. tostring(msg)
end)
wisp.bind("F2", "type")
`
	m := newMemTerm(t, 80, 10)
	done := attach(t, f.svc, m, Options{Group: "dev", Quiet: true, NoMenu: true,
		Extensions: []Extension{{Name: "typer", Modules: []lua.Module{{Name: "typer", Source: src}}}}})
	m.waitText("EXT -")
	m.typeKeys("q")
	web.waitTyped("q")
	m.typeKeys("\x1bOQ") // F2
	m.waitText("EXT refused the group's policy")
	if strings.Contains(web.typedNow(), "e") {
		t.Fatal("the extension typed past the group's policy")
	}
	m.close()
	waitResult(t, done)
}

func TestWindowResizeFitsTheSession(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "r"})
	m := newMemTerm(t, 40, 10)
	done := attach(t, f.svc, m, Options{Session: "r", Quiet: true})
	size := func(c, r int) func() bool {
		return func() bool {
			in, err := b.sess.Status(ctxT(t))
			return err == nil && in.Terminal.Cols == c && in.Terminal.Rows == r
		}
	}
	waitFor(t, "40x9", size(40, 9))
	m.resize(70, 20)
	waitFor(t, "70x19 after the window grew", size(70, 19))
	m.typeKeys("\x11d")
	waitResult(t, done)
	waitFor(t, "the size given back after detaching", size(api.DefaultCols, api.DefaultRows))
}

func TestAssistantKeysModule(t *testing.T) {
	m, err := AssistantKeys{Accept: "^G", Pause: "off"}.module("F10")
	if err != nil || m.Source != `return {accept = "Ctrl-G", dismiss = false, pause = false}` {
		t.Fatalf("module %q, %v", m.Source, err)
	}
	if _, err := (AssistantKeys{Dismiss: "x"}).module("Ctrl-Q"); err == nil {
		t.Fatal("a plain character became an assistant key")
	}
}
