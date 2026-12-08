package session

import (
	"context"
	"slices"

	"github.com/nmeilick/wisp/api"
)

// Status returns the full session object.
func (s *Session) Status(ctx context.Context) (api.SessionInfo, error) {
	var in api.SessionInfo
	err := s.call(ctx, func() error { in = s.info(); return nil })
	return in, err
}

// Patch renames the session, changes its meta, sets its attention flag, or pauses its assistants. A group member
// cannot be renamed.
// Whether a name is free is the owning service's concern.
func (s *Session) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	if err := p.Validate(s.limits); err != nil {
		return api.SessionInfo{}, err
	}
	var in api.SessionInfo
	err := s.call(ctx, func() error {
		if p.Name.Set && s.spec.Group != "" {
			return errorf(api.CodeRefused, "a group member keeps its name")
		}
		meta, err := mergeMeta(s.meta, p.Meta, s.limits)
		if err != nil {
			return err
		}
		var secs []api.Section
		if p.Name.Set || p.Meta != nil {
			if p.Name.Set {
				s.name = p.Name.Value
			}
			s.meta = meta
			secs = append(secs, api.SectionTop)
		}
		if p.Attention.Set {
			s.attention = p.Attention.Value
			secs = append(secs, api.SectionAttention)
		}
		if p.Paused.Set && p.Paused.Value != s.assist.paused {
			s.setPaused(p.Paused.Value)
			secs = append(secs, api.SectionAttention)
		}
		if p.Suggestion.Set {
			s.setSuggestion(p.Suggestion.Value)
			secs = append(secs, api.SectionAttention)
		}
		if len(secs) > 0 {
			s.changed(secs...)
		}
		in = s.info()
		return nil
	})
	return in, err
}

// mergeMeta applies a meta patch: values set keys, nil values delete them.
func mergeMeta(meta map[string]string, patch map[string]*string, l api.Limits) (map[string]string, error) {
	if patch == nil {
		return meta, nil
	}
	out := make(map[string]string, len(meta)+len(patch))
	for k, v := range meta {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = *v
		}
	}
	if len(out) > l.MaxMetaKeys {
		return nil, api.Invalid("meta", "a session takes at most %d meta keys", l.MaxMetaKeys)
	}
	if len(out) == 0 {
		out = nil
	}
	return out, nil
}

// Ack acknowledges attention counters; each zero field acknowledges the current value.
func (s *Session) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	var in api.SessionInfo
	err := s.call(ctx, func() error {
		ti := s.term.Info()
		pick := func(v, cur uint64) uint64 {
			if v == 0 || v > cur {
				return cur
			}
			return v
		}
		s.seen = api.Seen{
			Seq: pick(a.Seq, ti.Activity.Seq), Bells: pick(a.Bells, ti.Attention.Bells),
			Notifications: pick(a.Notifications, ti.Attention.Notifications), Hit: pick(a.Hit, ti.Attention.Hit),
			At: s.clock.Now(),
		}
		s.changed(api.SectionAttention)
		in = s.info()
		return nil
	})
	return in, err
}

// Screen renders the terminal; ended sessions keep their final screen until removed.
func (s *Session) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	if err := v.Validate(s.limits); err != nil {
		return api.Screen{}, err
	}
	var scr api.Screen
	err := s.call(ctx, func() error {
		var err error
		scr, err = s.term.Screen(v)
		return err
	})
	return scr, err
}

// Wait blocks until a condition holds, the timeout passes, the program ends without any condition able to hold, or
// the session is removed. Canceling ctx cancels the wait.
func (s *Session) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	if err := u.Validate(s.limits); err != nil {
		return api.WaitResult{}, err
	}
	var res api.WaitResult
	var w *waiter
	err := s.call(ctx, func() error {
		tw, err := s.term.Wait(u)
		if err != nil {
			return err
		}
		if r, done := tw.Check(); done {
			res = r
			return nil
		}
		w = &waiter{w: tw, ch: make(chan api.WaitResult, 1)}
		s.waiters[w] = struct{}{}
		return nil
	})
	if err != nil || w == nil {
		return res, err
	}
	select {
	case r := <-w.ch:
		return r, nil
	case <-ctx.Done():
		_ = s.do(context.Background(), func() { delete(s.waiters, w) })
		return api.WaitResult{}, ctx.Err()
	}
}

