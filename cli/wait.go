package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// waitFlags are the flags of every command that waits on conditions.
type waitFlags struct {
	rec     ordered
	mods    condMods
	timeout time.Duration
	tflag   durationFlag
	view    viewAfterFlags
	jsonOut bool
}

func (w *waitFlags) define(cmd *cobra.Command, withFail, withSince bool) {
	f := cmd.Flags()
	w.rec.condFlags(f, withFail)
	modFlags(f, &w.mods, withSince)
	w.tflag.d = &w.timeout
	w.timeout = defaultTimeout
	f.VarP(&w.tflag, "timeout", "t", "give up after DUR (default 30s)")
	w.view.define(f)
}

// conds builds the conditions from the ordered flags.
func (w *waitFlags) conds() ([]api.Condition, error) {
	var events []flagEvent
	for _, ev := range w.rec.events {
		if isCondFlag(ev.name) {
			events = append(events, ev)
		}
	}
	return buildConds(events, w.mods)
}

// waited is a finished wait on one session.
type waited struct {
	ref   string
	s     wisp.Session
	res   api.WaitResult
	conds []api.Condition
	// stream prints JSON as one line, for commands that print several results.
	stream bool
	// before is the session's status when the wait (or the input it follows) began, for --stats; from is when.
	before *api.SessionInfo
	from   time.Time
}

// waitStats is what the program did during a wait, from the session's status before and after it (--stats).
type waitStats struct {
	OutBytes     uint64 `json:"out_bytes"`
	Changes      uint64 `json:"changes"`
	RowsChanged  int    `json:"rows_changed"`
	Rows         int    `json:"rows"`
	LastChangeMs *int64 `json:"last_change_ms"`
}

func (s waitStats) String() string {
	last := "-"
	if s.LastChangeMs != nil {
		last = fmt.Sprintf("%d", *s.LastChangeMs)
	}
	return fmt.Sprintf("out_bytes=%d changes=%d rows_changed=%d/%d last_change_ms=%s", s.OutBytes, s.Changes,
		s.RowsChanged, s.Rows, last)
}

// stats compares the session now with before; nil when its counters cannot be read.
func (w waited) stats(ctx context.Context) *waitStats {
	if w.before == nil || w.before.Activity == nil {
		return nil
	}
	info, err := w.s.Status(ctx)
	if err != nil || info.Activity == nil {
		return nil
	}
	b, n := w.before.Activity, info.Activity
	st := &waitStats{OutBytes: n.Offset - min(b.Offset, n.Offset), Changes: n.Seq - min(b.Seq, n.Seq)}
	if info.Terminal != nil {
		st.Rows = info.Terminal.Rows
	}
	if st.Changes > 0 {
		if scr, err := w.s.Screen(ctx, api.ViewSpec{Since: b.Seq}); err == nil {
			rows := map[int64]bool{}
			for _, r := range scr.LineRows {
				if r >= 1 {
					rows[r] = true
				}
			}
			st.RowsChanged = len(rows)
		}
	}
	if !n.LastChange.IsZero() && n.LastChange.After(w.from) {
		ms := n.LastChange.Sub(w.from).Milliseconds()
		st.LastChangeMs = &ms
	}
	return st
}

// printWait prints a wait's outcome the way wait does and returns the exit code's error.
func (a *app) printWait(ctx context.Context, w waited, view *api.ViewSpec, numbers bool, jsonOut bool) error {
	exit := ""
	if w.res.Outcome == api.OutcomeEnded || metEnded(w) {
		if info, err := w.s.Status(ctx); err == nil && info.Process != nil {
			exit = exitField(info.Process.Exit)
		}
	}
	stats := w.stats(ctx)
	if jsonOut {
		out := map[string]any{"session": w.s.ID(), "wait": w.res}
		if stats != nil {
			out["stats"] = stats
		}
		if w.ref != "" {
			out["ref"] = w.ref
		}
		emit := a.printJSON
		if w.stream {
			emit = a.printJSONLine
		}
		if err := emit(out); err != nil {
			return err
		}
	} else {
		line := outcomeLine(w.res, w.conds, string(w.s.ID()), exit)
		if w.before != nil {
			if stats != nil {
				line += " " + stats.String()
			} else {
				line += " out_bytes=- changes=- rows_changed=- last_change_ms=-"
			}
		}
		fmt.Fprintln(a.stdout, line)
		for _, l := range hitLines(w.res) {
			fmt.Fprintln(a.stdout, l)
		}
		if w.res.Screen != nil {
			var grid *api.Screen
			if w.res.Screen.Format == api.FormatGrid {
				grid = w.res.Screen
				// The plain text of a styled view comes from a second read; the grid is what the wait saw.
				pv := *view
				pv.Format = api.FormatPlain
				if scr, err := w.s.Screen(ctx, pv); err == nil {
					_ = a.printScreen(scr, grid, numbers)
				}
			} else {
				_ = a.printScreen(*w.res.Screen, nil, numbers)
			}
		}
	}
	code := outcomeCode(w.res.Outcome)
	if code == exitTimeout || code == exitEnded {
		a.printRecent(ctx, w.s)
	}
	if code != exitOK {
		return exitWith(code, "")
	}
	return nil
}

func metEnded(w waited) bool {
	if w.res.Met == nil || *w.res.Met >= len(w.conds) {
		return false
	}
	c := w.conds[*w.res.Met]
	if c.Ended {
		return true
	}
	for _, sub := range c.All {
		if sub.Ended {
			return true
		}
	}
	return false
}

