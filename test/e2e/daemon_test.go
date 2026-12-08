package e2e

import (
	"bufio"
	"context"
	"io"
	"os"
	"runtime"
	"testing"
	"time"
)

// TestDaemonRunKeepsSessions checks that the sessions of a foreground server ('daemon run') live in holders: they
// survive the server's death, and the server the next command starts adopts them.
func TestDaemonRunKeepsSessions(t *testing.T) {
	e := cliEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := e.Command(ctx, "daemon", "run")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	if !e.Poll(func() bool { return e.Run("daemon", "status").Code == 0 }, 20*time.Second) {
		t.Fatal("'daemon run' did not serve within 20 s")
	}
	mustRun(t, e, append([]string{"run", "-n", "s1", "--"}, echoProgram()...)...)
	mustRun(t, e, "wait", "s1", "-m", "ready", "-t", "20s")
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	mustRun(t, e, "do", "s1", "-s", "hello", "-k", "<Enter>", "-m", "got:hello", "-w", "20s")
}

// TestDaemonRunReadyFDNotInherited checks that the ready pipe of 'daemon run --ready-fd' does not leak into the
// holders the server starts: once the server is gone, the supervisor reading the pipe sees its end.
func TestDaemonRunReadyFDNotInherited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--ready-fd passes a Unix file descriptor")
	}
	e := cliEnv(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := e.Command(ctx, "daemon", "run", "--ready-fd", "3")
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	br := bufio.NewReader(r)
	if line, err := br.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("ready line %q, %v", line, err)
	}
	mustRun(t, e, append([]string{"run", "-n", "s1", "--"}, echoProgram()...)...)
	mustRun(t, e, "wait", "s1", "-m", "ready", "-t", "20s")
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	eof := make(chan error, 1)
	go func() {
		_, err := br.ReadString('\n')
		eof <- err
	}()
	select {
	case err := <-eof:
		if err != io.EOF {
			t.Fatalf("reading the ready pipe after the server died: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the ready pipe stays open after the server died: a holder inherited it")
	}
}
