package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/session"
)

func (v *view) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	sess, _, err := v.StartCreated(ctx, spec)
	return sess, err
}

// StartCreated is Start, and reports false when IfExistsKeep returned a running session (wisp.Creator).
func (v *view) StartCreated(ctx context.Context, spec api.Spec) (wisp.Session, bool, error) {
	s := v.s
	if err := spec.Validate(s.limits); err != nil {
		return nil, false, err
	}
	if err := v.authorizeStart(ctx, spec); err != nil {
		return nil, false, err
	}
	if spec.Record != nil {
		if err := s.quota.check(ctx, spec.Record.Path); err != nil {
			return nil, false, err
		}
	}
	if err := s.checkLockSpec(spec); err != nil {
		return nil, false, err
	}
	switch {
	case len(spec.Policy.SelfMeta) > 0 && s.cfg.NoSelf:
		return nil, false, api.Errorf(api.CodeUnsupported, "this server does not offer the self endpoint (feature self)")
	}
	if spec.Over != nil {
		return s.startBox(ctx, v, spec)
	}
	id, created, err := s.startSession(ctx, v, spec)
	if err != nil {
		return nil, false, err
	}
	if !created && !s.keptAccepts(id, spec) {
		return nil, false, api.Errorf(api.CodeExists, "a running session has the name but not the spec's lock")
	}
	return v.Session(id), created, nil
}

// authorizeStart checks what starting the spec needs: spawn for the program (or control of the group when the spec
// runs a listed member's own program), and for a recording into a chosen file outside the recording directory, a
// manager that allows such paths and the record.file action.
func (v *view) authorizeStart(ctx context.Context, spec api.Spec) error {
	t := api.Target{Group: spec.Group}
	if listed, policy := v.s.listedMember(spec); listed {
		// Authorized first, so the group's policy is told only to who may control the group. A caller that may
		// neither control the group nor spawn gets the spawn refusal, the same answer as for a group that does not
		// exist, so starting a guessed member cannot reveal a locked group.
		if err := v.authorize(ctx, api.ActionControl, t); err != nil {
			if serr := v.authorize(ctx, api.ActionSpawn, t); serr != nil {
				return serr
			}
			return err
		}
		if policy.Start == "none" && v.p.Kind != api.PrincipalSystem {
			return api.Errorf(api.CodeRefused, "the group's policy forbids starting members")
		}
	} else if err := v.authorize(ctx, api.ActionSpawn, t); err != nil {
		return err
	}
	if spec.Record != nil && spec.Record.Path != "" && !record.Inside(v.s.cfg.Session.Record.Dir, spec.Record.Path) {
		if err := v.outsideAllowed(); err != nil {
			return err
		}
		t.Path = spec.Record.Path
		if err := v.authorize(ctx, api.ActionRecordFile, t); err != nil {
			return err
		}
	}
	return nil
}

// outsideAllowed refuses a recording path outside the recording directory unless the manager allows such paths
// (session.RecordConfig.AllowOutsideDir) and the client is the host itself, a user the host identified (whose
// authorizer then decides record.file), or a same-user peer on the local socket: network and token clients record
// only inside the directory, whatever their tokens grant. The record.file action is checked after it.
func (v *view) outsideAllowed() error {
	if !v.s.cfg.Session.Record.AllowOutsideDir {
		return api.Errorf(api.CodeForbidden, "this server writes recordings only inside its recording directory")
	}
	if k := v.p.Kind; k != api.PrincipalSystem && k != api.PrincipalLocal && k != api.PrincipalHost {
		return api.Errorf(api.CodeForbidden, "network and token clients record only inside the server's recording directory")
	}
	return nil
}

