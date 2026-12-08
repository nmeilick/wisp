package soak

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/replica"
)

// kind is what a session runs and how the driver exercises it.
type kind string

const (
	kSteady kind = "steady" // generator at a steady rate, followed by an attach stream
	kRec    kind = "rec"    // steady generator with a rotating file recording
	kFlood  kind = "flood"  // generator with floods
	kExit   kind = "exit"   // generator that exits with a known code and is respawned
	kShell  kind = "shell"  // /bin/sh driven by input batches whose echo is checked
	kTUI    kind = "tui"    // the full-screen helper, whose screen is compared after every key
	kLock   kind = "lock"   // a shell that is locked and unlocked
)

func (k kind) generator() bool { return k == kSteady || k == kRec || k == kFlood || k == kExit }

// kindFor spreads kinds over the session slots in fixed proportions.
func kindFor(i int) kind {
	switch i % 20 {
	case 0, 1, 2:
		return kExit
	case 3, 4, 5:
		return kShell
	case 6, 7, 8:
		return kTUI
	case 9, 10:
		return kFlood
	case 11:
		return kRec
	case 12:
		return kLock
	}
	return kSteady
}

const (
	genCols = 100
	genRows = 30
)

// sess is one session the driver runs.
type sess struct {
	d    *Driver
	kind kind
	idx  int
	name string
	id   api.ID
	code int    // kExit: the exit code
	tid  string // kTUI: the id shown in the header

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	killed atomic.Bool // its holder was killed on purpose: lost is expected
	gone   atomic.Bool // removed on purpose

	mu         sync.Mutex // serializes actions that change or check the screen
	frame      int
	cols, rows int
	dirty      atomic.Bool // kTUI: the screen may be blank (a manager died in an upgrade) until the next redraw
	n          int         // kShell, kLock: inputs sent
	locked     bool
	tok        *client.Client // kLock: a client with the lock's token while locked

	f   *follower
	rep *replica.Replica // kTUI: a mirror fed by its own attach stream, compared with the frame after each redraw
	rec *lineChecker     // kRec: checks the recording across segments
	seg int              // kRec: segments verified
}

// svc is the service to reach the session with: the token client while it is locked.
func (s *sess) svc() wisp.Service {
	if s.tok != nil {
		return s.tok
	}
	if n := len(s.d.pool); n > 0 {
		return s.d.pool[s.idx%n]
	}
	return s.d.sys
}

func (s *sess) h() wisp.Session { return s.svc().Session(s.id) }

func (s *sess) alive() bool { return !s.killed.Load() && !s.gone.Load() && s.ctx.Err() == nil }

// spec is what the session starts with.
func (s *sess) spec() api.Spec {
	sp := api.Spec{Name: s.name, Cols: genCols, Rows: genRows, Meta: map[string]string{"soak": string(s.kind)}}
	gen := func(mode GenMode, rate, lines int) []string {
		return []string{s.d.self, "gen", "-mode", string(mode), "-rate", strconv.Itoa(rate), "-lines",
			strconv.Itoa(lines), "-code", strconv.Itoa(s.code), "-width", strconv.Itoa(genCols - 10)}
	}
	switch s.kind {
	case kSteady:
		sp.Program.Argv = gen(GenSteady, s.rate(2+mrand.IntN(150)), 0)
	case kRec:
		sp.Program.Argv = gen(GenSteady, s.rate(5+mrand.IntN(30)), 0)
		sp.Record = &api.RecordingSpec{Path: fmt.Sprintf("%s/rec/%s.cast", s.d.cfg.Dir, s.name)}
	case kFlood:
		sp.Program.Argv = gen(GenFlood, s.rate(5), 0)
	case kExit:
		sp.Program.Argv = gen(GenExit, s.rate(50+mrand.IntN(150)), s.rate(200+mrand.IntN(2800)))
	case kShell, kLock:
		sp.Program.Argv = []string{"/bin/sh", "-i"}
		sp.Cols, sp.Rows = 120, 40
	case kTUI:
		sp.Program.Argv = []string{s.d.self, "tui", "-id", s.tid}
		s.cols, s.rows = 80+mrand.IntN(40), 20+mrand.IntN(20)
		sp.Cols, sp.Rows = s.cols, s.rows
	}
	sp.Program.Env = s.d.programEnv()
	sp.Program.Dir = s.d.cfg.Dir + "/home"
	return sp
}

