package soak

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
)

// Run runs one soak: it sets up the realm, starts the sessions, runs the chaos phase for cfg.Duration, checks the
// end state, tears everything down, and writes the results into the run directory (summary.json, summary.txt,
// memory.jsonl, logs/). It returns an error when the run could not be carried out; violations of wisp's guarantees
// are results, counted in the summary.
func Run(ctx context.Context, cfg Config) (*Summary, error) {
	d, err := newDriver(cfg)
	if err != nil {
		return nil, err
	}
	d.log.Info("soak starting", "dir", d.cfg.Dir, "sessions", d.cfg.Sessions, "duration", d.cfg.Duration)
	if err := d.mgr.start(ctx, true); err != nil {
		return nil, err
	}
	d.sys, err = client.Dial(ctx, client.Target{Unix: d.sock})
	if err != nil {
		d.mgr.kill()
		return nil, err
	}
	if err := d.dialPool(ctx); err != nil {
		d.mgr.kill()
		return nil, err
	}
	started := time.Now()
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i := range d.cfg.Sessions {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if _, err := d.newSession(ctx, kindFor(i)); err != nil {
				d.violate("start", "%v", err)
			}
		})
	}
	wg.Wait()
	d.log.Info("sessions started", "n", len(d.list()), "took", time.Since(started).Round(time.Millisecond))

	sampler := newSampler(d)
	sctx, stopSampler := context.WithCancel(ctx)
	var bg sync.WaitGroup
	bg.Go(func() { sampler.run(sctx) })
	bg.Go(func() { d.statusLoop(sctx, started) })

	chaosStart := time.Now()
	// Disruptions under way when the chaos phase ends may finish a little later, never long after.
	hard, cancelHard := context.WithDeadline(ctx, chaosStart.Add(d.cfg.Duration+3*time.Minute))
	defer cancelHard()
	d.hard.Store(&hard)
	cctx, cancel := context.WithDeadline(ctx, chaosStart.Add(d.cfg.Duration))
	var wd sync.WaitGroup
	wd.Go(func() { d.watchdog(cctx) })
	d.chaos(cctx)
	cancel()
	wd.Wait()
	d.log.Info("chaos phase over", "took", time.Since(chaosStart).Round(time.Second))

	// The end-of-run checks and the teardown are bounded too, so a run never overruns by much; whatever is left
	// of the run's processes afterwards is killed.
	fctx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancelFinish()
	d.finishCtx.Store(&fctx)
	d.finish(fctx)
	if fctx.Err() != nil {
		d.record("overrun", "the end-of-run checks did not finish within %s", finishTimeout)
	}
	d.mgr.expectExit()
	d.mgr.kill()
	killRealm(d.cfg.Dir)
	stopSampler()
	bg.Wait()
	sampler.sampleOnce(fctx, true)
	sum := d.summarize(sampler, time.Since(started), time.Since(chaosStart))
	return sum, nil
}

func (d *Driver) list() []*sess {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.sessions)
}

// pick returns a random live session whose kind is one of ks.
func (d *Driver) pick(ks ...kind) *sess {
	var c []*sess
	for _, s := range d.list() {
		if s.alive() && slices.Contains(ks, s.kind) {
			c = append(c, s)
		}
	}
	if len(c) == 0 {
		return nil
	}
	return c[mrand.IntN(len(c))]
}

