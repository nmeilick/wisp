package service

import (
	"context"
	"errors"
	"time"

	"github.com/nmeilick/wisp/api"
)

// DefaultEndedRetention is Config.EndedRetention when it is zero.
const DefaultEndedRetention = 8 * time.Hour

// expireEvery is the longest time between two looks for ended sessions whose retention has passed.
const expireEvery = time.Minute

// endedRetention is how long ended sessions stay, and false when they stay until removed.
func (s *Service) endedRetention() (time.Duration, bool) {
	switch keep := s.cfg.EndedRetention; {
	case keep < 0:
		return 0, false
	case keep == 0:
		return DefaultEndedRetention, true
	default:
		return keep, true
	}
}

// expireLoop removes ended sessions once their retention has passed, until ctx ends. When a session ended comes from
// the session itself (its holder or the persister recorded it), so a restarted manager removes what is overdue at
// once; a session without a recorded end time counts from when this manager first saw it ended.
func (s *Service) expireLoop(ctx context.Context) {
	keep, ok := s.endedRetention()
	if !ok {
		return
	}
	for {
		s.expireEnded(ctx, keep)
		wake := make(chan struct{})
		t := s.clock.AfterFunc(max(min(keep, expireEvery), time.Second), func() { close(wake) })
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
		}
	}
}

// expireEnded removes the sessions whose program ended keep or longer ago, each as a remove request would: events
// streams see it go, and the persister drops what it kept of it.
func (s *Service) expireEnded(ctx context.Context, keep time.Duration) {
	now := s.clock.Now()
	var due []*entry
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return
	}
	for _, e := range s.entries {
		end := e.ended
		if end.IsZero() {
			end = e.endSeen
		}
		if !e.running() && !end.IsZero() && !now.Before(end.Add(keep)) {
			due = append(due, e)
		}
	}
	s.mu.Unlock()
	for _, e := range due {
		// Without force a session that runs again meanwhile (respawned) stays.
		if err := s.removeEntry(ctx, e, false); err != nil {
			if ctx.Err() == nil && !isNoSession(err) && !errors.Is(err, api.CodeRunning) {
				s.log.Warn("removing an expired ended session failed", "session", e.id, "err", err)
			}
			continue
		}
		s.log.Info("removed an ended session after its retention", "session", e.id, "retention", keep)
	}
}
