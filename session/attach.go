package session

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/vtfilter"
)

// redrawChunk bounds the redraw frames that follow a reset.
const redrawChunk = 64 << 10

// qitem is one queued frame of an attach stream, numbered in the order it was queued, so a consumer that rebuilt
// the picture after an overflow skips the terminal bytes and pictures queued before it.
type qitem struct {
	f api.Frame
	n uint64
}

// attachment is an attach stream. Its queue is filled on the loop and drained by Recv.
type attachment struct {
	s       *Session
	id      api.ID
	opts    api.AttachOptions
	preview bool
	hb      time.Duration
	ready   api.Ready
	q       *stream.Queue[qitem]
	unadmit func()
	ids     atomic.Uint64

	// Loop side.
	label   string
	since   time.Time
	filter  *vtfilter.Filter
	done    bool   // ended or dropped; nothing more is queued
	revoked bool   // ended by Revoke: the client has no authority left, also not to stop the session
	pushed  uint64 // items queued so far

	// live applies the recording rules to typed input for a stream with Input and without Passwords; it emits into
	// liveOut, which the loop drains (liveMu, since a timer emits too).
	live    *record.Filter
	liveMu  sync.Mutex
	liveOut []api.Frame

	// Consumer side (Recv and Close), guarded by cons; skip is set on the loop while the consumer waits for it.
	// delivered is the output offset of the frames Recv returned so far, where a gap after an overflow starts; open
	// sets it before the stream is visible.
	cons      *consumer
	stash     []api.Frame
	skip      uint64
	eof       bool
	delivered uint64
}

var _ wisp.Attachment = (*attachment)(nil)

// Attach opens an attach stream. It returns after the ready frame; the first frame Recv returns is a reset, or
// output when AttachOptions.From resumed the stream.
func (s *Session) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	if err := o.Validate(s.limits); err != nil {
		return nil, err
	}
	role := o.Role
	if role == "" {
		role = api.RoleViewer
	}
	release, err := s.admit(api.StreamAttach, role)
	if err != nil {
		return nil, err
	}
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		release()
		return nil, err
	}
	policy, budget := stream.OverflowResync, s.cfg.QueueBytes
	switch o.SlowPolicy() {
	case api.OnSlowEnd:
		policy = stream.OverflowEnd
	case api.OnSlowRetain:
		policy, budget = stream.OverflowRetain, s.cfg.LiveRetainBytes
		if o.RetainBytes > 0 {
			budget = int(min(int64(budget), o.RetainBytes))
		}
	}
	a := &attachment{
		s: s, id: id, opts: o, preview: role == api.RolePreview, label: o.Label, unadmit: release, cons: newConsumer(),
		q: stream.NewQueue(stream.QueueOptions[qitem]{
			MaxBytes:  budget,
			Size:      func(it qitem) int { return stream.FrameSize(it.f) },
			Droppable: func(it qitem) bool { return stream.AttachDroppable(it.f) },
			Overflow:  policy,
		}),
	}
	if o.EndOnClose {
		hb := o.Heartbeat
		if hb == 0 {
			hb = api.Duration(api.DefaultHeartbeat)
		}
		a.hb = hb.Std()
	}
	err = s.call(ctx, func() error { return s.open(a, role) })
	if err != nil {
		release()
		return nil, err
	}
	return a, nil
}

