package service

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/stream"
)

// The events stream merges every session's events. State changes arrive from the sessions' sinks as changed
// sections; a coalescer releases each session's changes at most once per interval, and the pump reads the session's
// status and appends one upsert. Upserts, gones, and discrete events share one bounded ring, numbered by a sequence
// that, with the instance and manager epoch, forms the opaque cursor. Every events stream reads the ring at its own
// position, so a slow reader costs nothing; one that falls a full ring behind gets a resync and a fresh snapshot.

type eventKind int

const (
	eventUpsert eventKind = iota
	eventGone
	eventHappened
)

// hubEvent is one entry of the events ring.
type hubEvent struct {
	kind     eventKind
	id       api.ID
	sections []api.Section   // upsert
	info     api.SessionInfo // upsert: the full session object at the time
	reason   api.GoneReason  // gone
	group    string          // gone: the session's group
	lock     *access.Lock    // gone: the lock that decided access to the session when it went, nil when open
	happened api.Happened    // happened, without its cursor
	paused   bool            // upsert and happened: the session's assistants were paused, so assistants never see it
}

type hub struct {
	s      *Service
	ring   *stream.Ring[hubEvent]
	co     *stream.Coalescer[api.ID, api.Section]
	prefix string // instance and epoch, the stable part of every cursor

	closeOnce sync.Once
	closed    chan struct{}
}

func newHub(s *Service, size int, interval time.Duration) *hub {
	h := &hub{
		s: s, ring: stream.NewRing[hubEvent](size), co: stream.NewCoalescer[api.ID, api.Section](interval, s.clock),
		closed: make(chan struct{}),
	}
	h.setPrefix()
	return h
}

// setPrefix fixes the stable part of the cursors once the instance and epoch are known.
func (h *hub) setPrefix() { h.prefix = fmt.Sprintf("%s.%d", h.s.instance, h.s.epoch) }

func (h *hub) close() { h.closeOnce.Do(func() { close(h.closed) }) }

// sink is every session's session.Config.Sink. It runs on the session's goroutine, so it never takes the registry
// lock: a caller may hold that lock while it waits for the session.
func (h *hub) sink(e session.Event) {
	switch {
	case e.Removed:
	case e.Happened != nil:
		if e.Happened.Kind == api.EventRecording && e.Happened.Segment != nil {
			h.s.quota.add(*e.Happened.Segment)
		}
		ev := *e.Happened
		ev.Cursor = ""
		h.ring.Append(hubEvent{kind: eventHappened, id: e.ID, happened: ev, paused: h.s.paused.has(e.ID)})
	case len(e.Sections) > 0:
		h.co.Mark(e.ID, e.Sections...)
	}
}

// upsertLocked appends an upsert; the registry lock orders it against the session's gone.
func (h *hub) upsertLocked(e *entry, sections []api.Section, in api.SessionInfo) {
	in = h.s.withLock(in)
	paused := h.s.paused.has(e.id) || (in.Attention != nil && in.Attention.Assistant.Paused)
	h.ring.Append(hubEvent{kind: eventUpsert, id: e.id, sections: sections, info: in, paused: paused})
}

// goneLocked appends a gone and drops the session's pending changes.
// The group and lock let a resumed stream tell whether its principal could ever have seen the session.
func (h *hub) goneLocked(id api.ID, reason api.GoneReason, group string, lock *access.Lock) {
	h.co.Forget(id)
	h.ring.Append(hubEvent{kind: eventGone, id: id, reason: reason, group: group, lock: lock})
}

