package service

import (
	"context"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// LockKeeper is implemented by backend sessions that keep their own copy of their lock (holders), so a manager that
// restarts re-learns it on adoption (Adopted.Lock) and a holder can check tokens itself. The manager calls KeepLock
// whenever the tokens that decide access to the session change: its own lock, or its group's. A nil lock means the
// session is open.
type LockKeeper interface {
	KeepLock(ctx context.Context, l *access.Lock) error
}

// Revoker is implemented by backend sessions that can end one client's stream with reason revoked, without the
// meaning a close of that stream has: an end-on-close attach ends without stopping the session. Without it, the
// manager ends a revoked stream by closing it.
type Revoker interface {
	Revoke(ctx context.Context, client api.ID) error
}

// accessState is the manager's part of locked sessions: the token store, the streams to end when their credential
// stops counting, and the expiry timer.
type accessState struct {
	store *access.Store
	aware bool // the authorizer enforces the store's locks (feature locks)

	mu     sync.Mutex
	guards map[*guard]struct{}
	timer  stream.Timer
	closed bool // the manager released everything; no timer starts again
	login  func(ctx context.Context) (api.LoginCode, error)
}

// initAccess opens the token store and, without a host authorizer, the authorizer that enforces it.
func (s *Service) initAccess() error {
	st := s.cfg.Tokens
	if st == nil {
		o := access.Options{Now: s.clock.Now, Logger: s.log, WeakTokens: s.cfg.WeakTokens}
		if s.realm != nil {
			o.Path = filepath.Join(s.realm.Dirs().StateDir, access.FileName)
		}
		var err error
		if st, err = access.Open(o); err != nil {
			return err
		}
	}
	s.acc = &accessState{store: st, aware: s.cfg.Authorizer == nil || s.cfg.Tokens != nil, guards: map[*guard]struct{}{}}
	if s.cfg.Authorizer == nil {
		s.auth = access.NewAuthorizer(st, s.log)
	}
	return nil
}

// retainLocks drops the locks of sessions and groups that no longer exist, once adoption has found what still runs.
func (s *Service) retainLocks() {
	if s.realm == nil {
		return
	}
	s.mu.Lock()
	sessions := map[string]bool{}
	groups := map[string]bool{}
	for id, e := range s.entries {
		sessions[string(id)] = true
		if e.group != "" {
			groups[e.group] = true
		}
	}
	s.mu.Unlock()
	err := s.acc.store.Retain(func(o access.Object) bool {
		return o.Kind == access.ObjectSession && sessions[o.Name] || o.Kind == access.ObjectGroup && groups[o.Name]
	})
	if err != nil {
		s.log.Error("dropping the locks of sessions that are gone failed", "err", err)
	}
	s.scheduleExpiry()
}

// restoreLock takes over the lock an adopted session's backend kept when the token store has no newer copy of it.
// The file is written with every change while a backend's copy can miss one, so where both know the object the
// file wins unless the copy's revision is higher; of several group members' copies, the newest wins. A file lock
// without a revision (written by a version before revisions) always wins over copies, since its age is unknown.
// restored collects the objects this adoption took from copies. rekeepLocks then hands every backend the lock the
// store decided on.
func (s *Service) restoreLock(ad Adopted, restored map[access.Object]bool) {
	if ad.Lock == nil {
		return
	}
	if cur, ok := s.acc.store.Get(ad.Lock.Object); ok {
		if cur.Revision >= ad.Lock.Revision || cur.Revision == 0 && !restored[ad.Lock.Object] {
			return
		}
	}
	restored[ad.Lock.Object] = true
	if err := s.acc.store.Restore(*ad.Lock); err != nil {
		// The store keeps the lock in memory even when saving it failed, so the session never comes up open.
		s.log.Error("saving an adopted session's lock failed", "session", ad.Info.ID, "err", err)
	}
}

// lockTimeout bounds handing a backend session its lock.
const lockTimeout = 10 * time.Second

// rekeepLocks hands every session in entries that keeps its lock the lock the manager decided on, so a stale copy
// in a backend (after an adoption or a self-upgrade) never lasts.
func (s *Service) rekeepLocks(ctx context.Context, entries []*entry) {
	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Go(func() {
			if err := s.pushLock(ctx, e.sess, target(e), true); err != nil {
				s.log.Error("handing a session its lock again failed", "session", e.id, "err", err)
			}
		})
	}
	wg.Wait()
}

