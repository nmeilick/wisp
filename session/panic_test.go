package session_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// TestPanicEndsOnlyItsSession makes one session's goroutine panic (through a host's faulty Sink) and checks that
// the session ends with ended_by internal_error while another session in the same process keeps working.
func TestPanicEndsOnlyItsSession(t *testing.T) {
	var explode atomic.Bool
	bad := sessiontest.Start(t, session.Config{Sink: func(session.Event) {
		if explode.Load() {
			panic("faulty sink")
		}
	}}, api.FeedOptions{})
	good := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	ctx := context.Background()
	explode.Store(true)
	bad.Write("boom\r\n")
	deadline := time.Now().Add(10 * time.Second)
	for {
		in, err := bad.Session.Status(ctx)
		if err == nil && in.Process != nil && in.Process.Exit != nil {
			if in.Process.Exit.EndedBy != api.EndedByInternal {
				t.Fatalf("the failed session ended by %q", in.Process.Exit.EndedBy)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed session did not end: %+v, %v", in.Process, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	good.Write("still here\r\n")
	res, err := good.Session.Wait(ctx, api.Until{Any: []api.Condition{{Text: "still here"}},
		Timeout: api.Duration(10 * time.Second)})
	if err != nil || res.Outcome != api.OutcomeMet {
		t.Fatalf("the other session: %+v, %v", res.Outcome, err)
	}
}

// TestPanicDuringShutdownEndsTheLoop makes every shutdown panic and checks that Close returns and shutdown ran
// once: the loop ends instead of returning to the shutdown that failed.
func TestPanicDuringShutdownEndsTheLoop(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	var runs atomic.Int32
	session.SetShutdownHook(p.Session, func() {
		runs.Add(1)
		panic("shutdown fails")
	})
	done := make(chan error, 1)
	go func() { done <- p.Session.Close() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("Close hung; shutdown ran %d times", runs.Load())
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("shutdown ran %d times, want once", n)
	}
}
