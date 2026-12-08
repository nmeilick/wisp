package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/pty"
)

// The core flows, driven through the real binary on every OS.

// lineLoop prints "ready", then "got:" and each line it reads, for up to a hundred lines.
func lineLoop() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/q", "/v:on", "/c", "echo ready& for /l %i in (1,1,100) do @(set l=& set /p l=& echo got:!l!)"}
	}
	return []string{"sh", "-c", "echo ready; while read l; do echo got:$l; done"}
}

// startLoop runs lineLoop as the session name and waits for it to be ready.
func startLoop(t *testing.T, e *Env, name string, opts ...string) string {
	t.Helper()
	args := append(append([]string{"run", "-n", name}, opts...), "--")
	id := strings.TrimSpace(mustRun(t, e, append(args, lineLoop()...)...).Stdout)
	mustRun(t, e, "wait", name, "-m", "ready", "-t", "20s")
	return id
}

// typeLine types text and Enter into the session and waits for lineLoop's answer.
func typeLine(t *testing.T, e *Env, session, text string) {
	t.Helper()
	mustRun(t, e, "do", session, "-s", text, "-k", "<Enter>", "-m", "got:"+text, "-w", "20s")
}

// sessionInfo is the part of 'status -j' these tests read.
type sessionInfo struct {
	ID      string `json:"id"`
	Process struct {
		State      string `json:"state"`
		Foreground *struct {
			Name string `json:"name"`
		} `json:"foreground"`
	} `json:"process"`
	Terminal struct {
		Title       string `json:"title"`
		HiddenInput bool   `json:"hidden_input"`
	} `json:"terminal"`
	Activity struct {
		InputSeq uint64 `json:"input_seq"`
	} `json:"activity"`
	Clients struct {
		Writer *struct{} `json:"writer"`
	} `json:"clients"`
	Shell struct {
		State    string `json:"state"`
		LastExit *int   `json:"last_exit"`
	} `json:"shell"`
}

func status(t *testing.T, e *Env, session string) sessionInfo {
	t.Helper()
	r := mustRun(t, e, "status", session, "-j")
	var s sessionInfo
	if err := json.Unmarshal([]byte(r.Stdout), &s); err != nil {
		t.Fatalf("status -j: %v\n%v", err, r)
	}
	return s
}

// daemonInfo is the part of 'daemon status -j' these tests read.
type daemonInfo struct {
	Daemon struct {
		PID      int    `json:"pid"`
		Version  string `json:"version"`
		Instance string `json:"instance"`
	} `json:"daemon"`
}

func daemonStatus(t *testing.T, e *Env, args ...string) daemonInfo {
	t.Helper()
	r := mustRun(t, e, append(args, "-j")...)
	var d daemonInfo
	if err := json.Unmarshal([]byte(r.Stdout), &d); err != nil || d.Daemon.PID == 0 {
		t.Fatalf("%v: %v\n%v", args, err, r)
	}
	return d
}

// TestWaitOutcomes checks each outcome of wait and its exit code: met, timeout, failed, and ended.
func TestWaitOutcomes(t *testing.T) {
	e := cliEnv(t)
	prog := []string{"sh", "-c", "echo ready; read l; echo got:$l; exit 7"}
	if runtime.GOOS == "windows" {
		prog = []string{"cmd.exe", "/q", "/c", "echo ready& set /p l=& call echo got:%l%& exit 7"}
	}
	mustRun(t, e, append([]string{"run", "-n", "w", "--"}, prog...)...)
	if r := mustRun(t, e, "wait", "w", "-m", "ready", "-t", "20s"); !strings.HasPrefix(r.Stdout, "met match#0 ") {
		t.Fatalf("met: %v", r)
	}
	if r := e.Run("wait", "w", "-m", "NEVER", "-t", "200ms"); r.Code != 3 || !strings.HasPrefix(r.Stdout, "timeout ") {
		t.Fatalf("a timeout must exit 3: %v", r)
	}
	if r := e.Run("wait", "w", "--fail", "ready", "-m", "NEVER", "-t", "20s"); r.Code != 1 || !strings.HasPrefix(r.Stdout, "failed ") {
		t.Fatalf("a --fail text on the screen must exit 1: %v", r)
	}
	mustRun(t, e, "do", "w", "-s", "bye", "-k", "<Enter>")
	if r := e.Run("wait", "w", "-m", "NEVER", "-t", "20s"); r.Code != 4 || !strings.HasPrefix(r.Stdout, "ended ") || !strings.Contains(r.Stdout, "exit=7") {
		t.Fatalf("a program that ends first must exit 4 with its exit code: %v", r)
	}
	if r := mustRun(t, e, "wait", "w", "-e", "-t", "20s"); !strings.Contains(r.Stdout, "exit=7") {
		t.Fatalf("wait -e: %v", r)
	}
}

