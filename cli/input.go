package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// maxStdinPaste bounds --stdin, so one paste stays well inside a request.
const maxStdinPaste = 768 << 10

func (a *app) keyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "key <session> <keys...>",
		Aliases: []string{"keys"},
		Short:   "type keys in vim notation",
		Long: `Types the keys as one input. In each argument, <...> names a key: <Enter>, <Esc>, <Tab>, <Space>, <BS>,
<Del>, <Home>, <End>, <Ins>, <Up>, <Down>, <Left>, <Right>, <PgUp>, <PgDn>, <F1>..<F25>, <LT> and <GT> for '<' and '>',
or a character with modifiers inside the brackets: C ctrl, M or A alt, S shift, D super, as in <C-c>, <S-Tab>, <M-x>.
A bracketed name that is no key fails, so a typo is never typed as text.

Everything else is typed as text: 'Enter' types five letters, ':q!<Enter>' types :q! and then presses Enter. Keys are
encoded for the live terminal state (application cursor keys, the kitty keyboard protocol), so <Up> sends what the
running program expects.

key takes no options: an argument that starts with a dash is typed. Only a '--' right after the session is not.`,
		Example: `  wisp key 2 i hello '<Esc>'
  wisp key 2 ':wq<Enter>'
  wisp key 2 '<C-c>'`,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			if len(args) > 0 && args[0] == "--" {
				args = args[1:]
			}
			if len(args) < 2 {
				return usage("give a session and the keys to type")
			}
			keys := args[1:]
			if keys[0] == "--" {
				keys = keys[1:]
			}
			var steps []api.Step
			for _, k := range keys {
				st, err := parseKeys(k)
				if err != nil {
					return usage("%v", err)
				}
				steps = append(steps, st...)
			}
			if len(steps) == 0 {
				return usage("nothing to type")
			}
			return a.typeSteps(cmd.Context(), args[0], steps)
		},
	}
	return cmd
}

// typeSteps sends steps as one batch.
func (a *app) typeSteps(ctx context.Context, ref string, steps []api.Step) error {
	s, err := a.session(ctx, ref)
	if err != nil {
		return err
	}
	_, err = s.Input(ctx, api.Batch{Steps: steps, Assistant: a.assistantInput(false)})
	return err
}

func (a *app) typeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "type <session> <text...>",
		Short: "type text as it is",
		Long: `Types the text exactly, without key notation and without a line break at the end; several arguments are
joined with spaces. Use 'key' for keys and 'paste' for text a terminal pastes.`,
		Example: `  wisp type 2 'echo hello'
  wisp key 2 '<Enter>'`,
		Args: minArgs(2, "<session> and the text"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.typeSteps(cmd.Context(), args[0], []api.Step{{Text: strings.Join(args[1:], " ")}})
		},
	}
	cmd.Flags().SetInterspersed(false)
	return cmd
}

func (a *app) pasteCommand() *cobra.Command {
	var fromStdin bool
	cmd := &cobra.Command{
		Use:   "paste <session> [text] [--stdin]",
		Short: "paste text as a terminal pastes it",
		Long: `Pastes the text as one message: line endings become CR, and it is wrapped in bracketed-paste marks when the
program asked for them (mode 2004). --stdin pastes standard input (at most 768 KiB).`,
		Example: `  wisp paste 2 'SELECT 1;'
  wisp paste 2 --stdin < query.sql`,
		Args: rangeArgs(1, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			var text string
			switch {
			case fromStdin && len(args) == 2:
				return usage("give the text or --stdin, not both")
			case fromStdin:
				b, err := readLimited(a.stdin, maxStdinPaste)
				if err != nil {
					return err
				}
				text = string(b)
			case len(args) == 2:
				text = args[1]
			default:
				return usage("give the text to paste, or --stdin")
			}
			if text == "" {
				return usage("nothing to paste")
			}
			return a.typeSteps(cmd.Context(), args[0], []api.Step{{Paste: text}})
		},
	}
	cmd.Flags().BoolVar(&fromStdin, "stdin", false, "paste standard input")
	return cmd
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fail("reading stdin: %v", err)
	}
	if int64(len(b)) > limit {
		return nil, usage("stdin is larger than %d bytes", limit)
	}
	return b, nil
}