// open registers an attach stream and queues its first frames. It runs on the loop.
func (s *Session) open(a *attachment, role api.AttachRole) error {
	o := a.opts
	if s.cfg.MaxAttach > 0 && len(s.attaches) >= s.cfg.MaxAttach {
		return errorf(api.CodeViewerLimit, "the session has its maximum of %d attach streams", s.cfg.MaxAttach)
	}
	if role == api.RoleWriter {
		if err := s.checkWriter(a, o.Force, o.RequireNoBoxes); err != nil {
			return err
		}
	}
	if o.Input {
		spec, err := s.cfg.Record.Policy.Apply(o.InputSpec())
		if err != nil {
			return err
		}
		if !spec.Passwords {
			live, err := record.NewFilter(spec, record.FilterConfig{Clock: recordClock{s.clock}, Logger: s.log,
				CursorLine: func() string { return s.term.CursorLine() },
				Emit: func(f api.Frame) {
					a.liveMu.Lock()
					a.liveOut = append(a.liveOut, f)
					a.liveMu.Unlock()
				},
				Late: func() { go func() { _ = s.do(context.Background(), a.drainLive) }() }})
			if err != nil {
				return err
			}
			live.Feed(s.term.Mode())
			a.live = live
		}
	}
	a.since = s.clock.Now()
	a.filter = vtfilter.New(vtfilter.Options{Queries: o.FilterQueries, Clipboard: s.clipboard() != api.ClipboardAllow,
		Strict: o.FilterStrict})
	s.attaches[a.id] = a
	if role == api.RoleWriter {
		s.takeWriter(a)
		s.takeColors(o.Colors)
		if o.Cols > 0 {
			s.writerResize(a, o.Cols, o.Rows)
		}
	}
	if o.EndOnClose {
		s.holdLease()
	}
	s.updateIdle()
	s.changed(api.SectionClients)
	info := s.info()
	a.ready = api.Ready{Client: a.id, Role: role, Session: &info}
	if o.EndOnClose {
		a.ready.Heartbeat = api.Duration(a.hb)
	}
	resumed := o.From != nil && s.resume(a, *o.From)
	if resumed {
		a.delivered = *o.From
	} else {
		// The first picture bypasses the queue, so a large redraw cannot overflow it before the client reads; the
		// stream is not visible to its consumer yet.
		a.stash = s.resetFrames(a, o.History, false)
		a.delivered = s.term.Offset()
		if o.From != nil && *o.From < a.delivered && a.wantsGap() {
			a.stash = append([]api.Frame{api.Gap{From: *o.From, To: a.delivered, Output: true, At: s.clock.Now()}},
				a.stash...)
		}
	}
	if !s.running() && s.exit != nil {
		a.push(api.Exited{Exit: *s.exit})
		if !o.Respawn {
			s.endAttach(a, api.End{Reason: api.EndExited})
		}
	}
	return nil
}

// resume starts a stream at output offset from: the output the ring holds from there, with the size changes in
// between at their places. It reports false, and the stream must start with a reset instead, when the ring or the
// resize log no longer reaches back far enough, when a respawn lies at or after from (its respawn frame is not
// replayed), and when the stream wants a redraw after size changes it would miss. It runs on the loop.
func (s *Session) resume(a *attachment, from uint64) bool {
	if from > s.term.Offset() || !s.resizes.reaches(from) || (s.respawned != nil && from <= *s.respawned) {
		return false
	}
	if a.opts.RedrawOnResize && len(s.resizes.since(from)) > 0 {
		return false
	}
	// The filter starts fresh at the latest point at or before from where a filter of its kind that followed all
	// the output stood idle, and reads up to from without delivering, which puts it where the dropped stream's stood.
	if a.filter.Active() && !s.warmFilter(a, from) {
		return false
	}
	data, ok := s.ring.Since(from)
	if !ok {
		return false
	}
	end := from + uint64(len(data))
	// Typed input is never replayed, and events older than the log are gone: the client learns of both from a gap
	// whose output is intact.
	if a.wantsGap() && (!s.evlog.reaches(from) || a.opts.Input && s.hadInput && s.inputAt >= from) {
		a.push(api.Gap{From: from, To: end, At: s.clock.Now()})
	}
	at := from
	marks := s.resizes.since(from)
	var timeline []timedFrame
	// A size change at from itself may have reached the client or not; the latest one is sent, and resizing to the
	// size a client already has changes nothing.
	if len(marks) > 0 && marks[0].offset == from {
		last := 0
		for last+1 < len(marks) && marks[last+1].offset == from {
			last++
		}
		timeline = append(timeline, timedFrame{offset: from, n: marks[last].n, frame: marks[last].frame})
		marks = marks[last+1:]
	}
	for _, m := range marks {
		timeline = append(timeline, timedFrame{offset: m.offset, n: m.n, frame: m.frame})
	}
	// Events at from itself are sent again, since the client may have missed them; marks and command boundaries
	// carry their offsets, and a mode frame is the whole state.
	for _, e := range s.evlog.since(from) {
		if _, cmd := e.frame.(api.CommandMark); cmd && !a.opts.Timestamps && !a.opts.WantsFrame(api.TypeCommand) {
			continue
		}
		timeline = append(timeline, e)
	}
	slices.SortStableFunc(timeline, func(x, y timedFrame) int {
		return cmp.Or(cmp.Compare(x.offset, y.offset), cmp.Compare(x.n, y.n))
	})
	for _, m := range timeline {
		if m.offset > at {
			a.pushOutput(data[at-from:m.offset-from], m.offset)
			at = m.offset
		}
		a.push(m.frame)
	}
	if end > at {
		a.pushOutput(data[at-from:], end)
	}
	return true
}

