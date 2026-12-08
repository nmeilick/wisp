package wisptest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/vtfilter"
)

// defaultHeartbeat is the heartbeat interval of end-on-close streams that do not choose one.
const defaultHeartbeat = api.Duration(10 * time.Second)

// queue is an unbounded frame queue, so the service never blocks on a slow reader while it holds its lock.
type queue struct {
	mu     sync.Mutex
	items  []api.Frame
	signal chan struct{}
	ended  bool // the end frame was queued
	done   bool // the end frame was read
}

func (q *queue) push(f api.Frame) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return
	}
	q.items = append(q.items, f)
	if _, ok := f.(api.End); ok {
		q.ended = true
	}
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

func (q *queue) pop(ctx context.Context) (api.Frame, error) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			f := q.items[0]
			q.items = q.items[1:]
			if _, ok := f.(api.End); ok {
				q.done = true
			}
			q.mu.Unlock()
			return f, nil
		}
		if q.done {
			q.mu.Unlock()
			return nil, io.EOF
		}
		q.mu.Unlock()
		select {
		case <-q.signal:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// memStream is the server side of every fake stream. It implements wisp.Attachment, wisp.Feed, wisp.Lease,
// wisp.TopicStream, and wisp.EventStream.
type memStream struct {
	svc  *Service
	sess *Session // nil for events and topics
	id   api.ID
	kind api.StreamKind

	ready      api.Ready
	info       api.ClientInfo
	endOnClose bool
	grace      api.Duration // feeds: how long the bridge outlives a dropped feed (only zero is modeled)
	q          queue

	// handle takes client frames other than ping and close, with the service locked.
	handle func(f api.Frame) error
	// onEnd runs once with the service locked when the stream ends.
	onEnd func()

	stamps   bool // attach with timestamps: output frames carry their time
	respawn  bool // attach that outlives the program (AttachOptions.Respawn)
	finished bool
	revoked  bool // ended because its principal may no longer do what opening it needed
	topics   bool // a topics stream, whose frames fail with error frames

	// Attach streams with AttachOptions.Input: input says typed input goes to the stream, typedFrames that it takes
	// typed frames, and live holds its recording rules unless it asked for passwords; liveOut is what they decided.
	input       bool
	typedFrames bool
	display     bool              // a group display's attach (AttachOptions.Display): its typing follows the group's policy
	filter      *vtfilter.Filter  // the output filter, when one is active
	filterOpts  api.AttachOptions // what the filter was made from
	live        *record.Filter
	liveMu      sync.Mutex
	liveOut     []api.Frame

	// v and checks are the view that opened the stream and what opening it needed, for rechecks; see guardLocked.
	v      *view
	checks []check
}

var (
	_ wisp.Attachment  = (*memStream)(nil)
	_ wisp.Feed        = (*memStream)(nil)
	_ wisp.Lease       = (*memStream)(nil)
	_ wisp.TopicStream = (*memStream)(nil)
	_ wisp.EventStream = (*memStream)(nil)
)

func (s *Service) newStream(kind api.StreamKind, p api.Principal) *memStream {
	m := &memStream{svc: s, id: mustID(api.KindClient), kind: kind}
	m.q.signal = make(chan struct{}, 1)
	m.info = api.ClientInfo{ID: m.id, Stream: kind, Since: s.now(), Principal: p.String()}
	m.ready = api.Ready{Client: m.id}
	return m
}

func (m *memStream) Ready() api.Ready { return m.ready }

// Recv returns the next frame. A canceled context drops the stream as a lost connection would: streams that are
// not end-on-close end, and a feed without grace ends its bridge.
func (m *memStream) Recv(ctx context.Context) (api.Frame, error) {
	f, err := m.q.pop(ctx)
	if err != nil && ctx.Err() != nil {
		m.svc.mu.Lock()
		switch {
		case m.kind == api.StreamFeed:
			m.finishLocked(api.EndClosed, m.grace == 0)
		case !m.endOnClose:
			m.finishLocked(api.EndClosed, false)
		}
		m.svc.mu.Unlock()
	}
	return f, err
}

func (m *memStream) Send(ctx context.Context, f api.Frame) error {
	switch f := f.(type) {
	case api.Ping:
		m.q.push(api.Pong(f))
		return nil
	case api.Close:
		m.svc.mu.Lock()
		m.finishLocked(api.EndClosed, true)
		m.svc.mu.Unlock()
		return nil
	}
	if err := m.authorizeFrame(ctx, f); err != nil {
		return err
	}
	m.svc.mu.Lock()
	defer m.svc.mu.Unlock()
	if m.revoked {
		return errRevoked()
	}
	if m.finished && m.topics {
		return api.Errorf(api.CodeNoRoute, "the stream has ended")
	}
	if m.finished {
		return api.Errorf(api.CodeBadRequest, "the stream has ended")
	}
	if m.handle == nil {
		return api.Invalid("type", "a %s frame does not belong on a %s stream", f.FrameType(), m.kind)
	}
	err := m.handle(f)
	if err != nil && m.kind == api.StreamFeed {
		// A feed's refused frame comes back as an error frame, as on the server.
		m.q.push(api.ErrorFrame{Error: api.AsError(err)})
		return nil
	}
	return err
}

func errRevoked() error {
	return api.Errorf(api.CodeUnauthorized, "the stream's credential no longer counts")
}

// authorizeFrame authorizes a client frame of an attach stream as the server does: typing and acquiring the writer
// role count as a person's input, resizing needs resize, and marking needs record. A watch token's viewer can never
// become the writer this way.
func (m *memStream) authorizeFrame(ctx context.Context, f api.Frame) error {
	if m.kind != api.StreamAttach || m.v == nil {
		return nil
	}
	if m.display {
		switch f.(type) {
		case api.Input, api.Acquire:
			m.svc.mu.Lock()
			err := m.sess.displayWriterLocked()
			m.svc.mu.Unlock()
			if err != nil {
				return err
			}
		}
	}
	var a api.Action
	switch f.(type) {
	case api.Input, api.Acquire:
		a = api.ActionPersonInput
	case api.Resize:
		a = api.ActionResize
	case api.Mark:
		a = api.ActionRecord
	default:
		return nil
	}
	m.svc.mu.Lock()
	revoked, t := m.revoked, m.sess.target()
	m.svc.mu.Unlock()
	if revoked {
		return errRevoked()
	}
	return m.v.authorize(ctx, a, t)
}

// Close ends the stream; for an end-on-close stream this stops the session.
func (m *memStream) Close(ctx context.Context) error {
	m.svc.mu.Lock()
	m.finishLocked(api.EndClosed, true)
	m.svc.mu.Unlock()
	return nil
}

// finishLocked ends the stream once with the reason. byClient marks an end the client caused, which stops the
// session of an end-on-close stream.
func (m *memStream) finishLocked(reason api.EndReason, byClient bool) {
	if m.finished {
		return
	}
	m.finished = true
	delete(m.svc.guards, m)
	if m.live != nil {
		m.live.Close()
		m.drainLive()
		m.live = nil
	}
	m.q.push(api.End{Reason: reason})
	if m.onEnd != nil {
		m.onEnd()
	}
	x := m.sess
	if x == nil {
		return
	}
	delete(x.clients, m)
	if x.writer == m {
		x.writer = nil
		x.info.Clients.Writer = nil
		for _, c := range x.attachments() {
			c.q.push(api.Writer{Change: api.WriterReleased})
		}
	}
	if x.feed == m {
		x.feed = nil
	}
	x.countClientsLocked()
	if byClient && m.endOnClose && x.running() {
		by := api.EndedByLease
		if m.kind == api.StreamFeed {
			by = api.EndedByFeedClose
		}
		x.endLocked(nil, by)
		return
	}
	if !x.removed {
		x.changedLocked()
	}
}

// pushOutput queues output that ends at output offset end, through the stream's filter.
func (m *memStream) pushOutput(data []byte, at time.Time, end uint64) {
	if m.filter != nil {
		if data = m.filter.Feed(data); len(data) == 0 {
			return
		}
	}
	f := api.Output{Data: slices.Clone(data), Offset: end}
	if m.stamps {
		f.Time = at
	}
	m.q.push(f)
}

func (x *Session) countClientsLocked() {
	c := x.info.Clients
	c.Viewers, c.Previews, c.Leases, c.Feeds = 0, 0, 0, 0
	for s := range x.clients {
		switch {
		case s.kind == api.StreamLease:
			c.Leases++
		case s.kind == api.StreamFeed:
			c.Feeds++
		case s.info.Role == api.RolePreview:
			c.Previews++
		default:
			c.Viewers++
		}
	}
}

// Acquire asks for the writer role and returns the answer at once.
func (m *memStream) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	if err := m.authorizeFrame(ctx, api.Acquire{}); err != nil {
		return api.Writer{}, err
	}
	m.svc.mu.Lock()
	defer m.svc.mu.Unlock()
	return m.acquireLocked(o.Frame(0))
}

