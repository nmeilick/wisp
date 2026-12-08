package session

import (
	"context"
	"time"

	"github.com/nmeilick/wisp/api"
)

// assistState is the pause of the session's assistants and the assistant input waiting for people. It belongs to
// the loop goroutine.
type assistState struct {
	paused     bool
	pausedAt   time.Time
	unseen     uint64
	waiting    int
	yield      string
	refused    uint64
	suggestion *api.Suggestion
	human      time.Time     // the latest input not marked as an assistant's
	wake       chan struct{} // closed at the next change that may end a wait; nil while nobody waits
}

func (s *Session) assistantInfo() api.AssistantInfo {
	a := &s.assist
	return api.AssistantInfo{Paused: a.paused, PausedAt: a.pausedAt, Unseen: a.unseen, Waiting: a.waiting,
		Yield: a.yield, Refused: a.refused, Suggestion: clonePtr(a.suggestion)}
}

// setSuggestion keeps an assistant's input proposal, stamped with the session's clock, or withdraws it. It runs on
// the loop.
func (s *Session) setSuggestion(sg api.Suggestion) {
	if sg == (api.Suggestion{}) {
		s.assist.suggestion = nil
		return
	}
	sg.At = s.clock.Now()
	s.assist.suggestion = &sg
}

// setPaused pauses or resumes the assistants. It runs on the loop.
func (s *Session) setPaused(on bool) {
	a := &s.assist
	a.paused = on
	a.pausedAt = time.Time{}
	if on {
		a.pausedAt = s.clock.Now()
	}
	s.term.SetPaused(on)
	s.dispatch(s.takeEvents())
	s.wakeAssistants()
}

// wakeAssistants wakes the assistant input that waits, to look again. It runs on the loop.
func (s *Session) wakeAssistants() {
	if s.assist.wake != nil {
		close(s.assist.wake)
		s.assist.wake = nil
	}
}

// assistWait returns why assistant input must wait now, and until when at most when time alone ends the wait. It
// runs on the loop.
func (s *Session) assistWait(now time.Time) (string, time.Time) {
	a := &s.assist
	p := s.spec.Policy.Assistant
	switch {
	case a.paused:
		return api.AssistWaitPaused, time.Time{}
	case s.sample.hidden != nil && *s.sample.hidden:
		return api.AssistWaitHidden, time.Time{}
	case p.Yield == api.YieldOff:
		return "", time.Time{}
	case (p.Yield == "" || p.Yield == api.YieldWriter) && s.writer != nil:
		return api.AssistWaitWriter, time.Time{}
	}
	if until := a.human.Add(p.QuietTime()); !a.human.IsZero() && now.Before(until) {
		return api.AssistWaitTyped, until
	}
	return "", time.Time{}
}

// lockAssistant takes the write lock for assistant input once people let it: it waits while assistWait gives a
// reason, at most the policy's wait, and fails with guard "assistant" after that.
func (s *Session) lockAssistant(ctx context.Context) error {
	var deadline time.Time
	var tr transport
	if err := s.call(ctx, func() error {
		deadline = s.clock.Now().Add(s.spec.Policy.Assistant.Wait.Std())
		tr = s.tr
		return nil
	}); err != nil {
		return err
	}
	s.refreshSample(ctx, tr)
	for {
		if err := s.awaitPeople(ctx, deadline); err != nil {
			return err
		}
		if err := s.lockInput(ctx); err != nil {
			return err
		}
		// People may have come back between the wait and the lock; the lock keeps them out from here on.
		var tr transport
		err := s.call(ctx, func() error { tr = s.tr; return nil })
		var why string
		if err == nil {
			s.refreshSample(ctx, tr)
			err = s.call(ctx, func() error { why, _ = s.assistWait(s.clock.Now()); return nil })
		}
		if err == nil && why == "" {
			return nil
		}
		s.unlockInput()
		if err != nil {
			return err
		}
	}
}

// awaitPeople returns once assistant input need not wait, and fails with guard "assistant" at the deadline.
func (s *Session) awaitPeople(ctx context.Context, deadline time.Time) error {
	counted := false
	defer func() {
		if counted {
			_ = s.do(context.Background(), func() {
				s.assist.waiting--
				if s.assist.waiting == 0 {
					s.assist.yield = ""
				}
				s.changed(api.SectionAttention)
			})
		}
	}()
	for {
		var why string
		var until time.Time
		var wake chan struct{}
		err := s.call(ctx, func() error {
			now := s.clock.Now()
			if why, until = s.assistWait(now); why == "" {
				return nil
			}
			if !now.Before(deadline) {
				s.assist.refused++
				s.changed(api.SectionAttention)
				return guardError("assistant", "assistant input waits for people: %s", assistWhy(why))
			}
			if !counted || s.assist.yield != why {
				if !counted {
					s.assist.waiting++
					counted = true
				}
				s.assist.yield = why
				s.changed(api.SectionAttention)
			}
			if s.assist.wake == nil {
				s.assist.wake = make(chan struct{})
			}
			wake = s.assist.wake
			return nil
		})
		if err != nil || why == "" {
			return err
		}
		next := deadline
		if !until.IsZero() && until.Before(next) {
			next = until
		}
		ch := make(chan struct{})
		t := s.clock.AfterFunc(next.Sub(s.clock.Now()), func() { close(ch) })
		select {
		case <-wake:
		case <-ch:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-s.loopDone:
			t.Stop()
			return s.errGone()
		}
		t.Stop()
	}
}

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
	}
	return why
}
