package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn/startfile"
)

// startFlags are the options of start.
type startFlags struct {
	detached bool
	newSess  bool
	atomic   bool
	check    bool
	ifExists string
	jsonOut  bool
	// quiet prints nothing and asks nothing, for the launcher, which draws on the terminal meanwhile.
	quiet bool
	// record writes a start block from a login done by hand.
	record bool
}

func (a *app) startCommand() *cobra.Command {
	var sf startFlags
	cmd := &cobra.Command{
		Use:   "start [<id>...] | GROUP[/MEMBER] | --check [<id>] | --record ID [-- CMD...]",
		Short: "open a session from the start file and bring it to a known state",
		Long: `Runs the steps of the start block for <id> in a new session named <id>: each types something and waits for the
text that should follow, as 'do' does; then it attaches this terminal (a drawn attach). The steps may log in through
hops, start a dev server, or answer an installer. A step that fails stops the run: start says which step, where it is
in the file, and what the session showed. Without <id>, it lists the ids and groups the file has.

Several ids start one after another, and none is attached: each says when it is ready, and start prints the
sessions' ids and exits with the code of the first that failed. A session that runs already is kept, and its steps
do not run again.

The steps live in $XDG_CONFIG_HOME/wisp/start (by default ~/.config/wisp/start; ` + "%[1]sSTART" + ` names another file,
empty reads none). start refuses the file when another user owns it or group or others may write it, since its steps
type into your sessions. The format:

  steps jump
      send     ssh jump.example.com
      expect   me@jump:~$

  start db1 db2 db*
      use      jump
      send     ssh %%i.internal
      expect(30s) me@%%i:~$
      fail     me@jump:~$

  group dev
      script   bar.lua
      allow    type=prompt
      members  db1
      later    db*

blocks: 'start ID...' (ids or patterns; %%i is the id), 'steps NAME [P | P=DEFAULT]...', 'use NAME [ARG]...', 'group
NAME ID...' on one line (ids started together, detached), and 'group NAME' with settings under it (a group the server
keeps). inputs: send, type, paste, keys, secret [$VAR], ask. checks, each with an optional (DUR) and (re): expect, or,
gone, settle, ended [STATUS]. 'when TEXT' answers a question that only sometimes comes with the input indented under
it. settings: command, dir, size, timeout, fail, nofail. A secret's variable is left out of the session's
environment; an unset one is asked on the terminal without echo.

'start GROUP' declares the group (its scripts, read relative to the file, become its extensions), starts its members
through their start blocks as GROUP/MEMBER, and attaches to it (-d: detached). When the group exists it is kept and
only the members that do not run start; --if-exists replace removes it and its sessions first. 'start GROUP/MEMBER'
starts one member, listed or matching a later pattern.

exit codes: 0 done; 1 a failure text stopped the run, or the program ended with another status; 2 bad arguments or
a broken file; 3 a check timed out; 4 the session ended; 5 nothing was typed for safety (a guard refused the input).
Once attached, start exits as attach does.

--record ID starts COMMAND (default $SHELL) attached and records what you do, passwords left out: log in by hand,
then press the detach key. start then shows the block it made (an expect of each prompt, then what you typed, a
secret for hidden input) and asks before appending it to the file. A line typed while the terminal hid input, at a
password-like prompt without echo, or without any echo becomes a secret step, never typed text. Keys typed inside a
full-screen program are taken as typed, so do not type passwords there while recording. In a terminal, a failed step
offers to attach, to edit the file at the step's line, or to stop the session.`,
		Example: `  wisp start db3
  wisp start --check db3
  APP_PW=$(pass show app) wisp start -A db1 db2 web
  wisp start dev -d`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runStart(cmd.Context(), cmd, args, sf)
		},
	}
	cmd.Long = fmt.Sprintf(cmd.Long, a.prefix)
	f := cmd.Flags()
	f.BoolVarP(&sf.detached, "detached", "d", false, "do not attach; print the session's id")
	f.BoolVar(&sf.newSess, "new", false, "another session even if one has the name: ID-2")
	f.BoolVarP(&sf.atomic, "atomic", "A", false, "when a start fails, stop every session this run opened and start no more")
	f.BoolVar(&sf.check, "check", false, "read the file and report every problem; with an id, print its steps")
	f.StringVar(&sf.ifExists, "if-exists", "", "for a group: keep (default) or replace")
	f.BoolVarP(&sf.jsonOut, "json", "j", false, "print structured JSON output (without attaching)")
	f.BoolVar(&sf.record, "record", false, "start ID (COMMAND after --, default $SHELL) attached, and write its block from what you do")
	return cmd
}

