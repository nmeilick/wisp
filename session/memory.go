package session

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Memory returns the bytes the session's terminal engine holds, outside the Go heap.
func (s *Session) Memory(ctx context.Context) (int64, error) {
	var n int64
	err := s.call(ctx, func() error {
		pages, _ := s.term.Engine().MemoryPages()
		n = pages << 16
		return nil
	})
	return n, err
}

// Compact returns the engine's memory to the system: it rebuilds the engine from its own snapshot, so freed rows
// no longer hold pages. A scrollback above zero first sets the history to that many bytes and keeps it there, for a
// manager that enforces a memory budget: the spec's scrollback changes with it, so the limit also holds after an
// engine rebuild, a self-upgrade, and a restore.
func (s *Session) Compact(ctx context.Context, scrollback int64) error {
	return s.call(ctx, func() error {
		if scrollback > 0 {
			if err := s.term.SetScrollbackBytes(scrollback); err != nil {
				return errorf(api.CodeInternal, "lowering the scrollback: %v", err)
			}
			s.spec.Scrollback = scrollback
		}
		if err := s.term.Compact(); err != nil {
			return errorf(api.CodeInternal, "compacting the terminal: %v", err)
		}
		s.dispatch(s.takeEvents())
		return nil
	})
}
