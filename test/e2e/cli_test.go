package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/pty"
)

// cliEnv returns an environment whose wisp binary can run a server, or skips: until the manager is wired into
// cmd/wisp, the CLI can only reach a server that something else started.
func cliEnv(t *testing.T) *Env {
	t.Helper()
	e := NewEnv(t)
	r := e.Run("version", "-j")
	var v struct {
		Daemon bool `json:"daemon"`
	}
	if r.Code != 0 || json.Unmarshal([]byte(r.Stdout), &v) != nil {
		t.Fatalf("version -j: %v", r)
	}
	if !v.Daemon {
		t.Skip("this wisp binary has no server built in yet (the service package is not wired into cmd/wisp)")
	}
	return e
}

// echoProgram prints "ready", reads a line, prints "got:" and the line, and stays alive for a while.
func echoProgram() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/q", "/c", "echo ready& set /p line=& call echo got:%line%& ping -n 30 127.0.0.1 >nul"}
	}
	return []string{"sh", "-c", "echo ready; read line; echo got:$line; sleep 30"}
}

func mustRun(t *testing.T, e *Env, args ...string) Result {
	t.Helper()
	r := e.Run(args...)
	if r.Code != 0 {
		t.Fatalf("%v", r)
	}
	return r
}

func TestCLIRunWaitInputViewStop(t *testing.T) {
	e := cliEnv(t)
	id := strings.TrimSpace(mustRun(t, e, append([]string{"run", "-n", "s1", "--"}, echoProgram()...)...).Stdout)
	if !strings.HasPrefix(id, "_s") {
		t.Fatalf("run printed %q, want a session id", id)
	}
	mustRun(t, e, "wait", "s1", "-m", "ready", "-t", "20s")
	r := mustRun(t, e, "do", "s1", "-s", "hello", "-k", "<Enter>", "-m", "got:hello", "-w", "20s")
	if !strings.HasPrefix(r.Stdout, "met match#0 "+id) {
		t.Fatalf("do: %v", r)
	}
	if r := mustRun(t, e, "view", id); !strings.Contains(r.Stdout, "got:hello") {
		t.Fatalf("view: %v", r)
	}
	mustRun(t, e, "stop", "s1")
	if r := e.Run("wait", "s1", "-e", "-t", "20s"); r.Code != 0 || !strings.Contains(r.Stdout, "exit=stopped") {
		t.Fatalf("wait -e after stop: %v", r)
	}
	mustRun(t, e, "remove", "s1")
	if r := e.Run("status", "s1"); r.Code != 1 {
		t.Fatalf("status after remove: %v", r)
	}
}

