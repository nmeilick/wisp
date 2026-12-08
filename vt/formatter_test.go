package vt

import (
	"strings"
	"testing"
)

func TestFormatPlainTrimsAndKeeps(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 4})
	term.WriteString("hi  \r\n\x1b[1mthere\x1b[0m")
	got, err := term.Format(FormatOptions{})
	if err != nil || string(got) != "hi\nthere" {
		t.Fatalf("plain %q %v", got, err)
	}
	got, _ = term.Format(FormatOptions{KeepTrailingSpace: true})
	if !strings.HasPrefix(string(got), "hi  ") {
		t.Fatalf("kept %q", got)
	}
}

func TestFormatUnwrap(t *testing.T) {
	term := newTerm(t, Options{Cols: 5, Rows: 4})
	term.WriteString("abcdefgh")
	if got, _ := term.Format(FormatOptions{}); string(got) != "abcde\nfgh" {
		t.Fatalf("wrapped %q", got)
	}
	if got, _ := term.Format(FormatOptions{Unwrap: true}); string(got) != "abcdefgh" {
		t.Fatalf("unwrapped %q", got)
	}
}

func TestFormatVTAndHTML(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 2})
	term.WriteString("\x1b[1;31mred\x1b[0m")
	vt, err := term.Format(FormatOptions{Format: FormatVT})
	if err != nil || string(vt) != "\x1b[0m\x1b[1m\x1b[38;5;1mred\x1b[0m" {
		t.Fatalf("vt %q %v", vt, err)
	}
	// Replaying VT output into a fresh terminal reproduces the cell.
	other := newTerm(t, Options{Cols: 10, Rows: 2})
	other.Write(vt)
	c, _ := other.CellAt(Point{Space: SpaceActive})
	if c.Text != "r" || !c.Style.Has(StyleBold) || c.Style.FG != (Color{Kind: ColorPalette, Index: 1}) {
		t.Fatalf("replayed cell %+v from %q", c, vt)
	}
	html, err := term.Format(FormatOptions{Format: FormatHTML})
	wantHTML := `<div style="font-family: monospace; white-space: pre;"><div style="display: inline;color: var(--vt-palette-1);font-weight: bold;">red</div></div>`
	if err != nil || string(html) != wantHTML {
		t.Fatalf("html %q %v", html, err)
	}
}

func TestFormatSelectionAndReuse(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 3})
	term.WriteString("hello world")
	f, err := term.NewFormatter(FormatOptions{Selection: &Selection{
		Start: Point{Space: SpaceActive, X: 6}, End: Point{Space: SpaceActive, X: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := f.Format(); err != nil || string(got) != "world" {
		t.Fatalf("selection %q %v", got, err)
	}
	term.WriteString("!")
	f.SetOptions(FormatOptions{})
	if got, _ := f.Format(); string(got) != "hello world!" {
		t.Fatalf("reused %q", got)
	}
}
