package session_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// TestAttachStrictFilterKeepsTitles checks that an attach asking for the strict profile keeps a title but loses a
// mouse mode and a clipboard write, even when the session allows the clipboard.
func TestAttachStrictFilterKeepsTitles(t *testing.T) {
	p := sessiontest.Start(t, session.Config{Clipboard: api.ClipboardAllow}, api.FeedOptions{})
	a, err := p.Session.Attach(context.Background(), api.AttachOptions{FilterStrict: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(context.Background()) })
	recvUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })
	out := "\x1b]0;hello\x07\x1b[?1000h\x1b]52;c;aGk=\x07x"
	p.Write(out)
	var got []byte
	recvUntil(t, a, func(f api.Frame) bool {
		o, ok := f.(api.Output)
		if ok {
			got = append(got, o.Data...)
		}
		return ok && o.Offset == uint64(len(out))
	})
	if want := "\x1b]0;hello\x07x"; string(got) != want {
		t.Fatalf("strict output %q, want %q", got, want)
	}
}

// TestAttachStrictFilterCleansTheFirstPicture checks that modes the program set before the attach do not reach a
// strict viewer through the first reset's redraw.
func TestAttachStrictFilterCleansTheFirstPicture(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	p.Write("\x1b[?1000h\x1b[?2004hready")
	a, err := p.Session.Attach(context.Background(), api.AttachOptions{FilterStrict: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(context.Background()) })
	var redraw []byte
	var reset api.Reset
	recvUntil(t, a, func(f api.Frame) bool {
		switch f := f.(type) {
		case api.Reset:
			reset = f
		case api.Redraw:
			redraw = append(redraw, f.Data...)
		}
		return len(redraw) > 0 && len(redraw) == reset.Redraw
	})
	if bytes.Contains(redraw, []byte("?1000h")) || bytes.Contains(redraw, []byte("?2004h")) ||
		!bytes.Contains(redraw, []byte("ready")) {
		t.Fatalf("strict redraw %q", redraw)
	}
}
