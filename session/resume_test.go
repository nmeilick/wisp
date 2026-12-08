package session_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// recvUntil reads frames until done accepts one, and returns the frames it read, describing each.
func recvUntil(t *testing.T, a wisp.Attachment, done func(api.Frame) bool) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []string
	for {
		f, err := a.Recv(ctx)
		if err != nil {
			t.Fatalf("after %q: %v", got, err)
		}
		switch f := f.(type) {
		case api.Output:
			got = append(got, fmt.Sprintf("output %q @%d", f.Data, f.Offset))
		case api.Resized:
			got = append(got, fmt.Sprintf("resize %dx%d", f.Cols, f.Rows))
		default:
			got = append(got, f.FrameType())
		}
		if done(f) {
			return got
		}
	}
}

func outputEnding(off uint64) func(api.Frame) bool {
	return func(f api.Frame) bool { o, ok := f.(api.Output); return ok && o.Offset == off }
}

func attachFrom(t *testing.T, s wisp.Session, from *uint64) wisp.Attachment {
	t.Helper()
	a, err := s.Attach(context.Background(), api.AttachOptions{From: from})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(context.Background()) })
	return a
}

// TestResumeByRawOffsetThroughFilter checks that output frames carry raw offsets although the stream strips a
// clipboard write, and that a stream resumed at an offset inside a sequence split across two writes filters the
// rest of it exactly as the dropped stream would have.
func TestResumeByRawOffsetThroughFilter(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	a := attachFrom(t, p.Session, nil)
	recvUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })

	first, second := "a\x1b]52;c;aG", "k=\x07b"
	p.Write(first)
	got := recvUntil(t, a, outputEnding(uint64(len(first))))
	if want := fmt.Sprintf("output %q @%d", "a", len(first)); got[len(got)-1] != want {
		t.Fatalf("first write gave %q; want %s", got, want)
	}
	p.Write(second)
	total := uint64(len(first) + len(second))
	if got := recvUntil(t, a, outputEnding(total)); got[0] != fmt.Sprintf("output %q @%d", "b", total) {
		t.Fatalf("second write gave %q", got)
	}

	from := uint64(len(first))
	b := attachFrom(t, p.Session, &from)
	if got := recvUntil(t, b, outputEnding(total)); len(got) != 1 || got[0] != fmt.Sprintf("output %q @%d", "b", total) {
		t.Errorf("resumed stream gave %q; want only %q at %d", got, "b", total)
	}
}

// TestResumeInsideRemovedStringShowsNoneOfIt checks that a stream resumed far inside a long clipboard write, which
// the filter removes, never shows the write's text: the resumed filter cannot tell it is inside a string.
func TestResumeInsideRemovedStringShowsNoneOfIt(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	out := "a\x1b]52;c;" + strings.Repeat("A", 200<<10) + "\x07b"
	p.Write(out)
	total := uint64(len(out))
	a := attachFrom(t, p.Session, nil)
	recvUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })

	from := total - 50<<10
	b := attachFrom(t, p.Session, &from)
	got := recvUntil(t, b, func(f api.Frame) bool {
		o, ok := f.(api.Output)
		return f.FrameType() == api.TypeReset || ok && o.Offset == total
	})
	for _, g := range got {
		if strings.Contains(g, "AAAA") {
			t.Fatalf("the resumed stream shows the removed write: %.80s", g)
		}
	}
}

// TestResumeAfterLongPlainOutput checks that a stream resumed after more plain output than a filter ever holds back
// continues exactly at its offset, with no reset.
func TestResumeAfterLongPlainOutput(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	line := strings.Repeat("x", 99) + "\n"
	p.Write(strings.Repeat(line, 2000))
	total := uint64(2000 * len(line))
	a := attachFrom(t, p.Session, nil)
	recvUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })

	from := total - 10*uint64(len(line))
	b := attachFrom(t, p.Session, &from)
	got := recvUntil(t, b, outputEnding(total))
	if want := fmt.Sprintf("output %q @%d", strings.Repeat(line, 10), total); len(got) != 1 || got[0] != want {
		t.Errorf("resumed stream gave %.200q; want only the last ten lines", got)
	}
}

// TestResumeFilterStartsAtAnEscape checks that a resumed stream after long plain output filters a clipboard write the
// resume offset falls into, as the dropped stream would.
func TestResumeFilterStartsAtAnEscape(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	first, second := strings.Repeat("x", 200<<10)+"\x1b[1ma\x1b]52;c;aG", "k=\x07b"
	p.Write(first)
	p.Write(second)
	total := uint64(len(first) + len(second))
	a := attachFrom(t, p.Session, nil)
	recvUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })

	from := uint64(len(first))
	b := attachFrom(t, p.Session, &from)
	if got := recvUntil(t, b, outputEnding(total)); len(got) != 1 || got[0] != fmt.Sprintf("output %q @%d", "b", total) {
		t.Errorf("resumed stream gave %.200q; want only %q at %d", got, "b", total)
	}
}

// TestResumeReplaysResizes checks that a resumed stream gets the size changes it missed in order with the output,
// also when the size went back to where it was.
func TestResumeReplaysResizes(t *testing.T) {
	p := sessiontest.Start(t, session.Config{Spec: api.Spec{Cols: 80, Rows: 24}}, api.FeedOptions{})
	ctx := context.Background()
	write := func(text string, offset uint64) {
		p.Write(text)
		sessiontest.WaitFor(t, 10*time.Second, "output "+text, func() bool {
			in, err := p.Session.Status(ctx)
			return err == nil && in.Activity.Offset == offset
		})
	}
	resize := func(cols, rows int) {
		if err := p.Session.Resize(ctx, cols, rows); err != nil {
			t.Fatal(err)
		}
	}
	write("x", 1)
	resize(50, 10)
	write("y", 2)
	resize(80, 24)
	write("z", 3)

	from := uint64(1)
	got := recvUntil(t, attachFrom(t, p.Session, &from), outputEnding(3))
	want := []string{`resize 50x10`, `output "y" @2`, `resize 80x24`, `output "z" @3`}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("resumed stream gave %q; want %q", got, want)
	}
}