// newSession starts a session of kind k with its follower and worker.
func (d *Driver) newSession(ctx context.Context, k kind) (*sess, error) {
	d.mu.Lock()
	idx := d.nextIdx
	d.nextIdx++
	d.mu.Unlock()
	s := &sess{d: d, kind: k, idx: idx, name: fmt.Sprintf("%s-%d", k, idx), code: idx % 5}
	s.tid = fmt.Sprintf("t%d", idx)
	if k == kRec {
		s.rec = newLineChecker()
		s.rec.begin()
	}
	var h wisp.Session
	for attempt := 0; ; attempt++ {
		m := d.mark()
		err := d.call(ctx, 60*time.Second, func(ctx context.Context) error {
			var err error
			h, err = d.sys.Start(ctx, s.spec())
			return err
		})
		if err == nil {
			break
		}
		if errors.Is(err, api.CodeExists) && attempt > 0 {
			// An earlier attempt started it; the answer was lost to a disruption.
			id, rerr := d.sys.Resolve(ctx, s.name)
			if rerr == nil {
				h = d.sys.Session(id)
				break
			}
		}
		if !d.tolerable(m) || attempt > 20 || ctx.Err() != nil {
			return nil, fmt.Errorf("starting %s: %w", s.name, err)
		}
		d.tolerate("start", err)
		d.waitManager(ctx)
	}
	s.id = h.ID()
	// A session lives until it is retired, whatever context started it.
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	// Generator output has no escape sequences, so its attach streams carry the raw output unchanged and the
	// follower can check every byte. A TUI's stream may hold back an unfinished escape sequence at the end of a
	// frame; a replica follows it instead, and its screen must match the TUI's frame.
	if k.generator() {
		s.f = &follower{s: s, chk: newLineChecker()}
		s.wg.Go(func() { s.f.run(s.ctx) })
	}
	if k == kTUI {
		for attempt := 0; ; attempt++ {
			m := d.mark()
			var err error
			fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			s.rep, err = replica.Follow(fctx, s.svc().Session(s.id), replica.Options{Label: "soak-replica",
				MaxBackoff: time.Second})
			cancel()
			if err == nil {
				break
			}
			if !d.tolerable(m) || attempt > 20 {
				d.violate("replica", "%s: %v", s.name, err)
				break
			}
			d.tolerate("replica", err)
			d.waitManager(ctx)
		}
	}
	switch k {
	case kShell, kLock:
		s.wg.Go(func() { s.shellLoop(s.ctx) })
	case kTUI:
		s.wg.Go(func() { s.tuiLoop(s.ctx) })
	case kExit:
		s.wg.Go(func() { s.exitLoop(s.ctx) })
	}
	d.mu.Lock()
	d.sessions = append(d.sessions, s)
	d.mu.Unlock()
	d.count("sessions_started")
	d.count("sessions_started:" + string(k))
	return s, nil
}

// retire stops the session's goroutines, removes the session, and forgets it.
func (s *sess) retire(ctx context.Context) {
	s.gone.Store(true)
	s.cancel()
	s.wg.Wait()
	d := s.d
	for attempt := 0; attempt < 20; attempt++ {
		m := d.mark()
		err := d.call(ctx, 60*time.Second, func(ctx context.Context) error {
			svc := wisp.Service(d.sys)
			if s.tok != nil {
				svc = s.tok
			}
			return svc.Session(s.id).Remove(ctx, api.RemoveOptions{Force: true})
		})
		if err == nil || errors.Is(err, api.CodeNoSession) {
			break
		}
		if !d.tolerable(m) {
			d.violate("remove", "removing %s: %v", s.name, err)
			break
		}
		d.tolerate("remove", err)
		d.waitManager(ctx)
	}
	if s.tok != nil {
		_ = s.tok.Close()
	}
	if s.rep != nil {
		_ = s.rep.Close()
	}
	d.mu.Lock()
	for i, x := range d.sessions {
		if x == s {
			d.sessions = append(d.sessions[:i], d.sessions[i+1:]...)
			break
		}
	}
	d.mu.Unlock()
}

