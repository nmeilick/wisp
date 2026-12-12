package drawn

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// scrollback returns the memory terminal's history and screen as text.
func (m *memTerm) scrollback() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	scr, err := m.vt.Screen(api.ViewSpec{Scrollback: true})
	if err != nil {
		m.t.Fatal(err)
	}
	return scr.Text
}

func TestNormalScreenWritesHistoryAndLeavingRowsIntoScrollback(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "log", Cols: 30, Rows: 6})
	for i := 1; i <= 12; i++ {
		b.print(fmt.Sprintf("old %d\r\n", i))
	}
	m := newMemTerm(t, 30, 7)
	m.vt.Write([]byte("shell before\r\n"))
	done := attach(t, f.svc, m, Options{Session: "log", History: 3, Quiet: true})
	m.waitText("#1 log")
	for i := 1; i <= 8; i++ {
		b.print(fmt.Sprintf("new %d\r\n", i))
	}
	m.waitText("new 8")
	want := []string{"shell before", "old 5", "old 6", "old 7", "old 8", "new 1", "new 2", "new 3"}
	defer func() {
		if t.Failed() {
			t.Logf("scrollback:\n%s", m.scrollback())
		}
	}()
	m.waitScreen("the rows in order in the scrollback", func(string) bool {
		s, at := m.scrollback(), 0
		for _, w := range want {
			i := strings.Index(s[at:], w+"\n")
			if i < 0 {
				return false
			}
			at += i + len(w)
		}
		return !strings.Contains(s, "old 4\n")
	})
	if strings.Contains(m.output(), "\x1b[?1049h") {
		t.Fatal("the view went to the alternate screen")
	}
	// A program on its own alternate screen is drawn on the terminal's.
	b.print("\x1b[?1049hFULLSCREEN")
	m.waitText("FULLSCREEN")
	waitFor(t, "the alternate screen", func() bool { return strings.Contains(m.output(), "\x1b[?1049h") })
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestScrollbackHonorsWithheldLinks(t *testing.T) {
	for _, withhold := range []Pass{0, PassLinks} {
		f := newFixture(t)
		b := f.bridge(api.Spec{Name: "links", Cols: 30, Rows: 5})
		b.print("\x1b]8;;https://example.test/\x1b\\history\x1b]8;;\x1b\\\r\n" + strings.Repeat("row\r\n", 5) + "last")
		m := newMemTerm(t, 30, 5)
		done := attach(t, f.svc, m, Options{Session: "links", NoBar: true, Quiet: true, History: 8, Withhold: withhold,
			Getenv: func(key string) string {
				if key == "TERM" {
					return "xterm-kitty"
				}
				return ""
			}})
		m.waitText("last")
		m.typeKeys("\x11d")
		waitResult(t, done)
		if !strings.Contains(m.scrollback(), "history") || strings.Contains(m.output(), "https://example.test/") != (withhold == 0) {
			t.Errorf("the history link did not follow Withhold=%d", withhold)
		}
	}
}

func TestLongHistoryIncludesNewestRows(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "long", Cols: 28, Rows: 6})
	b.print("first\r\n" + strings.Repeat("middle\r\n", api.MaxRows-1) + "newest\r\n" + strings.Repeat("visible\r\n", 5) + "end")
	m := newMemTerm(t, 28, 6)
	done := attach(t, f.svc, m, Options{Session: "long", History: api.MaxRows + 1, Quiet: true, NoBar: true})
	m.waitText("end")
	history := m.scrollback()
	m.typeKeys("\x11d")
	waitResult(t, done)
	if !strings.Contains(history, "first\nmiddle") || !strings.Contains(history, "middle\nnewest\nvisible") {
		t.Fatal("the terminal lost part of the history longer than one canvas")
	}
}