// chaos runs disruptions one after another until ctx ends.
func (d *Driver) chaos(ctx context.Context) {
	nextUpgrade := time.Now().Add(randDur(d.cfg.UpgradeEvery/2, d.cfg.UpgradeEvery*3/2))
	calmFrom := time.Now().Add(d.cfg.Duration - d.cfg.Calm)
	calm := false
	for sleep(ctx, d.cfg.ChaosEvery/2, d.cfg.ChaosEvery*3/2) {
		if !calm && d.cfg.Calm > 0 && time.Now().After(calmFrom) {
			calm = true
			d.event("calm phase: no more manager kills, so one manager lives on")
			d.log.Info("calm phase begins", "manager", d.mgr.running())
		}
		if time.Now().After(nextUpgrade) {
			d.upgrade(ctx, !calm && mrand.IntN(5) == 0)
			nextUpgrade = time.Now().Add(randDur(d.cfg.UpgradeEvery/2, d.cfg.UpgradeEvery*3/2))
			continue
		}
		r := mrand.Float64()
		switch {
		case r < 0.4 && calm:
			d.churn(ctx)
		case r < 0.4:
			d.managerChaos(ctx)
		case r < 0.5:
			d.killHolder(ctx)
		case r < 0.68:
			d.lockToggle(ctx)
		case r < 0.75:
			d.daemonTokenToggle(ctx)
		case r < 0.88:
			d.rotate(ctx)
		default:
			d.churn(ctx)
		}
	}
}

// restart starts the manager again, retrying until it serves, and counts the sessions it adopted.
func (d *Driver) restart(ctx context.Context) {
	for attempt := 0; ; attempt++ {
		err := d.mgr.start(ctx, true)
		if err == nil || errors.Is(err, errRunning) {
			break
		}
		d.violate("manager-start", "attempt %d: %v", attempt, err)
		d.mgr.kill()
		if ctx.Err() != nil || attempt >= 2 {
			return
		}
		time.Sleep(time.Second)
	}
	var info api.DaemonInfo
	if err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		info, err = d.sys.Daemon(ctx)
		return err
	}); err == nil {
		n := info.Sessions.Running + info.Sessions.Ended + info.Sessions.Lost
		d.stats.add("adoptions", int64(n))
		d.event("manager pid %d epoch %d version %s adopted %d sessions (%d running, %d ended, %d lost)", info.PID,
			info.Epoch, info.Version, n, info.Sessions.Running, info.Sessions.Ended, info.Sessions.Lost)
	}
}

// managerChaos kills the manager with SIGKILL and starts it again: right away, after an outage, or after killing
// a second manager in the middle of its adoption.
func (d *Driver) managerChaos(ctx context.Context) {
	done := d.disrupt()
	r := mrand.Float64()
	pid := d.mgr.running()
	d.mgr.kill()
	d.count("manager_kills")
	switch {
	case r < 0.2:
		if err := d.mgr.start(ctx, false); err == nil {
			sleep(ctx, 10*time.Millisecond, 600*time.Millisecond)
			d.mgr.kill()
			d.count("manager_kills")
			d.count("manager_kills_in_adoption")
		}
		d.event("killed manager %d, then a second one during its adoption", pid)
	case r < 0.35:
		out := randDur(5*time.Second, 30*time.Second)
		d.event("killed manager %d, outage of %s", pid, out.Round(time.Millisecond))
		d.count("manager_outages")
		t := time.NewTimer(out)
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	default:
		d.event("killed manager %d", pid)
	}
	d.restart(d.hardCtx())
	done()
	d.verifyAll(d.hardCtx(), "after manager restart")
}