// TestInputGuards checks that a guard refuses input before typing anything: a stale --if-input-seq and a secret
// while the program does not read hidden input are refused, and a current --if-input-seq lets the input through.
func TestInputGuards(t *testing.T) {
	e := cliEnv(t)
	startLoop(t, e, "g")
	typeLine(t, e, "g", "one")
	typeLine(t, e, "g", "two")
	if r := e.Run("do", "g", "--if-input-seq", "1", "-s", "NOPE", "-k", "<Enter>"); r.Code != 5 {
		t.Fatalf("a stale --if-input-seq must exit 5: %v", r)
	}
	e.Setenv("WISP_E2E_PW", "hunter2")
	// Windows cannot tell hidden input at all, so a secret is refused there as unsupported (exit 1).
	want := 5
	if runtime.GOOS == "windows" {
		want = 1
	}
	if r := e.Run("do", "g", "--secret", "WISP_E2E_PW"); r.Code != want || (want == 1 && !strings.Contains(r.Stderr, "cannot tell whether input is hidden")) {
		t.Fatalf("a secret without hidden input must exit %d: %v", want, r)
	}
	seq := status(t, e, "g").Activity.InputSeq
	mustRun(t, e, "do", "g", "--if-input-seq", strconv.FormatUint(seq, 10), "-s", "three", "-k", "<Enter>", "-m", "got:three", "-w", "20s")
	if r := mustRun(t, e, "view", "g"); strings.Contains(r.Stdout, "NOPE") || strings.Contains(r.Stdout, "hunter2") {
		t.Fatalf("refused input was typed: %v", r)
	}
}

// TestSampledTitle checks that the title a program sets reaches the session's status.
func TestSampledTitle(t *testing.T) {
	e := cliEnv(t)
	prog := []string{"sh", "-c", `printf '\033]2;wisp-title-7\007'; echo ready; exec sleep 30`}
	if runtime.GOOS == "windows" {
		prog = []string{"cmd.exe", "/q", "/c", "title wisp-title-7& echo ready& ping -n 30 127.0.0.1 >nul"}
	}
	mustRun(t, e, append([]string{"run", "-n", "t", "--"}, prog...)...)
	mustRun(t, e, "wait", "t", "-m", "ready", "-t", "20s")
	if !e.Poll(func() bool { return status(t, e, "t").Terminal.Title == "wisp-title-7" }, 10*time.Second) {
		t.Fatalf("the title never reached the status: %+v", status(t, e, "t"))
	}
}

