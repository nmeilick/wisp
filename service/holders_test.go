package service_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session/sessiontest"
	"github.com/nmeilick/wisp/stream"
)

// waitText waits until the session's screen shows text.
func waitText(t *testing.T, s wisp.Session, text string) api.WaitResult {
	t.Helper()
	res, err := s.Wait(ctxT(t), api.Until{Any: []api.Condition{{Text: text}}, View: &api.ViewSpec{},
		Timeout: api.Duration(15 * time.Second)})
	if err != nil || res.Outcome != api.OutcomeMet {
		scr := ""
		if res.Screen != nil {
			scr = res.Screen.Text
		}
		t.Fatalf("waiting for %q: %+v, %v; screen:\n%s", text, res.Outcome, err, scr)
	}
	return res
}

func typeLine(t *testing.T, s wisp.Session, line string) {
	t.Helper()
	if _, err := s.Input(ctxT(t), api.Batch{Steps: []api.Step{{Text: line}, {Keys: []string{"enter"}}}}); err != nil {
		t.Fatalf("typing %q: %v", line, err)
	}
}

// removeAll removes every session, so no holder outlives the test.
func removeAll(t *testing.T, svc wisp.Service) {
	ctx := context.Background()
	list, _ := svc.List(ctx, api.Filter{})
	for _, in := range list {
		_ = svc.Session(in.ID).Remove(ctx, api.RemoveOptions{Force: true})
	}
}

// TestManagerKillKeepsSessions kills a manager running in its own process and checks that the next manager adopts
// the session with its identity, screen, and output offsets, and that it keeps working.
func TestManagerKillKeepsSessions(t *testing.T) {
	ctx := ctxT(t)
	cfg := service.EnsureConfig{Config: service.Config{Realm: service.RealmDirs{Dir: shortDir(t)}},
		Launch: service.Reexec(service.ReexecConfig{EnvPrefix: "WSVT_"}), Timeout: 15 * time.Second}
	first, err := service.Ensure(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	s, err := first.Start(ctx, api.Spec{Name: "keep", Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	typeLine(t, s, "one")
	waitText(t, s, "GOT:one")
	// The holder keeps an assistant's suggestion, so it survives the manager.
	if _, err := s.Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "make test"})}); err != nil {
		t.Fatal(err)
	}
	before := status(t, s)
	d1, err := first.Daemon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := os.FindProcess(d1.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	for lockFromChild(t, cfg.Config.Realm.Dir) != 0 {
		if ctx.Err() != nil {
			t.Fatal("the killed manager still holds the realm")
		}
		time.Sleep(20 * time.Millisecond)
	}

	second, err := service.Ensure(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownLaunched(t, second, cfg.Config.Realm.Dir)
	d2, err := second.Daemon(ctx)
	if err != nil || d2.PID == d1.PID || d2.Epoch <= d1.Epoch || d2.Instance != d1.Instance {
		t.Fatalf("second manager %+v, %v; first %+v", d2, err, d1)
	}
	id, err := second.Resolve(ctx, "keep")
	if err != nil || id != s.ID() {
		t.Fatalf("keep resolves to %s, %v", id, err)
	}
	s2 := second.Session(id)
	after := status(t, s2)
	if after.Number != before.Number || after.Process.State != api.StateRunning ||
		after.Activity.Offset < before.Activity.Offset || after.Process.PID != before.Process.PID {
		t.Fatalf("adopted session %+v, before %+v", after, before)
	}
	if sg := after.Attention.Assistant.Suggestion; sg == nil || sg.Text != "make test" {
		t.Fatalf("the adopted session lost its suggestion: %+v", sg)
	}
	typeLine(t, s2, "two")
	res := waitText(t, s2, "GOT:two")
	if !strings.Contains(res.Screen.Text, "GOT:one") {
		t.Fatalf("the screen lost earlier output:\n%s", res.Screen.Text)
	}
}

func newHolderService(t *testing.T, hc service.HolderConfig) (*service.Service, *service.Holders) {
	t.Helper()
	be := service.NewHolders(hc)
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: shortDir(t)}
		c.Backend = be
	})
	t.Cleanup(func() { removeAll(t, svc) })
	return svc, be
}

