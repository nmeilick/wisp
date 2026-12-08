package term

import (
	"encoding/binary"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestResizeOnAltScreenKeepsPrimarySeqs(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("one\r\ntwo\r\nthree")
	seq := f.Seq()
	f.write("\x1b[?1049hvim")
	if err := f.Resize(25, 5); err != nil {
		t.Fatal(err)
	}
	f.write("\x1b[?1049l")
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "" {
		t.Fatalf("primary rows counted as changed: %q", s.Text)
	}
}

func TestFullResetIsAChange(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("hello\r\nworld")
	w := f.wait(untilAny(api.Condition{Changed: true}))
	f.events = nil
	f.write("\x1bc")
	ch := eventsOf[Changed](f)
	if len(ch) != 1 || !slices.Contains(ch[0].Sections, api.SectionTerminal) || check(w) != api.OutcomeMet {
		t.Fatalf("reset not reported: %+v", ch)
	}
}

func TestResizeDuringSynchronizedOutputKeepsChange(t *testing.T) {
	f := newFixture(t, 20, 4)
	seq := f.Seq()
	f.write("\x1b[?2026hNEW TEXT")
	if err := f.Resize(30, 5); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "NEW TEXT" {
		t.Fatalf("held change lost: %q", s.Text)
	}
}

func TestIdleAlertDeadlineNeverPast(t *testing.T) {
	f := newFixture(t, 20, 4, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "a", When: api.Condition{All: []api.Condition{{Idle: ms(10)}, {HiddenInput: true}}}}}
	})
	f.clock.add(time.Second)
	if d := f.Deadline(); !d.IsZero() && !d.After(f.clock.now()) {
		t.Fatalf("deadline in the past: %v", d)
	}
}

func TestAllEvaluatesEveryLeaf(t *testing.T) {
	f := newFixture(t, 20, 3)
	f.write("Loading")
	w := f.wait(untilAny(api.Condition{All: []api.Condition{{Ended: true}, {Text: "Loading", Gone: true}}}))
	check(w)
	f.write("\r\x1b[Kdone")
	f.SetEnded()
	if got := check(w); got != api.OutcomeMet {
		t.Fatalf("gone inside all: %q", got)
	}
	g := newFixture(t, 20, 3)
	w = g.wait(untilAny(api.Condition{All: []api.Condition{{Text: "AAA"}, {Text: "BBB"}}}))
	g.write("AAA\r\n1\r\n2\r\n3\r\n")
	check(w)
	g.write("BBB")
	if check(w) != api.OutcomeMet {
		t.Fatal("text seen in history before the other leaf held was forgotten")
	}
}

func TestTextAlertsInLargeBursts(t *testing.T) {
	f := newFixture(t, 20, 4, func(o *Options) {
		o.HistoryTrack = 8
		o.Alerts = []api.Alert{{Name: "e", When: api.Condition{Text: "ERR"}}}
	})
	var b strings.Builder
	b.WriteString("ERR first\r\n")
	for range 50 {
		b.WriteString("x\r\n")
	}
	f.write(b.String())
	hits := f.Hits(0)
	if len(hits) != 1 || hits[0].Line != "ERR first" || hits[0].Region != api.HitScrollback {
		t.Fatalf("hits %+v", hits)
	}
}

func TestAltScreenShrinkKeepsPrimarySeqs(t *testing.T) {
	f := newFixture(t, 20, 6)
	f.write("l1\r\nl2\r\nl3\r\nl4\r\nl5\r\nl6")
	seq := f.Seq()
	f.write("\x1b[?1049hvim")
	if err := f.Resize(20, 3); err != nil {
		t.Fatal(err)
	}
	f.write("\x1b[?1049l")
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "" {
		t.Fatalf("reflowed primary rows counted as changed: %q", s.Text)
	}
}

func TestLateIdleAlertStillFires(t *testing.T) {
	f := newFixture(t, 20, 4, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "q", When: api.Condition{Idle: ms(100)}}}
	})
	f.clock.add(time.Second)
	f.Input("", false) // a call without an alert check, after the idle time passed
	if d := f.Deadline(); d.IsZero() {
		t.Fatal("overdue idle alert has no deadline")
	}
	if err := f.Tick(); err != nil || len(f.Hits(0)) != 1 {
		t.Fatalf("hits %+v", f.Hits(0))
	}
}

func TestScrollRegionStampsOnlyNewRows(t *testing.T) {
	for _, alt := range []string{"", "\x1b[?1049h"} {
		f := newFixture(t, 20, 6)
		f.write(alt + "\x1b[H\x1b[2J" + "title\r\na\r\nb\r\nc\r\nd\r\nstatus\x1b[2;5r\x1b[5;1H")
		seq := f.Seq()
		f.write("\r\nnew")
		s, _ := f.Screen(api.ViewSpec{Since: seq})
		if s.Text != "new" || len(s.LineRows) != 1 || s.LineRows[0] != 5 {
			t.Fatalf("alt=%q: since %q rows %v", alt, s.Text, s.LineRows)
		}
		if got := f.text(api.ViewSpec{}); got != "title\nb\nc\nd\nnew\nstatus" {
			t.Fatalf("screen %q", got)
		}
	}
}