// upgrade moves every holder to the other build. With interrupt it kills the manager in the middle of the upgrade,
// which may leave sessions with blank screens (their state lived in the dead manager), reported as gaps.
func (d *Driver) upgrade(ctx context.Context, interrupt bool) {
	ctx = d.hardCtx()
	next, version := "b", d.cfg.VersionB
	d.mu.Lock()
	if d.version == d.cfg.VersionB {
		next, version = "a", d.cfg.VersionA
	}
	d.mu.Unlock()
	if err := d.install(next); err != nil {
		d.violate("install", "%v", err)
		return
	}
	done := d.disrupt()
	defer done()
	start := time.Now()
	type result struct {
		out []api.SessionUpgrade
		err error
	}
	ch := make(chan result, 1)
	go func() {
		var r result
		r.err = d.call(ctx, 10*time.Minute, func(ctx context.Context) error {
			var err error
			r.out, err = d.sys.UpgradeSessions(ctx)
			return err
		})
		ch <- r
	}()
	if interrupt {
		sleep(ctx, 200*time.Millisecond, 3*time.Second)
		pid := d.mgr.running()
		d.mgr.kill()
		d.count("manager_kills")
		d.count("upgrades_interrupted")
		r := <-ch
		d.event("upgrade to %s interrupted by killing manager %d after %s (%d outcomes, err %v)", version, pid,
			time.Since(start).Round(time.Millisecond), len(r.out), r.err)
		for _, s := range d.list() {
			if s.kind == kTUI {
				s.dirty.Store(true)
			}
		}
		d.restart(ctx)
		d.mu.Lock()
		d.version = version
		d.mu.Unlock()
		done()
		d.verifyAll(ctx, "after interrupted upgrade")
		return
	}
	r := <-ch
	took := time.Since(start)
	if r.err != nil {
		d.violate("upgrade", "upgrade to %s failed after %s: %v", version, took.Round(time.Millisecond), r.err)
		return
	}
	d.count("upgrades")
	methods := map[string]int{}
	var slowest time.Duration
	for _, o := range r.out {
		d.count("holder_upgrades")
		methods[o.Method]++
		slowest = max(slowest, o.Duration.Std())
		switch {
		case o.Error != "" || o.Fallback:
			d.violate("holder-upgrade", "%s: fallback %v error %q", o.ID, o.Fallback, o.Error)
		case o.To != version:
			d.violate("holder-upgrade", "%s: upgraded to %q, want %q", o.ID, o.To, version)
		}
	}
	for m, n := range methods {
		d.stats.add("upgrade_method:"+m, int64(n))
	}
	d.mu.Lock()
	d.version = version
	d.mu.Unlock()
	d.event("upgraded %d holders to %s in %s (slowest %s, methods %v)", len(r.out), version,
		took.Round(time.Millisecond), slowest.Round(time.Millisecond), methods)
	done()
	d.verifyAll(ctx, "after upgrade")
}

