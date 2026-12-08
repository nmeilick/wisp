package term

import (
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func alertNames(f *fixture) []string {
	var out []string
	for _, h := range eventsOf[AlertHit](f) {
		out = append(out, strings.Join(h.Hit.Alerts, "+")+":"+h.Hit.Line)
	}
	return out
}

func TestAlerts(t *testing.T) {
	f := newFixture(t, 30, 5, func(o *Options) {
		o.Alerts = []api.Alert{
			{Name: "err", When: api.Condition{Regex: "error|fail", ICase: true}},
			{Name: "quiet", When: api.Condition{Idle: ms(1000)}},
			{Name: "prompt", When: api.Condition{Prompt: true}},
		}
	})
	f.write("Error one\r\nok\r\n")
	f.write("\x1b[1;1HError one!") // the same line still shows the text: no new hit
	f.write("\x1b[3;1HFAIL two")
	if got := strings.Join(alertNames(f), ","); got != "err:Error one,err:FAIL two" {
		t.Fatalf("hits %s", got)
	}
	hits := f.Hits(0)
	if len(hits) != 2 || hits[1].N != 2 || hits[1].Row != 3 || hits[1].Region != api.HitVisible || hits[1].Seq != f.Seq() {
		t.Fatalf("hit log %+v", hits)
	}
	// Idle alerts hit through Tick at their deadline.
	if d := f.Deadline(); !d.Equal(f.clock.now().Add(time.Second)) {
		t.Fatalf("deadline %v", d)
	}
	f.clock.add(time.Second)
	if err := f.Tick(); err != nil {
		t.Fatal(err)
	}
	f.write(bashCommand("x", "", "0"))
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07")
	got := alertNames(f)
	if len(got) != 4 || got[2] != "quiet:" || got[3] != "prompt:" {
		t.Fatalf("hits %v", got)
	}
	// A wait on an alert sees the hits after its start, or after after_hit.
	w := f.wait(untilAny(api.Condition{Alert: "err", AfterHit: 1}))
	r, done := w.Check()
	if !done || len(r.Hits) != 1 || r.Hits[0].N != 2 {
		t.Fatalf("alert wait %+v", r)
	}
	if info := f.Info(); info.Attention.Hit != 4 || strings.Join(info.Attention.Alerts, ",") != "err,quiet,prompt" {
		t.Fatalf("attention %+v", info.Attention)
	}
}

func TestAlertRateLimit(t *testing.T) {
	f := newFixture(t, 20, 30, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "x", When: api.Condition{Text: "X"}}}
	})
	for range 12 {
		f.write("X\r\n")
	}
	if n := len(f.Hits(0)); n != hitRate {
		t.Fatalf("%d hits", n)
	}
	f.clock.add(time.Second)
	f.write("X\r\n")
	hits := f.Hits(0)
	if last := hits[len(hits)-1]; last.Suppressed != 2 {
		t.Fatalf("suppressed %d", last.Suppressed)
	}
}

func TestResizeKeepsSeqs(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("alpha\r\nbeta")
	seq := f.Seq()
	if err := f.Resize(30, 6); err != nil {
		t.Fatal(err)
	}
	if f.Seq() == seq || f.Info().Activity.ResizeSeq != f.Seq() {
		t.Fatal("resize took no seq")
	}
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "" {
		t.Fatalf("resize changed lines: %q", s.Text)
	}
	if check(f.wait(untilAny(api.Condition{Changed: true, Since: seq}))) != "" {
		t.Fatal("changed held after a resize")
	}
}

