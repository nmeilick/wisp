package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// newest returns the script of the session started last.
func (h *harness) newest() *wisptest.Session {
	all := h.svc.Scripts()
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

func (h *harness) writeFile(name, text string) string {
	h.t.Helper()
	p := filepath.Join(h.dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func TestStartRunsTheStepsAndKeepsARunningSession(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "start web\n    command sh\n    send echo hi\n    expect hi there\n")
	if r := h.run("start", "-j"); r.code != 0 || !strings.Contains(r.stdout, `"web"`) {
		t.Fatalf("list: %+v", r)
	}
	if r := h.run("start", "--check", "web"); r.code != 0 || !strings.Contains(r.stdout, "send     echo hi") {
		t.Fatalf("check: %+v", r)
	}
	done := make(chan out, 1)
	go func() { done <- h.run("start", "-d", "web") }()
	eventually(t, "the session", func() bool { return h.newest() != nil })
	sc := h.newest()
	sc.Print("$ ")
	eventually(t, "the send", func() bool { return len(sc.Inputs()) == 1 })
	sc.Print("echo hi\r\nhi there\r\n$ ")
	r := <-done
	if r.code != 0 || strings.TrimSpace(r.stdout) != string(sc.ID()) || !strings.Contains(r.stderr, "web is ready") {
		t.Fatalf("start: %+v", r)
	}
	// A running session is kept: its steps do not type again.
	if r := h.run("start", "-d", "web"); r.code != 0 || !strings.Contains(r.stderr, "runs already") ||
		len(sc.Inputs()) != 1 {
		t.Fatalf("again: %+v inputs %d", r, len(sc.Inputs()))
	}
}

func TestStartReportsTheFailedStep(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "start db\n    command sh\n    send ssh db\n    expect(1s) me@db\n    fail denied\n")
	done := make(chan out, 1)
	go func() { done <- h.run("start", "-d", "db") }()
	eventually(t, "the session", func() bool { return h.newest() != nil })
	sc := h.newest()
	sc.Print("$ ")
	eventually(t, "the send", func() bool { return len(sc.Inputs()) == 1 })
	sc.Print("\r\naccess denied\r\n")
	if r := <-done; r.code != exitError1 || !strings.Contains(r.stderr, ":4") || !strings.Contains(r.stderr, "access denied") {
		t.Fatalf("failed step: %+v", r)
	}
}

func TestStartRefusesAFileOthersMayWrite(t *testing.T) {
	if os.Getuid() < 0 {
		t.Skip("no file modes on Windows")
	}
	h := newHarness(t)
	p := h.writeFile("start", "start a\n    send x\n")
	if err := os.Chmod(p, 0o622); err != nil {
		t.Fatal(err)
	}
	h.env["WISP_START"] = p
	if r := h.run("start", "a"); r.code != exitError1 || !strings.Contains(r.stderr, "refused") {
		t.Fatalf("writable start file: %+v", r)
	}
}

func TestRunOverWaitsForTheBox(t *testing.T) {
	h := newHarness(t)
	h.start("under")
	done := make(chan out, 1)
	go func() { done <- h.run("run", "--over", "under", "--title", "ok?", "--", "./confirm") }()
	eventually(t, "the box", func() bool { return len(h.svc.Scripts()) == 2 })
	box := h.newest()
	box.Update(func(info *api.SessionInfo) {
		info.Over = &api.OverInfo{Under: &api.Box{Session: "under", Grab: api.GrabPause, Shown: true, Held: true}}
	})
	box.Exit(7)
	r := <-done
	want := "ended " + string(box.ID()) + " exit=7 held=yes shown=yes"
	if r.code != 7 || !strings.Contains(r.stdout, want) {
		t.Fatalf("run --over: %+v, want %q", r, want)
	}
}

func TestRunOverLockedPrintsItsTokenInJSON(t *testing.T) {
	h := newHarness(t)
	h.start("under")
	done := make(chan out, 1)
	go func() { done <- h.run("run", "--over", "under", "--lock", "-j", "--", "./confirm") }()
	eventually(t, "the box", func() bool { return len(h.svc.Scripts()) == 2 })
	h.newest().Exit(0)
	r := <-done
	if first, _, _ := strings.Cut(r.stdout, "\n"); !strings.Contains(first, `"token":"`) {
		t.Fatalf("run --over --lock -j: %+v", r)
	}
}

func TestStats(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	sc.Print("ready\r\n")
	if r := h.run("wait", "a", "-m", "ready", "--stats"); r.code != 0 || !strings.Contains(r.stdout, " out_bytes=0 changes=0 ") {
		t.Fatalf("wait --stats: %+v", r)
	}
	go func() {
		eventually(t, "the input", func() bool { return len(sc.Inputs()) == 1 })
		sc.Print("got it\r\n")
	}()
	r := h.run("do", "a", "-k", "x", "-m", "got", "--stats")
	if r.code != 0 || strings.Contains(r.stdout, "changes=0 ") || strings.Contains(r.stdout, "out_bytes=0 ") {
		t.Fatalf("do --stats: %+v", r)
	}
}

func TestGroupNewScriptAndCheck(t *testing.T) {
	h := newHarness(t)
	good := h.writeFile("bar.lua", "local x = 1\n")
	bad := h.writeFile("bad.lua", "local = \n")
	if r := h.run("script", "check", good); r.code != 0 || !strings.Contains(r.stdout, "ok") {
		t.Fatalf("check good: %+v", r)
	}
	if r := h.run("script", "check", bad); r.code != exitError1 {
		t.Fatalf("check bad: %+v", r)
	}
	if r := h.run("group", "new", "ops", "--script", good, "--allow", "type=none", "-j"); r.code != 0 ||
		!strings.Contains(r.stdout, `"bar"`) || !strings.Contains(r.stdout, `"type": "none"`) {
		t.Fatalf("group new: %+v", r)
	}
	if r := h.run("group", "new", "ops"); r.code != exitError1 {
		t.Fatalf("group new on an existing group: %+v", r)
	}
	if r := h.run("group", "new", "ops", "--if-exists", "keep"); r.code != 0 {
		t.Fatalf("group new --if-exists keep: %+v", r)
	}
}

// exitingService stops answering Daemon after a shutdown, as a real server exits; wisptest only records it.
type exitingService struct {
	*wisptest.Service
	stopped atomic.Bool
}

func (s *exitingService) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	s.stopped.Store(true)
	return s.Service.Shutdown(ctx, r)
}

