package service

import (
	"context"
	"crypto/subtle"
	"path"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// view is the service as one principal sees it.
type view struct {
	s *Service
	p api.Principal
}

var (
	_ wisp.Service    = (*view)(nil)
	_ wisp.Scoper     = (*view)(nil)
	_ wisp.Creator    = (*view)(nil)
	_ wisp.Shutdowner = (*view)(nil)
	_ wisp.Selfer     = (*view)(nil)

	_ wisp.SessionUpgrader = (*view)(nil)
)

// As returns the view of another principal; it is the same as Service.As.
func (v *view) As(p api.Principal) wisp.Service { return v.s.As(p) }

// authorize checks one action; the system principal is allowed everything.
func (v *view) authorize(ctx context.Context, a api.Action, t api.Target) error {
	if v.p.Kind == api.PrincipalSystem {
		return nil
	}
	if err := v.s.auth.Authorize(ctx, v.p, a, t); err != nil {
		return err
	}
	return v.checkPaused(ctx, a, t)
}

// visible reports whether the principal may see the session at all.
func (v *view) visible(ctx context.Context, e *entry) bool {
	return v.authorize(ctx, api.ActionStatus, api.Target{Session: e.id, Group: e.group}) == nil
}

// missing is the answer to a reference to a session or group that does not exist. A principal on a token-only
// listener gets the refusal a locked object gives a token that is not one of its own, before any authorization
// that could answer otherwise (a forbidden with need), so it cannot tell a locked name from a free one; others get
// err.
func (v *view) missing(err error) error {
	if v.p.Kind == api.PrincipalRemote {
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	}
	return err
}

// hidesMissing reports whether a missing object must be answered before authorization (see missing).
func (v *view) hidesMissing() bool { return v.p.Kind == api.PrincipalRemote }

// groupMissing reports, for a principal on a token-only listener, that the group does not exist.
func (v *view) groupMissing(name string) bool {
	if !v.hidesMissing() {
		return false
	}
	v.s.mu.Lock()
	defer v.s.mu.Unlock()
	return v.s.liveLocked(name) == nil
}

func (v *view) Discover(ctx context.Context) (api.Discovery, error) {
	s := v.s
	return api.Discovery{
		Product: "wisp", Version: s.cfg.Version, API: api.APIVersion, Instance: s.instance,
		Listener: api.ListenerHost, Features: s.features(), Frames: optionalFrames(), Limits: s.limits,
	}, nil
}

func (v *view) Daemon(ctx context.Context) (api.DaemonInfo, error) {
	if err := v.authorize(ctx, api.ActionDaemonRead, api.Target{}); err != nil {
		return api.DaemonInfo{}, err
	}
	return v.s.daemonInfo(), nil
}

// Shutdown ends the manager; see Service.Shutdown. It needs the daemon.admin action.
func (v *view) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	if err := v.authorize(ctx, api.ActionDaemonAdmin, api.Target{}); err != nil {
		return err
	}
	return v.s.shutdown(r)
}

// UpgradeSessions moves every running holder to the binary new holders start from (wisp.SessionUpgrader); see
// UpgradeHolders.
func (v *view) UpgradeSessions(ctx context.Context) ([]api.SessionUpgrade, error) {
	if err := v.authorize(ctx, api.ActionDaemonAdmin, api.Target{}); err != nil {
		return nil, err
	}
	out, err := v.s.UpgradeHolders(ctx, "")
	list := make([]api.SessionUpgrade, 0, len(out))
	for _, o := range out {
		list = append(list, api.SessionUpgrade{ID: o.ID, From: o.From, To: o.To, Method: o.Method,
			Fallback: o.Fallback, Error: o.Error, Duration: api.Duration(o.Duration)})
	}
	return list, err
}

func (v *view) Session(id api.ID) wisp.Session { return &handle{v: v, id: id} }

func (v *view) Resolve(ctx context.Context, ref string) (api.ID, error) {
	r, err := api.ParseRef(ref)
	if err != nil {
		return "", api.Invalid("ref", "%v", err)
	}
	s := v.s
	var found *entry
	switch r.Kind {
	case api.RefID:
		found = s.lookup(r.ID)
	case api.RefNumber:
		s.mu.Lock()
		found = s.entries[s.numbers[r.Number]]
		s.mu.Unlock()
	case api.RefName:
		found = s.byName(ctx, r.Name)
	}
	if found == nil {
		if v.hidesMissing() {
			return "", v.missing(noSession(ref))
		}
		if err := v.authorize(ctx, api.ActionStatus, api.Target{Group: r.Group}); err != nil {
			return "", err
		}
		return "", v.missing(noSession(ref))
	}
	if err := v.authorize(ctx, api.ActionStatus, api.Target{Session: found.id, Group: found.group}); err != nil {
		if _, ok := v.stub(found); !ok {
			return "", err
		}
	}
	return found.id, nil
}