func TestCLINamesAndJSON(t *testing.T) {
	e := cliEnv(t)
	prog := echoProgram()
	id := strings.TrimSpace(mustRun(t, e, append([]string{"run", "-n", "web", "--"}, prog...)...).Stdout)
	if r := e.Run(append([]string{"run", "-n", "web", "--"}, prog...)...); r.Code != 1 {
		t.Fatalf("a second running session with the name must fail: %v", r)
	}
	if r := mustRun(t, e, append([]string{"run", "-n", "web", "--if-exists", "keep", "--"}, prog...)...); strings.TrimSpace(r.Stdout) != id {
		t.Fatalf("--if-exists keep printed %q, want %s", r.Stdout, id)
	}
	var list struct {
		Sessions []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"sessions"`
	}
	r := mustRun(t, e, "list", "-j")
	if err := json.Unmarshal([]byte(r.Stdout), &list); err != nil || len(list.Sessions) != 1 || list.Sessions[0].Name != "web" {
		t.Fatalf("list -j: %v %v", err, r)
	}
	mustRun(t, e, "rename", "web", "api")
	if r := mustRun(t, e, "status", "api", "-j"); !strings.Contains(r.Stdout, id) {
		t.Fatalf("status by the new name: %v", r)
	}
	if r := e.Run("wait", "web", "-e", "-t", "1s"); r.Code != 1 {
		t.Fatalf("the old name must be gone: %v", r)
	}
	mustRun(t, e, "remove", "-f", "a*")
	if r := mustRun(t, e, "list", "-j"); strings.Contains(r.Stdout, id) {
		t.Fatalf("remove -f with a pattern left the session: %v", r)
	}
}

// ptyOutput collects what a program writes to its terminal.
type ptyOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *ptyOutput) collect(p *pty.Process) {
	b := make([]byte, 4096)
	for {
		n, err := p.Read(b)
		o.mu.Lock()
		o.buf.Write(b[:n])
		o.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (o *ptyOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

func TestCLIAttachDetachKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hosting the CLI in a ConPTY sends no raw control keys reliably; the attach loop is unit-tested")
	}
	e := cliEnv(t)
	mustRun(t, e, "run", "-n", "a1", "--", "sh", "-c", "echo attached-ok; read line; echo typed:$line; sleep 30")
	mustRun(t, e, "wait", "a1", "-m", "attached-ok", "-t", "20s")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := pty.Start(ctx, pty.Spec{Argv: []string{e.Bin, "attach", "a1", "--raw"}, Env: e.Environ(), Size: pty.Size{Cols: 100, Rows: 30}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out ptyOutput
	go out.collect(p)
	if !e.Poll(func() bool { return strings.Contains(out.String(), "attached-ok") }, 20*time.Second) {
		t.Fatalf("the attach never showed the screen: %q", out.String())
	}
	if _, err := p.Write([]byte("xyz\r")); err != nil {
		t.Fatal(err)
	}
	e.WaitFor(20*time.Second, StdoutContains("typed:xyz"), "view", "a1")
	if _, err := p.Write([]byte{0x11}); err != nil {
		t.Fatal(err)
	}
	st, err := p.Wait()
	if err != nil || st.Code != 0 {
		t.Fatalf("attach after the detach key: %v %v; output %q", st, err, out.String())
	}
	// The reader may still be draining the terminal after the process exited.
	if !e.Poll(func() bool { return strings.Contains(out.String(), "detached") }, 10*time.Second) {
		t.Fatalf("no detach message: %q", out.String())
	}
	if r := mustRun(t, e, "status", "a1", "-j"); !strings.Contains(r.Stdout, `"state": "running"`) {
		t.Fatalf("detaching must leave the session running: %v", r)
	}
}

// TestCLIStartAttachesDrawn runs a start block's steps in a new session, then attaches this terminal with a drawn
// view, whose detach key opens the menu, where d detaches.
func TestCLIStartAttachesDrawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hosting the CLI in a ConPTY sends no raw control keys reliably; the drawn view is unit-tested")
	}
	e := cliEnv(t)
	dir := filepath.Join(e.ConfigDir, "wisp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := "start web\n    command sh\n    send echo step-$((40+2))\n    expect step-42\n"
	if err := os.WriteFile(filepath.Join(dir, "start"), []byte(start), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := pty.Start(ctx, pty.Spec{Argv: []string{e.Bin, "start", "web"}, Env: e.Environ(), Size: pty.Size{Cols: 100, Rows: 30}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var out ptyOutput
	go out.collect(p)
	if !e.Poll(func() bool {
		r := e.Run("status", "web", "-j")
		return r.Code == 0 && strings.Contains(r.Stdout, `"writer"`)
	}, 30*time.Second) {
		t.Fatalf("start never attached: %q", out.String())
	}
	e.WaitFor(10*time.Second, StdoutContains("step-42"), "view", "web")
	if _, err := p.Write([]byte("echo typed-$((6*7))\r")); err != nil {
		t.Fatal(err)
	}
	e.WaitFor(20*time.Second, StdoutContains("typed-42"), "view", "web")
	if _, err := p.Write([]byte{0x11}); err != nil {
		t.Fatal(err)
	}
	// The menu takes its keys once it is drawn; d detaches.
	if !e.Poll(func() bool {
		_, _ = p.Write([]byte("d"))
		r := e.Run("status", "web", "-j")
		return r.Code == 0 && !strings.Contains(r.Stdout, `"writer"`)
	}, 20*time.Second) {
		t.Fatalf("the menu never detached: %q", out.String())
	}
	st, err := p.Wait()
	if err != nil || st.Code != 0 {
		t.Fatalf("start after detaching: %v %v; output %q", st, err, out.String())
	}
}

// TestCLIRecordingLeavesOutAPasswordThatIsNotEchoed types a password at a prompt that does not echo it and checks
// that the recording holds neither the typed password nor any echo of it. On Windows, where the server cannot tell
// that input is hidden, the recorder decides by the missing echo.
func TestCLIRecordingMarksOrSealsAPassword(t *testing.T) {
	e := cliEnv(t)
	key := filepath.Join(e.Dir, "audit.key")
	mustRun(t, e, "record", "keygen", key)
	prog := []string{"sh", "-c", "stty -echo; printf 'Password: '; read p; stty echo; echo; echo done-$((40+2)); sleep 30"}
	if runtime.GOOS == "windows" {
		prog = []string{"powershell", "-NoProfile", "-Command",
			"$p = Read-Host -AsSecureString 'Password'; Write-Output ('done-' + (40+2)); Start-Sleep 30"}
	}
	for name, flags := range map[string][]string{"mark": nil, "seal": {"--record-seal-key", key + ".pub"}} {
		trace := filepath.Join(e.Dir, name+".trace")
		args := append([]string{"run", "-n", name, "--record-file", trace}, flags...)
		mustRun(t, e, append(append(args, "--"), prog...)...)
		mustRun(t, e, "wait", name, "-m", "Password", "-t", "30s")
		mustRun(t, e, "key", name, "hunter2<Enter>")
		mustRun(t, e, "wait", name, "-m", "done-42", "-t", "30s")
		mustRun(t, e, "record", "stop", name)
		b, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		if name == "seal" && strings.Contains(string(b), "hunter") {
			t.Fatalf("the password reached the sealed recording:\n%s", b)
		}
		masked := mustRun(t, e, "play", trace, "--input").Stdout
		if strings.Contains(masked, "hunter") || !strings.Contains(masked, "●●●● [secret at \"Password:") {
			t.Fatalf("%s: play --input:\n%s\n%s", name, masked, b)
		}
		reveal := []string{"--reveal-secrets"}
		if name == "seal" {
			reveal = []string{"--key", key}
		}
		if out := mustRun(t, e, append([]string{"play", trace, "--input"}, reveal...)...).Stdout; !strings.Contains(out, `"hunter2\r"`) {
			t.Fatalf("%s: revealed:\n%s\n%s", name, out, b)
		}
	}
}