func (s *exitingService) Daemon(ctx context.Context) (api.DaemonInfo, error) {
	if s.stopped.Load() {
		return api.DaemonInfo{}, api.Errorf(api.CodeUnavailable, "gone")
	}
	return s.Service.Daemon(ctx)
}

func TestDaemonUpgradeRefusesARemoteServer(t *testing.T) {
	h := newHarness(t)
	h.wrap = &exitingService{Service: h.svc}
	r := h.run("daemon", "upgrade", "--remote", "https://example.test")
	if r.code != exitError1 || !strings.Contains(r.stderr, "--remote") || h.wrap.(*exitingService).stopped.Load() {
		t.Fatalf("daemon upgrade --remote: %+v", r)
	}
}

func TestDaemonStopReset(t *testing.T) {
	h := newHarness(t)
	h.wrap = &exitingService{Service: h.svc}
	// Session a is in a group: deleting the group would stop a as surely as removing it.
	s, err := h.svc.Start(t.Context(), api.Spec{Group: "work", Member: "a", Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		t.Fatal(err)
	}
	self := h.svc.Script(s.ID())
	sc := h.start("b")
	sc.Exit(0)
	// Run from inside session a: the reset leaves it for the shutdown, or it would end the command midway.
	h.env["WISP_SESSION"] = string(self.ID())
	r := h.run("daemon", "stop", "--reset", "-j")
	if r.code != 0 || !strings.Contains(r.stdout, `"removed"`) || !strings.Contains(r.stderr, "kept the group work") {
		t.Fatalf("stop --reset: %+v", r)
	}
	if list, _ := h.svc.List(t.Context(), api.Filter{}); len(list) != 1 || list[0].ID != self.ID() {
		t.Fatalf("sessions left after the reset: %+v", list)
	}
}

func TestRunLockPresentsItsToken(t *testing.T) {
	h := newHarness(t)
	r := h.run("run", "--lock", "-j", "--", "sh")
	if r.code != 0 || !strings.Contains(r.stdout, `"token": "`) || !strings.Contains(r.stdout, `"locked": true`) {
		t.Fatalf("run --lock: %+v", r)
	}
}

func TestStartOneLineGroupStartsItsIDs(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "group both a b\n\nstart a b\n    command sh\n")
	r := h.run("start", "both")
	if r.code != 0 || len(strings.Fields(r.stdout)) != 2 {
		t.Fatalf("one-line group: %+v", r)
	}
}

func TestStartUnknownMemberDeclaresNoGroup(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "group dev\n    members a\n\nstart a\n    command sh\n")
	if r := h.run("start", "dev/zzz", "-d"); r.code != exitUsage {
		t.Fatalf("unknown member: %+v", r)
	}
	if groups, _ := h.svc.Groups(t.Context()); len(groups) != 0 {
		t.Fatalf("groups after a refused start: %+v", groups)
	}
}
