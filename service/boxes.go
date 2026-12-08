package service

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// Boxes (feature over) are sessions started with Spec.Over, which drawn views show over another session. The manager
// keeps the relation in both directions and reports it in each session's over section:
//
//   - A session has at most api.MaxBoxes boxes over it, running or starting; a box is never shown over a box or over
//     a session that has ended.
//   - A box is shown once a viewer or writer attaches to it (previews do not count), and held once a client holds
//     its writer role.
//   - A box with Unseen stops (ended_by unseen) when that time passes before it was held, or shown for grab never.
//   - A box stops (ended_by under) when the session underneath ends.
//   - The batch guard Require.NoBoxes refuses input while a box is over the session or starting.
//
// A manager that adopts sessions after a restart reads the relation back (see boxkeep.go).

// boxes is the box relation of a manager. Its lock is never held while the registry lock is taken.
type boxes struct {
	mu       sync.Mutex
	over     map[api.ID][]api.ID // session underneath: its boxes, oldest first
	starting map[api.ID]int      // session underneath: boxes reserved but not yet registered
	box      map[api.ID]*boxState
	// ended keeps the over section of boxes whose program ended, until they leave the registry: what started a box
	// reads from it whether the box was shown and held.
	ended  map[api.ID]api.Box
	assist boxWaits // assistant input waiting for the boxes over a session to go

	gateMu sync.Mutex // orders what sessions are told about their boxes (syncGate)
	saveMu sync.Mutex // orders the writes of the kept relation
	file   string     // where the relation is kept for a restart; empty when sessions do not outlive the manager
}

type boxState struct {
	under api.ID
	spec  api.OverSpec
	shown bool
	held  bool
	timer stream.Timer
	// unseen is when the unseen time runs out; zero without one.
	unseen time.Time
}

// info is the box's part of its over section.
func (st *boxState) info() api.Box {
	grab := st.spec.Grab
	if grab == "" {
		grab = api.GrabPause
	}
	backdrop := st.spec.Backdrop
	if backdrop == "" && grab != api.GrabNever {
		backdrop = api.BackdropFrozen
	}
	return api.Box{Session: st.under, Title: st.spec.Title, Backdrop: backdrop, Grab: grab, Shown: st.shown,
		Held: st.held}
}

// seenEnough reports whether the box was seen as Unseen asks: held, or shown for grab never.
func (st *boxState) seenEnough() bool {
	return st.held || st.spec.Grab == api.GrabNever && st.shown
}

func (b *boxes) init() {
	if b.box == nil {
		b.over, b.starting, b.box = map[api.ID][]api.ID{}, map[api.ID]int{}, map[api.ID]*boxState{}
		b.ended = map[api.ID]api.Box{}
	}
}

// reserveBox checks that a box may start over the session spec.Over names, and holds a place for it. The returned
// function gives the place back; registerBox takes it over.
func (s *Service) reserveBox(ctx context.Context, v *view, o *api.OverSpec) (api.ID, func(), error) {
	under, err := v.Resolve(ctx, o.Session)
	if err != nil {
		return "", nil, err
	}
	e := s.lookup(under)
	if e == nil {
		return "", nil, v.missing(noSession(o.Session))
	}
	if err := v.authorize(ctx, api.ActionRead, api.Target{Session: e.id, Group: e.group}); err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	running := e.running()
	s.mu.Unlock()
	if !running {
		return "", nil, api.Errorf(api.CodeEnded, "session %s has ended, so no box is shown over it", under)
	}
	b := &s.boxes
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	if _, isBox := b.box[under]; isBox {
		return "", nil, api.Invalid("over.session", "session %s is a box, and no box is shown over a box", under)
	}
	if len(b.over[under])+b.starting[under] >= api.MaxBoxes {
		return "", nil, api.Errorf(api.CodeLimit, "session %s has its maximum of %d boxes", under, api.MaxBoxes)
	}
	b.starting[under]++
	var once sync.Once
	return under, func() {
		once.Do(func() {
			b.mu.Lock()
			b.unreserveLocked(under)
			b.mu.Unlock()
			s.hub.co.Mark(under, api.SectionOver)
			go s.syncGate(context.Background(), under)
		})
	}, nil
}