func (a *app) runStart(ctx context.Context, cmd *cobra.Command, args []string, sf startFlags) error {
	if sf.record {
		dash := cmd.ArgsLenAtDash()
		ids, argv := args, []string(nil)
		if dash >= 0 {
			ids, argv = args[:dash], args[dash:]
		}
		if len(ids) != 1 || sf.check || sf.detached || sf.jsonOut {
			return usage("--record takes one id, and not --check, -d, or -j")
		}
		return a.recordStart(ctx, cmd, ids[0], argv)
	}
	switch sf.ifExists {
	case "", "keep", "replace":
	default:
		return usage("--if-exists %q: expected keep or replace", sf.ifExists)
	}
	file, err := a.loadStartFile(cmd)
	if err != nil {
		return err
	}
	if file == nil {
		return fail("no start file to read (%sSTART is empty, or HOME is not set)", a.prefix)
	}
	if sf.check {
		if len(args) > 1 {
			return usage("--check takes at most one id")
		}
		return a.checkStart(file, args, sf.jsonOut)
	}
	if len(args) == 0 {
		return a.listStart(file, sf.jsonOut)
	}
	if sf.jsonOut {
		sf.detached = true
	}
	if len(args) == 1 {
		name, member, _ := strings.Cut(args[0], "/")
		if b := file.GroupFor(name); b != nil && b.Object {
			return a.startGroup(ctx, cmd, file, name, member, sf)
		}
	}
	if sf.ifExists != "" {
		return usage("--if-exists goes with a group")
	}
	return a.startIDs(ctx, cmd, args, sf, file)
}

// startFilePath is $XDG_CONFIG_HOME/wisp/start, or the file the START variable names; empty when there is none.
func (a *app) startFilePath() (path string, given bool) {
	if v, ok := a.lookup(a.prefix + "START"); ok {
		return v, v != ""
	}
	cfg := a.defaultConfigPath()
	if cfg == "" {
		return "", false
	}
	return filepath.Join(filepath.Dir(cfg), "start"), false
}

// loadStartFile reads and parses the start file, refused when others may change it; nil when there is none to read.
// A missing default file is an empty one.
func (a *app) loadStartFile(_ *cobra.Command) (*startfile.File, error) {
	path, given := a.startFilePath()
	if path == "" {
		return nil, nil
	}
	text, err := readTrusted(path, "its steps type into your sessions")
	if errors.Is(err, fs.ErrNotExist) && !given {
		return startfile.Parse(path, ""), nil
	}
	if err != nil {
		return nil, err
	}
	return startfile.Parse(path, text), nil
}

// readTrusted reads a file of at most 1 MiB that only its owner, this user, may change.
func readTrusted(path, why string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "", fail("%v", err)
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return "", fail("%v", err)
	}
	if runtime.GOOS != "windows" {
		if !ownedByMe(st) {
			return "", fail("%s: refused, because another user owns it: %s", path, why)
		}
		if st.Mode().Perm()&0o022 != 0 {
			return "", fail("%s: refused, because group or others may write it: %s ('chmod go-w %s' if it is yours)",
				path, why, path)
		}
	}
	if st.Size() > 1<<20 {
		return "", fail("%s: larger than 1 MiB", path)
	}
	b := make([]byte, st.Size())
	n, err := fh.Read(b)
	if err != nil && st.Size() > 0 {
		return "", fail("%s: %v", path, err)
	}
	return string(b[:n]), nil
}

