package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/pty"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/term"
)

// Carrying a session across a holder's self-upgrade: Snapshot and Freeze encode a session in the old image, Check
// and Restore decode it in the new one. The encoding is the session's own and may change between versions; Restore
// accepts every version that came before it.

// savedVersion is the newest state version this binary reads.
const savedVersion = 2

// savedRecording is the version a state takes while a file recording runs: binaries from before version 2 cannot
// carry the recording's file across exec, so their canary refuses such a state and the upgrade does not happen.
const savedRecording = 2

// savedPlain is the version of a state without a running recording, which every binary since version 1 reads.
const savedPlain = 1

// upgradeGrace is how long a restored session waits for the streams the exec cut off (a lease, a bridge's feed)
// to come back before their absence ends it.
const upgradeGrace = 5 * time.Second

// saved is a session's state across exec.
type saved struct {
	Version int `json:"version"`

	ID        api.ID            `json:"id"`
	Spec      api.Spec          `json:"spec"`
	Name      string            `json:"name,omitzero"`
	Meta      map[string]string `json:"meta,omitzero"`
	Created   time.Time         `json:"created"`
	Attention string            `json:"attention,omitzero"`
	Seen      api.Seen          `json:"seen,omitzero"`
	Alerts    []api.Alert       `json:"alerts,omitzero"`

	State     api.State   `json:"state"`
	PID       int         `json:"pid,omitzero"`
	Started   time.Time   `json:"started,omitzero"`
	Ended     time.Time   `json:"ended,omitzero"`
	Exit      *api.Exit   `json:"exit,omitzero"`
	EndReason api.EndedBy `json:"end_reason,omitzero"`
	// HasPTY reports that the program runs on a PTY that the handoff carries.
	HasPTY bool `json:"has_pty,omitzero"`

	Resizes []savedResize `json:"resizes,omitzero"`
	// FilterMarks are the filter marks of both kinds (see filterMarks), and FilterIdle whether each kind's filter
	// stood idle at Offset, where the new image's filter of that kind starts.
	FilterMarks [2][]uint64 `json:"filter_marks,omitzero"`
	FilterIdle  [2]bool     `json:"filter_idle,omitzero"`
	ResizeFloor *uint64     `json:"resize_floor,omitzero"`
	Respawned   *uint64     `json:"respawned,omitzero"`
	IdleAt      time.Time   `json:"idle_at,omitzero"`
	LifetimeAt  time.Time   `json:"lifetime_at,omitzero"`
	EverFed     bool        `json:"ever_fed,omitzero"`
	// GraceAt is a bridge's pending feed grace; FeedGrace the grace of the feed that was connected.
	GraceAt     time.Time    `json:"grace_at,omitzero"`
	FeedGrace   api.Duration `json:"feed_grace_ms,omitzero"`
	FeedTitle   *string      `json:"feed_title,omitzero"`
	FeedDir     *api.WorkDir `json:"feed_dir,omitzero"`
	PromptSeq   uint64       `json:"prompt_seq,omitzero"`
	PromptInput uint64       `json:"prompt_input,omitzero"`
	InputAtSeq  uint64       `json:"input_at_seq,omitzero"`
	Boxed       bool         `json:"boxed,omitzero"`
	// WriterColors are the colors a writer's terminal brought (AcquireOptions.Colors); states of builds before them
	// leave them out, and the restored session reports the spec's or the server's.
	WriterColors *api.Colors `json:"writer_colors,omitzero"`

	// The restore chain: the engine snapshot, the old engine's redraw of the terminal, and the terminal's seq and
	// output offset, for a terminal rebuilt from the redraw or from the raw output ring.
	Snapshot []byte `json:"snapshot,omitzero"`
	Redraw   []byte `json:"redraw,omitzero"`
	Cols     int    `json:"cols"`
	Rows     int    `json:"rows"`
	Seq      uint64 `json:"seq"`
	Offset   uint64 `json:"offset"`

	// Record is the recorder's state; a running recording's file is Frozen.Files[0]. RecUntil are its until
	// conditions.
	Record   *record.Suspended `json:"record,omitzero"`
	RecUntil []api.Condition   `json:"rec_until,omitzero"`
}

type savedResize struct {
	Offset uint64      `json:"offset"`
	Frame  api.Resized `json:"frame"`
}

// Frozen is a frozen session: its state, and the hand-over of its program for pty.Exec and Restore. Handoff.Master
// is -1 when there is no program to hand over (a bridge, or a program that ended).
type Frozen struct {
	State   []byte
	Handoff pty.Handoff
	// Files are open files the session hands to the next image, in the order Restore wants them back: the running
	// file recording's.
	Files []*os.File
	// Thaw undoes Freeze when the exec does not happen.
	Thaw func()
}