func TestLostHolderKeepsLastScreen(t *testing.T) {
	svc, be := newHolderService(t, service.HolderConfig{})
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	typeLine(t, s, "marker")
	waitText(t, s, "GOT:marker")
	// The holder streams its output to the manager on its own goroutine, after its screen already shows it; output
	// not sent yet dies with the holder.
	in, err := s.Status(ctx)
	if err != nil || in.Activity == nil {
		t.Fatalf("status: %+v, %v", in.Activity, err)
	}
	sessiontest.WaitFor(t, 10*time.Second, "the manager to hold the output", func() bool {
		return service.HolderTailEnd(be, s.ID()) >= in.Activity.Offset
	})
	pid := service.HolderPID(be, s.ID())
	p, err := os.FindProcess(pid)
	if pid == 0 || err != nil {
		t.Fatalf("holder pid %d: %v", pid, err)
	}
	es, err := svc.Events(ctx, api.EventFilter{Sessions: []api.ID{s.ID()}})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	recv[api.Synced](t, es, nil)
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	up := recv(t, es, func(u api.Upsert) bool {
		return u.Session.Process != nil && u.Session.Process.State == api.StateLost
	})
	if up.Session.Process.Exit == nil || up.Session.Process.Exit.EndedBy != api.EndedByLost {
		t.Fatalf("lost session %+v", up.Session.Process)
	}
	scr, err := s.Screen(ctx, api.ViewSpec{})
	if err != nil || !strings.Contains(scr.Text, "GOT:marker") {
		t.Fatalf("the lost session's screen: %q, %v", scr.Text, err)
	}
	_, err = s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	wantCode(t, err, api.CodeEnded)
	if err := s.Remove(ctx, api.RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestHolderUpgrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("holders on Windows keep their code")
	}
	var verified string
	svc, _ := newHolderService(t, service.HolderConfig{NoDiskState: true,
		VerifyBinary: func(_ context.Context, path string) error { verified = path; return nil }})
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	typeLine(t, s, "before")
	waitText(t, s, "GOT:before")
	pid := status(t, s).Process.PID
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.UpgradeHolders(ctx, exe)
	if err != nil {
		t.Fatal(err)
	}
	if verified != exe {
		t.Fatalf("VerifyBinary saw %q", verified)
	}
	if len(out) != 1 {
		t.Fatalf("upgrade outcomes %+v", out)
	}
	if out[0].Error != "" || out[0].Fallback || out[0].Method == "" {
		t.Fatalf("upgrade outcome %+v", out[0])
	}
	typeLine(t, s, "after")
	res := waitText(t, s, "GOT:after")
	if !strings.Contains(res.Screen.Text, "GOT:before") || status(t, s).Process.PID != pid {
		t.Fatalf("the upgraded session lost its program or screen (pid %d):\n%s", pid, res.Screen.Text)
	}
	// The request over the API names no binary: the holders move to the one new holders start from.
	verified = ""
	ups, err := svc.UpgradeSessions(ctx)
	if err != nil || len(ups) != 1 || ups[0].Error != "" || ups[0].Fallback || verified != exe {
		t.Fatalf("UpgradeSessions: %+v %v, verified %q", ups, err, verified)
	}
}

// TestHolderKeepsLockForNextManager locks a holder session, lets its manager go, and checks that a manager without
// the token file re-learns the lock from the holder.
func TestHolderKeepsLockForNextManager(t *testing.T) {
	dir := shortDir(t)
	own, watch := newSecret(t), newSecret(t)
	ctx := ctxT(t)
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	s, err := first.Start(ctx, api.Spec{Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("w", api.RoleWatch, watch))})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	first.Close()

	be := service.NewHolders(service.HolderConfig{})
	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir, StateDir: filepath.Join(dir, "other-state")}
		c.Backend = be
	})
	t.Cleanup(func() { removeAll(t, second) })
	if in := status(t, local(second).Session(s.ID())); !in.Locked {
		t.Fatalf("the adopted session is open: %+v", in)
	}
	_, err = remote(second).Session(s.ID()).Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	if _, err := remote(second, watch).Session(s.ID()).Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatalf("the watch token after the restart: %v", err)
	}
	if be.Memory() <= 0 {
		t.Fatal("the holders report no memory")
	}
}