func (a *app) listStart(file *startfile.File, jsonOut bool) error {
	entries := file.Entries()
	if jsonOut {
		ids, groups := []string{}, []string{}
		for _, e := range entries {
			if e.Group {
				groups = append(groups, e.ID)
			} else {
				ids = append(ids, e.ID)
			}
		}
		return a.printJSON(map[string]any{"path": file.Path, "ids": ids, "groups": groups})
	}
	if len(entries) == 0 {
		fmt.Fprintf(a.stderr, "%s: %s: no start blocks yet\n", a.name, file.Path)
		return nil
	}
	for _, e := range entries {
		if e.Group {
			fmt.Fprintf(a.stdout, "%s\t(group)\n", e.ID)
		} else {
			fmt.Fprintln(a.stdout, e.ID)
		}
	}
	return nil
}

// checkStart reports the file's problems and notes, or with an id, prints the steps as they would run.
func (a *app) checkStart(file *startfile.File, args []string, jsonOut bool) error {
	var problems, notes []string
	for _, p := range file.Problems() {
		problems = append(problems, fmt.Sprintf("%s:%d: %s", file.Path, p.Line, p.Text))
	}
	var plan *startfile.Plan
	if len(args) == 1 {
		p, err := file.Plan(args[0])
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			plan = p
			notes = append(notes, p.Notes...)
		}
	} else {
		for _, e := range file.Entries() {
			if e.Group {
				continue
			}
			if p, err := file.Plan(e.ID); err == nil {
				notes = append(notes, p.Notes...)
			}
		}
	}
	slices.Sort(problems)
	problems = slices.Compact(problems)
	slices.Sort(notes)
	notes = slices.Compact(notes)
	if jsonOut {
		out := map[string]any{"path": file.Path, "blocks": len(file.Blocks), "problems": nonNil(problems),
			"notes": nonNil(notes)}
		if plan != nil {
			out["plan"] = plan
		}
		if err := a.printJSON(out); err != nil {
			return err
		}
	} else {
		for _, p := range problems {
			fmt.Fprintln(a.stderr, p)
		}
		for _, n := range notes {
			fmt.Fprintf(a.stderr, "note: %s\n", n)
		}
		if plan != nil {
			a.printPlan(file, plan)
		} else if len(problems) == 0 {
			s := "s"
			if len(file.Blocks) == 1 {
				s = ""
			}
			fmt.Fprintf(a.stdout, "%s: %d block%s, no problems\n", file.Path, len(file.Blocks), s)
		}
	}
	if len(problems) > 0 {
		return exitWith(exitError1, "")
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// printPlan prints the steps of a plan as they will run, one per line with where it comes from.
func (a *app) printPlan(file *startfile.File, p *startfile.Plan) {
	fmt.Fprintf(a.stdout, "%s (%s:%d), %d steps:\n", p.ID, file.Path, p.BlockLine, len(p.Steps))
	if len(p.Command) > 0 {
		fmt.Fprintf(a.stdout, "  command  %s\n", strings.Join(p.Command, " "))
	}
	if p.Dir != "" {
		fmt.Fprintf(a.stdout, "  dir      %s\n", p.Dir)
	}
	if p.Cols > 0 {
		fmt.Fprintf(a.stdout, "  size     %dx%d\n", p.Cols, p.Rows)
	}
	for n, s := range p.Steps {
		o := p.Origins[s.Origin]
		line := fmt.Sprintf("  %4d  %-7s  %s", o.Line, s.Kind, stepText(s))
		if s.Check() {
			line += "   (" + formatDuration(s.Timeout) + ")"
		} else if n+1 == len(p.Steps) || !p.Steps[n+1].Check() {
			line += "   (no check: pauses)"
		}
		if o.Block != "" {
			line += "   in " + o.Block
			for at, first := o.Parent, true; at >= 0; first = false {
				sep := ","
				if first {
					sep = ", used at"
				}
				line += fmt.Sprintf("%s line %d", sep, p.Origins[at].Line)
				at = p.Origins[at].Parent
			}
		}
		fmt.Fprintln(a.stdout, line)
	}
}

func patternText(p startfile.Pattern) string {
	switch {
	case p.Regex && p.ICase:
		return "(re, icase) " + p.Text
	case p.Regex:
		return "(re) " + p.Text
	case p.ICase:
		return "(icase) " + p.Text
	}
	return p.Text
}

func stepText(s startfile.Step) string {
	switch s.Kind {
	case startfile.StepSecret:
		if s.Text != "" {
			return "$" + s.Text
		}
		return "(asks you)"
	case startfile.StepAsk:
		return "(asks you)"
	case startfile.StepExpect, startfile.StepGone:
		var alts []string
		for _, p := range s.Alts {
			alts = append(alts, patternText(p))
		}
		return strings.Join(alts, "  or  ")
	case startfile.StepSettle:
		return formatDuration(s.Settle)
	case startfile.StepEnded:
		if s.Status != nil {
			return fmt.Sprintf("(exit status %d)", *s.Status)
		}
		return "(the program ends)"
	}
	return s.Text
}

// starter runs the steps of start blocks and remembers what it opened, for --atomic.
type starter struct {
	a       *app
	cmd     *cobra.Command
	svc     wisp.Service
	file    *startfile.File
	sf      startFlags
	opened  []wisp.Session
	secrets map[string]string
	// failed is the step that stopped the last run, for the offer after it.
	failed *startfile.StepError
}

func (a *app) newStarter(ctx context.Context, cmd *cobra.Command, file *startfile.File, sf startFlags) (*starter, error) {
	svc, err := a.service(ctx)
	if err != nil {
		return nil, err
	}
	return &starter{a: a, cmd: cmd, svc: svc, file: file, sf: sf, secrets: map[string]string{}}, nil
}

// one starts id (as member of group when given) unless it runs already, and runs its steps in a session it opened.
func (st *starter) one(ctx context.Context, id, group, member string) (wisp.Session, error) {
	a := st.a
	plan, err := st.file.Plan(id)
	if err != nil {
		return nil, usage("%v", err)
	}
	dir, err := wd(a.cfg.Getwd)
	if err != nil {
		return nil, err
	}
	shell := a.shell()
	ro := startfile.RunOptions{Shell: shell, Dir: dir, Logger: a.log, Secret: st.secret, Ask: st.ask,
		Unattended: group != ""}
	if term := a.terminal(); term != nil {
		if c, r, err := term.Size(); err == nil && c > 0 && r > 0 {
			ro.Cols, ro.Rows = min(c, api.MaxCols), min(r, api.MaxRows)
		}
	}
	ro.Env = a.programEnv(false, nil)
	ro.Env = slices.DeleteFunc(ro.Env, func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		return slices.Contains(plan.Secrets, name)
	})
	spec := api.Spec{Name: id, IfExists: api.IfExistsKeep, Cols: ro.Cols, Rows: ro.Rows,
		Program: api.Program{Argv: plan.Command, Dir: plan.Dir, Env: ro.Env}}
	if len(spec.Program.Argv) == 0 {
		spec.Program.Argv = shell
	}
	if spec.Program.Dir == "" {
		spec.Program.Dir = dir
	}
	if plan.Cols > 0 {
		spec.Cols, spec.Rows = plan.Cols, plan.Rows
	}
	if group != "" {
		spec.Name, spec.Group, spec.Member = "", group, member
	}
	if st.sf.newSess {
		spec.IfExists = api.IfExistsSuffix
	}
	s, created, err := startCreated(ctx, st.svc, spec)
	if err != nil {
		return nil, err
	}
	if !created {
		if !st.sf.quiet {
			fmt.Fprintf(a.stderr, "%s: %s runs already\n", a.name, id)
		}
		return s, nil
	}
	st.opened = append(st.opened, s)
	if !st.sf.jsonOut && !st.sf.quiet {
		fmt.Fprintf(a.stderr, "%s: starting %s\n", a.name, id)
	}
	ro.Session = s
	if _, err := startfile.Run(ctx, st.svc, plan, ro); err != nil {
		return s, st.stepFailed(id, err)
	}
	if !st.sf.jsonOut && !st.sf.quiet {
		fmt.Fprintf(a.stderr, "%s: %s is ready\n", a.name, id)
	}
	return s, nil
}

