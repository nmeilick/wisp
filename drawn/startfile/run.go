package startfile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Pauses of a run.
const (
	// readyQuiet and readyWait: a block's first input waits until the program's output paused readyQuiet, at most
	// readyWait, so it lands where the program reads.
	readyQuiet = 300 * time.Millisecond
	readyWait  = 5 * time.Second
	// pauseQuiet and pauseWait: an input without a check after it waits until the screen changed below the input's
	// line and stayed still pauseQuiet, at most pauseWait, and goes on either way.
	pauseQuiet = 300 * time.Millisecond
	pauseWait  = 2 * time.Second
	// maxConditions is how many conditions a run puts into one wait, within the default limit.
	maxConditions = 64
)

// RunOptions configure a run.
type RunOptions struct {
	// Shell is the program of a block without a command.
	Shell []string
	// Dir is the directory of a block without dir; Cols and Rows the size of one without size (such as the
	// terminal's).
	Dir        string
	Cols, Rows int
	// Env and InheritEnv are the program's environment.
	Env        []string
	InheritEnv bool
	// Group and Member start the session as a group member instead of a session named by the id.
	Group, Member string
	// Unattended types only while no writer is attached, as a group member's steps do.
	Unattended bool
	// IfExists is the policy for a running session of the same name.
	IfExists api.IfExists
	// Session runs the steps in this session instead of starting one.
	Session wisp.Session
	// Secret returns the value of a secret step: the variable name's value, or, for an empty name, a password
	// asked of the person without echo.
	Secret func(ctx context.Context, name string) (string, error)
	// Ask returns an answer asked of the person, for ask steps.
	Ask func(ctx context.Context) (string, error)
	// Logger receives the steps as they run; nil discards them.
	Logger *slog.Logger
}

// StepError says which step of a run failed and why, with what the session showed.
type StepError struct {
	Step   int
	Origin Origin
	// Outcome is the wait's outcome (failed, timeout, ended, gone), or "status" for an exit status that did not
	// match, or "input" for an input that could not be typed.
	Outcome string
	// Screen is the session's screen when the step failed.
	Screen string
	Err    error
}

func (e *StepError) Error() string {
	what := e.Outcome
	switch e.Outcome {
	case "failed":
		what = "a failure text appeared"
	case "timeout":
		what = "the text did not appear in time"
	case "ended":
		what = "the session ended"
	}
	msg := fmt.Sprintf("line %d (%s %s): %s", e.Origin.Line, e.Origin.Keyword, e.Origin.Value, what)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *StepError) Unwrap() error { return e.Err }

// Run starts the plan's session (unless RunOptions.Session is set) and runs its steps: each input types and each
// check waits, with the failure texts failing it and the questions of when lines answered once per input. It returns
// the session, also when a step failed, together with a *StepError.
func Run(ctx context.Context, svc wisp.Service, p *Plan, o RunOptions) (wisp.Session, error) {
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	sess := o.Session
	if sess == nil {
		spec := api.Spec{Name: p.ID, IfExists: o.IfExists, Cols: o.Cols, Rows: o.Rows,
			Program: api.Program{Argv: p.Command, Dir: p.Dir, Env: o.Env, InheritEnv: o.InheritEnv}}
		if len(spec.Program.Argv) == 0 {
			spec.Program.Argv = o.Shell
		}
		if spec.Program.Dir == "" {
			spec.Program.Dir = o.Dir
		}
		if p.Cols > 0 {
			spec.Cols, spec.Rows = p.Cols, p.Rows
		}
		if o.Group != "" {
			spec.Name, spec.Group, spec.Member = "", o.Group, o.Member
		}
		var err error
		if sess, err = svc.Start(ctx, spec); err != nil {
			return nil, err
		}
	}
	r := &runner{sess: sess, p: p, o: o, log: log.With("id", p.ID), answered: map[int]bool{}}
	return sess, r.run(ctx)
}

type runner struct {
	sess     wisp.Session
	p        *Plan
	o        RunOptions
	log      *slog.Logger
	inputSeq uint64
	typedAny bool
	answered map[int]bool // whens answered since the latest input, by origin
	// seen is the session's latest input_seq as the run last saw it (a wait's answer or its own input): a password,
	// and the first input into a session that ran before, is typed only if nothing was typed since.
	seen   uint64
	seenOK bool
}

// see notes the input_seq a wait saw.
func (r *runner) see(res api.WaitResult) { r.seen, r.seenOK = res.InputSeq, true }