// Release gives up the writer role.
func (m *memStream) Release(ctx context.Context) error {
	m.svc.mu.Lock()
	defer m.svc.mu.Unlock()
	m.releaseLocked(0)
	return nil
}

func (m *memStream) acquireLocked(a api.Acquire) (api.Writer, error) {
	x := m.sess
	if m.finished || x == nil {
		return api.Writer{}, api.Errorf(api.CodeBadRequest, "the stream has ended")
	}
	if !x.running() {
		return api.Writer{}, api.Errorf(api.CodeEnded, "the program has ended")
	}
	if x.info.Policy.ReadOnly {
		return api.Writer{}, api.Errorf(api.CodeRefused, "the bridge is read-only")
	}
	prev := x.writer
	if prev != nil && prev != m && !a.Force {
		return api.Writer{}, api.Errorf(api.CodeBusy, "another client writes")
	}
	if a.RequireNoBoxes && x.boxesBusyLocked() {
		e := api.Errorf(api.CodeGuard, "a box is shown over session %s", x.info.ID)
		e.Guard = "no_boxes"
		return api.Writer{}, e
	}
	x.writer = m
	m.info.Role = api.RoleWriter
	x.boxSeenLocked(true)
	if a.Label != "" {
		m.info.Label = a.Label
	}
	ref := &api.ClientRef{ID: m.id, Label: m.info.Label}
	x.info.Clients.Writer = ref
	if a.Cols > 0 {
		x.resizeLocked(a.Cols, a.Rows)
	}
	w := api.Writer{Change: api.WriterAcquired, Writer: ref, ID: a.ID}
	for _, c := range x.attachments() {
		switch c {
		case m:
			c.q.push(w)
		case prev:
			c.q.push(api.Writer{Change: api.WriterTaken, Writer: ref})
		default:
			c.q.push(api.Writer{Change: api.WriterChanged, Writer: ref})
		}
	}
	x.changedLocked()
	return w, nil
}

