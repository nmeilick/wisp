package session_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// collectOutput reads output frames until the text contains want, and returns it.
func collectOutput(t *testing.T, a wisp.Attachment, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var b strings.Builder
	for !strings.Contains(b.String(), want) {
		f, err := a.Recv(ctx)
		if err != nil {
			t.Fatalf("waiting for output %q: %v (got %q)", want, err, b.String())
		}
		if o, ok := f.(api.Output); ok {
			b.Write(o.Data)
		}
	}
	return b.String()
}

// Close may run while another goroutine waits in Recv, as a reader loop and the code that stops it do: that Recv
// gets the end, and Close returns.
func TestCloseWhileAnotherGoroutineReceives(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := p.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := a.Recv(context.Background()); err != nil {
				ended <- err
				return
			}
		}
	}()
	p.Write("x")
	if err := a.Close(ctx); err != nil {
		t.Fatalf("closing the attach: %v", err)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, io.EOF) {
			t.Errorf("the reader ended with %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the reader never got the end")
	}
	// The fake program's reader waits in the feed's Recv.
	if err := p.Feed.Close(ctx); err != nil {
		t.Fatalf("closing the feed: %v", err)
	}
}

// A revoked end-on-close attach has no authority left: its client's close, sent before it read the end, does not
// stop the session.
func TestCloseAfterRevokeKeepsTheSession(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := p.Session.Attach(ctx, api.AttachOptions{EndOnClose: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Session.Revoke(ctx, a.Ready().Client); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(ctx); err != nil {
		t.Fatalf("closing the revoked attach: %v", err)
	}
	// A stop would reach the program before input sent after it: control frames go first.
	if _, err := p.Session.Input(ctx, api.Batch{Steps: []api.Step{{Text: "after"}}}); err != nil {
		t.Fatal(err)
	}
	p.WaitInput("after")
	if stops := p.Stops(); len(stops) != 0 {
		t.Fatalf("the revoked client's close stopped the session: %+v", stops)
	}
}

func TestBridgeFiltersQueriesAndClipboard(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	ctx := context.Background()
	plain, err := p.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := p.Session.Attach(ctx, api.AttachOptions{FilterQueries: true})
	if err != nil {
		t.Fatal(err)
	}
	p.Write("a\x1b[6nb\x1b]52;c;aGk=\x07c END")
	if got := collectOutput(t, plain, "END"); got != "a\x1b[6nbc END" {
		t.Errorf("plain viewer got %q; want the query kept and the clipboard write stripped", got)
	}
	if got := collectOutput(t, filtered, "END"); got != "abc END" {
		t.Errorf("filtering viewer got %q", got)
	}

	allow := sessiontest.Start(t, session.Config{Spec: api.Spec{Policy: api.Policy{Clipboard: api.ClipboardAllow}}},
		api.FeedOptions{})
	a, err := allow.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	allow.Write("\x1b]52;c;aGk=\x07END")
	if got := collectOutput(t, a, "END"); got != "\x1b]52;c;aGk=\x07END" {
		t.Errorf("with clipboard allowed got %q", got)
	}
}

func TestBridgeMarksStateAndExit(t *testing.T) {
	p := sessiontest.Start(t, session.Config{Spec: api.Spec{Program: api.Program{Argv: []string{"remote"}}}},
		api.FeedOptions{})
	s := p.Session
	ctx := context.Background()
	a, err := s.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r := a.Ready().Session; r.Process.State != api.StateRunning || r.Process.Argv[0] != "remote" {
		t.Errorf("ready session %+v", r.Process)
	}
	p.Write("before")
	if err := p.Feed.Send(ctx, api.Mark{Label: "here"}); err != nil {
		t.Fatal(err)
	}
	p.Write("after\x1b]7770;mark;prog\x07")
	m := recvType[api.Marked](t, a)
	if m.Label != "here" || m.Offset != uint64(len("before")) || m.Source != api.MarkClient {
		t.Errorf("client mark %+v", m)
	}
	if m := recvType[api.Marked](t, a); m.Label != "prog" || m.Source != api.MarkProgram {
		t.Errorf("program mark %+v", m)
	}
	title := "remote title"
	if err := p.Feed.Send(ctx, api.FeedState{Title: &title}); err != nil {
		t.Fatal(err)
	}
	p.SetTTY(api.TTY{Canonical: true})
	for m := recvType[api.Mode](t, a); m.HiddenInput == nil || !*m.HiddenInput; m = recvType[api.Mode](t, a) {
	}
	in, _ := s.Status(ctx)
	if in.Terminal.Title != title || in.Terminal.HiddenInput == nil || !*in.Terminal.HiddenInput {
		t.Errorf("terminal %+v", in.Terminal)
	}
	if _, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "hello"}}}); err != nil {
		t.Fatal(err)
	}
	p.WaitInput("hello")
	p.Exit(5)
	if e := recvType[api.Exited](t, a); e.Code == nil || *e.Code != 5 {
		t.Errorf("exit frame %+v", e)
	}
	if e := recvType[api.End](t, a); e.Reason != api.EndExited {
		t.Errorf("end %+v", e)
	}
	in, _ = s.Status(ctx)
	if in.Process.State != api.StateEnded || *in.Process.Exit.Code != 5 {
		t.Errorf("process %+v", in.Process)
	}
	if _, err := s.Respawn(ctx, api.RespawnOptions{}); errCode(err) != api.CodeUnsupported {
		t.Errorf("respawning a bridge: %v", err)
	}
}