// wantsGap reports whether the client takes gap frames: live recordings and clients that list them.
func (a *attachment) wantsGap() bool { return a.opts.Timestamps || a.opts.WantsFrame(api.TypeGap) }

// maxWarm bounds the output a stream's filter reads to find its place, which runs on the loop: marks are usually
// at most markEvery apart, but output that ends mid-sequence, or a long string the filter passes, can space them out.
const maxWarm = 1 << 20

// warmFilter puts a stream's fresh filter where a filter of its kind that followed all the output stands at offset
// off: it starts at the latest mark at or before off, where such a filter stood idle, and reads the output from there
// to off without delivering it. It reports false when the ring no longer holds output from a mark. It runs on the loop.
func (s *Session) warmFilter(a *attachment, off uint64) bool {
	if !a.filter.Active() {
		return true
	}
	mark, ok := s.filterMarks(a.opts.FilterQueries).at(off)
	if !ok || mark < s.ring.Oldest() || off-mark > maxWarm {
		return false
	}
	data, ok := s.ring.Since(mark)
	if !ok || uint64(len(data)) < off-mark {
		return false
	}
	a.filter.Feed(data[:off-mark])
	return true
}

// resetFrames builds a reset with its redraw frames from the terminal as it is now. It runs on the loop.
func (s *Session) resetFrames(a *attachment, history int, resync bool) []api.Frame {
	a.filter.Reset()
	s.warmFilter(a, s.term.Offset())
	redraw, err := s.term.Redraw(history)
	if err != nil {
		s.log.Error("redrawing the terminal failed", "err", err)
	}
	if a.filter.Active() {
		// The redraw restores modes, keyboard flags, the palette, and the working directory; it passes the stream's
		// rules like output does, through a filter of its own that starts and ends at a sequence boundary.
		redraw = vtfilter.New(vtfilter.Options{Queries: a.opts.FilterQueries, Strict: a.opts.FilterStrict,
			Clipboard: s.clipboard() != api.ClipboardAllow}).Feed(redraw)
	}
	cols, rows := s.term.Size()
	have := int(s.term.Info().Terminal.History)
	r := api.Reset{
		Cols: cols, Rows: rows, AltScreen: s.term.AltScreen(), Offset: s.term.Offset(), Seq: s.term.Seq(),
		Redraw: len(redraw), History: min(max(history, 0), have), Resync: resync,
	}
	frames := []api.Frame{r}
	var at time.Time
	if a.opts.Timestamps {
		at = s.clock.Now()
	}
	for len(redraw) > 0 {
		n := min(len(redraw), redrawChunk)
		frames = append(frames, api.Redraw{Data: redraw[:n:n], Time: at})
		redraw = redraw[n:]
	}
	return frames
}

// push queues a frame. It runs on the loop.
func (a *attachment) push(f api.Frame) { a.pushItem(qitem{f: f}) }

func (a *attachment) pushItem(it qitem) {
	if a.done {
		return
	}
	a.pushed++
	it.n = a.pushed
	if err := a.q.Push(it); err != nil {
		// The queue failed (on_slow end) or was closed; the consumer ends with too_slow.
		a.s.dropAttach(a)
	}
}

// pushOutput queues output that ends at output offset end, filtered for this client.
func (a *attachment) pushOutput(p []byte, end uint64) {
	if a.done {
		return
	}
	if a.filter.Active() {
		p = a.filter.Feed(p)
		if len(p) == 0 {
			return
		}
	}
	f := api.Output{Data: p, Offset: end}
	if a.opts.Timestamps {
		f.Time = a.s.clock.Now()
	}
	a.pushItem(qitem{f: f})
}

