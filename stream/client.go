package stream

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Frame IDs the client assigns itself: heartbeat pings carry heartbeatID, and Acquire and Release carry autoID plus
// random bits chosen per client, so a writer frame that a server sends to several clients answers only the
// requester's call. Pongs to heartbeat pings never reach the caller; callers' own frame IDs should stay below
// autoID.
const (
	heartbeatID uint64 = 1 << 63
	autoID      uint64 = 1 << 62
)

// clientBuffer is how many frames the client reads ahead of Recv.
const clientBuffer = 256

// requestWriteTimeout bounds writing the frame of a synchronous call.
const requestWriteTimeout = time.Minute

// ClientOptions configure [Dial].
type ClientOptions struct {
	// RawBinary makes Recv return binary frames as [Message] values instead of decoding them, so a relay can pass
	// them on without re-encoding.
	RawBinary bool
	// NoHeartbeat turns off the pings the client sends on its own on end-on-close streams (those whose ready frame
	// carries heartbeat_ms). Without them the caller must send api.Ping within every interval.
	NoHeartbeat bool
	Clock       Clock
	Logger      *slog.Logger
}

// Client is the client side of one stream over a Conn. It implements wisp.Attachment, wisp.Feed, wisp.Lease,
// wisp.TopicStream, and wisp.EventStream; which frames make sense depends on the stream that was opened.
//
// A goroutine reads ahead of Recv, up to a few hundred frames. It answers Acquire and Release and swallows the pongs
// of the client's own heartbeats, so a lease holder needs no Recv loop. Synchronous calls need Recv to keep up on
// streams with output. Recv skips text frame types and binary kinds it does not know. On an end-on-close stream the
// client pings on its own every heartbeat interval unless ClientOptions.NoHeartbeat is set.
type Client struct {
	conn  Conn
	ready api.Ready
	o     ClientOptions
	log   *slog.Logger
	idTag uint64 // random bits of this client's request IDs

	frames chan api.Frame // read ahead for Recv; closed after the end frame or a read failure
	done   chan struct{}  // closed when the reader stopped
	stop   chan struct{}  // closed when the stream is abandoned, so a reader blocked on a full buffer gives up
	once   sync.Once      // closes stop

	mu      sync.Mutex
	ended   bool     // the stream ended: end frame read, transport failed, or abandoned
	end     *api.End // the end frame, when one arrived
	endSeen bool     // Recv returned the end frame
	readErr error    // the read failure, reported once by Recv
	waiters map[uint64]chan api.Frame
	nextID  uint64
	hb      Timer
	hbSeq   uint64
}

var (
	_ wisp.Attachment  = (*Client)(nil)
	_ wisp.Feed        = (*Client)(nil)
	_ wisp.Lease       = (*Client)(nil)
	_ wisp.TopicStream = (*Client)(nil)
	_ wisp.EventStream = (*Client)(nil)
)