func TestBridgeEndsAfterFeedGrace(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_000_000, 0))
	grace := api.Duration(time.Minute)
	p := sessiontest.Start(t, session.Config{Clock: clock}, api.FeedOptions{Grace: grace})
	s := p.Session
	ctx := context.Background()

	p.Drop()
	clock.Advance(grace.Std() / 2)
	p.Connect(api.FeedOptions{Grace: grace})
	clock.Advance(grace.Std())
	if in, _ := s.Status(ctx); in.Process.State != api.StateRunning {
		t.Fatalf("a feed that reconnected within the grace window lost its bridge: %s", in.Process.State)
	}
	p.Drop()
	clock.Advance(grace.Std())
	in := sessiontest.WaitState(t, s, api.StateEnded)
	if in.Process.Exit.EndedBy != api.EndedByFeedClose {
		t.Errorf("ended by %q, want feed_close", in.Process.Exit.EndedBy)
	}
}

func TestBridgeTwoPhaseStop(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_000_000, 0))
	p := sessiontest.Start(t, session.Config{Clock: clock, StopGrace: time.Second}, api.FeedOptions{})
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { done <- p.Session.Stop(ctx, api.StopOptions{}) }()
	sessiontest.WaitFor(t, 10*time.Second, "a stop request", func() bool { return len(p.Stops()) == 1 })
	clock.Advance(time.Second)
	sessiontest.WaitFor(t, 10*time.Second, "a forced stop request", func() bool { return len(p.Stops()) == 2 })
	if st := p.Stops(); st[0].Reason != api.EndedByStop || st[0].Force || !st[1].Force {
		t.Errorf("stop requests %+v", st)
	}
	clock.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if in, _ := p.Session.Status(ctx); in.Process.Exit.EndedBy != api.EndedByStop {
		t.Errorf("exit %+v", in.Process.Exit)
	}
}