// TestAdoptionRaisesRecordPolicy checks that a manager with a stricter recording policy brings an adopted session
// under it: the running recording goes on in a new segment that records input and marks secrets, and a later
// manager without a policy cannot lower it again.
func TestAdoptionRaisesRecordPolicy(t *testing.T) {
	dir := shortDir(t)
	ctx := ctxT(t)
	manager := func(p api.RecordPolicy) *service.Service {
		cfg := service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: service.NewHolders(service.HolderConfig{})}
		cfg.Session.Record.Policy, cfg.Session.Record.AllowOutsideDir = p, true
		m, err := service.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := manager(api.RecordPolicy{})
	s, err := first.Start(ctx, api.Spec{Program: shellProgram(t),
		Record: &api.RecordingSpec{Path: filepath.Join(dir, "r.cast"), Passwords: true}})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	first.Close()

	second := manager(api.RecordPolicy{Secrets: api.SecretsMark, Input: true})
	rec, err := second.Session(s.ID()).Recording(ctx)
	if err != nil || !rec.Active || !rec.Input || rec.Secrets != api.SecretsMark || len(rec.Segments) != 1 ||
		rec.Segments[0].Reason != api.RecordRotate {
		second.Close()
		t.Fatalf("the adopted recording under the stricter policy: %+v, %v", rec, err)
	}
	second.Close()

	third := manager(api.RecordPolicy{})
	h := third.Session(s.ID())
	if _, err := h.StopRecording(ctx); err != nil {
		third.Close()
		t.Fatal(err)
	}
	_, err = h.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "weak.cast"), Passwords: true})
	wantCode(t, err, api.CodeForbidden)
	third.Close()

	// A server whose ceiling allows only drop narrows the session to it; its rules win over the kept mark floor.
	fourth := manager(api.RecordPolicy{AllowSecrets: []api.SecretMode{api.SecretsDrop}})
	t.Cleanup(func() { removeAll(t, fourth) })
	h = fourth.Session(s.ID())
	_, err = h.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "mark.cast"), Secrets: api.SecretsMark})
	wantCode(t, err, api.CodeForbidden)
	if rec, err := h.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "drop.cast")}); err != nil ||
		rec.Secrets != api.SecretsDrop || !rec.Input {
		t.Fatalf("a recording under the narrowed policy: %+v, %v", rec, err)
	}
}

// TestAdoptsManyHolders checks that a manager adopts more holders than it adopts at a time, each with its number.
func TestAdoptsManyHolders(t *testing.T) {
	dir := shortDir(t)
	ctx := ctxT(t)
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	want := map[api.ID]int{}
	for range 40 {
		s, err := first.Start(ctx, api.Spec{Program: shellProgram(t)})
		if err != nil {
			removeAll(t, first)
			first.Close()
			t.Fatal(err)
		}
		want[s.ID()] = status(t, s).Number
	}
	first.Close()
	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = service.NewHolders(service.HolderConfig{})
	})
	t.Cleanup(func() { removeAll(t, second) })
	list, err := second.List(ctx, api.Filter{})
	if err != nil || len(list) != len(want) {
		t.Fatalf("adopted %d sessions of %d: %v", len(list), len(want), err)
	}
	for _, in := range list {
		if n, ok := want[in.ID]; !ok || n != in.Number || in.Process == nil || in.Process.State != api.StateRunning {
			t.Fatalf("adopted session %s number %d %+v, want number %d", in.ID, in.Number, in.Process, n)
		}
	}
}

// TestAdoptionSurvivesADroppedConnection drops a holder's connection right after the adoption, before the manager
// reads the session: the manager reconnects and lists the session, which keeps working.
func TestAdoptionSurvivesADroppedConnection(t *testing.T) {
	dir := shortDir(t)
	ctx := ctxT(t)
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	s, err := first.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	first.Close()
	be := service.NewHolders(service.HolderConfig{})
	service.DropAfterAdopt(be)
	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = be
	})
	t.Cleanup(func() { removeAll(t, second) })
	if list, err := second.List(ctx, api.Filter{}); err != nil || len(list) != 1 || list[0].ID != s.ID() {
		t.Fatalf("sessions after a dropped adoption: %+v, %v", list, err)
	}
	h := second.Session(s.ID())
	typeLine(t, h, "after")
	waitText(t, h, "GOT:after")
}