// startCreated starts spec, reporting whether it started a session rather than finding a running one.
func startCreated(ctx context.Context, svc wisp.Service, spec api.Spec) (wisp.Session, bool, error) {
	if c, ok := svc.(wisp.Creator); ok {
		return c.StartCreated(ctx, spec)
	}
	keep := spec.IfExists == api.IfExistsKeep
	if keep {
		spec.IfExists = api.IfExistsFail
	}
	s, err := svc.Start(ctx, spec)
	if e, ok := errors.AsType[*api.Error](err); ok && e.Code == api.CodeExists && keep {
		ref := spec.Name
		if spec.Group != "" {
			ref = spec.Group + "/" + spec.Member
		}
		id, rerr := svc.Resolve(ctx, ref)
		if rerr != nil {
			return nil, false, err
		}
		return svc.Session(id), false, nil
	}
	return s, err == nil, err
}

// stepFailed reports a failed step with what the session showed, and returns the exit code's error.
func (st *starter) stepFailed(id string, err error) error {
	a := st.a
	se, ok := errors.AsType[*startfile.StepError](err)
	if !ok {
		return err
	}
	st.failed = se
	if st.sf.quiet {
		return exitWith(st.stepCode(se), "")
	}
	fmt.Fprintf(a.stderr, "%s: %s: %s:%v\n", a.name, id, st.file.Path, strings.TrimPrefix(se.Error(), "line "))
	if screen := strings.TrimRight(se.Screen, "\n "); screen != "" {
		fmt.Fprintf(a.stderr, "the session showed:\n%s\n", screen)
	}
	return exitWith(st.stepCode(se), "")
}

