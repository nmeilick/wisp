package session

import (
	"context"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

var timeZero time.Time

// newRecorder creates the session's recorder. Its callbacks may run on the loop (inside Feed), so they hand their
// work to the loop from a goroutine.
func (s *Session) newRecorder() *record.Recorder {
	return record.New(record.Config{
		Dir: s.cfg.Record.Dir, Base: s.cfg.Record.Base, Limits: s.limits, MaxBytes: s.cfg.Record.MaxBytes,
		Logger: s.log, Clock: recordClock{s.clock}, Policy: s.cfg.Record.Policy,
		CursorLine: func() string { return s.term.CursorLine() },
		OnSegment: func(seg api.Segment) {
			go func() {
				_ = s.do(context.Background(), func() {
					s.emit(Event{Happened: &api.Happened{ID: s.id, Kind: api.EventRecording, At: seg.Ended, Segment: &seg}})
				})
			}()
		},
		OnEnd: func(api.Recording) {
			go func() {
				_ = s.do(context.Background(), func() {
					if !s.rec.Active() {
						s.recWait = nil
					}
					s.changed(api.SectionRecording)
				})
			}()
		},
	})
}

// recordClock adapts the session's clock to the recorder's.
type recordClock struct{ c Clock }

func (r recordClock) Now() time.Time { return r.c.Now() }

func (r recordClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	r.c.AfterFunc(d, func() { ch <- r.c.Now() })
	return ch
}

func (r recordClock) AfterFunc(d time.Duration, f func()) record.Stopper { return r.c.AfterFunc(d, f) }

// Recording returns the recording state, including completed segments.
func (s *Session) Recording(ctx context.Context) (api.Recording, error) {
	var r api.Recording
	err := s.call(ctx, func() error { r = s.rec.Status(); return nil })
	return r, err
}

// StartRecording starts a file recording; one already running fails with busy. A spec path outside the recording
// directory is accepted only with RecordConfig.AllowOutsideDir, and the owning service checks the record.file action
// first.
func (s *Session) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	if err := spec.Validate(s.limits); err != nil {
		return api.Recording{}, err
	}
	var r api.Recording
	err := s.call(ctx, func() error {
		if s.state == api.StateEnded {
			return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
		}
		var err error
		r, err = s.startRecording(spec)
		return err
	})
	return r, err
}

// startRecording starts the recorder with the terminal's current picture. It runs on the loop.
func (s *Session) startRecording(spec api.RecordingSpec) (api.Recording, error) {
	cols, rows := s.term.Size()
	r, err := s.rec.Start(spec, record.StartOptions{
		Cols: cols, Rows: rows, Name: s.name, AllowOutside: s.cfg.Record.AllowOutsideDir,
		RotateEvery: s.cfg.Record.RotateEvery, Env: map[string]string{"TERM": s.cfg.Env.Term},
		Title: s.term.Info().Terminal.Title, Command: strings.Join(s.spec.Program.Argv, " "),
	})
	if err != nil {
		return r, err
	}
	if s.term.Offset() > 0 {
		if redraw, err := s.term.Redraw(0); err == nil {
			s.rec.Feed(api.Reset{Cols: cols, Rows: rows, AltScreen: s.term.AltScreen(), Offset: s.term.Offset(),
				Seq: s.term.Seq(), Redraw: len(redraw)})
			s.rec.Feed(api.Redraw{Data: redraw})
		}
	}
	s.rec.Feed(s.term.Mode())
	s.recWait, s.recUntil = nil, nil
	if len(spec.Until) > 0 {
		w, err := s.term.Wait(api.Until{Any: spec.Until})
		if err != nil {
			_, _ = s.rec.Stop(api.RecordFailed)
			return api.Recording{}, err
		}
		s.recWait, s.recUntil = w, spec.Until
	}
	s.changed(api.SectionRecording)
	return r, nil
}

// checkRecordingUntil stops the recording when one of its until conditions holds. A wait runs at most
// Limits.MaxWait, so a check that timed out starts again. It runs on the loop.
func (s *Session) checkRecordingUntil() {
	w := s.recWait
	if w == nil {
		return
	}
	if !s.rec.Active() {
		s.recWait = nil
		return
	}
	res, done := w.Check()
	if !done {
		return
	}
	s.recWait = nil
	switch res.Outcome {
	case api.OutcomeMet:
		if _, err := s.rec.Stop(api.RecordMet); err == nil {
			s.changed(api.SectionRecording)
		}
	case api.OutcomeTimeout:
		s.recWait, _ = s.term.Wait(api.Until{Any: s.recUntil})
	}
}

// MarkRecording places a labelled mark at the current output position: into the running recording and the
// timeline of every attach stream.
func (s *Session) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	return s.call(ctx, func() error {
		if !s.rec.Active() {
			return errorf(api.CodeNoRecording, "no recording runs")
		}
		s.clientMark(m.Label)
		return nil
	})
}

// RotateRecording seals the current file and continues in a new one.
func (s *Session) RotateRecording(ctx context.Context) (api.Recording, error) {
	var r api.Recording
	err := s.call(ctx, func() error {
		var err error
		r, err = s.rec.Rotate()
		return err
	})
	return r, err
}

// StopRecording ends the recording; the answer carries the reason and the final segment list.
func (s *Session) StopRecording(ctx context.Context) (api.Recording, error) {
	var r api.Recording
	err := s.call(ctx, func() error {
		var err error
		r, err = s.rec.Stop(api.RecordRequest)
		if err == nil {
			s.recWait = nil
			s.changed(api.SectionRecording)
		}
		return err
	})
	return r, err
}

// SetRecordPolicy raises the server's recording floor to p, for a session a stricter server adopted. Recordings and
// live recording streams that start later follow it; the running recording continues under it in a new segment
// (record.Recorder.SetPolicy), or stops when it cannot; and a live recording stream whose typed input it would record
// otherwise ends with an error, so its client opens it again under the new floor.
func (s *Session) SetRecordPolicy(ctx context.Context, p api.RecordPolicy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	return s.call(ctx, func() error {
		old := s.cfg.Record.Policy
		s.cfg.Record.Policy = p
		if _, err := s.rec.SetPolicy(p); err != nil {
			// It must not go on recording what the policy forbids.
			s.log.Warn("the running recording cannot follow the new recording policy; it stops", "err", err)
			_, _ = s.rec.Stop(api.RecordFailed)
		}
		for _, a := range s.attaches {
			if !a.opts.Input {
				continue
			}
			was, _ := old.Apply(a.opts.InputSpec())
			now, err := p.Apply(a.opts.InputSpec())
			if err == nil && record.SameSecrets(was, now) {
				continue
			}
			s.endAttach(a, api.End{Reason: api.EndError, Error: api.Errorf(api.CodeForbidden,
				"the server's recording policy is stricter now; open the stream again")})
		}
		s.changed(api.SectionRecording)
		return nil
	})
}