// pushLock hands a session that keeps its own lock (a holder) the lock that decides access to it now; with open
// unset, an open session gets nothing. Pushes to one session are serialized and read the token store inside, so
// the one that arrives last is never older than one before it. A caller that gives up does not stop a push.
func (s *Service) pushLock(ctx context.Context, sess BackendSession, t api.Target, open bool) error {
	b, ok := sess.(*boxSession)
	if !ok {
		return nil
	}
	lk, ok := b.BackendSession.(LockKeeper)
	if !ok {
		return nil
	}
	b.keepMu.Lock()
	defer b.keepMu.Unlock()
	lock := s.lockFor(t)
	if lock == nil && !open {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockTimeout)
	defer cancel()
	return lk.KeepLock(ctx, lock)
}

// locked reports whether tokens decide access to the session (its own lock or its group's).
func (s *Service) locked(id api.ID, group string) bool {
	_, ok := s.acc.store.LockOf(api.Target{Session: id, Group: group})
	return ok
}

// withLock sets the session object's locked member from the token store.
func (s *Service) withLock(in api.SessionInfo) api.SessionInfo {
	if in.ID != "" {
		in.Locked = s.locked(in.ID, in.Group)
	}
	return in
}

func errNoLocks() error {
	return api.Errorf(api.CodeUnsupported, "this server does not offer locked sessions (feature locks)")
}

// checkLockSpec refuses locks the server cannot keep: without the feature, and on group members, whose group's lock
// decides.
func (s *Service) checkLockSpec(spec api.Spec) error {
	if spec.Lock == nil {
		return nil
	}
	if !s.acc.aware {
		return errNoLocks()
	}
	if spec.Group != "" {
		return api.Invalid("lock", "a group member uses its group's lock; lock the group instead")
	}
	return nil
}

// lockNew locks a session that is about to start, before anything can reach it.
func (s *Service) lockNew(id api.ID, spec api.Spec) error {
	if spec.Lock == nil {
		return nil
	}
	return s.acc.store.Lock(access.Session(id), *spec.Lock)
}

// keptAccepts reports whether an existing session that IfExistsKeep found is locked with one of the own tokens of
// the spec's lock, so a client that expects its own locked session never gets a look-alike.
func (s *Service) keptAccepts(id api.ID, spec api.Spec) bool {
	e := s.lookup(id)
	if e == nil || spec.Lock == nil {
		return spec.Lock == nil
	}
	obj, ok := s.acc.store.LockOf(api.Target{Session: e.id, Group: e.group})
	if !ok {
		return false
	}
	var owners []string
	for _, t := range spec.Lock.Tokens {
		if t.Role == api.RoleOwn {
			owners = append(owners, t.Secret)
		}
	}
	r, ok := s.acc.store.Role(obj, owners)
	return ok && r == api.RoleOwn
}

// putGroupLock applies a PUT's lock once the PUT is authorized and before the group's members start: a group the
// PUT creates is locked with the spec's tokens; an existing open group cannot be locked (a squatter's look-alike is
// noticed this way); an existing locked group needs one of its own tokens, and its tokens stay as they are.
func (v *view) putGroupLock(ctx context.Context, name string, spec api.GroupSpec, created bool) error {
	if spec.Lock == nil {
		return nil
	}
	s := v.s
	obj := access.Group(name)
	switch {
	case s.acc.store.Locked(obj):
		return v.authorize(ctx, api.ActionTokens, api.Target{Group: name})
	case !created:
		return api.Errorf(api.CodeExists, "group %q exists open; groups are locked only when they are created", name)
	}
	if err := s.acc.store.Lock(obj, *spec.Lock); err != nil {
		return err
	}
	s.lockChanged(ctx, obj)
	return nil
}

