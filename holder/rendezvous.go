package holder

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"

	"github.com/nmeilick/wisp/api"
)

// ErrPeer reports a connection whose other end runs as a different user, or whose user could not be determined; on
// Windows also a pipe or client below this process's integrity level.
var ErrPeer = errors.New("holder: the peer failed the identity check")

// ErrStale reports a rendezvous endpoint that exists but has no holder behind it (the holder was killed). Only the
// manager holding the realm lock may remove it, with RemoveStale.
var ErrStale = errors.New("holder: stale rendezvous endpoint")

// Rendezvous is where a realm's holders listen and where its manager finds them.
//
// On Linux and macOS, Dir is a directory private to the user (mode 0700, owned by the user, not a symbolic link)
// that holds one unix socket per holder. Keep it short: a socket path must fit in about 100 bytes.
//
// On Windows, Dir names the realm: holders listen on named pipes whose names derive from it, created with a DACL
// that grants access only to the user, FILE_FLAG_FIRST_PIPE_INSTANCE (so no other process can squat the name),
// and PIPE_REJECT_REMOTE_CLIENTS.
//
// Both ends check the peer's user on every connection before any frame: SO_PEERCRED on Linux, LOCAL_PEERCRED on
// macOS, the token of the pipe's client or server process on Windows.
type Rendezvous struct {
	Dir string
}

// Gone reports whether the rendezvous directory no longer exists, so no manager can find its holders again.
func (r Rendezvous) Gone() bool {
	_, err := os.Stat(r.Dir)
	return errors.Is(err, fs.ErrNotExist)
}

// Listener accepts connections on a holder's rendezvous endpoint. Accept returns only connections whose peer runs
// as the same user.
type Listener interface {
	net.Listener
}

// checkID refuses IDs that could escape the rendezvous namespace.
func checkID(id api.ID) error {
	if !id.Valid(api.KindSession) {
		return fmt.Errorf("holder: %q is not a session id", id)
	}
	return nil
}
