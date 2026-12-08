//go:build !windows

package holder

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// A confirmation that arrived after an earlier transfer gave up waiting for it, or that names other bytes, must not
// stand in for the confirmation of the transfer under way.
func TestHandStateIgnoresStaleConfirmation(t *testing.T) {
	a, b := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cc := &ctlConn{h: &Holder{log: slog.New(slog.DiscardHandler)}, c: stream.NewPipe(a, stream.PipeOptions{}),
		stored: make(chan proto.StateStored, 1)}
	cc.ctx, cc.cancel = context.WithCancel(ctx)
	defer cc.cancel()
	cc.stored <- proto.StateStored{Size: 99} // the late answer to an earlier transfer
	state := []byte("the state of the transfer under way")
	got := make(chan error, 1)
	go func() { got <- cc.handState(ctx, state) }()
	mgr := stream.NewPipe(b, stream.PipeOptions{})
	for {
		m, err := mgr.ReadFrame(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f, err := proto.Decode(m)
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := f.(proto.StateEnd); ok {
			// A late confirmation of another transfer and the real one arrive back to back, as the receive loop
			// queues them, before the transfer looks.
			cc.confirm(proto.StateStored{Size: e.Size, Sum: "another transfer"})
			cc.confirm(proto.StateStored{Size: e.Size, Sum: e.Sum})
			break
		}
	}
	if err := <-got; err != nil {
		t.Fatalf("the transfer failed on a stale confirmation: %v", err)
	}
}

// The receive loop's queue keeps the newest confirmation: confirmations arrive in order, so a queued one is older.
func TestConfirmKeepsTheNewest(t *testing.T) {
	cc := &ctlConn{stored: make(chan proto.StateStored, 1)}
	cc.confirm(proto.StateStored{Size: 1, Sum: "older"})
	cc.confirm(proto.StateStored{Size: 2, Sum: "newer"})
	if got := <-cc.stored; got.Sum != "newer" {
		t.Fatalf("queued %+v, want the newer confirmation", got)
	}
}
