//go:build linux || darwin

package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrStale is returned when a socket file exists at the path but no server answers on it, and the caller did not
// allow removing it.
var ErrStale = errors.New("local: a stale socket exists at the path")

// ListenUnix listens on a unix socket at path. The socket's directory is created with mode 0700 when missing, and
// must be a real directory owned by the current user; group and other permissions on it are removed. The socket file
// gets mode 0600. A socket already at the path fails with [ErrInUse] when a server answers on it, and with
// [ErrStale] otherwise unless o.RemoveStale is set. Every accepted connection's peer is checked with o.Allow
// (SO_PEERCRED on Linux, LOCAL_PEERCRED on macOS). Closing the listener removes the socket file.
func ListenUnix(path string, o ListenOptions) (net.Listener, error) {
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("local: %s exists and is not a socket", path)
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("%w: %s", ErrInUse, path)
		}
		if !o.RemoveStale {
			return nil, fmt.Errorf("%w: %s", ErrStale, path)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("local: removing the stale socket: %w", err)
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// The directory is private, so nobody else can reach the socket before its mode is set.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, err
	}
	allow := o.Allow
	if allow == nil {
		allow = sameUser
	}
	return &checkedListener{Listener: l, allow: allow, ident: unixPeer, log: loggerOr(o.Logger)}, nil
}

// DialUnix connects to a unix socket and refuses a server that runs as a different user, so a process that took
// over the socket path cannot collect the client's tokens.
func DialUnix(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	p, err := unixPeer(c)
	if err == nil {
		err = sameUser(p)
	}
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("local: the server at %s: %w", path, err)
	}
	return &peerConn{Conn: c, peer: p}, nil
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("local: %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("local: %s belongs to uid %d, not to the current user", dir, st.Uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, fi.Mode().Perm()&0o700)
	}
	return nil
}

func sameUser(p Peer) error {
	if p.UID != os.Getuid() {
		return peerErr("uid %d", p.UID)
	}
	return nil
}

func unixPeer(c net.Conn) (Peer, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return Peer{UID: -1}, fmt.Errorf("local: not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Peer{UID: -1}, err
	}
	var p Peer
	var perr error
	if err := raw.Control(func(fd uintptr) { p, perr = peerCred(int(fd)) }); err != nil {
		return Peer{UID: -1}, err
	}
	return p, perr
}

// checkedListener drops connections whose peer fails the check.
type checkedListener struct {
	net.Listener
	allow AllowFunc
	ident func(net.Conn) (Peer, error)
	log   *slog.Logger
}

// Accept returns the next connection whose peer passes the check. Refused peers are logged and closed; they never
// make Accept fail, so a server's accept loop keeps running.
func (l *checkedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		p, err := l.ident(c)
		if err == nil {
			err = l.allow(p)
		}
		if err != nil {
			l.log.Warn("refused a local connection", "peer", p.String(), "err", err)
			_ = c.Close()
			continue
		}
		return &peerConn{Conn: c, peer: p}, nil
	}
}

type peerConn struct {
	net.Conn
	peer Peer
}

func (c *peerConn) Peer() Peer { return c.peer }
