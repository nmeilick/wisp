package stream

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestClientHeartbeat(t *testing.T) {
	ctx := testCtx(t)
	clock := newFakeClock()
	cc, sc := Pair(8)
	if err := Send(ctx, sc, api.Ready{Client: "_cabcdefghijklmnop", Heartbeat: api.Duration(time.Second)}); err != nil {
		t.Fatal(err)
	}
	cl, err := Dial(ctx, cc, nil, ClientOptions{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	ping := recvFrame[api.Ping](t, ctx, sc)
	if ping.ID&heartbeatID == 0 {
		t.Fatalf("heartbeat ping id %x", ping.ID)
	}
	clock.Advance(time.Second)
	recvFrame[api.Ping](t, ctx, sc)

	// The pong of a heartbeat never reaches the caller.
	Send(ctx, sc, api.Pong(ping))
	Send(ctx, sc, api.Output{Data: []byte("x")})
	if f, err := cl.Recv(ctx); err != nil || f.FrameType() != api.TypeOutput {
		t.Fatalf("got %v %#v", err, f)
	}
}

func TestClientAcquire(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	Send(ctx, sc, api.Ready{Client: "_cabcdefghijklmnop"})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		w   api.Writer
		err error
	}
	got := make(chan result, 1)
	go func() {
		w, err := cl.Acquire(ctx, api.AcquireOptions{Label: "me"})
		got <- result{w, err}
	}()
	acq := recvFrame[api.Acquire](t, ctx, sc)
	if acq.Label != "me" || acq.ID == 0 {
		t.Fatalf("acquire frame %+v", acq)
	}
	Send(ctx, sc, api.Output{Data: []byte("before")})
	Send(ctx, sc, api.Writer{Change: api.WriterAcquired, ID: acq.ID})
	r := want(t, ctx, got)
	if r.err != nil || r.w.Change != api.WriterAcquired {
		t.Fatalf("Acquire: %+v", r)
	}
	// With no Recv running, Acquire read on its own; Recv still sees everything in order.
	for _, typ := range []string{api.TypeOutput, api.TypeWriter} {
		if f, err := cl.Recv(ctx); err != nil || f.FrameType() != typ {
			t.Fatalf("got %v %#v, want %s", err, f, typ)
		}
	}

	rel := make(chan error, 1)
	go func() { rel <- cl.Release(ctx) }()
	r2 := recvFrame[api.Release](t, ctx, sc)
	Send(ctx, sc, api.ErrorFrame{ID: r2.ID, Error: api.Errorf(api.CodeEnded, "the program ended")})
	if err := want(t, ctx, rel); !errors.Is(err, &api.Error{Code: api.CodeEnded}) {
		t.Fatalf("Release: %v", err)
	}
}

func TestClientCloseAfterServerEnded(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	Send(ctx, sc, api.Ready{Client: "_cabcdefghijklmnop"})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The server ends and closes before the client's close frame can arrive.
	Send(ctx, sc, api.End{Reason: api.EndError, Error: api.Errorf(api.CodeStopping, "shutting down")})
	sc.Close()
	if err := cl.Close(ctx); !errors.Is(err, &api.Error{Code: api.CodeStopping}) {
		t.Fatalf("Close: %v, want the end frame's error", err)
	}
}

func TestClientAcquireCancelKeepsStream(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(8)
	Send(ctx, sc, api.Ready{Client: "_cabcdefghijklmnop"})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	actx, cancel := context.WithCancel(ctx)
	got := make(chan error, 1)
	go func() {
		_, err := cl.Acquire(actx, api.AcquireOptions{})
		got <- err
	}()
	recvFrame[api.Acquire](t, ctx, sc)
	cancel()
	if err := want(t, ctx, got); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire: %v", err)
	}
	if err := cl.Send(ctx, api.Ping{ID: 1}); err != nil {
		t.Fatalf("the stream ended with the canceled call: %v", err)
	}
	Send(ctx, sc, api.Pong{ID: 1})
	if f, err := cl.Recv(ctx); err != nil || f != (api.Pong{ID: 1}) {
		t.Fatalf("got %v %#v", err, f)
	}
}

func TestClientCloseReleasesReaderAfterUnreadEnd(t *testing.T) {
	ctx := testCtx(t)
	cc, sc := Pair(clientBuffer + 8)
	Send(ctx, sc, api.Ready{Client: "_cabcdefghijklmnop"})
	cl, err := Dial(ctx, cc, nil, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for range clientBuffer {
		Send(ctx, sc, api.Output{Data: []byte("x")})
	}
	Send(ctx, sc, api.End{Reason: api.EndExited})
	for !cl.isEnded() { // the reader has read the end frame and waits for room in the full buffer
		select {
		case <-ctx.Done():
			t.Fatal("the end frame was never read")
		default:
			runtime.Gosched()
		}
	}
	if err := cl.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want(t, ctx, cl.done)
}

func TestClosedGoesOnTheWireAsStopping(t *testing.T) {
	for _, f := range []api.Frame{
		api.End{Reason: api.EndError, Error: api.Errorf(api.CodeClosed, "the server was shut down")},
		api.ErrorFrame{Error: api.Errorf(api.CodeClosed, "the server was shut down")},
		api.Reply{ReplyTo: 1, Error: api.Errorf(api.CodeClosed, "the server was shut down")},
	} {
		m, err := Encode(f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(m, api.ToClient)
		if err != nil {
			t.Fatal(err)
		}
		var e *api.Error
		switch g := got.(type) {
		case api.End:
			e = g.Error
		case api.ErrorFrame:
			e = g.Error
		case api.Reply:
			e = g.Error
		}
		if e == nil || e.Code != api.CodeStopping {
			t.Fatalf("%T went out as %+v", f, got)
		}
	}
}
