package cli

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

func TestBlockFromTraceExpectsEachPromptBeforeItsInput(t *testing.T) {
	var buf bytes.Buffer
	tr, err := record.NewTrace(&buf, record.TraceHeader{Cols: 40, Rows: 5, Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []api.Frame{
		api.Output{Data: []byte("me@jump:~$ ")},
		api.Input{Data: []byte("ssh db1\r")},
		api.Output{Data: []byte("ssh db1\r\nPassword: ")},
		record.Secret{}, record.Secret{},
		api.Output{Data: []byte("\r\nme@db1:~$ ")},
		api.Input{Data: []byte("cd /srvx\x7f\r")},
		api.Output{Data: []byte("cd /srv\r\nme@db1:/srv$ ")},
	} {
		if err := tr.Frame(time.Millisecond, f); err != nil {
			t.Fatal(err)
		}
	}
	block, err := blockFromTrace(&buf, "db1", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "start db1\n    expect me@jump:~$\n    send ssh db1\n    expect Password:\n    secret\n" +
		"    expect me@db1:~$\n    send cd /srv\n    expect me@db1:/srv$\n"
	if block != want {
		t.Fatalf("block:\n%s\nwant:\n%s", block, want)
	}
}

func TestAttachDashReturnsToTheLastDetachedSession(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	h.start("b")
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "--raw") }()
	eventually(t, "the writer", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	_, _ = term.type_.Write([]byte{0x11})
	if r := <-done; r.code != 0 {
		t.Fatalf("detach: %+v", r)
	}
	go func() { done <- h.run("attach", "-", "--raw") }()
	eventually(t, "the writer again", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	_, _ = term.type_.Write([]byte{0x11})
	if r := <-done; r.code != 0 {
		t.Fatalf("attach -: %+v", r)
	}
}

func TestRunLockKeepsTheTokenForLaterCommands(t *testing.T) {
	h := newHarness(t)
	r := h.run("run", "--lock", "-j", "--", "sh")
	if r.code != 0 || !strings.Contains(r.stderr, "token store") {
		t.Fatalf("run --lock: %+v", r)
	}
	h.run("list")
	if len(h.target.Tokens) != 1 {
		t.Fatalf("a later command presents %d tokens", len(h.target.Tokens))
	}
}

func TestDaemonStopAllForgetsServersThatAreGone(t *testing.T) {
	h := newHarness(t)
	h.wrap = &exitingService{Service: h.svc}
	h.notRunning = "/tmp/gone.sock"
	a := &app{cfg: Config{Name: "wisp"}, name: "wisp", lookup: func(k string) (string, bool) { v, ok := h.env[k]; return v, ok }}
	if err := a.saveState(managersFile, []string{"/tmp/gone.sock"}); err != nil {
		t.Fatal(err)
	}
	if r := h.run("daemon", "stop", "--all"); r.code != 0 {
		t.Fatalf("stop --all: %+v", r)
	}
	if list := a.managers(); slices.Contains(list, "/tmp/gone.sock") {
		t.Fatalf("the registry kept a server that is gone: %v", list)
	}
}

func TestDoUseRunsABlockInARunningSession(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "steps ls\n    expect $\n    send ls\n")
	sc := h.start("a")
	sc.Print("$ ")
	if r := h.run("do", "a", "--use", "ls"); r.code != 0 || len(sc.Inputs()) != 1 {
		t.Fatalf("do --use: %+v, %d inputs", r, len(sc.Inputs()))
	}
}

func TestStartOffersToStopAfterAFailedStep(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "start db\n    command sh\n    send ssh db\n    expect(1s) me@db\n    fail denied\n")
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("start", "db") }()
	eventually(t, "the session", func() bool { return h.newest() != nil })
	sc := h.newest()
	sc.Print("$ ")
	eventually(t, "the send", func() bool { return len(sc.Inputs()) == 1 })
	sc.Print("\r\naccess denied\r\n")
	eventually(t, "the offer", func() bool { return strings.Contains(term.shown(), "s stop the session") })
	_, _ = term.type_.Write([]byte("s\r"))
	if r := <-done; r.code != exitError1 {
		t.Fatalf("after the offer: %+v", r)
	}
	if list, _ := h.svc.List(t.Context(), api.Filter{}); len(list) != 0 {
		t.Fatalf("s left the session: %d", len(list))
	}
}

func TestParsePass(t *testing.T) {
	h := newHarness(t)
	h.start("x")
	h.term = newFakeTerm()
	if r := h.run("attach", "x", "--pass", "bells"); r.code != exitUsage {
		t.Fatalf("--pass bells: %+v", r)
	}
	if p, err := parsePass("bell,links"); err != nil || p != 1|8 {
		t.Fatalf("bell,links: %v %v", p, err)
	}
}

func TestViewGroupDrawsTheGroupOnce(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.PutGroup(t.Context(), "dev", api.GroupSpec{}); err != nil {
		t.Fatal(err)
	}
	s, err := h.svc.Start(t.Context(), api.Spec{Group: "dev", Member: "web", Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		t.Fatal(err)
	}
	h.svc.Script(s.ID()).Print("serving on 8080")
	if r := h.run("view", "--group", "dev", "--size", "60x10"); r.code != 0 || !strings.Contains(r.stdout, "serving on 8080") {
		t.Fatalf("view --group: %+v", r)
	}
}

func TestDoUseTypesAPasswordIntoASessionThatHadInput(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_START"] = h.writeFile("start", "steps login\n    expect Password:\n    secret $PW\n")
	h.env["PW"] = "hunter2"
	sc := h.start("a")
	if _, err := h.svc.Session(sc.ID()).Input(t.Context(), api.Batch{Steps: []api.Step{{Text: "sudo -i\r"}}}); err != nil {
		t.Fatal(err)
	}
	sc.Print("Password: ")
	if r := h.run("do", "a", "--use", "login"); r.code != 0 || len(sc.Inputs()) != 2 {
		t.Fatalf("do --use: %+v, %d inputs", r, len(sc.Inputs()))
	}
}

func TestRecordedKeysReadBackLiterally(t *testing.T) {
	if got := inputLine([]byte("echo %i\t")); got != "keys echo %%i<Tab><Enter>" {
		t.Fatalf("keys line %q", got)
	}
}

// TestBlockFromTraceTakesThePromptBeforeMasks reads a trace as the recorder writes it: a line, then its echo; a
// password at a prompt that shows stars as one secret before the stars.
func TestBlockFromTraceTakesThePromptBeforeMasks(t *testing.T) {
	var buf bytes.Buffer
	tr, err := record.NewTrace(&buf, record.TraceHeader{Cols: 40, Rows: 5, Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []api.Frame{
		api.Output{Data: []byte("me@jump:~$ ")},
		api.Input{Data: []byte("sudo -i")}, api.Input{Data: []byte("\r")},
		api.Output{Data: []byte("sudo -i\r\n[sudo] password: ")},
		record.Secret{},
		api.Output{Data: []byte("*******\r\nroot@jump:~# ")},
	} {
		if err := tr.Frame(time.Millisecond, f); err != nil {
			t.Fatal(err)
		}
	}
	block, err := blockFromTrace(&buf, "j", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "start j\n    expect me@jump:~$\n    send sudo -i\n    expect [sudo] password:\n    secret\n    expect root@jump:~#\n"
	if block != want {
		t.Fatalf("block:\n%s\nwant:\n%s", block, want)
	}
}
