package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
)

// TestOverTheWire runs the core commands through the real client and wire API, with wisptest behind the server.
func TestOverTheWire(t *testing.T) {
	h := newHarness(t)
	l, target := wireListener(t)
	hd := httpapi.New(h.svc, httpapi.Options{})
	srv := httpapi.NewServer(hd, nil)
	go srv.Serve(l)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hd.Shutdown(ctx)
		_ = srv.Shutdown(ctx)
	})
	direct := h.svc
	run := func(args ...string) out {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var o out
		var stdout, stderr strings.Builder
		cfg := Config{
			Connect: func(ctx context.Context, _ Target) (wisp.Service, error) {
				c, err := client.Dial(ctx, target)
				if err != nil {
					return nil, err
				}
				return exitingServer{c, func() { _ = srv.Close() }}, nil
			},
			Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
			Environ:   func() []string { return nil },
			Getwd:     func() (string, error) { return h.dir, nil },
			Terminal:  h.term,
		}
		o.code = Main(ctx, cfg, args)
		o.stdout, o.stderr = stdout.String(), stderr.String()
		return o
	}
	r := run("run", "-n", "w", "--", "sh")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	sc := direct.Script(api.ID(strings.TrimSpace(r.stdout)))
	sc.Print("$ ")
	go func() {
		eventually(t, "the input", func() bool { return len(sc.Inputs()) == 1 })
		sc.Print("ls\r\nfile\r\n$ ")
	}()
	if r := run("do", "w", "-k", "ls<Enter>", "-m", "$ ", "-w", "5s"); r.code != 0 {
		t.Fatalf("do: %+v", r)
	}
	if r := run("view", "w", "--tail", "1"); r.code != 0 || r.stdout != "$\n" && r.stdout != "$ \n" {
		t.Fatalf("view: %+v", r)
	}
	if r := run("wait", "w", "-m", "never", "-t", "50ms"); r.code != exitTimeout {
		t.Fatalf("wait timeout: %+v", r)
	}
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- run("attach", "w", "--raw") }()
	eventually(t, "the redraw", func() bool { return strings.Contains(term.shown(), "file") })
	_, _ = term.type_.Write([]byte("q"))
	eventually(t, "the typed key", func() bool { return string(sc.Typed()) == "q" })
	_, _ = term.type_.Write([]byte{0x11})
	if r := <-done; r.code != 0 {
		t.Fatalf("attach: %+v", r)
	}
	if r := run("sessions", "upgrade"); r.code != exitError1 || !strings.Contains(r.stderr, "session upgrades") {
		t.Fatalf("sessions upgrade on a server without holders: %+v", r)
	}
	if r := run("daemon", "stop", "--keep"); r.code != 0 {
		t.Fatalf("daemon stop: %+v", r)
	}
	if got := direct.Shutdowns(); len(got) != 1 || got[0].Stop {
		t.Fatalf("shutdowns %+v", got)
	}
}

// exitingServer closes the test server after a shutdown request, as a real server exits; wisptest only records it.
type exitingServer struct {
	*client.Client
	exit func()
}

func (s exitingServer) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	err := s.Client.Shutdown(ctx, r)
	s.exit()
	return err
}