func TestOnePlacedMemberKeepsTerminalHistory(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Group: "ops", Member: "logs", Cols: 40, Rows: 8})
	b.print("older\r\n" + strings.Repeat("middle\r\n", 12) + "live")
	m := newMemTerm(t, 40, 8)
	src := `wisp.place("logs", {cols="100%",rows="100%"})
local l = wisp.layer{anchor="top-right", cols=5,rows=1}
l:draw(function(c) c:text(1,1,"READY") end)`
	done := attach(t, f.svc, m, Options{Group: "ops", Front: "logs", History: 20, NoBar: true, Quiet: true,
		Extensions: []Extension{{Name: "layout", Modules: []lua.Module{{Name: "layout", Source: src}}}}})
	m.waitText("READY")
	b.print("\r\n" + strings.Repeat("step\r\n", 10) + "last")
	m.waitText("last")
	if got := m.scrollback(); !strings.Contains(got, "older") || !strings.Contains(got, "live") || strings.Count(got, "READY") != 1 {
		t.Fatalf("the terminal lost the placed member's history or saved the overlay:\n%s", got)
	}
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestCursorOnlyOutputMovesTheDrawnCursor(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "edit", Cols: 20, Rows: 5})
	m := newMemTerm(t, 20, 5)
	done := attach(t, f.svc, m, Options{Session: "edit", Quiet: true, NoBar: true})
	b.print("abc")
	m.waitText("abc")
	waitFor(t, "the cursor after the text", func() bool { return m.cursor().Col == 4 })
	m.typeKeys("\x1b[D")
	b.waitTyped("\x1b[D")
	b.print("\x1b[D") // the program moves its cursor without changing any cell
	waitFor(t, "the cursor after a cursor-only change", func() bool { return m.cursor().Col == 3 })
	b.print("\x1b[?25l")
	waitFor(t, "the cursor hidden", func() bool { return !m.cursor().Visible })
	b.print("\x1b[?25h\x1b[C")
	waitFor(t, "the cursor restored on the right", func() bool { c := m.cursor(); return c.Visible && c.Col == 4 })
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestSessionsPassBellNotificationsClipboardAndTitle(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "fx", Policy: api.Policy{Clipboard: api.ClipboardAllow}})
	m := newMemTerm(t, 30, 8)
	done := attach(t, f.svc, m, Options{Session: "fx", Quiet: true, Title: true, Withhold: PassBell})
	m.waitText("#1 fx")
	b.print("\a\x1b]9;build done\a\x1b]52;c;SGk=\x1b\\\x1b]52;c;?\a\x1b]2;program title\aEND")
	m.waitText("END")
	waitFor(t, "the notification and the copy", func() bool {
		out := m.output()
		return strings.Contains(out, "\x1b]777;notify;wisp #1 fx;build done\x1b\\") &&
			strings.Contains(out, "\x1b]52;c;SGk=\x1b\\")
	})
	out := m.output()
	switch {
	case strings.Contains(out, "\a"):
		t.Fatal("a withheld bell reached the terminal")
	case strings.Contains(out, "52;c;?"):
		t.Fatal("a clipboard read reached the terminal")
	case strings.Contains(out, "program title"):
		t.Fatal("the program's window title reached the terminal")
	case !strings.HasPrefix(out, pasteOn+titlePush) || !strings.Contains(out, "\x1b]2;wisp: #1 fx\x1b\\"):
		t.Fatal("the view did not set the window title")
	}
	m.typeKeys("\x11d")
	waitResult(t, done)
	if !strings.HasSuffix(m.output(), titlePop) {
		t.Fatal("the old window title was not put back")
	}
}

