package session

import (
	"context"
	"fmt"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/pty"
	"github.com/nmeilick/wisp/vt"
)

// lockInput takes the session's write lock, which a batch holds for all its steps.
func (s *Session) lockInput(ctx context.Context) error {
	select {
	case s.inputSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.loopDone:
		return s.errGone()
	}
}

func (s *Session) unlockInput() { <-s.inputSem }

// refreshSample samples the PTY now, so guards see the terminal as it is.
func (s *Session) refreshSample(ctx context.Context, tr transport) {
	if tr == nil {
		return
	}
	if p, ok := tr.sample(); ok {
		_ = s.do(ctx, func() { s.applySample(p) })
	}
}

// Input runs one atomic batch and returns once its last byte was written. Guards are checked before the first byte;
// hidden_input and foreground_pgid are checked again right before each write.
func (s *Session) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	if err := b.Validate(s.limits); err != nil {
		return api.InputResult{}, err
	}
	lock := s.lockInput
	if b.Assistant {
		lock = s.lockAssistant
	}
	if err := lock(ctx); err != nil {
		return api.InputResult{}, err
	}
	defer s.unlockInput()
	var tr transport
	if err := s.call(ctx, func() error { tr = s.tr; return nil }); err != nil {
		return api.InputResult{}, err
	}
	s.refreshSample(ctx, tr)
	req := b.Require
	var res api.InputResult
	err := s.call(ctx, func() error {
		if err := s.checkInput(); err != nil {
			return err
		}
		if err := s.checkGuards(req); err != nil {
			return err
		}
		res.InputSeq = s.recordInput(b.Label, b.Assistant)
		return nil
	})
	if err != nil {
		return api.InputResult{}, err
	}
	guard := pty.Guard{Foreground: req.ForegroundPgid, EchoOff: req.HiddenInput != nil && *req.HiddenInput}
	perWrite := req.HiddenInput != nil || req.ForegroundPgid != 0
	done := 0
	for i, st := range b.Steps {
		if st.Sleep > 0 {
			if err := s.sleep(ctx, st.Sleep.Std()); err != nil {
				return api.InputResult{}, err
			}
			done++
			continue
		}
		if perWrite {
			s.refreshSample(ctx, tr)
		}
		var data []byte
		err := s.call(ctx, func() error {
			if err := s.checkInput(); err != nil {
				return err
			}
			if perWrite {
				if err := s.checkLiveGuards(req); err != nil {
					return err
				}
			}
			var err error
			data, err = s.encodeStep(st, fmt.Sprintf("steps[%d]", i))
			if err == nil && !st.Secret {
				s.typed(data)
			}
			return err
		})
		if err != nil {
			return api.InputResult{}, withDone(ctx, err, done)
		}
		if len(data) > 0 {
			if err := tr.write(ctx, data, guard); err != nil {
				return api.InputResult{}, withDone(ctx, err, done)
			}
			_ = s.do(context.Background(), func() { s.broadcastInput(data, st.Secret) })
			tr.kick()
		}
		done++
		if err := ctx.Err(); err != nil && done < len(b.Steps) {
			return api.InputResult{}, err
		}
	}
	err = s.call(ctx, func() error { res.Seq = s.term.Seq(); return nil })
	return res, err
}

// withDone sets the count of completed steps on a batch's error.
func withDone(ctx context.Context, err error, done int) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	e := *api.AsError(err)
	e.Done = done
	return &e
}

// checkInput reports why the session takes no input now.
func (s *Session) checkInput() error {
	switch {
	case !s.running():
		return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
	case s.spec.ReadOnly:
		return errorf(api.CodeRefused, "the bridge is read-only")
	}
	return nil
}

// typed hands bytes about to be written to the terminal, which guesses command records from them. It runs on the
// loop before the write, so the program's answer can never reach the terminal before the Enter that caused it.
func (s *Session) typed(p []byte) {
	if len(p) > 0 {
		s.term.Typed(p)
		s.dispatch(s.takeEvents())
	}
}

// recordInput numbers an input about to be written, sent by the client labeled by; input not marked as an
// assistant's is a person's. It runs on the loop.
func (s *Session) recordInput(by string, assistant bool) uint64 {
	if !assistant {
		s.assist.human = s.clock.Now()
	}
	n := s.term.Input(by, assistant)
	s.inputAtSeq = s.term.Seq()
	s.dispatch(s.takeEvents())
	return n
}

