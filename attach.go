package wisp

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Stream is one open stream: frames in both directions, in order, as described in docs/api.md.
//
// Recv and Send may be called from different goroutines; at most one goroutine calls each at a time. Streams are not
// tied to the context that opened them once the open call has returned.
type Stream interface {
	// Recv returns the next frame from the server: an api text frame value such as api.Reset, or a binary frame
	// value such as api.Output. The last frame is api.End; after it Recv returns io.EOF. A transport failure returns
	// an error and ends the stream. Canceling ctx returns ctx's error and ends the stream abruptly, as if the
	// connection dropped: for an end-on-close stream the heartbeats then decide.
	Recv(ctx context.Context) (api.Frame, error)

	// Send sends a frame to the server: a client frame such as api.Resize, or api.Input for typed bytes. Frames the
	// server rejects come back as api.ErrorFrame through Recv; the stream stays open.
	Send(ctx context.Context, f api.Frame) error

	// Close ends the stream cleanly: it sends close, discards frames until the end frame, and returns the end
	// frame's error, if any. For an end-on-close stream this stops the session. Close after Recv returned the end
	// frame, or after the stream failed, returns nil. Close may be called while another goroutine waits in Recv,
	// the usual way to stop a reader loop; that goroutine's Recv calls then end with the end frame or io.EOF.
	Close(ctx context.Context) error
}

// Attachment is an attach stream on a session's terminal.
//
// Implementations that are not wire clients (in-process sessions, the manager's holder-backed sessions) keep the
// heartbeats of end-on-close streams themselves; wire clients must send pings within the heartbeat interval.
type Attachment interface {
	Stream

	// Ready returns the stream's ready frame: its client ID, effective role, and the complete session object at open.
	Ready() api.Ready

	// Acquire asks for the writer role and returns once the server answered: the writer frame (change acquired) on
	// success, or the *api.Error of the error frame (busy when another client writes and Force is not set, refused
	// on a read-only bridge). The answering frame is also delivered through Recv, in order with the output.
	Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error)

	// Release gives up the writer role and returns once the server confirmed it; the terminal returns to the size it
	// had before this writer resized it. Releasing without holding the role does nothing.
	Release(ctx context.Context) error
}

// Feed is the feed stream of a bridge session: the client sends its program's output (api.Output), state
// (api.FeedState), and exit (api.Exited); the server sends input (api.Input), resizes (api.Resized), and stop
// requests (api.Stop).
type Feed interface {
	Stream

	// Ready returns the stream's ready frame.
	Ready() api.Ready
}

// Lease is a lease stream: after its ready frame it carries only heartbeats, close, and end. Its end stops the
// session.
type Lease interface {
	Stream

	// Ready returns the stream's ready frame, with the heartbeat interval to keep.
	Ready() api.Ready
}

// TopicStream is a group's topics stream. Which frames a client may send depends on its role (see api.TopicRole):
// controllers send api.Push and api.Call, displays send api.Emit and, holding the keyboard, api.Call; both send
// api.Reply to calls they receive.
type TopicStream interface {
	Stream

	// Ready returns the stream's ready frame.
	Ready() api.Ready
}