// stepCode is the exit code of a failed step.
func (st *starter) stepCode(se *startfile.StepError) int {
	if e, ok := errors.AsType[*api.Error](se.Err); ok {
		return exitCodeOf(e)
	}
	switch se.Outcome {
	case "timeout":
		return exitTimeout
	case "ended", "gone":
		return exitEnded
	}
	return exitError1
}

// undo stops and removes what this run opened, for --atomic.
func (st *starter) undo(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, s := range st.opened {
		_ = s.Stop(ctx, api.StopOptions{})
		_ = s.Remove(ctx, api.RemoveOptions{Force: true})
		fmt.Fprintf(st.a.stderr, "%s: stopped %s (--atomic)\n", st.a.name, s.ID())
	}
}

// secret returns a secret step's value: the variable's, or asked once per run on the terminal without echo.
func (st *starter) secret(ctx context.Context, name string) (string, error) {
	if name != "" {
		if v, ok := st.a.lookup(name); ok && v != "" {
			return v, nil
		}
		if v, ok := st.secrets[name]; ok {
			return v, nil
		}
	}
	if st.sf.quiet {
		return "", fail("a secret step needs %s set; it cannot ask while the launcher draws", "$"+name)
	}
	prompt := "password: "
	if name != "" {
		prompt = "$" + name + " (not set): "
	}
	v, err := st.a.promptLine(ctx, prompt, false)
	if err != nil {
		return "", err
	}
	if name != "" {
		st.secrets[name] = v
	}
	return v, nil
}

func (st *starter) ask(ctx context.Context) (string, error) {
	if st.sf.quiet {
		return "", fail("an ask step cannot ask while the launcher draws")
	}
	return st.a.promptLine(ctx, "answer: ", true)
}

// promptLine asks for one line on the terminal, echoed or not.
func (a *app) promptLine(ctx context.Context, prompt string, echo bool) (string, error) {
	term := a.terminal()
	if term == nil {
		return "", fail("a step asks for input, which needs a terminal (set the variable instead)")
	}
	con := io.Writer(term)
	if a.con != nil {
		con = a.con
	}
	restore, err := term.MakeRaw()
	if err != nil {
		return "", err
	}
	defer restore()
	fmt.Fprint(con, prompt)
	var line []byte
	inEscape := false
	buf := make([]byte, 4096)
	for {
		// A read the prompt gives up on stays with the key reader, so the keys typed next reach whoever reads next.
		n, err := a.readKeys(ctx, term, buf)
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprint(con, "\r\n")
			}
			return "", err
		}
		for _, b := range buf[:n] {
			// Escape sequences (arrow keys, function keys) are not part of an answer: drop them up to their final byte.
			if inEscape {
				if b >= 0x40 && b <= 0x7e && b != '[' && b != 'O' {
					inEscape = false
				}
				continue
			}
			switch b {
			case 0x1b:
				inEscape = true
			case '\r', '\n':
				fmt.Fprint(con, "\r\n")
				return string(line), nil
			case 3:
				fmt.Fprint(con, "^C\r\n")
				return "", exitWith(130, "")
			case 0x7f, 8:
				if len(line) > 0 {
					line = line[:len(line)-1]
					if echo {
						fmt.Fprint(con, "\b \b")
					}
				}
			default:
				if b >= 0x20 {
					line = append(line, b)
					if echo {
						_, _ = con.Write([]byte{b})
					}
				}
			}
		}
	}
}