// Dial opens a stream on c. When open is non-nil it is sent first, as raw pipes need; over transports whose own
// request opened the stream (a WebSocket URL) pass nil. Dial then waits for the ready frame. An end frame instead of
// ready fails with the end's error. On any failure c is closed.
func Dial(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (*Client, error) {
	if open != nil {
		if err := Send(ctx, c, *open); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	f, err := Recv(ctx, c, api.ToClient)
	if err != nil {
		_ = c.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	switch f := f.(type) {
	case api.Ready:
		return newClient(c, f, o), nil
	case api.End:
		_ = c.Close()
		return nil, endError(f)
	default:
		_ = c.Close()
		return nil, errProtocol("the server answered open with %q instead of ready", f.FrameType())
	}
}

// DialAttachment is [Dial] for an attach stream; open, when set, must open one.
func DialAttachment(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (wisp.Attachment, error) {
	return dialKind(ctx, c, open, api.StreamAttach, o)
}

// DialFeed is [Dial] for a feed stream; open, when set, must open one.
func DialFeed(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (wisp.Feed, error) {
	return dialKind(ctx, c, open, api.StreamFeed, o)
}

// DialLease is [Dial] for a lease stream; open, when set, must open one.
func DialLease(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (wisp.Lease, error) {
	return dialKind(ctx, c, open, api.StreamLease, o)
}

// DialEvents is [Dial] for an events stream; open, when set, must open one.
func DialEvents(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (wisp.EventStream, error) {
	return dialKind(ctx, c, open, api.StreamEvents, o)
}

// DialTopics is [Dial] for a topics stream; open, when set, must open one.
func DialTopics(ctx context.Context, c Conn, open *api.Open, o ClientOptions) (wisp.TopicStream, error) {
	return dialKind(ctx, c, open, api.StreamTopics, o)
}

func dialKind(ctx context.Context, c Conn, open *api.Open, k api.StreamKind, o ClientOptions) (*Client, error) {
	if open != nil && open.Stream != k {
		_ = c.Close()
		return nil, api.Invalid("stream", "opening a %s stream with a %s open frame", k, open.Stream)
	}
	return Dial(ctx, c, open, o)
}

func newClient(c Conn, ready api.Ready, o ClientOptions) *Client {
	cl := &Client{
		conn:    c,
		ready:   ready,
		o:       o,
		log:     loggerOr(o.Logger),
		idTag:   rand.Uint64() & (autoID - 1) &^ (1<<32 - 1),
		frames:  make(chan api.Frame, clientBuffer),
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
		waiters: map[uint64]chan api.Frame{},
	}
	go cl.readLoop()
	if hb := ready.Heartbeat.Std(); hb > 0 && !o.NoHeartbeat {
		cl.mu.Lock()
		cl.hb = clockOr(o.Clock).AfterFunc(hb, func() { cl.beat(hb) })
		cl.mu.Unlock()
	}
	return cl
}

// Ready returns the stream's ready frame.
func (c *Client) Ready() api.Ready { return c.ready }

// readLoop reads until the end frame or a failure and hands frames to Recv and answers to synchronous calls.
func (c *Client) readLoop() {
	defer close(c.done)
	defer close(c.frames)
	for {
		m, err := c.conn.ReadFrame(context.Background())
		if err != nil {
			c.fail(err)
			return
		}
		var f api.Frame
		if m.Binary && c.o.RawBinary {
			if m.FrameType() == "" {
				continue
			}
			f = m
		} else if f, err = Decode(m, api.ToClient); err != nil {
			c.fail(err)
			return
		}
		switch v := f.(type) {
		case api.Unknown, api.UnknownBinary:
			continue
		case api.Pong:
			if v.ID&heartbeatID != 0 {
				continue
			}
		case api.Writer:
			c.answer(v.ID, v)
		case api.ErrorFrame:
			c.answer(v.ID, v)
		case api.End:
			c.finish(&v)
			c.deliver(v)
			return
		}
		if !c.deliver(f) {
			return
		}
	}
}

// deliver queues f for Recv; it gives up when the stream was abandoned.
func (c *Client) deliver(f api.Frame) bool {
	select {
	case c.frames <- f:
		return true
	case <-c.stop:
		return false
	}
}

// fail ends the stream after a read failure; an abandoned stream's failure is not reported.
func (c *Client) fail(err error) {
	c.mu.Lock()
	if !c.ended {
		c.readErr = err
	}
	c.mu.Unlock()
	c.finish(nil)
}

// answer hands f to the synchronous call waiting for id.
func (c *Client) answer(id uint64, f api.Frame) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	ch, ok := c.waiters[id]
	delete(c.waiters, id)
	c.mu.Unlock()
	if ok {
		ch <- f
	}
}

// Recv returns the next frame from the server. The last is api.End, after which Recv returns io.EOF. A transport
// failure is returned once, then io.EOF. Canceling ctx ends the stream abruptly, as if the connection dropped.
func (c *Client) Recv(ctx context.Context) (api.Frame, error) {
	select {
	case f, ok := <-c.frames:
		if ok {
			if _, end := f.(api.End); end {
				c.mu.Lock()
				c.endSeen = true
				c.mu.Unlock()
			}
			return f, nil
		}
		c.mu.Lock()
		err := c.readErr
		c.readErr = nil
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return nil, io.EOF
	case <-ctx.Done():
		c.finish(nil)
		return nil, ctx.Err()
	}
}

// Send sends a frame to the server.
func (c *Client) Send(ctx context.Context, f api.Frame) error {
	if c.isEnded() {
		return ErrClosed
	}
	return Send(ctx, c.conn, f)
}

// Acquire asks for the writer role and returns the server's writer frame, or the *api.Error of its error frame.
// The answering frame is also delivered through Recv, in order with the output. Canceling ctx abandons the wait
// without ending the stream.
func (c *Client) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	id := c.requestID()
	return c.request(ctx, id, o.Frame(id))
}

// Release gives up the writer role and returns once the server answered. The answering frame is also delivered
// through Recv. Canceling ctx abandons the wait without ending the stream.
func (c *Client) Release(ctx context.Context) error {
	id := c.requestID()
	_, err := c.request(ctx, id, api.Release{ID: id})
	return err
}

func (c *Client) requestID() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	return autoID | c.idTag | c.nextID&(1<<32-1)
}

// request sends f and waits for the writer or error frame answering id.
func (c *Client) request(ctx context.Context, id uint64, f api.Frame) (api.Writer, error) {
	ch := make(chan api.Frame, 1)
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return api.Writer{}, ErrClosed
	}
	c.waiters[id] = ch
	c.mu.Unlock()
	// The write ignores ctx: a canceled write closes the transport, and canceling a call must not end the stream.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestWriteTimeout)
	err := c.Send(wctx, f)
	cancel()
	if err != nil {
		c.dropWaiter(id)
		return api.Writer{}, err
	}
	select {
	case a, ok := <-ch:
		if !ok {
			return api.Writer{}, ErrClosed
		}
		switch a := a.(type) {
		case api.Writer:
			return a, nil
		case api.ErrorFrame:
			if a.Error != nil {
				return api.Writer{}, a.Error
			}
		}
		return api.Writer{}, api.Errorf(api.CodeInternal, "the server answered with a %s frame without an error", a.FrameType())
	case <-ctx.Done():
		c.dropWaiter(id)
		return api.Writer{}, ctx.Err()
	}
}

func (c *Client) dropWaiter(id uint64) {
	c.mu.Lock()
	delete(c.waiters, id)
	c.mu.Unlock()
}

// Close ends the stream cleanly: it sends close, discards frames until the end frame, and returns the end frame's
// error, if any. Close after Recv returned the end frame, or after the stream failed, returns nil. When ctx is
// canceled first, the connection is dropped and Close returns ctx's error.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	ended, end, seen := c.ended, c.end, c.endSeen
	if ended {
		c.endSeen = true
	}
	c.mu.Unlock()
	if ended {
		c.abandon()
		// The reader may have taken the end frame before Close; its error is still Close's to report.
		if end != nil && end.Error != nil && !seen {
			return end.Error
		}
		return nil
	}
	// A failed write still waits: the server may have sent its end frame and closed before the close arrived.
	sendErr := Send(ctx, c.conn, api.Close{})
	for {
		select {
		case _, ok := <-c.frames:
			if ok {
				continue
			}
		case <-ctx.Done():
			c.finish(nil)
			return ctx.Err()
		}
		break
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.end != nil:
		if c.end.Error != nil {
			return c.end.Error
		}
		return nil
	case sendErr != nil:
		return sendErr
	}
	return c.readErr
}

func (c *Client) isEnded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}

// finish ends the stream: it records the end frame (nil for an abrupt end), stops the heartbeat, fails waiting
// calls, and closes the connection, which also stops the reader.
func (c *Client) finish(end *api.End) {
	if end == nil {
		c.abandon()
	}
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended = true
	c.end = end
	if c.hb != nil {
		c.hb.Stop()
	}
	for id, ch := range c.waiters {
		close(ch)
		delete(c.waiters, id)
	}
	c.mu.Unlock()
	_ = c.conn.Close()
}

// abandon releases a reader blocked on the full buffer; frames nobody will read are dropped. An end frame read
// earlier stays deliverable only while the stream is not abandoned.
func (c *Client) abandon() {
	c.once.Do(func() { close(c.stop) })
}

// beat sends one heartbeat ping and schedules the next once it was written. The write may take up to the whole
// deadline, since a timed-out write closes the transport.
func (c *Client) beat(interval time.Duration) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.hbSeq++
	id := heartbeatID | c.hbSeq
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), HeartbeatMisses*interval)
	err := Send(ctx, c.conn, api.Ping{ID: id})
	cancel()
	if err != nil {
		c.log.Debug("stream heartbeat failed", "err", err)
	}
	c.mu.Lock()
	if !c.ended {
		c.hb.Reset(interval)
	}
	c.mu.Unlock()
}

func loggerOr(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}
