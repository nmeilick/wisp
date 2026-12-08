package service

import (
	"context"
	"io"
	"log/slog"
	"sync"

	"github.com/nmeilick/wisp/api"
	roles "github.com/nmeilick/wisp/internal/entry"
)

// ManagerConfig returns the configuration a manager that a Reexec launcher started for the realm dir runs with
// under the role r.
func ManagerConfig(r ManagerRole, dir string) (Config, error) {
	return managerConfig(roles.Request{Role: roles.RoleManager, Dir: dir}, roles.Env{Prefix: roles.DefaultPrefix}, r,
		slog.New(slog.DiscardHandler))
}

// ReexecManagerConfig returns the configuration of a manager that Reexec with rc started for the realm dir.
func ReexecManagerConfig(rc ReexecConfig, dir string) (Config, error) {
	args, err := rc.managerArgs()
	if err != nil {
		return Config{}, err
	}
	return managerConfig(roles.Request{Role: roles.RoleManager, Dir: dir, Args: args},
		roles.Env{Prefix: roles.DefaultPrefix}, ManagerRole{}, slog.New(slog.DiscardHandler))
}

// ExpireEnded removes the ended sessions whose retention has passed, as the manager's timer does.
func ExpireEnded(s *Service) {
	if keep, ok := s.endedRetention(); ok {
		s.expireEnded(context.Background(), keep)
	}
}

// HolderPID returns the process id of a session's holder, for tests that kill it.
func HolderPID(b *Holders, id api.ID) int {
	b.mu.Lock()
	h := b.sessions[id]
	b.mu.Unlock()
	if h == nil {
		return 0
	}
	if c := h.currentConn(); c != nil {
		return c.Info().PID
	}
	return 0
}

// RelayCount returns how many streams the backend handed to a relay.
func RelayCount(b *Holders) int64 { return b.relays.Load() }

// ReexecEnv returns the environment Reexec gives the manager it starts.
func ReexecEnv(environ []string, rc ReexecConfig, req string) []string {
	return reexecEnv(environ, rc, req)
}

// HolderTailEnd returns the raw output offset up to which the manager holds a session's output, the part a lost
// session's last screen is drawn from.
func HolderTailEnd(b *Holders, id api.ID) uint64 {
	b.mu.Lock()
	h := b.sessions[id]
	b.mu.Unlock()
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tailEnd
}

// SetPin makes path, released by release, the binary new holders run; an empty path removes the pin.
func SetPin(b *Holders, path string, release func()) {
	var p *pinnedExe
	if path != "" {
		p = &pinnedExe{path: path, release: release}
	}
	b.mu.Lock()
	b.setPinLocked(p)
	b.mu.Unlock()
}

// UsePin takes the binary new holders run, as a spawn does, and returns the function that ends the use.
func UsePin(b *Holders) (string, func()) { return b.usePin() }

// RetainKey returns the key of the principal's live retention share.
func RetainKey(s *Service, p api.Principal) string { return s.retainKey(p) }

// Retained returns the live retention reserved now, and the stream guards registered now.
func Retained(s *Service) (bytes int64, guards int) {
	s.acc.mu.Lock()
	guards = len(s.acc.guards)
	s.acc.mu.Unlock()
	return s.retain.retained(), guards
}

// PrunePinFiles removes the pinned holder binaries in dir that keep does not name.
func PrunePinFiles(dir string, keep []string) {
	m := map[string]bool{}
	for _, k := range keep {
		m[k] = true
	}
	prunePinFiles(dir, m)
}

// RealmFree reports whether no process holds the realm's lock, taking it for a moment as Ensure's probe does.
func RealmFree(dirs RealmDirs) bool { return realmFree(dirs) }

// DropAfterAdopt makes b drop the control connection of the first holder it adopts right after the adoption, as a
// crash of the link would, before it reads the session.
func DropAfterAdopt(b *Holders) {
	var once sync.Once
	b.afterAdopt = func(h *held) {
		once.Do(func() {
			if c := h.currentConn(); c != nil {
				_ = c.Close()
			}
			h.closed(io.ErrUnexpectedEOF)
		})
	}
}