// lockSnapshot copies the lock that decides access to the entry's session, or returns nil when it is open.
func (s *Service) lockSnapshot(e *entry) *access.Lock {
	obj, ok := s.lockObject(e)
	if !ok {
		return nil
	}
	l, ok := s.acc.store.Get(obj)
	if !ok {
		return nil
	}
	return &l
}

// dropSessionLock removes the lock of a session that leaves the registry.
func (s *Service) dropSessionLock(id api.ID) {
	if err := s.acc.store.Unlock(access.Session(id)); err != nil {
		s.log.Error("dropping a removed session's lock failed", "session", id, "err", err)
	}
}

// dropGroupLock removes the lock of a group that no longer exists.
func (s *Service) dropGroupLock(name string) {
	if err := s.acc.store.Unlock(access.Group(name)); err != nil {
		s.log.Error("dropping a removed group's lock failed", "group", name, "err", err)
	}
}

// lockChanged reacts to a change of the tokens that decide access to obj: backends that keep their lock get the new
// one, streams whose credential stopped counting end, events streams see the sessions again (shown or hidden), and
// the expiry timer moves.
func (s *Service) lockChanged(ctx context.Context, obj access.Object) {
	s.mu.Lock()
	var affected []*entry
	for _, e := range s.entries {
		if obj.Kind == access.ObjectSession && string(e.id) == obj.Name ||
			obj.Kind == access.ObjectGroup && e.group == obj.Name || obj.Kind == access.ObjectDaemon {
			affected = append(affected, e)
			s.hub.co.Mark(e.id, api.SectionTop)
		}
	}
	s.mu.Unlock()
	if obj.Kind != access.ObjectDaemon {
		for _, e := range affected {
			if err := s.pushLock(ctx, e.sess, target(e), true); err != nil {
				s.log.Error("handing a session its lock failed", "session", e.id, "err", err)
			}
		}
	}
	s.recheckStreams()
	s.scheduleExpiry()
}

// scheduleExpiry sets the timer to the next token expiry.
func (s *Service) scheduleExpiry() {
	a := s.acc
	a.mu.Lock()
	defer a.mu.Unlock()
	next, ok := a.store.NextExpiry()
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	if !ok || a.closed {
		return
	}
	a.timer = s.clock.AfterFunc(max(next.Sub(s.clock.Now()), 0), s.expire)
}

// expire removes expired tokens and ends what they opened.
func (s *Service) expire() {
	pruned, err := s.acc.store.Prune()
	if err != nil {
		s.log.Error("removing expired tokens failed", "err", err)
	}
	if pruned {
		s.mu.Lock()
		for _, e := range s.entries {
			s.hub.co.Mark(e.id, api.SectionTop)
		}
		s.mu.Unlock()
	}
	s.recheckStreams()
	s.scheduleExpiry()
}

