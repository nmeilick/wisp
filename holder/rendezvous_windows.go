//go:build windows

package holder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi/local"
)

const pipeRoot = `\\.\pipe\`

// prefix returns the realm's pipe name prefix: a hash of the cleaned directory, so every user and realm gets its own
// names without putting the directory itself into the global pipe namespace.
func (r Rendezvous) prefix() string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(r.Dir))))
	return "wisp-" + hex.EncodeToString(sum[:8]) + "-"
}

// Prefix returns the start of every holder pipe's full name in the rendezvous, for sandbox rules.
func (r Rendezvous) Prefix() string { return pipeRoot + r.prefix() }

// Path returns the pipe name of a holder.
func (r Rendezvous) Path(id api.ID) string { return pipeRoot + r.prefix() + string(id) }

// Prepare checks the realm's name. Named pipes need no directory.
func (r Rendezvous) Prepare() error {
	if r.Dir == "" {
		return errors.New("holder: no rendezvous directory")
	}
	return nil
}

// Listen creates a holder's pipe through package local's named pipes: owned by the current user and open only to
// it, labelled at the holder's integrity level so no lower-integrity process can open it for writing, and created
// as the first instance, so Listen fails when another process already owns the name. Clients of another user or
// below the holder's integrity level are refused.
func (r Rendezvous) Listen(id api.ID) (Listener, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if err := r.Prepare(); err != nil {
		return nil, err
	}
	ln, err := local.ListenPipe(r.Path(id), local.ListenOptions{})
	if err != nil {
		return nil, fmt.Errorf("holder: %w", err)
	}
	return ln, nil
}

// Unpublish does nothing on Windows: a pipe disappears with its last handle.
func (r Rendezvous) Unpublish(api.ID) error { return nil }

// RemoveStale does nothing on Windows: pipes never outlive their holder.
func (r Rendezvous) RemoveStale(api.ID) error { return nil }

// List returns the IDs of the realm's holders.
func (r Rendezvous) List() ([]api.ID, error) {
	var d windows.Win32finddata
	pat, _ := windows.UTF16PtrFromString(pipeRoot + "*")
	h, err := windows.FindFirstFile(pat, &d)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return nil, nil
		}
		return nil, err
	}
	defer windows.FindClose(h)
	p := r.prefix()
	var ids []api.ID
	for {
		n := windows.UTF16ToString(d.FileName[:])
		if strings.HasPrefix(n, p) {
			if id := api.ID(strings.TrimPrefix(n, p)); id.Valid(api.KindSession) {
				ids = append(ids, id)
			}
		}
		if err := windows.FindNextFile(h, &d); err != nil {
			return ids, nil
		}
	}
}

// Dial connects to a holder's pipe and checks that the holder runs as the same user and that the pipe's label is
// not below this process's integrity level, so neither another user nor a lower-integrity process of the same user
// can pose as the holder. The client allows the server only identification, never impersonation.
func (r Rendezvous) Dial(ctx context.Context, id api.ID) (net.Conn, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	c, err := local.DialPipeWith(ctx, r.Path(id), local.DialOptions{})
	switch {
	case err == nil:
		return c, nil
	case errors.Is(err, local.ErrPeer):
		return nil, fmt.Errorf("%w: %w", ErrPeer, err)
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
		return nil, fmt.Errorf("holder %s: %w", id, os.ErrNotExist)
	}
	return nil, err
}