// TestSelfCredentialSurvivesLostManagerState loses the manager state that holds the key self credentials derive
// from, and checks that the next manager still accepts the credential the session's program has.
func TestSelfCredentialSurvivesLostManagerState(t *testing.T) {
	dir := shortDir(t)
	ctx := ctxT(t)
	be := service.NewHolders(service.HolderConfig{})
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: be})
	if err != nil {
		t.Fatal(err)
	}
	s, err := first.Start(ctx, api.Spec{Program: shellProgram(t), Policy: api.Policy{SelfMeta: []string{"status"}}})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	cred := be.SelfCredential(s.ID())
	runtimeDir := first.Realm().Dirs().RuntimeDir
	first.Close()
	if err := os.Remove(filepath.Join(runtimeDir, "manager.state")); err != nil {
		t.Fatal(err)
	}

	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = service.NewHolders(service.HolderConfig{})
	})
	t.Cleanup(func() { removeAll(t, second) })
	self := second.As(api.Principal{Kind: api.PrincipalSelf, Tokens: []string{cred}}).(wisp.Selfer)
	if in, err := self.Self(ctx); err != nil || in.ID != s.ID() {
		t.Fatalf("the self credential after the manager state was lost: %+v, %v", in.ID, err)
	}
}

// TestTokenFileBeatsHolderLock removes a token from the token file behind a holder's back, as a change the holder
// missed would, and checks that the next manager follows the file, not the holder's copy.
func TestTokenFileBeatsHolderLock(t *testing.T) {
	dir := shortDir(t)
	own, watch := newSecret(t), newSecret(t)
	ctx := ctxT(t)
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	s, err := first.Start(ctx, api.Spec{Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("w", api.RoleWatch, watch))})
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	first.Close()
	st, err := access.Open(access.Options{Path: filepath.Join(dir, "state", access.FileName)})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteToken(access.Session(s.ID()), "w"); err != nil {
		t.Fatal(err)
	}

	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = service.NewHolders(service.HolderConfig{})
	})
	t.Cleanup(func() { removeAll(t, second) })
	_, err = remote(second, watch).Session(s.ID()).Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	if _, err := remote(second, own).Session(s.ID()).Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatalf("the own token after the restart: %v", err)
	}
}

func TestMemoryBudgetRefusesStarts(t *testing.T) {
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: shortDir(t)}
		c.Backend = service.NewHolders(service.HolderConfig{})
		c.MemoryBudget = 1
	})
	_, err := svc.Start(ctxT(t), api.Spec{Program: shellProgram(t)})
	wantCode(t, err, api.CodeLimit)
	d, err := svc.Daemon(ctxT(t))
	if err != nil || d.Memory.Budget != 1 || d.Memory.Used <= 1 {
		t.Fatalf("Daemon = %+v, %v", d.Memory, err)
	}
}