func (m *memStream) releaseLocked(id uint64) {
	x := m.sess
	if x == nil {
		return
	}
	if x.writer != m {
		m.q.push(api.Writer{Change: api.WriterReleased, Writer: x.info.Clients.Writer, ID: id})
		return
	}
	x.writer = nil
	x.info.Clients.Writer = nil
	m.info.Role = api.RoleViewer
	for _, c := range x.attachments() {
		f := api.Writer{Change: api.WriterReleased}
		if c == m {
			f.ID = id
		}
		c.q.push(f)
	}
	x.changedLocked()
}

// resumeLocked queues the output from offset from on, with the size changes in between at their places, as a
// session resumes an attach stream. A size change right at from is sent once more, since the client may have
// missed it. It reports false when the stream must start with a reset instead: from lies beyond the output, or at
// or before a respawn, whose respawn frame is not replayed.
func (m *memStream) resumeLocked(from uint64) bool {
	x := m.sess
	if from > uint64(len(x.output)) || (x.respawned != nil && from <= *x.respawned) {
		return false
	}
	if m.filter != nil {
		// As on the server, the filter first reads (without delivering) the output before from, starting at the
		// first ESC, CAN, or SUB, so it stands where the dropped stream's filter stood; without one it cannot.
		warmFrom := from - min(from, 2*vtfilter.MaxPending)
		warm := x.output[warmFrom:from]
		if warmFrom != 0 {
			i := bytes.IndexAny(warm, "\x1b\x18\x1a")
			if i < 0 || i == len(warm)-1 && warm[i] == 0x1b {
				return false
			}
			if warm[i] != 0x1b {
				i++
			}
			warm = warm[i:]
		}
		m.filter.Feed(warm)
	}
	at := from
	var atFrom *api.Resized
	for _, r := range x.resizes {
		switch {
		case r.offset == from:
			atFrom = &r.frame
		case r.offset > from:
			if atFrom != nil {
				m.q.push(*atFrom)
				atFrom = nil
			}
			if r.offset > at {
				m.pushOutput(x.output[at:r.offset], x.svc.now(), r.offset)
				at = r.offset
			}
			m.q.push(r.frame)
		}
	}
	if atFrom != nil {
		m.q.push(*atFrom)
	}
	if end := uint64(len(x.output)); end > at {
		m.pushOutput(x.output[at:end], x.svc.now(), end)
	}
	return true
}