// stopAccess stops the expiry timer.
func (s *Service) stopAccess() {
	a := s.acc
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

// recheckStreams ends every stream whose principal may no longer do what opening it needed.
func (s *Service) recheckStreams() {
	a := s.acc
	a.mu.Lock()
	guards := make([]*guard, 0, len(a.guards))
	for g := range a.guards {
		guards = append(guards, g)
	}
	a.mu.Unlock()
	ctx := context.Background()
	for _, g := range guards {
		for _, c := range g.checks {
			if g.v.authorize(ctx, c.a, c.t) != nil {
				g.revoke()
				break
			}
		}
	}
}

// check is one authorization a stream needed to open.
type check struct {
	a api.Action
	t api.Target
}

// guard is a stream as a view hands it out: it ends with reason revoked once its principal may no longer do what
// opening it needed (a token removed or expired, the session locked later), and on attach streams it authorizes
// each frame that writes, so a viewer opened with a watch token can never acquire the writer role.
type guard struct {
	s      *Service
	v      *view
	checks []check
	target api.Target
	inner  wisp.Stream
	ready  func() api.Ready
	att    wisp.Attachment // set on attach streams
	// display is the session of a group display's attach stream, whose typing follows the group's policy.
	display *entry
	// unretain gives back the live retention reserved for the stream; called once the stream is over.
	unretain func()
	// end ends the inner stream with reason revoked without its close meaning; nil closes it instead.
	end func(ctx context.Context) error

	revoked   atomic.Bool
	innerDone atomic.Bool // end ended the inner stream: it must not see a close any more
	ended     bool        // Recv returned the end frame; Recv runs on one goroutine
	once      sync.Once
}

// guarded wraps a stream the view opened and registers it for rechecks.
func (s *Service) guarded(v *view, inner wisp.Stream, ready func() api.Ready, end func(context.Context) error,
	t api.Target, checks ...check) *guard {
	return s.guardedWith(&guard{}, v, inner, ready, end, t, checks...)
}

// guardedWith is guarded for a guard whose own fields (an attach stream's) are set before it is registered, since a
// revocation may end it from then on.
func (s *Service) guardedWith(g *guard, v *view, inner wisp.Stream, ready func() api.Ready,
	end func(context.Context) error, t api.Target, checks ...check) *guard {
	g.s, g.v, g.checks, g.target, g.inner, g.ready, g.end = s, v, checks, t, inner, ready, end
	if v.p.Kind == api.PrincipalSystem {
		return g // nothing to recheck: the system may do everything
	}
	s.acc.mu.Lock()
	s.acc.guards[g] = struct{}{}
	s.acc.mu.Unlock()
	// A change between the open's authorization and the registration must not be missed.
	for _, c := range checks {
		if v.authorize(context.Background(), c.a, c.t) != nil {
			g.revoke()
			break
		}
	}
	return g
}

// releaseGuards drops every stream guard and gives back every live retention, once a manager has shut down: a
// stream whose client was cut off by the shutdown never ends through its guard.
func (s *Service) releaseGuards() {
	s.acc.mu.Lock()
	guards := slices.Collect(maps.Keys(s.acc.guards))
	s.acc.mu.Unlock()
	for _, g := range guards {
		g.unregister()
	}
	s.retain.releaseAll()
}

func (g *guard) unregister() {
	g.once.Do(func() {
		g.s.acc.mu.Lock()
		delete(g.s.acc.guards, g)
		g.s.acc.mu.Unlock()
		if g.unretain != nil {
			g.unretain()
		}
	})
}

// revoke ends the stream with reason revoked. From then on Recv returns nothing but the end frame.
func (g *guard) revoke() {
	if !g.revoked.CompareAndSwap(false, true) {
		return
	}
	g.unregister()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if g.end != nil && g.end(ctx) == nil {
		g.innerDone.Store(true)
		return
	}
	_ = g.inner.Send(ctx, api.Close{})
}

func (g *guard) Ready() api.Ready { return g.ready() }

func (g *guard) Recv(ctx context.Context) (api.Frame, error) {
	if g.ended {
		return nil, io.EOF
	}
	if g.revoked.Load() {
		return g.revokedEnd(), nil
	}
	f, err := g.inner.Recv(ctx)
	if g.revoked.Load() && ctx.Err() == nil {
		return g.revokedEnd(), nil // what arrived after the revocation is not delivered
	}
	end, isEnd := f.(api.End)
	switch {
	case err == nil && !isEnd:
		return f, nil
	case err != nil:
		if ctx.Err() == nil {
			g.unregister()
		}
		return f, err
	}
	g.ended = true
	g.unregister()
	return end, nil
}

func (g *guard) revokedEnd() api.Frame {
	g.ended = true
	return api.End{Reason: api.EndRevoked}
}

func (g *guard) Send(ctx context.Context, f api.Frame) error {
	switch f.(type) {
	case api.Close:
		if g.innerDone.Load() {
			return nil
		}
		return g.inner.Send(ctx, f)
	case api.Ping:
		return g.inner.Send(ctx, f)
	}
	if err := g.check(ctx, f); err != nil {
		return err
	}
	return g.inner.Send(ctx, f)
}

// check authorizes one client frame: nothing passes after a revocation, and on attach streams typing, resizing,
// and marking need their actions.
func (g *guard) check(ctx context.Context, f api.Frame) error {
	switch f.(type) {
	case api.Close, api.Ping:
		return nil
	}
	if g.revoked.Load() {
		return api.Errorf(api.CodeUnauthorized, "the stream's credential no longer counts")
	}
	if g.display != nil {
		switch f.(type) {
		case api.Input, api.Acquire:
			if err := g.s.displayWriter(g.display); err != nil {
				return err
			}
		}
	}
	if a, ok := f.(api.Acquire); ok && a.RequireNoBoxes && g.att != nil {
		if err := g.s.boxes.noBoxes(g.target.Session); err != nil {
			return err
		}
	}
	if g.att != nil {
		var a api.Action
		switch f.(type) {
		case api.Input, api.Acquire:
			a = api.ActionPersonInput
		case api.Resize:
			a = api.ActionResize
		case api.Mark:
			a = api.ActionRecord
		}
		if a != "" {
			return g.v.authorize(ctx, a, g.target)
		}
	}
	return nil
}

// RelayStop ends a relay of the stream as soon as the stream is revoked, so no output reaches the client after the
// revocation even while the backend has not ended the stream yet (stream.RelayStopper).
func (g *guard) RelayStop() *api.End {
	if !g.revoked.Load() {
		return nil
	}
	return &api.End{Reason: api.EndRevoked}
}

// RelayObserve passes what a relay of the stream delivers to the inner stream, when it follows that
// (stream.RelayObserver).
func (g *guard) RelayObserve(f api.Frame) {
	if o, ok := g.inner.(stream.RelayObserver); ok {
		o.RelayObserve(f)
	}
}

// Upstream hands the inner stream's upstream connection to a relay, which asks the guard about every client frame.
// A revocation then ends the stream through the backend, or drops the connection.
func (g *guard) Upstream() (stream.Conn, func(context.Context, api.Frame) error, bool) {
	u, ok := g.inner.(stream.Upstreamer)
	if !ok || g.revoked.Load() {
		return nil, nil, false
	}
	c, inner, ok := u.Upstream()
	if !ok {
		return nil, nil, false
	}
	return c, func(ctx context.Context, f api.Frame) error {
		if err := g.check(ctx, f); err != nil {
			return err
		}
		if inner != nil {
			return inner(ctx, f)
		}
		return nil
	}, true
}

func (g *guard) Close(ctx context.Context) error {
	g.unregister()
	if g.innerDone.Load() {
		return nil
	}
	return g.inner.Close(ctx)
}

// guardedAttach is an attach stream behind a guard.
type guardedAttach struct{ *guard }

var _ wisp.Attachment = guardedAttach{}

func (g guardedAttach) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	if g.revoked.Load() {
		return api.Writer{}, api.Errorf(api.CodeUnauthorized, "the stream's credential no longer counts")
	}
	if err := g.v.authorize(ctx, api.ActionPersonInput, g.target); err != nil {
		return api.Writer{}, err
	}
	if g.display != nil {
		if err := g.s.displayWriter(g.display); err != nil {
			return api.Writer{}, err
		}
	}
	if o.RequireNoBoxes {
		// The session checks it again at once with taking the role; this covers holders that do not know boxes.
		if err := g.s.boxes.noBoxes(g.target.Session); err != nil {
			return api.Writer{}, err
		}
	}
	return g.att.Acquire(ctx, o)
}