// scaled divides a duration by a scale factor of the run.
func scaled(d time.Duration, by float64) time.Duration { return time.Duration(float64(d) / by) }

// rate multiplies a generator rate by the run's rate scale.
func (s *sess) rate(r int) int { return max(1, int(float64(r)*s.d.cfg.RateScale)) }

// sleep waits for a random time between lo and hi, or until ctx ends.
func sleep(ctx context.Context, lo, hi time.Duration) bool {
	t := time.NewTimer(randDur(lo, hi))
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitManager waits until the manager serves again, at most five minutes, so a caller holding a session's lock
// cannot wedge the disruption that waits for that lock.
func (d *Driver) waitManager(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		if d.chaosActive.Load() == 0 && d.mgr.running() != 0 {
			return
		}
		sleep(ctx, 200*time.Millisecond, 400*time.Millisecond)
	}
}

// follower keeps an attach stream on a session, resumes it by offset after every disconnect, and checks that the
// output arrives exactly once: contiguous offsets, and for generators contiguous line numbers, except across gaps the
// stream reported with a reset.
type follower struct {
	s   *sess
	mu  sync.Mutex
	has bool
	off uint64
	chk *lineChecker
}

func (f *follower) offset() (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.off, f.has
}

func (f *follower) run(ctx context.Context) {
	d, s := f.s.d, f.s
	for ctx.Err() == nil && s.alive() {
		o := api.AttachOptions{Role: api.RoleViewer, Respawn: true, Label: "soak"}
		resumed := false
		if off, ok := f.offset(); ok && mrand.IntN(10) != 0 {
			o.From, resumed = &off, true
		}
		m := d.mark()
		var a wisp.Attachment
		err := d.call(ctx, 60*time.Second, func(cctx context.Context) error {
			var err error
			a, err = s.h().Attach(cctx, o)
			return err
		})
		if err != nil {
			if !s.alive() || ctx.Err() != nil {
				return
			}
			if d.tolerable(m) {
				d.tolerate("attach", err)
				d.waitManager(ctx)
				continue
			}
			d.violate("attach", "%s: attach failed: %v", s.name, err)
			sleep(ctx, time.Second, 2*time.Second)
			continue
		}
		d.count("attaches")
		if resumed {
			d.count("attach_resumes")
		}
		f.stream(ctx, a, resumed, m)
	}
}