// redrawLocked queues a reset and the screen text as redraw bytes, which pass the stream's rules through a filter
// of their own, as on the server.
func (m *memStream) redrawLocked() {
	x := m.sess
	text := []byte(x.screen)
	if m.filter != nil {
		m.filter.Reset()
		text = x.newFilter(api.AttachOptions{FilterQueries: m.filterOpts.FilterQueries, FilterStrict: m.filterOpts.FilterStrict}).Feed(text)
	}
	m.q.push(api.Reset{Cols: x.info.Terminal.Cols, Rows: x.info.Terminal.Rows, AltScreen: x.info.Terminal.AltScreen,
		Offset: uint64(len(x.output)), Seq: x.info.Activity.Seq, Redraw: len(text)})
	if len(text) > 0 {
		m.q.push(api.Redraw{Data: text})
	}
}

func (h *handle) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	if err := o.Validate(h.v.svc.limits); err != nil {
		return nil, err
	}
	action := api.ActionRead
	if o.Role == api.RoleWriter {
		// A writer's keystrokes count as a person's, which a token marked as an assistant's never types.
		action = api.ActionPersonInput
	}
	if o.EndOnClose {
		x, err := h.get(ctx, action)
		if err != nil {
			return nil, err
		}
		if err := h.also(ctx, x, api.ActionStop, api.Target{}); err != nil {
			return nil, err
		}
	}
	var m *memStream
	err := h.locked(ctx, action, func(x *Session) error {
		m = x.svc.newStream(api.StreamAttach, h.v.p)
		m.sess = x
		role := o.Role
		if role == "" {
			role = api.RoleViewer
		}
		m.info.Role, m.info.Label, m.info.EndOnClose = role, o.Label, o.EndOnClose
		m.endOnClose, m.stamps, m.respawn = o.EndOnClose, o.Timestamps, o.Respawn
		if o.Display && o.Role == api.RoleWriter {
			if err := x.displayWriterLocked(); err != nil {
				return err
			}
		}
		m.display, m.filterOpts = o.Display, o
		if f := x.newFilter(o); f.Active() {
			m.filter = f
		}
		if err := m.openLive(o); err != nil {
			return err
		}
		m.feedLive(x.mode)
		m.ready.Role = role
		if o.EndOnClose {
			m.ready.Heartbeat = o.Heartbeat
			if m.ready.Heartbeat == 0 {
				m.ready.Heartbeat = defaultHeartbeat
			}
		}
		if role == api.RoleWriter {
			m.info.Role = api.RoleViewer
			if _, err := m.acquireLocked(o.Acquire().Frame(0)); err != nil {
				return err
			}
		}
		x.svc.guardLocked(m, h.v, check{action, x.target()})
		x.clients[m] = true
		if role != api.RolePreview {
			x.boxSeenLocked(false)
		}
		if x.info.Process.State == api.StatePending && o.EndOnClose {
			x.info.Process.State = api.StateRunning
		}
		x.countClientsLocked()
		info := x.snapshot()
		m.ready.Session = &info
		if o.From == nil || !m.resumeLocked(*o.From) {
			m.redrawLocked()
		}
		m.handle = m.attachFrame
		if x.info.Process.State == api.StateEnded && x.info.Process.Exit != nil {
			m.q.push(api.Exited{Exit: *x.info.Process.Exit})
			if !o.Respawn {
				m.finishLocked(api.EndExited, false)
			}
		}
		x.changedLocked()
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.v.svc.recheck(m)
	return m, nil
}

// attachFrame takes a client frame of an attach stream; the service is locked.
func (m *memStream) attachFrame(f api.Frame) error {
	x := m.sess
	switch f := f.(type) {
	case api.Input:
		if x.writer != m {
			return api.Errorf(api.CodeForbidden, "only the writer types")
		}
		x.typed = append(x.typed, f.Data...)
		x.info.Activity.InputSeq++
		x.info.Activity.LastInput = x.svc.now()
		x.human = x.info.Activity.LastInput
		if x.feed != nil {
			x.feed.q.push(api.Input{Data: slices.Clone(f.Data)})
		}
		x.inputLocked(f.Data, false)
	case api.Resize:
		if x.writer != m {
			return api.Errorf(api.CodeForbidden, "only the writer resizes")
		}
		x.resizeLocked(f.Cols, f.Rows)
	case api.Acquire:
		_, err := m.acquireLocked(f)
		return err
	case api.Release:
		m.releaseLocked(f.ID)
	case api.Mark:
		for _, c := range x.attachments() {
			c.q.push(api.Marked{Label: f.Label, Offset: uint64(len(x.output)), At: x.svc.now(), Source: api.MarkClient})
		}
	case api.RedrawRequest:
		m.redrawLocked()
	default:
		return api.Invalid("type", "a %s frame does not belong on an attach stream", f.FrameType())
	}
	return nil
}

func (h *handle) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	if err := o.Validate(h.v.svc.limits); err != nil {
		return nil, err
	}
	var m *memStream
	err := h.locked(ctx, api.ActionInput, func(x *Session) error {
		if x.info.Process.Transport != api.TransportBridge {
			return api.Errorf(api.CodeUnsupported, "only bridge sessions take a feed")
		}
		if !x.running() {
			return api.Errorf(api.CodeEnded, "the bridge has ended")
		}
		if x.feed != nil {
			return api.Errorf(api.CodeBusy, "another feed is connected")
		}
		m = x.svc.newStream(api.StreamFeed, h.v.p)
		m.sess, m.endOnClose, m.grace = x, true, o.Grace
		x.svc.guardLocked(m, h.v, check{api.ActionInput, x.target()})
		m.ready.Heartbeat = o.Heartbeat
		info := x.snapshot()
		m.ready.Session = &info
		x.feed = m
		x.clients[m] = true
		x.info.Process.State = api.StateRunning
		x.countClientsLocked()
		m.handle = m.feedFrame
		x.changedLocked()
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.v.svc.recheck(m)
	return m, nil
}

// feedFrame takes a client frame of a feed stream; the service is locked.
func (m *memStream) feedFrame(f api.Frame) error {
	x := m.sess
	switch f := f.(type) {
	case api.Output:
		x.emitLocked(f.Data)
		x.screen += string(f.Data)
		x.textChangedLocked()
	case api.FeedState:
		if f.TTY != nil {
			// As on the server, the line discipline and then hidden input change, each with its mode frame.
			tty := *f.TTY
			x.info.Process.TTY = &tty
			x.noteModeLocked()
			hidden := tty.Canonical && !tty.Echo
			x.info.Terminal.HiddenInput = &hidden
			x.noteModeLocked()
		}
		if f.Foreground != nil {
			x.info.Process.Foreground = f.Foreground
		}
		if f.Title != nil {
			x.info.Terminal.Title = *f.Title
		}
		if f.Dir != nil {
			x.info.Terminal.Dir = f.Dir
		}
		x.changedLocked()
	case api.Exited:
		e := f.Exit
		x.endLocked(e.Code, "")
	case api.Mark:
		for _, c := range x.attachments() {
			c.q.push(api.Marked{Label: f.Label, Offset: uint64(len(x.output)), At: x.svc.now(), Source: api.MarkClient})
		}
	default:
		return api.Invalid("type", "a %s frame does not belong on a feed stream", f.FrameType())
	}
	return nil
}

func (h *handle) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	var m *memStream
	// A lease's end stops the session, so it needs the stop action.
	err := h.locked(ctx, api.ActionStop, func(x *Session) error {
		if !x.running() {
			return api.Errorf(api.CodeEnded, "the program has ended")
		}
		m = x.svc.newStream(api.StreamLease, h.v.p)
		m.sess, m.endOnClose = x, true
		x.svc.guardLocked(m, h.v, check{api.ActionStop, x.target()})
		m.info.Label, m.info.EndOnClose = o.Label, true
		m.ready.Heartbeat = o.Heartbeat
		if m.ready.Heartbeat == 0 {
			m.ready.Heartbeat = defaultHeartbeat
		}
		info := x.snapshot()
		m.ready.Session = &info
		x.clients[m] = true
		if x.info.Process.State == api.StatePending {
			x.info.Process.State = api.StateRunning
		}
		x.countClientsLocked()
		x.changedLocked()
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.v.svc.recheck(m)
	return m, nil
}

// eventSub is one events stream's filter and the sessions it has shown.
type eventSub struct {
	f     api.EventFilter
	p     api.Principal
	v     *view
	shown map[api.ID]bool
}

func (v *view) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	s := v.svc
	if err := f.Validate(s.limits); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.newStream(api.StreamEvents, v.p)
	sub := &eventSub{f: f, p: v.p, v: v, shown: map[api.ID]bool{}}
	s.events[m] = sub
	m.onEnd = func() { delete(s.events, m) }
	if f.Since != "" {
		// The fake keeps no history of events: it resumes only from the latest cursor, after which nothing
		// happened, and answers any other cursor with a resync and a fresh snapshot, as the server answers one it
		// no longer holds.
		if f.Since == s.cursorString(s.cursor) && s.cursor > 0 {
			for _, x := range s.ordered() {
				if ok, _, _ := sub.matches(x); ok {
					sub.shown[x.info.ID] = true
				}
			}
			m.q.push(api.Synced{Cursor: f.Since})
			return m, nil
		}
		m.q.push(api.Resync{})
	}
	for _, x := range s.ordered() {
		s.upsertLocked(m, sub, x)
	}
	m.q.push(api.Synced{Cursor: s.nextCursorLocked()})
	return m, nil
}

func (s *Service) nextCursorLocked() string {
	s.cursor++
	return s.cursorString(s.cursor)
}

func (s *Service) cursorString(n uint64) string { return fmt.Sprintf("1.%d", n) }

// matches reports how the stream shows x: whole, as the stub an ambient principal sees of a locked session it has no
// token for (as in List), or not at all, and then why: unmatched by the filter, or hidden from the principal.
func (sub *eventSub) matches(x *Session) (ok bool, stub *api.SessionInfo, why api.GoneReason) {
	if len(sub.f.Sessions) > 0 && !slices.Contains(sub.f.Sessions, x.info.ID) {
		return false, nil, api.GoneUnmatched
	}
	// The service is locked here; Options.Authorizer documents that it must not call back into the service.
	if sub.v.authorize(context.Background(), api.ActionStatus, x.target()) == nil {
		if !matchFilter(x.info, sub.f.Match, sub.f.Group, sub.f.Meta) {
			return false, nil, api.GoneUnmatched
		}
		return true, nil, ""
	}
	if st, ok := sub.v.stubLocked(x); ok && len(sub.f.Meta) == 0 && matchFilter(st, sub.f.Match, sub.f.Group, nil) {
		return true, &st, ""
	}
	if !matchFilter(x.info, sub.f.Match, sub.f.Group, sub.f.Meta) {
		return false, nil, api.GoneUnmatched
	}
	return false, nil, api.GoneHidden
}

func (s *Service) upsertLocked(m *memStream, sub *eventSub, x *Session) {
	ok, stub, why := sub.matches(x)
	if !ok {
		if sub.shown[x.info.ID] {
			delete(sub.shown, x.info.ID)
			m.q.push(api.Gone{Cursor: s.nextCursorLocked(), ID: x.info.ID, Reason: why})
		}
		return
	}
	sub.shown[x.info.ID] = true
	if stub != nil {
		m.q.push(api.Upsert{Cursor: s.nextCursorLocked(), ID: x.info.ID, Sections: []api.Section{}, Session: *stub})
		return
	}
	sections := sub.f.Sections
	if len(sections) == 0 {
		sections = api.Sections()
	}
	m.q.push(api.Upsert{Cursor: s.nextCursorLocked(), ID: x.info.ID, Sections: sections, Session: x.snapshot()})
}

// publishLocked sends an upsert of x to every events stream.
func (s *Service) publishLocked(x *Session) {
	s.cursor++ // a change, seen or not: a stream resuming from an older cursor gets a resync
	for m, sub := range s.events {
		s.upsertLocked(m, sub, x)
	}
}

func (s *Service) goneLocked(x *Session, reason api.GoneReason) {
	s.cursor++
	for m, sub := range s.events {
		if sub.shown[x.info.ID] {
			delete(sub.shown, x.info.ID)
			m.q.push(api.Gone{Cursor: s.nextCursorLocked(), ID: x.info.ID, Reason: reason})
		}
	}
}

func (s *Service) happenLocked(x *Session, h api.Happened) {
	s.cursor++
	h.ID, h.At = x.info.ID, s.now()
	for m, sub := range s.events {
		if !sub.shown[x.info.ID] || (len(sub.f.Kinds) > 0 && !slices.Contains(sub.f.Kinds, h.Kind)) {
			continue
		}
		h.Cursor = s.nextCursorLocked()
		m.q.push(h)
	}
}