// Snapshot encodes the session without disturbing it: the copy a new binary decodes with Check before any holder
// switches to it.
func (s *Session) Snapshot(ctx context.Context) ([]byte, error) {
	var out []byte
	err := s.call(ctx, func() error {
		var err error
		out, _, _, err = s.save(false)
		s.snapRecorded = s.rec.Active()
		return err
	})
	return out, err
}

// Freeze stops all activity of the session for an exec: no input batch or writer input runs, the PTY is paused
// with no read in flight, and every byte read before is in the terminal and the ring. It returns the session's
// final state and the program's hand-over; the caller passes Handoff.Master (and Handoff.Hold, when set) to pty.Exec
// and the new image calls Restore. Thaw undoes Freeze if the exec fails.
func (s *Session) Freeze(ctx context.Context) (Frozen, error) {
	fr, err := s.freeze(ctx)
	if errors.Is(err, pty.ErrClosed) {
		// The program ended and its PTY was closed before its exit reached the loop; once it has, there is no
		// program to hand over.
		deadline := time.Now().Add(drainWait + time.Second)
		for time.Now().Before(deadline) {
			var running bool
			if err := s.do(ctx, func() { running = s.running() }); err != nil {
				return Frozen{}, err
			}
			if !running {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		fr, err = s.freeze(ctx)
	}
	return fr, err
}

func (s *Session) freeze(ctx context.Context) (Frozen, error) {
	if err := s.lockInput(ctx); err != nil {
		return Frozen{}, err
	}
	var t, draining *ptyTransport
	err := s.call(ctx, func() error {
		if s.rec.Active() && !s.snapRecorded {
			return errorf(api.CodeBusy, "a recording started after the new binary checked the state; upgrade again")
		}
		if pt, ok := s.tr.(*ptyTransport); ok {
			if s.running() {
				t = pt
			} else {
				draining = pt
			}
		}
		return nil
	})
	if err != nil {
		s.unlockInput()
		return Frozen{}, err
	}
	resume := func() {
		if t != nil {
			t.proc.Resume()
		}
		s.unlockInput()
	}
	if draining != nil {
		// The program ended, but its reader still collects what background children print, for up to drainWait;
		// output read after the save would be lost at the exec.
		select {
		case <-draining.readEnded:
		case <-time.After(drainWait + time.Second):
		case <-ctx.Done():
			s.unlockInput()
			return Frozen{}, ctx.Err()
		}
	}
	if t != nil {
		t.proc.Pause()
		if err := t.park(ctx); err != nil {
			resume()
			return Frozen{}, err
		}
	}
	// The loop saves the session and then stays blocked until Thaw or the exec, so nothing changes the session
	// after its state was taken: no call, attach stream, timer, or transport event.
	type result struct {
		fr  Frozen
		err error
	}
	res := make(chan result, 1)
	release := make(chan struct{})
	go func() {
		sent := false
		err := s.call(ctx, func() error {
			for drained := false; !drained; {
				select {
				case ev := <-s.events:
					s.handleTransport(ev)
				default:
					drained = true
				}
			}
			var r result
			var hasPTY bool
			var recFile *os.File
			if s.rec.Active() && !s.snapRecorded {
				// Started while the reader parked.
				sent = true
				res <- result{err: errorf(api.CodeBusy, "a recording started after the new binary checked the state; upgrade again")}
				return nil
			}
			r.fr.State, hasPTY, recFile, r.err = s.save(true)
			r.fr.Handoff.Master = -1
			if r.err == nil && t != nil && hasPTY {
				if r.fr.Handoff, r.err = t.proc.Handoff(); r.err != nil {
					s.rec.Unsuspend()
				}
			}
			if r.err == nil && recFile != nil {
				r.fr.Files = []*os.File{recFile}
			}
			sent = true
			res <- r
			if r.err != nil {
				return r.err
			}
			<-release
			return nil
		})
		if !sent {
			res <- result{err: err}
		}
	}()
	r := <-res
	if r.err != nil {
		resume()
		return Frozen{}, r.err
	}
	var once sync.Once
	r.fr.Thaw = func() {
		once.Do(func() {
			s.rec.Unsuspend()
			close(release)
			resume()
		})
	}
	return r.fr, nil
}

// save encodes the session and reports whether its program runs on a PTY to hand over. With suspend, it also
// suspends the recorder and returns the running recording's file; the caller unsuspends it when the exec does not
// happen. It runs on the loop.
func (s *Session) save(suspend bool) ([]byte, bool, *os.File, error) {
	snap, err := s.term.Snapshot()
	if err != nil {
		s.log.Warn("the engine snapshot failed; the new image restores from the redraw", "err", err)
		snap = nil
	}
	redraw, err := s.term.Redraw(int(s.term.Info().Terminal.History))
	if err != nil {
		s.log.Warn("the redraw failed; the new image may replay the raw output", "err", err)
		redraw = nil
	}
	cols, rows := s.term.Size()
	sv := saved{
		Version: savedPlain, ID: s.id, Spec: s.spec, Name: s.name, Meta: maps.Clone(s.meta), Created: s.created,
		Attention: s.attention, Seen: s.seen, Alerts: slices.Clone(s.alerts),
		State: s.state, PID: s.pid, Started: s.started, Ended: s.ended, Exit: clonePtr(s.exit), EndReason: s.endReason,
		Respawned: clonePtr(s.respawned), IdleAt: s.idleAt, LifetimeAt: s.lifetimeAt, EverFed: s.everFed,
		FeedTitle: clonePtr(s.feedTitle), FeedDir: clonePtr(s.feedDir), PromptSeq: s.promptSeq,
		PromptInput: s.promptInput, InputAtSeq: s.inputAtSeq, Boxed: s.boxed, WriterColors: clonePtr(s.writerColors),
		Snapshot: snap, Redraw: redraw, Cols: cols, Rows: rows, Seq: s.term.Seq(), Offset: s.term.Offset(),
	}
	if pt, ok := s.tr.(*ptyTransport); ok && s.running() && pt != nil {
		sv.HasPTY = true
	}
	for _, m := range s.resizes.marks {
		sv.Resizes = append(sv.Resizes, savedResize{Offset: m.offset, Frame: m.frame})
	}
	if s.resizes.hasFloor {
		sv.ResizeFloor = &s.resizes.floor
	}
	for i, m := range s.marks {
		sv.FilterMarks[i] = slices.Clone(m.offsets)
		sv.FilterIdle[i] = m.synced && m.shadow.Idle()
	}
	sv.GraceAt = s.graceAt
	if s.feed != nil {
		sv.FeedGrace = s.feed.opts.Grace
	}
	if s.rec.Active() {
		sv.Version = savedRecording
	}
	var recFile *os.File
	if suspend {
		st, f := s.rec.Suspend()
		sv.Record, recFile = &st, f
		if st.Active != nil {
			sv.RecUntil = slices.Clone(s.recUntil)
		}
	}
	data, err := api.Encode(sv)
	if err != nil && suspend {
		s.rec.Unsuspend()
		recFile = nil
	}
	return data, sv.HasPTY, recFile, err
}

func decodeSaved(state []byte) (saved, error) {
	var sv saved
	if err := api.DecodeLenient(state, &sv); err != nil {
		return sv, errorf(api.CodeDamaged, "the session state does not decode: %v", err)
	}
	if sv.Version < 1 || sv.Version > savedVersion {
		return sv, errorf(api.CodeDamaged, "session state version %d is not supported", sv.Version)
	}
	if sv.ID == "" {
		return sv, errorf(api.CodeDamaged, "the session state has no id")
	}
	return sv, nil
}

// Check decodes a session's state as Restore would, without a program: a new binary's canary before any holder
// switches to it. ring is the session's output ring as Restore would get it, or nil. Check returns the restore step
// that would work.
func Check(state []byte, ring Ring) (string, error) {
	sv, err := decodeSaved(state)
	if err != nil {
		return "", err
	}
	cfg := Config{Ring: ring}
	cfg.fill()
	if cfg.Ring == nil {
		cfg.Ring = NewRing(1, sv.Offset)
	}
	s := newSession(cfg, sv.Spec, sv.ID)
	t, method, err := s.restoreTerm(sv)
	if err != nil {
		return "", err
	}
	t.Close()
	return method, nil
}

// Restore rebuilds a session in a new image from its state and the hand-over of its program. It restores the
// terminal through the first step that works (the engine snapshot, the old engine's redraw, a replay of cfg.Ring),
// adopts the program, and nudges it with a resize unless the snapshot worked, so full-screen programs redraw. It
// returns the step that worked. Restore adopts the program last: when it fails, the PTY master is still open and
// the program not collected.
//
// cfg must carry the ring that held the session's output, rebuilt with the same offsets. Streams do not survive
// the exec; a lease and a bridge's feed get a grace period to come back.
//
// files are the files the old image handed over (Frozen.Files, in order). A running file recording goes on writing
// into its file without a gap or a repeat. Restore owns files once it succeeds; a failed Restore leaves them open
// for the caller.
//
// A nil state is the last resort when the state was lost: a session of cfg.Spec with a blank terminal that starts
// at the ring's end offset, adopting the program. Its recording, if one ran, ends with reason failed: its file gets
// the format's end, and the recording event and section report the end.
func Restore(ctx context.Context, cfg Config, state []byte, h pty.Handoff, files []*os.File) (*Session, string, error) {
	cfg.fill()
	var sv saved
	if state == nil {
		sv = bareSaved(cfg, h)
	} else {
		var err error
		if sv, err = decodeSaved(state); err != nil {
			return nil, "", err
		}
	}
	if cfg.ID != "" && cfg.ID != sv.ID {
		return nil, "", errorf(api.CodeDamaged, "the state is of session %s, not %s", sv.ID, cfg.ID)
	}
	s := newSession(cfg, sv.Spec, sv.ID)
	s.name, s.meta, s.created = sv.Name, sv.Meta, sv.Created
	s.attention, s.seen, s.alerts = sv.Attention, sv.Seen, sv.Alerts
	s.state, s.pid, s.started, s.ended = sv.State, sv.PID, sv.Started, sv.Ended
	s.exit, s.endReason, s.respawned = sv.Exit, sv.EndReason, sv.Respawned
	s.idleAt, s.lifetimeAt, s.everFed = sv.IdleAt, sv.LifetimeAt, sv.EverFed
	s.feedTitle, s.feedDir = sv.FeedTitle, sv.FeedDir
	s.promptSeq, s.promptInput, s.inputAtSeq = sv.PromptSeq, sv.PromptInput, sv.InputAtSeq
	s.boxed = sv.Boxed
	s.writerColors = sv.WriterColors // before restoreTerm, whose terminal reports them
	for _, r := range sv.Resizes {
		s.resizes.marks = append(s.resizes.marks, resizeMark{offset: r.Offset, frame: r.Frame})
	}
	if sv.ResizeFloor != nil {
		s.resizes.floor, s.resizes.hasFloor = *sv.ResizeFloor, true
	}
	for i, m := range s.marks {
		m.restore(sv.FilterMarks[i], sv.FilterIdle[i] && s.ring.End() == sv.Offset, s.ring)
	}
	t, method, err := s.restoreTerm(sv)
	if err != nil {
		return nil, "", err
	}
	if state == nil {
		method = "empty"
	}
	s.term = t
	s.rec = s.newRecorder()
	// Events and input before the upgrade were not carried over: a resume from before it reports a gap for them.
	s.evlog.floor, s.evlog.hasFloor = t.Offset(), true
	s.inputAt, s.hadInput = t.Offset(), true

	var proc *pty.Process
	if sv.HasPTY {
		if h.Master < 0 {
			t.Close()
			return nil, "", errorf(api.CodeDamaged, "the session had a program but the hand-over has none")
		}
		if proc, err = pty.Adopt(h); err != nil {
			t.Close()
			return nil, "", errorf(api.CodeInternal, "adopting the program: %v", err)
		}
	}
	if !sv.HasPTY && h.Master >= 0 {
		// Nothing runs on it; keep it out of the programs this image starts. Nothing below fails any more.
		os.NewFile(uintptr(h.Master), "pty").Close()
		if h.Hold != nil {
			os.NewFile(uintptr(*h.Hold), "pty slave").Close()
		}
	}
	go s.loop()
	// Past pty.Adopt nothing may fail: a failed Restore must leave the master open. The loop just started, so the
	// call runs; ctx does not cut it short.
	err = s.do(context.WithoutCancel(ctx), func() {
		now := s.clock.Now()
		switch {
		case proc != nil:
			s.usePTY(proc)
			if method != "snapshot" {
				cols, rows := s.term.Size()
				nudge := rows + 1
				if rows >= api.MaxRows {
					nudge = rows - 1
				}
				s.tr.resize(cols, nudge)
				s.tr.resize(cols, rows)
			}
		case s.spec.Transport == api.TransportBridge && s.running():
			s.tr = &bridge{s: s}
			switch {
			case !sv.GraceAt.IsZero():
				s.graceAt = sv.GraceAt
			case s.everFed:
				// The exec cut the feed off: it gets its own grace, and at least upgradeGrace.
				s.graceAt = now.Add(max(sv.FeedGrace.Std(), upgradeGrace))
			}
		}
		if s.spec.Lease && s.running() {
			s.leaseAt = now.Add(max(s.cfg.LeaseWait, upgradeGrace))
			s.updateState()
		}
		s.resumeRecording(sv, files)
		s.changed(api.SectionProcess, api.SectionClients)
	})
	if err != nil {
		s.Close()
		return nil, "", err
	}
	return s, method, nil
}

// bareSaved describes a session whose state was lost: cfg's spec, running the handed-over program, with nothing
// on its terminal.
func bareSaved(cfg Config, h pty.Handoff) saved {
	spec := cfg.Spec
	if spec.Transport == "" {
		spec.Transport = api.TransportPTY
	}
	if spec.Cols == 0 {
		spec.Cols = api.DefaultCols
	}
	if spec.Rows == 0 {
		spec.Rows = api.DefaultRows
	}
	sv := saved{Version: savedPlain, ID: cfg.ID, Spec: spec, Name: spec.Name, Meta: spec.Meta, Created: cfg.Created,
		State: api.StateRunning, PID: h.Pid, Started: cfg.Clock.Now(), HasPTY: h.Master >= 0, Cols: spec.Cols,
		Rows: spec.Rows}
	if cfg.Ring != nil {
		sv.Offset = cfg.Ring.End()
	}
	if spec.Group != "" {
		sv.Name = api.MemberName(spec.Group, spec.Member)
	}
	if h.Exit != nil {
		sv.State, sv.HasPTY = api.StateEnded, false
		e := exitOf(*h.Exit)
		sv.Exit = &e
	}
	return sv
}

// restoreTerm runs the restore chain for the terminal.
func (s *Session) restoreTerm(sv saved) (*term.Terminal, string, error) {
	opts := s.termOptions()
	var errs []error
	if len(sv.Snapshot) > 0 {
		t, err := term.Restore(sv.Snapshot, opts)
		if err == nil {
			return t, "snapshot", nil
		}
		errs = append(errs, fmt.Errorf("snapshot: %w", err))
	}
	opts.Cols, opts.Rows = sv.Cols, sv.Rows
	opts.StartSeq = sv.Seq + 1
	fresh := func(data []byte, start uint64) (*term.Terminal, error) {
		o := opts
		o.StartOffset = start
		t, err := term.New(o)
		if err != nil {
			return nil, err
		}
		if err := t.Write(data); err != nil {
			t.Close()
			return nil, err
		}
		s.collect = nil
		return t, nil
	}
	if len(sv.Redraw) > 0 && uint64(len(sv.Redraw)) <= sv.Offset {
		t, err := fresh(sv.Redraw, sv.Offset-uint64(len(sv.Redraw)))
		if err == nil {
			return t, "redraw", nil
		}
		errs = append(errs, fmt.Errorf("redraw: %w", err))
	}
	raw, ok := s.ring.Since(s.ring.Oldest())
	if !ok || s.ring.End() != sv.Offset {
		errs = append(errs, fmt.Errorf("replay: the ring ends at %d, the terminal at %d", s.ring.End(), sv.Offset))
		return nil, "", errorf(api.CodeDamaged, "restoring the terminal failed: %v", errors.Join(errs...))
	}
	t, err := fresh(raw, s.ring.Oldest())
	if err != nil {
		errs = append(errs, fmt.Errorf("replay: %w", err))
		return nil, "", errorf(api.CodeDamaged, "restoring the terminal failed: %v", errors.Join(errs...))
	}
	return t, "replay", nil
}

// resumeRecording takes the recorder over from the old image: the running recording goes on in its handed-over
// file, and the session watches its until conditions again. It runs on the loop.
func (s *Session) resumeRecording(sv saved, files []*os.File) {
	var f *os.File
	if len(files) > 0 {
		f = files[0]
	}
	if sv.Record == nil {
		if f != nil {
			// The state was lost while a recording ran: it ends in its file, and watchers learn that it ended.
			s.rec.Abandon(f)
			s.changed(api.SectionRecording)
		}
		return
	}
	if err := s.rec.Resume(*sv.Record, f); err != nil {
		s.log.Error("the recording could not go on after the upgrade", "err", err)
		s.changed(api.SectionRecording)
		return
	}
	if len(sv.RecUntil) > 0 && s.rec.Active() {
		if w, err := s.term.Wait(api.Until{Any: sv.RecUntil}); err == nil {
			s.recWait, s.recUntil = w, sv.RecUntil
		}
	}
	s.changed(api.SectionRecording)
}