func (b *boxes) unreserveLocked(under api.ID) {
	b.assist.wakeLocked()
	if b.starting[under] <= 1 {
		delete(b.starting, under)
	} else {
		b.starting[under]--
	}
}

// registerBox records a box that started in the place reserveBox held, and arms its unseen time. When the session
// underneath ended meanwhile, the box is stopped at once.
func (s *Service) registerBox(box, under api.ID, o api.OverSpec) {
	b := &s.boxes
	b.mu.Lock()
	b.init()
	b.unreserveLocked(under)
	st := &boxState{under: under, spec: o}
	b.box[box] = st
	b.over[under] = append(b.over[under], box)
	if o.Unseen > 0 {
		st.unseen = s.clock.Now().Add(o.Unseen.Std())
		st.timer = s.clock.AfterFunc(o.Unseen.Std(), func() { s.unseenPassed(box) })
	}
	b.mu.Unlock()
	s.keepBoxes()
	s.hub.co.Mark(under, api.SectionOver)
	s.hub.co.Mark(box, api.SectionOver)
	// Either end may have been seen to end before the relation existed.
	s.mu.Lock()
	ue, be := s.entries[under], s.entries[box]
	underRunning, boxRunning := ue != nil && ue.running(), be != nil && be.running()
	s.mu.Unlock()
	switch {
	case be != nil && !boxRunning:
		// The box ended before the relation existed: it keeps its over section, and leaves the session underneath.
		b.mu.Lock()
		if st := b.box[box]; st != nil {
			b.ended[box] = st.info()
			b.dropBoxLocked(box, st)
		}
		b.mu.Unlock()
		s.hub.co.Mark(under, api.SectionOver)
		s.keepBoxes()
		go s.syncGate(context.Background(), under)
	case !boxRunning:
		s.sessionForgotten(box)
	case !underRunning:
		s.stopBox(box, api.EndedByUnder)
	}
}

// unseenPassed stops a box whose unseen time ran out before it was seen enough: held, or shown with grab never.
func (s *Service) unseenPassed(box api.ID) {
	b := &s.boxes
	b.mu.Lock()
	st := b.box[box]
	seen := st == nil || st.seenEnough()
	b.mu.Unlock()
	if !seen {
		s.stopBox(box, api.EndedByUnseen)
	}
}

// stopBox stops a box for one of the manager's reasons, in the background, since a stop waits for the program.
func (s *Service) stopBox(box api.ID, why api.EndedBy) {
	s.stopEntry(s.lookup(box), why)
}

// stopBoxLocked is stopBox with the registry lock held.
func (s *Service) stopBoxLocked(box api.ID, why api.EndedBy) {
	s.stopEntry(s.entries[box], why)
}

func (s *Service) stopEntry(e *entry, why api.EndedBy) {
	if e == nil {
		return
	}
	box := e.id
	go func() {
		if err := e.sess.StopWith(context.Background(), api.StopOptions{}, why); err != nil && !isNoSession(err) {
			s.log.Warn("stopping a box failed", "session", box, "reason", why, "err", err)
		}
	}()
}

// sessionEnded is called with the registry lock held when a session's program is seen to have ended: its boxes stop,
// and a box leaves the session underneath.
func (s *Service) sessionEndedLocked(id api.ID) {
	b := &s.boxes
	b.mu.Lock()
	over := slices.Clone(b.over[id])
	st := b.box[id]
	var under api.ID
	if st != nil {
		under = st.under
		b.ended[id] = st.info()
		b.dropBoxLocked(id, st)
	}
	b.mu.Unlock()
	if under != "" {
		s.hub.co.Mark(under, api.SectionOver)
		s.keepBoxes()
		go s.syncGate(context.Background(), under)
	}
	for _, box := range over {
		s.stopBoxLocked(box, api.EndedByUnder)
	}
}

