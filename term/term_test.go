package term

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time             { return c.t }
func (c *clock) add(d time.Duration)        { c.t = c.t.Add(d) }
func newClock() *clock                      { return &clock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)} }
func ptr[T any](v T) *T                     { return &v }
func ms(n int) api.Duration                 { return api.Duration(time.Duration(n) * time.Millisecond) }
func untilAny(c ...api.Condition) api.Until { return api.Until{Any: c, Timeout: ms(10000)} }

type fixture struct {
	*Terminal
	tb      testing.TB
	clock   *clock
	events  []Event
	replies []byte
}

func newFixture(tb testing.TB, cols, rows int, mod ...func(*Options)) *fixture {
	tb.Helper()
	f := &fixture{tb: tb, clock: newClock()}
	opts := Options{Cols: cols, Rows: rows, Now: f.clock.now, ScrollbackLines: 1000,
		Sink: SinkFunc(func(e Event) { f.events = append(f.events, e) }), Reply: func(p []byte) { f.replies = append(f.replies, p...) }}
	for _, m := range mod {
		m(&opts)
	}
	t, err := New(opts)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { t.Close() })
	f.Terminal = t
	return f
}

func (f *fixture) write(s string) {
	f.tb.Helper()
	if err := f.Write([]byte(s)); err != nil {
		f.tb.Fatal(err)
	}
}

func (f *fixture) text(v api.ViewSpec) string {
	f.tb.Helper()
	s, err := f.Screen(v)
	if err != nil {
		f.tb.Fatal(err)
	}
	return s.Text
}

func (f *fixture) wait(u api.Until) *Waiter {
	f.tb.Helper()
	w, err := f.Wait(u)
	if err != nil {
		f.tb.Fatal(err)
	}
	return w
}

// check returns the outcome of a wait check, or "" while the wait goes on.
func check(w *Waiter) api.Outcome {
	r, done := w.Check()
	if !done {
		return ""
	}
	return r.Outcome
}