func TestKittyKeyboardIsMirroredAndItsKeysRead(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "k"})
	m := newMemTerm(t, 40, 8)
	done := attach(t, f.svc, m, Options{Session: "k", Quiet: true})
	m.waitText("#1 k")
	b.print("\x1b[>3u")
	waitFor(t, "the flags pushed", func() bool { return strings.Contains(m.output(), "\x1b[>3u") })
	m.typeKeys("\x1b[97u\x1b[97;1:3u") // a, pressed and released, as the program asked
	b.waitTyped("\x1b[97u\x1b[97;1:3u")
	m.typeKeys("\x1b[113;5u\x1b[113;5:3u") // Ctrl-q opens the menu; its release stays with the view
	m.waitText("d detach")
	m.typeKeys("\x1b[100u\x1b[100;1:3u") // d
	waitResult(t, done)
	if strings.Contains(b.typedNow(), "113") || strings.Contains(b.typedNow(), "100") {
		t.Fatalf("the view's keys reached the session: %q", b.typedNow())
	}
	if !strings.Contains(m.output(), "\x1b[<u") {
		t.Fatal("the flags were not taken off the terminal's stack")
	}
}

func TestFocusGateDropsKeysUntilTheTerminalShowsTheMove(t *testing.T) {
	f := newFixture(t)
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	db := f.bridge(api.Spec{Group: "dev", Member: "db"})
	web.print("WEB\r\n")
	db.print("DB\r\n")
	src := `wisp.action("to_db", function() wisp.focus("db") end)
wisp.bind("F2", "to_db")`
	m := newMemTerm(t, 40, 10)
	m.noCPR = true
	done := attach(t, f.svc, m, Options{Group: "dev", Front: "web", Quiet: true,
		Extensions: []Extension{{Name: "keys", Modules: []lua.Module{{Name: "keys", Source: src}}}}})
	m.waitText("WEB")
	m.typeKeys("\x1bOQ") // F2
	m.waitText("DB")
	m.typeKeys("q")
	m.waitText("1 key dropped")
	if strings.Contains(db.typedNow()+web.typedNow(), "q") {
		t.Fatal("a key typed before the terminal confirmed the move reached a session")
	}
	// Without an answer the gate opens after a while.
	waitFor(t, "the gate open", func() bool { m.typeKeys("x"); return strings.Contains(db.typedNow(), "x") })
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestMenuHelpCardReadOnlyAndOneRowBar(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "m"})
	m := newMemTerm(t, 40, 12)
	done := attach(t, f.svc, m, Options{Session: "m", Quiet: true})
	m.waitText("#1 m")
	m.typeKeys("\x11?")
	m.waitText("read-only / take control")
	m.typeKeys("\x1b")
	m.waitScreen("the help card closed", func(s string) bool { return !strings.Contains(s, "take control") })
	m.waitText("d detach")
	m.typeKeys("r")
	// The notice does not fit beside the session's part: it is cut on the bar's one row.
	s := m.waitText("wisp: read-only")
	rows := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if last := rows[len(rows)-1]; !strings.Contains(last, "#1 m") || !strings.Contains(last, "RO") ||
		!strings.Contains(last, "…") || strings.Contains(rows[len(rows)-2], "read-only") {
		t.Fatalf("the bar's row:\n%s", s)
	}
	m.typeKeys("x")
	m.typeKeys("\x11\x11") // a double tap types the detach key, as the writer only
	m.typeKeys("\x11w")
	m.waitText("wisp: in control")
	m.typeKeys("\x11\x11")
	b.waitTyped("\x11")
	if strings.Contains(b.typedNow(), "x") {
		t.Fatal("a read-only view typed into the session")
	}
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestOtherSessionsRingAndNotifyWhenTheyNeedThePerson(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "front"})
	other := f.bridge(api.Spec{Name: "build"})
	m := newMemTerm(t, 40, 8)
	done := attach(t, f.svc, m, Options{Session: "front", Quiet: true, BellOthers: true, BackgroundNotify: true})
	m.waitText("#1 front")
	other.print("\a")
	waitFor(t, "the notification", func() bool {
		return strings.Contains(m.output(), "\a\x1b]777;notify;wisp;#2 build: bell\x1b\\")
	})
	m.typeKeys("\x11d")
	waitResult(t, done)
}
