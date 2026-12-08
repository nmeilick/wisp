// Package local provides the local transports of the wire API: unix sockets on Linux and macOS and named pipes on
// Windows, each checked so only the same operating-system user can connect, with the peer's identity attached to
// every accepted connection.
//
// Listeners returned here drop connections whose peer fails the check before any byte is read, so an HTTP server
// behind them never sees a foreign user. [ConnContext] copies the peer into each request's context, where
// [PeerFrom] finds it.
package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
)

// Peer is the identity of the process at the other end of a local connection, as the operating system reports it.
type Peer struct {
	// UID is the peer's user ID on Unix, -1 on Windows.
	UID int
	// PID is the peer's process ID when the system reports it, else 0.
	PID int
	// SID is the peer's user security identifier on Windows ("S-1-5-21-..."), empty on Unix.
	SID string
	// Integrity is the peer's mandatory integrity level on Windows, as the RID of its label (0x1000 low, 0x2000
	// medium, 0x3000 high, 0x4000 system): of the client's token for a server, of the pipe's label for a client.
	// It is 0 on Unix.
	Integrity uint32
}

// String describes the peer for logs and principals, such as "uid:1000 pid:4242" or "sid:S-1-5-21-... pid:4242".
func (p Peer) String() string {
	s := ""
	if p.SID != "" {
		s = "sid:" + p.SID
	} else {
		s = "uid:" + strconv.Itoa(p.UID)
	}
	if p.PID > 0 {
		s += " pid:" + strconv.Itoa(p.PID)
	}
	return s
}

// PeerConn is implemented by connections from this package's listeners and dialers.
type PeerConn interface {
	net.Conn
	// Peer returns the identity of the process at the other end.
	Peer() Peer
}

// AllowFunc decides whether a peer may connect; it returns nil to allow. The default allows only the user the
// current process runs as.
type AllowFunc func(Peer) error

// ListenOptions configure [ListenUnix] and [ListenPipe].
type ListenOptions struct {
	// Allow checks every peer before its connection is handed out; nil allows only the current user.
	Allow AllowFunc
	// RemoveStale removes a leftover unix socket at the path when no server answers on it. Set it only when the
	// caller knows no other server may own the path (it holds the realm lock); otherwise an existing socket fails
	// the listen.
	RemoveStale bool
	Logger      *slog.Logger
}

// DialOptions configure [DialPipeWith].
type DialOptions struct {
	// AllowLowerServer lets an elevated client on Windows trust a pipe server below its own integrity level, down to
	// medium (a normal, non-elevated server of the same user). Off by default: a medium process that took the pipe
	// name before an elevated server started would otherwise receive the elevated client's requests and tokens.
	AllowLowerServer bool
}

// ErrLowerServer is wrapped by the errors of pipe servers refused for running at a lower integrity level than the
// client (a non-elevated server of an elevated client); see DialOptions.AllowLowerServer. It wraps ErrPeer.
var ErrLowerServer = fmt.Errorf("%w: the server runs at a lower integrity level", ErrPeer)

// ErrLowPipe is wrapped by the errors of pipes labelled below medium integrity and below the client's level: a
// sandboxed process of the user holds the name. DialOptions.AllowLowerServer never accepts them. It wraps ErrPeer.
var ErrLowPipe = fmt.Errorf("%w: a lower-integrity process holds the pipe", ErrPeer)

// ErrInUse is returned when another server already listens on the socket path or pipe name.
var ErrInUse = errors.New("local: another server is listening there")

// ErrPeer is wrapped by the errors of peers that fail the identity check: another user, or too low an integrity level.
var ErrPeer = errors.New("local: the peer failed the identity check")

type peerKey struct{}

// ConnContext is an http.Server ConnContext hook: it stores the peer of connections from this package in the
// connection's context.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if pc, ok := c.(PeerConn); ok {
		return WithPeer(ctx, pc.Peer())
	}
	return ctx
}

// WithPeer returns a context that carries the peer, for transports that check peers themselves.
func WithPeer(ctx context.Context, p Peer) context.Context {
	return context.WithValue(ctx, peerKey{}, p)
}

// PeerFrom returns the peer stored by [ConnContext] or [WithPeer].
func PeerFrom(ctx context.Context) (Peer, bool) {
	p, ok := ctx.Value(peerKey{}).(Peer)
	return p, ok
}

func loggerOr(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}

func peerErr(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrPeer}, args...)...)
}