func TestHistoryDroppedReflectsCurrentHistory(t *testing.T) {
	f := newFixture(t, 20, 4, func(o *Options) { o.ScrollbackLines = 100 })
	scroll := func(n int) {
		var b strings.Builder
		for i := range n {
			b.WriteString("line " + strconv.Itoa(i) + "\r\n")
		}
		f.write(b.String())
	}
	dropped := func(v api.ViewSpec) bool {
		s, err := f.Screen(v)
		if err != nil {
			t.Fatal(err)
		}
		return s.HistoryDropped
	}
	scroll(10)
	if dropped(api.ViewSpec{Scrollback: true}) {
		t.Fatal("dropped before the history reached its limit")
	}
	before := f.Seq()
	for range 50 {
		scroll(500)
	}
	if !dropped(api.ViewSpec{Scrollback: true}) || !dropped(api.ViewSpec{Since: before}) {
		t.Fatal("full history not reported")
	}
	if dropped(api.ViewSpec{Since: f.Seq()}) {
		t.Fatal("a since view of nothing lost reported a loss")
	}
	f.write("\x1b[3J")
	if dropped(api.ViewSpec{Scrollback: true}) {
		t.Fatal("an erased, empty history still reported as dropped")
	}
}

func TestTextAndIdleAlertFires(t *testing.T) {
	f := newFixture(t, 30, 4, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "stuck", When: api.Condition{All: []api.Condition{{Text: "Continue?"}, {Idle: ms(500)}}}}}
	})
	f.write("Continue? [y/n]")
	if len(f.Hits(0)) != 0 {
		t.Fatal("hit before the screen was idle")
	}
	if d := f.Deadline(); !d.Equal(f.clock.now().Add(500 * time.Millisecond)) {
		t.Fatalf("deadline %v", d)
	}
	f.clock.add(500 * time.Millisecond)
	if err := f.Tick(); err != nil {
		t.Fatal(err)
	}
	hits := f.Hits(0)
	if len(hits) != 1 || hits[0].Line != "Continue? [y/n]" || hits[0].Row != 1 {
		t.Fatalf("hits %+v", hits)
	}
	f.clock.add(time.Second)
	_ = f.Tick()
	if len(f.Hits(0)) != 1 {
		t.Fatal("hit again without the condition breaking")
	}
	f.write("\r\nother")
	f.clock.add(500 * time.Millisecond)
	_ = f.Tick()
	if len(f.Hits(0)) != 2 {
		t.Fatalf("no new hit after the screen was idle again: %+v", f.Hits(0))
	}
}

func TestSettleSeesWrittenRowsAfterScroll(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("a\r\nb\r\nc\r\nd")
	seq := f.Seq()
	// Edit a row, then scroll in the same write: the moved rows are skipped, the edited one is not.
	f.write("\x1b[2;1HB\x1b[4;2H\r\ne")
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "B\ne" {
		t.Fatalf("since %q", s.Text)
	}
	// A grid read while synchronized output holds the settle back must not hide the held edit.
	seq = f.Seq()
	f.write("\x1b[?2026h\x1b[1;1HX")
	if _, err := f.Screen(api.ViewSpec{Format: api.FormatGrid}); err != nil {
		t.Fatal(err)
	}
	f.write("\x1b[?2026l")
	if s, _ := f.Screen(api.ViewSpec{Since: seq}); s.Text != "X" {
		t.Fatalf("since after held grid read %q", s.Text)
	}
}

func TestRestoreVersion1KeepsHistoryDropped(t *testing.T) {
	f := newFixture(t, 20, 4, func(o *Options) { o.ScrollbackLines = 100 })
	for range 50 {
		f.write(strings.Repeat("line\r\n", 500))
	}
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite it as version 1 wrote it: a dropped flag instead of truncated and lost_seq, no enter seqs.
	engine, state, _, err := splitSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(state, &m); err != nil {
		t.Fatal(err)
	}
	m["dropped"] = m["truncated"]
	delete(m, "truncated")
	delete(m, "lost_seq")
	state, _ = json.Marshal(m)
	old := append([]byte(snapshotMagic+"\x01"), binary.AppendUvarint(nil, uint64(len(engine)))...)
	old = append(append(old, engine...), state...)
	r, err := Restore(old, Options{Now: f.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s, _ := r.Screen(api.ViewSpec{Scrollback: true})
	if !s.HistoryDropped {
		t.Fatal("version 1 dropped flag lost")
	}
}

func TestMixedAlertFollowsRotatedLines(t *testing.T) {
	f := newFixture(t, 20, 6, func(o *Options) {
		o.Alerts = []api.Alert{{Name: "e", When: api.Condition{All: []api.Condition{{Text: "ERR"}, {Idle: ms(1000)}}}}}
	})
	f.write("top\r\n\r\nERR1\r\nc\r\nd\r\nstatus\x1b[2;5r") // the row above ERR1 is blank, so the scroll changes no text
	f.clock.add(time.Second)
	_ = f.Tick()
	if len(f.Hits(0)) != 1 {
		t.Fatalf("hits %+v", f.Hits(0))
	}
	// A region scroll moves ERR1 up one row without changing any text: it must not count as due again.
	f.write("\x1b[5;1H\n")
	if d := f.Deadline(); !d.IsZero() && !d.After(f.clock.now()) {
		t.Fatalf("moved line left a due deadline %v", d)
	}
	_ = f.Tick()
	if len(f.Hits(0)) != 1 {
		t.Fatalf("moved line hit again: %+v", f.Hits(0))
	}
	// The row that took ERR1's old place hits when it comes to show the text. (ERR1 hits again too: the output
	// broke the idle part of its condition.)
	f.write("\x1b[3;1HERR2")
	f.clock.add(time.Second)
	_ = f.Tick()
	var lines []string
	for _, h := range f.Hits(1) {
		lines = append(lines, h.Line)
	}
	if !slices.Contains(lines, "ERR2") {
		t.Fatalf("hits %+v", f.Hits(0))
	}
}