// TestHiddenInputSecret checks the sampled terminal modes: a password prompt meets --hidden-input and shows in the
// status, a secret is typed there, and the foreground program's name is sampled.
func TestHiddenInputSecret(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ConPTY exposes neither the echo mode nor the foreground process, so wisp sees no hidden input there")
	}
	e := cliEnv(t)
	mustRun(t, e, "run", "-n", "p", "--", "sh", "-c", `stty -echo; printf 'pw: '; read pw; stty echo; echo; echo got-${#pw}; exec sleep 30`)
	mustRun(t, e, "wait", "p", "--hidden-input", "-t", "20s")
	if s := status(t, e, "p"); !s.Terminal.HiddenInput {
		t.Fatalf("the status does not show hidden input: %+v", s)
	}
	e.Setenv("WISP_E2E_PW", "hunter2")
	mustRun(t, e, "do", "p", "--secret", "WISP_E2E_PW", "-k", "<Enter>", "-m", "got-7", "-w", "20s")
	mustRun(t, e, "wait", "p", "--foreground", "sleep", "-t", "20s")
	if r := mustRun(t, e, "view", "p"); strings.Contains(r.Stdout, "hunter2") {
		t.Fatalf("the secret is on the screen: %v", r)
	}
}

// TestShellMarks checks OSC 133 shell marks: the prompt condition, the command-ended condition, and the command
// record with its exit code.
func TestShellMarks(t *testing.T) {
	e := cliEnv(t)
	prog := []string{"sh", "-c", `printf '\033]133;A\007$ \033]133;B\007'; read l; printf '\033]133;C\007'; echo out-$l; ` +
		`printf '\033]133;D;3\007\033]133;A\007$ \033]133;B\007'; exec sleep 30`}
	if runtime.GOOS == "windows" {
		mark := func(s string) string { return "[char]27+']133;" + s + "'+[char]7" }
		prog = []string{"powershell", "-NoProfile", "-Command",
			"[Console]::Write(" + mark("A") + "+'$ '+" + mark("B") + "); $l=[Console]::ReadLine(); [Console]::Write(" + mark("C") + "); " +
				"[Console]::WriteLine('out-'+$l); [Console]::Write(" + mark("D;3") + "+" + mark("A") + "+'$ '+" + mark("B") + "); Start-Sleep 30"}
	}
	mustRun(t, e, append([]string{"run", "-n", "m", "--"}, prog...)...)
	mustRun(t, e, "wait", "m", "--prompt", "-t", "30s")
	mustRun(t, e, "do", "m", "-s", "xy", "-k", "<Enter>", "--command-ended", "-w", "20s")
	if s := status(t, e, "m"); s.Shell.LastExit == nil || *s.Shell.LastExit != 3 {
		t.Fatalf("the status lacks the command's exit code: %+v", s)
	}
	var cmds struct {
		Commands []struct {
			Line string `json:"line"`
			Exit *int   `json:"exit"`
			Head string `json:"head"`
		} `json:"commands"`
	}
	r := mustRun(t, e, "commands", "m", "-j")
	if err := json.Unmarshal([]byte(r.Stdout), &cmds); err != nil || len(cmds.Commands) != 1 {
		t.Fatalf("commands -j: %v %v", err, r)
	}
	c := cmds.Commands[0]
	if c.Exit == nil || *c.Exit != 3 {
		t.Fatalf("the command record lacks exit 3: %v", r)
	}
	// ConPTY passes the marks through at once but draws the text on its own schedule, so on Windows the marks do not
	// bracket the command line and its output.
	if runtime.GOOS != "windows" && (c.Line != "xy" || !strings.Contains(c.Head, "out-xy")) {
		t.Fatalf("the command record lacks its line or output: %v", r)
	}
}