// stream reads one attach stream until it ends, the session goes, or the follower detaches on purpose.
func (f *follower) stream(ctx context.Context, a wisp.Attachment, resumed bool, m uint64) {
	d, s := f.s.d, f.s
	detachAt := time.Now().Add(randDur(scaled(20*time.Second, d.cfg.ChurnScale), scaled(180*time.Second, d.cfg.ChurnScale)))
	rctx, cancel := context.WithDeadline(ctx, detachAt.Add(60*time.Second))
	defer cancel()
	first := true
	for {
		if time.Now().After(detachAt) {
			cctx, ccancel := context.WithTimeout(ctx, 10*time.Second)
			err := a.Close(cctx)
			ccancel()
			if err == nil {
				d.count("detaches")
			} else {
				d.count("detach_errors")
			}
			return
		}
		fr, err := a.Recv(rctx)
		if err != nil {
			if !s.alive() || ctx.Err() != nil {
				return
			}
			if rctx.Err() != nil {
				d.count("detaches_abrupt")
				return
			}
			if d.tolerable(m) {
				d.tolerate("stream", err)
				d.waitManager(ctx)
				return
			}
			d.violate("stream", "%s: stream broke without a disruption: %v", s.name, err)
			return
		}
		switch v := fr.(type) {
		case api.Reset:
			f.reset(v, resumed && first)
		case api.Output:
			f.output(v, resumed && first)
		case api.Respawned:
			f.mu.Lock()
			if f.has && v.Offset != f.off {
				d.violate("respawn-offset", "%s: respawn at offset %d, stream at %d", s.name, v.Offset, f.off)
			}
			f.mu.Unlock()
			d.count("respawn_frames")
		case api.Exited:
			d.count("exit_frames")
			if s.kind == kExit && !s.killed.Load() {
				if v.EndedBy != "" || v.Code == nil || *v.Code != s.code {
					d.violate("exit-code", "%s: exit frame %+v, want code %d", s.name, v.Exit, s.code)
				}
			}
		case api.End:
			if !s.alive() {
				return
			}
			d.count("ends:" + string(v.Reason))
			if v.Reason != api.EndTooSlow && !d.tolerable(m) {
				d.violate("stream-end", "%s: stream ended (%s %v) without a disruption", s.name, v.Reason, v.Error)
			}
			return
		}
		first = false
	}
}

func (f *follower) reset(v api.Reset, resumeAnswer bool) {
	d, s := f.s.d, f.s
	f.mu.Lock()
	defer f.mu.Unlock()
	d.count("resets")
	if v.Resync {
		d.count("resyncs")
	}
	switch {
	case !f.has:
	case v.Offset < f.off:
		d.violate("reset-back", "%s: reset at offset %d before the applied offset %d", s.name, v.Offset, f.off)
	case v.Offset > f.off:
		d.stats.add("gap_bytes", int64(v.Offset-f.off))
		d.count("gaps")
		if resumeAnswer {
			d.count("resume_gaps")
		}
	}
	if f.chk != nil {
		if v.Offset == 0 {
			f.chk.begin()
		} else if !f.has || v.Offset != f.off {
			f.chk.gap()
		}
	}
	f.has, f.off = true, v.Offset
}

func (f *follower) output(v api.Output, resumeAnswer bool) {
	d, s := f.s.d, f.s
	f.mu.Lock()
	defer f.mu.Unlock()
	start := v.Offset - uint64(len(v.Data))
	switch {
	case !f.has:
		d.violate("output-first", "%s: output at %d before any reset", s.name, start)
	case start < f.off:
		d.violate("duplicate", "%s: output %d..%d repeats bytes before the applied offset %d", s.name, start, v.Offset,
			f.off)
	case start > f.off:
		d.violate("hole", "%s: output starts at %d, the applied offset is %d: %d bytes missing without a gap report",
			s.name, start, f.off, start-f.off)
	}
	if resumeAnswer {
		d.count("resumes_exact")
	}
	if f.chk != nil {
		if start != f.off {
			f.chk.gap()
		}
		for _, bad := range f.chk.feed(v.Data) {
			d.violate("sequence", "%s: %s", s.name, bad)
		}
	}
	f.has, f.off = true, v.Offset
	d.stats.add("output_bytes", int64(len(v.Data)))
}

// shellLoop types commands into a shell and checks that each one is echoed and runs.
func (s *sess) shellLoop(ctx context.Context) {
	in := s.d.cfg.InputScale
	for sleep(ctx, scaled(time.Second, in), scaled(4*time.Second, in)) && s.alive() {
		s.mu.Lock()
		s.shellOnce(ctx)
		s.mu.Unlock()
	}
}

