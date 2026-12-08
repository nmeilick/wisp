package session_test

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

func TestInputBatchAndWait(t *testing.T) {
	s := startHelper(t, nil)
	ctx := context.Background()
	res, err := s.Input(ctx, api.Batch{Steps: []api.Step{
		{Text: "one"}, {Keys: []string{"space"}}, {Paste: "two"}, {Sleep: api.Duration(time.Millisecond)},
		{Keys: []string{"enter"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.InputSeq != 1 {
		t.Errorf("input_seq %d, want 1", res.InputSeq)
	}
	waitMet(t, s, api.Condition{Text: "GOT:one two", AfterInput: api.InputRef{Seq: res.InputSeq}})

	// A batch chained with input_seq fails with stale once other input came in between.
	typeLine(t, s, "other")
	stale := res.InputSeq
	_, err = s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}, Require: api.Require{InputSeq: &stale}})
	if errCode(err) != api.CodeStale || api.AsError(err).Guard != "input_seq" {
		t.Errorf("chained batch: got %v, want stale input_seq", err)
	}

	// A wait that cannot hold ends with the program.
	typeLine(t, s, "exit 3")
	w, err := s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "never shown"}}, Timeout: api.Duration(10 * time.Second)})
	if err != nil || w.Outcome != api.OutcomeEnded {
		t.Fatalf("wait after exit: %+v, %v", w, err)
	}
	in := sessiontest.WaitState(t, s, api.StateEnded)
	if e := in.Process.Exit; e == nil || e.Code == nil || *e.Code != 3 || e.EndedBy != "" {
		t.Errorf("exit %+v, want code 3", e)
	}
	if _, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}}); errCode(err) != api.CodeEnded {
		t.Errorf("input after the end: %v, want ended", err)
	}
}

func TestWaitTimeoutIsAResult(t *testing.T) {
	s := startHelper(t, nil)
	res, err := s.Wait(context.Background(), api.Until{Any: []api.Condition{{Text: "never"}},
		Timeout: api.Duration(20 * time.Millisecond)})
	if err != nil || res.Outcome != api.OutcomeTimeout {
		t.Fatalf("got %+v, %v; want outcome timeout", res, err)
	}
}

func TestHiddenInputGuardAndModeFrames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ConPTY cannot tell hidden input")
	}
	s := startHelper(t, nil)
	ctx := context.Background()
	a, err := s.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	_, err = s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "secret"}}, Require: api.Require{HiddenInput: &yes}})
	if errCode(err) != api.CodeGuard || api.AsError(err).Guard != "hidden_input" {
		t.Fatalf("guarded input with echo on: %v, want guard hidden_input", err)
	}
	typeLine(t, s, "noecho")
	waitMet(t, s, api.Condition{HiddenInput: true})

	// The attach stream reports the change as a mode frame, in order with the output.
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		f, err := a.Recv(deadline)
		if err != nil {
			t.Fatalf("no mode frame with hidden input: %v", err)
		}
		if m, ok := f.(api.Mode); ok && m.HiddenInput != nil && *m.HiddenInput && m.TTY != nil && !m.TTY.Echo {
			break
		}
	}
	res, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "pw"}, {Keys: []string{"enter"}}},
		Require: api.Require{HiddenInput: &yes}})
	if err != nil {
		t.Fatalf("guarded input with echo off: %v", err)
	}
	waitMet(t, s, api.Condition{Text: "GOT:pw", AfterInput: api.InputRef{Seq: res.InputSeq}})
}