// listedMember reports whether the spec starts a member a declared group lists, with exactly its program.
func (s *Service) listedMember(spec api.Spec) (bool, api.GroupPolicy) {
	if spec.Group == "" {
		return false, api.GroupPolicy{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[spec.Group]
	if g == nil || !g.declared {
		return false, api.GroupPolicy{}
	}
	for _, m := range g.spec.Members {
		if m.Member == spec.Member && sameProgram(m.Program, spec.Program) {
			return true, g.spec.Policy
		}
	}
	return false, api.GroupPolicy{}
}

func sameProgram(a, b api.Program) bool {
	return slices.Equal(a.Argv, b.Argv) && slices.Equal(a.Env, b.Env) && a.InheritEnv == b.InheritEnv && a.Dir == b.Dir
}

// startSession registers and starts a session with the spec's IfExists policy and returns its ID and whether it
// created one. v is the view that asks; replacing a running session needs its stop and remove actions.
func (s *Service) startSession(ctx context.Context, v *view, spec api.Spec) (api.ID, bool, error) {
	name := spec.Name
	if spec.Group != "" {
		name = api.MemberName(spec.Group, spec.Member)
	}
	if err := s.checkBudget(ctx); err != nil {
		return "", false, err
	}
	s.refreshNamed(ctx, name)
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return "", false, errStopping()
	}
	grp := s.groups[spec.Group]
	if spec.Group != "" && grp != nil && grp.deleting {
		s.mu.Unlock()
		return "", false, api.Errorf(api.CodeBusy, "group %q is being deleted", spec.Group)
	}
	// While a declaration reconciles a group (and may lock it), only the reconcile itself starts members, so no
	// look-alike member slips in before the lock.
	if g := s.groups[spec.Group]; spec.Group != "" && g != nil && g.updating && v.p.Kind != api.PrincipalSystem {
		s.mu.Unlock()
		return "", false, api.Errorf(api.CodeBusy, "group %q is being updated", spec.Group)
	}
	var replace *entry
	if name != "" {
		if s.reserved[name] {
			s.mu.Unlock()
			if spec.IfExists == api.IfExistsSuffix {
				return s.startSuffixed(ctx, v, spec)
			}
			return "", false, api.Errorf(api.CodeBusy, "a session named %q is starting", name)
		}
		if cur := s.runningNamedLocked(name); cur != nil {
			switch spec.IfExists {
			case api.IfExistsKeep:
				s.mu.Unlock()
				// The session kept is handed out only to who may see it, so a lock hides it here as elsewhere.
				if err := v.authorize(ctx, api.ActionStatus, api.Target{Session: cur.id, Group: cur.group}); err != nil {
					return "", false, err
				}
				return cur.id, false, nil
			case api.IfExistsReplace:
				replace = cur
			case api.IfExistsSuffix:
				s.mu.Unlock()
				return s.startSuffixed(ctx, v, spec)
			default:
				s.mu.Unlock()
				return "", false, api.Errorf(api.CodeExists, "a running session is named %q", name)
			}
		}
	}
	if replace == nil {
		if err := s.checkCountsLocked(spec.Transport); err != nil {
			s.mu.Unlock()
			return "", false, err
		}
	}
	number := 1
	for hasKey(s.numbers, number) {
		number++
	}
	s.numbers[number] = ""
	if name != "" {
		s.reserved[name] = true
	}
	s.mu.Unlock()

	unreserve := func() {
		s.mu.Lock()
		if s.numbers[number] == "" {
			delete(s.numbers, number)
		}
		delete(s.reserved, name)
		s.mu.Unlock()
	}
	if replace != nil {
		t := api.Target{Session: replace.id, Group: replace.group}
		err := v.authorize(ctx, api.ActionStop, t)
		if err == nil {
			err = v.authorize(ctx, api.ActionRemove, t)
		}
		if err == nil {
			err = s.replace(ctx, replace)
		}
		if err != nil {
			unreserve()
			return "", false, err
		}
		s.mu.Lock()
		err = s.checkCountsLocked(spec.Transport)
		s.mu.Unlock()
		if err != nil {
			unreserve()
			return "", false, err
		}
	}
	e, err := s.launch(ctx, spec, number, grp)
	if err != nil {
		unreserve()
		return "", false, err
	}
	s.mu.Lock()
	delete(s.reserved, name)
	var yielded []*entry
	if s.entries[e.id] == e {
		yielded = s.yieldNameLocked(name, e)
	}
	s.mu.Unlock()
	s.keepYielded(ctx, yielded)
	return e.id, true, nil
}

func hasKey[K comparable, V any](m map[K]V, k K) bool { _, ok := m[k]; return ok }

// startSuffixed starts the spec under the first free name of the form NAME-2, NAME-3, ... (for a group member, its
// member name takes the suffix).
func (s *Service) startSuffixed(ctx context.Context, v *view, spec api.Spec) (api.ID, bool, error) {
	base := spec.Name
	if spec.Group != "" {
		base = spec.Member
	}
	for n := 2; n < 10000; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if len(cand) > api.MaxNameBytes {
			break
		}
		try := spec
		try.IfExists = api.IfExistsFail
		if spec.Group != "" {
			try.Member = cand
		} else {
			try.Name = cand
		}
		id, created, err := s.startSession(ctx, v, try)
		if api.AsError(err) != nil && (api.AsError(err).Code == api.CodeExists || api.AsError(err).Code == api.CodeBusy) {
			continue
		}
		return id, created, err
	}
	return "", false, api.Errorf(api.CodeExists, "no free name with a suffix for %q", base)
}