// startIDs starts ids one after another; one id in a terminal is attached afterwards.
func (a *app) startIDs(ctx context.Context, cmd *cobra.Command, ids []string, sf startFlags, file *startfile.File) error {
	if file == nil {
		var err error
		if file, err = a.loadStartFile(cmd); err != nil {
			return err
		}
		if file == nil {
			return fail("no start file to read")
		}
	}
	// The one-line 'group NAME ID...' starts its ids together.
	if len(ids) == 1 {
		for _, b := range file.Blocks {
			if b.Kind == startfile.KindGroup && !b.Object && len(b.Names) > 1 && b.Names[0] == ids[0] {
				ids = b.Names[1:]
				sf.detached = true
			}
		}
	}
	st, err := a.newStarter(ctx, cmd, file, sf)
	if err != nil {
		return err
	}
	term := a.terminal()
	attach := len(ids) == 1 && !sf.detached && term != nil
	// A block that waits for its program to end leaves nothing to attach to.
	if attach {
		if p, err := file.Plan(ids[0]); err == nil && len(p.Steps) > 0 && p.Steps[len(p.Steps)-1].Kind == startfile.StepEnded {
			attach = false
		}
	}
	var first error
	var results []map[string]any
	var started []wisp.Session
	for _, id := range ids {
		s, err := st.one(ctx, id, "", "")
		res := map[string]any{"id": id, "code": codeOf(err)}
		if s != nil {
			res["session"] = s.ID()
			started = append(started, s)
		}
		results = append(results, res)
		if err != nil && first == nil {
			first = err
			if sf.atomic {
				st.undo(ctx)
				break
			}
		}
	}
	if attach && first == nil {
		f := attachFlags{}
		return a.attachTo(ctx, cmd, started[0], &f, term)
	}
	if attach && st.failed != nil && len(started) == 1 && !sf.atomic {
		return a.offerAfterFailure(ctx, cmd, st, started[0], first)
	}
	if sf.jsonOut {
		if err := a.printJSON(map[string]any{"results": results}); err != nil {
			return err
		}
	} else if !sf.quiet {
		for _, s := range started {
			fmt.Fprintln(a.stdout, s.ID())
		}
	}
	return first
}

// startGroup declares a group block's group, starts its members, and attaches to it.
func (a *app) startGroup(ctx context.Context, cmd *cobra.Command, file *startfile.File, name, member string,
	sf startFlags) error {
	base := filepath.Dir(file.Path)
	read := func(p string) (string, error) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		return readTrusted(p, "it runs in your views")
	}
	gp, err := file.Group(name, a.shell(), read)
	if err != nil {
		return usage("%v", err)
	}
	members := gp.Start
	if member != "" {
		if !file.GroupFor(name).Group.Takes(member) {
			return usage("%s is not a member of group %s, listed or matching a later pattern", member, name)
		}
		members = []string{member}
	}
	st, err := a.newStarter(ctx, cmd, file, sf)
	if err != nil {
		return err
	}
	svc := st.svc
	if err := requireFeatures(ctx, svc, gp.Requires); err != nil {
		return err
	}
	_, gerr := svc.Group(ctx, name)
	exists := gerr == nil
	declared := false
	if exists && sf.ifExists == "replace" {
		if err := svc.DeleteGroup(ctx, name, api.RemoveOptions{Force: true}); err != nil {
			return err
		}
		exists = false
	}
	if !exists {
		if _, err := svc.PutGroup(ctx, name, gp.Spec); err != nil {
			return err
		}
		declared = true
	}
	var first error
	var results []map[string]any
	for _, m := range members {
		s, err := st.one(ctx, m, name, m)
		res := map[string]any{"id": name + "/" + m, "code": codeOf(err)}
		if s != nil {
			res["session"] = s.ID()
		}
		results = append(results, res)
		if err != nil && first == nil {
			first = err
			if sf.atomic {
				st.undo(ctx)
				if declared {
					_ = svc.DeleteGroup(context.WithoutCancel(ctx), name, api.RemoveOptions{Force: true})
				}
				break
			}
		}
	}
	term := a.terminal()
	if first == nil && !sf.detached && term != nil {
		cfg, err := a.config(cmd)
		if err != nil {
			return err
		}
		o, err := a.drawnOptions(cmd, &attachFlags{}, cfg)
		if err != nil {
			return err
		}
		o.Group, o.Front = name, member
		return a.drawnAttach(ctx, cmd, o, term)
	}
	if sf.jsonOut {
		if err := a.printJSON(map[string]any{"group": name, "results": results}); err != nil {
			return err
		}
	} else if !sf.quiet {
		for _, r := range results {
			if id, ok := r["session"]; ok {
				fmt.Fprintln(a.stdout, id)
			}
		}
	}
	return first
}