// pump turns coalesced changes into upserts until ctx ends, and hands sessions that ended to the persister.
func (h *hub) pump(ctx context.Context) {
	s := h.s
	for {
		changes, err := h.co.Wait(ctx)
		if err != nil {
			return
		}
		for _, c := range changes {
			e := s.lookup(c.Key)
			if e == nil {
				continue
			}
			in, err := h.status(ctx, e)
			if err != nil {
				continue
			}
			s.mu.Lock()
			if s.entries[e.id] != e {
				s.mu.Unlock()
				continue
			}
			s.updateLocked(e, in)
			h.upsertLocked(e, c.Sections, in)
			persist := s.cfg.Persister != nil && !e.running() && !e.persisted
			if persist {
				e.persisted = true
			}
			s.mu.Unlock()
			if persist {
				h.persist(ctx, e, s.withLock(in))
			}
		}
	}
}

// pumpStatusTimeout bounds the pump's status call on one session, so a backend that stopped answering (a hung
// holder) holds up the events of the other sessions for at most this long.
const pumpStatusTimeout = 5 * time.Second

// status asks the session for its object on behalf of the pump.
func (h *hub) status(parent context.Context, e *entry) (api.SessionInfo, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	t := h.s.clock.AfterFunc(pumpStatusTimeout, cancel)
	defer t.Stop()
	in, err := e.sess.Status(ctx)
	if err != nil && ctx.Err() != nil && parent.Err() == nil {
		h.s.log.Warn("a session did not report its status in time; its change is skipped", "session", e.id,
			"timeout", pumpStatusTimeout)
	}
	return in, err
}

func (h *hub) persist(ctx context.Context, e *entry, in api.SessionInfo) {
	s := h.s
	// The save finishes when the manager ends meanwhile; the store bounds how long it takes.
	if err := s.cfg.Persister.Ended(context.WithoutCancel(ctx), e.sess, in); err != nil {
		s.log.Warn("persisting an ended session failed", "session", e.id, "err", err)
	}
	// A removal or respawn while Ended ran found nothing to drop yet; drop what Ended wrote.
	s.mu.Lock()
	stale := s.entries[e.id] != e || e.running()
	renamed := !stale && e.name != in.Name // it gave its name up while Ended saved it with the name
	s.mu.Unlock()
	if stale {
		s.unpersist(e.id)
		return
	}
	if renamed {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pumpStatusTimeout)
		again, err := e.sess.Status(sctx)
		cancel()
		if err == nil && again.Name != in.Name {
			h.persist(ctx, e, s.withLock(again))
		}
	}
}

func (h *hub) cursor(seq uint64) string { return h.prefix + "." + strconv.FormatUint(seq, 10) }

// parseCursor returns the sequence of a cursor of this instance and epoch.
func (h *hub) parseCursor(c string) (uint64, bool) {
	rest, ok := strings.CutPrefix(c, h.prefix+".")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(rest, 10, 64)
	if err != nil || n > h.ring.Last() {
		return 0, false
	}
	return n, true
}

// open starts an events stream for the view.
func (h *hub) open(ctx context.Context, v *view, f api.EventFilter) (wisp.EventStream, error) {
	s := h.s
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errStopping()
	}
	s.events++
	s.mu.Unlock()
	es := &eventStream{h: h, v: v, f: f, shown: map[api.ID]bool{}, stubs: map[api.ID]string{},
		closing: make(chan struct{})}
	if len(f.Sessions) > 0 {
		es.ids = map[api.ID]bool{}
		for _, id := range f.Sessions {
			es.ids[id] = true
		}
	}
	if len(f.Sections) > 0 {
		es.secs = map[api.Section]bool{}
		for _, sec := range f.Sections {
			es.secs[sec] = true
		}
	}
	if len(f.Kinds) > 0 {
		es.kinds = map[api.EventKind]bool{}
		for _, k := range f.Kinds {
			es.kinds[k] = true
		}
	}
	if f.Since != "" {
		if seq, ok := h.parseCursor(f.Since); ok {
			if _, _, missed := h.ring.Read(seq, 1); missed == 0 {
				es.pos = seq
				es.fresh = map[api.ID]bool{}
				for _, e := range s.ordered() {
					if in, err := s.refresh(ctx, e); err == nil {
						if m := es.mode(ctx, e.id, in); m != hide {
							es.noteShown(e.id, m, in.Name)
						}
					}
				}
				es.pending = append(es.pending, api.Synced{Cursor: h.cursor(seq)})
				return es, nil
			}
		}
		es.pending = append(es.pending, api.Resync{})
	}
	es.snapshot(ctx)
	return es, nil
}

