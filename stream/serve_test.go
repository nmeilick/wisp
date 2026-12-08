package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// serveRaw runs the server side of a raw pipe: read open, then Serve b, or Refuse with refuse when set.
func serveRaw(ctx context.Context, c Conn, b Backend, refuse error, o ServeOptions) <-chan error {
	done := make(chan error, 1)
	go func() {
		open, err := ReadOpen(ctx, c, api.DefaultLimits())
		if err == nil && refuse != nil {
			err = refuse
		}
		if err != nil {
			_ = Refuse(ctx, c, err)
			done <- err
			return
		}
		done <- Serve(ctx, c, open.Stream, b, o)
	}()
	return done
}

func TestOpenReadyClose(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	b := newBackend(api.Ready{Client: "_cabcdefghijklmnop", Role: api.RoleViewer})
	served := serveRaw(ctx, sc, b, nil, ServeOptions{})

	cl, err := Dial(ctx, cc, &api.Open{Stream: api.StreamAttach, Session: "dev", Attach: &api.AttachOptions{}}, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cl.Ready().Client != b.ready.Client {
		t.Fatalf("ready %+v", cl.Ready())
	}
	b.out <- api.Output{Data: []byte("hi")}
	f, err := cl.Recv(ctx)
	if out, ok := f.(api.Output); err != nil || !ok || string(out.Data) != "hi" {
		t.Fatalf("Recv: %v %#v", err, f)
	}
	if err := cl.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := want(t, ctx, b.in).(api.Close); !ok {
		t.Fatal("the backend did not get the close frame")
	}
	if err := want(t, ctx, served); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if _, err := cl.Recv(ctx); err != io.EOF {
		t.Fatalf("Recv after end: %v", err)
	}
	if err := cl.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestOpenRefused(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	served := serveRaw(ctx, sc, nil, api.Errorf(api.CodeNoSession, "no session dev"), ServeOptions{})
	_, err := Dial(ctx, cc, &api.Open{Stream: api.StreamLease, Session: "dev", Lease: &api.LeaseOptions{}}, ClientOptions{})
	if !errors.Is(err, &api.Error{Code: api.CodeNoSession}) {
		t.Fatalf("Dial: %v", err)
	}
	want(t, ctx, served)

	cc, sc = Pair(8)
	served = serveRaw(ctx, sc, nil, nil, ServeOptions{})
	_, err = Dial(ctx, cc, &api.Open{Stream: api.StreamAttach}, ClientOptions{})
	if e := api.AsError(err); e.Code != api.CodeBadRequest || e.Field != "session" {
		t.Fatalf("Dial with an invalid open: %v", err)
	}
	want(t, ctx, served)
}

func TestServeRejectsInvalidFrames(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	b := newBackend(api.Ready{Client: "_cabcdefghijklmnop"})
	go Serve(ctx, sc, api.StreamAttach, b, ServeOptions{})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []api.Frame{
		api.Acquire{ID: 7, Cols: 80},             // rows missing
		api.FeedState{},                          // not an attach frame
		Message{Data: []byte(`{"type":"nope"}`)}, // unknown type
	} {
		if err := cl.Send(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	ids := []uint64{7, 0, 0}
	for i, id := range ids {
		f, err := cl.Recv(ctx)
		ef, ok := f.(api.ErrorFrame)
		if err != nil || !ok || ef.ID != id || ef.Error.Code != api.CodeBadRequest {
			t.Fatalf("frame %d: %v %#v", i, err, f)
		}
	}
	if err := cl.Send(ctx, api.Resize{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	if r, ok := want(t, ctx, b.in).(api.Resize); !ok || r.Cols != 80 {
		t.Fatal("the valid frame did not reach the backend")
	}
}

func TestServeDropEndsPlainStream(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	b := newBackend(api.Ready{Client: "_cabcdefghijklmnop"})
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, sc, api.StreamAttach, b, ServeOptions{}) }()
	if _, err := Dial(ctx, cc, nil, ClientOptions{}); err != nil {
		t.Fatal(err)
	}
	cc.Close()
	if err := want(t, ctx, b.ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("backend Recv ended with %v", err)
	}
	want(t, ctx, b.closed)
	want(t, ctx, served)
}

func TestServeHeartbeat(t *testing.T) {
	ctx := testCtx(t)
	clock := newFakeClock()
	lostLog := logSignal{match: "connection lost", ch: make(chan struct{}, 1)}

	// A lease survives a dropped connection until three heartbeats are missed.
	cc, sc := Pair(8)
	b := newBackend(api.Ready{Client: "_cabcdefghijklmnop", Heartbeat: api.Duration(time.Second)})
	served := make(chan error, 1)
	go func() {
		served <- Serve(ctx, sc, api.StreamLease, b, ServeOptions{Clock: clock, Logger: slog.New(lostLog)})
	}()
	if _, err := Dial(ctx, cc, nil, ClientOptions{NoHeartbeat: true}); err != nil {
		t.Fatal(err)
	}
	cc.Close()
	want(t, ctx, lostLog.ch)
	clock.Advance(2 * time.Second)
	select {
	case f := <-b.in:
		t.Fatalf("the lease ended before its heartbeat deadline: %#v", f)
	case <-b.closed:
		t.Fatal("the backend was closed on a dropped connection")
	default:
	}
	clock.Advance(1100 * time.Millisecond)
	if _, ok := want(t, ctx, b.in).(api.Close); !ok {
		t.Fatal("missed heartbeats did not close the lease")
	}
	want(t, ctx, served)

	// A live client that stops pinging gets end{heartbeat}.
	cc, sc = Pair(8)
	b = newBackend(api.Ready{Client: "_cabcdefghijklmnop", Heartbeat: api.Duration(time.Second)})
	go Serve(ctx, sc, api.StreamLease, b, ServeOptions{Clock: clock})
	cl, err := Dial(ctx, cc, nil, ClientOptions{NoHeartbeat: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Send(ctx, api.Ping{ID: 1}); err != nil {
		t.Fatal(err)
	}
	if f, _ := cl.Recv(ctx); f != (api.Pong{ID: 1}) {
		t.Fatalf("got %#v, want the pong", f)
	}
	// Serve holds the deadline until the backend's Send returns, which can be after the pong arrived, and a check
	// while it is held waits a whole deadline again; so advance until the end comes, at most a few deadlines.
	type result struct {
		f   api.Frame
		err error
	}
	got := make(chan result, 1)
	go func() {
		f, err := cl.Recv(ctx)
		got <- result{f, err}
	}()
	for advances, ended := 0, false; !ended; {
		if advances < 3 {
			clock.Advance(3 * time.Second)
			advances++
		}
		select {
		case r := <-got:
			if e, ok := r.f.(api.End); r.err != nil || !ok || e.Reason != api.EndHeartbeat {
				t.Fatalf("got %v %#v, want end{heartbeat}", r.err, r.f)
			}
			ended = true
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			t.Fatal("no end{heartbeat}")
		}
	}

	// A feed that drops ends abruptly at once: its backend applies the bridge's grace.
	cc, sc = Pair(8)
	b = newBackend(api.Ready{Client: "_cabcdefghijklmnop", Heartbeat: api.Duration(time.Second)})
	go Serve(ctx, sc, api.StreamFeed, b, ServeOptions{Clock: clock})
	if _, err := Dial(ctx, cc, nil, ClientOptions{NoHeartbeat: true}); err != nil {
		t.Fatal(err)
	}
	cc.Close()
	if err := want(t, ctx, b.ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("feed backend ended with %v", err)
	}
	select {
	case <-b.closed:
		t.Fatal("Serve closed the feed backend, which would end the bridge without its grace")
	default:
	}
}

func TestServeEventsWithoutSend(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	b := newBackend(api.Ready{})
	served := make(chan error, 1)
	go func() {
		served <- Serve(ctx, sc, api.StreamEvents, eventsBackend{b}, ServeOptions{Ready: api.Ready{Client: "_cabcdefghijklmnop"}})
	}()
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cl.Ready().Client != "_cabcdefghijklmnop" {
		t.Fatalf("ready %+v", cl.Ready())
	}
	b.out <- api.Synced{Cursor: "1.1"}
	if f, _ := cl.Recv(ctx); f != (api.Synced{Cursor: "1.1"}) {
		t.Fatalf("got %#v", f)
	}
	if err := cl.Send(ctx, api.Ping{ID: 3}); err != nil {
		t.Fatal(err)
	}
	if f, _ := cl.Recv(ctx); f != (api.Pong{ID: 3}) {
		t.Fatalf("got %#v, want the pong Serve answers itself", f)
	}
	if err := cl.Close(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, ctx, b.closed)
	if err := want(t, ctx, served); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestServeShutdownSendsEnd(t *testing.T) {
	ctx := testCtx(t)
	a, b := net.Pipe()
	cc, sc := NewPipe(a, PipeOptions{}), NewPipe(b, PipeOptions{})
	sctx, shutdown := context.WithCancel(ctx)
	go Serve(sctx, sc, api.StreamAttach, newBackend(api.Ready{Client: "_cabcdefghijklmnop"}), ServeOptions{})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	shutdown()
	if f, err := cl.Recv(ctx); err != nil || f.(api.End).Reason != api.EndShutdown {
		t.Fatalf("got %v %#v, want end{shutdown}", err, f)
	}
}

// stallBackend blocks in Send for input until released, like a program that stopped reading.
type stallBackend struct {
	*backend
	entered, release chan struct{}
}

func (s stallBackend) Send(ctx context.Context, f api.Frame) error {
	if _, ok := f.(api.Input); ok {
		s.entered <- struct{}{}
		select {
		case <-s.release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.backend.Send(ctx, f)
}

func TestServeHeartbeatHeldWhileBackendPushesBack(t *testing.T) {
	ctx := testCtx(t)
	clock := newFakeClock()
	cc, sc := Pair(8)
	sb := stallBackend{newBackend(api.Ready{Client: "_cabcdefghijklmnop", Heartbeat: api.Duration(time.Second)}),
		make(chan struct{}), make(chan struct{})}
	go Serve(ctx, sc, api.StreamAttach, sb, ServeOptions{Clock: clock})
	cl, err := Dial(ctx, cc, nil, ClientOptions{NoHeartbeat: true})
	if err != nil {
		t.Fatal(err)
	}
	cl.Send(ctx, api.Input{Data: []byte("x")})
	want(t, ctx, sb.entered)
	clock.Advance(10 * time.Second)
	close(sb.release)
	cl.Send(ctx, api.Ping{ID: 9})
	if f, err := cl.Recv(ctx); err != nil || f != (api.Pong{ID: 9}) {
		t.Fatalf("got %v %#v, want the pong: a stalled backend must not cost the client its heartbeats", err, f)
	}
}

func TestServeReturnsWhileBackendSendBlocks(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	sb := stallBackend{newBackend(api.Ready{Client: "_cabcdefghijklmnop"}), make(chan struct{}), make(chan struct{})}
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, sc, api.StreamAttach, sb, ServeOptions{}) }()
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cl.Send(ctx, api.Input{Data: []byte("x")})
	want(t, ctx, sb.entered)
	sb.out <- api.End{Reason: api.EndExited}
	if f, err := cl.Recv(ctx); err != nil || f.(api.End).Reason != api.EndExited {
		t.Fatalf("got %v %#v", err, f)
	}
	if err := want(t, ctx, served); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}
