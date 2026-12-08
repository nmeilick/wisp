package session_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// framesUntil reads frames until done accepts one and returns them all.
func framesUntil(t *testing.T, a wisp.Attachment, done func(api.Frame) bool) []api.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []api.Frame
	for {
		f, err := a.Recv(ctx)
		if err != nil {
			var types []string
			for _, f := range got {
				types = append(types, f.FrameType())
			}
			t.Fatalf("after frames %q: %v", types, err)
		}
		got = append(got, f)
		if _, end := f.(api.End); end {
			t.Fatalf("the stream ended: %+v", f)
		}
		if done(f) {
			return got
		}
	}
}

// TestLiveStreamRetainsReportsGapAndResumes checks the live recording stream's promises: a reader that falls behind
// by more than the attach queue but less than the live retention loses nothing; past the retention it gets a gap
// naming the lost stretch and a fresh picture instead of too_slow; and a reader that reconnects resumes at its
// offset with the marks it missed.
func TestLiveStreamRetainsReportsGapAndResumes(t *testing.T) {
	p := sessiontest.Start(t, session.Config{QueueBytes: 16 << 10, LiveRetainBytes: 256 << 10, RingBytes: 1 << 20},
		api.FeedOptions{})
	ctx := context.Background()
	live := api.AttachOptions{Role: api.RolePreview, Timestamps: true}
	a, err := p.Session.Attach(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	framesUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })

	// Each chunk starts with an escape sequence: a resumed stream's filter finds its footing at one.
	chunk := "\x1b[m" + strings.Repeat("x", 8<<10-3)
	for range 16 {
		p.Write(chunk)
	}
	kept := uint64(16 * len(chunk))
	at := uint64(0)
	for _, f := range framesUntil(t, a, outputEnding(kept)) {
		if _, redraw := f.(api.Redraw); redraw && at == 0 {
			continue // the first picture's
		}
		o, ok := f.(api.Output)
		if !ok || o.Offset != at+uint64(len(o.Data)) {
			t.Fatalf("a reader within the retention got a %s frame after offset %d", f.FrameType(), at)
		}
		at = o.Offset
	}

	for range 64 {
		p.Write(chunk)
	}
	total := kept + uint64(64*len(chunk))
	got := framesUntil(t, a, func(f api.Frame) bool { return f.FrameType() == api.TypeReset })
	gap, ok := got[0].(api.Gap)
	if !ok || gap.From != kept || gap.To != total || !gap.Output || len(got) != 2 || !got[1].(api.Reset).Resync {
		t.Fatalf("past the retention got %+v, want a gap from %d to %d and a resync", got, kept, total)
	}
	a.Close(ctx)

	out := "\x1b]7770;mark;step\x07z"
	p.Write(out)
	from := total
	live.From = &from
	b, err := p.Session.Attach(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	got = framesUntil(t, b, outputEnding(total+uint64(len(out))))
	var marks []string
	for _, f := range got {
		switch f := f.(type) {
		case api.Marked:
			marks = append(marks, f.Label)
		case api.Output:
		default:
			t.Fatalf("the resumed stream sent %T %+v", f, f)
		}
	}
	if len(marks) != 1 || marks[0] != "step" {
		t.Fatalf("the resumed stream's marks %q, want the one it missed", marks)
	}
}