// killHolder kills one session's holder with SIGKILL and checks that the session becomes lost and its program ends.
func (d *Driver) killHolder(context.Context) {
	ctx := d.hardCtx()
	s := d.pick(kSteady, kFlood, kExit, kShell, kTUI)
	if s == nil {
		return
	}
	var info api.DaemonInfo
	var st api.SessionInfo
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		if info, err = d.sys.Daemon(ctx); err != nil {
			return err
		}
		st, err = s.h().Status(ctx)
		return err
	})
	if err != nil {
		d.violate("status", "before killing %s's holder: %v", s.name, err)
		return
	}
	hpid := 0
	for _, p := range info.Memory.Processes {
		if p.Session == s.id {
			hpid = p.PID
		}
	}
	ppid := 0
	if st.Process != nil && st.Process.State == api.StateRunning {
		ppid = st.Process.PID
	}
	if hpid == 0 && ppid != 0 {
		// The holder missed the memory question's deadline; the program's parent is the holder.
		// Only a process of this run counts: a program whose holder died was reparented elsewhere.
		mine, parent := scanProcs(d.cfg.Dir)
		hpid = 0
		if p, ok := mine[parent[ppid]]; ok && strings.Contains(p.cmd, "holder") {
			hpid = p.pid
			d.count("holder_pid_from_parent")
		}
	}
	if hpid <= 1 {
		d.count("holder_kill_skipped")
		return
	}
	s.mu.Lock()
	s.killed.Store(true)
	_ = syscall.Kill(hpid, syscall.SIGKILL)
	s.mu.Unlock()
	d.count("holder_kills")
	d.event("killed holder %d of %s (program %d)", hpid, s.name, ppid)
	start := time.Now()
	lost := false
	for time.Since(start) < 30*time.Second && !lost && ctx.Err() == nil {
		var st api.SessionInfo
		if err := d.call(ctx, 10*time.Second, func(ctx context.Context) error {
			var err error
			st, err = d.sys.Session(s.id).Status(ctx)
			return err
		}); err == nil && st.Process != nil && (st.Process.State == api.StateLost ||
			ppid == 0 && st.Process.State == api.StateEnded) {
			// A session whose program had already ended keeps its known exit: it ends as ended, not lost.
			lost = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !lost && ctx.Err() == nil {
		d.violate("lost", "%s: not lost 30 s after its holder %d was killed", s.name, hpid)
	} else {
		d.stats.add("lost_detect_ms", time.Since(start).Milliseconds())
	}
	if ppid != 0 {
		for time.Since(start) < 10*time.Second && alive(ppid) {
			time.Sleep(100 * time.Millisecond)
		}
		if alive(ppid) {
			d.violate("orphan-program", "%s: program %d still runs 10 s after its holder %d died", s.name, ppid, hpid)
		} else {
			d.count("programs_ended_with_holder")
		}
	}
	s.retire(ctx)
	if _, err := d.newSession(ctx, s.kind); err != nil {
		d.violate("start", "replacing %s: %v", s.name, err)
	}
}

// churn ends one healthy session on purpose and starts a new one of the same kind.
func (d *Driver) churn(context.Context) {
	ctx := d.hardCtx()
	s := d.pick(kSteady, kFlood, kShell, kTUI, kExit)
	if s == nil {
		return
	}
	d.count("churns")
	d.event("replacing %s", s.name)
	s.retire(ctx)
	if _, err := d.newSession(ctx, s.kind); err != nil {
		d.violate("start", "replacing %s: %v", s.name, err)
	}
}

// lockToggle locks an open lock session with a fresh token, or unlocks a locked one, and checks what each client
// may do afterwards.
func (d *Driver) lockToggle(context.Context) {
	ctx := d.hardCtx()
	s := d.pick(kLock)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.alive() {
		return
	}
	if !s.locked {
		tok := newToken()
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			_, err := d.sys.Session(s.id).(wisp.Locker).Lock(ctx, api.LockSpec{Tokens: []api.TokenSpec{
				{Label: "soak", Role: api.RoleOwn, Secret: tok}}})
			return err
		})
		if err != nil {
			d.violate("lock", "%s: %v", s.name, err)
			return
		}
		tc, err := client.Dial(ctx, client.Target{Unix: d.sock, Tokens: []string{tok}})
		if err != nil {
			d.violate("lock", "%s: dialing with the token: %v", s.name, err)
			return
		}
		s.locked, s.tok = true, tc
		d.count("locks")
		d.event("locked %s", s.name)
	} else {
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			_, err := s.tok.Session(s.id).(wisp.Locker).Unlock(ctx)
			return err
		})
		if err != nil {
			d.violate("unlock", "%s: %v", s.name, err)
			return
		}
		_ = s.tok.Close()
		s.locked, s.tok = false, nil
		d.count("unlocks")
		d.event("unlocked %s", s.name)
	}
	d.checkLock(ctx, s)
	if !s.shellOnce(ctx) && ctx.Err() == nil {
		d.violate("lock", "%s: the shell did not answer with the right client (locked %v)", s.name, s.locked)
	}
}

// checkLock checks that a client without the token sees the lock state the driver expects; s.mu is held.
func (d *Driver) checkLock(ctx context.Context, s *sess) {
	var st api.SessionInfo
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		st, err = d.sys.Session(s.id).Status(ctx)
		return err
	})
	if err != nil {
		d.violate("lock-state", "%s: status: %v", s.name, err)
		return
	}
	switch {
	case st.Locked != s.locked:
		d.violate("lock-state", "%s: locked %v, want %v", s.name, st.Locked, s.locked)
	case s.locked && st.Process != nil:
		d.violate("lock-state", "%s: a client without the token sees the process section", s.name)
	case s.locked:
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			_, err := d.sys.Session(s.id).Input(ctx, api.Batch{Steps: []api.Step{{Text: "echo nope\n"}}})
			return err
		})
		if err == nil {
			d.violate("lock-state", "%s: a client without the token typed into the locked session", s.name)
		} else {
			d.count("lock_refusals")
		}
	}
}

