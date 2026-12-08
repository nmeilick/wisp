package session

import "context"

// SetShutdownHook makes the session run f first in its shutdown, on its loop, so a test can make shutdown panic.
func SetShutdownHook(s *Session, f func()) {
	_ = s.do(context.Background(), func() { s.onShutdown = f })
}