// byName returns the running session with the name, else the one that ended most recently.
func (s *Service) byName(ctx context.Context, name string) *entry {
	var cands []*entry
	for _, e := range s.ordered() {
		s.mu.Lock()
		match := e.name == name
		s.mu.Unlock()
		if match {
			cands = append(cands, e)
		}
	}
	var best *entry
	var bestInfo api.SessionInfo
	for _, e := range cands {
		in, err := s.refresh(ctx, e)
		if err != nil || in.Name != name {
			continue
		}
		if in.Process.State == api.StateRunning || in.Process.State == api.StatePending {
			return e
		}
		if best == nil || !in.Process.Ended.Before(bestInfo.Process.Ended) {
			best, bestInfo = e, in
		}
	}
	return best
}

// refresh reads a session's status and updates the registry's copy.
func (s *Service) refresh(ctx context.Context, e *entry) (api.SessionInfo, error) {
	in, err := e.sess.Status(ctx)
	if err != nil {
		return in, err
	}
	s.mu.Lock()
	if s.entries[e.id] == e {
		s.updateLocked(e, in)
	}
	s.mu.Unlock()
	return s.withLock(in), nil
}

func (v *view) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	if err := f.Validate(v.s.limits); err != nil {
		return nil, err
	}
	out := []api.SessionInfo{}
	for _, e := range v.s.ordered() {
		if !v.visible(ctx, e) {
			if stub, ok := v.stub(e); ok && matches(stub, f.Match, f.Group, nil) && len(f.Meta) == 0 && f.State == "" {
				out = append(out, stub)
			}
			continue
		}
		in, err := v.s.refresh(ctx, e)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // removed meanwhile
		}
		if matches(in, f.Match, f.Group, f.Meta) && (f.State == "" || in.Process.State == f.State) {
			out = append(out, in)
		}
	}
	return out, nil
}

// matches applies the name glob, group, and meta pairs of a filter. A glob never matches an unnamed session, and '*'
// does not cross the '/' of a member name.
func matches(in api.SessionInfo, match, group string, meta map[string]string) bool {
	if match != "" {
		if in.Name == "" {
			return false
		}
		if ok, _ := path.Match(match, in.Name); !ok {
			return false
		}
	}
	if group != "" && in.Group != group {
		return false
	}
	for k, want := range meta {
		if got, ok := in.Meta[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func (v *view) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	if err := f.Validate(v.s.limits); err != nil {
		return nil, err
	}
	return v.s.hub.open(ctx, v, f)
}

// selfEntry finds the session of a self principal's credential.
func (v *view) selfEntry(ctx context.Context) (*entry, error) {
	if v.p.Kind != api.PrincipalSelf {
		return nil, api.Errorf(api.CodeForbidden, "only a self credential reaches the self endpoint")
	}
	s := v.s
	s.mu.Lock()
	var found *entry
	for _, e := range s.entries {
		for _, t := range v.p.Tokens {
			if e.self != "" && subtle.ConstantTimeCompare([]byte(e.self), []byte(t)) == 1 {
				found = e
			}
		}
	}
	s.mu.Unlock()
	if found == nil {
		return nil, api.Errorf(api.CodeUnauthorized, "no session for this self credential")
	}
	if err := v.authorize(ctx, api.ActionSelf, api.Target{Session: found.id, Group: found.group}); err != nil {
		return nil, err
	}
	return found, nil
}

// Self returns the session object of the view's self credential (GET /v1/self).
func (v *view) Self(ctx context.Context) (api.SessionInfo, error) {
	e, err := v.selfEntry(ctx)
	if err != nil {
		return api.SessionInfo{}, err
	}
	return v.s.refresh(ctx, e)
}

// PatchSelf sets the allowed meta keys and the attention flag of the view's self session (PATCH /v1/self).
func (v *view) PatchSelf(ctx context.Context, p api.SelfPatch) (api.SessionInfo, error) {
	e, err := v.selfEntry(ctx)
	if err != nil {
		return api.SessionInfo{}, err
	}
	if err := p.Validate(e.selfMeta, v.s.limits); err != nil {
		return api.SessionInfo{}, err
	}
	in, err := e.sess.Patch(ctx, api.SessionPatch{Meta: p.Meta, Attention: p.Attention})
	if err != nil {
		return in, err
	}
	v.s.mu.Lock()
	if v.s.entries[e.id] == e {
		v.s.updateLocked(e, in)
	}
	v.s.mu.Unlock()
	return v.s.withLock(in), nil
}