func eventsOf[T Event](f *fixture) []T {
	var out []T
	for _, e := range f.events {
		if v, ok := e.(T); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestWriteTracksSeqOffsetAndTimes(t *testing.T) {
	f := newFixture(t, 20, 5)
	s0 := f.Seq()
	f.clock.add(time.Second)
	f.write("hello")
	if f.Seq() != s0+1 || f.Offset() != 5 {
		t.Fatalf("seq %d offset %d", f.Seq(), f.Offset())
	}
	f.write("\x1b[1;1H") // cursor move only: no visible change
	if f.Seq() != s0+1 || f.Offset() != 11 {
		t.Fatalf("cursor move took a seq: %d", f.Seq())
	}
	info := f.Info()
	if !info.Activity.LastText.Equal(f.clock.now()) || info.Activity.Offset != 11 {
		t.Fatalf("activity %+v", info.Activity)
	}
	if got := f.text(api.ViewSpec{}); got != "hello" {
		t.Fatalf("screen %q", got)
	}
}

func TestRepliesGoToReply(t *testing.T) {
	f := newFixture(t, 20, 5)
	f.write("ab\x1b[6n")
	if string(f.replies) != "\x1b[1;3R" {
		t.Fatalf("replies %q", f.replies)
	}
}

func TestClipboardPolicy(t *testing.T) {
	for _, policy := range []api.Clipboard{"", api.ClipboardStrip, api.ClipboardAllow} {
		f := newFixture(t, 20, 5, func(o *Options) { o.Clipboard = policy })
		f.write("\x1b]52;c;aGVsbG8=\x07")
		got := eventsOf[Clipboard](f)
		if policy != api.ClipboardAllow {
			if len(got) != 0 {
				t.Fatalf("policy %q delivered %v", policy, got)
			}
			continue
		}
		if len(got) != 1 || string(got[0].Data) != "hello" || got[0].Location != "c" || got[0].Offset != 16 {
			t.Fatalf("policy allow: %+v", got)
		}
	}
}

func TestProgramMark(t *testing.T) {
	f := newFixture(t, 20, 5)
	f.write("ab\x1b]7770;mark;build done\x1b\\cd\x1b]7770;mark;" + strings.Repeat("x", 300) + "\x07")
	got := eventsOf[Marked](f)
	if len(got) != 1 || got[0].Mark.Label != "build done" || got[0].Mark.Offset != 26 || got[0].Mark.Source != api.MarkProgram {
		t.Fatalf("marks %+v", got)
	}
}

func TestTitleBellNotificationEvents(t *testing.T) {
	f := newFixture(t, 20, 5)
	f.write("\x1b]2;my\x01title\x07\a\x1b]9;done\x07\x1b]7;file://host/src\x07")
	if len(eventsOf[TitleChanged](f)) != 1 || len(eventsOf[Bell](f)) != 1 || len(eventsOf[Notified](f)) != 1 {
		t.Fatalf("events %+v", f.events)
	}
	info := f.Info()
	if info.Terminal.Title != "mytitle" || info.Attention.Bells != 1 || info.Attention.Notifications != 1 ||
		info.Terminal.Dir == nil || info.Terminal.Dir.Path != "/src" || info.Terminal.Dir.Host != "host" {
		t.Fatalf("info %+v %+v", info.Terminal, info.Attention)
	}
	ch := eventsOf[Changed](f)
	if _, last := f.events[len(f.events)-1].(Changed); len(ch) != 1 || !last {
		t.Fatalf("changed must come once, last: %+v", f.events)
	}
}

// bashPrompt is what bash with shell integration prints around one command.
func bashCommand(cmd, output string, exit string) string {
	return "\x1b]133;A\x07$ \x1b]133;B\x07" + cmd + "\r\n\x1b]133;C\x07" + output + "\x1b]133;D;" + exit + "\x07"
}

func TestShellMarksAndCommandRecords(t *testing.T) {
	f := newFixture(t, 40, 10)
	f.write("\x1b]7;file://h/home\x07")
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07")
	if info := f.Info(); info.Shell.State != api.ShellPrompt || info.Shell.PromptSeq != 1 {
		t.Fatalf("shell %+v", info.Shell)
	}
	w := f.wait(untilAny(api.Condition{CommandEnded: true}))
	f.clock.add(time.Second)
	f.write("ls -l\r\n\x1b]133;C\x07")
	if check(w) != "" {
		t.Fatal("command_ended held before the end")
	}
	f.clock.add(2 * time.Second)
	f.write("a.txt\r\nb.txt\r\n\x1b]133;D;2\x07")
	res, done := w.Check()
	if !done || res.Outcome != api.OutcomeMet || res.Command == nil {
		t.Fatalf("wait %+v", res)
	}
	c := res.Command
	if c.N != 1 || c.Line != "ls -l" || c.Exit == nil || *c.Exit != 2 || c.Head != "a.txt\nb.txt" || c.Dir != "/home" ||
		c.Duration != api.Duration(2*time.Second) || c.Cut || c.Guessed {
		t.Fatalf("record %+v", *c)
	}
	var phases []string
	for _, b := range eventsOf[CommandBoundary](f) {
		phases = append(phases, string(b.Mark.Phase))
	}
	if strings.Join(phases, " ") != "prompt start end" {
		t.Fatalf("phases %v", phases)
	}
	if got := f.Commands(0, 0); len(got) != 1 || got[0].N != 1 {
		t.Fatalf("commands %+v", got)
	}
	// The command line from OSC 133 C's cmdline wins over the screen.
	f.write(bashCommand("true", "", "0"))
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07x\r\n\x1b]133;C;cmdline=echo hi\x07hi\r\n\x1b]133;D;0\x07")
	if got := f.Commands(1, 0); got[0].Line != "echo hi" || got[0].N != 3 {
		t.Fatalf("record %+v", got[0])
	}
}

