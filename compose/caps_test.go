package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
)

func TestDetectCapsErrsOnTheSideOfLess(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want Caps
	}{
		{map[string]string{"TERM": "xterm"},
			Caps{Colors: Colors16, PlainUnderline: true, NoUnderlineColor: true}},
		{map[string]string{"TERM": "xterm-256color", "NO_COLOR": "1"},
			Caps{Colors: Colors256, PlainUnderline: true, NoUnderlineColor: true, NoColor: true}},
		{map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"},
			Caps{Colors: ColorsTrue, PlainUnderline: true, NoUnderlineColor: true}},
		{map[string]string{"TERM": "xterm-kitty"}, Caps{}},
		{map[string]string{"TERM": "xterm-kitty", "TMUX": "/tmp/tmux-1/default,1,0"},
			Caps{Colors: Colors16, PlainUnderline: true, NoUnderlineColor: true, Tmux: true}},
		{map[string]string{"TERM": "dumb", "COLORTERM": "truecolor"},
			Caps{Colors: ColorsNone, PlainUnderline: true, NoUnderlineColor: true, NoLinks: true}},
		{map[string]string{"TERM": "linux"},
			Caps{Colors: Colors16, PlainUnderline: true, NoUnderlineColor: true, NoLinks: true}},
	} {
		if got := DetectCaps(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%v: got %+v, want %+v", tc.env, got, tc.want)
		}
	}
}

func TestScanReplyTellsRepliesFromKeys(t *testing.T) {
	for _, tc := range []struct {
		in      string
		n       int
		partial bool
	}{
		{"\x1bP>|kitty(0.35.2)\x1b\\x", 19, false},
		{"\x1b[?2026;2$yq", 11, false},
		{"\x1b[?1u", 5, false},
		{"\x1b[?62;22c", 9, false},
		{"\x1b]11;rgb:1414/1818/1f1f\x07", 24, false},
		{"\x1b]11;rgb:1414/1818/1f1f\x1b\\", 25, false},
		{"\x1b]11;rgb:14", 0, true},
		{"\x1bP>", 0, true},
		{"\x1b[?2026;2$", 0, true},
		{"\x1b", 0, true},
		{"\x1b[A", 0, false},      // Up
		{"\x1b[97;5u", 0, false},  // kitty key report
		{"\x1bPx", 0, false},      // Alt-P, then x
		{"\x1b]x", 0, false},      // Alt-], then x
		{"\x1b[12;40R", 0, false}, // cursor position report, handled elsewhere
		{"q", 0, false},
	} {
		n, partial := ScanReply([]byte(tc.in))
		if n != tc.n || partial != tc.partial {
			t.Errorf("%q: got %d %v, want %d %v", tc.in, n, partial, tc.n, tc.partial)
		}
	}
}

func TestCapsQueryLeavesKittyKeyboardFlagsAlone(t *testing.T) {
	if strings.Contains(CapsQuery, "\x1b[?u") {
		t.Fatal("the capability query asks for the kitty keyboard flags")
	}
}

