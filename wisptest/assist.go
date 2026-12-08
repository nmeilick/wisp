package wisptest

import (
	"context"
	"time"

	"github.com/nmeilick/wisp/api"
)

// assistWaitLocked returns why assistant input must wait now, and until when at most when time alone ends the wait,
// as the server decides: a box over the session, a pause, hidden input, a writer (Yield writer), or a person's
// recent typing.
func (x *Session) assistWaitLocked(now time.Time) (string, time.Time) {
	p := x.info.Policy.Assistant
	switch {
	case x.boxesBusyLocked(): // the server waits for the boxes before it asks the session
		return api.AssistWaitBox, time.Time{}
	case x.info.Attention.Assistant.Paused:
		return api.AssistWaitPaused, time.Time{}
	case x.info.Terminal.HiddenInput != nil && *x.info.Terminal.HiddenInput:
		return api.AssistWaitHidden, time.Time{}
	case p.Yield == api.YieldOff:
		return "", time.Time{}
	case (p.Yield == "" || p.Yield == api.YieldWriter) && x.writer != nil:
		return api.AssistWaitWriter, time.Time{}
	}
	if until := x.human.Add(p.QuietTime()); !x.human.IsZero() && now.Before(until) {
		return api.AssistWaitTyped, until
	}
	return "", time.Time{}
}

// awaitPeople returns once assistant input need not wait, and fails with guard "assistant" when people do not
// finish within the policy's wait.
func (x *Session) awaitPeople(ctx context.Context) error {
	s := x.svc
	s.mu.Lock()
	deadline := s.now().Add(x.info.Policy.Assistant.Wait.Std())
	counted := false
	defer func() {
		if counted {
			a := &x.info.Attention.Assistant
			if a.Waiting--; a.Waiting == 0 {
				a.Yield = ""
			}
			x.changedLocked()
		}
		s.mu.Unlock()
	}()
	for {
		now := s.now()
		why, until := x.assistWaitLocked(now)
		if why == "" || x.removed {
			return nil // a removed session fails the input itself
		}
		a := &x.info.Attention.Assistant
		if !now.Before(deadline) {
			a.Refused++
			x.changedLocked()
			e := api.Errorf(api.CodeGuard, "assistant input waits for people: %s", assistWhy(why))
			e.Guard = "assistant"
			return e
		}
		if !counted || a.Yield != why {
			if !counted {
				a.Waiting++
				counted = true
			}
			a.Yield = why
			x.changedLocked()
		}
		next := deadline
		if !until.IsZero() && until.Before(next) {
			next = until
		}
		changed := x.changed
		s.mu.Unlock()
		d := next.Sub(s.now())
		if s.o.Now != nil {
			d = min(d, clockPoll) // a test's clock moves without telling the fake
		}
		t := time.NewTimer(d)
		select {
		case <-changed:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// clockPoll is how often waits on the time of a test's own clock (Options.Now) look at it again.
const clockPoll = 10 * time.Millisecond

func assistWhy(why string) string {
	switch why {
	case api.AssistWaitPaused:
		return "a person paused the session's assistants"
	case api.AssistWaitHidden:
		return "the terminal reads hidden input"
	case api.AssistWaitWriter:
		return "a person is attached as the writer"
	case api.AssistWaitTyped:
		return "a person typed moments ago"
	case api.AssistWaitBox:
		return "a box is shown over the session"
	}
	return why
}
