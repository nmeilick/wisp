//go:build linux || darwin

package holder

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nmeilick/wisp/api"
)

// maxSocketPath is the longest unix socket path both Linux (108) and macOS (104) accept, with room for the NUL.
const maxSocketPath = 103

const (
	sockPrefix = "h-"
	sockSuffix = ".sock"
)

// Prefix returns the start of every holder socket path in the rendezvous, for sandbox rules.
func (r Rendezvous) Prefix() string { return filepath.Join(r.Dir, sockPrefix) }

// Path returns the socket path of a holder.
func (r Rendezvous) Path(id api.ID) string {
	return filepath.Join(r.Dir, sockPrefix+string(id)+sockSuffix)
}

// Prepare creates the directory if needed and checks that it is private to the user: a real directory (not a
// symbolic link) owned by the user. A directory of the user with a wider mode is narrowed to 0700.
func (r Rendezvous) Prepare() error {
	if r.Dir == "" {
		return errors.New("holder: no rendezvous directory")
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return fmt.Errorf("holder: rendezvous directory: %w", err)
	}
	fi, err := os.Lstat(r.Dir)
	if err != nil {
		return fmt.Errorf("holder: rendezvous directory: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("holder: %s is not a directory owned by this user", r.Dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(r.Dir, 0o700); err != nil {
			return fmt.Errorf("holder: rendezvous directory: %w", err)
		}
	}
	return nil
}

// Listen creates a holder's socket. It binds under a temporary name, listens, and only then renames the socket into
// place, so a manager never finds a socket that refuses connections and mistakes it for a stale one. Listen fails
// when a socket with the final name exists.
func (r Rendezvous) Listen(id api.ID) (Listener, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if err := r.Prepare(); err != nil {
		return nil, err
	}
	final := r.Path(id)
	if len(final) > maxSocketPath {
		return nil, fmt.Errorf("holder: socket path %s is longer than %d bytes; use a shorter runtime directory", final, maxSocketPath)
	}
	if _, err := os.Lstat(final); err == nil {
		return nil, fmt.Errorf("holder: %s already exists", final)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	tmp := filepath.Join(r.Dir, ".t-"+hex.EncodeToString(rnd[:]))
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("holder: listen: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(tmp, 0o600); err != nil {
		ln.Close()
		os.Remove(tmp)
		return nil, err
	}
	// link fails if the final name appeared meanwhile, where rename would replace it.
	if err := os.Link(tmp, final); err != nil {
		ln.Close()
		os.Remove(tmp)
		return nil, fmt.Errorf("holder: publish socket: %w", err)
	}
	os.Remove(tmp)
	return &peerChecked{Listener: ln, check: checkPeer}, nil
}

// listenerFromFile rebuilds a listener inherited across exec.
func listenerFromFile(f *os.File) (Listener, error) {
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	return &peerChecked{Listener: ln, check: checkPeer}, nil
}

// listenerFile returns a duplicate of the listener's descriptor, for handing it across exec.
func listenerFile(l Listener) (*os.File, error) {
	pc, ok := l.(*peerChecked)
	if !ok {
		return nil, errors.New("holder: foreign listener")
	}
	ul, ok := pc.Listener.(*net.UnixListener)
	if !ok {
		return nil, errors.New("holder: not a unix listener")
	}
	return ul.File()
}

// Unpublish removes a holder's socket; a holder calls it when it ends.
func (r Rendezvous) Unpublish(id api.ID) error {
	if err := checkID(id); err != nil {
		return err
	}
	err := os.Remove(r.Path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveStale removes the socket of a holder that is gone. Only the manager holding the realm lock calls it, and
// only after Dial failed with ErrStale.
func (r Rendezvous) RemoveStale(id api.ID) error { return r.Unpublish(id) }

// List returns the IDs of the holders whose sockets exist, live or stale.
func (r Rendezvous) List() ([]api.ID, error) {
	ents, err := os.ReadDir(r.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []api.ID
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, sockPrefix) || !strings.HasSuffix(n, sockSuffix) {
			continue
		}
		id := api.ID(strings.TrimSuffix(strings.TrimPrefix(n, sockPrefix), sockSuffix))
		if id.Valid(api.KindSession) && e.Type()&os.ModeSocket != 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// Dial connects to a holder and checks that it runs as the same user. A socket without a holder behind it fails
// with ErrStale; a missing socket with an error matching os.ErrNotExist.
func (r Rendezvous) Dial(ctx context.Context, id api.ID) (net.Conn, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", r.Path(id))
	if err != nil {
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			return nil, fmt.Errorf("%w: %s", ErrStale, r.Path(id))
		case errors.Is(err, syscall.ENOENT):
			return nil, fmt.Errorf("holder %s: %w", id, os.ErrNotExist)
		}
		return nil, err
	}
	if err := checkPeer(c); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// checkPeer verifies that the process on the other end of a unix socket runs as the same user.
func checkPeer(c net.Conn) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("%w: not a unix socket", ErrPeer)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPeer, err)
	}
	var uid int
	var uerr error
	if err := raw.Control(func(fd uintptr) { uid, uerr = peerUID(int(fd)) }); err != nil {
		return fmt.Errorf("%w: %v", ErrPeer, err)
	}
	if uerr != nil {
		return fmt.Errorf("%w: %v", ErrPeer, uerr)
	}
	if uid != os.Geteuid() {
		return fmt.Errorf("%w: peer uid %d", ErrPeer, uid)
	}
	return nil
}

// peerChecked wraps a listener so that Accept drops connections from other users.
type peerChecked struct {
	net.Listener
	check func(net.Conn) error
	log   func(err error)
}

func (l *peerChecked) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := l.check(c); err != nil {
			if l.log != nil {
				l.log(err)
			}
			c.Close()
			continue
		}
		return c, nil
	}
}