// broadcast queues a frame on every attach stream.
func (s *Session) broadcast(f api.Frame) {
	s.rec.Feed(f)
	for _, a := range s.attaches {
		a.push(f)
		if _, ok := f.(api.Mode); ok && a.live != nil {
			a.live.Feed(f)
			a.drainLive()
		}
	}
}

// broadcastOutput queues output that ends at output offset end on every attach stream.
func (s *Session) broadcastOutput(p []byte, end uint64) {
	s.rec.Feed(api.Output{Data: p})
	for _, a := range s.attaches {
		a.pushOutput(p, end)
		if a.live != nil {
			a.live.Feed(api.Output{Data: p})
			a.drainLive()
		}
	}
}

// broadcastInput delivers typed bytes to the streams that asked for input: never secret steps; typed lines as the
// stream's recording rules decide (its live filter), or all as typed for streams with passwords.
func (s *Session) broadcastInput(p []byte, secret bool) {
	if len(p) == 0 {
		return
	}
	s.inputAt, s.hadInput = s.term.Offset(), true
	if secret {
		s.rec.Feed(record.Secret{})
		for _, a := range s.attaches {
			if a.live != nil {
				a.live.Feed(record.Secret{})
				a.drainLive()
			}
		}
		return
	}
	at := s.clock.Now()
	s.rec.Feed(api.Input{Data: p, Time: at})
	for _, a := range s.attaches {
		switch {
		case a.live != nil:
			a.live.Feed(api.Input{Data: p, Time: at})
			a.drainLive()
		case a.opts.Input:
			f := api.Input{Data: p}
			if a.opts.Timestamps {
				f.Time = at
			}
			a.push(f)
		}
	}
}

// drainLive queues what the stream's live filter decided. A client that does not take typed frames gets unechoed
// lines as plain input and never a suspected secret. It runs on the loop.
func (a *attachment) drainLive() {
	a.liveMu.Lock()
	out := a.liveOut
	a.liveOut = nil
	a.liveMu.Unlock()
	typed := a.opts.WantsFrame(api.TypeTyped)
	stamp := func(t time.Time) time.Time {
		if a.opts.Timestamps {
			return t
		}
		return time.Time{}
	}
	for _, f := range out {
		switch v := f.(type) {
		case api.Input:
			a.push(api.Input{Data: v.Data, Time: stamp(v.Time)})
		case record.TypedLine:
			switch {
			case typed:
				a.push(api.TypedLine{Mark: v.Mark, Prompt: v.Prompt, Data: v.Data, Sealed: v.Sealed, Time: stamp(v.Time)})
			case v.Mark == record.MarkUnechoed:
				a.push(api.Input{Data: v.Data, Time: stamp(v.Time)})
			}
		case record.Secret:
			if typed {
				a.push(api.TypedLine{Mark: api.MarkSecret, Prompt: v.Prompt, Dropped: true, Time: stamp(v.Time)})
			}
		}
	}
}

// clientMark places a client's mark into the output timeline of every attach stream.
func (s *Session) clientMark(label string) {
	m := api.Marked{Label: label, Offset: s.term.Offset(), At: s.clock.Now(), Source: api.MarkClient}
	s.logEvent(m, m.Offset)
	s.broadcast(m)
}

// logEvent keeps a frame for resumed streams. It runs on the loop.
func (s *Session) logEvent(f api.Frame, offset uint64) {
	s.timelineN++
	s.evlog.add(timedFrame{offset: offset, n: s.timelineN, frame: f}, s.ring.Oldest())
}

// endAttach queues the end frame and drops the stream. It runs on the loop.
func (s *Session) endAttach(a *attachment, e api.End) {
	if a.done {
		return
	}
	if a.live != nil {
		// The line still waiting goes out before the end.
		a.live.Close()
		a.drainLive()
	}
	_ = a.q.Push(qitem{f: e})
	s.dropAttach(a)
}

// dropAttach unregisters a stream without an end frame. It runs on the loop.
func (s *Session) dropAttach(a *attachment) {
	if a.done {
		return
	}
	a.done = true
	a.q.Close()
	if a.live != nil {
		a.live.Close()
	}
	delete(s.attaches, a.id)
	if s.writer == a {
		s.writerLeft(a, 0, false)
	}
	a.unadmit()
	s.updateIdle()
	s.changed(api.SectionClients)
}

