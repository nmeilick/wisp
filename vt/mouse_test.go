package vt

import "testing"

func TestMouseSGRPressRelease(t *testing.T) {
	term := newTerm(t, Options{})
	e, err := term.NewMouseEncoder()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	term.WriteString("\x1b[?1000h\x1b[?1006h")
	if err := e.SyncFromTerminal(); err != nil {
		t.Fatal(err)
	}
	if err := e.SetGeometry(MouseGeometry{ScreenWidth: 800, ScreenHeight: 480, CellWidth: 10, CellHeight: 20}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		action MouseAction
		want   string
	}{{MouseActionPress, "\x1b[<0;3;3M"}, {MouseActionRelease, "\x1b[<0;3;3m"}} {
		b, err := e.Encode(MouseEvent{Action: c.action, Button: MouseButtonLeft, X: 25, Y: 45})
		if err != nil || string(b) != c.want {
			t.Fatalf("action %d: %q %v", c.action, b, err)
		}
	}
	if b, _ := e.Encode(MouseEvent{Action: MouseActionMotion, X: 55, Y: 45}); len(b) != 0 {
		t.Fatalf("motion reported in normal tracking: %q", b)
	}
}
