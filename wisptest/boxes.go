package wisptest

import (
	"context"
	"slices"

	"github.com/nmeilick/wisp/api"
)

// Boxes (feature over) are sessions started with Spec.Over, shown over another session. As on the server, a session
// has at most api.MaxBoxes boxes; no box is shown over a box or over a session that has ended; the over section of
// both sessions reports the relation; a box is shown once a viewer or writer attaches and held once a client holds
// its writer role; a box stops (ended_by under) when the session underneath ends; and Require.NoBoxes refuses input
// while a box is over the session. The unseen time is not modeled.
//
// One known difference: the server drops an ended box's own over section a moment after the end, while the fake
// keeps it, because `wisp run --over` reads held and shown from it after the end (an open question for the CLI).

// boxUnder resolves the session a box is to be shown over, which the principal must be able to read.
func (v *view) boxUnder(ctx context.Context, o *api.OverSpec) (api.ID, error) {
	under, err := v.Resolve(ctx, o.Session)
	if err != nil {
		return "", err
	}
	s := v.svc
	s.mu.Lock()
	x := s.sessions[under]
	var t api.Target
	if x != nil {
		t = x.target()
	}
	s.mu.Unlock()
	if x == nil {
		return "", noSession(o.Session)
	}
	if err := v.authorize(ctx, api.ActionRead, t); err != nil {
		return "", err
	}
	return under, nil
}

// checkBoxLocked checks that one more box may be shown over the session.
func (s *Service) checkBoxLocked(under api.ID) error {
	x := s.sessions[under]
	switch {
	case x == nil:
		return noSession(under)
	case !x.running():
		return api.Errorf(api.CodeEnded, "session %s has ended, so no box is shown over it", under)
	case x.info.Over.Under != nil:
		return api.Invalid("over.session", "session %s is a box, and no box is shown over a box", under)
	case len(x.info.Over.Boxes) >= api.MaxBoxes:
		return api.Errorf(api.CodeLimit, "session %s has its maximum of %d boxes", under, api.MaxBoxes)
	}
	return nil
}

// registerBoxLocked records that box is shown over under.
func (s *Service) registerBoxLocked(box, under *Session, o api.OverSpec) {
	grab := o.Grab
	if grab == "" {
		grab = api.GrabPause
	}
	backdrop := o.Backdrop
	if backdrop == "" && grab != api.GrabNever {
		backdrop = api.BackdropFrozen
	}
	box.info.Over.Under = &api.Box{Session: under.info.ID, Title: o.Title, Backdrop: backdrop, Grab: grab}
	under.info.Over.Boxes = append(under.info.Over.Boxes, box.info.ID)
	box.changedLocked()
	under.changedLocked()
}

// boxGoneLocked drops the relations of a session whose program ended or that was removed: a box leaves the session
// underneath, and the boxes over it stop.
func (x *Session) boxGoneLocked() {
	s := x.svc
	if b := x.info.Over.Under; b != nil {
		if u := s.sessions[b.Session]; u != nil {
			u.info.Over.Boxes = slices.DeleteFunc(u.info.Over.Boxes, func(id api.ID) bool { return id == x.info.ID })
			if len(u.info.Over.Boxes) == 0 {
				u.info.Over.Boxes = nil
			}
			u.changedLocked()
		}
	}
	for _, id := range slices.Clone(x.info.Over.Boxes) {
		if box := s.sessions[id]; box != nil && box.running() {
			if box.feed != nil {
				box.feed.q.push(api.Stop{Reason: api.EndedByUnder})
			}
			box.endLocked(nil, api.EndedByUnder)
		}
	}
}

// boxSeenLocked records that a box was shown, or held.
func (x *Session) boxSeenLocked(held bool) {
	b := x.info.Over.Under
	if b == nil || b.Shown && (b.Held || !held) {
		return
	}
	b.Shown = true
	b.Held = b.Held || held
	x.changedLocked()
}

// boxesBusyLocked reports whether a box is shown over the session.
func (x *Session) boxesBusyLocked() bool { return len(x.info.Over.Boxes) > 0 }