func TestCommandOutputCut(t *testing.T) {
	f := newFixture(t, 40, 10, func(o *Options) { o.CommandHead, o.CommandTail = 20, 20 })
	var out strings.Builder
	for i := range 50 {
		out.WriteString(strings.Repeat(string(rune('a'+i%26)), 5) + "\r\n")
	}
	f.write(bashCommand("gen", out.String(), "0"))
	c := f.Commands(1, 0)[0]
	if !c.Cut || !strings.HasPrefix(c.Head, "aaaaa\nbbbbb") || len(c.Head) > 20 || !strings.HasSuffix(c.Tail, "xxxxx") || len(c.Tail) > 20 {
		t.Fatalf("record head %q tail %q cut %v", c.Head, c.Tail, c.Cut)
	}
}

func TestViews(t *testing.T) {
	f := newFixture(t, 10, 4)
	f.write("one\r\ntwo\r\nthree\r\nfour\r\n0123456789abc")
	if got := f.text(api.ViewSpec{}); got != "three\nfour\n0123456789\nabc" {
		t.Fatalf("plain %q", got)
	}
	if got := f.text(api.ViewSpec{Unwrap: true}); got != "three\nfour\n0123456789abc" {
		t.Fatalf("unwrap %q", got)
	}
	if got := f.text(api.ViewSpec{Scrollback: true}); got != "one\ntwo\nthree\nfour\n0123456789\nabc" {
		t.Fatalf("scrollback %q", got)
	}
	if got := f.text(api.ViewSpec{Scrollback: true, Tail: 3}); got != "four\n0123456789\nabc" {
		t.Fatalf("tail %q", got)
	}
	if got := f.text(api.ViewSpec{Scrollback: true, Tail: 2, Unwrap: true}); got != "four\n0123456789abc" {
		t.Fatalf("tail unwrap %q", got)
	}
	if got := f.text(api.ViewSpec{Region: &api.Region{Row: 3, Col: 3, Rows: 2, Cols: 3}}); got != "234\nc" {
		t.Fatalf("region %q", got)
	}
	s, _ := f.Screen(api.ViewSpec{Scrollback: true, MaxBytes: 20})
	if !s.Cut || s.Text != "four\n0123456789\nabc" {
		t.Fatalf("cut %q %v", s.Text, s.Cut)
	}
	if s.Cursor.Row != 4 || s.Cursor.Col != 4 || s.Rows != 4 || s.Cols != 10 || s.Seq != f.Seq() {
		t.Fatalf("screen %+v", s)
	}
}

func TestViewSince(t *testing.T) {
	f := newFixture(t, 10, 4)
	f.write("aaa\r\nbbb\r\nccc")
	seq := f.Seq()
	f.write("\x1b[2;1Hxxx")
	s, err := f.Screen(api.ViewSpec{Since: seq})
	if err != nil {
		t.Fatal(err)
	}
	if s.Text != "xxx" || len(s.LineRows) != 1 || s.LineRows[0] != 2 {
		t.Fatalf("since %q %v", s.Text, s.LineRows)
	}
	// Rows keep their seqs when they scroll into the history.
	seq = f.Seq()
	f.write("\x1b[4;1Hnew1\r\nnew2\r\nnew3\r\n\r\n\r\n")
	s, _ = f.Screen(api.ViewSpec{Since: seq})
	if s.Text != "new1\nnew2\nnew3" || len(s.LineRows) != 3 || s.LineRows[0] != -1 || s.LineRows[2] != 1 {
		t.Fatalf("since after scroll %q %v", s.Text, s.LineRows)
	}
	s, _ = f.Screen(api.ViewSpec{Since: seq, MaxBytes: 9})
	if s.Text != "new2\nnew3" || !s.Cut {
		t.Fatalf("since cut %q %v", s.Text, s.Cut)
	}
}