// daemonTokenToggle adds or removes a daemon token and checks the list.
func (d *Driver) daemonTokenToggle(context.Context) {
	ctx := d.hardCtx()
	d.mu.Lock()
	var labels []string
	for l := range d.dtokens {
		labels = append(labels, l)
	}
	d.mu.Unlock()
	if len(labels) < 3 && (len(labels) == 0 || mrand.IntN(2) == 0) {
		label := fmt.Sprintf("soak-%d", mrand.IntN(1_000_000))
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			_, err := d.sys.AddDaemonToken(ctx, api.TokenSpec{Label: label, Role: api.RoleWatch, Secret: newToken()})
			return err
		})
		if err != nil {
			d.violate("daemon-token", "adding %s: %v", label, err)
			return
		}
		d.mu.Lock()
		d.dtokens[label] = true
		d.mu.Unlock()
		d.count("daemon_tokens_added")
	} else {
		label := labels[mrand.IntN(len(labels))]
		err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			return d.sys.DeleteDaemonToken(ctx, label)
		})
		if err != nil {
			d.violate("daemon-token", "deleting %s: %v", label, err)
			return
		}
		d.mu.Lock()
		delete(d.dtokens, label)
		d.mu.Unlock()
		d.count("daemon_tokens_deleted")
	}
	d.checkDaemonTokens(ctx)
}

func (d *Driver) checkDaemonTokens(ctx context.Context) {
	var list []api.TokenInfo
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		list, err = d.sys.DaemonTokens(ctx)
		return err
	})
	if err != nil {
		d.violate("daemon-token", "listing: %v", err)
		return
	}
	var got, want []string
	for _, t := range list {
		if strings.HasPrefix(t.Label, "soak-") {
			got = append(got, t.Label)
		}
	}
	d.mu.Lock()
	for l := range d.dtokens {
		want = append(want, l)
	}
	d.mu.Unlock()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		d.violate("daemon-token", "tokens %v, want %v", got, want)
	}
}

// rotate rotates one session's recording and checks the sealed segment.
func (d *Driver) rotate(context.Context) {
	ctx := d.hardCtx()
	s := d.pick(kRec)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rec api.Recording
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		rec, err = s.h().RotateRecording(ctx)
		return err
	})
	if err != nil {
		d.violate("rotate", "%s: %v", s.name, err)
		return
	}
	d.count("rotations")
	if rec.Previous == nil {
		d.violate("rotate", "%s: the answer names no sealed segment", s.name)
		return
	}
	if rec.SealError != "" {
		d.violate("rotate", "%s: sealing failed: %s", s.name, rec.SealError)
	}
	d.verifyCast(s, rec.Previous.Path, true)
}

// verifyCast feeds a recording file's output events to the session's recording checker; the recording must hold
// every line exactly once across its segments. A sealed segment is deleted after the check to save disk.
func (d *Driver) verifyCast(s *sess, path string, sealed bool) {
	f, err := os.Open(path)
	if err != nil {
		d.violate("recording", "%s: %v", s.name, err)
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	header := true
	events := 0
	for sc.Scan() {
		if header {
			header = false
			var h map[string]any
			if err := json.Unmarshal(sc.Bytes(), &h); err != nil {
				d.violate("recording", "%s: %s: bad header: %v", s.name, path, err)
				return
			}
			continue
		}
		var ev []any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			if !sealed {
				break // the active file may end in the middle of an event
			}
			d.violate("recording", "%s: %s: bad event %.80q: %v", s.name, path, sc.Bytes(), err)
			return
		}
		if len(ev) == 3 && ev[1] == "o" {
			data, _ := ev[2].(string)
			for _, bad := range s.rec.feed([]byte(data)) {
				d.violate("recording-sequence", "%s: %s: %s", s.name, path, bad)
			}
			events++
		}
	}
	if sc.Err() != nil {
		d.violate("recording", "%s: %s: %v", s.name, path, sc.Err())
	}
	s.seg++
	d.stats.add("recording_events", int64(events))
	if sealed {
		d.count("segments_verified")
		_ = os.Remove(path)
	}
}

