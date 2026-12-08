package compose

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/nmeilick/wisp/api"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// themedFrameInto paints into r of c what a view draws with a theme: a bar with key caps and pills, and a framed
// panel with a selected row, muted and quiet text, and status words.
func themedFrameInto(c *Canvas, th *Theme, r Rect) {
	bar := th.Style(TokBar)
	c.Fill(Rect{X: r.X, Y: r.Y, Cols: r.Cols, Rows: 1}, "", bar)
	x := c.Text(r.X, r.Y, " PROD ", th.Add(bar, TokPillErr))
	x = c.Text(x+1, r.Y, "#7 build", th.Add(bar, TokAccent))
	x = c.Text(x+1, r.Y, th.Icon("rec")+" REC", th.Add(bar, TokError))
	c.Text(x+1, r.Y, "^Q", th.Add(bar, TokKey))
	if r.Rows < 3 {
		return
	}
	p := Rect{X: r.X, Y: r.Y + 1, Cols: r.Cols, Rows: r.Rows - 1}
	c.Fill(p, "", th.Style(TokPanel))
	c.Border(p, th.Frame(false), th.Add(th.Style(TokPanel), TokPanelEdge))
	inner := Rect{X: p.X + 1, Y: p.Y + 1, Cols: p.Cols - 2, Rows: p.Rows - 2}
	lines := []struct {
		text string
		tok  Token
	}{
		{"waits", TokPillWarn}, {"ok", TokPillOK}, {"selected row", TokSelection}, {"muted", TokMuted},
		{"quiet line", TokBorder}, {"failed 1", TokError}, {"approve?", TokAttention}, {"focus", TokGlow},
		{"alt row", TokSurfaceAlt}, {"done", TokOK},
	}
	for i, l := range lines[:min(len(lines), max(inner.Rows, 0))] {
		st := th.Add(th.Style(TokPanel), l.tok)
		if l.tok == TokSelection || l.tok == TokGlow || l.tok == TokSurfaceAlt {
			c.Fill(Rect{X: inner.X, Y: inner.Y + i, Cols: inner.Cols, Rows: 1}, "", st)
		}
		c.TextFit(inner.X+1, inner.Y+i, inner.Cols-1, l.text, st)
	}
}

// themeCases are the theme and tier pairs the goldens cover.
var themeCases = []struct {
	mode ThemeMode
	tier Colors
}{
	{ThemeDark, ColorsTrue}, {ThemeDark, Colors256}, {ThemeDark, Colors16},
	{ThemeLight, ColorsTrue}, {ThemeLight, Colors256}, {ThemeLight, Colors16},
	{ThemeMono, ColorsTrue}, {ThemeDark, ColorsNone},
}

// TestThemeGoldens keeps every token's style, and a small composed frame as Screen writes it, per theme and tier in
// testdata/theme.golden; run with -update after a deliberate change and review the difference.
func TestThemeGoldens(t *testing.T) {
	var b bytes.Buffer
	for _, tc := range themeCases {
		caps := Caps{Colors: tc.tier}
		th := NewTheme(tc.mode, GlyphsUnicode, caps)
		fmt.Fprintf(&b, "== %s %s (theme %s)\n", tc.mode, tc.tier, th.Mode)
		for tok := range tokenCount {
			fmt.Fprintf(&b, "%-12s %q\n", tok, appendSGR(nil, th.Style(tok), caps))
		}
		f := NewCanvas(24, 5)
		themedFrameInto(f, th, Rect{Cols: 24, Rows: 5})
		s := NewScreen(24, 5)
		s.SetCaps(caps)
		fmt.Fprintf(&b, "frame %q\n", s.Draw(f))
	}
	path := filepath.Join("testdata", "theme.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b.Bytes(), want) {
		t.Fatalf("theme styles differ from %s (run with -update and review):\n%s", path, b.Bytes())
	}
}

func TestThemeFollowsTheTerminalsBackground(t *testing.T) {
	black := NewTheme(ThemeAuto, GlyphsUnicode, Caps{Background: api.RGB(0, 0, 0)})
	gray := NewTheme(ThemeAuto, GlyphsUnicode, Caps{Background: api.RGB(0x30, 0x30, 0x30)})
	paper := NewTheme(ThemeAuto, GlyphsUnicode, Caps{Background: api.RGB(0xff, 0xff, 0xf0)})
	if black.Mode != ThemeDark || gray.Mode != ThemeDark || paper.Mode != ThemeLight {
		t.Fatalf("modes %s %s %s, want dark dark light", black.Mode, gray.Mode, paper.Mode)
	}
	if black.Style(TokPanel).Bg == gray.Style(TokPanel).Bg {
		t.Fatal("panels on different backgrounds got the same tint")
	}
	if NewTheme(ThemeDark, GlyphsUnicode, Caps{NoColor: true}).Mode != ThemeMono {
		t.Fatal("NO_COLOR did not make the theme mono")
	}
	ascii := NewTheme(ThemeDark, GlyphsASCII, Caps{})
	if ascii.Frame(true) != BorderASCII || ascii.Icon("rec") != "*" || black.Icon("rec") != "●" ||
		IconAt("rec", GlyphsNerd) != "" || black.Icon("no such icon") != "" {
		t.Fatal("glyph tiers do not choose frames and icons")
	}
	for name, i := range icons {
		for _, s := range i {
			if TextWidth(s) != 1 {
				t.Errorf("icon %q %q is not one cell", name, s)
			}
		}
	}
}

// TestThemedFrameByteBudget bounds what Screen writes for a full themed frame, and for a frame where only the bar's
// text changed, at the richest tier.
func TestThemedFrameByteBudget(t *testing.T) {
	const cols, n = 120, 40
	th := NewTheme(ThemeDark, GlyphsUnicode, Caps{})
	f := NewCanvas(cols, n)
	themedFrameInto(f, th, Rect{Cols: cols, Rows: n})
	s := NewScreen(cols, n)
	full := len(s.Draw(f))
	f.Text(7, 0, "#8 tests", th.Add(th.Style(TokBar), TokAccent))
	change := len(s.Draw(f))
	t.Logf("full frame %d bytes, bar change %d bytes", full, change)
	if full > 24<<10 || change > 160 {
		t.Fatalf("full frame %d bytes (budget %d), bar change %d bytes (budget 160)", full, 24<<10, change)
	}
}
