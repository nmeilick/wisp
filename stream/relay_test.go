package stream

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestRelayPassesFramesThrough(t *testing.T) {
	ctx := testCtx(t)
	client, cr := Pair(8)
	ur, upstream := Pair(8)
	done := make(chan error, 1)
	go func() { done <- Relay(ctx, cr, ur, RelayOptions{Kind: api.StreamAttach}) }()

	// Upstream to client: bytes arrive unchanged, even a binary kind nobody knows.
	down := []Message{
		{Data: []byte{0x7f, 1, 2, 3}, Binary: true},
		{Data: []byte{api.KindOutput | api.KindTimestamped, 0, 0, 0, 0, 0, 0, 0, 1, 'x'}, Binary: true},
		{Data: []byte(`{"type":"mode","modes":{},"future_member":1}`)},
	}
	for _, m := range down {
		if err := upstream.WriteFrame(ctx, m); err != nil {
			t.Fatal(err)
		}
		got, err := client.ReadFrame(ctx)
		if err != nil || got.Binary != m.Binary || !bytes.Equal(got.Data, m.Data) {
			t.Fatalf("relayed %v %q, want %q", err, got.Data, m.Data)
		}
	}

	// Client to upstream: invalid frames are answered by the relay, valid ones forwarded as they arrived.
	if err := Send(ctx, client, api.FeedState{}); err != nil {
		t.Fatal(err)
	}
	f, err := Recv(ctx, client, api.ToClient)
	if ef, ok := f.(api.ErrorFrame); err != nil || !ok || ef.Error.Code != api.CodeBadRequest {
		t.Fatalf("got %v %#v, want an error frame", err, f)
	}
	in := Message{Data: []byte{api.KindInput, 'l', 's'}, Binary: true}
	if err := client.WriteFrame(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got, err := upstream.ReadFrame(ctx); err != nil || !bytes.Equal(got.Data, in.Data) {
		t.Fatalf("upstream got %v %q", err, got.Data)
	}

	// The end frame finishes the relay.
	if err := Send(ctx, upstream, api.End{Reason: api.EndExited}); err != nil {
		t.Fatal(err)
	}
	if f, err := Recv(ctx, client, api.ToClient); err != nil || f.(api.End).Reason != api.EndExited {
		t.Fatalf("got %v %#v", err, f)
	}
	if err := want(t, ctx, done); err != nil {
		t.Fatalf("Relay: %v", err)
	}
}

// TestRelayDropsClientThatStopsReading fills the client's buffer and checks that the relay gives up on the client
// after its write timeout instead of holding the stream open.
func TestRelayDropsClientThatStopsReading(t *testing.T) {
	ctx := testCtx(t)
	_, cr := Pair(1)
	ur, upstream := Pair(8)
	done := make(chan error, 1)
	go func() {
		done <- Relay(ctx, cr, ur, RelayOptions{Kind: api.StreamAttach, WriteTimeout: 20 * time.Millisecond})
	}()
	out := Message{Data: []byte{api.KindOutput, 'x'}, Binary: true}
	go func() {
		for upstream.WriteFrame(ctx, out) == nil {
		}
	}()
	if err := want(t, ctx, done); err == nil {
		t.Fatal("Relay returned nil for a client that stopped reading")
	}
}

// TestRelayShutdownSendsEnd cancels the relay's context and checks that the client gets end{shutdown}. The client
// side is a pipe, which closes when a read's context is canceled, as real transports do.
func TestRelayShutdownSendsEnd(t *testing.T) {
	ctx := testCtx(t)
	a, b := net.Pipe()
	client, cr := NewPipe(a, PipeOptions{}), NewPipe(b, PipeOptions{})
	ur, _ := Pair(8)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Relay(rctx, cr, ur, RelayOptions{Kind: api.StreamAttach}) }()
	cancel()
	if f, err := Recv(ctx, client, api.ToClient); err != nil || f.(api.End).Reason != api.EndShutdown {
		t.Fatalf("got %v %#v, want end{shutdown}", err, f)
	}
	if err := want(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Relay: %v, want context.Canceled", err)
	}
}

// TestRelayStopCutsOutput revokes a relayed stream and checks that the next upstream frame is replaced by the end
// frame Stop returns, and that Observe sees text frames before that.
func TestRelayStopCutsOutput(t *testing.T) {
	ctx := testCtx(t)
	client, cr := Pair(8)
	ur, upstream := Pair(8)
	var stopped atomic.Bool
	var seen atomic.Value
	o := RelayOptions{Kind: api.StreamAttach,
		Stop: func() *api.End {
			if stopped.Load() {
				return &api.End{Reason: api.EndRevoked}
			}
			return nil
		},
		Observe: func(f api.Frame) { seen.Store(f) },
	}
	done := make(chan error, 1)
	go func() { done <- Relay(ctx, cr, ur, o) }()
	if err := Send(ctx, upstream, api.Writer{Change: api.WriterAcquired}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ReadFrame(ctx); err != nil {
		t.Fatal(err)
	}
	if w, ok := seen.Load().(api.Writer); !ok || w.Change != api.WriterAcquired {
		t.Fatalf("Observe saw %#v", seen.Load())
	}
	stopped.Store(true)
	if err := upstream.WriteFrame(ctx, Message{Data: []byte{api.KindOutput, 'x'}, Binary: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := Recv(ctx, client, api.ToClient); err != nil || f.(api.End).Reason != api.EndRevoked {
		t.Fatalf("got %v %#v, want end{revoked}", err, f)
	}
	if err := want(t, ctx, done); err != nil {
		t.Fatalf("Relay: %v", err)
	}
}

// failWrites is a Conn whose writes fail while its reads work.
type failWrites struct{ Conn }

func (failWrites) WriteFrame(context.Context, Message) error { return errors.New("broken") }

// TestRelayUpstreamWriteFailureEndsClient checks that a client whose frame cannot reach upstream gets end{error}.
func TestRelayUpstreamWriteFailureEndsClient(t *testing.T) {
	ctx := testCtx(t)
	client, cr := Pair(8)
	ur, _ := Pair(8)
	done := make(chan error, 1)
	go func() { done <- Relay(ctx, cr, failWrites{ur}, RelayOptions{Kind: api.StreamAttach}) }()
	if err := client.WriteFrame(ctx, Message{Data: []byte{api.KindInput, 'x'}, Binary: true}); err != nil {
		t.Fatal(err)
	}
	if f, err := Recv(ctx, client, api.ToClient); err != nil || f.(api.End).Reason != api.EndError {
		t.Fatalf("got %v %#v, want end{error}", err, f)
	}
	want(t, ctx, done)
}