// refreshNamed reads the status of the sessions with the name that the registry still takes for running, so a check
// for a running session right after one stopped or ended does not go by the registry's older copy, which the events
// pump updates only later.
func (s *Service) refreshNamed(ctx context.Context, name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	var stale []*entry
	for _, e := range s.entries {
		if e.name == name && e.running() {
			stale = append(stale, e)
		}
	}
	s.mu.Unlock()
	for _, e := range stale {
		// Bounded like the pump's status calls, so a hung holder holds up the start no longer than it would the events.
		rctx, cancel := context.WithTimeout(ctx, pumpStatusTimeout)
		_, _ = s.refresh(rctx, e)
		cancel()
	}
}

// yieldNameLocked takes the name from the ended sessions other than keep that hold it, so names stay unique: a
// session that takes the name of an ended one leaves that one unnamed, with its number, screen, and history. The
// manager's wrapper hides the name at once (boxSession.yielded); keepYielded, called with the sessions it returns
// once s.mu is released, makes the change outlast the manager.
func (s *Service) yieldNameLocked(name string, keep *entry) []*entry {
	if name == "" {
		return nil
	}
	var out []*entry
	for _, e := range s.entries {
		if e == keep || e.name != name || e.running() {
			continue
		}
		if b, ok := e.sess.(*boxSession); ok {
			b.yielded.Store(true)
		}
		e.name = ""
		s.hub.co.Mark(e.id, api.SectionTop)
		out = append(out, e)
	}
	return out
}

// keepYielded makes names that ended sessions gave up stay given up after a manager restart: the backend forgets the
// name where it can (a group member keeps GROUP/MEMBER, which only the manager hides), and a kept session is saved
// again without it. Failures are logged; a later manager settles names again (uniqueNamesLocked).
func (s *Service) keepYielded(ctx context.Context, es []*entry) {
	for _, e := range es {
		if e.group == "" {
			// The backend's own Patch, so the wrapper keeps hiding the name should this fail.
			pctx, cancel := context.WithTimeout(ctx, pumpStatusTimeout)
			if _, err := backendOf(e.sess).Patch(pctx, api.SessionPatch{Name: api.Some("")}); err != nil {
				s.log.Debug("a backend kept the name its session gave up", "session", e.id, "err", err)
			}
			cancel()
		}
		s.mu.Lock()
		save := s.cfg.Persister != nil && e.persisted && s.entries[e.id] == e && !e.running()
		s.mu.Unlock()
		if save {
			sctx, cancel := context.WithTimeout(ctx, pumpStatusTimeout)
			in, err := e.sess.Status(sctx)
			cancel()
			if err == nil {
				// As the pump saves: bounded by the store, and dropped again when the session left meanwhile.
				s.hub.persist(context.WithoutCancel(ctx), e, s.withLock(in))
			}
		}
	}
}

// uniqueNamesLocked makes names unique among the sessions an earlier manager left, adopted and restored, whose
// holders and kept files may still know names they gave up: of the sessions with one name, a running one keeps it,
// else the one that ended last. It returns the sessions that gave a name up, for keepYielded.
func (s *Service) uniqueNamesLocked() []*entry {
	keep := map[string]*entry{}
	for _, e := range s.orderedLocked() {
		if e.name == "" {
			continue
		}
		k := keep[e.name]
		if k == nil || !k.running() && (e.running() || !e.ended.Before(k.ended)) {
			keep[e.name] = e
		}
	}
	var out []*entry
	for name, k := range keep {
		out = append(out, s.yieldNameLocked(name, k)...)
	}
	return out
}

// runningNamedLocked returns the running session with the name, or nil.
func (s *Service) runningNamedLocked(name string) *entry {
	for _, e := range s.entries {
		if e.name == name && e.running() {
			return e
		}
	}
	return nil
}