func TestStopRespawnKeepsID(t *testing.T) {
	s := startHelper(t, func(c *session.Config) { c.Number = 7 })
	ctx := context.Background()
	before, _ := s.Status(ctx)
	if err := s.Stop(ctx, api.StopOptions{Grace: api.Duration(time.Second)}); err != nil {
		t.Fatal(err)
	}
	in, _ := s.Status(ctx)
	if in.Process.State != api.StateEnded || in.Process.Exit.EndedBy != api.EndedByStop {
		t.Fatalf("after stop: %+v", in.Process)
	}
	if _, err := s.Respawn(ctx, api.RespawnOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Respawn(ctx, api.RespawnOptions{}); errCode(err) != api.CodeRunning {
		t.Errorf("respawn while running: %v, want running", err)
	}
	// The new program answers; its first screen may repeat the old one's text exactly (ConPTY redraws).
	res := typeLine(t, s, "again")
	waitMet(t, s, api.Condition{Text: "GOT:again", AfterInput: api.InputRef{Seq: res.InputSeq}})
	after, _ := s.Status(ctx)
	if after.ID != before.ID || after.Number != 7 || after.Process.PID == before.Process.PID ||
		after.Process.State != api.StateRunning {
		t.Errorf("respawned session: id %s number %d pid %d state %s; before id %s pid %d", after.ID, after.Number,
			after.Process.PID, after.Process.State, before.ID, before.Process.PID)
	}
	if err := s.Remove(ctx, api.RemoveOptions{}); errCode(err) != api.CodeRunning {
		t.Errorf("remove while running: %v, want running", err)
	}
	if err := s.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(ctx); errCode(err) != api.CodeNoSession {
		t.Errorf("status after remove: %v, want no_session", err)
	}
}

func TestEnvironment(t *testing.T) {
	s := startHelper(t, func(c *session.Config) {
		c.ID = "_saaaaaaaaaaaaaaaa"
		c.Spec.Program.Env = append(c.Spec.Program.Env, "WISP_TOKEN=secret", "MINE=1")
	})
	typeLine(t, s, "env WISP_SESSION")
	waitMet(t, s, api.Condition{Text: "ENV WISP_SESSION=_saaaaaaaaaaaaaaaa|true"})
	typeLine(t, s, "env WISP_TOKEN")
	waitMet(t, s, api.Condition{Text: "ENV WISP_TOKEN=|false"})
	typeLine(t, s, "env MINE")
	waitMet(t, s, api.Condition{Text: "ENV MINE=1|true"})
}

func TestIdleLimitWithClock(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_000_000, 0))
	month := api.Duration(31 * 24 * time.Hour)
	s := startHelper(t, func(c *session.Config) { c.Clock = clock; c.Spec.Limits.Idle = month })
	ctx := context.Background()
	a, err := s.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(month.Std() * 2)
	if in, _ := s.Status(ctx); in.Process.State != api.StateRunning {
		t.Fatalf("a session with a viewer went idle")
	}
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	in, _ := s.Status(ctx)
	if want := clock.Now().Add(month.Std()); !in.Policy.Expires.Equal(want) {
		t.Errorf("expires %v, want %v", in.Policy.Expires, want)
	}
	clock.Advance(month.Std())
	in = sessiontest.WaitState(t, s, api.StateEnded)
	if in.Process.Exit.EndedBy != api.EndedByIdle {
		t.Errorf("ended by %q, want idle", in.Process.Exit.EndedBy)
	}
}

// TestColorQueriesGetAnswers checks that the program's color queries (OSC 10, 11, 12, and 4) get answers through a
// real PTY: the server's dark defaults first, then the colors of the terminal a writer brought, while the session
// object still reports no colors the program did not set.
func TestColorQueriesGetAnswers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ConPTY answers the color queries a program sends before they reach the session")
	}
	s := startHelper(t, nil)
	typeLine(t, s, "noecho") // so the answer does not come back as output
	waitMet(t, s, api.Condition{Text: "ECHO OFF"})
	ask := func(code, want string) {
		t.Helper()
		typeLine(t, s, "ask "+code)
		waitMet(t, s, api.Condition{Text: `REPLY "\x1b]` + code + ";" + want + `\x1b\\"`, AfterInput: api.LatestInput()})
	}
	ask("10", "rgb:dcdc/d7d7/baba")
	ask("11", "rgb:1f1f/1f1f/2828")
	ask("12", "rgb:dcdc/d7d7/baba")
	ask("4;1", "rgb:cccc/6666/6666")

	ctx := context.Background()
	light := &api.Colors{Fg: api.RGB(0x10, 0x20, 0x30), Bg: api.RGB(0xf0, 0xf0, 0xe0)}
	a, err := s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Colors: light})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	ask("11", "rgb:f0f0/f0f0/e0e0")
	ask("10", "rgb:1010/2020/3030")
	in, err := s.Status(ctx)
	if err != nil || in.Terminal.Colors != nil {
		t.Fatalf("the session object reports colors the program did not set: %+v, %v", in.Terminal.Colors, err)
	}
}