func (g guardedAttach) Release(ctx context.Context) error { return g.att.Release(ctx) }

// target is the authorization target of the entry's session.
func target(e *entry) api.Target { return api.Target{Session: e.id, Group: e.group} }

// revokeFunc ends one client's stream of the entry's session through the backend's Revoker, or returns nil.
func revokeFunc(e *entry, ready api.Ready) func(context.Context) error {
	r, ok := backendOf(e.sess).(Revoker)
	if !ok || ready.Client == "" {
		return nil
	}
	return func(ctx context.Context) error { return r.Revoke(ctx, ready.Client) }
}

// guardAttach guards an attach stream. display is the session of a group display's stream (nil otherwise), and
// unretain gives back the stream's live retention once the stream is over.
func (h *handle) guardAttach(e *entry, a api.Action, att wisp.Attachment, display *entry,
	unretain func()) wisp.Attachment {
	g := &guard{att: att, display: display, unretain: unretain}
	return guardedAttach{h.v.s.guardedWith(g, h.v, att, att.Ready, revokeFunc(e, att.Ready()), target(e),
		check{a, target(e)})}
}

func (h *handle) guardFeed(e *entry, f wisp.Feed, err error) (wisp.Feed, error) {
	if err != nil {
		return nil, err
	}
	return h.v.s.guarded(h.v, f, f.Ready, revokeFunc(e, f.Ready()), target(e), check{api.ActionInput, target(e)}), nil
}

