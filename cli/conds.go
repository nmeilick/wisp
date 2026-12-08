package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// flagEvent is one occurrence of an ordered flag, in command-line order.
type flagEvent struct {
	name  string
	value string
}

// ordered records flags whose order matters (conditions joined by --and, the steps of do). pflag calls Set in
// command-line order, so one shared recorder keeps the sequence while Cobra keeps parsing, help, and completion.
type ordered struct {
	events []flagEvent
}

type orderedValue struct {
	rec    *ordered
	name   string
	isBool bool
	typ    string
}

func (v *orderedValue) String() string { return "" }
func (v *orderedValue) Type() string {
	if v.isBool {
		return "bool"
	}
	return v.typ
}
func (v *orderedValue) Set(s string) error {
	if v.isBool && s != "true" {
		return fmt.Errorf("takes no value")
	}
	v.rec.events = append(v.rec.events, flagEvent{name: v.name, value: s})
	return nil
}

// add defines an ordered flag with a value.
func (r *ordered) add(fs *pflag.FlagSet, name, short, typ, help string) {
	fs.VarP(&orderedValue{rec: r, name: name, typ: typ}, name, short, help)
}

// addBool defines an ordered flag without a value.
func (r *ordered) addBool(fs *pflag.FlagSet, name, short, help string) {
	f := fs.VarPF(&orderedValue{rec: r, name: name, isBool: true}, name, short, help)
	f.NoOptDefVal = "true"
}

// condFlags defines the condition flags of wait, run, do, and record start on fs. withFail adds --fail; withStep
// adds the flags only do has (--no-echo, -w).
func (r *ordered) condFlags(fs *pflag.FlagSet, withFail bool) {
	r.add(fs, "match", "m", "TEXT", "TEXT appears on a line of the screen")
	r.add(fs, "gone", "", "TEXT", "TEXT, on the screen at the start or later, is gone from it")
	if withFail {
		r.add(fs, "fail", "", "TEXT", "end at once with outcome failed (exit 1) when TEXT appears")
	}
	r.addBool(fs, "and", "", "join the conditions before and after into one that needs both")
	r.addBool(fs, "ended", "e", "the program has ended")
	r.add(fs, "settled", "", "DUR", "the screen changed, then its text stayed the same for DUR")
	r.add(fs, "idle", "i", "DUR", "the screen's text has not changed for DUR")
	r.addBool(fs, "changed", "", "the text of some line changed")
	r.addBool(fs, "hidden-input", "", "the program reads input without echo (a password prompt)")
	r.add(fs, "hit", "", "NAME", "the alert NAME ('*': any alert) hit after the latest input")
	r.addBool(fs, "prompt", "", "the shell shows its primary prompt (OSC 133)")
	r.addBool(fs, "command-ended", "", "a shell command ended (OSC 133)")
	r.addBool(fs, "alt-screen", "", "the terminal shows its alternate screen")
	r.addBool(fs, "no-alt-screen", "", "the terminal shows its normal screen")
	r.add(fs, "foreground", "", "NAME", "the terminal's foreground program is NAME")
}

// condMods are the modifiers that apply to all conditions of a wait.
type condMods struct {
	icase      bool
	regex      bool
	afterInput bool
	since      uint64
	afterHit   uint64
}

func modFlags(fs *pflag.FlagSet, m *condMods, withSince bool) {
	fs.BoolVar(&m.icase, "icase", false, "--match, --gone, and --fail ignore case")
	fs.BoolVar(&m.regex, "regex", false, "--match, --gone, and --fail take an RE2 regular expression")
	if withSince {
		fs.BoolVar(&m.afterInput, "after-input", false, "only what is new since the latest input counts")
		fs.Uint64Var(&m.since, "since", 0, "only what changed after the session seq SEQ counts")
	}
	fs.Uint64Var(&m.afterHit, "after-hit", 0, "with --hit: hits numbered above N count, not those after the latest input")
}

// isCondFlag reports the ordered flags that make conditions.
func isCondFlag(name string) bool {
	switch name {
	case "match", "gone", "fail", "and", "ended", "settled", "idle", "changed", "hidden-input", "hit", "prompt",
		"command-ended", "alt-screen", "no-alt-screen", "foreground":
		return true
	}
	return false
}

// buildConds turns condition flags, in order, into the alternatives of one wait: each condition is an alternative,
// and --and joins its neighbors into one conjunction.
func buildConds(events []flagEvent, m condMods) ([]api.Condition, error) {
	var out []api.Condition
	join := false
	for _, ev := range events {
		if ev.name == "and" {
			if len(out) == 0 {
				return nil, usage("--and needs a condition before it")
			}
			if out[len(out)-1].Fail {
				return nil, usage("--fail cannot be joined with --and")
			}
			join = true
			continue
		}
		c, err := leafCond(ev, m)
		if err != nil {
			return nil, err
		}
		if !join {
			out = append(out, c)
			continue
		}
		join = false
		if c.Fail {
			return nil, usage("--fail cannot be joined with --and")
		}
		last := &out[len(out)-1]
		if len(last.All) == 0 {
			*last = api.Condition{All: []api.Condition{*last}}
		}
		if len(last.All) >= api.MaxAllClauses {
			return nil, usage("--and joins at most %d conditions", api.MaxAllClauses)
		}
		last.All = append(last.All, c)
	}
	if join {
		return nil, usage("--and needs a condition after it")
	}
	return out, nil
}

