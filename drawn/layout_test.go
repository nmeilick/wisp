package drawn

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// groupOf starts a group "ops" with the members logs and shell, each with a line of its own.
func groupOf(t *testing.T, f *fixture) (logs, shell *bridge) {
	t.Helper()
	logs = f.bridge(api.Spec{Group: "ops", Member: "logs", Cols: 60, Rows: 10})
	logs.print("LOGS LINE\r\n")
	shell = f.bridge(api.Spec{Group: "ops", Member: "shell", Cols: 60, Rows: 10})
	shell.print("SHELL LINE\r\n")
	return logs, shell
}

func sizesOf(b *bridge) []api.Resized {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.Resized(nil), b.sizes...)
}

// | puts the members side by side, the one with the keyboard in a heavy accent frame; each session is resized once,
// to the inside of its frame; a click on the other pane gives it the keyboard.
func TestSplitFramesFocusesOnClickAndResizesOnce(t *testing.T) {
	f := newFixture(t)
	logs, shell := groupOf(t, f)
	m := newMemTerm(t, 120, 30)
	done := attach(t, f.svc, m, Options{Group: "ops", Front: "logs", Quiet: true})
	m.waitText("LOGS LINE")
	waitFor(t, "the front member fitted to the window", func() bool { return len(sizesOf(logs)) > 0 })
	before := map[*bridge]int{logs: len(sizesOf(logs)), shell: len(sizesOf(shell))}

	m.typeKeys("\x11|")
	s := m.waitScreen("two framed panes", func(s string) bool {
		return strings.Contains(s, "┏━ logs") && strings.Contains(s, "╭─ shell") && strings.Contains(s, "SHELL LINE")
	})
	settle(m)
	// The area is 120 by 29 above the bar: two halves of 60 columns, less their frames.
	for _, b := range []*bridge{logs, shell} {
		got := sizesOf(b)[before[b]:]
		if len(got) != 1 || got[0].Cols != 58 || got[0].Rows != 27 {
			t.Fatalf("one layout change resized %s to %+v", b.sess.ID(), got)
		}
	}
	golden(t, "split", section("side by side 120x30", replayText(s)))
	if !strings.Contains(m.output(), "\x1b[?1000h") {
		t.Fatal("mouse reports are off with panes in frames")
	}

	m.typeKeys("\x1b[<0;90;10M\x1b[<0;90;10m")
	m.waitScreen("the accent frame on shell", func(s string) bool {
		return strings.Contains(s, "┏━ shell") && strings.Contains(s, "╭─ logs")
	})
	m.typeKeys("x")
	shell.waitTyped("x")
	if strings.Contains(logs.typedNow(), "x") {
		t.Fatal("a key after the click went to the member that had the keyboard before")
	}
	m.typeKeys("\x11z")
	m.waitScreen("zoomed", func(s string) bool { return !strings.Contains(s, "╭─ logs") })
	// The palette lists a layout once, as the menu key's entry, not again as the extension's label.
	m.typeKeys("\x11 side by")
	s = m.waitText("side by side")
	if strings.Contains(s, "Layout: side by side") {
		t.Fatalf("the palette lists the layout twice:\n%s", s)
	}
	m.typeKeys("\x1b\x1b\x1b")
	m.waitScreen("the menu closed", func(s string) bool { return !strings.Contains(s, "side by side") })
	m.typeKeys("\x11d")
	waitResult(t, done)
}

// g shows the side rail with the members, 18 columns wide, as 3 columns of icons in a window narrower than 100
// columns, and hides it again.
func TestRailShowsMembersAndNarrowsBelow100Columns(t *testing.T) {
	f := newFixture(t)
	groupOf(t, f)
	m := newMemTerm(t, 120, 20)
	done := attach(t, f.svc, m, Options{Group: "ops", Front: "logs", Quiet: true})
	m.waitText("LOGS LINE")
	m.typeKeys("\x11g")
	s := m.waitScreen("the rail", func(s string) bool { return strings.Contains(s, "members") && strings.Contains(s, "shell") })
	rows := strings.Split(s, "\n")
	if !strings.HasPrefix(rows[0], " members") || !strings.HasPrefix(rows[1], "▌ logs") || !strings.Contains(rows[1], "running") {
		t.Fatalf("the rail's rows:\n%s", s)
	}
	// The session's lines start after the rail's 18 columns.
	if r := []rune(rows[0]); len(r) < 27 || string(r[18:27]) != "LOGS LINE" {
		t.Fatalf("the session does not start beside the rail:\n%s", s)
	}
	m.resize(90, 20)
	m.waitScreen("the narrow rail", func(s string) bool {
		rows := strings.Split(s, "\n")
		return !strings.Contains(s, "members") && strings.HasPrefix(rows[0], "▌1") && strings.HasPrefix(rows[1], " 2")
	})
	m.typeKeys("\x11g")
	m.waitScreen("the rail hidden", func(s string) bool { return !strings.HasPrefix(s, "▌1") })
	m.typeKeys("\x11d")
	waitResult(t, done)
}

// replayText trims the right ends of a screen's lines, as goldens keep them.
func replayText(s string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(strings.TrimRight(l, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// A member placed with rows = "last:N" shows its last N rows, ending with the cursor's, keeps its size, and cannot be
// focused.
func TestPlacedLastRowsShowOnlyTheEnd(t *testing.T) {
	f := newFixture(t)
	logs := f.bridge(api.Spec{Group: "ops", Member: "logs", Cols: 60, Rows: 10})
	logs.print("LOG1\r\nLOG2\r\nLOG3\r\nLOG4\r\nLOG5")
	shell := f.bridge(api.Spec{Group: "ops", Member: "shell", Cols: 60, Rows: 10})
	shell.print("SHELL LINE\r\n")
	src := `
local said = "-"
wisp.band{edge = "top", size = 1}:draw(function(c) c:text(1, 1, "EXT " .. said) end)
wisp.action("go", function()
  wisp.place("logs", {col = 1, row = 1, cols = 40, rows = 5}, {rows = "last:2"})
  wisp.place("shell", {col = 1, row = 6, cols = 40, rows = 10})
  local _, code = wisp.focus("logs")
  said = tostring(code)
end)
wisp.bind("F2", "go")
`
	m := newMemTerm(t, 80, 20)
	done := attach(t, f.svc, m, Options{Group: "ops", Front: "shell", Quiet: true,
		Extensions: []Extension{{Name: "tail", Modules: []lua.Module{{Name: "tail", Source: src}}}}})
	m.waitText("SHELL LINE")
	m.typeKeys("\x1bOQ") // F2
	s := m.waitScreen("the last rows of logs", func(s string) bool {
		return strings.Contains(s, "EXT refused") && strings.Contains(s, "LOG4") && strings.Contains(s, "LOG5")
	})
	if strings.Contains(s, "LOG3") {
		t.Fatalf("more than the last two rows show:\n%s", s)
	}
	settle(m)
	if got := sizesOf(logs); len(got) != 0 {
		t.Fatalf("the mirrored member was resized: %+v", got)
	}
	m.typeKeys("x")
	shell.waitTyped("x")
	m.typeKeys("\x11d")
	waitResult(t, done)
}