// verifyAll checks every session after a disruption: it still exists, it is lost only when its holder was killed,
// TUI screens show their frame, generator screens show consecutive lines, and locks and daemon tokens are as set.
func (d *Driver) verifyAll(ctx context.Context, why string) {
	start := time.Now()
	var infos []api.SessionInfo
	err := d.call(ctx, 60*time.Second, func(ctx context.Context) error {
		var err error
		infos, err = d.sys.List(ctx, api.Filter{})
		return err
	})
	if err != nil {
		d.violate("list", "%s: %v", why, err)
		return
	}
	byID := map[api.ID]api.SessionInfo{}
	for _, in := range infos {
		byID[in.ID] = in
	}
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, s := range d.list() {
		if !s.alive() {
			continue
		}
		in, ok := byID[s.id]
		if !ok {
			d.violate("vanished", "%s (%s) is missing %s", s.name, s.id, why)
			continue
		}
		// A locked session shows a client without its token no process section.
		if in.Process != nil {
			if in.Process.State == api.StateLost {
				d.violate("lost-unexpected", "%s is lost %s though its holder was not killed", s.name, why)
				continue
			}
			if in.Process.State == api.StateEnded && s.kind != kExit {
				d.violate("ended-unexpected", "%s ended %s: %+v", s.name, why, in.Process.Exit)
				continue
			}
		}
		if s.kind == kLock && s.mu.TryLock() { // else a lock toggle is under way
			if in.Locked != s.locked {
				d.violate("lock-state", "%s: locked %v %s, want %v", s.name, in.Locked, why, s.locked)
			}
			s.mu.Unlock()
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			switch s.kind {
			case kTUI:
				s.mu.Lock()
				s.verifyTUI(ctx, false)
				s.mu.Unlock()
			case kSteady, kRec:
				d.verifyGenScreen(ctx, s)
			}
		})
	}
	wg.Wait()
	d.checkDaemonTokens(ctx)
	d.count("verifications")
	d.stats.add("verify_ms", time.Since(start).Milliseconds())
}

// verifyGenScreen checks that a steady generator's screen shows consecutive lines of one run.
func (d *Driver) verifyGenScreen(ctx context.Context, s *sess) {
	scr, err := s.screen(ctx)
	if err != nil || !s.alive() {
		return
	}
	rows := strings.Split(strings.TrimRight(scr.Text, " \n"), "\n")
	if len(rows) < 3 {
		return
	}
	rows = rows[:len(rows)-1] // the newest row may be partial
	c := newLineChecker()
	c.begin()
	c.jump = true
	for _, r := range rows {
		if strings.TrimSpace(r) == "" {
			continue
		}
		for _, bad := range c.feed([]byte(r + "\n")) {
			d.violate("screen-sequence", "%s: %s", s.name, bad)
			return
		}
		// Rows of one screen belong to one run; a new run needs no gap but starts at 1.
		c.jump = false
	}
	d.count("gen_screens_ok")
}

// watchdog starts a manager that exited on its own (already reported as a violation), so the run goes on.
func (d *Driver) watchdog(ctx context.Context) {
	for sleep(ctx, 2*time.Second, 3*time.Second) {
		if d.mgr.running() != 0 || d.chaosActive.Load() > 0 {
			continue
		}
		done := d.disrupt()
		d.event("restarting a manager that exited on its own")
		d.restart(d.hardCtx())
		done()
	}
}

// statusLoop logs progress once a minute.
func (d *Driver) statusLoop(ctx context.Context, started time.Time) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st := d.stats.snapshot()
		d.log.Info("progress", "elapsed", time.Since(started).Round(time.Second), "sessions", len(d.list()),
			"manager_kills", st["manager_kills"], "upgrades", st["upgrades"], "holder_kills", st["holder_kills"],
			"adoptions", st["adoptions"], "echoes", st["echoes"], "tui_ok", st["tui_screens_ok"],
			"output_MiB", st["output_bytes"]>>20, "gaps", st["gaps"], "violations", st["violations"])
	}
}