// sessionForgotten drops what the relation knows of a session that left the registry. A session removed while it
// ran (force remove, a group deleted) may never have been seen to end, so its boxes stop here too.
func (s *Service) sessionForgotten(id api.ID) {
	b := &s.boxes
	b.mu.Lock()
	var under api.ID
	if st := b.box[id]; st != nil {
		under = st.under
		b.dropBoxLocked(id, st)
	}
	over := b.over[id]
	delete(b.over, id)
	delete(b.ended, id)
	b.mu.Unlock()
	if under != "" {
		s.hub.co.Mark(under, api.SectionOver)
		s.keepBoxes()
		go s.syncGate(context.Background(), under)
	}
	for _, box := range over {
		s.stopBox(box, api.EndedByUnder)
	}
}

func (b *boxes) dropBoxLocked(id api.ID, st *boxState) {
	b.assist.wakeLocked()
	if st.timer != nil {
		st.timer.Stop()
	}
	delete(b.box, id)
	list := slices.DeleteFunc(slices.Clone(b.over[st.under]), func(x api.ID) bool { return x == id })
	if len(list) == 0 {
		delete(b.over, st.under)
	} else {
		b.over[st.under] = list
	}
}

// overlay fills the over section of a session object from the relation.
func (b *boxes) overlay(id api.ID, in *api.SessionInfo) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var o api.OverInfo
	if st := b.box[id]; st != nil {
		u := st.info()
		o.Under = &u
	} else if u, ok := b.ended[id]; ok {
		o.Under = &u
	}
	if list := b.over[id]; len(list) > 0 {
		o.Boxes = slices.Clone(list)
	}
	in.Over = &o
}

// isBox reports whether the session is a box.
func (b *boxes) isBox(id api.ID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.box[id] != nil
}

// underOf returns the session the box is or was shown over (a box whose program ended, until it leaves the
// registry), or "" when the session is no box.
func (b *boxes) underOf(id api.ID) api.ID {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.box[id]; st != nil {
		return st.under
	}
	return b.ended[id].Session
}

// busy reports whether a box is over the session or starting over it.
func (b *boxes) busy(id api.ID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.over[id]) > 0 || b.starting[id] > 0
}

// seen records that a box was shown, or held; it reports whether that changed anything.
func (b *boxes) seen(id api.ID, held bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.box[id]
	if st == nil || st.shown && (st.held || !held) {
		return false
	}
	st.shown = true
	if held {
		st.held = true
	}
	return true
}

// boxGate is implemented by backend sessions that check RequireNoBoxes themselves, at once with taking the writer
// role: in-process sessions and holders that know the boxes call.
type boxGate interface {
	SetBoxed(ctx context.Context, boxed bool) error
}

// syncGate tells the session whether a box is shown over it or starting over it. Calls are serialized and each
// reads the relation when it runs, so the last one a session gets is the current state; a call that fails or times
// out is tried once more a moment later, so a session that missed a change, or got it late, learns the current
// state. A session that cannot be told (a holder from before the call) is left to the manager's own check before
// an attach or acquire.
func (s *Service) syncGate(ctx context.Context, id api.ID) { s.syncGateTry(ctx, id, true) }

func (s *Service) syncGateTry(ctx context.Context, id api.ID, retry bool) {
	e := s.lookup(id)
	if e == nil {
		return
	}
	g, ok := backendOf(e.sess).(boxGate)
	if !ok {
		return
	}
	b := &s.boxes
	b.gateMu.Lock()
	// The lock is shared by all sessions: one that does not answer must not hold up the others for long.
	cctx, cancel := context.WithTimeout(ctx, gateTimeout)
	err := g.SetBoxed(cctx, b.busy(id))
	cancel()
	b.gateMu.Unlock()
	if err != nil && !isNoSession(err) {
		s.log.Debug("telling a session about its boxes failed", "session", id, "err", err)
		if retry {
			s.clock.AfterFunc(gateRetry, func() { s.syncGateTry(context.Background(), id, false) })
		}
	}
}