func TestLifetimeLimitWithClock(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_000_000, 0))
	month := api.Duration(30 * 24 * time.Hour)
	s, err := session.New(context.Background(), session.Config{Clock: clock,
		Spec: api.Spec{Transport: api.TransportBridge, Limits: api.SessionLimits{Lifetime: month}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	clock.Advance(month.Std() - time.Millisecond)
	if in, _ := s.Status(context.Background()); in.Process.State != api.StatePending {
		t.Fatalf("state %s before the lifetime passed, want pending (no feed yet)", in.Process.State)
	}
	clock.Advance(time.Millisecond)
	if in := sessiontest.WaitState(t, s, api.StateEnded); in.Process.Exit.EndedBy != api.EndedByLifetime {
		t.Errorf("ended by %q", in.Process.Exit.EndedBy)
	}
}

func TestReadOnlyBridgeRefusesInput(t *testing.T) {
	p := sessiontest.Start(t, session.Config{Spec: api.Spec{ReadOnly: true}}, api.FeedOptions{})
	ctx := context.Background()
	if _, err := p.Session.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}}); errCode(err) != api.CodeRefused {
		t.Errorf("input: %v, want refused", err)
	}
	if _, err := p.Session.Attach(ctx, api.AttachOptions{Role: api.RoleWriter}); errCode(err) != api.CodeRefused {
		t.Errorf("writer attach: %v, want refused", err)
	}
}

func TestSlowViewerGetsResync(t *testing.T) {
	p := sessiontest.Start(t, session.Config{QueueBytes: 4096}, api.FeedOptions{})
	ctx := context.Background()
	a, err := p.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r := recvType[api.Reset](t, a); r.Resync {
		t.Fatal("first reset is a resync")
	}
	for range 10 {
		p.Write(strings.Repeat("x", 1000))
	}
	p.Write("LAST")
	r := recvType[api.Reset](t, a)
	if !r.Resync || r.Offset != 10*1000+4 {
		t.Errorf("reset after overflow %+v", r)
	}
	if err := a.Send(ctx, api.Ping{ID: 9}); err != nil {
		t.Fatal(err)
	}
	if pong := recvType[api.Pong](t, a); pong.ID != 9 {
		t.Errorf("pong %+v", pong)
	}
}

func TestResumeFromOffset(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	p.Write("hello world")
	from := uint64(6)
	a, err := p.Session.Attach(context.Background(), api.AttachOptions{From: &from})
	if err != nil {
		t.Fatal(err)
	}
	f, err := a.Recv(context.Background())
	if o, ok := f.(api.Output); err != nil || !ok || string(o.Data) != "world" {
		t.Errorf("first frame of a resumed stream: %#v, %v", f, err)
	}
}

func TestLeaseSessionEnds(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_000_000, 0))
	s, err := session.New(context.Background(), session.Config{Clock: clock,
		Spec: api.Spec{Transport: api.TransportBridge, Lease: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := s.Lease(context.Background(), api.LeaseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if in, _ := s.Status(context.Background()); in.Process.State == api.StateEnded {
		t.Fatal("a held lease session ended")
	}
	if err := l.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if in := sessiontest.WaitState(t, s, api.StateEnded); in.Process.Exit.EndedBy != api.EndedByLease {
		t.Errorf("ended by %q", in.Process.Exit.EndedBy)
	}
}

func TestRecordingUntilAndMarks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.cast")
	p := sessiontest.Start(t, session.Config{Spec: api.Spec{Record: &api.RecordingSpec{Path: path,
		Until: []api.Condition{{Text: "STOP"}}}}, Record: session.RecordConfig{AllowOutsideDir: true}}, api.FeedOptions{})
	s := p.Session
	ctx := context.Background()
	p.Write("hello\r\n")
	if err := s.MarkRecording(ctx, api.MarkRequest{Label: "here"}); err != nil {
		t.Fatal(err)
	}
	p.Write("STOP\r\n")
	var r api.Recording
	sessiontest.WaitFor(t, 10*time.Second, "the recording to end", func() bool {
		r, _ = s.Recording(ctx)
		return !r.Active
	})
	if r.Reason != api.RecordMet && (len(r.Segments) == 0 || r.Segments[0].Reason != api.RecordMet) {
		t.Errorf("recording ended %+v, want reason met", r)
	}
	if err := s.MarkRecording(ctx, api.MarkRequest{Label: "late"}); errCode(err) != api.CodeNoRecording {
		t.Errorf("mark without a recording: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "hello") || !strings.Contains(string(data), `"m", "here"`) &&
		!strings.Contains(string(data), `"m","here"`) {
		t.Errorf("cast lacks the output or the mark:\n%s", data)
	}
}
