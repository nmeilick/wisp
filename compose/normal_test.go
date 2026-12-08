package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

func TestScreenNormalWritesScrollbackJoinedAsTheSession(t *testing.T) {
	text := func(s string) []Cell {
		c := NewCanvas(10, 1)
		c.Text(0, 0, s, api.Style{})
		return c.Row(0)
	}
	term := newTerm(t, 10, 3)
	s := NewScreen(10, 3)
	s.SetNormal(true, true)
	var lines Lines
	lines.Push(text("first"), false, false)
	lines.Push(text("0123456789"), true, false)
	lines.Push(text("abc"), false, true)
	lines.LeftOut(2)
	f := NewCanvas(10, 3)
	f.Text(0, 0, "klmnopqrst", api.Style{})
	f.SetWrapped(0, true)
	f.Text(0, 1, "uv", api.Style{})
	f.Text(0, 2, "$", api.Style{})
	if _, err := term.Write(s.DrawLines(f, &lines, 100)); err != nil {
		t.Fatal(err)
	}
	if lines.Len() != 0 {
		t.Fatalf("%d lines still held", lines.Len())
	}
	got, err := term.Format(vt.FormatOptions{Unwrap: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "first\n0123456789abc\n(2 lines …\nklmnopqrstuv\n$"; string(got) != want {
		t.Fatalf("terminal holds %q, want %q", got, want)
	}
	wantRows(t, readTerm(t, term), "klmnopqrst", "uv        ", "$         ")
	// A frame that no longer wraps the row takes the mark away.
	f.SetWrapped(0, false)
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	if got, _ := term.Format(vt.FormatOptions{Unwrap: true}); !strings.HasSuffix(string(got), "\nklmnopqrst\nuv\n$") {
		t.Fatalf("terminal ends with %q", got)
	}
}