func TestAttachRoles(t *testing.T) {
	s := startHelper(t, nil)
	ctx := context.Background()
	first, err := s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Label: "first", Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	if f := recvType[api.Reset](t, first); f.Cols != 100 || f.Rows != 30 {
		t.Errorf("first reset %dx%d, want the writer's size 100x30", f.Cols, f.Rows)
	}
	if _, err := s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter}); errCode(err) != api.CodeBusy {
		t.Fatalf("second writer: %v, want busy", err)
	}
	viewer, err := s.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if viewer.Ready().Session == nil || viewer.Ready().Session.Clients.Writer == nil {
		t.Errorf("ready frame lacks the session's writer")
	}
	w, err := viewer.Acquire(ctx, api.AcquireOptions{Force: true, Label: "second"})
	if err != nil || w.Change != api.WriterAcquired {
		t.Fatalf("force acquire: %+v, %v", w, err)
	}
	taken := recvType[api.Writer](t, first)
	if taken.Change != api.WriterTaken || taken.Writer == nil || taken.Writer.Label != "second" {
		t.Errorf("displaced writer got %+v", taken)
	}
	// The displaced writer can no longer type; its error comes back as an error frame.
	if err := first.Send(ctx, api.Input{Data: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if e := recvType[api.ErrorFrame](t, first); e.Error.Code != api.CodeForbidden {
		t.Errorf("input from a viewer: %v", e.Error)
	}
	if err := viewer.Send(ctx, api.Input{Data: []byte("typed\r")}); err != nil {
		t.Fatal(err)
	}
	waitMet(t, s, api.Condition{Text: "GOT:typed"})
	// Releasing restores the size from before the first writer resized.
	if err := viewer.Release(ctx); err != nil {
		t.Fatal(err)
	}
	scr, _ := s.Screen(ctx, api.ViewSpec{})
	if scr.Cols != 80 || scr.Rows != 24 {
		t.Errorf("size after release %dx%d, want 80x24", scr.Cols, scr.Rows)
	}
	clients, _ := s.Clients(ctx)
	if len(clients) != 2 {
		t.Errorf("clients %+v, want 2", clients)
	}
	if err := s.Detach(ctx, first.Ready().Client); err != nil {
		t.Fatal(err)
	}
	if e := recvType[api.End](t, first); e.Reason != api.EndDetached {
		t.Errorf("detached stream ended with %q", e.Reason)
	}
}

// recvType reads frames until one of type T arrives.
func recvType[T api.Frame](t *testing.T, s interface {
	Recv(context.Context) (api.Frame, error)
}) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var seen []string
	for {
		f, err := s.Recv(ctx)
		if err != nil {
			var zero T
			t.Fatalf("waiting for a %s frame: %v (saw %s)", zero.FrameType(), err, strings.Join(seen, ", "))
		}
		if v, ok := f.(T); ok {
			return v
		}
		seen = append(seen, f.FrameType())
	}
}

// TestGuessedCommandFromInput checks that typed input reaches the terminal's guessing: a program that prints a
// prompt but no shell marks gets guessed command records.
func TestGuessedCommandFromInput(t *testing.T) {
	s := startHelper(t, func(c *session.Config) {
		c.Spec.Program.Env = append(c.Spec.Program.Env, helperPromptEnv+"=h$ ")
	})
	waitMet(t, s, api.Condition{Text: "h$"})
	typeLine(t, s, "hello")
	var got []api.Command
	sessiontest.WaitFor(t, 10*time.Second, "a command record", func() bool {
		got, _ = s.Commands(context.Background(), api.CommandsQuery{})
		return len(got) > 0
	})
	if c := got[0]; !c.Guessed || c.Line != "hello" || c.Head != "GOT:hello" {
		t.Fatalf("record %+v", c)
	}
}

func TestLiveInputFollowsTheRecordingPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ConPTY cannot tell hidden input")
	}
	public, private, err := record.NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	s := startHelper(t, func(c *session.Config) { c.Record.Policy = api.RecordPolicy{SealKey: public} })
	ctx := context.Background()
	if _, err := s.Attach(ctx, api.AttachOptions{Input: true, Passwords: true}); errCode(err) != api.CodeForbidden {
		t.Fatalf("passwords under a seal policy: %v, want forbidden", err)
	}
	typed, err := s.Attach(ctx, api.AttachOptions{Input: true, Frames: []string{api.TypeTyped}})
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.Attach(ctx, api.AttachOptions{Input: true})
	if err != nil {
		t.Fatal(err)
	}
	typeLine(t, s, "noecho")
	waitMet(t, s, api.Condition{HiddenInput: true})
	res := typeLine(t, s, "hunter2")
	waitMet(t, s, api.Condition{Text: "GOT:hunter2", AfterInput: api.InputRef{Seq: res.InputSeq}})
	l := recvType[api.TypedLine](t, typed)
	u, _ := record.NewUnsealer(private)
	if plain, err := u.Open(l.Sealed); err != nil || string(plain) != "hunter2\r" || l.Data != nil || l.Mark != api.MarkSecret {
		t.Fatalf("typed line %+v: %q, %v", l, plain, err)
	}
	// A client without typed frames never gets the secret: the next input it sees is a line typed with echo on.
	typeLine(t, s, "echo")
	waitMet(t, s, api.Condition{Text: "ECHO ON"})
	typeLine(t, s, "after")
	for {
		in := recvType[api.Input](t, old)
		if strings.Contains(string(in.Data), "hunter") {
			t.Fatalf("the secret reached a stream without typed frames: %q", in.Data)
		}
		if strings.Contains(string(in.Data), "after") {
			break
		}
	}
}