// shellOnce types one command and checks its echo and its result; s.mu is held.
func (s *sess) shellOnce(ctx context.Context) bool {
	d := s.d
	s.n++
	cmd := fmt.Sprintf("echo Q$((%d*7+3))Z", s.n)
	want := fmt.Sprintf("Q%dZ", s.n*7+3)
	m := d.mark()
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		_, err := s.h().Input(ctx, api.Batch{Steps: []api.Step{{Text: cmd + "\n"}}})
		return err
	})
	if err != nil {
		if !s.alive() {
			return false
		}
		if !d.tolerable(m) {
			d.violate("input", "%s: input failed: %v", s.name, err)
			return false
		}
		d.tolerate("input", err)
		d.count("inputs_unknown")
		d.waitManager(ctx)
		// The batch may or may not have been written; if its echo shows, its result must follow.
		if s.screenHas(ctx, cmd) {
			s.expectEcho(ctx, cmd, want, true)
		}
		return false
	}
	d.count("inputs")
	return s.expectEcho(ctx, cmd, want, false)
}

// expectEcho waits for a command's echo and result; written reports that the input is known to have been written.
func (s *sess) expectEcho(ctx context.Context, cmd, want string, retried bool) bool {
	d := s.d
	for attempt := 0; attempt < 5; attempt++ {
		m := d.mark()
		var res api.WaitResult
		err := d.call(ctx, 60*time.Second, func(ctx context.Context) error {
			var err error
			res, err = s.h().Wait(ctx, api.Until{Any: []api.Condition{{All: []api.Condition{{Text: cmd}, {Text: want}}}},
				Timeout: api.Duration(40 * time.Second)})
			return err
		})
		if !s.alive() {
			return false
		}
		if err != nil {
			if d.tolerable(m) {
				d.tolerate("wait", err)
				d.waitManager(ctx)
				continue
			}
			d.violate("wait", "%s: wait failed: %v", s.name, err)
			return false
		}
		if res.Outcome == api.OutcomeMet {
			d.count("echoes")
			return true
		}
		if d.tolerable(m) {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		scr, _ := s.screen(ctx)
		d.violate("echo", "%s: %q did not echo %q (outcome %s, retried %v); screen tail: %q", s.name, cmd, want,
			res.Outcome, retried, tail(scr.Text, 300))
		return false
	}
	if ctx.Err() == nil {
		d.violate("echo", "%s: %q: gave up after repeated disruptions", s.name, cmd)
	}
	return false
}

func tail(s string, n int) string {
	s = strings.TrimRight(s, " \n")
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (s *sess) screen(ctx context.Context) (api.Screen, error) {
	var scr api.Screen
	err := s.d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		scr, err = s.h().Screen(ctx, api.ViewSpec{Format: api.FormatPlain})
		return err
	})
	return scr, err
}

// screenHas reports whether text shows on the screen or in the history.
func (s *sess) screenHas(ctx context.Context, text string) bool {
	for attempt := 0; attempt < 5 && s.alive(); attempt++ {
		var scr api.Screen
		err := s.d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			var err error
			scr, err = s.h().Screen(ctx, api.ViewSpec{Format: api.FormatPlain, Scrollback: true, Tail: 2000})
			return err
		})
		if err == nil {
			return strings.Contains(scr.Text, text)
		}
		s.d.waitManager(ctx)
	}
	return false
}

// tuiLoop presses keys in the TUI, sometimes resizes it, and compares the whole screen after each redraw.
func (s *sess) tuiLoop(ctx context.Context) {
	in := s.d.cfg.InputScale
	for sleep(ctx, scaled(time.Second, in), scaled(5*time.Second, in)) && s.alive() {
		s.mu.Lock()
		if mrand.IntN(10) == 0 {
			s.tuiResize(ctx)
		} else {
			s.tuiKey(ctx)
		}
		s.mu.Unlock()
	}
}

func (s *sess) header() string {
	return fmt.Sprintf("TUI %s f=%d %dx%d", s.tid, s.frame, s.cols, s.rows)
}