// gateTimeout bounds telling one session about its boxes; gateRetry is when a failed call is tried again.
const (
	gateTimeout = 5 * time.Second
	gateRetry   = time.Second
)

// noBoxes is the manager's own RequireNoBoxes check, for sessions that do not check it themselves.
func (b *boxSession) noBoxes() error { return b.s.boxes.noBoxes(b.id) }

// noBoxes fails with guard no_boxes while a box is shown over the session or starting over it.
func (b *boxes) noBoxes(id api.ID) error {
	if b.busy(id) {
		e := api.Errorf(api.CodeGuard, "a box is shown over session %s", id)
		e.Guard = "no_boxes"
		return e
	}
	return nil
}

// boxSession is a backend session as the manager hands it out: its session objects carry the over section, its
// attaches report when a box is shown or held, and its input honors Require.NoBoxes.
type boxSession struct {
	BackendSession
	s      *Service
	id     api.ID
	keepMu sync.Mutex // serializes pushLock
	// yielded hides the name of an ended session that gave it up to a newer session (Service.yieldNameLocked), until
	// a rename names it again.
	yielded atomic.Bool
}

// boxed wraps a backend session for the box relation.
func (s *Service) boxed(id api.ID, sess BackendSession) BackendSession {
	return &boxSession{BackendSession: sess, s: s, id: id}
}

// backendOf returns the backend's own session behind the manager's wrapper, for code that needs one of its optional
// interfaces (LockKeeper, Revoker).
func backendOf(s BackendSession) BackendSession {
	if b, ok := s.(*boxSession); ok {
		return b.BackendSession
	}
	return s
}

func (b *boxSession) info(in api.SessionInfo, err error) (api.SessionInfo, error) {
	if err == nil {
		b.s.boxes.overlay(b.id, &in)
		b.s.boxes.overlayWaits(b.id, &in)
		if b.yielded.Load() {
			in.Name = ""
		}
	}
	return in, err
}

func (b *boxSession) Status(ctx context.Context) (api.SessionInfo, error) {
	return b.info(b.BackendSession.Status(ctx))
}

func (b *boxSession) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	in, err := b.BackendSession.Patch(ctx, p)
	if err == nil && p.Name.Set {
		b.yielded.Store(false)
	}
	return b.info(in, err)
}

func (b *boxSession) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	return b.info(b.BackendSession.Ack(ctx, a))
}

func (b *boxSession) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	in, err := b.BackendSession.Respawn(ctx, o)
	if err == nil {
		// A box that runs again is a plain session: its relation ended with its program.
		b.s.boxes.mu.Lock()
		_, was := b.s.boxes.ended[b.id]
		delete(b.s.boxes.ended, b.id)
		b.s.boxes.mu.Unlock()
		if was {
			b.s.hub.co.Mark(b.id, api.SectionOver)
		}
	}
	return b.info(in, err)
}

func (b *boxSession) Input(ctx context.Context, batch api.Batch) (api.InputResult, error) {
	if batch.Require.NoBoxes {
		if b.s.boxes.busy(b.id) {
			e := api.Errorf(api.CodeGuard, "a box is shown over session %s", b.id)
			e.Guard = "no_boxes"
			return api.InputResult{}, e
		}
		batch.Require.NoBoxes = false
	}
	if batch.Assistant {
		if err := b.awaitNoBoxes(ctx); err != nil {
			return api.InputResult{}, err
		}
	}
	return b.BackendSession.Input(ctx, batch)
}