// eventStream is one events stream. Only its Recv goroutine touches its position and tables.
type eventStream struct {
	h     *hub
	v     *view
	f     api.EventFilter
	ids   map[api.ID]bool
	secs  map[api.Section]bool
	kinds map[api.EventKind]bool

	pending []api.Frame
	pos     uint64
	shown   map[api.ID]bool
	stubs   map[api.ID]string // the shown sessions the principal sees only as locked stubs, with the name shown
	// fresh is set on a resumed stream: the IDs that had an event since the cursor. What the client holds for the
	// others is unknown, so their first upsert is sent whole (or as gone) and their gone always passes.
	fresh map[api.ID]bool
	done  bool // the end frame was returned

	closing   chan struct{}
	closeOnce sync.Once
	release   sync.Once
}

// showMode says how a stream shows a session.
type showMode int

const (
	hide showMode = iota
	full          // the principal may see the session
	stub          // an ambient principal without the token of a locked session sees only that it exists, as in List
)

// mode reports how the stream shows the session: its filter must match what the principal may see.
func (es *eventStream) mode(ctx context.Context, id api.ID, in api.SessionInfo) showMode {
	if es.ids != nil && !es.ids[id] {
		return hide
	}
	if es.v.authorize(ctx, api.ActionStatus, api.Target{Session: id, Group: in.Group}) == nil {
		if matches(in, es.f.Match, es.f.Group, es.f.Meta) {
			return full
		}
		return hide
	}
	if access.Ambient(es.v.p) && es.h.s.locked(id, in.Group) && len(es.f.Meta) == 0 &&
		matches(stubOf(in), es.f.Match, es.f.Group, nil) {
		return stub
	}
	return hide
}

// stubOf is the locked stub of a session object (see view.stub).
func stubOf(in api.SessionInfo) api.SessionInfo {
	return api.SessionInfo{ID: in.ID, Number: in.Number, Name: in.Name, Group: in.Group, Member: in.Member,
		Locked: true, Created: in.Created}
}

// noteShown records that the stream shows the session: as a stub with its name, or whole.
func (es *eventStream) noteShown(id api.ID, m showMode, name string) {
	es.shown[id] = true
	if m == stub {
		es.stubs[id] = name
	} else {
		delete(es.stubs, id)
	}
}

// isStub reports whether the stream shows the session as a stub.
func (es *eventStream) isStub(id api.ID) bool {
	_, ok := es.stubs[id]
	return ok
}

// whole is the upsert that shows a session completely, as far as the stream's mode allows.
func (es *eventStream) whole(cur string, id api.ID, in api.SessionInfo, m showMode) api.Upsert {
	if m == stub {
		return api.Upsert{Cursor: cur, ID: id, Sections: []api.Section{}, Session: stubOf(in)}
	}
	secs := es.filterSections(api.Sections())
	return api.Upsert{Cursor: cur, ID: id, Sections: secs, Session: withSections(in, secs)}
}

// mayKnow reports whether the principal may learn the ID of a session it does not see now. A stream resumed from a
// cursor cannot tell what its client held, and only a principal that could have seen the session is told it left:
// for a session that was locked, the ambient principals that see stubs; for an open one, also daemon token holders.
func (es *eventStream) mayKnow(wasLocked bool) bool {
	p := es.v.p
	if p.Kind == api.PrincipalSystem || access.Ambient(p) {
		return true
	}
	if !es.h.s.acc.aware || wasLocked {
		return false
	}
	_, daemon := es.h.s.acc.store.Role(access.Daemon(), p.Tokens)
	return daemon
}

