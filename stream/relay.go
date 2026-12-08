package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp/api"
)

// RelayOptions configure [Relay].
type RelayOptions struct {
	// Kind is the stream being relayed; client frames are validated for it.
	Kind api.StreamKind
	// Limits validate client frames; zero means api.DefaultLimits().
	Limits api.Limits
	// Check, when set, is asked about every valid client frame before it is forwarded; a frame it refuses is
	// answered with an error frame and dropped, like an invalid one. A server that authorizes client frames (an
	// input or acquire on an attach stream) does it here.
	Check func(ctx context.Context, f api.Frame) error
	// Stop, when set, is asked before every frame from upstream reaches the client; an end frame it returns goes to
	// the client instead and ends the relay. A server whose stream can be revoked stops its output here at once.
	Stop func() *api.End
	// Observe, when set, sees every text frame from upstream, decoded, before it reaches the client.
	Observe func(f api.Frame)
	// WriteTimeout bounds each write to the client; a client that accepts nothing for this long counts as gone, and
	// the relay ends. Zero means one minute, as for [Serve].
	WriteTimeout time.Duration
	// EndTimeout bounds writing end{shutdown} when Relay's context is canceled; zero means five seconds.
	EndTimeout time.Duration
	Logger     *slog.Logger
}

// RelayStopper is implemented by server-side streams that may have to cut a relay of them short (a revoked
// stream); a server that relays one puts RelayStop into RelayOptions.Stop.
type RelayStopper interface {
	RelayStop() *api.End
}

// RelayObserver is implemented by server-side streams that follow what a relay of them passes to the client; a
// server that relays one puts RelayObserve into RelayOptions.Observe.
type RelayObserver interface {
	RelayObserve(f api.Frame)
}

// Upstreamer is implemented by server-side streams that are a relay of another server's stream, such as a manager's
// stream of a holder-backed session. A server that would serve such a stream with [Serve] may instead write its
// ready frame and [Relay] the client to the Conn Upstream returns, so frames reach the client unchanged. Upstream
// returns false when the stream cannot be handed over (it has been read from already); after it returned true, the
// stream's Recv, Send, and the rest are not used any more, except Close, which releases what the stream holds once
// the relay ended. check, when not nil, goes into RelayOptions.Check.
type Upstreamer interface {
	Upstream() (c Conn, check func(context.Context, api.Frame) error, ok bool)
}

// Relay passes an open stream between a client and an upstream server, such as a holder serving a session's
// stream. Frames from upstream reach the client unchanged and undecoded; only text frames are inspected for their
// type, to notice the end frame. Frames from the client are decoded and validated with api.ValidateFrame; valid ones
// are forwarded as the bytes that arrived, invalid ones are answered with an error frame and dropped.
//
// Relay returns after upstream's end frame reached the client, or when either side fails; it closes both Conns. A
// client that drops makes Relay close upstream, which sees a dropped connection and applies its own rules
// (heartbeats for end-on-close streams). An upstream that fails without an end frame gives the client
// end{reason:"error"} with code unavailable. Canceling ctx (a server shutdown) gives the client end{shutdown}
// within EndTimeout; Relay then returns ctx's error.
func Relay(ctx context.Context, client, upstream Conn, o RelayOptions) error {
	log := loggerOr(o.Logger)
	limits := limitsOr(o.Limits)
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = time.Minute
	}
	if o.EndTimeout <= 0 {
		o.EndTimeout = 5 * time.Second
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer upstream.Close()
	defer client.Close()
	// Writes outlive ctx by EndTimeout, so a shutdown still delivers end{shutdown}.
	wctx, wcancel := context.WithCancel(context.WithoutCancel(ctx))
	defer wcancel()
	stopWrites := context.AfterFunc(ctx, func() { time.AfterFunc(o.EndTimeout, wcancel) })
	defer stopWrites()
	cw := &endGuard{conn: client, ctx: wctx, timeout: o.WriteTimeout}

	down := make(chan error, 1)
	var downFirst, upFailed atomic.Bool
	go func() {
		err := relayDown(ctx, parent, cw, upstream, &upFailed, o)
		downFirst.Store(true)
		down <- err
		cancel()
	}()

	// Reads are not tied to ctx: transports close on a canceled read, which would lose end{shutdown}. relayDown
	// closes the client on every way out, which ends this loop.
	rctx := context.WithoutCancel(ctx)
	var err error
	for {
		m, rerr := client.ReadFrame(rctx)
		if rerr != nil {
			err = rerr
			break
		}
		f, derr := Decode(m, api.ToServer)
		if derr == nil {
			derr = api.ValidateFrame(o.Kind, f, limits)
		}
		if derr == nil && o.Check != nil {
			derr = o.Check(ctx, f)
		}
		if derr != nil {
			if werr := cw.send(api.ErrorFrame{ID: frameID(f), Error: api.AsError(derr)}, false); werr != nil {
				err = werr
				break
			}
			continue
		}
		if werr := upstream.WriteFrame(ctx, m); werr != nil {
			upFailed.Store(true)
			err = werr
			break
		}
	}
	clientFirst := !downFirst.Load()
	cancel()
	_ = upstream.Close()
	derr := <-down
	switch {
	case derr == errRelayEnded:
		return nil
	case parent.Err() != nil:
		return parent.Err()
	case clientFirst:
		// The client side ended first; its error says why, and upstream's error only reflects the teardown.
		log.Debug("relay client side ended", "stream", o.Kind, "err", err)
		if err == io.EOF {
			return nil
		}
		return err
	}
	return derr
}