func (a *app) resizeCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "resize <session> WxH",
		Short: "change the terminal size",
		Long: `Resizes the terminal; the program gets SIGWINCH and the screen reflows. It prints the seq of the resize, or
'-' when the size stays. To see the program's redraw, wait until the screen changed after that seq and settled:

  seq=$(wisp resize 2 100x30)
  wisp wait 2 --since "$seq" --settled 200ms -t 2s
  wisp view 2`,
		Args: exactArgs(2, "<session> and WxH"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cols, rows, err := parseSize(args[1])
			if err != nil {
				return usage("%v", err)
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			same, seq, err := resize(ctx, s, cols, rows)
			if err != nil {
				return err
			}
			if jsonOut {
				out := map[string]any{"session": s.ID(), "cols": cols, "rows": rows, "same_size": same}
				if !same {
					out["resize_seq"] = seq
				}
				return a.printJSON(out)
			}
			if same {
				fmt.Fprintln(a.stdout, "-")
			} else {
				fmt.Fprintln(a.stdout, seq)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the result as JSON")
	return cmd
}

// resize sets the size and returns the resize seq, or same when the size was already that.
func resize(ctx context.Context, s wisp.Session, cols, rows int) (same bool, seq uint64, err error) {
	before, err := s.Status(ctx)
	if err != nil {
		return false, 0, err
	}
	if t := before.Terminal; t != nil && t.Cols == cols && t.Rows == rows {
		return true, 0, nil
	}
	if err := s.Resize(ctx, cols, rows); err != nil {
		return false, 0, err
	}
	after, err := s.Status(ctx)
	if err != nil {
		return false, 0, err
	}
	if after.Activity != nil {
		seq = after.Activity.ResizeSeq
	}
	return false, seq, nil
}

// doStep is one step of do: a batch of input, a wait on conditions, a resize, or a sleep between batches.
type doStep struct {
	batch   *api.Batch
	typed   string      // for a wait right after a batch: the last line that batch typed
	events  []flagEvent // a wait's condition flags
	within  time.Duration
	noEcho  bool
	icase   bool
	regex   bool
	cols    int
	rows    int
	sleep   time.Duration
	isWait  bool
	isSleep bool
}

func (a *app) doCommand() *cobra.Command {
	var rec ordered
	var timeout time.Duration
	tflag := durationFlag{d: &timeout}
	timeout = defaultTimeout
	var ifInputSeq, replyTo, atPrompt uint64
	var unlessAttached, anyInput, passwords, jsonOut, assistant bool
	var recordFile, use string
	var afterHit uint64
	var view viewAfterFlags
	cmd := &cobra.Command{
		Use:     "do <session> STEP... [options]",
		Aliases: []string{"input"},
		Short:   "type, click, resize, and wait, step by step",
		Long: `Runs its steps in order. Input steps that follow each other are typed as one batch: no other input lands
between them. A condition step waits; right after input it waits for what is new since that input, so the echo of a
command typed at a '$ ' prompt does not meet -m '$ ', the next prompt does.

input steps:
  -k KEYS       keys as 'key' takes them, several in one string: -k ':wq<Enter>'
  -s TEXT       text, written as it is (no line break is added)
  -p TEXT       text as a terminal pastes it; --stdin pastes standard input
  --secret VAR  the value of the environment variable VAR, kept out of recordings; typed only while the program
                reads hidden input (a password prompt) unless --any-input
  --sleep DUR   wait; short sleeps stay inside the batch, longer ones run between batches
  --mouse SPEC  BUTTON[:ACTION[:MODS]],X,Y: button left, right, middle, wheel-up, wheel-down, wheel-left,
                wheel-right, none, 8, or 9; action press, release, or motion; modifiers c, a, s, d; X and Y are
                1-based cells. Without an action, a click (press and release)
  --focus on|off  a focus event, sent only if the program asks for them

resize step:
  --resize WxH  resize as 'resize' does; conditions right after it count from its reflow

condition steps (several in a row are alternatives of one step): the conditions of 'wait' ('` + "wisp help conditions" + `'),
with -w DUR as the step's deadline, and --no-echo, --icase, and --regex for the step they appear in; --after-hit N
applies to every --hit.

Each condition step prints the line 'wait' prints. A step that fails ends do with that line, or with one naming the
guard or error, followed by step=K done=N: step K failed after N steps before it were done.

--assistant (or ASSISTANT=1 in the environment) marks the input as an assistant's: it waits while people use the
session, as the session's assistant policy says ('run --assistant-yield'), and fails with guard assistant after that.

--use NAME [ARG...] runs the steps of the block NAME of the start file instead (see 'start --help'): the words after
NAME are its arguments, and -t is how long a check waits unless it says (default 10s). The block must start with the
expect of the prompt it is used at. Steps, failure texts, passwords, and exit codes are those of 'start -d'; on
success it prints nothing. Pass a password as '$APP_PW' in single quotes, so the shell does not put its value on the
command line.

exit codes: 0 every condition step was met; 1 error; 2 bad arguments; 3 a condition step timed out; 4 the session ended
or was removed first; 5 a guard refused the input.`,
		Example: `  wisp do 2 -s make -k '<Enter>' -m '$ ' -t 10m
  wisp do 2 --use become app '$APP_PW'
  wisp do 2 -k j --settled 200ms
  wisp do 2 --resize 60x24 --settled 200ms -w 2s
  wisp do 2 -k 'sudo true<Enter>' --hidden-input --secret PW -k '<Enter>' -m '$ '
  wisp do 2 --mouse left,10,3 -m Saved -w 2s
  wisp do 2 --reply-to 4 -k 'y<Enter>' --hit approve -w 10m`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if use != "" {
				if len(rec.events) > 0 {
					return usage("--use runs a block's steps; give no other steps")
				}
				t := time.Duration(0)
				if cmd.Flags().Changed("timeout") {
					t = timeout
				}
				return a.doUse(cmd.Context(), cmd, args[0], use, args[1:], t, unlessAttached)
			}
			if len(args) > 1 {
				return usage("unexpected argument %q: steps are flags, such as -s TEXT or -k KEYS", args[1])
			}
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			lim := api.DefaultLimits()
			if d, err := svc.Discover(ctx); err == nil {
				lim = d.Limits
			}
			steps, err := a.planDo(rec.events, lim, anyInput)
			if err != nil {
				return err
			}
			if len(steps) == 0 {
				return usage("give at least one step, such as -k KEYS or -m TEXT")
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			if recordFile != "" {
				spec, err := recordSpec(recordFile, "", a.cfg.Getwd)
				if err != nil {
					return err
				}
				spec.Input = true
				spec.Passwords = passwords
				if _, err := s.StartRecording(ctx, spec); err != nil {
					return err
				}
				defer func() {
					if _, err := s.StopRecording(context.WithoutCancel(ctx)); errors.Is(err, api.CodeForbidden) {
						// Under the server's recording policy only owners stop a recording; it then runs on.
						fmt.Fprintf(a.stderr, "%s: the recording keeps running: %s\n", a.name, describeAPIError(api.AsError(err)))
					}
				}()
			} else if passwords {
				return usage("--passwords goes with --record-file")
			}
			guarded := cmd.Flags().Changed("if-input-seq") || replyTo != 0 || atPrompt != 0
			if guarded {
				for _, st := range steps {
					if st.batch != nil {
						break
					}
					if !st.isWait && !st.isSleep {
						return usage("--if-input-seq, --reply-to, and --at-prompt guard the first input; put no --resize before it")
					}
				}
			}
			g := doGuards{unattended: unlessAttached, afterHit: afterHit, assistant: a.assistantInput(assistant)}
			if cmd.Flags().Changed("if-input-seq") {
				g.inputSeq = &ifInputSeq
			}
			g.replyTo, g.prompt = replyTo, atPrompt
			return a.runDo(ctx, s, steps, g, timeout, &view, jsonOut)
		},
	}
	f := cmd.Flags()
	f.StringVar(&use, "use", "", "run the steps of the start file's block NAME (the words after it are its arguments)")
	rec.add(f, "keys", "k", "KEYS", "type keys in vim notation")
	rec.add(f, "text", "s", "TEXT", "type text as it is")
	rec.add(f, "paste", "p", "TEXT", "paste text")
	rec.addBool(f, "stdin", "", "paste standard input")
	rec.add(f, "secret", "", "VAR", "type the value of the environment variable VAR as a secret")
	rec.add(f, "sleep", "", "DUR", "wait DUR")
	rec.add(f, "mouse", "", "SPEC", "a mouse event: BUTTON[:ACTION[:MODS]],X,Y")
	rec.add(f, "focus", "", "on|off", "a focus event")
	rec.add(f, "resize", "", "WxH", "resize the terminal")
	rec.condFlags(f, true)
	rec.addBool(f, "no-echo", "", "let the echo of the typed text meet --match in this step")
	rec.addBool(f, "icase", "", "--match, --gone, and --fail in this step ignore case")
	rec.addBool(f, "regex", "", "--match, --gone, and --fail in this step take a regular expression")
	rec.add(f, "within", "w", "DUR", "this condition step's deadline")
	f.Uint64Var(&afterHit, "after-hit", 0, "--hit counts hits numbered above N instead of those after the latest input")
	f.VarP(&tflag, "timeout", "t", "deadline of a condition step without -w (default 30s)")
	f.Uint64Var(&ifInputSeq, "if-input-seq", 0, "type nothing unless the latest input is still the one with input_seq N")
	f.Uint64Var(&replyTo, "reply-to", 0, "type nothing unless alert hit N is not answered yet")
	f.BoolVar(&unlessAttached, "unless-attached", false, "type and resize nothing while a writer is attached")
	f.BoolVar(&assistant, "assistant", false, "mark the input as an assistant's, which waits for people ("+a.prefix+"ASSISTANT)")
	f.Uint64Var(&atPrompt, "at-prompt", 0, "type nothing unless the shell waits at the prompt with prompt_seq SEQ")
	f.BoolVar(&anyInput, "any-input", false, "let --secret type without hidden input")
	f.StringVar(&recordFile, "record-file", "", "record the whole run to FILE (.cast or .trace) with its input")
	f.BoolVar(&passwords, "passwords", false, "with --record-file: record passwords as typed")
	view.define(f)
	f.BoolVarP(&jsonOut, "json", "j", false, "print each condition step's result as a JSON line")
	return cmd
}

type doGuards struct {
	unattended bool
	assistant  bool
	inputSeq   *uint64
	replyTo    uint64
	prompt     uint64
	afterHit   uint64
}

// planDo turns the ordered flags into steps: batches, waits, resizes, and sleeps.
func (a *app) planDo(events []flagEvent, lim api.Limits, anyInput bool) ([]doStep, error) {
	var steps []doStep
	var batch *api.Batch
	var typed strings.Builder
	var slept time.Duration
	flushBatch := func() {
		if batch != nil {
			steps = append(steps, doStep{batch: batch})
			batch = nil
			typed.Reset()
			slept = 0
		}
	}
	addInput := func(st ...api.Step) {
		if batch == nil {
			batch = &api.Batch{}
		}
		batch.Steps = append(batch.Steps, st...)
	}
	curWait := func() *doStep {
		if n := len(steps); n > 0 && steps[n-1].isWait && batch == nil {
			return &steps[n-1]
		}
		t := ""
		if batch != nil {
			t = lastLine(typed.String())
		}
		flushBatch()
		steps = append(steps, doStep{isWait: true, typed: t})
		return &steps[len(steps)-1]
	}
	for _, ev := range events {
		switch ev.name {
		case "keys":
			st, err := parseKeys(ev.value)
			if err != nil {
				return nil, usage("-k: %v", err)
			}
			if len(st) == 0 {
				return nil, usage("-k needs keys")
			}
			for _, x := range st {
				typed.WriteString(x.Text)
			}
			addInput(st...)
		case "text":
			if ev.value == "" {
				return nil, usage("-s needs a text")
			}
			typed.WriteString(ev.value)
			addInput(api.Step{Text: ev.value})
		case "paste":
			if ev.value == "" {
				return nil, usage("-p needs a text")
			}
			typed.WriteString(ev.value)
			addInput(api.Step{Paste: ev.value})
		case "stdin":
			b, err := readLimited(a.stdin, maxStdinPaste)
			if err != nil {
				return nil, err
			}
			if len(b) == 0 {
				return nil, usage("--stdin: standard input is empty")
			}
			addInput(api.Step{Paste: string(b)})
		case "secret":
			v := a.getenv(ev.value)
			if v == "" {
				return nil, fail("--secret %s: the environment variable is unset or empty", ev.value)
			}
			flushBatch()
			b := &api.Batch{Steps: []api.Step{{Text: v, Secret: true}}}
			if !anyInput {
				t := true
				b.Require.HiddenInput = &t
			}
			steps = append(steps, doStep{batch: b})
		case "sleep":
			d, err := parseDuration(ev.value)
			if err != nil || d <= 0 {
				return nil, usage("--sleep %q: give a duration above 0", ev.value)
			}
			if batch != nil && d <= lim.MaxSleep.Std() && slept+d <= lim.MaxSleepTotal.Std() {
				addInput(api.Step{Sleep: api.Duration(d)})
				slept += d
				continue
			}
			flushBatch()
			steps = append(steps, doStep{isSleep: true, sleep: d})
		case "mouse":
			m, err := parseMouse(ev.value)
			if err != nil {
				return nil, usage("--mouse: %v", err)
			}
			addInput(m...)
		case "focus":
			switch ev.value {
			case "on", "in":
				addInput(api.Step{Focus: api.FocusIn})
			case "off", "out":
				addInput(api.Step{Focus: api.FocusOut})
			default:
				return nil, usage("--focus %q: expected on or off", ev.value)
			}
		case "resize":
			cols, rows, err := parseSize(ev.value)
			if err != nil {
				return nil, usage("--resize: %v", err)
			}
			flushBatch()
			steps = append(steps, doStep{cols: cols, rows: rows})
		case "within":
			d, err := parseDuration(ev.value)
			if err != nil || d <= 0 {
				return nil, usage("-w %q: give a duration above 0", ev.value)
			}
			n := len(steps)
			if batch != nil || n == 0 || !steps[n-1].isWait {
				return nil, usage("-w goes after the conditions of a step")
			}
			steps[n-1].within = d
		case "no-echo":
			curWait().noEcho = true
		case "icase":
			curWait().icase = true
		case "regex":
			curWait().regex = true
		default:
			if isCondFlag(ev.name) {
				w := curWait()
				w.events = append(w.events, ev)
			}
		}
	}
	flushBatch()
	for _, st := range steps {
		if st.isWait && len(st.events) == 0 {
			return nil, usage("--no-echo, --icase, and --regex go with conditions such as -m TEXT")
		}
	}
	return steps, nil
}

// lastLine keeps the last line of typed text, which is what an echo on the cursor's line can show.
func lastLine(s string) string {
	s = strings.TrimRight(s, "\r\n")
	if i := strings.LastIndexAny(s, "\r\n"); i >= 0 {
		s = s[i+1:]
	}
	for len(s) > 4096 {
		_, size := utf8.DecodeRuneInString(s)
		s = s[size:]
	}
	return s
}

// parseMouse reads BUTTON[:ACTION[:MODS]],X,Y (or the same separated by spaces). Without an action it is a click.
func parseMouse(s string) ([]api.Step, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
	if len(fields) != 3 {
		return nil, fmt.Errorf("%q: expected BUTTON[:ACTION[:MODS]],X,Y", s)
	}
	x, err1 := strconv.Atoi(fields[1])
	y, err2 := strconv.Atoi(fields[2])
	if err1 != nil || err2 != nil || x < 1 || y < 1 {
		return nil, fmt.Errorf("%q: X and Y are cells counting from 1", s)
	}
	parts := strings.Split(fields[0], ":")
	button := api.MouseButton(parts[0])
	switch parts[0] {
	case "up":
		button = api.MouseWheelUp
	case "down":
		button = api.MouseWheelDown
	}
	m := api.MouseStep{Button: button, X: x, Y: y}
	if len(parts) > 1 && parts[1] != "" {
		m.Action = api.MouseAction(parts[1])
	}
	if len(parts) > 2 {
		for _, c := range parts[2] {
			switch c {
			case 'c':
				m.Mods = append(m.Mods, api.ModCtrl)
			case 'a', 'm':
				m.Mods = append(m.Mods, api.ModAlt)
			case 's':
				m.Mods = append(m.Mods, api.ModShift)
			case 'd':
				m.Mods = append(m.Mods, api.ModSuper)
			default:
				return nil, fmt.Errorf("%q: modifiers are c, a, s, and d", s)
			}
		}
	}
	if len(parts) > 3 {
		return nil, fmt.Errorf("%q: expected BUTTON[:ACTION[:MODS]]", s)
	}
	wheel := strings.HasPrefix(string(button), "wheel")
	if m.Action != "" || wheel {
		return []api.Step{{Mouse: &m}}, nil
	}
	press, release := m, m
	press.Action, release.Action = api.MousePress, api.MouseRelease
	return []api.Step{{Mouse: &press}, {Mouse: &release}}, nil
}

// runDo runs the planned steps.
func (a *app) runDo(ctx context.Context, s wisp.Session, steps []doStep, g doGuards, timeout time.Duration,
	view *viewAfterFlags, jsonOut bool) error {
	var lastInput uint64
	var resizeSeq uint64
	sameSize := false
	firstBatch := true
	done := 0
	// statsFrom is the status before the input a condition step waits after, for --stats.
	var statsFrom *api.SessionInfo
	var statsAt time.Time
	stepFail := func(k int, err error) error {
		e := api.AsError(err)
		if e.Guard != "" || e.Class == api.ClassPrecondition {
			if jsonOut {
				_ = a.printJSONLine(map[string]any{"error": e, "step": k + 1, "done": done})
			} else {
				fmt.Fprintf(a.stdout, "guard %s %s step=%d done=%d\n", e.Guard, s.ID(), k+1, done)
			}
			return exitWith(exitGuard, "")
		}
		if jsonOut {
			_ = a.printJSONLine(map[string]any{"error": e, "step": k + 1, "done": done})
			return exitWith(exitCodeOf(e), "")
		}
		return exitWith(exitCodeOf(e), "%s (step=%d done=%d)", describeAPIError(e), k+1, done)
	}
	for k, st := range steps {
		switch {
		case st.batch != nil:
			b := *st.batch
			b.Require.Unattended = g.unattended
			b.Assistant = g.assistant
			if firstBatch {
				b.Require.InputSeq = g.inputSeq
				b.Require.ReplyTo = g.replyTo
				b.Require.Prompt = g.prompt
				firstBatch = false
			}
			if view.stats && statsFrom == nil {
				if info, err := s.Status(ctx); err == nil {
					statsFrom, statsAt = &info, time.Now()
				}
			}
			res, err := s.Input(ctx, b)
			if err != nil {
				return stepFail(k, err)
			}
			lastInput = res.InputSeq
			resizeSeq = 0
			sameSize = false
		case st.isSleep:
			t := time.NewTimer(st.sleep)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		case st.isWait:
			m := condMods{icase: st.icase, regex: st.regex, afterHit: g.afterHit}
			conds, err := buildConds(st.events, m)
			if err != nil {
				return err
			}
			if sameSize {
				if jsonOut {
					_ = a.printJSONLine(map[string]any{"session": s.ID(), "outcome": "met", "same_size": true})
				} else {
					fmt.Fprintf(a.stdout, "met same_size %s\n", s.ID())
				}
				sameSize = false
				done++
				continue
			}
			after := api.InputRef{}
			switch {
			case resizeSeq != 0:
				applyStart(conds, resizeSeq, after)
			case lastInput != 0:
				after = api.InputRef{Seq: lastInput}
				applyStart(conds, 0, after)
				if !st.noEcho {
					setTyped(conds, st.typed)
				}
			}
			hitsAfterInput(conds)
			vs, err := view.spec(resizeSeq, after)
			if err != nil {
				return err
			}
			d := timeout
			if st.within > 0 {
				d = st.within
			}
			if view.stats && statsFrom == nil {
				if info, err := s.Status(ctx); err == nil {
					statsFrom, statsAt = &info, time.Now()
				}
			}
			res, err := s.Wait(ctx, api.Until{Any: conds, Timeout: api.Duration(d), View: vs})
			if err != nil {
				return stepFail(k, err)
			}
			w := waited{s: s, res: res, conds: conds, stream: true, before: statsFrom, from: statsAt}
			statsFrom = nil
			if err := a.printWait(ctx, w, vs, view.numbers, jsonOut); err != nil {
				if !jsonOut {
					fmt.Fprintf(a.stdout, "step=%d done=%d\n", k+1, done)
				}
				return err
			}
		default:
			if g.unattended {
				if info, err := s.Status(ctx); err == nil && info.Clients != nil && info.Clients.Writer != nil {
					return stepFail(k, &api.Error{Class: api.ClassPrecondition, Code: api.CodeGuard, Guard: "unattended",
						Message: "a writer is attached"})
				}
			}
			same, seq, err := resize(ctx, s, st.cols, st.rows)
			if err != nil {
				return stepFail(k, err)
			}
			if same {
				if jsonOut {
					_ = a.printJSONLine(map[string]any{"session": s.ID(), "outcome": "same_size"})
				} else {
					fmt.Fprintf(a.stdout, "same size %s\n", s.ID())
				}
				sameSize = true
				resizeSeq = 0
			} else {
				resizeSeq = seq
				sameSize = false
			}
		}
		done++
	}
	return nil
}

// setTyped marks text conditions with what the input typed, so its echo is no match.
func setTyped(conds []api.Condition, typed string) {
	if typed == "" {
		return
	}
	for i := range conds {
		if len(conds[i].All) > 0 {
			setTyped(conds[i].All, typed)
			continue
		}
		c := &conds[i]
		if c.Kind() == api.CondText && !c.AfterInput.IsZero() {
			c.Typed = typed
		}
	}
}

// recordSpec builds a recording spec for a file: an absolute path, the format from the flag or the extension.
func recordSpec(file, format string, getwd func() (string, error)) (api.RecordingSpec, error) {
	var spec api.RecordingSpec
	if file != "" {
		p := file
		if !filepath.IsAbs(p) {
			wd, err := wd(getwd)
			if err != nil {
				return spec, err
			}
			p = filepath.Join(wd, p)
		}
		spec.Path = p
		if format == "" {
			switch strings.ToLower(filepath.Ext(p)) {
			case ".cast":
				format = "cast"
			case ".trace":
				format = "trace"
			default:
				return spec, usage("%s: give a .cast or .trace file, or --format", file)
			}
		}
	}
	switch format {
	case "", "cast":
		spec.Format = api.RecordCast
	case "trace":
		spec.Format = api.RecordTrace
	default:
		return spec, usage("--format %q: expected cast or trace", format)
	}
	return spec, nil
}