// couldSee reports whether the principal could have seen a session that is gone, from the lock it had then.
func (es *eventStream) couldSee(ctx context.Context, ev hubEvent) bool {
	p := es.v.p
	if es.h.s.acc.aware && (p.Kind == api.PrincipalSystem || access.Ambient(p)) {
		return true
	}
	if ev.lock != nil {
		_, ok := ev.lock.Role(p.Tokens, es.h.s.clock.Now())
		return ok
	}
	return es.v.authorize(ctx, api.ActionStatus, api.Target{Session: ev.id, Group: ev.group}) == nil
}

// snapshot queues an upsert for every session the stream shows and a synced frame, and moves the stream's position
// to the ring's end at the start of the snapshot; later events may repeat what the snapshot shows, which upserts
// tolerate.
func (es *eventStream) snapshot(ctx context.Context) {
	s := es.h.s
	at := es.h.ring.Last()
	clear(es.shown)
	es.fresh = nil
	clear(es.stubs)
	for _, e := range s.ordered() {
		in, err := s.refresh(ctx, e)
		if err != nil {
			continue
		}
		m := es.mode(ctx, e.id, in)
		if m == hide {
			continue
		}
		es.noteShown(e.id, m, in.Name)
		es.pending = append(es.pending, es.whole(es.h.cursor(at), e.id, in, m))
	}
	es.pending = append(es.pending, api.Synced{Cursor: es.h.cursor(at)})
	es.pos = at
}

func (es *eventStream) filterSections(secs []api.Section) []api.Section {
	if es.secs == nil {
		return secs
	}
	out := make([]api.Section, 0, len(secs))
	for _, sec := range secs {
		if es.secs[sec] {
			out = append(out, sec)
		}
	}
	return out
}

// withSections returns the session object with its top-level members and only the named sections.
func withSections(in api.SessionInfo, secs []api.Section) api.SessionInfo {
	out := api.SessionInfo{ID: in.ID, Number: in.Number, Name: in.Name, Group: in.Group, Member: in.Member,
		Locked: in.Locked, Meta: in.Meta, Created: in.Created}
	for _, sec := range secs {
		switch sec {
		case api.SectionProcess:
			out.Process = in.Process
		case api.SectionTerminal:
			out.Terminal = in.Terminal
		case api.SectionActivity:
			out.Activity = in.Activity
		case api.SectionAttention:
			out.Attention = in.Attention
		case api.SectionRecording:
			out.Recording = in.Recording
		case api.SectionShell:
			out.Shell = in.Shell
		case api.SectionPolicy:
			out.Policy = in.Policy
		case api.SectionClients:
			out.Clients = in.Clients
		case api.SectionOver:
			out.Over = in.Over
		}
	}
	return out
}