// finish ends the chaos phase cleanly: it brings the manager back, checks every session one last time, lets the
// followers catch up, checks the recordings, removes every session, stops the manager, and checks that no process
// of the run is left.
func (d *Driver) finish(ctx context.Context) {
	if d.mgr.running() == 0 {
		d.restart(ctx)
	}
	d.waitManager(ctx)
	time.Sleep(10 * time.Second)
	d.verifyAll(ctx, "at the end")
	// Every follower must reach the offset the session had when the chaos ended.
	for _, s := range d.list() {
		if s.f == nil || !s.alive() {
			continue
		}
		var st api.SessionInfo
		if err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			var err error
			st, err = s.h().Status(ctx)
			return err
		}); err != nil || st.Activity == nil {
			d.violate("status", "%s at the end: %v", s.name, err)
			continue
		}
		target := st.Activity.Offset
		deadline := time.Now().Add(60 * time.Second)
		for ctx.Err() == nil {
			off, _ := s.f.offset()
			if off >= target {
				d.count("followers_caught_up")
				break
			}
			if time.Now().After(deadline) {
				d.violate("catch-up", "%s: follower at %d, session at %d after 60 s", s.name, off, target)
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	for _, s := range d.list() {
		if s.kind != kRec || !s.alive() {
			continue
		}
		var rec api.Recording
		if err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
			var err error
			rec, err = s.h().Recording(ctx)
			return err
		}); err != nil {
			d.violate("recording", "%s at the end: %v", s.name, err)
			continue
		}
		if !rec.Active {
			d.violate("recording", "%s: the recording stopped (%s)", s.name, rec.Reason)
			continue
		}
		s.mu.Lock()
		d.verifyCast(s, rec.Path, false)
		s.mu.Unlock()
	}
	// Remove everything, stop the manager, and look for leftovers.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, s := range d.list() {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			s.retire(ctx)
		})
	}
	wg.Wait()
	d.mgr.expectExit()
	_ = d.call(ctx, 60*time.Second, func(ctx context.Context) error {
		return d.sys.Shutdown(ctx, api.ShutdownRequest{Stop: true})
	})
	if !d.mgr.waitStopped(60 * time.Second) {
		d.violate("shutdown", "the manager did not stop within 60 s of a shutdown request")
		d.mgr.kill()
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		left, _ := scanProcs(d.cfg.Dir)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, p := range left {
				d.violate("leak", "process %d (%s) is left after the shutdown", p.pid, p.cmd)
				_ = syscall.Kill(p.pid, syscall.SIGKILL)
			}
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// hardCtx is the context disruptions run under (see Driver.hard).
func (d *Driver) hardCtx() context.Context {
	if h := d.hard.Load(); h != nil {
		return *h
	}
	return context.Background()
}

// finishTimeout bounds the end-of-run checks and the teardown.
const finishTimeout = 10 * time.Minute

// killRealm kills every process that belongs to the run directory.
func killRealm(dir string) {
	procs, _ := scanProcs(dir)
	for pid := range procs {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// dialPool adds a daemon token with the operate role for each of Config.Clients clients and dials them, so the
// sessions' requests and streams spread over several principals.
func (d *Driver) dialPool(ctx context.Context) error {
	for i := range d.cfg.Clients {
		secret := newToken()
		if _, err := d.sys.AddDaemonToken(ctx, api.TokenSpec{Label: fmt.Sprintf("pool-%d", i), Role: api.RoleOperate,
			Secret: secret}); err != nil {
			return fmt.Errorf("adding a pool token: %w", err)
		}
		c, err := client.Dial(ctx, client.Target{Unix: d.sock, Tokens: []string{secret}})
		if err != nil {
			return err
		}
		d.pool = append(d.pool, c)
	}
	return nil
}