// printRecent writes the last lines that changed since the latest input to stderr, after a timeout or an end.
func (a *app) printRecent(ctx context.Context, s wisp.Session) {
	scr, err := s.Screen(ctx, api.ViewSpec{AfterInput: api.LatestInput(), Tail: 10})
	if err != nil {
		return
	}
	text := strings.TrimRight(scr.Text, "\n")
	if strings.TrimSpace(text) == "" {
		return
	}
	fmt.Fprintf(a.stderr, "last changed lines:\n%s\n", text)
}

func (a *app) waitCommand() *cobra.Command {
	var w waitFlags
	var anyOf bool
	cmd := &cobra.Command{
		Use:   "wait <session>... [conditions] [-t DUR]",
		Short: "block until a condition holds",
		Long: `Waits until one of the conditions holds; the server checks them after every change of the screen. Several
conditions are alternatives; --and joins neighbors into one that needs all. --after-input and --since apply to every
condition but --gone, --alt-screen, and --foreground; --icase and --regex to --match, --gone, and --fail; --after-hit to
--hit. '` + "wisp help conditions" + `' explains each one.

It prints one line: the outcome, the condition that held (its kind and its place among the conditions, counting from
0), the session, and its seqs, '-' standing for what is not known:

  met match#0 _sk3m9q2x7a4b5c6d seq=1187 input_seq=1100 hit_seq=-

With --hit, a line 'hit N ALERTS LINE' follows for each hit it counted; a --hit for an alert the session does not
define fails at once and lists the ones it has (on one session). The outcome is met, failed (a --fail condition
held), timeout, ended (the program ended first), or removed. Once the program has ended the line ends with exit=CODE.
After a timeout or an end, the last lines that changed since the latest input go to stderr.

exit codes: 0 met, also -e when the program failed; 1 error or a --fail condition held; 2 bad arguments, such as an
unknown --hit alert; 3 timeout; 4 the session ended or was removed before a condition held.`,
		Example: `  wisp wait 2 -m 'Press any key' -t 5s
  wisp key 2 'make<Enter>'; wisp wait 2 -m '$ ' --after-input -t 5m
  wisp wait build -e
  wisp wait web api -m ERROR --any
  wisp wait agent --hit approve -t 10m`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			conds, err := w.conds()
			if err != nil {
				return err
			}
			if len(conds) == 0 {
				if w.mods.since == 0 && !w.mods.afterInput {
					return usage("give at least one condition, such as -m TEXT or -e (see '%s help conditions')", a.name)
				}
				conds = []api.Condition{{Changed: true}}
			}
			after := api.InputRef{}
			if w.mods.afterInput {
				after = api.LatestInput()
			}
			if w.mods.since != 0 && w.mods.afterInput {
				return usage("give --since or --after-input, not both")
			}
			applyStart(conds, w.mods.since, after)
			hitsAfterInput(conds)
			view, err := w.view.spec(w.mods.since, after)
			if err != nil {
				return err
			}
			u := api.Until{Any: conds, Timeout: api.Duration(w.timeout), View: view}
			if len(args) == 1 && !isPattern(args[0]) {
				s, err := a.session(ctx, args[0])
				if err != nil {
					return err
				}
				if err := checkAlerts(ctx, s, conds); err != nil {
					return err
				}
				wt := waited{s: s, conds: conds}
				if w.view.stats {
					if info, err := s.Status(ctx); err == nil {
						wt.before, wt.from = &info, time.Now()
					}
				}
				if wt.res, err = s.Wait(ctx, u); err != nil {
					return err
				}
				return a.printWait(ctx, wt, view, w.view.numbers, w.jsonOut)
			}
			if !anyOf {
				return usage("several sessions (or a pattern) need --any: the first to meet a condition wins")
			}
			if w.view.stats {
				return usage("--stats goes with one session")
			}
			return a.waitAny(ctx, args, u, view, w)
		},
	}
	w.define(cmd, true, true)
	f := cmd.Flags()
	f.BoolVar(&anyOf, "any", false, "wait on several sessions; the first that meets a condition wins")
	f.BoolVarP(&w.jsonOut, "json", "j", false, "print the wait's result as JSON")
	return cmd
}

// waitAny waits on several sessions at once; the first that ends its wait with met or failed wins, and the others
// are canceled.
func (a *app) waitAny(ctx context.Context, refs []string, u api.Until, view *api.ViewSpec, w waitFlags) error {
	ps, errs, err := a.pick(ctx, refs, pickOptions{})
	if err != nil {
		return err
	}
	for ref, e := range errs {
		return fmt.Errorf("%s: %w", ref, e)
	}
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		w   waited
		err error
	}
	ch := make(chan answer, len(ps))
	for _, p := range ps {
		go func() {
			s := svc.Session(p.id)
			res, err := s.Wait(wctx, u)
			ch <- answer{w: waited{ref: p.ref, s: s, res: res, conds: u.Any}, err: err}
		}()
	}
	var last *answer
	for range ps {
		ans := <-ch
		if ans.err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if wctx.Err() == nil {
				cancel()
				return ans.err
			}
			continue
		}
		if ans.w.res.Outcome == api.OutcomeMet || ans.w.res.Outcome == api.OutcomeFailed {
			cancel()
			return a.printWait(ctx, ans.w, view, w.view.numbers, w.jsonOut)
		}
		last = &ans
	}
	if last == nil {
		return fail("no session to wait on")
	}
	return a.printWait(ctx, last.w, view, w.view.numbers, w.jsonOut)
}