// checkCountsLocked fails when one more running session (of the transport) would exceed a limit.
func (s *Service) checkCountsLocked(t api.Transport) error {
	if s.cfg.MaxSessions <= 0 && s.cfg.MaxBridges <= 0 {
		return nil
	}
	sessions, bridges := 0, 0
	for _, e := range s.entries {
		if e.running() {
			sessions++
			if e.transport == api.TransportBridge {
				bridges++
			}
		}
	}
	for _, id := range s.numbers {
		if id == "" {
			sessions++ // a start in progress
		}
	}
	if s.cfg.MaxSessions > 0 && sessions >= s.cfg.MaxSessions {
		return api.Errorf(api.CodeSessionLimit, "the server runs its maximum of %d sessions", s.cfg.MaxSessions)
	}
	if t == api.TransportBridge && s.cfg.MaxBridges > 0 && bridges >= s.cfg.MaxBridges {
		return api.Errorf(api.CodeBridgeLimit, "the server runs its maximum of %d bridges", s.cfg.MaxBridges)
	}
	return nil
}

// finalUpdate sends events streams the session's process section before the session goes, so they see how it
// ended: the gone that follows drops the changes still waiting to be coalesced.
func (s *Service) finalUpdate(ctx context.Context, e *entry) {
	in, err := e.sess.Status(ctx)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.entries[e.id] == e {
		s.updateLocked(e, in)
		s.hub.upsertLocked(e, []api.Section{api.SectionProcess}, in)
	}
	s.mu.Unlock()
}

// endForRemoval stops a running session for a forced removal and sends its final process section; a session that
// already ended only gets the final section. A running session without force is left for Remove to refuse.
func (s *Service) endForRemoval(ctx context.Context, e *entry, force bool) error {
	s.mu.Lock()
	running := e.running()
	s.mu.Unlock()
	if running && !force {
		return nil
	}
	if running {
		if err := e.sess.Stop(ctx, api.StopOptions{}); err != nil && !isNoSession(err) {
			return err
		}
	}
	s.finalUpdate(ctx, e)
	return nil
}

// replace stops a running session for a start with IfExistsReplace and removes it.
func (s *Service) replace(ctx context.Context, e *entry) error {
	if err := e.sess.StopWith(ctx, api.StopOptions{}, api.EndedByReplace); err != nil {
		return err
	}
	s.finalUpdate(ctx, e)
	if err := e.sess.Remove(ctx, api.RemoveOptions{Force: true}); err != nil && !isNoSession(err) {
		return err
	}
	s.forgetNow(ctx, e, api.GoneRemoved)
	return nil
}

func isNoSession(err error) bool {
	e := api.AsError(err)
	return e != nil && e.Code == api.CodeNoSession
}

// selfVar is the environment variable that carries a session's self credential.
func (s *Service) selfVar() string {
	p := s.cfg.Session.Env.Prefix
	if p == "" {
		p = session.DefaultEnvPrefix
	}
	return p + "SELF"
}

// launch starts the session in the backend under the reserved number and registers it.
// grp is the group record the start's checks saw (nil: none); a start into a group that a DELETE removed meanwhile
// does not register, so the group neither comes back nor gets a member that runs without the group's lock.
func (s *Service) launch(ctx context.Context, spec api.Spec, number int, grp *group) (*entry, error) {
	id, err := api.NewID(api.KindSession, nil)
	if err != nil {
		return nil, err
	}
	var self string
	if len(spec.Policy.SelfMeta) > 0 {
		if m, ok := s.backend.(selfMinter); ok {
			self = m.SelfCredential(id)
		}
		if self == "" {
			if self, err = api.NewToken(nil); err != nil {
				return nil, err
			}
		}
		if spec.Transport != api.TransportBridge {
			spec.Program.Env = append(slices.Clone(spec.Program.Env), s.selfVar()+"="+self)
		}
	}
	cfg := s.sessionTemplate()
	cfg.Spec = spec
	cfg.ID = id
	cfg.Number = number
	cfg.Created = s.clock.Now()
	if err := s.lockNew(id, spec); err != nil {
		return nil, err
	}
	// The manager keeps the lock; secrets never travel to the backend. A backend that keeps its own copy gets the
	// hashes at the start, so the session is locked from its first byte.
	cfg.Spec.Lock = nil
	var backendSess BackendSession
	if ls, ok := s.backend.(lockedStarter); ok {
		backendSess, err = ls.StartLocked(ctx, cfg, s.lockFor(api.Target{Session: id, Group: spec.Group}))
	} else {
		backendSess, err = s.backend.Start(ctx, cfg)
	}
	if err != nil {
		s.dropSessionLock(id)
		return nil, err
	}
	sess := s.boxed(id, backendSess)
	if err := s.pushLock(ctx, sess, api.Target{Session: id, Group: spec.Group}, false); err != nil {
		discard(sess)
		s.dropSessionLock(id)
		return nil, err
	}
	in, err := sess.Status(ctx)
	if err != nil {
		discard(sess)
		s.dropSessionLock(id)
		return nil, err
	}
	e := &entry{
		id: id, number: number, created: cfg.Created, transport: in.Process.Transport, group: spec.Group,
		member: spec.Member, sess: sess, self: self, selfMeta: slices.Clone(spec.Policy.SelfMeta), leased: spec.Lease,
	}
	s.updateLocked(e, in)
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		discard(sess)
		s.dropSessionLock(id)
		return nil, errStopping()
	}
	if cur := s.groups[spec.Group]; spec.Group != "" && (grp != nil && (grp.deleting || grp.deleted) || cur != nil && cur.deleting) {
		s.mu.Unlock()
		discard(sess)
		s.dropSessionLock(id)
		return nil, api.Errorf(api.CodeBusy, "group %q was deleted while the session started", spec.Group)
	}
	s.entries[id] = e
	s.numbers[number] = id
	if spec.Group != "" {
		s.joinGroupLocked(spec.Group, cfg.Created)
	}
	s.hub.upsertLocked(e, api.Sections(), in)
	// Changes between the status above and the registration were dropped by the pump; look again.
	s.hub.co.Mark(id, api.Sections()...)
	s.mu.Unlock()
	// A group lock that changed between the push above and the registration reached only the registered members.
	if err := s.pushLock(ctx, sess, api.Target{Session: id, Group: spec.Group}, true); err != nil {
		s.log.Error("handing a new session its lock failed", "session", id, "err", err)
	}
	return e, nil
}