// checkGuards checks a batch's guards before its first byte. It runs on the loop.
func (s *Session) checkGuards(req api.Require) error {
	if req.Prompt != 0 {
		info := s.term.Info()
		why := ""
		switch {
		case info.Shell.State != api.ShellPrompt:
			why = "the shell does not wait at its prompt"
		case info.Shell.PromptSeq != req.Prompt:
			why = "the prompt is not the one with that prompt_seq"
		case s.term.InputSeq() != s.promptInput:
			why = "something was typed since the prompt appeared"
		case info.Terminal.AltScreen:
			why = "the session is not on its normal screen"
		case !info.Terminal.Modes.BracketedPaste:
			why = "the program has bracketed paste off"
		case s.sample.hidden != nil && *s.sample.hidden:
			why = "the session reads hidden input, as a password prompt does"
		}
		if why != "" {
			return guardError("prompt", "%s", why)
		}
	}
	if req.Unattended && s.writer != nil {
		return guardError("unattended", "a writer is attached")
	}
	if req.InputSeq != nil && s.term.InputSeq() != *req.InputSeq {
		e := errorf(api.CodeStale, "the latest input is %d, not %d", s.term.InputSeq(), *req.InputSeq)
		e.Guard = "input_seq"
		return e
	}
	if req.Hit != 0 {
		if latest := s.term.Info().Attention.Hit; latest != req.Hit {
			return guardError("hit", "the latest alert hit is %d, not %d", latest, req.Hit)
		}
	}
	if req.ReplyTo != 0 {
		var hit *api.AlertHit
		for _, h := range s.term.Hits(req.ReplyTo - 1) {
			if h.N == req.ReplyTo {
				hit = &h
				break
			}
		}
		switch {
		case hit == nil:
			return guardError("reply_to", "the hit log no longer holds hit %d", req.ReplyTo)
		case s.term.InputSeq() != 0 && s.inputAtSeq >= hit.Seq:
			return guardError("reply_to", "input happened since hit %d", req.ReplyTo)
		}
	}
	if req.AltScreen != nil && s.term.AltScreen() != *req.AltScreen {
		return guardError("alt_screen", "the alternate screen is %s", showing(s.term.AltScreen()))
	}
	return s.checkLiveGuards(req)
}

// checkLiveGuards checks the guards that hold only at the moment of a write: hidden input and the foreground process
// group. A PTY checks them once more right before the bytes go out.
func (s *Session) checkLiveGuards(req api.Require) error {
	if req.HiddenInput != nil {
		h := s.sample.hidden
		if h == nil {
			return errorf(api.CodeUnsupported, "this platform cannot tell whether input is hidden")
		}
		if *h != *req.HiddenInput {
			if *h {
				return guardError("hidden_input", "the terminal reads hidden input")
			}
			return guardError("hidden_input", "the terminal echoes input")
		}
	}
	if req.ForegroundPgid != 0 {
		if !s.sample.ok || s.sample.foreground == 0 {
			return errorf(api.CodeUnsupported, "this platform cannot tell the foreground process group")
		}
		if s.sample.foreground != req.ForegroundPgid {
			return guardError("foreground_pgid", "the foreground process group is %d, not %d", s.sample.foreground,
				req.ForegroundPgid)
		}
	}
	return nil
}

func showing(on bool) string {
	if on {
		return "showing"
	}
	return "not showing"
}

// encodeStep returns the bytes a step writes for the terminal's modes now; nil for an event the program does not
// ask for. It runs on the loop.
func (s *Session) encodeStep(st api.Step, field string) ([]byte, error) {
	eng := s.term.Engine()
	if eng == nil {
		return nil, errorf(api.CodeInternal, "the terminal is not available")
	}
	modes := s.term.Mode().Modes
	switch {
	case st.Text != "":
		return []byte(st.Text), nil
	case st.Paste != "":
		return pasteBytes(st.Paste, modes.BracketedPaste), nil
	case len(st.Keys) > 0:
		return encodeKeys(eng, st.Keys, field)
	case st.Mouse != nil:
		if modes.Mouse == "" {
			return nil, nil
		}
		cols, rows := s.term.Size()
		return encodeMouse(eng, *st.Mouse, cols, rows, field)
	case st.Focus != "":
		if !modes.FocusEvents {
			return nil, nil
		}
		ev := vt.FocusGained
		if st.Focus == api.FocusOut {
			ev = vt.FocusLost
		}
		return eng.EncodeFocus(ev)
	}
	return nil, nil
}

// sleep pauses a batch on the session's clock.
func (s *Session) sleep(ctx context.Context, d time.Duration) error {
	ch := make(chan struct{})
	t := s.clock.AfterFunc(d, func() { close(ch) })
	defer t.Stop()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.loopDone:
		return s.errGone()
	}
}

// writerInput writes an attached writer's keystrokes under the write lock.
func (s *Session) writerInput(ctx context.Context, a *attachment, p []byte) error {
	if err := s.lockInput(ctx); err != nil {
		return err
	}
	defer s.unlockInput()
	var tr transport
	err := s.call(ctx, func() error {
		if s.writer != a {
			return errorf(api.CodeForbidden, "only the writer types")
		}
		if err := s.checkInput(); err != nil {
			return err
		}
		s.recordInput(a.label, false)
		tr = s.tr
		return nil
	})
	if err != nil {
		return err
	}
	// Whether keystrokes reach input-only viewers depends on hidden input as it is now.
	s.refreshSample(ctx, tr)
	_ = s.do(ctx, func() { s.typed(p) })
	if err := tr.write(ctx, p, pty.Guard{}); err != nil {
		return err
	}
	_ = s.do(context.Background(), func() { s.broadcastInput(p, false) })
	tr.kick()
	return nil
}