func (h *handle) guardLease(e *entry, l wisp.Lease, err error) (wisp.Lease, error) {
	if err != nil {
		return nil, err
	}
	return h.v.s.guarded(h.v, l, l.Ready, revokeFunc(e, l.Ready()), target(e), check{api.ActionStop, target(e)}), nil
}

// lockObject returns the object whose tokens decide access to the entry's session.
func (s *Service) lockObject(e *entry) (access.Object, bool) {
	return s.acc.store.LockOf(target(e))
}

// Tokens lists the tokens that decide access to the session: its own, or its group's. An open session has none.
func (h *handle) Tokens(ctx context.Context) ([]api.TokenInfo, error) {
	e, err := h.entry(ctx, api.ActionTokens)
	if err != nil {
		return nil, err
	}
	s := h.v.s
	if !s.acc.aware {
		return nil, errNoLocks()
	}
	obj, ok := s.lockObject(e)
	if !ok {
		return []api.TokenInfo{}, nil
	}
	return s.acc.store.Tokens(obj), nil
}

// AddToken adds a token to the session's lock, or its group's; an open session fails with not_locked.
func (h *handle) AddToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	e, err := h.entry(ctx, api.ActionTokens)
	if err != nil {
		return api.TokenInfo{}, err
	}
	s := h.v.s
	if !s.acc.aware {
		return api.TokenInfo{}, errNoLocks()
	}
	obj, ok := s.lockObject(e)
	if !ok {
		return api.TokenInfo{}, api.Errorf(api.CodeNotLocked, "the session is open; lock it first")
	}
	info, err := s.acc.store.AddToken(obj, t)
	if err == nil {
		s.lockChanged(ctx, obj)
	}
	return info, err
}

// DeleteToken removes a token from the session's lock, or its group's; streams opened with it end with revoked.
func (h *handle) DeleteToken(ctx context.Context, label string) error {
	e, err := h.entry(ctx, api.ActionTokens)
	if err != nil {
		return err
	}
	s := h.v.s
	if !s.acc.aware {
		return errNoLocks()
	}
	obj, ok := s.lockObject(e)
	if !ok {
		return api.Errorf(api.CodeNoToken, "no token labeled %q", label)
	}
	if err := s.acc.store.DeleteToken(obj, label); err != nil {
		return err
	}
	s.lockChanged(ctx, obj)
	return nil
}

var _ wisp.Locker = (*handle)(nil)