// translate queues the frames one ring event means for this stream.
func (es *eventStream) translate(ctx context.Context, ev hubEvent, seq uint64) {
	cur := es.h.cursor(seq)
	if ev.kind == eventUpsert && ev.info.Locked && es.h.s.lookup(ev.id) == nil {
		// The session was locked then and is gone now, its lock with it: who may see this upsert is no longer
		// decidable. Its gone follows and decides with the lock it had.
		return
	}
	unknown := es.fresh != nil && !es.fresh[ev.id]
	if unknown {
		es.fresh[ev.id] = true
	}
	switch ev.kind {
	case eventUpsert:
		m := es.mode(ctx, ev.id, ev.info)
		if m != hide && ev.paused && es.v.assistant(ctx, api.Target{Session: ev.id, Group: ev.info.Group}) {
			m = hide // a reader that fell behind must not learn after a pause what assistants could not see during it
		}
		want := m != hide
		if unknown && !want && es.mayKnow(ev.info.Locked) {
			es.shown[ev.id] = true // tell the client it left, in case it held it
		}
		if unknown && want || want && es.shown[ev.id] && es.isStub(ev.id) != (m == stub) {
			delete(es.shown, ev.id) // send it whole
		}
		switch {
		case want && !es.shown[ev.id]:
			es.noteShown(ev.id, m, ev.info.Name)
			es.pending = append(es.pending, es.whole(cur, ev.id, ev.info, m))
		case want && m == stub:
			// A stub changes only with its name: other changes (meta, activity) would tell a keyless client when
			// the locked session is busy.
			if slices.Contains(ev.sections, api.SectionTop) && es.stubs[ev.id] != ev.info.Name {
				es.noteShown(ev.id, m, ev.info.Name)
				es.pending = append(es.pending, es.whole(cur, ev.id, ev.info, m))
			}
		case want:
			secs := es.filterSections(ev.sections)
			if len(secs) == 0 {
				return
			}
			es.pending = append(es.pending, api.Upsert{Cursor: cur, ID: ev.id, Sections: secs,
				Session: withSections(ev.info, secs)})
		case es.shown[ev.id]:
			delete(es.shown, ev.id)
			delete(es.stubs, ev.id)
			reason := api.GoneUnmatched
			if ev.paused || es.v.authorize(ctx, api.ActionStatus, api.Target{Session: ev.id, Group: ev.info.Group}) != nil {
				reason = api.GoneHidden
			}
			es.pending = append(es.pending, api.Gone{Cursor: cur, ID: ev.id, Reason: reason})
		}
	case eventGone:
		if es.shown[ev.id] || unknown && es.couldSee(ctx, ev) {
			delete(es.shown, ev.id)
			delete(es.stubs, ev.id)
			es.pending = append(es.pending, api.Gone{Cursor: cur, ID: ev.id, Reason: ev.reason})
		}
	case eventHappened:
		if !es.shown[ev.id] || (es.kinds != nil && !es.kinds[ev.happened.Kind]) {
			return
		}
		t := api.Target{Session: ev.id}
		if e := es.h.s.lookup(ev.id); e != nil {
			t.Group = e.group
		}
		if es.v.authorize(ctx, api.ActionRead, t) != nil {
			return
		}
		if c := ev.happened.Command; (ev.paused || c != nil && c.Paused) && es.v.assistant(ctx, t) {
			return
		}
		hp := ev.happened
		hp.Cursor = cur
		es.pending = append(es.pending, hp)
	}
}

func (es *eventStream) end(reason api.EndReason) {
	es.pending = append(es.pending, api.End{Reason: reason})
	es.done = true
	es.releaseSlot()
}

func (es *eventStream) releaseSlot() {
	es.release.Do(func() {
		s := es.h.s
		s.mu.Lock()
		s.events--
		s.mu.Unlock()
	})
}

// Recv returns the next frame.
func (es *eventStream) Recv(ctx context.Context) (api.Frame, error) {
	for {
		if len(es.pending) > 0 {
			f := es.pending[0]
			es.pending[0] = nil
			es.pending = es.pending[1:]
			return f, nil
		}
		if es.done {
			return nil, io.EOF
		}
		select {
		case <-es.closing:
			es.end(api.EndClosed)
			continue
		case <-es.h.closed:
			es.end(api.EndShutdown)
			continue
		default:
		}
		changed := es.h.ring.Changed()
		evs, last, missed := es.h.ring.Read(es.pos, 256)
		if missed > 0 {
			es.pending = append(es.pending, api.Resync{Missed: missed})
			es.snapshot(ctx)
			continue
		}
		if len(evs) > 0 {
			first := last - uint64(len(evs)) + 1
			for i, ev := range evs {
				es.translate(ctx, ev, first+uint64(i))
			}
			es.pos = last
			continue
		}
		select {
		case <-changed:
		case <-es.closing:
		case <-es.h.closed:
		case <-ctx.Done():
			es.end(api.EndClosed)
			es.pending = nil
			return nil, ctx.Err()
		}
	}
}

// Close ends the stream and releases its slot; frames not yet read are discarded.
func (es *eventStream) Close(ctx context.Context) error {
	es.closeOnce.Do(func() { close(es.closing) })
	es.releaseSlot()
	return nil
}
