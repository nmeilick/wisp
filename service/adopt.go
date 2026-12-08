package service

import (
	"context"
	"slices"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// adopt takes over the sessions a previous manager left running, before the manager serves anything.
func (s *Service) adopt(a Adopter) error {
	ctx := context.Background()
	res, err := a.Adopt(ctx, AdoptRequest{Realm: s.realm, Config: s.sessionTemplate(), Version: s.cfg.Version,
		AdmitOpen: s.adm.admitOpen,
		Fenced: func() {
			s.log.Error("a newer manager took over this realm's sessions; this manager ends")
			_ = s.Close()
		}})
	if err != nil {
		return err
	}
	if res.Instance != "" {
		s.instance = res.Instance
	}
	s.epoch = res.Epoch + 1
	s.hub.setPrefix()
	var adopted []*entry
	restored := map[access.Object]bool{}
	s.mu.Lock()
	for _, ad := range res.Sessions {
		s.restoreLock(ad, restored)
		in := ad.Info
		number := in.Number
		if number <= 0 || hasKey(s.numbers, number) {
			for number = 1; hasKey(s.numbers, number); number++ {
			}
			s.log.Warn("an adopted session's number was taken; it gets a new one", "session", in.ID, "number", number)
		}
		e := &entry{id: in.ID, number: number, created: in.Created, group: in.Group, member: in.Member,
			sess: s.boxed(in.ID, ad.Session), self: ad.Self, selfMeta: slices.Clone(ad.SelfMeta)}
		if in.Process != nil {
			e.transport = in.Process.Transport
		}
		s.updateLocked(e, in)
		s.entries[e.id] = e
		s.numbers[number] = e.id
		adopted = append(adopted, e)
		if e.group != "" {
			s.joinGroupLocked(e.group, e.created)
		}
		s.hub.upsertLocked(e, api.Sections(), in)
	}
	s.restoreBoxesLocked()
	s.mu.Unlock()
	s.keepBoxes()
	// An adopted session may still believe in boxes the earlier manager knew of; it learns the relation as read back.
	for _, e := range adopted {
		s.syncGate(ctx, e.id)
	}
	s.rekeepLocks(ctx, adopted)
	s.log.Info("adopted sessions", "count", len(res.Sessions), "epoch", s.epoch, "instance", s.instance)
	return nil
}