func leafCond(ev flagEvent, m condMods) (api.Condition, error) {
	var c api.Condition
	text := func() {
		if m.regex {
			c.Regex = ev.value
		} else {
			c.Text = ev.value
		}
		c.ICase = m.icase
	}
	dur := func() (api.Duration, error) {
		d, err := parseDuration(ev.value)
		if err != nil {
			return 0, usage("--%s: %v", ev.name, err)
		}
		if d <= 0 {
			return 0, usage("--%s must be longer than 0", ev.name)
		}
		return api.Duration(d), nil
	}
	var err error
	switch ev.name {
	case "match":
		text()
	case "gone":
		text()
		c.Gone = true
	case "fail":
		text()
		c.Fail = true
	case "ended":
		c.Ended = true
	case "settled":
		c.Settled, err = dur()
	case "idle":
		c.Idle, err = dur()
	case "changed":
		c.Changed = true
	case "hidden-input":
		c.HiddenInput = true
	case "hit":
		c.Alert = ev.value
		c.AfterHit = m.afterHit
	case "prompt":
		c.Prompt = true
	case "command-ended":
		c.CommandEnded = true
	case "alt-screen":
		t := true
		c.AltScreen = &t
	case "no-alt-screen":
		f := false
		c.AltScreen = &f
	case "foreground":
		c.Foreground = ev.value
	}
	if err != nil {
		return c, err
	}
	if (ev.name == "match" || ev.name == "gone" || ev.name == "fail") && ev.value == "" {
		return c, usage("--%s needs a text", ev.name)
	}
	return c, nil
}

// applyStart sets the starting point (since a seq, or after an input) on every condition that takes one.
func applyStart(conds []api.Condition, since uint64, after api.InputRef) {
	for i := range conds {
		if len(conds[i].All) > 0 {
			applyStart(conds[i].All, since, after)
			continue
		}
		c := &conds[i]
		switch c.Kind() {
		case api.CondGone, api.CondAltScreen, api.CondForeground:
			continue
		case api.CondAlert:
			if c.AfterHit != 0 {
				continue
			}
		}
		if since != 0 {
			c.Since = since
		} else if !after.IsZero() {
			c.AfterInput = after
		}
	}
}

// hitsAfterInput makes --hit count hits after the latest input, unless a start is set already.
func hitsAfterInput(conds []api.Condition) {
	for i := range conds {
		if len(conds[i].All) > 0 {
			hitsAfterInput(conds[i].All)
			continue
		}
		c := &conds[i]
		if c.Kind() == api.CondAlert && c.AfterHit == 0 && c.Since == 0 && c.AfterInput.IsZero() {
			c.AfterInput = api.LatestInput()
		}
	}
}

// checkAlerts fails with a usage error when a --hit names an alert the session does not define, which no hit could
// ever meet; "*" matches any alert.
func checkAlerts(ctx context.Context, s wisp.Session, conds []api.Condition) error {
	var names []string
	var walk func([]api.Condition)
	walk = func(cs []api.Condition) {
		for _, c := range cs {
			walk(c.All)
			if c.Kind() == api.CondAlert && c.Alert != "*" {
				names = append(names, c.Alert)
			}
		}
	}
	walk(conds)
	if len(names) == 0 {
		return nil
	}
	alerts, err := s.Alerts(ctx)
	if err != nil {
		return err
	}
	var defined []string
	for _, a := range alerts {
		defined = append(defined, a.Name)
	}
	for _, n := range names {
		if slices.Contains(defined, n) {
			continue
		}
		if len(defined) == 0 {
			return usage("--hit %s: the session has no alerts", n)
		}
		slices.Sort(defined)
		return usage("--hit %s: the session has no such alert; its alerts: %s", n, strings.Join(defined, ", "))
	}
	return nil
}

// condLabel names a condition in outcome lines, with these words: match, gone, fail, hit, and.
func condLabel(c api.Condition) string {
	if c.Fail {
		return "fail"
	}
	switch k := c.Kind(); k {
	case api.CondText:
		return "match"
	case api.CondAlert:
		return "hit"
	case api.CondAll:
		return "and"
	default:
		return k
	}
}

// outcomeLine is the one line wait prints: outcome, condition, session, seqs, and the exit once the program ended.
func outcomeLine(res api.WaitResult, conds []api.Condition, session string, exit string) string {
	word := string(res.Outcome)
	if res.Outcome == api.OutcomeGone {
		word = "removed"
	}
	cond := "-"
	if res.Met != nil && *res.Met >= 0 && *res.Met < len(conds) {
		cond = condLabel(conds[*res.Met]) + "#" + strconv.Itoa(*res.Met)
	}
	hit := "-"
	if n := len(res.Hits); n > 0 {
		hit = strconv.FormatUint(res.Hits[n-1].N, 10)
	}
	line := fmt.Sprintf("%s %s %s seq=%d input_seq=%d hit_seq=%s", word, cond, session, res.Seq, res.InputSeq, hit)
	if exit != "" {
		line += " exit=" + exit
	}
	return line
}

// hitLines are the 'hit N alerts line' lines after an outcome line.
func hitLines(res api.WaitResult) []string {
	var out []string
	for _, h := range res.Hits {
		out = append(out, fmt.Sprintf("hit %d %s %s", h.N, joinComma(h.Alerts), h.Line))
	}
	return out
}

func joinComma(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out
}

// outcomeCode is the exit code of a wait's outcome.
func outcomeCode(o api.Outcome) int {
	switch o {
	case api.OutcomeMet:
		return exitOK
	case api.OutcomeFailed:
		return exitError1
	case api.OutcomeTimeout:
		return exitTimeout
	default:
		return exitEnded
	}
}

// defaultTimeout is how long a wait waits without -t.
const defaultTimeout = 30 * time.Second