// A plain scrollback view says each line's row, so a host finds the top visible row and the cursor after a clear,
// although the text leaves out the blank rows below the prompt.
func TestScrollbackViewLineRowsAfterClear(t *testing.T) {
	f := newFixture(t, 10, 4)
	f.write("0123456789abc\r\none\r\ntwo\r\nthree\r\nfour\r\nfive")
	f.write("\x1b[H\x1b[2J$ ")
	for _, c := range []struct {
		unwrap bool
		text   string
		rows   []int64
	}{
		{false, "0123456789\nabc\none\n$", []int64{-2, -1, 0, 1}},
		{true, "0123456789abc\none\n$", []int64{-2, 0, 1}},
	} {
		s, err := f.Screen(api.ViewSpec{Scrollback: true, Unwrap: c.unwrap})
		if err != nil {
			t.Fatal(err)
		}
		if s.Text != c.text || !slices.Equal(s.LineRows, c.rows) || s.Cursor.Row != 1 {
			t.Fatalf("unwrap %v: text %q rows %v cursor %+v", c.unwrap, s.Text, s.LineRows, s.Cursor)
		}
	}
}

// A program can move up to a row the last settle saw, rewrite it so it wraps, and scroll it away in one write; the
// history must take the row's wrap from the engine, not from that settle.
func TestHistoryWrapOfARowRewrittenAfterASettle(t *testing.T) {
	f := newFixture(t, 10, 3)
	f.write("abcdefghij\r\n")
	f.write("\x1b[A\rabcdefghijk\r\n1\r\n2\r\n3")
	s, err := f.Screen(api.ViewSpec{Scrollback: true, Unwrap: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.Text != "abcdefghijk\n1\n2\n3" || !slices.Equal(s.LineRows, []int64{-1, 1, 2, 3}) {
		t.Fatalf("text %q rows %v", s.Text, s.LineRows)
	}
}

// A view taken while synchronized output holds parsed output back sees the engine ahead of the tracker, here on the
// alternate screen; the wraps it reads there must not be kept for the history rows.
func TestHistoryWrapAfterAViewDuringHeldOutput(t *testing.T) {
	f := newFixture(t, 10, 3)
	f.write("r0\r\nr1\r\nr2\r\nr3\r\nr4\r\nr5")
	f.write("\x1b[?2026h\x1b[?1049hAAAAAAAAAAB\r\nCCCCCCCCCCD")
	_, _ = f.Screen(api.ViewSpec{Since: 1, Unwrap: true}) // may fail while held; what it reads is the point
	f.write("\x1b[?1049l\x1b[?2026l")
	s, err := f.Screen(api.ViewSpec{Scrollback: true, Unwrap: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.Text != "r0\nr1\nr2\nr3\nr4\nr5" || !slices.Equal(s.LineRows, []int64{-2, -1, 0, 1, 2, 3}) {
		t.Fatalf("text %q rows %v", s.Text, s.LineRows)
	}
}

func TestEveryTextViewSaysItsLineRows(t *testing.T) {
	f := newFixture(t, 10, 4)
	f.write("h1\r\nh2\r\na\r\nb\r\nc\r\nd")
	for _, c := range []struct {
		v    api.ViewSpec
		rows []int64
	}{
		{api.ViewSpec{}, []int64{1, 2, 3, 4}},
		{api.ViewSpec{Tail: 2}, []int64{3, 4}},
		{api.ViewSpec{Scrollback: true, MaxBytes: 5}, []int64{3, 4}},
		{api.ViewSpec{Region: &api.Region{Row: 2, Col: 1, Rows: 2, Cols: 5}}, []int64{2, 3}},
		{api.ViewSpec{Format: api.FormatVT, Scrollback: true}, []int64{-1, 0, 1, 2, 3, 4}},
		{api.ViewSpec{Format: api.FormatHTML, Scrollback: true}, []int64{-1, 0, 1, 2, 3, 4}},
	} {
		s, err := f.Screen(c.v)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.LineRows, c.rows) || strings.Count(s.Text, "\n")+1 != len(c.rows) {
			t.Errorf("%+v: text %q rows %v", c.v, s.Text, s.LineRows)
		}
	}
}

func TestColoredOutputFormats(t *testing.T) {
	f := newFixture(t, 20, 3)
	f.write("\x1b[1;31merror\x1b[0m ok \x1b[38;2;1;2;3m日\x1b[0m\x1b]8;;http://x\x1b\\ln\x1b]8;;\x1b\\")
	vtText := f.text(api.ViewSpec{Format: api.FormatVT})
	if !strings.Contains(vtText, "\x1b[") || !strings.Contains(vtText, "error") {
		t.Fatalf("vt %q", vtText)
	}
	if html := f.text(api.ViewSpec{Format: api.FormatHTML}); !strings.Contains(html, "error") || !strings.Contains(html, "<") {
		t.Fatalf("html %q", html)
	}
	s, err := f.Screen(api.ViewSpec{Format: api.FormatGrid})
	if err != nil || s.Grid == nil || len(s.Grid.Lines) != 1 {
		t.Fatalf("grid %+v %v", s.Grid, err)
	}
	runs := s.Grid.Lines[0].Runs
	st := s.Grid.Styles
	if len(runs) != 4 || runs[0].Text != "error" || !st[runs[0].Style].Bold || st[runs[0].Style].Fg != api.PaletteColor(1) ||
		runs[1].Text != " ok " || runs[1].Style != 0 || runs[2].Text != "日" || runs[2].Cells != 2 || runs[2].Col != 10 ||
		st[runs[2].Style].Fg != api.RGB(1, 2, 3) || runs[3].Col != 12 || st[runs[3].Style].Link != "http://x" {
		t.Fatalf("runs %+v styles %+v", runs, st)
	}
}

func TestGridScrollback(t *testing.T) {
	f := newFixture(t, 10, 2)
	f.write("h1\r\nh2\r\nh3\r\nv1\r\nv2")
	s, _ := f.Screen(api.ViewSpec{Format: api.FormatGrid, Scrollback: true})
	var rows []string
	for _, l := range s.Grid.Lines {
		rows = append(rows, l.Runs[0].Text)
	}
	if strings.Join(rows, ",") != "h1,h2,h3,v1,v2" || s.Grid.Lines[0].Row != -2 || s.Grid.Lines[4].Row != 2 {
		t.Fatalf("grid %+v", s.Grid.Lines)
	}
	// Reading the history leaves nothing to report as changed.
	seq := f.Seq()
	f.write("")
	if f.Seq() != seq {
		t.Fatal("grid read took a seq")
	}
}

func TestAltScreen(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("$ vim\r\n")
	w := f.wait(untilAny(api.Condition{AltScreen: ptr(true)}))
	f.write("\x1b[?1049h\x1b[2J\x1b[H~\r\n~\r\n\x1b[4;1H\"f\" 0L")
	if check(w) != api.OutcomeMet || !f.AltScreen() {
		t.Fatal("alt screen not seen")
	}
	if m := eventsOf[ModeChanged](f); len(m) == 0 || !m[len(m)-1].Mode.AltScreen {
		t.Fatalf("mode events %+v", m)
	}
	seq := f.Seq()
	f.write("\x1b[?1049l")
	if f.AltScreen() || f.text(api.ViewSpec{}) != "$ vim" || f.Seq() == seq {
		t.Fatalf("after exit %q", f.text(api.ViewSpec{}))
	}
	// The primary rows kept their seqs: nothing on them changed after seq.
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "" {
		t.Fatalf("since %q", s.Text)
	}
}

func TestCursorLineEndsAtTheCursor(t *testing.T) {
	tm, err := New(Options{Cols: 40, Rows: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close()
	// A split pane: the prompt left, a log on the right, the cursor after the prompt.
	if err := tm.Write([]byte("Passwort:       │ kernel: up\x1b[1;11H")); err != nil {
		t.Fatal(err)
	}
	if got := tm.CursorLine(); got != "Passwort:" {
		t.Fatalf("CursorLine = %q", got)
	}
}
