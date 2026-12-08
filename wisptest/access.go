package wisptest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// The fake decides access as the server does (docs/architecture.md section 8): without an Authorizer it uses the
// tokens and roles of package access over its token store, refuses assistants what a pause takes from them, and ends
// streams whose principal may no longer do what opening them needed.

func errNoLocks() error {
	return api.Errorf(api.CodeUnsupported, "this server does not offer locked sessions (feature locks)")
}

func noSession(ref any) error { return api.Errorf(api.CodeNoSession, "no session %v", ref) }

// authorize decides whether the view's principal may perform a on t: the authorizer, then the assistants' pause.
func (v *view) authorize(ctx context.Context, a api.Action, t api.Target) error {
	if v.p.Kind == api.PrincipalSystem {
		return nil
	}
	if err := v.svc.auth.Authorize(ctx, v.p, a, t); err != nil {
		return err
	}
	return v.checkPaused(ctx, a, t)
}

// checkPaused refuses assistants every action below operate on a session whose assistants a person paused, and on
// the topics and object of its group.
func (v *view) checkPaused(ctx context.Context, a api.Action, t api.Target) error {
	switch {
	case t.Session != "" && v.svc.paused.has(t.Session):
	case t.Session == "" && t.Group != "" && v.svc.paused.group(t.Group):
	default:
		return nil
	}
	if need, ok := a.Role(); !ok || need.Includes(api.RoleOperate) {
		return nil
	}
	if !v.assistant(ctx, t) {
		return nil
	}
	if t.Session == "" {
		return api.Errorf(api.CodePaused, "a person paused the assistants of a session in group %q", t.Group)
	}
	return api.Errorf(api.CodePaused, "a person paused this session's assistants")
}

// assistant reports whether the principal's input would not count as a person's.
func (v *view) assistant(ctx context.Context, t api.Target) bool {
	return v.p.Kind != api.PrincipalSystem && v.svc.auth.Authorize(ctx, v.p, api.ActionPersonInput, t) != nil
}

// pausedSet holds the sessions whose assistants a person paused, with their groups. It has its own lock, so
// authorizing never needs Service.mu.
type pausedSet struct {
	mu  sync.Mutex
	ids map[api.ID]string
}

// set records whether the session's assistants are paused and reports whether they just became paused.
func (p *pausedSet) set(id api.ID, group string, on bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, was := p.ids[id]
	if !on {
		delete(p.ids, id)
		return false
	}
	if p.ids == nil {
		p.ids = map[api.ID]string{}
	}
	p.ids[id] = group
	return !was
}

func (p *pausedSet) has(id api.ID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.ids[id]
	return ok
}

func (p *pausedSet) group(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.ids {
		if g == name {
			return true
		}
	}
	return false
}

// notePausedLocked follows the session's pause; when it starts, streams that assistants opened end.
func (x *Session) notePausedLocked() {
	if x.svc.paused.set(x.info.ID, x.info.Group, !x.removed && x.info.Attention.Assistant.Paused) {
		go x.svc.recheckStreams()
	}
}

// check is one authorization a stream needed to open.
type check struct {
	a api.Action
	t api.Target
}

// guardLocked registers a stream for rechecks: it ends with reason revoked once its principal may no longer do what
// opening it needed.
func (s *Service) guardLocked(m *memStream, v *view, checks ...check) {
	m.v, m.checks = v, checks
	if v.p.Kind != api.PrincipalSystem {
		s.guards[m] = struct{}{}
	}
}

// recheckStreams ends every stream whose principal may no longer do what opening it needed. It authorizes without
// the service's lock.
func (s *Service) recheckStreams() {
	s.mu.Lock()
	streams := slices.Collect(maps.Keys(s.guards))
	s.mu.Unlock()
	for _, m := range streams {
		s.recheck(m)
	}
}

// recheck ends one stream when its principal may no longer do what opening it needed. A stream rechecks once after
// it registered, so a change between its authorization and its registration is not missed.
func (s *Service) recheck(m *memStream) {
	for _, c := range m.checks {
		if m.v.authorize(context.Background(), c.a, c.t) != nil {
			s.mu.Lock()
			m.revoked = true
			m.finishLocked(api.EndRevoked, false)
			s.mu.Unlock()
			return
		}
	}
}