// TestDaemonMemoryByProcess checks that the daemon's memory lists the manager and each holder, with the holder's
// process id and Go heap, and that the list adds up to the total.
func TestDaemonMemoryByProcess(t *testing.T) {
	svc, _ := newHolderService(t, service.HolderConfig{})
	s, err := svc.Start(ctxT(t), api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	d, err := svc.Daemon(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	ps := d.Memory.Processes
	if len(ps) != 2 || ps[0].Session != "" || ps[0].PID != os.Getpid() || ps[1].Session != s.ID() ||
		ps[1].PID == 0 || ps[1].PID == os.Getpid() || ps[1].GoHeap <= 0 || ps[1].Engine <= 0 ||
		runtime.GOOS == "linux" && (ps[0].FDs <= 0 || ps[1].FDs <= 0) {
		t.Fatalf("processes %+v", ps)
	}
	if sum := ps[0].Resident + ps[1].Resident; sum != d.Memory.Used {
		t.Fatalf("processes add up to %d, used is %d", sum, d.Memory.Used)
	}
}

// TestRelayedAttachKeepsFrames attaches through the wire server to a holder-backed session: the stream is relayed
// to the holder undecoded, output frames keep their raw offsets, and a respawn frame arrives after a respawn.
func TestRelayedAttachKeepsFrames(t *testing.T) {
	be := service.NewHolders(service.HolderConfig{})
	dir := shortDir(t)
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = be
		c.Serve = true
	})
	t.Cleanup(func() { removeAll(t, svc) })
	ctx := ctxT(t)
	ep := svc.Realm().Dirs().Endpoint()
	cl, err := client.Dial(ctx, client.Target{Unix: ep.Unix, Pipe: ep.Pipe})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	s, err := cl.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	att, err := s.Attach(ctx, api.AttachOptions{Respawn: true})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctx)
	if n := service.RelayCount(be); n != 1 {
		t.Fatalf("%d streams relayed, want 1", n)
	}
	reset := recv[api.Reset](t, att, nil)
	typeLine(t, s, "one")
	off := reset.Offset
	var seen strings.Builder
	for !strings.Contains(seen.String(), "GOT:one") {
		o := recv[api.Output](t, att, nil)
		if o.Offset != off+uint64(len(o.Data)) {
			t.Fatalf("output ends at %d after %d bytes from %d", o.Offset, len(o.Data), off)
		}
		off = o.Offset
		seen.Write(o.Data)
	}
	if err := s.Stop(ctx, api.StopOptions{Kill: true}); err != nil {
		t.Fatal(err)
	}
	recv[api.Exited](t, att, nil)
	if _, err := s.Respawn(ctx, api.RespawnOptions{}); err != nil {
		t.Fatal(err)
	}
	rs := recv[api.Respawned](t, att, nil)
	if rs.Offset < off || rs.Session == nil {
		t.Fatalf("respawn frame %+v after offset %d", rs, off)
	}
	o := recv[api.Output](t, att, nil)
	if o.Offset != rs.Offset+uint64(len(o.Data)) {
		t.Fatalf("output after the respawn ends at %d, from %d", o.Offset, rs.Offset)
	}
}

// TestRelayedAttachShowsAGivenUpNameGone attaches through the wire server to a holder-backed group member that gave
// its name up to a newer member: the stream is still relayed to the holder, and its ready frame shows the member
// unnamed, as the session object does, though the holder still knows the name.
func TestRelayedAttachShowsAGivenUpNameGone(t *testing.T) {
	be := service.NewHolders(service.HolderConfig{})
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: shortDir(t)}
		c.Backend = be
		c.Serve = true
	})
	t.Cleanup(func() { removeAll(t, svc) })
	ctx := ctxT(t)
	ep := svc.Realm().Dirs().Endpoint()
	cl, err := client.Dial(ctx, client.Target{Unix: ep.Unix, Pipe: ep.Pipe})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	spec := api.Spec{Group: "g", Member: "m", Program: shellProgram(t)}
	old, err := cl.Start(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Stop(ctx, api.StopOptions{Kill: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Start(ctx, spec); err != nil {
		t.Fatal(err)
	}
	att, err := old.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctx)
	if n := service.RelayCount(be); n != 1 {
		t.Fatalf("%d streams relayed, want 1", n)
	}
	if in := att.Ready().Session; in == nil || in.Name != "" || in.Number != status(t, old).Number {
		t.Fatalf("a relayed attach to the member that gave its name up shows %+v", in)
	}
}

// TestRelayedStreamAuthorizesClientFrames relays an attach stream to a principal that may read but not type: its
// acquire is refused by the manager, though its frames otherwise reach the holder undecoded.
func TestRelayedStreamAuthorizesClientFrames(t *testing.T) {
	be := service.NewHolders(service.HolderConfig{})
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: shortDir(t)}
		c.Backend = be
		c.Authorizer = wisp.AuthorizerFunc(func(_ context.Context, p api.Principal, a api.Action, _ api.Target) error {
			if p.ID == "reader" && a == api.ActionInput {
				return api.Errorf(api.CodeForbidden, "readers do not type")
			}
			return nil
		})
	})
	t.Cleanup(func() { removeAll(t, svc) })
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	h := httpapi.New(svc, httpapi.Options{Listener: api.ListenerHost,
		Principal: func(*http.Request) (api.Principal, error) { return api.Principal{}, nil }})
	srv, cli := stream.Pair(64)
	go func() {
		_ = h.ServePipe(context.Background(), srv, api.Principal{Kind: api.PrincipalHost, ID: "reader"})
	}()
	att, err := stream.DialAttachment(ctx, cli, &api.Open{Stream: api.StreamAttach, Session: string(s.ID()),
		Attach: &api.AttachOptions{}}, stream.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctx)
	if n := service.RelayCount(be); n != 1 {
		t.Fatalf("%d streams relayed, want 1", n)
	}
	_, err = att.Acquire(ctx, api.AcquireOptions{})
	wantCode(t, err, api.CodeForbidden)
}