// doUse runs the steps of the start file's block name in a session that runs already ('do --use').
func (a *app) doUse(ctx context.Context, cmd *cobra.Command, ref, name string, args []string, timeout time.Duration,
	unattended bool) error {
	file, err := a.loadStartFile(cmd)
	if err != nil {
		return err
	}
	if file == nil {
		return fail("no start file to read (%sSTART is empty, or HOME is not set)", a.prefix)
	}
	s, err := a.session(ctx, ref)
	if err != nil {
		return err
	}
	info, err := s.Status(ctx)
	if err != nil {
		return err
	}
	id := info.Name
	if id == "" {
		id = string(info.ID)
	}
	plan, err := file.PlanUse(name, args, id, timeout)
	if err != nil {
		return usage("%v", err)
	}
	st, err := a.newStarter(ctx, cmd, file, startFlags{detached: true})
	if err != nil {
		return err
	}
	ro := startfile.RunOptions{Session: s, Logger: a.log, Secret: st.secret, Ask: st.ask, Unattended: unattended}
	if _, err := startfile.Run(ctx, st.svc, plan, ro); err != nil {
		return st.stepFailed(name, err)
	}
	return nil
}

// offerAfterFailure asks what to do after a step failed in a terminal: attach to the session, edit the file at the
// step's line, stop the session, or quit with the failure's code.
func (a *app) offerAfterFailure(ctx context.Context, cmd *cobra.Command, st *starter, s wisp.Session, failure error) error {
	line := st.failed.Origin.Line
	for {
		answer, err := a.promptLine(ctx, fmt.Sprintf("a attach, e edit line %d, s stop the session, q quit [q]: ", line), true)
		if err != nil {
			return failure
		}
		switch strings.TrimSpace(answer) {
		case "a":
			return a.attachTo(ctx, cmd, s, &attachFlags{}, a.terminal())
		case "e":
			ed := a.editor("")
			if ed == "" {
				fmt.Fprintf(a.stderr, "%s: no editor found: set %sEDITOR, VISUAL, or EDITOR\n", a.name, a.prefix)
				continue
			}
			fields := strings.Fields(ed)
			c := exec.CommandContext(ctx, fields[0], append(fields[1:], fmt.Sprintf("+%d", line), st.file.Path)...)
			c.Stdin, c.Stdout, c.Stderr = a.stdin, a.stdout, a.stderr
			c.Env = a.childEnv()
			if err := c.Run(); err != nil {
				fmt.Fprintf(a.stderr, "%s: the editor failed: %v\n", a.name, err)
			}
			return failure
		case "s":
			sctx := context.WithoutCancel(ctx)
			_ = s.Stop(sctx, api.StopOptions{})
			if err := s.Remove(sctx, api.RemoveOptions{Force: true}); err != nil {
				fmt.Fprintf(a.stderr, "%s: %v\n", a.name, err)
			}
			return failure
		case "", "q":
			return failure
		}
	}
}
