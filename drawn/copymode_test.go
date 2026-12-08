package drawn

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// historyScreen returns a grid screen of cols by rows with n rows of history above it; row i (from 0, oldest first)
// holds text(i).
func historyScreen(cols, rows, n int, text func(i int) string) *api.Screen {
	g := &api.Grid{Styles: []api.Style{{}, {Fg: api.PaletteColor(2)}}}
	for i := range n + rows {
		g.Lines = append(g.Lines, api.GridLine{Row: int64(i - n + 1), Runs: []api.GridRun{{Col: 1, Text: text(i), Style: i % 2}}})
	}
	return &api.Screen{Format: api.FormatGrid, Grid: g, Cols: cols, Rows: rows}
}

// TestCopyModeGolden keeps copy mode at 120 columns through a terminal engine: the rows around the current match, the
// other matches tinted, and the prompt.
func TestCopyModeGolden(t *testing.T) {
	v := lineView(t, 120, 16, Options{Session: "api", Bar: BarAlways})
	scr := historyScreen(120, 10, 40, func(i int) string {
		if i%7 == 3 {
			return fmt.Sprintf("%03d deploy step failed: error %d (see error log)", i, i)
		}
		return fmt.Sprintf("%03d deploy step ok", i)
	})
	c := &v.copy
	*c = copyMode{on: true, id: "s-api", loaded: true, editing: true, height: 14}
	c.addLayers(v.comp)
	c.setSnapshot(scr)
	c.top = len(c.lines) - c.height
	c.query = "ERROR"
	v.searchCopy()
	area := compose.Rect{Cols: 120, Rows: 15}
	v.drawCopyIn(area)
	_, live := renderLines(t, v, time.Unix(1000, 0))
	if !strings.Contains(live, "14 of 14") {
		t.Fatalf("the prompt does not count 14 matches:\n%s", live)
	}
	c.editing = false
	v.stepCopy(-1)
	v.stepCopy(-1)
	v.drawCopyIn(area)
	out, stepped := renderLines(t, v, time.Unix(1000, 0))
	if len(out) > 8000 {
		t.Fatalf("a copy mode frame cost %d bytes", len(out))
	}
	// Row 38 shows at y 2: its second "error" is the current match, its first another one.
	f, err := v.comp.Compose()
	if err != nil {
		t.Fatal(err)
	}
	line := "038 deploy step failed: error 38 (see error log)"
	cur, other := f.At(strings.LastIndex(line, "error"), 2).Style, f.At(strings.Index(line, "error"), 2).Style
	if cur.Bg != v.theme.Style(compose.TokPillWarn).Bg || other.Bg != v.theme.Style(compose.TokSelection).Bg {
		t.Fatalf("the current match is %+v and another %+v", cur, other)
	}
	golden(t, "copymode", section("search ERROR", live)+section("n n", stepped))
}

// A query typed before the history arrives makes the match nearest the bottom the current one, as typing it later does.
func TestCopyModeQueryBeforeHistory(t *testing.T) {
	v := lineView(t, 120, 16, Options{Session: "api", Bar: BarAlways})
	scr := historyScreen(120, 10, 40, func(i int) string { return fmt.Sprintf("%03d needle", i) })
	c := &v.copy
	*c = copyMode{on: true, id: "s-api", editing: true, height: 14, query: "needle"}
	c.addLayers(v.comp)
	v.copyLoaded("s-api", scr, nil)
	if len(c.matches) != 50 || c.cur != 49 {
		t.Fatalf("match %d of %d is current", c.cur+1, len(c.matches))
	}
}

// Typing in copy mode never reaches the session; n steps to an older match and y copies its line with OSC 52.
func TestCopyModeKeepsKeysAndCopiesTheMatch(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "api", Cols: 100, Rows: 20})
	var sb strings.Builder
	for i := range 60 {
		if i%20 == 5 {
			fmt.Fprintf(&sb, "needle %d\r\n", i)
		} else {
			fmt.Fprintf(&sb, "hay %d\r\n", i)
		}
	}
	b.print(sb.String() + "LIVE END")
	m := newMemTerm(t, 100, 20)
	done := attach(t, f.svc, m, Options{Session: "api"})
	m.waitText("LIVE END")
	m.typeKeys("\x11/")
	m.waitText("COPY")
	m.typeKeys("needle")
	m.waitText("3 of 3")
	m.typeKeys("\r")
	m.typeKeys("n")
	m.waitText("2 of 3")
	m.waitText("needle 25")
	m.typeKeys("y")
	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("needle 25\n"))
	waitFor(t, "the copy of the line", func() bool { return strings.Contains(m.output(), want) })
	m.typeKeys("\x1b")
	m.waitScreen("the live picture", func(s string) bool { return !strings.Contains(s, "COPY") })
	m.typeKeys("z")
	b.waitTyped("z")
	if got := b.typedNow(); got != "z" {
		t.Fatalf("the session got %q, keys typed in copy mode included", got)
	}
	b.exit(0)
	waitResult(t, done)
}

// A long history stays cheap: the search over 20000 rows stops at copyMaxMatches.
func TestCopyModeBoundsALongHistory(t *testing.T) {
	v := lineView(t, 120, 30, Options{Session: "api", Bar: BarAlways})
	scr := historyScreen(120, 30, 20000, func(i int) string { return fmt.Sprintf("row %05d row", i) })
	start := time.Now()
	c := &v.copy
	*c = copyMode{on: true, id: "s-api", loaded: true, editing: true, height: 28}
	c.addLayers(v.comp)
	c.setSnapshot(scr)
	c.query = "row"
	v.searchCopy()
	v.drawCopyIn(compose.Rect{Cols: 120, Rows: 29})
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("reading and searching 20000 rows took %v", d)
	}
	if len(c.matches) != copyMaxMatches || !c.capped {
		t.Fatalf("%d matches, capped %v", len(c.matches), c.capped)
	}
	if len(c.lines) != 20030 {
		t.Fatalf("%d rows kept", len(c.lines))
	}
}