// Lock locks an open session (wisp.Locker).
func (h *handle) Lock(ctx context.Context, spec api.LockSpec) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionTokens)
	if err != nil {
		return api.SessionInfo{}, err
	}
	s := h.v.s
	switch {
	case !s.acc.aware:
		return api.SessionInfo{}, errNoLocks()
	case e.group != "":
		return api.SessionInfo{}, api.Errorf(api.CodeRefused, "a group member uses its group's lock")
	case e.transport == api.TransportBridge || e.leased:
		return api.SessionInfo{}, api.Errorf(api.CodeRefused,
			"leased and bridge sessions live only as long as their client; they are not locked")
	}
	if err := spec.Validate("lock"); err != nil {
		return api.SessionInfo{}, err
	}
	if s.locked(e.id, e.group) {
		return api.SessionInfo{}, api.Errorf(api.CodeLocked, "the session is locked already")
	}
	obj := access.Session(e.id)
	if err := s.acc.store.Lock(obj, spec); err != nil {
		return api.SessionInfo{}, err
	}
	s.log.Info("a session was locked", "session", e.id, "principal", h.v.p)
	s.lockChanged(ctx, obj)
	// Nobody can tell who set up the recording and the alerts; the locker sets up again what it needs.
	if _, err := e.sess.StopRecording(ctx); err != nil && !errors.Is(err, api.CodeNoRecording) {
		s.log.Warn("stopping the recording of a session being locked failed", "session", e.id, "err", err)
	}
	if alerts, err := e.sess.Alerts(ctx); err == nil {
		for _, al := range alerts {
			_ = e.sess.DeleteAlert(ctx, al.Name)
		}
	}
	return s.refresh(ctx, e)
}

// Unlock removes the session's own lock (wisp.Locker). Group members stay under their group's lock.
func (h *handle) Unlock(ctx context.Context) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionTokens)
	if err != nil {
		return api.SessionInfo{}, err
	}
	s := h.v.s
	if !s.acc.aware {
		return api.SessionInfo{}, errNoLocks()
	}
	obj, ok := s.lockObject(e)
	switch {
	case !ok:
		return api.SessionInfo{}, api.Errorf(api.CodeNotLocked, "the session is not locked")
	case obj.Kind != access.ObjectSession:
		return api.SessionInfo{}, api.Errorf(api.CodeRefused, "a group member stays under its group's lock")
	}
	if err := s.acc.store.Unlock(obj); err != nil {
		return api.SessionInfo{}, err
	}
	s.log.Info("a session was unlocked", "session", e.id, "principal", h.v.p)
	s.lockChanged(ctx, obj)
	return s.refresh(ctx, e)
}

// breakLock removes a locked session without its token, for the server's own user whose tokens were lost. It never
// shows the session's content, and it is logged without the session's name.
func (h *handle) breakLock(ctx context.Context) error {
	s := h.v.s
	e := s.lookup(h.id)
	t := api.Target{Session: h.id}
	if e != nil {
		t.Group = e.group
	}
	if err := h.v.authorize(ctx, api.ActionBreakLock, t); err != nil {
		return err
	}
	switch {
	case e == nil:
		return h.v.missing(noSession(h.id))
	case !s.acc.aware:
		return errNoLocks()
	case e.group != "":
		return api.Errorf(api.CodeRefused, "group members are not removed by breaking a lock")
	case !s.locked(e.id, e.group):
		return api.Errorf(api.CodeNotLocked, "the session is not locked; remove it as usual")
	}
	if err := e.sess.Remove(ctx, api.RemoveOptions{Force: true}); err != nil && !isNoSession(err) {
		return err
	}
	s.log.Warn("a session's lock was broken: it was stopped and removed without its token", "session", e.id,
		"principal", h.v.p)
	s.forgetNow(ctx, e, api.GoneBroken)
	return nil
}

// stub is what an ambient principal without the session's token learns about a locked session: that it exists,
// its name, and that it is locked. Anyone else learns nothing.
func (v *view) stub(e *entry) (api.SessionInfo, bool) {
	if !access.Ambient(v.p) || !v.s.locked(e.id, e.group) {
		return api.SessionInfo{}, false
	}
	v.s.mu.Lock()
	defer v.s.mu.Unlock()
	return api.SessionInfo{ID: e.id, Number: e.number, Name: e.name, Group: e.group, Member: e.member, Locked: true,
		Created: e.created}, true
}