// shutdownLaunched removes a launched manager's sessions, shuts it down, and waits until it has let the realm go, so
// no manager outlives the test.
func shutdownLaunched(t *testing.T, svc *service.Ensured, dir string) {
	t.Helper()
	removeAll(t, svc)
	ctx := ctxT(t)
	if err := svc.Service.(wisp.Shutdowner).Shutdown(ctx, api.ShutdownRequest{Stop: true}); err != nil {
		t.Errorf("shutting the launched manager down: %v", err)
	}
	svc.Close()
	for lockFromChild(t, dir) != 0 {
		if ctx.Err() != nil {
			t.Error("the launched manager did not exit")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHolderStreamsFollowTokens runs a locked session in a holder: a watch token's attach cannot acquire the writer
// role, and removing that token ends its stream with revoked while the session runs on.
func TestHolderStreamsFollowTokens(t *testing.T) {
	svc, _ := newHolderService(t, service.HolderConfig{})
	ctx := ctxT(t)
	own, watch := newSecret(t), newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("w", api.RoleWatch, watch))})
	if err != nil {
		t.Fatal(err)
	}
	ownS := local(svc, own).Session(s.ID())
	waitText(t, ownS, "READY")

	att, err := remote(svc, watch).Session(s.ID()).Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("watch attach: %v", err)
	}
	defer att.Close(ctx)
	_, err = att.Acquire(ctx, api.AcquireOptions{})
	wantNeed(t, err, api.RoleOperate)

	if err := ownS.(wisp.TokenKeeper).DeleteToken(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	wantRevoked(t, att)
	typeLine(t, ownS, "alive")
	waitText(t, ownS, "GOT:alive")
}

// TestLiveStreamTouchesNoDisk follows a live recording stream of a holder session with NoDiskState through a
// reconnect and checks that nothing in the realm or the temporary directory was written meanwhile, and that the
// resumed stream goes on at its offset with a gap for the input typed while it was away.
func TestLiveStreamTouchesNoDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the temporary directory is TMP there; the stream path is the same")
	}
	// Under /tmp, so the realm made inside it keeps socket paths short (macOS's own temporary directory is long).
	tmp, err := os.MkdirTemp("/tmp", "wtd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	dir := shortDir(t)
	svc := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = service.NewHolders(service.HolderConfig{NoDiskState: true})
	})
	t.Cleanup(func() { removeAll(t, svc) })
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s, "READY")
	snapshot := func() map[string]string {
		files := map[string]string{}
		for _, root := range []string{filepath.Dir(dir), tmp} {
			filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if fi, err := d.Info(); err == nil {
						files[path] = fmt.Sprint(fi.Size(), fi.ModTime().UnixNano())
					}
				}
				return nil
			})
		}
		return files
	}
	before := snapshot()

	live := api.AttachOptions{Role: api.RolePreview, Timestamps: true, Input: true}
	// readTo reads until the output shows text and returns the frame types and the offset reached.
	readTo := func(a wisp.Attachment, text string) ([]string, uint64) {
		var types []string
		var seen string
		var off uint64
		for !strings.Contains(seen, text) {
			f, err := a.Recv(ctx)
			if err != nil {
				t.Fatalf("waiting for %q after %q: %v", text, types, err)
			}
			types = append(types, f.FrameType())
			if o, ok := f.(api.Output); ok {
				seen += string(o.Data)
				off = o.Offset
			}
		}
		return types, off
	}
	a, err := s.Attach(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	typeLine(t, s, "one")
	_, off := readTo(a, "GOT:one")
	a.Close(ctx)

	typeLine(t, s, "two")
	live.From = &off
	b, err := s.Attach(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	types, _ := readTo(b, "GOT:two")
	b.Close(ctx)
	if types[0] != api.TypeGap || slices.Contains(types, api.TypeReset) {
		t.Fatalf("the resumed stream sent %q, want a gap for the input and no reset", types)
	}
	if after := snapshot(); !maps.Equal(before, after) {
		t.Fatalf("files changed while streaming:\nbefore %v\nafter  %v", before, after)
	}
}

// startAfterDelete runs a manager whose binary is deleted while it runs, then starts a holder session; it exits 0
// when the session started.
func startAfterDelete(dir string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	svc, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir},
		Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer svc.Close()
	exe, err := os.Executable()
	if err == nil {
		err = os.Remove(exe)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "deleting the binary:", err)
		return 1
	}
	s, err := svc.Start(ctx, api.Spec{Program: api.Program{Argv: []string{"/bin/sh", "-c", "echo READY; exec cat"}}})
	if err != nil {
		fmt.Fprintln(os.Stderr, "starting after the delete:", err)
		return 1
	}
	_ = s.Remove(ctx, api.RemoveOptions{Force: true})
	return 0
}