// Commands returns command records, oldest first.
func (s *Session) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	var out []api.Command
	err := s.call(ctx, func() error { out = s.term.Commands(q.Last, q.After); return nil })
	return out, err
}

// Alerts returns the session's alerts.
func (s *Session) Alerts(ctx context.Context) ([]api.Alert, error) {
	var out []api.Alert
	err := s.call(ctx, func() error { out = slices.Clone(s.alerts); return nil })
	return out, err
}

// PutAlert adds an alert or replaces the one with the same name.
func (s *Session) PutAlert(ctx context.Context, a api.Alert) error {
	if err := a.Validate("", s.limits); err != nil {
		return err
	}
	return s.call(ctx, func() error {
		list := slices.Clone(s.alerts)
		if i := slices.IndexFunc(list, func(x api.Alert) bool { return x.Name == a.Name }); i >= 0 {
			list[i] = a
		} else {
			if len(list) >= s.limits.MaxAlerts {
				return errorf(api.CodeAlertLimit, "the session has its maximum of %d alerts", s.limits.MaxAlerts)
			}
			list = append(list, a)
		}
		return s.setAlerts(list)
	})
}

// DeleteAlert removes an alert; a missing one fails with no_alert.
func (s *Session) DeleteAlert(ctx context.Context, name string) error {
	return s.call(ctx, func() error {
		i := slices.IndexFunc(s.alerts, func(x api.Alert) bool { return x.Name == name })
		if i < 0 {
			return errorf(api.CodeNoAlert, "no alert %q", name)
		}
		return s.setAlerts(slices.Delete(slices.Clone(s.alerts), i, i+1))
	})
}

func (s *Session) setAlerts(list []api.Alert) error {
	if err := s.term.SetAlerts(list); err != nil {
		return err
	}
	s.alerts = list
	s.dispatch(s.takeEvents())
	s.changed(api.SectionAttention)
	return nil
}

// Resize sets the terminal size; resizing to the current size changes nothing.
func (s *Session) Resize(ctx context.Context, cols, rows int) error {
	if err := (api.Resize{Cols: cols, Rows: rows}).Validate(s.limits); err != nil {
		return err
	}
	return s.call(ctx, func() error { return s.resize(cols, rows) })
}

// resize resizes the terminal and the program's PTY or feed, and tells the attach streams. It runs on the loop.
func (s *Session) resize(cols, rows int) error {
	if !s.running() {
		return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
	}
	if c, r := s.term.Size(); c == cols && r == rows {
		return nil
	}
	if err := s.term.Resize(cols, rows); err != nil {
		return err
	}
	s.tr.resize(cols, rows)
	seq := s.term.Seq()
	s.timelineN++
	s.resizes.add(api.Resized{Cols: cols, Rows: rows, Seq: seq}, s.term.Offset(), s.timelineN, s.ring.Oldest())
	s.rec.Feed(api.Resized{Cols: cols, Rows: rows, Seq: seq})
	for _, a := range s.attaches {
		a.push(api.Resized{Cols: cols, Rows: rows, Seq: seq})
		if a.opts.RedrawOnResize {
			for _, f := range s.resetFrames(a, 0, false) {
				a.push(f)
			}
		}
	}
	s.dispatch(s.takeEvents())
	return nil
}

// Stop ends the program and returns once it has ended. Stopping an ended session does nothing.
func (s *Session) Stop(ctx context.Context, o api.StopOptions) error {
	return s.StopWith(ctx, o, api.EndedByStop)
}

