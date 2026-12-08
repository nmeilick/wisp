package stream

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// scriptConn is a Conn whose client sends a fixed list of messages and then goes away; writes are counted.
type scriptConn struct {
	mu      sync.Mutex
	in      []Message
	drained chan struct{}
	writes  int
}

func (c *scriptConn) ReadFrame(context.Context) (Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.in) == 0 {
		select {
		case <-c.drained:
		default:
			close(c.drained)
		}
		return Message{}, io.EOF
	}
	m := c.in[0]
	c.in = c.in[1:]
	return m, nil
}

func (c *scriptConn) WriteFrame(context.Context, Message) error {
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
	return nil
}

func (c *scriptConn) Close() error { return nil }

// sinkBackend takes every frame without pushing back, answers pings and closes, and ends when its context does.
type sinkBackend struct {
	ready api.Ready
	out   chan api.Frame
}

func (b *sinkBackend) Ready() api.Ready { return b.ready }

func (b *sinkBackend) Recv(ctx context.Context) (api.Frame, error) {
	select {
	case f := <-b.out:
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *sinkBackend) Send(_ context.Context, f api.Frame) error {
	var reply api.Frame
	switch f := f.(type) {
	case api.Close:
		reply = api.End{Reason: api.EndClosed}
	case api.Ping:
		reply = api.Pong(f)
	case api.Call:
		reply = api.Reply{ReplyTo: f.ID}
	default:
		return nil
	}
	select {
	case b.out <- reply:
	default:
	}
	return nil
}

func (b *sinkBackend) Close(context.Context) error { return nil }

// recvBackend is a backend without Send, as an events stream is.
type recvBackend struct{ b *sinkBackend }

func (r recvBackend) Recv(ctx context.Context) (api.Frame, error) { return r.b.Recv(ctx) }
func (r recvBackend) Close(ctx context.Context) error             { return r.b.Close(ctx) }

// FuzzServe opens a stream with the first line of the input and sends the other lines as client frames (a line
// starting with a zero byte as a binary frame). Serve must handle them without failing and end when its context is
// canceled.
func FuzzServe(f *testing.F) {
	f.Add([]byte(`{"type":"open","stream":"attach","session":"x","attach":{"role":"writer","end_on_close":true}}` + "\n" +
		`{"type":"resize","cols":80,"rows":24}` + "\n\x00\x02hi\n" + `{"type":"ping","id":1}` + "\n" + `{"type":"close"}`))
	f.Add([]byte(`{"type":"open","stream":"topics","group":"g","topics":{"keyboard":true}}` + "\n" +
		`{"type":"call","topic":"t","id":3,"data":1}` + "\n" + `{"type":"emit","topic":"k","data":"x"}`))
	f.Add([]byte(`{"type":"open","stream":"feed","session":"x","feed":{}}` + "\n" + `{"type":"state","title":"t"}` +
		"\n\x00\x01out\n" + `{"type":"exit","code":3}`))
	f.Add([]byte(`{"type":"open","stream":"events","events":{}}` + "\n" + `{"type":"ping","id":9}`))
	f.Add([]byte(`{"type":"open","stream":"lease","session":"x","lease":{"heartbeat_ms":1000}}` + "\n" + `{"type":"ping"}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		lines := bytes.Split(data, []byte("\n"))
		c := &scriptConn{drained: make(chan struct{})}
		for _, l := range lines {
			if len(l) > 0 && l[0] == 0 {
				c.in = append(c.in, Message{Data: l[1:], Binary: true})
			} else {
				c.in = append(c.in, Message{Data: l})
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		open, err := ReadOpen(ctx, c, api.DefaultLimits())
		if err != nil {
			return
		}
		b := &sinkBackend{out: make(chan api.Frame, 16)}
		b.ready.Client = "_cabcdefghijklmnop"
		if (open.Attach != nil && open.Attach.EndOnClose) || open.Stream == api.StreamLease {
			b.ready.Heartbeat = api.Duration(time.Second)
		}
		var o ServeOptions
		var be Backend = b
		if open.Stream == api.StreamEvents {
			o.Ready, be = b.ready, recvBackend{b}
		}
		o.Clock = newFakeClock()
		o.EndTimeout = time.Second
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, c, open.Stream, be, o) }()
		select {
		case <-c.drained:
		case <-done:
			return
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not read the client's frames")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Serve did not end after its context was canceled")
		}
	})
}