// TestHoldersStartAfterTheBinaryIsDeleted runs a copy of the test binary as a manager, deletes the copy, and checks
// that the manager still starts holders: it runs them from a handle on its binary, not from the path.
func TestHoldersStartAfterTheBinaryIsDeleted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a running binary cannot be deleted on Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := shortDir(t)
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(filepath.Dir(dir), "copy")
	if err := os.WriteFile(cp, data, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cp)
	cmd.Env = append(os.Environ(), roleEnv+"=deleted", dirEnv+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the manager without its binary: %v\n%s", err, out)
	}
}

// TestPinOutlivesSpawnsThatUseIt checks that replacing the pinned holder binary while a spawn is about to run it
// releases the old pin only after that spawn is done.
func TestPinOutlivesSpawnsThatUseIt(t *testing.T) {
	b := service.NewHolders(service.HolderConfig{})
	released := 0
	service.SetPin(b, "/pinned/old", func() { released++ })
	exe, done := service.UsePin(b)
	if exe != "/pinned/old" {
		t.Fatalf("a spawn runs %q", exe)
	}
	service.SetPin(b, "", nil)
	if released != 0 {
		t.Fatal("the pin was released while a spawn was about to run it")
	}
	done()
	if released != 1 {
		t.Fatalf("the pin was released %d times after the spawn, want once", released)
	}
}

// TestHoldersStartAfterTheUpgradedBinaryIsDeleted upgrades the holders to a copy of the test binary, deletes the
// copy, and checks that new holders still start: the upgraded binary is pinned as the program's own was.
func TestHoldersStartAfterTheUpgradedBinaryIsDeleted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("holders on Windows keep their code, and a running binary cannot be deleted")
	}
	svc, _ := newHolderService(t, service.HolderConfig{})
	ctx := ctxT(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(t.TempDir(), "upgraded")
	if err := os.WriteFile(cp, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpgradeHolders(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cp); err != nil {
		t.Fatal(err)
	}
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatalf("starting after the upgraded binary was deleted: %v", err)
	}
	waitText(t, s, "READY")
}

// TestPrunePinsKeepsOnlyBinariesInUse checks that pruning removes pinned binaries and leftover temporary copies no
// holder uses, and keeps one a holder reports by another path to the same file.
func TestPrunePinsKeepsOnlyBinariesInUse(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"holder-binary-used", "holder-binary-old", "holder-binary-old.1a2b.tmp", "manager.sock"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	service.PrunePinFiles(dir, []string{filepath.Join(alias, "holder-binary-used")})
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{"holder-binary-used", "manager.sock"}) {
		t.Fatalf("left %q", left)
	}
}