// endStreams ends every stream of the session with the same end frame. When the program ended, attach streams
// that follow respawns stay open.
func (s *Session) endStreams(reason api.EndReason, err *api.Error, programEnd bool) {
	e := api.End{Reason: reason, Error: err}
	for _, a := range s.attaches {
		if programEnd && a.opts.Respawn {
			continue
		}
		s.endAttach(a, e)
	}
	s.endFeed(e)
	for _, l := range s.leases {
		delete(s.leases, l.id)
		l.ctl.push(e)
		l.release()
	}
}

// Ready returns the stream's ready frame.
func (a *attachment) Ready() api.Ready { return a.ready }

// Recv returns the next frame. Canceling ctx cuts the stream off; for an end-on-close stream the session then ends
// after three heartbeat intervals, as for a client that stopped sending heartbeats.
func (a *attachment) Recv(ctx context.Context) (api.Frame, error) {
	return a.cons.recv(ctx, a.recv)
}

func (a *attachment) recv(ctx context.Context) (api.Frame, error) {
	if len(a.stash) > 0 {
		f := a.stash[0]
		a.stash = a.stash[1:]
		return a.note(f), nil
	}
	if a.eof {
		return nil, io.EOF
	}
	for {
		it, resync, err := a.q.Pop(ctx)
		switch {
		case err == nil:
		case errors.Is(err, stream.ErrOverflow):
			a.eof = true
			a.s.cutAttach(a)
			return api.End{Reason: api.EndTooSlow}, nil
		case errors.Is(err, stream.ErrClosed):
			a.eof = true
			return nil, io.EOF
		default:
			a.eof = true
			a.s.cutAttach(a)
			return nil, err
		}
		if resync {
			var frames []api.Frame
			_ = a.s.do(context.Background(), func() {
				if a.done {
					return
				}
				frames = a.s.resetFrames(a, 0, true)
				a.skip = a.pushed
				if a.opts.SlowPolicy() == api.OnSlowRetain {
					// The overflow may have dropped mode frames too.
					frames = append(frames, a.s.term.Mode())
				}
				if r := frames[0].(api.Reset); a.wantsGap() {
					frames = append([]api.Frame{api.Gap{From: a.delivered, To: r.Offset, Output: true,
						At: a.s.clock.Now()}}, frames...)
				}
			})
			if len(frames) == 0 {
				continue
			}
			a.stash = frames[1:]
			return a.note(frames[0]), nil
		}
		if it.n <= a.skip && stream.AttachDroppable(it.f) {
			continue
		}
		if _, ok := it.f.(api.End); ok {
			a.eof = true
		}
		return a.note(it.f), nil
	}
}

// note follows the output offset the client reached through the frame it is about to get.
func (a *attachment) note(f api.Frame) api.Frame {
	switch f := f.(type) {
	case api.Output:
		a.delivered = f.Offset
	case api.Reset:
		a.delivered = f.Offset
	case api.Respawned:
		a.delivered = f.Offset
	}
	return f
}

// cutAttach drops a stream that ended without a close frame. A revoked stream's end does not stop the session.
func (s *Session) cutAttach(a *attachment) {
	gen := -1
	_ = s.do(context.Background(), func() {
		s.dropAttach(a)
		if !a.revoked {
			gen = s.gen
		}
	})
	if a.opts.EndOnClose && gen >= 0 {
		s.cutOff(func() {
			if s.gen == gen {
				s.endBy(api.EndedByLease)
			}
		}, a.hb)
	}
}

