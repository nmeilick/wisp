package wisptest

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// screenLocked renders the screen text as the view asks. Formats other than grid return the plain text; grid puts
// each non-empty line into one run in the default style.
func (x *Session) screenLocked(v api.ViewSpec) api.Screen {
	lines := strings.Split(x.screen, "\n")
	if v.Tail > 0 {
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > v.Tail {
			lines = lines[len(lines)-v.Tail:]
		}
	}
	if r := v.Region; r != nil {
		var out []string
		for i := r.Row - 1; i < r.Row-1+r.Rows; i++ {
			l := ""
			if i >= 0 && i < len(lines) {
				l = cutColumns(lines[i], r.Col-1, r.Cols)
			}
			out = append(out, l)
		}
		lines = out
	}
	format := v.Format
	if format == "" {
		format = api.FormatPlain
	}
	t := x.info.Terminal
	last := ""
	if len(lines) > 0 {
		last = lines[len(lines)-1]
	}
	scr := api.Screen{Format: format, Cols: t.Cols, Rows: t.Rows, AltScreen: t.AltScreen, HiddenInput: t.HiddenInput,
		Seq: x.info.Activity.Seq,
		Cursor: api.Cursor{Row: max(len(lines), 1), Col: utf8.RuneCountInString(last) + 1, Visible: true,
			Style: api.CursorBlock}}
	if format == api.FormatGrid {
		g := &api.Grid{Styles: []api.Style{{}}, Lines: []api.GridLine{}}
		for i, l := range lines {
			if l != "" {
				g.Lines = append(g.Lines, api.GridLine{Row: int64(i + 1), Runs: []api.GridRun{{Col: 1, Text: l}}})
			}
		}
		scr.Grid = g
		return scr
	}
	text := strings.Join(lines, "\n")
	if v.MaxBytes > 0 && int64(len(text)) > v.MaxBytes {
		text = text[int64(len(text))-v.MaxBytes:]
		scr.Cut = true
	}
	scr.Text = text
	return scr
}

func cutColumns(s string, from, n int) string {
	r := []rune(s)
	if from >= len(r) {
		return ""
	}
	r = r[from:]
	if n < len(r) {
		r = r[:n]
	}
	return string(r)
}

// waitState is what a wait remembers from its start.
type waitState struct {
	began    time.Time
	seq      uint64
	commands uint64
	seen     map[string]bool // gone conditions whose text has shown
	command  *api.Command
}

func (x *Session) wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	s := x.svc
	timeout := u.Timeout.Std()
	if timeout <= 0 {
		timeout = s.limits.MaxWait.Std()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	s.mu.Lock()
	st := &waitState{began: s.now(), seq: x.info.Activity.Seq, commands: x.info.Shell.Commands, seen: map[string]bool{}}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if x.removed {
			s.mu.Unlock()
			return api.WaitResult{Outcome: api.OutcomeGone}, nil
		}
		idx, fail, next := x.evalLocked(u.Any, st)
		if idx >= 0 {
			out := api.OutcomeMet
			if fail {
				out = api.OutcomeFailed
			}
			r := x.resultLocked(out, u, st)
			r.Met = &idx
			s.mu.Unlock()
			return r, nil
		}
		if !x.running() {
			r := x.resultLocked(api.OutcomeEnded, u, st)
			s.mu.Unlock()
			return r, nil
		}
		changed := x.changed
		s.mu.Unlock()

		var idle <-chan time.Time
		var t *time.Timer
		if next > 0 {
			t = time.NewTimer(next)
			idle = t.C
		}
		select {
		case <-changed:
		case <-idle:
		case <-deadline.C:
			s.mu.Lock()
			r := x.resultLocked(api.OutcomeTimeout, u, st)
			s.mu.Unlock()
			return r, nil
		case <-ctx.Done():
			if t != nil {
				t.Stop()
			}
			return api.WaitResult{}, ctx.Err()
		}
		if t != nil {
			t.Stop()
		}
	}
}

func (x *Session) resultLocked(out api.Outcome, u api.Until, st *waitState) api.WaitResult {
	r := api.WaitResult{Outcome: out, Seq: x.info.Activity.Seq, InputSeq: x.info.Activity.InputSeq, Command: st.command}
	if u.View != nil {
		scr := x.screenLocked(*u.View)
		r.Screen = &scr
	}
	return r
}

// evalLocked returns the index of the first condition that holds and whether it is a fail condition, or -1 and the
// time after which an idle or settled condition could come to hold (0 when none).
func (x *Session) evalLocked(any []api.Condition, st *waitState) (int, bool, time.Duration) {
	var next time.Duration
	for i, c := range any {
		leaves := c.All
		if len(leaves) == 0 {
			leaves = []api.Condition{c}
		}
		all := true
		for j, leaf := range leaves {
			ok, wait := x.leafLocked(leaf, st, fmt.Sprintf("%d.%d", i, j))
			if wait > 0 && (next == 0 || wait < next) {
				next = wait
			}
			all = all && ok
		}
		if all {
			return i, c.Fail, 0
		}
	}
	return -1, false, next
}

func (x *Session) leafLocked(c api.Condition, st *waitState, key string) (bool, time.Duration) {
	info := &x.info
	switch {
	case c.Text != "" || c.Regex != "":
		present := x.screenHas(c)
		if !c.Gone {
			return present, 0
		}
		if present {
			st.seen[key] = true
		}
		return st.seen[key] && !present, 0
	case c.Changed:
		since := st.seq
		if c.Since > 0 {
			since = c.Since
		}
		return info.Activity.Seq > since, 0
	case c.Idle > 0, c.Settled > 0:
		d, last := c.Idle.Std(), info.Activity.LastText
		if c.Settled > 0 {
			d, last = c.Settled.Std(), info.Activity.LastChange
		}
		if last.IsZero() || last.Before(st.began) && c.Settled > 0 {
			last = st.began
		}
		quiet := x.svc.now().Sub(last)
		if quiet >= d {
			return true, 0
		}
		return false, d - quiet
	case c.Ended:
		return !x.running(), 0
	case c.HiddenInput:
		return info.Terminal.HiddenInput != nil && *info.Terminal.HiddenInput, 0
	case c.Prompt:
		return info.Shell.State == api.ShellPrompt, 0
	case c.CommandEnded:
		if info.Shell.Commands > st.commands && len(x.commands) > 0 {
			cmd := x.commands[len(x.commands)-1]
			st.command = &cmd
			return true, 0
		}
		return false, 0
	case c.AltScreen != nil:
		return info.Terminal.AltScreen == *c.AltScreen, 0
	case c.Foreground != "":
		return info.Process.Foreground != nil && info.Process.Foreground.Name == c.Foreground, 0
	}
	return false, 0
}

func (x *Session) screenHas(c api.Condition) bool {
	if c.Regex != "" {
		expr := "(?m)" + c.Regex
		if c.ICase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		return err == nil && re.MatchString(x.screen)
	}
	if c.ICase {
		return strings.Contains(strings.ToLower(x.screen), strings.ToLower(c.Text))
	}
	return strings.Contains(x.screen, c.Text)
}