// locked reports whether tokens decide access to the session: its own lock or its group's.
func (s *Service) locked(t api.Target) bool {
	_, ok := s.store.LockOf(t)
	return ok
}

// lockChanged tells events streams and open streams that a lock or its tokens changed.
func (s *Service) lockChanged() {
	s.mu.Lock()
	for _, x := range s.ordered() {
		s.publishLocked(x)
	}
	s.mu.Unlock()
	s.recheckStreams()
	s.scheduleExpiry()
}

// scheduleExpiry arms a timer for the next token expiry. The timer runs on the real clock; a test with its own clock
// calls Expire after advancing it.
func (s *Service) scheduleExpiry() {
	next, ok := s.store.NextExpiry()
	s.expiryMu.Lock()
	defer s.expiryMu.Unlock()
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	if ok {
		s.expiry = time.AfterFunc(max(next.Sub(s.now()), 0), s.Expire)
	}
}

// Expire removes expired tokens and ends the streams that needed them, as the server does when a token's TTL ends.
// The fake calls it on a timer; a test that gives Options.Now calls it after advancing its clock.
func (s *Service) Expire() {
	if pruned, _ := s.store.Prune(); pruned {
		s.mu.Lock()
		for _, x := range s.ordered() {
			s.publishLocked(x)
		}
		s.mu.Unlock()
	}
	s.recheckStreams()
	s.scheduleExpiry()
}

// stub is what an ambient principal without the session's token learns about a locked session: that it exists, its
// name, and that it is locked. Anyone else learns nothing.
func (v *view) stub(x *Session) (api.SessionInfo, bool) {
	s := v.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	return v.stubLocked(x)
}

func (v *view) stubLocked(x *Session) (api.SessionInfo, bool) {
	if !access.Ambient(v.p) || x.removed || !v.svc.locked(x.target()) {
		return api.SessionInfo{}, false
	}
	in := x.info
	return api.SessionInfo{ID: in.ID, Number: in.Number, Name: in.Name, Group: in.Group, Member: in.Member, Locked: true,
		Created: in.Created}, true
}

// keptAccepts reports whether a session that IfExistsKeep found is locked with one of the own tokens of the spec's
// lock, so a client that expects its own locked session never gets a look-alike.
func (s *Service) keptAccepts(x *Session, spec api.Spec) bool {
	if spec.Lock == nil {
		return true
	}
	obj, ok := s.store.LockOf(x.target())
	if !ok {
		return false
	}
	var owners []string
	for _, t := range spec.Lock.Tokens {
		if t.Role == api.RoleOwn {
			owners = append(owners, t.Secret)
		}
	}
	r, ok := s.store.Role(obj, owners)
	return ok && r == api.RoleOwn
}

var _ wisp.Locker = (*handle)(nil)

// tokenObject authorizes managing the session's tokens and returns the session with the object of its lock.
func (h *handle) tokenObject(ctx context.Context) (*Session, access.Object, bool, error) {
	x, err := h.get(ctx, api.ActionTokens)
	if err != nil {
		return nil, access.Object{}, false, err
	}
	if !h.v.svc.aware {
		return nil, access.Object{}, false, errNoLocks()
	}
	s := h.v.svc
	s.mu.Lock()
	t := x.target()
	s.mu.Unlock()
	obj, ok := s.store.LockOf(t)
	return x, obj, ok, nil
}

// Tokens lists the tokens that decide access to the session, its own or its group's, without secrets. An open
// session has none.
func (h *handle) Tokens(ctx context.Context) ([]api.TokenInfo, error) {
	_, obj, ok, err := h.tokenObject(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []api.TokenInfo{}, nil
	}
	return h.v.svc.store.Tokens(obj), nil
}

// AddToken adds a token to the session's lock, or its group's; an open session fails with not_locked and a label
// in use with exists.
func (h *handle) AddToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	_, obj, ok, err := h.tokenObject(ctx)
	if err != nil {
		return api.TokenInfo{}, err
	}
	if !ok {
		return api.TokenInfo{}, api.Errorf(api.CodeNotLocked, "the session is open; lock it first")
	}
	info, err := h.v.svc.store.AddToken(obj, t)
	if err == nil {
		h.v.svc.lockChanged()
	}
	return info, err
}