// sessionTemplate is the session configuration every session starts from: the host's defaults with the manager's
// hooks.
func (s *Service) sessionTemplate() session.Config {
	cfg := s.cfg.Session
	cfg.Logger = s.log
	cfg.Clock = s.clock
	cfg.Limits = s.limits
	cfg.MaxAttach = s.cfg.MaxSessionViewers
	cfg.Admit = s.adm.admit
	cfg.Sink = s.hub.sink
	return cfg
}

// discard ends a session whose start failed after the backend started it, so it does not come back later (a holder
// would otherwise keep it running for the next manager).
func discard(sess BackendSession) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sess.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		_ = sess.Close()
	}
}

// checkBudget refuses a start once the manager and its sessions use the memory budget up, after asking the backend
// to give unused memory back.
func (s *Service) checkBudget(ctx context.Context) error {
	b := s.cfg.MemoryBudget
	if b <= 0 {
		return nil
	}
	used := s.memoryUsed()
	if used < b {
		return nil
	}
	if c, ok := s.backend.(compactor); ok && s.mayCompact() {
		ctx, cancel := context.WithTimeout(ctx, compactTimeout)
		used = processMemory() + c.Compact(ctx)
		cancel()
		if used < b {
			s.log.Info("compacting the sessions kept the memory budget", "used", used, "budget", b)
			return nil
		}
	}
	return api.Errorf(api.CodeLimit, "the server's memory budget of %d bytes is used up (%d bytes used)", b, used)
}

const (
	// compactEvery is how often refused starts may ask the backend to compact; compacting rebuilds every session's
	// terminal engine, so a client retrying a refused start must not make the server do it again and again.
	compactEvery = 30 * time.Second
	// compactTimeout bounds one compaction.
	compactTimeout = 10 * time.Second
)

// mayCompact reports whether a start may compact the sessions now, and claims the turn when it may.
func (s *Service) mayCompact() bool {
	now := s.clock.Now()
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	if !s.compacted.IsZero() && now.Sub(s.compacted) < compactEvery {
		return false
	}
	s.compacted = now
	return true
}

// lockFor returns the lock that decides access to t (its group's or its own), or nil when t is open.
func (s *Service) lockFor(t api.Target) *access.Lock {
	obj, ok := s.acc.store.LockOf(t)
	if !ok {
		return nil
	}
	l, ok := s.acc.store.Get(obj)
	if !ok {
		return nil
	}
	return &l
}

// lockedStarter is implemented by backends whose sessions keep their own lock (holders): they take the lock at the
// start, so no stream reaches the session before it is locked. A nil lock starts an open session.
type lockedStarter interface {
	StartLocked(ctx context.Context, cfg session.Config, lock *access.Lock) (BackendSession, error)
}