func TestLearnUpgradesFromReplies(t *testing.T) {
	learn := func(c Caps, replies ...string) Caps {
		t.Helper()
		for _, s := range replies {
			r, ok := ParseReply([]byte(s))
			if !ok {
				t.Fatalf("%q is not read as a reply", s)
			}
			c.Learn(r)
		}
		return c
	}
	start := DetectCaps(func(k string) string { return map[string]string{"TERM": "xterm-256color"}[k] })
	got := learn(start, "\x1bP>|kitty(0.35.2)\x1b\\", "\x1b[?2026;2$y", "\x1b[?0u", "\x1b]11;rgb:ffff/f7f7/0000\x1b\\",
		"\x1b[?62;22c")
	want := Caps{Sync: true, Kitty: true, Background: api.RGB(255, 247, 0), Terminal: "kitty(0.35.2)", Answered: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// tmux answers for itself: the outer terminal stays unknown, and a mode it does not know stays off.
	got = learn(start, "\x1bP>|tmux 3.4\x1b\\", "\x1b[?2026;0$y", "\x1b]11;rgb:0/0/0\x07")
	if !got.Tmux || got.Sync || got.Colors != Colors256 || got.Background != api.RGB(0, 0, 0) {
		t.Fatalf("under tmux: got %+v", got)
	}
}

func TestAppendSGRDowngradesToCaps(t *testing.T) {
	st := api.Style{Bold: true, Fg: api.RGB(0x5f, 0xe0, 0xc0), Bg: api.PaletteColor(236),
		Underline: api.UnderlineCurly, UnderlineColor: api.RGB(255, 0, 0)}
	for _, tc := range []struct {
		caps Caps
		want string
	}{
		{Caps{}, "\x1b[0;1;4:3;38;2;95;224;192;48;5;236;58:2::255:0:0m"},
		{Caps{Colors: Colors256, PlainUnderline: true}, "\x1b[0;1;4;38;5;79;48;5;236;58:5:196m"},
		{Caps{Colors: Colors16, NoUnderlineColor: true}, "\x1b[0;1;4:3;36;40m"},
		{Caps{Colors: ColorsNone}, "\x1b[0;1;4:3;7m"},
	} {
		if got := string(appendSGR(nil, st, tc.caps)); got != tc.want {
			t.Errorf("%+v: got %q, want %q", tc.caps, got, tc.want)
		}
	}
}

// TestScreenWritesNothingTheTerminalLacks draws a frame with every kind of style on terminals of each tier, replays
// the bytes through the engine, and checks that each cell shows the style brought down to the terminal and nothing
// the terminal lacks.
func TestScreenWritesNothingTheTerminalLacks(t *testing.T) {
	const cols, n = 40, 8
	f := NewCanvas(cols, n)
	f.Text(0, 0, "truecolor", api.Style{Fg: api.RGB(250, 120, 10), Bg: api.RGB(10, 20, 30)})
	f.Text(10, 0, "p200", api.Style{Fg: api.PaletteColor(200), Italic: true})
	f.Text(15, 0, "curly", api.Style{Underline: api.UnderlineCurly, UnderlineColor: api.RGB(255, 0, 0)})
	f.Text(21, 0, "link", api.Style{Link: "https://example.com/", Underline: api.UnderlineDouble})
	f.Text(26, 0, "ansi", api.Style{Fg: api.PaletteColor(9), Bg: api.PaletteColor(4)})
	themedFrameInto(f, NewTheme(ThemeDark, GlyphsUnicode, Caps{}), Rect{Y: 1, Cols: cols, Rows: n - 1})

	for _, caps := range []Caps{
		{Colors: Colors256, PlainUnderline: true},
		{Colors: Colors16, NoUnderlineColor: true, NoLinks: true},
		{Colors: ColorsNone, PlainUnderline: true, NoUnderlineColor: true, NoLinks: true},
	} {
		s, term := newScreenTerm(t, cols, n)
		s.SetCaps(caps)
		if _, err := term.Write(s.Draw(f)); err != nil {
			t.Fatal(err)
		}
		got := readTerm(t, term)
		if g, w := strings.Join(rows(got), "\n"), strings.Join(rows(f), "\n"); g != w {
			t.Fatalf("%v: text differs:\n%s\nwant:\n%s", caps.Colors, g, w)
		}
		for y := range n {
			for x := range cols {
				g := got.At(x, y).Style
				want := caps.style(f.At(x, y).Style)
				if caps.NoLinks {
					want.Link = ""
				}
				if g != want {
					t.Fatalf("%v: cell %d,%d is %+v, want %+v", caps.Colors, x, y, g, want)
				}
				if bad := lacking(g, caps); bad != "" {
					t.Fatalf("%v: cell %d,%d has %s: %+v", caps.Colors, x, y, bad, g)
				}
			}
		}
	}
}

// lacking names what a style uses that a terminal with caps cannot show; empty when nothing.
func lacking(st api.Style, caps Caps) string {
	for _, c := range []api.Color{st.Fg, st.Bg, st.UnderlineColor} {
		_, _, _, isRGB := c.RGB()
		i, isPalette := c.Palette()
		switch {
		case caps.Colors == ColorsNone && !c.IsZero():
			return "a color"
		case caps.Colors >= Colors256 && isRGB:
			return "an RGB color"
		case caps.Colors >= Colors16 && isPalette && i >= 16:
			return "a palette color above 15"
		}
	}
	switch {
	case caps.PlainUnderline && st.Underline != "" && st.Underline != api.UnderlineSingle:
		return "a styled underline"
	case caps.NoUnderlineColor && !st.UnderlineColor.IsZero():
		return "an underline color"
	case caps.NoLinks && st.Link != "":
		return "a link"
	}
	return ""
}

func TestSetCapsRedrawsOnlyWhenWritingChanges(t *testing.T) {
	s := NewScreen(4, 1)
	f := NewCanvas(4, 1)
	f.Text(0, 0, "ab", api.Style{Fg: api.RGB(1, 2, 3)})
	s.Draw(f)
	s.SetCaps(Caps{Background: api.RGB(0, 0, 0), Sync: true})
	if out := s.Draw(f); out != nil {
		t.Fatalf("a background reply redrew: %q", out)
	}
	s.SetCaps(Caps{Colors: Colors256})
	if out := string(s.Draw(f)); !strings.Contains(out, "38;5;16") {
		t.Fatalf("a new tier did not redraw in it: %q", out)
	}
}
