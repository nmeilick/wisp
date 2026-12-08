package service

import (
	"context"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/persist"
)

// Persister keeps ended sessions across manager restarts (feature persist). Package persist implements it; a manager
// without one writes nothing to disk, and deletes what an earlier manager of its realm kept, so it starts clean.
type Persister interface {
	// Restore is called once by New, after the realm lock is taken and running sessions are adopted, with the realm's
	// state directory (created, private to the user; empty without a realm). It returns the ended sessions earlier
	// managers kept. An error is logged and the manager starts without them.
	Restore(ctx context.Context, stateDir string) ([]persist.Restored, error)

	// Ended is called once for each session whose program ended, with the session and its final session object, from
	// the manager's own goroutine; it should not block for long. When the session is removed or respawned while Ended
	// runs, Removed follows once Ended returned.
	Ended(ctx context.Context, sess wisp.Session, info api.SessionInfo) error

	// Removed is called when a session leaves the registry (removed, replaced, or its group deleted) or its program
	// runs again (respawn), so whatever was kept of it is dropped.
	Removed(ctx context.Context, id api.ID) error
}

// restore registers the ended sessions the persister kept, after adoption and before the manager serves anything.
func (s *Service) restore() {
	ctx := context.Background()
	var state string
	if s.realm != nil {
		dir, err := s.realm.StateDir()
		if err != nil {
			s.log.Warn("restoring ended sessions failed", "err", err)
			return
		}
		state = dir
	}
	list, err := s.cfg.Persister.Restore(ctx, state)
	if err != nil {
		s.log.Warn("restoring ended sessions failed", "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range list {
		in := r.Info
		if e, ok := s.entries[in.ID]; ok {
			// Adopted: its holder survived. The file stays as long as the session is ended, in case the holder dies
			// later; a session that runs again (respawned before the restart) makes it stale.
			_ = r.Session.Close()
			if e.running() {
				if err := s.cfg.Persister.Removed(ctx, in.ID); err != nil {
					s.log.Warn("dropping a stale kept session failed", "session", in.ID, "err", err)
				}
			}
			continue
		}
		number := in.Number
		if number <= 0 || hasKey(s.numbers, number) {
			for number = 1; hasKey(s.numbers, number); number++ {
			}
			r.Session.Renumber(number)
			in.Number = number
		}
		e := &entry{id: in.ID, number: number, created: in.Created, group: in.Group, member: in.Member,
			sess: s.boxed(in.ID, r.Session), persisted: true}
		if in.Process != nil {
			e.transport = in.Process.Transport
		}
		s.updateLocked(e, in)
		s.entries[e.id] = e
		s.numbers[number] = e.id
		if e.group != "" {
			s.joinGroupLocked(e.group, e.created)
		}
		s.hub.upsertLocked(e, api.Sections(), in)
		n++
	}
	if n > 0 {
		s.log.Info("restored ended sessions", "count", n)
	}
}

// unpersist tells the persister that a session left the registry.
func (s *Service) unpersist(id api.ID) {
	if s.cfg.Persister == nil {
		return
	}
	if err := s.cfg.Persister.Removed(context.Background(), id); err != nil {
		s.log.Warn("dropping a kept session failed", "session", id, "err", err)
	}
}

// respawned drops the kept end of a session whose program runs again, and lets the pump keep its next end. The
// registry may never see the new run (a program that exits within the coalescing window, whose later status wins over
// Respawn's), so the session is marked unkept and looked at once more instead of waiting for a running status.
func (s *Service) respawned(e *entry) {
	if s.cfg.Persister == nil {
		return
	}
	s.unpersist(e.id)
	s.mu.Lock()
	registered := s.entries[e.id] == e
	if registered {
		e.persisted = false
	}
	s.mu.Unlock()
	if registered {
		s.hub.co.Mark(e.id, api.SectionProcess)
	}
}

// startClean deletes the sessions an earlier manager of the realm kept, for a manager without persistence.
func (s *Service) startClean() {
	n, err := persist.Clear(s.realm.Dirs().StateDir)
	if err != nil {
		s.log.Warn("deleting the sessions earlier runs kept failed", "err", err)
	}
	if n > 0 {
		s.log.Info("started clean: deleted the sessions earlier runs kept", "count", n)
	}
}

// saveUnkept hands the persister the sessions that ended but were not kept yet, as the manager ends: the pump has
// stopped, so a session that ended within its last interval, or was stopped by the shutdown, is saved here.
func (s *Service) saveUnkept(entries []*entry) {
	for _, e := range entries {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		in, err := e.sess.Status(ctx)
		cancel()
		if err != nil {
			continue
		}
		s.mu.Lock()
		if s.entries[e.id] != e {
			s.mu.Unlock()
			continue // removed while the manager ended
		}
		s.updateLocked(e, in)
		save := !e.running() && !e.persisted
		e.persisted = e.persisted || save
		s.mu.Unlock()
		if save {
			if err := s.cfg.Persister.Ended(context.Background(), e.sess, s.withLock(in)); err != nil {
				s.log.Warn("persisting an ended session failed", "session", e.id, "err", err)
			}
		}
	}
}
