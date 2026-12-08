package pty

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testproc"
)

// helperEnv selects a helper mode when the test binary runs as a child program.
const helperEnv = "WISP_PTY_TEST_HELPER"

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Unsetenv(helperEnv)
		os.Exit(runHelper(mode))
	}
	os.Exit(testproc.Main(m))
}

func runHelper(mode string) int {
	switch mode {
	case "echo":
		return helperEcho()
	case "sleep":
		time.Sleep(time.Hour)
		return 0
	case "burst":
		fmt.Print("LAST\r\n")
		return 0
	}
	if code, ok := helperOSMode(mode); ok {
		return code
	}
	fmt.Fprintln(os.Stderr, "unknown helper mode", mode)
	return 2
}

// helperEcho reads input lines and answers each; some lines are commands.
func helperEcho() int {
	fmt.Print("READY\r\n")
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "exit":
			n, _ := strconv.Atoi(arg)
			return n
		case "size":
			c, r := helperSize()
			fmt.Printf("SIZE %dx%d\r\n", c, r)
		case "spawn":
			c := exec.Command(os.Args[0])
			c.Env = append(os.Environ(), helperEnv+"=sleep")
			if err := c.Start(); err != nil {
				fmt.Printf("ERR %v\r\n", err)
				continue
			}
			fmt.Printf("CHILD %d\r\n", c.Process.Pid)
		default:
			if !helperOSCommand(cmd, arg) {
				fmt.Printf("GOT:%s\r\n", line)
			}
		}
	}
	return 0
}

// helperSpec starts the test binary in a helper mode.
func helperSpec(t *testing.T, mode string) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Spec{Argv: []string{exe}, Env: append(os.Environ(), helperEnv+"="+mode)}
}

// output collects everything a Process prints, read by one goroutine.
type output struct {
	mu   sync.Mutex
	cond *sync.Cond
	buf  strings.Builder
	err  error
}

func collect(p *Process) *output {
	o := &output{}
	o.cond = sync.NewCond(&o.mu)
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := p.Read(b)
			o.mu.Lock()
			o.buf.Write(b[:n])
			if err != nil {
				o.err = err
			}
			o.cond.Broadcast()
			o.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return o
}

// ansi matches the escape sequences ConPTY adds around text.
var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b[=>]`)

func (o *output) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return ansi.ReplaceAllString(o.buf.String(), "")
}

// waitUntil waits until cond holds for the collected text or the read ended, failing the test after timeout.
func (o *output) waitUntil(t *testing.T, what string, cond func(text string, err error) bool) string {
	t.Helper()
	timer := time.AfterFunc(10*time.Second, func() {
		o.mu.Lock()
		o.cond.Broadcast()
		o.mu.Unlock()
	})
	defer timer.Stop()
	deadline := time.Now().Add(10 * time.Second)
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		text := ansi.ReplaceAllString(o.buf.String(), "")
		if cond(text, o.err) {
			return text
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; output so far (err %v):\n%q", what, o.err, text)
		}
		o.cond.Wait()
	}
}

// within reports whether the output contains s within d.
func (o *output) within(d time.Duration, s string) bool {
	timer := time.AfterFunc(d, func() {
		o.mu.Lock()
		o.cond.Broadcast()
		o.mu.Unlock()
	})
	defer timer.Stop()
	deadline := time.Now().Add(d)
	o.mu.Lock()
	defer o.mu.Unlock()
	for !strings.Contains(ansi.ReplaceAllString(o.buf.String(), ""), s) {
		if !time.Now().Before(deadline) {
			return false
		}
		o.cond.Wait()
	}
	return true
}

// expectSize asks the helper for its window size until it reports want. ConPTY applies a resize asynchronously.
func expectSize(t *testing.T, p *Process, o *output, want string) {
	t.Helper()
	for range 50 {
		write(t, p, "size\r")
		if o.within(200*time.Millisecond, "SIZE "+want) {
			return
		}
	}
	t.Fatalf("size never became %s; output:\n%q", want, o.text())
}

// expect waits until the output contains s.
func (o *output) expect(t *testing.T, s string) string {
	t.Helper()
	return o.waitUntil(t, strconv.Quote(s), func(text string, _ error) bool { return strings.Contains(text, s) })
}

// expectEnd waits until reading the output ends and returns the error that ended it.
func (o *output) expectEnd(t *testing.T) error {
	t.Helper()
	o.waitUntil(t, "end of output", func(_ string, err error) bool { return err != nil })
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err
}

func startHelper(t *testing.T, mode string, size Size) (*Process, *output) {
	t.Helper()
	spec := helperSpec(t, mode)
	spec.Size = size
	p, err := Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Kill()
		p.Close()
	})
	o := collect(p)
	o.expect(t, "READY")
	return p, o
}

func write(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatalf("write %q: %v", s, err)
	}
}

func waitExit(t *testing.T, p *Process) ExitStatus {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("program did not end")
	}
	st, err := p.Wait()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestIOResizeAndExit(t *testing.T) {
	p, o := startHelper(t, "echo", Size{Cols: 90, Rows: 20})
	write(t, p, "hello\r")
	o.expect(t, "GOT:hello")
	expectSize(t, p, o, "90x20")
	if err := p.Resize(Size{Cols: 100, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	if s, err := p.Size(); err != nil || s != (Size{Cols: 100, Rows: 30}) {
		t.Fatalf("Size() = %v, %v", s, err)
	}
	expectSize(t, p, o, "100x30")
	write(t, p, "exit 3\r")
	if st := waitExit(t, p); st.Code != 3 || st.Signal != 0 || st.Stopped {
		t.Fatalf("status %+v, want exit 3", st)
	}
	if err := o.expectEnd(t); err != io.EOF {
		t.Fatalf("read ended with %v, want io.EOF", err)
	}
}

func TestCloseUnblocksRead(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := o.expectEnd(t); err != ErrClosed {
		t.Fatalf("read ended with %v, want ErrClosed", err)
	}
	if _, err := p.Write([]byte("x")); err != ErrClosed {
		t.Fatalf("write after close: %v", err)
	}
	waitExit(t, p)
}

func TestPauseHoldsReadsAndWrites(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	p.Pause()
	wrote := make(chan error, 1)
	go func() {
		_, err := p.Write([]byte("during\r"))
		wrote <- err
	}()
	select {
	case err := <-wrote:
		t.Fatalf("write finished while paused: %v", err)
	default:
	}
	if strings.Contains(o.text(), "GOT:during") {
		t.Fatal("input reached the program while paused")
	}
	p.Resume()
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	o.expect(t, "GOT:during")
}
