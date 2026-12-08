package drawn

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/term"
)

var updateGoldens = flag.Bool("update", false, "rewrite the golden files in testdata")

// lineView returns a view that draws only its own lines (the bar, the menu, panels) at cols by rows on a truecolor
// terminal, with no service behind it: tests set its members and others and draw it with renderLines.
func lineView(t *testing.T, cols, rows int, o Options) *view {
	t.Helper()
	v, err := newView(context.Background(), nil, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.cancel)
	v.caps = compose.Caps{Colors: compose.ColorsTrue, Sync: true}
	v.applyTheme()
	v.setSize(cols, rows)
	v.members[""] = api.SessionInfo{ID: "s-api", Number: 1, Name: "api"}
	return v
}

// renderLines draws the view's own lines at now, and returns what the screen writes and the text a terminal shows
// after replaying it.
func renderLines(t *testing.T, v *view, now time.Time) ([]byte, string) {
	t.Helper()
	v.area = compose.Rect{Cols: v.cols, Rows: v.rows - v.barRows(now)}
	v.drawLines(now)
	f, err := v.comp.Compose()
	if err != nil {
		t.Fatal(err)
	}
	out := v.scr.Draw(f)
	return out, replay(t, v, out)
}

// lineTerms are the terminals renderLines replays each view's frames on, one after another as a terminal gets them.
var lineTerms sync.Map

// replay writes out to v's terminal and returns the text it shows.
func replay(t *testing.T, v *view, out []byte) string {
	t.Helper()
	var emu *term.Terminal
	if e, ok := lineTerms.Load(v); ok {
		emu = e.(*term.Terminal)
	} else {
		var err error
		if emu, err = term.New(term.Options{Cols: v.cols, Rows: v.rows}); err != nil {
			t.Fatal(err)
		}
		lineTerms.Store(v, emu)
		t.Cleanup(func() { lineTerms.Delete(v); emu.Close() })
	}
	if err := emu.Write(out); err != nil {
		t.Fatal(err)
	}
	scr, err := emu.Screen(api.ViewSpec{})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(scr.Text, "\n"), "\n") {
		b.WriteString(strings.TrimRight(l, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// golden compares got with testdata/name.golden, or rewrites it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *updateGoldens {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if string(want) != got {
		t.Fatalf("%s differs; got:\n%s\nwant:\n%s", path, got, want)
	}
}

// section is a golden's part: a heading and the screen.
func section(head, screen string) string { return "== " + head + "\n" + screen }