func (b *boxSession) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	if o.RequireNoBoxes && o.Role == api.RoleWriter {
		if err := b.noBoxes(); err != nil {
			return nil, err
		}
	}
	att, err := b.BackendSession.Attach(ctx, o)
	if err != nil {
		return nil, err
	}
	if b.yielded.Load() {
		att = namelessAttachment{att}
	}
	if !b.s.boxes.isBox(b.id) {
		return att, nil // unwrapped, so a relay still finds what it hands over (stream.Upstreamer)
	}
	if o.Role != api.RolePreview {
		b.seen(o.Role == api.RoleWriter)
	}
	// A box's attaches are served decoded rather than relayed: the manager watches them for the writer role.
	return &boxAttachment{Attachment: att, b: b}, nil
}

// namelessAttachment is an attach stream of a session that gave its name up while its backend still knows it (a
// group member's GROUP/MEMBER): its ready frame shows the session unnamed, as the session object does. A respawn
// frame needs nothing, since a member that runs again takes its name back.
type namelessAttachment struct{ wisp.Attachment }

func (a namelessAttachment) Ready() api.Ready {
	r := a.Attachment.Ready()
	if r.Session != nil {
		in := *r.Session
		in.Name = ""
		r.Session = &in
	}
	return r
}

// Upstream hands the inner stream's upstream connection to a relay; the relay sends Ready first.
func (a namelessAttachment) Upstream() (stream.Conn, func(context.Context, api.Frame) error, bool) {
	u, ok := a.Attachment.(stream.Upstreamer)
	if !ok {
		return nil, nil, false
	}
	return u.Upstream()
}

func (b *boxSession) seen(held bool) {
	if b.s.boxes.seen(b.id, held) {
		b.s.hub.co.Mark(b.id, api.SectionOver)
		b.s.keepBoxes()
	}
}

// boxAttachment reports a box held when its client becomes the writer, however it asked.
type boxAttachment struct {
	wisp.Attachment
	b *boxSession
}

func (a *boxAttachment) Ready() api.Ready {
	r := a.Attachment.Ready()
	if r.Session != nil {
		in := *r.Session
		a.b.s.boxes.overlay(a.b.id, &in)
		r.Session = &in
	}
	return r
}

func (a *boxAttachment) Recv(ctx context.Context) (api.Frame, error) {
	f, err := a.Attachment.Recv(ctx)
	if w, ok := f.(api.Writer); ok && err == nil && w.Change == api.WriterAcquired {
		a.b.seen(true)
	}
	return f, err
}

// Upstream hands the inner stream's upstream connection to a relay.
func (a *boxAttachment) Upstream() (stream.Conn, func(context.Context, api.Frame) error, bool) {
	u, ok := a.Attachment.(stream.Upstreamer)
	if !ok {
		return nil, nil, false
	}
	return u.Upstream()
}

// RelayObserve reports the box held when a relay of the stream delivers a writer acquisition, as Recv does.
func (a *boxAttachment) RelayObserve(f api.Frame) {
	if w, ok := f.(api.Writer); ok && w.Change == api.WriterAcquired {
		a.b.seen(true)
	}
}

func (a *boxAttachment) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	w, err := a.Attachment.Acquire(ctx, o)
	if err == nil {
		a.b.seen(true)
	}
	return w, err
}

// startBox starts a box: it holds a place over the session underneath, starts the box like any session, and records
// the relation.
func (s *Service) startBox(ctx context.Context, v *view, spec api.Spec) (wisp.Session, bool, error) {
	under, unreserve, err := s.reserveBox(ctx, v, spec.Over)
	if err != nil {
		return nil, false, err
	}
	// The session underneath learns of the box before the box starts, so a writer that requires no boxes is refused
	// from here on, at once with taking the role.
	s.syncGate(ctx, under)
	// The backend runs a box like any session; only the manager knows the relation.
	inner := spec
	inner.Over = nil
	id, created, err := s.startSession(ctx, v, inner)
	if err != nil || !created {
		unreserve()
		if err != nil {
			return nil, false, err
		}
		return v.Session(id), false, nil
	}
	s.registerBox(id, under, *spec.Over)
	return v.Session(id), true, nil
}