func (r *runner) run(ctx context.Context) error {
	for i, s := range r.p.Steps {
		r.log.Debug("step", "line", r.p.Origins[s.Origin].Line, "kind", s.Kind)
		var err error
		if s.Kind.Input() {
			err = r.input(ctx, i, s)
		} else {
			err = r.check(ctx, i, s)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) fail(ctx context.Context, i int, outcome string, err error) error {
	e := &StepError{Step: i, Origin: r.p.Origins[r.p.Steps[i].Origin], Outcome: outcome, Err: err}
	if scr, serr := r.sess.Screen(ctx, api.ViewSpec{}); serr == nil {
		e.Screen = scr.Text
	}
	return e
}

func (r *runner) input(ctx context.Context, i int, s Step) error {
	if !r.typedAny {
		// The first input waits until the program takes input.
		res, err := r.sess.Wait(ctx, api.Until{Any: []api.Condition{{Idle: api.Duration(readyQuiet)}},
			Timeout: api.Duration(readyWait)})
		if err != nil {
			return r.fail(ctx, i, "input", err)
		}
		// A check before kept what it saw: input that came in since must make the guard refuse, not move it.
		if !r.seenOK {
			r.see(res)
		}
	}
	if err := r.typeStep(ctx, s.Kind, s.Text, s.Keys); err != nil {
		return r.fail(ctx, i, "input", err)
	}
	r.answered = map[int]bool{}
	if i+1 < len(r.p.Steps) && r.p.Steps[i+1].Check() {
		return nil
	}
	// No check follows: pause until the screen changed below the input's line and stayed still, answering the
	// questions right after the input meanwhile.
	deadline := time.Now().Add(pauseWait)
	for {
		u := api.Until{Any: []api.Condition{{Settled: api.Duration(pauseQuiet), PastInputLine: true,
			AfterInput: api.InputRef{Seq: r.inputSeq}}}, Timeout: api.Duration(max(time.Until(deadline), time.Millisecond))}
		conds, idx := r.whenConds(s.Whens)
		u.Any = append(u.Any, conds...)
		res, err := r.sess.Wait(ctx, u)
		if err != nil {
			return r.fail(ctx, i, "input", err)
		}
		r.see(res)
		if res.Outcome == api.OutcomeMet && *res.Met >= 1 {
			if err := r.answer(ctx, s.Whens, idx[*res.Met-1]); err != nil {
				return r.fail(ctx, i, "input", err)
			}
			continue
		}
		return nil
	}
}

// typeStep types one input.
func (r *runner) typeStep(ctx context.Context, kind StepKind, text string, keys []api.Step) error {
	var steps []api.Step
	switch kind {
	case StepSend:
		steps = []api.Step{{Text: text}, {Keys: []string{"enter"}}}
	case StepType:
		steps = []api.Step{{Text: text}}
	case StepPaste:
		steps = []api.Step{{Paste: text}}
	case StepKeys:
		steps = keys
	case StepSecret, StepAsk:
		var v string
		var err error
		switch {
		case kind == StepAsk && r.o.Ask != nil:
			v, err = r.o.Ask(ctx)
		case kind == StepSecret && r.o.Secret != nil:
			v, err = r.o.Secret(ctx, text)
		default:
			return errors.New("nothing can ask for the answer")
		}
		if err != nil {
			return err
		}
		if strings.ContainsAny(v, "\r\n") {
			return errors.New("the answer holds a line break")
		}
		steps = []api.Step{{Text: v, Secret: kind == StepSecret}, {Keys: []string{"enter"}}}
		if v == "" {
			steps = steps[1:]
		}
	}
	req := api.Require{Unattended: r.o.Unattended}
	switch {
	case kind == StepSecret && r.typedAny:
		// A password goes only where nothing was typed since the run's own last input.
		seq := r.inputSeq
		req.InputSeq = &seq
	case (kind == StepSecret || r.o.Session != nil) && !r.typedAny && r.seenOK:
		// Before the run typed anything, the first input (a password, or anything into a session that ran before)
		// goes only where nothing was typed since the run last looked at the session.
		seq := r.seen
		req.InputSeq = &seq
	}
	if kind == StepSecret {
		// Where the platform can tell, a password also needs the terminal to read without echo.
		if info, err := r.sess.Status(ctx); err == nil && info.Terminal != nil && info.Terminal.HiddenInput != nil {
			hidden := true
			req.HiddenInput = &hidden
		}
	}
	res, err := r.sess.Input(ctx, api.Batch{Steps: steps, Require: req})
	if err != nil {
		return err
	}
	r.inputSeq, r.typedAny = res.InputSeq, true
	r.seen, r.seenOK = res.InputSeq, true
	return nil
}

// whenConds returns the conditions of the questions not answered yet, and the index in whens of each.
func (r *runner) whenConds(whens []When) ([]api.Condition, []int) {
	var out []api.Condition
	var idx []int
	for i, w := range whens {
		if r.answered[w.Origin] {
			continue
		}
		c := patternCond(w.Pattern)
		if r.inputSeq > 0 {
			c.AfterInput = api.InputRef{Seq: r.inputSeq}
		}
		out = append(out, c)
		idx = append(idx, i)
	}
	return out, idx
}

func (r *runner) answer(ctx context.Context, whens []When, i int) error {
	w := whens[i]
	r.answered[w.Origin] = true
	answered := r.answered
	err := r.typeStep(ctx, w.Answer, w.AnswerText, w.AnswerKeys)
	// The answer is no new input for the questions of the same check.
	r.answered = answered
	return err
}

func patternCond(p Pattern) api.Condition {
	c := api.Condition{ICase: p.ICase}
	if p.Regex {
		c.Regex = p.Text
	} else {
		c.Text = p.Text
	}
	return c
}

func (r *runner) check(ctx context.Context, i int, s Step) error {
	deadline := time.Now().Add(s.Timeout)
	for {
		var since api.InputRef
		if s.AfterInput && r.inputSeq > 0 {
			since = api.InputRef{Seq: r.inputSeq}
		}
		text := func(p Pattern) api.Condition {
			c := patternCond(p)
			c.AfterInput = since
			if !since.IsZero() && !p.Regex && partOf(s.Typed, p.Text) {
				c.Typed = s.Typed
			}
			return c
		}
		var want []api.Condition
		switch s.Kind {
		case StepExpect:
			for _, a := range s.Alts {
				want = append(want, text(a))
			}
		case StepGone:
			c := patternCond(s.Alts[0])
			c.Gone = true
			want = append(want, c)
		case StepSettle:
			want = append(want, api.Condition{Settled: api.Duration(s.Settle), AfterInput: since})
		case StepEnded:
			want = append(want, api.Condition{Ended: true})
		}
		// Failures come first, so a failure text that shows with the expected one fails the check; then the
		// questions, then what the check waits for.
		conds, idx := r.whenConds(s.Whens)
		fails := s.Fails
		if room := maxConditions - len(want) - len(conds); len(fails) > room {
			r.log.Warn("a check has more failure texts than a wait takes; the last ones are left out", "line",
				r.p.Origins[s.Origin].Line, "left_out", len(fails)-max(room, 0))
			fails = fails[:max(room, 0)]
		}
		u := api.Until{Timeout: api.Duration(max(time.Until(deadline), time.Millisecond))}
		for _, f := range fails {
			c := text(f)
			c.Fail = true
			u.Any = append(u.Any, c)
		}
		whenAt := len(u.Any)
		u.Any = append(u.Any, conds...)
		u.Any = append(u.Any, want...)
		res, err := r.sess.Wait(ctx, u)
		if err != nil {
			return r.fail(ctx, i, "wait", err)
		}
		r.see(res)
		switch res.Outcome {
		case api.OutcomeMet:
			if *res.Met < whenAt+len(conds) {
				if err := r.answer(ctx, s.Whens, idx[*res.Met-whenAt]); err != nil {
					return r.fail(ctx, i, "input", err)
				}
				continue
			}
			if s.Kind == StepEnded {
				return r.checkStatus(ctx, i, s)
			}
			return nil
		case api.OutcomeEnded:
			if s.Kind == StepEnded {
				return r.checkStatus(ctx, i, s)
			}
		}
		return r.fail(ctx, i, string(res.Outcome), nil)
	}
}

// checkStatus checks the exit status an ended check requires.
func (r *runner) checkStatus(ctx context.Context, i int, s Step) error {
	if s.Status == nil {
		return nil
	}
	in, err := r.sess.Status(ctx)
	if err != nil {
		return r.fail(ctx, i, "status", err)
	}
	var code *int
	if in.Process != nil && in.Process.Exit != nil {
		code = in.Process.Exit.Code
	}
	if code == nil || *code != *s.Status {
		return r.fail(ctx, i, "status", fmt.Errorf("the program did not end with status %d", *s.Status))
	}
	return nil
}