// daemonTokens authorizes managing the daemon tokens and returns the store.
func (v *view) daemonTokens(ctx context.Context) (*access.Store, error) {
	if err := v.authorize(ctx, api.ActionDaemonAdmin, api.Target{}); err != nil {
		return nil, err
	}
	if !v.s.acc.aware {
		return nil, errNoLocks()
	}
	return v.s.acc.store, nil
}

var _ wisp.DaemonTokenKeeper = (*view)(nil)

// DaemonTokens lists the daemon tokens (wisp.DaemonTokenKeeper).
func (v *view) DaemonTokens(ctx context.Context) ([]api.TokenInfo, error) {
	st, err := v.daemonTokens(ctx)
	if err != nil {
		return nil, err
	}
	return st.Tokens(access.Daemon()), nil
}

// AddDaemonToken adds a daemon token (wisp.DaemonTokenKeeper).
func (v *view) AddDaemonToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	st, err := v.daemonTokens(ctx)
	if err != nil {
		return api.TokenInfo{}, err
	}
	info, err := st.AddToken(access.Daemon(), t)
	if err == nil {
		v.s.lockChanged(ctx, access.Daemon())
	}
	return info, err
}

// DeleteDaemonToken removes a daemon token; streams that needed it end with revoked (wisp.DaemonTokenKeeper).
func (v *view) DeleteDaemonToken(ctx context.Context, label string) error {
	st, err := v.daemonTokens(ctx)
	if err != nil {
		return err
	}
	if err := st.DeleteToken(access.Daemon(), label); err != nil {
		return err
	}
	v.s.lockChanged(ctx, access.Daemon())
	return nil
}

// DaemonTokens lists the daemon tokens.
func (s *Service) DaemonTokens(ctx context.Context) ([]api.TokenInfo, error) {
	return s.sys.DaemonTokens(ctx)
}

// AddDaemonToken adds a daemon token, for example one read from a file at start for a network listener.
func (s *Service) AddDaemonToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	return s.sys.AddDaemonToken(ctx, t)
}

// DeleteDaemonToken removes a daemon token.
func (s *Service) DeleteDaemonToken(ctx context.Context, label string) error {
	return s.sys.DeleteDaemonToken(ctx, label)
}

// knownToken reports whether a token is or was one of the store's, for the backoff of token listeners.
func (s *Service) knownToken(t string) bool { return s.acc.store.Known(t) }

// TokenStore returns the token store, for a network layer that checks tokens before the API
// (netserve's Config.TokenCheck through access.Store.Check) and gives authenticated users the daemon token's
// authority (access.Store.InternalCredential). Change tokens through the service, so open streams are rechecked.
func (s *Service) TokenStore() *access.Store { return s.acc.store }

// SetLoginIssuer sets the function that issues browser login codes of the network listener (netserve's
// Server.IssueLogin together with its login URL), served on the local socket through wisp.LoginIssuer.
func (s *Service) SetLoginIssuer(f func(ctx context.Context) (api.LoginCode, error)) {
	s.acc.mu.Lock()
	s.acc.login = f
	s.acc.mu.Unlock()
}

var _ wisp.LoginIssuer = (*view)(nil)

// IssueLogin issues a browser login code; only the server's own user gets one (wisp.LoginIssuer).
func (v *view) IssueLogin(ctx context.Context) (api.LoginCode, error) {
	if err := v.authorize(ctx, api.ActionDaemonAdmin, api.Target{}); err != nil {
		return api.LoginCode{}, err
	}
	v.s.acc.mu.Lock()
	f := v.s.acc.login
	v.s.acc.mu.Unlock()
	if f == nil {
		return api.LoginCode{}, api.Errorf(api.CodeUnsupported, "no network listener with browser logins is open")
	}
	return f(ctx)
}

// IssueLogin issues a browser login code.
func (s *Service) IssueLogin(ctx context.Context) (api.LoginCode, error) {
	return s.sys.IssueLogin(ctx)
}