// DeleteToken removes a token from the session's lock, or its group's; streams opened with it end with reason
// revoked. The last own token fails with last_owner.
func (h *handle) DeleteToken(ctx context.Context, label string) error {
	_, obj, ok, err := h.tokenObject(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return api.Errorf(api.CodeNoToken, "no token labeled %q", label)
	}
	if err := h.v.svc.store.DeleteToken(obj, label); err != nil {
		return err
	}
	h.v.svc.lockChanged()
	return nil
}

// Lock locks an open session (wisp.Locker): streams not opened with one of the new tokens end with reason revoked,
// and its recording and alerts are removed.
func (h *handle) Lock(ctx context.Context, spec api.LockSpec) (api.SessionInfo, error) {
	x, _, locked, err := h.tokenObject(ctx)
	if err != nil {
		return api.SessionInfo{}, err
	}
	s := h.v.svc
	s.mu.Lock()
	group, transport, leased := x.info.Group, x.info.Process.Transport, x.leased
	s.mu.Unlock()
	switch {
	case group != "":
		return api.SessionInfo{}, api.Errorf(api.CodeRefused, "a group member uses its group's lock")
	case transport == api.TransportBridge || leased:
		return api.SessionInfo{}, api.Errorf(api.CodeRefused,
			"leased and bridge sessions live only as long as their client; they are not locked")
	}
	if err := spec.Validate("lock"); err != nil {
		return api.SessionInfo{}, err
	}
	if locked {
		return api.SessionInfo{}, api.Errorf(api.CodeLocked, "the session is locked already")
	}
	if err := s.store.Lock(access.Session(x.info.ID), spec); err != nil {
		return api.SessionInfo{}, err
	}
	s.lockChanged()
	s.mu.Lock()
	defer s.mu.Unlock()
	if x.recording.Active {
		x.stopRecordingLocked(api.RecordRequest)
	}
	x.alerts = nil
	x.syncAlertsLocked()
	x.changedLocked()
	return x.snapshot(), nil
}

// Unlock removes the session's own lock and every one of its tokens (wisp.Locker). Group members stay under their
// group's lock.
func (h *handle) Unlock(ctx context.Context) (api.SessionInfo, error) {
	x, obj, locked, err := h.tokenObject(ctx)
	if err != nil {
		return api.SessionInfo{}, err
	}
	switch {
	case !locked:
		return api.SessionInfo{}, api.Errorf(api.CodeNotLocked, "the session is not locked")
	case obj.Kind != access.ObjectSession:
		return api.SessionInfo{}, api.Errorf(api.CodeRefused, "a group member stays under its group's lock")
	}
	s := h.v.svc
	if err := s.store.Unlock(obj); err != nil {
		return api.SessionInfo{}, err
	}
	s.lockChanged()
	s.mu.Lock()
	defer s.mu.Unlock()
	x.changedLocked()
	return x.snapshot(), nil
}

// breakLock removes a locked session without its token, for the server's own user whose tokens were lost.
func (h *handle) breakLock(ctx context.Context) error {
	s := h.v.svc
	s.mu.Lock()
	x := s.sessions[h.id]
	t := api.Target{Session: h.id}
	if x != nil {
		t = x.target()
	}
	s.mu.Unlock()
	if err := h.v.authorize(ctx, api.ActionBreakLock, t); err != nil {
		return err
	}
	switch {
	case x == nil:
		return noSession(h.id)
	case !s.aware:
		return errNoLocks()
	case t.Group != "":
		return api.Errorf(api.CodeRefused, "group members are not removed by breaking a lock")
	case !s.locked(t):
		return api.Errorf(api.CodeNotLocked, "the session is not locked; remove it as usual")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if x.removed {
		return noSession(h.id)
	}
	if x.running() {
		x.endLocked(nil, api.EndedByStop)
	}
	x.removeWithLocked(api.GoneBroken)
	return nil
}