func TestSynchronizedOutputHoldsSettle(t *testing.T) {
	f := newFixture(t, 20, 4)
	seq := f.Seq()
	f.write("\x1b[?2026hhalf")
	if f.Seq() != seq || !f.Pending() {
		t.Fatal("settled inside synchronized output")
	}
	f.write(" done\x1b[?2026l")
	if f.Seq() != seq+1 || f.Pending() || f.text(api.ViewSpec{}) != "half done" {
		t.Fatalf("seq %d pending %v", f.Seq(), f.Pending())
	}
	f.write("\x1b[?2026hstuck")
	f.clock.add(syncMax)
	if err := f.Tick(); err != nil || f.Pending() {
		t.Fatal("held output not settled at the limit")
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	f := newFixture(t, 30, 5, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "err", When: api.Condition{Text: "error"}}}
	})
	f.write("\x1b]2;title\x07\x1b]7;file:///src\x07\a")
	f.write(bashCommand("make", "an error\r\n", "2"))
	f.write("one\r\ntwo\r\nthree\r\nfour\r\nfive")
	seq := f.Seq()
	f.write("\x1b[1;1HX")
	n := f.Input("", false)
	f.SetHiddenInput(ptr(true))
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.Screen(api.ViewSpec{Since: seq, Scrollback: true})
	r, err := Restore(snap, Options{Now: f.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Seq() != f.Seq() || r.Offset() != f.Offset() || r.InputSeq() != n {
		t.Fatalf("counters %d/%d %d/%d", r.Seq(), f.Seq(), r.Offset(), f.Offset())
	}
	a, b := r.Info(), f.Info()
	if a.Terminal.Title != "title" || a.Terminal.Dir.Path != "/src" || a.Attention.Bells != 1 || a.Attention.Hit != 1 ||
		a.Shell.Commands != 1 || *a.Shell.LastExit != 2 || a.Shell != b.Shell && a.Shell.LastLine != b.Shell.LastLine ||
		a.Terminal.HiddenInput == nil {
		t.Fatalf("info %+v", a)
	}
	if c := r.Commands(0, 0); len(c) != 1 || c[0].Head != "an error" {
		t.Fatalf("commands %+v", c)
	}
	after, _ := r.Screen(api.ViewSpec{Since: seq, Scrollback: true})
	if after.Text != before.Text || after.Text != "Xne" {
		t.Fatalf("since after restore %q, before %q", after.Text, before.Text)
	}
	if got, _ := r.Screen(api.ViewSpec{Scrollback: true}); got.Text != f.text(api.ViewSpec{Scrollback: true}) {
		t.Fatalf("screen %q", got.Text)
	}
	// The restored terminal goes on working: output takes the next seq.
	if err := r.Write([]byte("!")); err != nil || r.Seq() != f.Seq()+1 {
		t.Fatalf("write after restore: %v seq %d", err, r.Seq())
	}
	if _, err := Restore([]byte("junk"), Options{}); err == nil {
		t.Fatal("junk restored")
	}
}

func TestRebuildAndCompactKeepState(t *testing.T) {
	f := newFixture(t, 20, 4)
	raw := "\x1b]2;t\x07hello\r\nworld"
	f.write(raw)
	seq := f.Seq()
	if err := f.Compact(); err != nil {
		t.Fatal(err)
	}
	if f.Seq() != seq || f.text(api.ViewSpec{}) != "hello\nworld" {
		t.Fatalf("compact: seq %d text %q", f.Seq(), f.text(api.ViewSpec{}))
	}
	if err := f.Rebuild([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if f.Seq() != seq+1 || f.text(api.ViewSpec{}) != "hello\nworld" || f.Info().Terminal.Title != "t" {
		t.Fatalf("rebuild: seq %d text %q", f.Seq(), f.text(api.ViewSpec{}))
	}
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "" {
		t.Fatalf("rebuild changed lines: %q", s.Text)
	}
	if len(f.replies) != 0 {
		t.Fatal("replay answered queries")
	}
}

func TestRedrawRecreatesScreen(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("h1\r\nh2\r\n\x1b[31mred\x1b[0m\r\nlast\x1b[2;2H")
	data, err := f.Redraw(10)
	if err != nil {
		t.Fatal(err)
	}
	g := newFixture(t, 20, 4)
	g.write(string(data))
	if a, b := g.text(api.ViewSpec{Scrollback: true}), f.text(api.ViewSpec{Scrollback: true}); a != b {
		t.Fatalf("redraw %q, want %q", a, b)
	}
	if a, b := g.cursor(), f.cursor(); a != b {
		t.Fatalf("cursor %+v, want %+v", a, b)
	}
}

func BenchmarkWrite(b *testing.B) {
	f := newFixture(b, 120, 40)
	var chunk strings.Builder
	for i := range 200 {
		chunk.WriteString("\x1b[32mINFO\x1b[0m line ")
		chunk.WriteString(strings.Repeat("x", i%60))
		chunk.WriteString("\r\n")
	}
	data := []byte(chunk.String())
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		if err := f.Write(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScreenPlain(b *testing.B) {
	f := newFixture(b, 120, 40)
	for i := range 40 {
		f.write(strings.Repeat(string(rune('a'+i%26)), 100) + "\r\n")
	}
	b.ResetTimer()
	for range b.N {
		if _, err := f.Screen(api.ViewSpec{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWriteLine is interactive output: a line or two per write, scrolling a full screen.
func BenchmarkWriteLine(b *testing.B) {
	f := newFixture(b, 120, 40)
	for i := range 40 {
		f.write(strings.Repeat("y", 80+i) + "\r\n")
	}
	data := []byte("\x1b[32mINFO\x1b[0m a line of output that scrolls the screen by one row\r\n")
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		if err := f.Write(data); err != nil {
			b.Fatal(err)
		}
	}
}

// benchWait measures a wait check after each write of lines rows of output over a long history, with a text
// condition that never holds.
func benchWait(b *testing.B, lines int) {
	f := newFixture(b, 120, 40, func(o *Options) { o.ScrollbackLines = 100000 })
	for i := range 5000 {
		f.write(strings.Repeat("h", 20+i%90) + "\r\n")
	}
	w, err := f.Wait(api.Until{Any: []api.Condition{{Text: "NEVER-SEEN"}}, Timeout: ms(600_000)})
	if err != nil {
		b.Fatal(err)
	}
	var chunk strings.Builder
	for i := range lines {
		chunk.WriteString("INFO a line of output that scrolls ")
		chunk.WriteString(strings.Repeat("x", (i*37)%150))
		chunk.WriteString("\r\n")
	}
	data := []byte(chunk.String())
	b.ResetTimer()
	for range b.N {
		if err := f.Write(data); err != nil {
			b.Fatal(err)
		}
		if _, done := w.Check(); done {
			b.Fatal("the wait ended")
		}
	}
}

// BenchmarkWaitCheckLine is interactive output: one line per write, each seen by a settle before it scrolls away.
func BenchmarkWaitCheckLine(b *testing.B) { benchWait(b, 1) }

// BenchmarkWaitCheckBurst is a burst of output: most rows scroll away before a settle sees them.
func BenchmarkWaitCheckBurst(b *testing.B) { benchWait(b, 200) }
