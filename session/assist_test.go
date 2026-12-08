package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

func assistantLine(line string) api.Batch {
	return api.Batch{Assistant: true, Steps: []api.Step{{Text: line}, {Keys: []string{"enter"}}}}
}

func assistant(t *testing.T, s *session.Session) api.AssistantInfo {
	t.Helper()
	in, err := s.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return in.Attention.Assistant
}

// TestAssistantInputYields checks that assistant input waits while a person is the writer, goes on once the writer
// leaves, and fails with guard assistant while the assistants are paused; commands that end while paused are
// marked and counted.
func TestAssistantInputYields(t *testing.T) {
	s := startHelper(t, func(c *session.Config) {
		c.Spec.Policy.Assistant = api.AssistantPolicy{Quiet: api.Duration(time.Millisecond), Wait: api.Duration(time.Minute)}
		c.Spec.Program.Env = append(c.Spec.Program.Env, helperPromptEnv+"=h$ ")
	})
	ctx := context.Background()
	w, err := s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Label: "person"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.Input(ctx, assistantLine("from-assistant")); done <- err }()
	sessiontest.WaitFor(t, 10*time.Second, "the assistant to wait", func() bool {
		a := assistant(t, s)
		return a.Waiting == 1 && a.Yield == api.AssistWaitWriter
	})
	if err := w.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("assistant input after the writer left: %v", err)
	}
	waitMet(t, s, api.Condition{Text: "GOT:from-assistant"})
	// The guessed command ends with the next prompt, which can come after its output; pausing before that would
	// mark it as one that ended while paused.
	sessiontest.WaitFor(t, 10*time.Second, "the assistant's command to end", func() bool {
		cmds, err := s.Commands(ctx, api.CommandsQuery{})
		return err == nil && len(cmds) == 1 && !cmds[0].Ended.IsZero()
	})

	// Paused: assistant input waits, and commands that end meanwhile are marked and counted.
	if _, err := s.Patch(ctx, api.SessionPatch{Paused: api.Some(true)}); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_, err = s.Input(short, assistantLine("blocked"))
	cancel()
	if err == nil {
		t.Fatal("assistant input went through while paused")
	}
	typeLine(t, s, "while-paused")
	sessiontest.WaitFor(t, 10*time.Second, "a paused record", func() bool { return assistant(t, s).Unseen == 1 })
	cmds, _ := s.Commands(ctx, api.CommandsQuery{})
	if last := cmds[len(cmds)-1]; !last.Paused || last.Line != "while-paused" {
		t.Fatalf("record %+v", last)
	}
	if a := assistant(t, s); !a.Paused || a.PausedAt.IsZero() || a.Waiting != 0 {
		t.Fatalf("assistant %+v", a)
	}
}

// TestAssistantInputFailsAtOnce checks the default wait of zero: assistant input right after a person typed fails
// with guard assistant and is counted.
func TestAssistantInputFailsAtOnce(t *testing.T) {
	s := startHelper(t, func(c *session.Config) {
		c.Spec.Policy.Assistant = api.AssistantPolicy{Yield: api.YieldTyping, Quiet: api.Duration(5 * time.Minute)}
	})
	typeLine(t, s, "person")
	_, err := s.Input(context.Background(), assistantLine("assistant"))
	if e := api.AsError(err); e == nil || e.Code != api.CodeGuard || e.Guard != "assistant" {
		t.Fatalf("got %v, want guard assistant", err)
	}
	if a := assistant(t, s); a.Refused != 1 {
		t.Fatalf("assistant %+v", a)
	}
}