// Send takes a client frame. Frames that fail come back as error frames through Recv.
func (a *attachment) Send(ctx context.Context, f api.Frame) error {
	s := a.s
	if err := api.ValidateFrame(api.StreamAttach, f, s.limits); err != nil {
		return a.fail(ctx, 0, err)
	}
	switch f := f.(type) {
	case api.Input:
		return a.fail(ctx, 0, s.writerInput(ctx, a, f.Data))
	case api.Resize:
		return a.fail(ctx, 0, s.call(ctx, func() error {
			if s.writer != a {
				return errorf(api.CodeForbidden, "only the writer resizes")
			}
			return s.writerResize(a, f.Cols, f.Rows)
		}))
	case api.Acquire:
		_, err := a.acquire(ctx, f)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = err // the answer went to Recv
	case api.Release:
		return a.release(ctx, f.ID)
	case api.Mark:
		return a.fail(ctx, f.ID, s.call(ctx, func() error { s.clientMark(f.Label); return nil }))
	case api.RedrawRequest:
		return a.fail(ctx, 0, s.call(ctx, func() error {
			for _, fr := range s.resetFrames(a, 0, false) {
				a.push(fr)
			}
			return nil
		}))
	case api.Ping:
		return s.do(ctx, func() { a.push(api.Pong(f)) })
	case api.Close:
		return s.do(ctx, func() {
			s.endAttach(a, api.End{Reason: api.EndClosed})
			if a.opts.EndOnClose && !a.revoked {
				s.endBy(api.EndedByLease)
			}
		})
	}
	return nil
}

// fail queues an error frame for err; a canceled context is returned instead.
func (a *attachment) fail(ctx context.Context, id uint64, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = a.s.do(context.Background(), func() { a.push(api.ErrorFrame{ID: id, Error: api.AsError(err)}) })
	return nil
}

// Acquire asks for the writer role and returns the answer, which also arrives through Recv.
func (a *attachment) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	if err := o.Validate(a.s.limits); err != nil {
		return api.Writer{}, err
	}
	return a.acquire(ctx, o.Frame(a.ids.Add(1)))
}

func (a *attachment) acquire(ctx context.Context, f api.Acquire) (api.Writer, error) {
	s := a.s
	var w api.Writer
	err := s.call(ctx, func() error {
		if a.done {
			return errorf(api.CodeNoClient, "the stream has ended")
		}
		if err := s.checkWriter(a, f.Force, f.RequireNoBoxes); err != nil {
			a.push(api.ErrorFrame{ID: f.ID, Error: api.AsError(err)})
			return err
		}
		if f.Label != "" {
			a.label = f.Label
		}
		s.takeWriter(a)
		s.takeColors(f.Colors)
		w = api.Writer{Change: api.WriterAcquired, Writer: &api.ClientRef{ID: a.id, Label: a.label}, ID: f.ID}
		a.push(w)
		if f.Cols > 0 {
			return s.writerResize(a, f.Cols, f.Rows)
		}
		return nil
	})
	return w, err
}

// SetBoxed tells the session whether a box is shown over it or starting over it, which only its manager knows. A
// writer that requires no boxes is refused while it is set; a writer that holds the role keeps it.
func (s *Session) SetBoxed(ctx context.Context, boxed bool) error {
	return s.call(ctx, func() error { s.boxed = boxed; return nil })
}

// Release gives up the writer role and returns once the answer is queued.
func (a *attachment) Release(ctx context.Context) error { return a.release(ctx, a.ids.Add(1)) }

func (a *attachment) release(ctx context.Context, id uint64) error {
	s := a.s
	return s.call(ctx, func() error {
		if s.writer == a {
			s.writerLeft(a, id, true)
			return nil
		}
		a.push(api.Writer{Change: api.WriterReleased, Writer: s.writerRef(), ID: id})
		return nil
	})
}

// Close ends the stream with a close frame and reads until the end frame. For an end-on-close stream this stops the
// session.
func (a *attachment) Close(ctx context.Context) error {
	return closeStream(ctx, a.cons, func() bool { return a.eof && len(a.stash) == 0 }, a.Send, a.recv)
}

// checkWriter reports why a cannot become the writer.
func (s *Session) checkWriter(a *attachment, force, noBoxes bool) error {
	switch {
	case a.preview:
		return errorf(api.CodeForbidden, "a preview does not write")
	case !s.running():
		return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
	case s.spec.ReadOnly:
		return errorf(api.CodeRefused, "the bridge is read-only")
	case s.writer != nil && s.writer != a && !force:
		return errorf(api.CodeBusy, "client %s is the writer", s.writer.id)
	}
	if noBoxes && s.boxed {
		e := errorf(api.CodeGuard, "a box is shown over session %s", s.id)
		e.Guard = "no_boxes"
		return e
	}
	return nil
}

func (s *Session) writerRef() *api.ClientRef {
	if s.writer == nil {
		return nil
	}
	return &api.ClientRef{ID: s.writer.id, Label: s.writer.label}
}