func (s *sess) tuiKey(ctx context.Context) {
	d := s.d
	m := d.mark()
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		_, err := s.h().Input(ctx, api.Batch{Steps: []api.Step{{Text: "n"}}})
		return err
	})
	if err != nil {
		if !s.alive() {
			return
		}
		if !d.tolerable(m) {
			d.violate("input", "%s: key failed: %v", s.name, err)
			return
		}
		d.tolerate("input", err)
		d.waitManager(ctx)
		s.tuiResync(ctx)
		return
	}
	d.count("tui_keys")
	s.frame++
	s.tuiCheck(ctx, m)
}

func (s *sess) tuiResize(ctx context.Context) {
	d := s.d
	cols, rows := 60+mrand.IntN(80), 15+mrand.IntN(30)
	m := d.mark()
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error { return s.h().Resize(ctx, cols, rows) })
	if err != nil {
		if !s.alive() {
			return
		}
		if !d.tolerable(m) {
			d.violate("resize", "%s: resize failed: %v", s.name, err)
			return
		}
		d.tolerate("resize", err)
		d.waitManager(ctx)
		s.tuiResync(ctx)
		return
	}
	d.count("tui_resizes")
	s.cols, s.rows = cols, rows
	s.tuiCheck(ctx, m)
}

// tuiCheck waits for the header of the expected frame and compares the screen; s.mu is held.
func (s *sess) tuiCheck(ctx context.Context, m uint64) {
	d := s.d
	var res api.WaitResult
	err := d.call(ctx, 60*time.Second, func(ctx context.Context) error {
		var err error
		res, err = s.h().Wait(ctx, api.Until{Any: []api.Condition{{Text: s.header()}},
			Timeout: api.Duration(40 * time.Second)})
		return err
	})
	if !s.alive() {
		return
	}
	if err != nil || res.Outcome != api.OutcomeMet {
		if d.tolerable(m) || s.dirty.Load() {
			if err != nil {
				d.tolerate("wait", err)
			}
			d.waitManager(ctx)
			s.tuiResync(ctx)
			return
		}
		if ctx.Err() != nil {
			return
		}
		scr, _ := s.screen(ctx)
		d.violate("tui-redraw", "%s: header %q did not show (err %v, outcome %s); top: %q", s.name, s.header(), err,
			res.Outcome, head(scr.Text, 200))
		s.tuiResync(ctx)
		return
	}
	s.verifyTUI(ctx, false)
}

