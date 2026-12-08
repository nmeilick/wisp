package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/stream"
)

// rawStream is a holder's attach, feed, or lease stream opened for a relay: a wire server that serves it hands the
// client straight to the holder's connection (stream.Upstreamer), so frames reach the client as the holder encoded
// them. Go callers that use it as a stream get a decoding client over the same connection instead.
type rawStream struct {
	conn  stream.Conn
	first stream.Message // the ready frame, already read
	ready api.Ready
	log   *slog.Logger
	// relays counts the streams handed to a relay, for the backend's diagnostics.
	relays *atomic.Int64

	mu     sync.Mutex
	client *stream.Client
	taken  bool
}

var _ stream.Upstreamer = (*rawStream)(nil)

// openRaw opens a stream of the holder's session and reads its ready frame, so a refusal is still an error of the
// open.
func openRaw(ctx context.Context, c *holder.Conn, open api.Open, log *slog.Logger, relays *atomic.Int64) (*rawStream, error) {
	sc, err := c.Stream(ctx)
	if err != nil {
		return nil, unreachable(c.ID(), err)
	}
	return readyRaw(ctx, c, sc, open, log, relays)
}

// readyRaw sends the open on sc and reads the ready frame.
func readyRaw(ctx context.Context, c *holder.Conn, sc stream.Conn, open api.Open, log *slog.Logger,
	relays *atomic.Int64) (*rawStream, error) {
	if err := stream.Send(ctx, sc, open); err != nil {
		_ = sc.Close()
		return nil, unreachable(c.ID(), err)
	}
	m, err := sc.ReadFrame(ctx)
	if err != nil {
		_ = sc.Close()
		return nil, unreachable(c.ID(), err)
	}
	f, err := stream.Decode(m, api.ToClient)
	if err != nil {
		_ = sc.Close()
		return nil, err
	}
	switch f := f.(type) {
	case api.Ready:
		return &rawStream{conn: sc, first: m, ready: f, log: log, relays: relays}, nil
	case api.End:
		_ = sc.Close()
		if f.Error != nil {
			return nil, f.Error
		}
		return nil, api.Errorf(api.CodeInternal, "the holder ended the stream at once (%s)", f.Reason)
	}
	_ = sc.Close()
	return nil, api.Errorf(api.CodeInternal, "the holder answered the open with %s", f.FrameType())
}

// openRawCompat opens an attach stream like openRaw, adapted to a holder from before require_no_boxes
// (holder.CompatAttach).
func openRawCompat(ctx context.Context, c *holder.Conn, o api.AttachOptions, id api.ID, log *slog.Logger,
	relays *atomic.Int64) (*rawStream, error) {
	sc, err := c.Stream(ctx)
	if err != nil {
		return nil, unreachable(c.ID(), err)
	}
	sc, o = holder.CompatAttach(c, sc, o)
	return readyRaw(ctx, c, sc, api.Open{Stream: api.StreamAttach, Session: string(id), Attach: &o}, log, relays)
}

func unreachable(id api.ID, err error) error {
	if e, ok := errors.AsType[*api.Error](err); ok {
		return e
	}
	return api.Errorf(api.CodeUnavailable, "the holder of %s is not reachable: %v", id, err)
}

// Upstream hands the holder's connection to a relay, unless a Go caller has started reading the stream.
func (r *rawStream) Upstream() (stream.Conn, func(context.Context, api.Frame) error, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil || r.taken {
		return nil, nil, false
	}
	r.taken = true
	if r.relays != nil {
		r.relays.Add(1)
	}
	return r.conn, nil, true
}

func (r *rawStream) Ready() api.Ready { return r.ready }

// decoded returns the client that serves Go callers, creating it on first use.
func (r *rawStream) decoded(ctx context.Context) (*stream.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken {
		return nil, api.Errorf(api.CodeNoRoute, "the stream was handed to a relay")
	}
	if r.client == nil {
		c, err := stream.Dial(ctx, &replayConn{Conn: r.conn, first: &r.first}, nil, stream.ClientOptions{Logger: r.log})
		if err != nil {
			return nil, err
		}
		r.client = c
	}
	return r.client, nil
}

func (r *rawStream) Recv(ctx context.Context) (api.Frame, error) {
	c, err := r.decoded(ctx)
	if err != nil {
		return nil, err
	}
	return c.Recv(ctx)
}

func (r *rawStream) Send(ctx context.Context, f api.Frame) error {
	r.mu.Lock()
	taken := r.taken
	r.mu.Unlock()
	if taken {
		// The relay owns the connection; a close the manager asks for (a revocation) drops it.
		if _, ok := f.(api.Close); ok {
			return r.conn.Close()
		}
		return api.Errorf(api.CodeNoRoute, "the stream was handed to a relay")
	}
	c, err := r.decoded(ctx)
	if err != nil {
		return err
	}
	return c.Send(ctx, f)
}

func (r *rawStream) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	c, err := r.decoded(ctx)
	if err != nil {
		return api.Writer{}, err
	}
	return c.Acquire(ctx, o)
}

func (r *rawStream) Release(ctx context.Context) error {
	c, err := r.decoded(ctx)
	if err != nil {
		return err
	}
	return c.Release(ctx)
}

// Close closes the stream cleanly for Go callers, and releases the connection after a relay.
func (r *rawStream) Close(ctx context.Context) error {
	r.mu.Lock()
	c, taken := r.client, r.taken
	r.mu.Unlock()
	switch {
	case taken:
		return r.conn.Close()
	case c != nil:
		return c.Close(ctx)
	}
	// Opened but never used: ask the holder to end it, then drop the connection.
	_ = stream.Send(ctx, r.conn, api.Close{})
	return r.conn.Close()
}

// replayConn returns a frame already read before the connection's own frames.
type replayConn struct {
	stream.Conn
	mu    sync.Mutex
	first *stream.Message
}

func (c *replayConn) ReadFrame(ctx context.Context) (stream.Message, error) {
	c.mu.Lock()
	m := c.first
	c.first = nil
	c.mu.Unlock()
	if m != nil {
		return *m, nil
	}
	return c.Conn.ReadFrame(ctx)
}