// StopWith is Stop with the end cause the exit reports, for services that stop sessions for their own reasons
// (replace, shutdown).
func (s *Session) StopWith(ctx context.Context, o api.StopOptions, reason api.EndedBy) error {
	if err := o.Validate(s.limits); err != nil {
		return err
	}
	if !reason.Valid() || reason == "" {
		return api.Invalid("reason", "unknown end cause %q", reason)
	}
	var ended chan struct{}
	err := s.call(ctx, func() error {
		if !s.running() {
			return nil
		}
		ended = make(chan struct{})
		s.endWaiters = append(s.endWaiters, ended)
		if s.endReason == "" {
			s.endReason = reason
		}
		grace := o.Grace.Std()
		if grace == 0 {
			grace = s.cfg.StopGrace
		}
		s.tr.stop(grace, o.Kill, s.endReason)
		return nil
	})
	if err != nil || ended == nil {
		return err
	}
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// endBy starts ending the program for a reason of the session's own (limits, leases, feeds). It runs on the loop.
func (s *Session) endBy(reason api.EndedBy) {
	if !s.running() || s.tr == nil {
		return
	}
	if s.endReason == "" {
		s.endReason = reason
	}
	s.tr.stop(s.cfg.StopGrace, false, s.endReason)
}

// handleExit records the program's end and ends the streams that follow it. It runs on the loop.
func (s *Session) handleExit(e api.Exit) {
	if !s.running() {
		return
	}
	if e.EndedBy == "" {
		e.EndedBy = s.endReason
	}
	e.AltScreen = s.term.AltScreen()
	s.exit = &e
	s.wakeAssistants()
	s.state = api.StateEnded
	s.ended = s.clock.Now()
	s.idleAt, s.lifetimeAt, s.leaseAt, s.graceAt = timeZero, timeZero, timeZero, timeZero
	s.leaseHeld = false // every end-on-close stream ends with the program
	s.recWait = nil
	s.term.SetEnded()
	s.dispatch(s.takeEvents())
	s.broadcast(api.Exited{Exit: e})
	s.endStreams(api.EndExited, nil, true)
	s.writer, s.writerOld = nil, nil
	if s.tr != nil {
		s.tr.close()
	}
	for _, ch := range s.endWaiters {
		close(ch)
	}
	s.endWaiters = nil
	s.changed(api.SectionProcess, api.SectionClients)
}

// Respawn starts the program of an ended session again in the same session, optionally with a new program. The
// session keeps its ID, number, name, alerts, and terminal contents.
func (s *Session) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	if err := o.Validate(s.limits); err != nil {
		return api.SessionInfo{}, err
	}
	var in api.SessionInfo
	err := s.call(ctx, func() error {
		switch {
		case s.running():
			return errorf(api.CodeRunning, "the program of session %s still runs", s.id)
		case s.spec.Transport == api.TransportBridge:
			return errorf(api.CodeUnsupported, "a bridge cannot respawn")
		}
		meta, err := mergeMeta(s.meta, o.Meta, s.limits)
		if err != nil {
			return err
		}
		prog := s.spec.Program
		if len(o.Program.Argv) > 0 {
			prog.Argv = slices.Clone(o.Program.Argv)
		}
		if o.Program.Env != nil {
			prog.Env = slices.Clone(o.Program.Env)
		}
		if o.Program.InheritEnv {
			prog.InheritEnv = true
		}
		if o.Program.Dir != "" {
			prog.Dir = o.Program.Dir
		}
		if err := s.startPTY(ctx, prog); err != nil {
			return err
		}
		s.spec.Program = prog
		s.meta = meta
		s.term.Restarted()
		at := s.term.Offset()
		s.respawned = &at
		s.dispatch(s.takeEvents())
		s.changed(api.SectionTop, api.SectionProcess)
		in = s.info()
		for _, a := range s.attaches {
			info := in
			a.push(api.Respawned{Seq: s.term.Seq(), Offset: s.term.Offset(), Session: &info})
		}
		return nil
	})
	return in, err
}

// Remove forgets the session: its streams end with removed, waits end with outcome gone, and later calls fail with
// no_session. A running session needs Force, which stops it first.
func (s *Session) Remove(ctx context.Context, o api.RemoveOptions) error {
	var running bool
	if err := s.call(ctx, func() error { running = s.running(); return nil }); err != nil {
		return err
	}
	if running {
		if !o.Force {
			return errorf(api.CodeRunning, "the program of session %s still runs", s.id)
		}
		if err := s.Stop(ctx, api.StopOptions{}); err != nil {
			return err
		}
	}
	if err := s.call(ctx, func() error {
		s.removed = true
		s.emit(Event{Removed: true})
		return nil
	}); err != nil {
		return err
	}
	return s.Close()
}
