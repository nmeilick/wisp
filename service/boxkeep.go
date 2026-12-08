package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/nmeilick/wisp/api"
)

// The box relation outlives the manager where its sessions do: with a backend that adopts (holders), the manager
// writes it to boxes.state in the realm's runtime directory, beside the holders' own state, whenever it changes, and
// a manager that adopts the sessions reads it back. The file names the server instance it belongs to, so a relation
// left from an instance whose holders all ended is dropped.

const boxFile = "boxes.state"

type keptBoxes struct {
	Instance api.ID    `json:"instance"`
	Boxes    []keptBox `json:"boxes"`
}

type keptBox struct {
	Box   api.ID       `json:"box"`
	Under api.ID       `json:"under"`
	Spec  api.OverSpec `json:"spec"`
	Shown bool         `json:"shown,omitzero"`
	Held  bool         `json:"held,omitzero"`
	// Unseen is when the box's unseen time runs out; zero without one.
	Unseen time.Time `json:"unseen,omitzero"`
}

// keepBoxes writes the relation for a manager that restarts. It is called without the box lock held.
func (s *Service) keepBoxes() {
	if s.boxes.file == "" {
		return
	}
	b := &s.boxes
	b.saveMu.Lock()
	defer b.saveMu.Unlock()
	b.mu.Lock()
	k := keptBoxes{Instance: s.instance}
	for id, st := range b.box {
		k.Boxes = append(k.Boxes, keptBox{Box: id, Under: st.under, Spec: st.spec, Shown: st.shown, Held: st.held,
			Unseen: st.unseen})
	}
	b.mu.Unlock()
	slices.SortFunc(k.Boxes, func(x, y keptBox) int { return compareIDs(x.Box, y.Box) })
	data, err := json.Marshal(k)
	if err == nil {
		tmp := b.file + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, b.file)
		}
	}
	if err != nil {
		s.log.Warn("keeping the box relation for a restart failed", "err", err)
	}
}

// restoreBoxes reads back the relation an earlier manager of the same instance kept, for the adopted sessions, with
// the registry lock held. Boxes over a session that is gone or ended stop, and unseen times that ran out meanwhile
// pass at once.
func (s *Service) restoreBoxesLocked() {
	if s.realm == nil {
		return
	}
	b := &s.boxes
	b.file = filepath.Join(s.realm.Dirs().RuntimeDir, boxFile)
	data, err := os.ReadFile(b.file)
	if err != nil {
		return
	}
	var k keptBoxes
	if json.Unmarshal(data, &k) != nil || k.Instance != s.instance {
		return
	}
	var stop, unseen []api.ID
	b.mu.Lock()
	b.init()
	for _, kb := range k.Boxes {
		be, ue := s.entries[kb.Box], s.entries[kb.Under]
		if be == nil || !be.running() || kb.Box == kb.Under || b.box[kb.Box] != nil {
			continue // a box that ended while no manager ran is no box any more
		}
		if ue == nil || !ue.running() {
			stop = append(stop, kb.Box)
			continue
		}
		st := &boxState{under: kb.Under, spec: kb.Spec, shown: kb.Shown, held: kb.Held, unseen: kb.Unseen}
		b.box[kb.Box] = st
		b.over[kb.Under] = append(b.over[kb.Under], kb.Box)
		if !kb.Unseen.IsZero() && !st.seenEnough() {
			box := kb.Box
			if left := kb.Unseen.Sub(s.clock.Now()); left > 0 {
				st.timer = s.clock.AfterFunc(left, func() { s.unseenPassed(box) })
			} else {
				unseen = append(unseen, box)
			}
		}
	}
	b.mu.Unlock()
	for _, box := range stop {
		s.stopBoxLocked(box, api.EndedByUnder)
	}
	for _, box := range unseen {
		s.stopBoxLocked(box, api.EndedByUnseen)
	}
}