// takeWriter makes a the writer, telling a displaced writer who took the role and everyone else that it changed.
func (s *Session) takeWriter(a *attachment) {
	prev := s.writer
	if prev == a {
		return
	}
	s.writer = a
	s.wakeAssistants()
	ref := s.writerRef()
	if prev != nil {
		prev.push(api.Writer{Change: api.WriterTaken, Writer: ref})
	}
	for _, o := range s.attaches {
		if o != a && o != prev {
			o.push(api.Writer{Change: api.WriterChanged, Writer: ref})
		}
	}
	s.changed(api.SectionClients)
}

// writerLeft ends a's writer role, restoring the size it had before writers resized it. With answer set, a gets a
// released frame carrying id.
func (s *Session) writerLeft(a *attachment, id uint64, answer bool) {
	s.writer = nil
	s.wakeAssistants()
	if answer {
		a.push(api.Writer{Change: api.WriterReleased, ID: id})
	}
	for _, o := range s.attaches {
		if o != a {
			o.push(api.Writer{Change: api.WriterChanged})
		}
	}
	if old := s.writerOld; old != nil {
		s.writerOld = nil
		if s.running() {
			_ = s.resize(old[0], old[1])
		}
	}
	s.changed(api.SectionClients)
}

// writerResize resizes the terminal for the writer, remembering the size before the first writer resize.
func (s *Session) writerResize(a *attachment, cols, rows int) error {
	if s.writerOld == nil {
		c, r := s.term.Size()
		s.writerOld = &[2]int{c, r}
	}
	return s.resize(cols, rows)
}

// Clients lists the session's connected streams.
func (s *Session) Clients(ctx context.Context) ([]api.ClientInfo, error) {
	var out []api.ClientInfo
	err := s.call(ctx, func() error {
		for _, a := range s.attaches {
			role := api.RoleViewer
			switch {
			case s.writer == a:
				role = api.RoleWriter
			case a.preview:
				role = api.RolePreview
			}
			out = append(out, api.ClientInfo{ID: a.id, Stream: api.StreamAttach, Role: role, Label: a.label,
				Since: a.since, EndOnClose: a.opts.EndOnClose})
		}
		if f := s.feed; f != nil {
			out = append(out, api.ClientInfo{ID: f.id, Stream: api.StreamFeed, Since: f.since, EndOnClose: true})
		}
		for _, l := range s.leases {
			out = append(out, api.ClientInfo{ID: l.id, Stream: api.StreamLease, Label: l.label, Since: l.since,
				EndOnClose: true})
		}
		return nil
	})
	sortClients(out)
	return out, err
}

func sortClients(c []api.ClientInfo) {
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].Since.Before(c[j-1].Since); j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}

// Detach ends another client's stream with end reason detached. Detaching an end-on-close stream stops the session.
func (s *Session) Detach(ctx context.Context, client api.ID) error {
	return s.detach(ctx, client, api.EndDetached)
}

// Revoke ends a client's stream with end reason revoked, because the credential that opened it no longer counts. An
// attach stream ends without stopping the session, even with end-on-close: the client lost its access, it did not
// let go of the session. Feeds and leases end as when detached, since the session lives only through them.
func (s *Session) Revoke(ctx context.Context, client api.ID) error {
	return s.detach(ctx, client, api.EndRevoked)
}

func (s *Session) detach(ctx context.Context, client api.ID, reason api.EndReason) error {
	return s.call(ctx, func() error {
		e := api.End{Reason: reason}
		if a, ok := s.attaches[client]; ok {
			a.revoked = reason == api.EndRevoked
			s.endAttach(a, e)
			if a.opts.EndOnClose && reason != api.EndRevoked {
				s.endBy(api.EndedByLease)
			}
			return nil
		}
		if f := s.feed; f != nil && f.id == client {
			s.endFeed(e)
			if s.running() {
				if f.opts.Grace == 0 {
					s.endBy(api.EndedByFeedClose)
				} else {
					s.graceAt = s.clock.Now().Add(f.opts.Grace.Std())
				}
			}
			return nil
		}
		if l, ok := s.leases[client]; ok {
			s.dropLease(l, &e)
			return nil
		}
		return errorf(api.CodeNoClient, "no client %s", client)
	})
}