var errRelayEnded = errors.New("stream: relay ended")

// endGuard writes to the client, each write bounded by timeout under ctx, and refuses to write anything after the
// end frame.
type endGuard struct {
	conn    Conn
	ctx     context.Context
	timeout time.Duration
	mu      sync.Mutex
	ended   bool
}

func (g *endGuard) write(m Message, end bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ended {
		return nil
	}
	g.ended = end
	ctx, cancel := context.WithTimeout(g.ctx, g.timeout)
	defer cancel()
	return g.conn.WriteFrame(ctx, m)
}

func (g *endGuard) send(f api.Frame, end bool) error {
	m, err := Encode(f)
	if err != nil {
		return err
	}
	return g.write(m, end)
}

// relayDown copies upstream's messages to the client until the end frame. parent is Relay's own context: its
// cancellation is a shutdown.
func relayDown(ctx, parent context.Context, client *endGuard, upstream Conn, upFailed *atomic.Bool,
	o RelayOptions) error {
	for {
		m, err := upstream.ReadFrame(ctx)
		if err != nil {
			var stop *api.End
			if o.Stop != nil {
				stop = o.Stop()
			}
			switch {
			case parent.Err() != nil:
				_ = client.send(api.End{Reason: api.EndShutdown}, true)
			case stop != nil:
				// A revocation that dropped the upstream connection still tells the client why.
				_ = client.send(*stop, true)
			case ctx.Err() == nil || upFailed.Load():
				end := api.End{Reason: api.EndError, Error: api.Errorf(api.CodeUnavailable, "the upstream stream failed: %v", err)}
				_ = client.send(end, true)
			}
			_ = client.conn.Close()
			return err
		}
		if o.Stop != nil {
			if end := o.Stop(); end != nil {
				_ = client.send(*end, true)
				_ = client.conn.Close()
				return errRelayEnded
			}
		}
		isEnd := false
		if !m.Binary {
			isEnd = textType(m.Data) == api.TypeEnd
			if o.Observe != nil {
				if f, err := Decode(m, api.ToClient); err == nil {
					o.Observe(f)
				}
			}
		}
		if err := client.write(m, isEnd); err != nil {
			_ = client.conn.Close()
			return err
		}
		if isEnd {
			_ = client.conn.Close()
			return errRelayEnded
		}
	}
}

type relayKey struct{}

// WithRelay marks a context of a stream open whose caller relays streams that implement [Upstreamer] (a wire server
// does), so a backend that can hand over its upstream connection opens it for that, instead of decoding it for Go
// callers.
func WithRelay(ctx context.Context) context.Context { return context.WithValue(ctx, relayKey{}, true) }

// RelayWanted reports whether ctx was marked with [WithRelay].
func RelayWanted(ctx context.Context) bool { v, _ := ctx.Value(relayKey{}).(bool); return v }