// TestRecordDefaultDir checks that run -r records with no configuration: into the recording directory under the
// state directory, created private on first use.
func TestRecordDefaultDir(t *testing.T) {
	e := cliEnv(t)
	startLoop(t, e, "r", "-r")
	var rec struct {
		Active bool   `json:"active"`
		Path   string `json:"path"`
	}
	r := mustRun(t, e, "record", "status", "r", "-j")
	if err := json.Unmarshal([]byte(r.Stdout), &rec); err != nil || !rec.Active {
		t.Fatalf("record status -j: %v %v", err, r)
	}
	if _, err := os.Stat(rec.Path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	dir := filepath.Join(e.StateDir, "wisp", "recordings")
	if filepath.Dir(rec.Path) != dir {
		t.Fatalf("recording at %s, want it in %s", rec.Path, dir)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("the recording directory has mode %v, want 0700", fi.Mode().Perm())
	}
}

// TestRecordSizeLimits checks [daemon] record_max and record_quota on the server a command starts: a recording that
// reaches the cap ends with reason limit while the session runs on, and the quota then refuses the next one.
func TestRecordSizeLimits(t *testing.T) {
	e := cliEnv(t)
	cfg := filepath.Join(e.Dir, "wisp.toml")
	if err := os.WriteFile(cfg, []byte("[daemon]\nrecord_max = \"4K\"\nrecord_quota = \"4K\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Setenv("WISP_CONFIG", cfg)
	startLoop(t, e, "r", "-r")
	for i := range 60 {
		typeLine(t, e, "r", fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 100)))
		if !strings.Contains(mustRun(t, e, "record", "status", "r", "-j").Stdout, `"active": true`) {
			break
		}
	}
	var rec struct {
		Active   bool `json:"active"`
		Segments []struct {
			Reason string `json:"reason"`
		} `json:"segments"`
	}
	r := mustRun(t, e, "record", "status", "r", "-j")
	if err := json.Unmarshal([]byte(r.Stdout), &rec); err != nil || rec.Active || len(rec.Segments) == 0 ||
		rec.Segments[len(rec.Segments)-1].Reason != "limit" {
		t.Fatalf("the recording did not end at its cap: %v %v", err, r)
	}
	if s := status(t, e, "r"); s.Process.State != "running" {
		t.Fatalf("the session ended with its recording: %+v", s)
	}
	if r := e.Run("record", "start", "r"); r.Code == 0 || !strings.Contains(r.Stderr, "quota") {
		t.Fatalf("a recording over the quota: %v", r)
	}
}

// TestRecordMarkPlay records a session into an asciicast with a mark, lists the mark, and plays the recording in a
// terminal.
func TestRecordMarkPlay(t *testing.T) {
	e := cliEnv(t)
	startLoop(t, e, "r")
	mustRun(t, e, "record", "start", "r", "rec.cast")
	typeLine(t, e, "r", "one")
	mustRun(t, e, "record", "mark", "r", "step-one")
	typeLine(t, e, "r", "two")
	mustRun(t, e, "record", "stop", "r")
	file := filepath.Join(e.Home, "rec.cast")
	data, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(data), `{"version":2,`) || !strings.Contains(string(data), "got:two") {
		t.Fatalf("the recording is not a complete asciicast: %v\n%.300s", err, data)
	}
	if r := mustRun(t, e, "play", "rec.cast", "--markers", "-j"); !strings.Contains(r.Stdout, `"label": "step-one"`) {
		t.Fatalf("play --markers: %v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := pty.Start(ctx, pty.Spec{Argv: []string{e.Bin, "play", "rec.cast", "--speed", "100"}, Env: e.Environ(), Dir: e.Home, Size: pty.Size{Cols: 120, Rows: 40}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out ptyOutput
	go out.collect(p)
	st, err := p.Wait()
	if err != nil || st.Code != 0 {
		t.Fatalf("play: %v %v; output %q", st, err, out.String())
	}
	if !e.Poll(func() bool { return strings.Contains(out.String(), "got:two") }, 10*time.Second) {
		t.Fatalf("play did not show the recording: %q", out.String())
	}
}

// TestGroups runs members into groups, by run --group and by group apply, addresses them as GROUP/MEMBER, and
// removes a group with its sessions.
func TestGroups(t *testing.T) {
	e := cliEnv(t)
	for _, m := range []string{"a", "b"} {
		mustRun(t, e, append([]string{"run", "--group", "dev", "--member", m, "--"}, lineLoop()...)...)
	}
	mustRun(t, e, "wait", "dev/a", "-m", "ready", "-t", "20s")
	mustRun(t, e, "wait", "dev/b", "-m", "ready", "-t", "20s")
	typeLine(t, e, "dev/b", "hi")
	var g struct {
		Sessions []struct {
			Member string `json:"member"`
			State  string `json:"state"`
		} `json:"sessions"`
	}
	r := mustRun(t, e, "group", "show", "dev", "-j")
	if err := json.Unmarshal([]byte(r.Stdout), &g); err != nil || len(g.Sessions) != 2 {
		t.Fatalf("group show: %v %v", err, r)
	}

	spec, err := json.Marshal(map[string]any{"members": []any{
		map[string]any{"member": "m", "program": map[string]any{"argv": lineLoop(), "inherit_env": true}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	specFile := filepath.Join(e.Dir, "ops.json")
	if err := os.WriteFile(specFile, spec, 0o600); err != nil {
		t.Fatal(err)
	}
	mustRun(t, e, "group", "apply", "ops", "-f", specFile)
	mustRun(t, e, "wait", "ops/m", "-m", "ready", "-t", "20s")
	typeLine(t, e, "ops/m", "applied")

	if r := e.Run("group", "remove", "dev"); r.Code != 1 || !strings.Contains(r.Stderr, "still runs") {
		t.Fatalf("removing a group with running members needs -f: %v", r)
	}
	mustRun(t, e, "group", "remove", "-f", "dev")
	if r := e.Run("status", "dev/a"); r.Code != 1 || !strings.Contains(r.Stderr, "no session dev/a") {
		t.Fatalf("a member of a removed group is still there: %v", r)
	}
	if r := mustRun(t, e, "group", "list"); strings.Contains(r.Stdout, "dev") || !strings.Contains(r.Stdout, "ops") {
		t.Fatalf("group list after removing dev: %v", r)
	}
}

// TestCrashAdoption kills the server outright and checks that the next one adopts the running session with its
// screen and input.
func TestCrashAdoption(t *testing.T) {
	e := cliEnv(t)
	id := startLoop(t, e, "c")
	typeLine(t, e, "c", "before")
	old := daemonStatus(t, e, "daemon", "status")
	proc, err := os.FindProcess(old.Daemon.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	if !e.Poll(func() bool { return e.Run("daemon", "status").Code == 1 }, 20*time.Second) {
		t.Fatal("the killed server still answers")
	}
	// Any command starts a new server on demand, which adopts the session.
	s := status(t, e, "c")
	if s.ID != id || s.Process.State != "running" {
		t.Fatalf("the session did not survive the server: %+v", s)
	}
	if now := daemonStatus(t, e, "daemon", "status"); now.Daemon.PID == old.Daemon.PID {
		t.Fatalf("the same server answers after the kill: %+v", now)
	}
	if r := mustRun(t, e, "view", "c"); !strings.Contains(r.Stdout, "got:before") {
		t.Fatalf("the adopted session lost its screen: %v", r)
	}
	typeLine(t, e, "c", "after")
}

// TestDaemonUpgrade installs a second build and restarts the server on it; the session keeps running and takes input.
func TestDaemonUpgrade(t *testing.T) {
	e := cliEnv(t)
	next := NextWisp(t)
	id := startLoop(t, e, "u")
	before := daemonStatus(t, e, "daemon", "status")
	e.Install(next)
	after := daemonStatus(t, e, "daemon", "upgrade")
	if after.Daemon.Version != NextVersion {
		t.Fatalf("daemon upgrade: before %+v, after %+v", before, after)
	}
	if s := status(t, e, "u"); s.ID != id || s.Process.State != "running" {
		t.Fatalf("the session did not survive the upgrade: %+v", s)
	}
	typeLine(t, e, "u", "upgraded")
}

// TestSessionsUpgrade switches a running session's holder to a second build: the holder reports the new version and
// the program keeps its terminal, screen, and input. On Windows the server refuses and the session goes on.
func TestSessionsUpgrade(t *testing.T) {
	e := cliEnv(t)
	next := NextWisp(t)
	id := startLoop(t, e, "h")
	typeLine(t, e, "h", "before")
	e.Install(next)
	mustRun(t, e, "daemon", "upgrade")
	if runtime.GOOS == "windows" {
		// Holders on Windows keep their code until their session is respawned; the server says so.
		if r := e.Run("sessions", "upgrade"); r.Code != 1 || !strings.Contains(r.Stderr, "keep their code") {
			t.Fatalf("sessions upgrade on Windows: %v", r)
		}
		typeLine(t, e, "h", "after")
		return
	}
	r := mustRun(t, e, "sessions", "upgrade")
	if !strings.HasPrefix(r.Stdout, id+" ") || !strings.Contains(r.Stdout, "-> "+NextVersion+" ok ") {
		t.Fatalf("sessions upgrade: %v", r)
	}
	if r := mustRun(t, e, "view", "h"); !strings.Contains(r.Stdout, "got:before") {
		t.Fatalf("the upgraded holder lost the screen: %v", r)
	}
	typeLine(t, e, "h", "after")
}

// TestAttachUntilExit attaches a terminal, types through it, and ends with the program, whose exit code attach
// returns. Unlike the detach-key tests it needs no control key, so it runs on Windows too.
func TestAttachUntilExit(t *testing.T) {
	e := cliEnv(t)
	prog := []string{"sh", "-c", "echo attached-ok; read l; echo typed:$l; exit 5"}
	if runtime.GOOS == "windows" {
		prog = []string{"cmd.exe", "/q", "/c", "echo attached-ok& set /p l=& call echo typed:%l%& exit 5"}
	}
	mustRun(t, e, append([]string{"run", "-n", "x", "--"}, prog...)...)
	mustRun(t, e, "wait", "x", "-m", "attached-ok", "-t", "20s")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := pty.Start(ctx, pty.Spec{Argv: []string{e.Bin, "attach", "x", "--raw"}, Env: e.Environ(), Size: pty.Size{Cols: 100, Rows: 30}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out ptyOutput
	go out.collect(p)
	// The writer role shows in the status once attach has connected; typing earlier could reach no one.
	if !e.Poll(func() bool { return status(t, e, "x").Clients.Writer != nil }, 20*time.Second) {
		t.Fatalf("attach never connected: %q", out.String())
	}
	if _, err := p.Write([]byte("xyz\r")); err != nil {
		t.Fatal(err)
	}
	st, err := p.Wait()
	if err != nil || st.Code != 5 {
		t.Fatalf("attach must end with the program's exit code 5: %v %v; output %q", st, err, out.String())
	}
	if r := mustRun(t, e, "view", "x"); !strings.Contains(r.Stdout, "typed:xyz") {
		t.Fatalf("the typed line did not reach the program: %v", r)
	}
}

// TestDrawnAttachEndsWithTheSignalOfTheProgram checks that a drawn attach, outside the launcher, ends with 128 plus
// the number of the signal that ended the program, as shells do, and says so in its end line.
func TestDrawnAttachEndsWithTheSignalOfTheProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals are POSIX")
	}
	e := cliEnv(t)
	mustRun(t, e, "run", "-n", "x", "--", "sh", "-c", "echo attached-ok; read l; kill -TERM $$")
	mustRun(t, e, "wait", "x", "-m", "attached-ok", "-t", "20s")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := pty.Start(ctx, pty.Spec{Argv: []string{e.Bin, "attach", "x"}, Env: e.Environ(), Size: pty.Size{Cols: 100, Rows: 30}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out ptyOutput
	go out.collect(p)
	if !e.Poll(func() bool { return status(t, e, "x").Clients.Writer != nil }, 20*time.Second) {
		t.Fatalf("attach never connected: %q", out.String())
	}
	if _, err := p.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	st, err := p.Wait()
	if err != nil || st.Code != 128+15 {
		t.Fatalf("attach must end with 143 for SIGTERM: %v %v; output %q", st, err, out.String())
	}
	if !e.Poll(func() bool { return strings.Contains(out.String(), "#1 x killed by SIGTERM") }, 5*time.Second) {
		t.Fatalf("no end line: %q", out.String())
	}
}