func head(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// tuiResync learns the frame and size the TUI shows after an action whose outcome is unknown; s.mu is held.
func (s *sess) tuiResync(ctx context.Context) {
	scr, err := s.screen(ctx)
	if err != nil {
		return
	}
	first, _, _ := strings.Cut(scr.Text, "\n")
	var id string
	var f, c, r int
	if n, _ := fmt.Sscanf(strings.TrimSpace(first), "TUI %s f=%d %dx%d", &id, &f, &c, &r); n == 4 && id == s.tid {
		s.frame = f
		s.cols, s.rows = scr.Cols, scr.Rows
	} else {
		// A blank or partial screen: the next key redraws it. Learn the size at least.
		s.cols, s.rows = scr.Cols, scr.Rows
		s.dirty.Store(true)
	}
	d := s.d
	d.count("tui_resyncs")
}

// verifyTUI compares the screen with the frame the TUI must show; s.mu is held. After a disruption that may blank
// the screen (dirty), a mismatch only counts.
func (s *sess) verifyTUI(ctx context.Context, quiet bool) {
	d := s.d
	scr, err := s.screen(ctx)
	if err != nil {
		return
	}
	got := strings.Split(scr.Text, "\n")
	want := tuiRows(s.tid, s.frame, s.cols, s.rows)
	if scr.Cols != s.cols || scr.Rows != s.rows {
		want = nil
	}
	if diff := compareRows(got, want); diff != "" || !scr.AltScreen {
		if s.dirty.Load() || quiet {
			d.count("tui_mismatch_tolerated")
			return
		}
		d.violate("tui-screen", "%s: frame %d at %dx%d (screen %dx%d alt %v): %s", s.name, s.frame, s.cols, s.rows,
			scr.Cols, scr.Rows, scr.AltScreen, diff)
		return
	}
	s.dirty.Store(false)
	d.count("tui_screens_ok")
	s.verifyReplica(ctx)
}

// verifyReplica waits for the replica to show the frame the server showed and compares its screen; s.mu is held.
func (s *sess) verifyReplica(ctx context.Context) {
	d := s.d
	if s.rep == nil {
		return
	}
	select {
	case <-s.rep.Done():
		if s.alive() {
			d.violate("replica", "%s: the replica stopped following: %v", s.name, s.rep.Err())
			s.rep = nil
		}
		return
	default:
	}
	// The TUI is idle now: the frame ends at the session's current offset, which the replica must reach.
	m := d.mark()
	var st api.SessionInfo
	if err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		st, err = s.h().Status(ctx)
		return err
	}); err != nil || st.Activity == nil {
		return
	}
	deadline := time.Now().Add(60 * time.Second)
	for s.rep.Offset() < st.Activity.Offset {
		if time.Now().After(deadline) {
			if d.tolerable(m) {
				d.count("replica_lagging_tolerated")
				return
			}
			d.violate("replica", "%s: the replica stays at offset %d, the session is at %d", s.name, s.rep.Offset(),
				st.Activity.Offset)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	scr, err := s.rep.Screen(api.ViewSpec{Format: api.FormatPlain})
	if err != nil {
		return
	}
	want := tuiRows(s.tid, s.frame, s.cols, s.rows)
	if scr.Cols != s.cols || scr.Rows != s.rows {
		want = nil
	}
	if diff := compareRows(strings.Split(scr.Text, "\n"), want); diff != "" {
		d.violate("replica-screen", "%s: frame %d at %dx%d (replica %dx%d): %s", s.name, s.frame, s.cols, s.rows,
			scr.Cols, scr.Rows, diff)
		return
	}
	d.count("replica_screens_ok")
}

// compareRows compares screen rows ignoring trailing blanks; it describes the first difference.
func compareRows(got, want []string) string {
	if want == nil {
		return "size differs"
	}
	n := max(len(got), len(want))
	for i := range n {
		var g, w string
		if i < len(got) {
			g = strings.TrimRight(got[i], " ")
		}
		if i < len(want) {
			w = strings.TrimRight(want[i], " ")
		}
		if g != w {
			return fmt.Sprintf("row %d is %.60q, want %.60q", i, g, w)
		}
	}
	return ""
}

// exitLoop respawns a generator each time it exits, after checking its exit status.
func (s *sess) exitLoop(ctx context.Context) {
	d := s.d
	for sleep(ctx, 500*time.Millisecond, 2*time.Second) && s.alive() {
		m := d.mark()
		var st api.SessionInfo
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			var err error
			st, err = s.h().Status(ctx)
			return err
		})
		if err != nil {
			if !s.alive() {
				return
			}
			if d.tolerable(m) {
				d.tolerate("status", err)
				d.waitManager(ctx)
				continue
			}
			d.violate("status", "%s: %v", s.name, err)
			continue
		}
		if st.Process == nil || st.Process.State != api.StateEnded {
			continue
		}
		if e := st.Process.Exit; e == nil || e.EndedBy != "" || e.Code == nil || *e.Code != s.code {
			d.violate("exit-status", "%s: ended with %+v, want code %d", s.name, e, s.code)
		}
		if !sleep(ctx, 200*time.Millisecond, 3*time.Second) {
			return
		}
		m = d.mark()
		err = d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			_, err := s.h().Respawn(ctx, api.RespawnOptions{})
			return err
		})
		switch {
		case err == nil:
			d.count("respawns")
		case !s.alive():
			return
		case d.tolerable(m) || errors.Is(err, api.CodeRunning):
			d.tolerate("respawn", err)
		default:
			d.violate("respawn", "%s: %v", s.name, err)
		}
	}
}

// newToken returns a fresh token secret.
func newToken() string {
	t, err := api.NewToken(rand.Reader)
	if err != nil {
		panic(err)
	}
	return t
}
