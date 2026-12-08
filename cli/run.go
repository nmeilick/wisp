package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
)

// wd returns the working directory through the injected function.
func wd(getwd func() (string, error)) (string, error) {
	if getwd == nil {
		getwd = os.Getwd
	}
	d, err := getwd()
	if err != nil {
		return "", fail("finding the working directory: %v", err)
	}
	return d, nil
}

// terminalVars describe the user's own terminal; a session's program runs in wisp's terminal instead.
var terminalVars = []string{"TERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "TERM_SESSION_ID", "COLORTERM", "TMUX",
	"TMUX_PANE", "STY", "WINDOW", "VTE_VERSION", "KONSOLE_VERSION", "ITERM_SESSION_ID", "WT_SESSION", "COLUMNS", "LINES"}

// programEnv is the environment 'run' gives a program: this command's environment without the variables of the
// user's terminal and of wisp's own client settings, plus -E entries.
func (a *app) programEnv(clean bool, extra []string) []string {
	var env []string
	if !clean {
		environ := a.cfg.Environ
		if environ == nil {
			environ = os.Environ
		}
		drop := map[string]bool{}
		for _, v := range terminalVars {
			drop[v] = true
		}
		for _, v := range []string{"SOCKET", "CONFIG", "TOKEN", "TOKENS", "SESSION"} {
			drop[a.prefix+v] = true
		}
		// The caller's credentials (its tokens, a session's SELF) stay with the caller.
		for _, e := range session.ScrubEnv(environ(), a.prefix) {
			name, _, ok := strings.Cut(e, "=")
			if !ok || name == "" || drop[name] {
				continue
			}
			env = append(env, e)
		}
	}
	// -E entries replace inherited ones of the same name.
	if len(extra) > 0 {
		set := map[string]bool{}
		for _, e := range extra {
			name, _, _ := strings.Cut(e, "=")
			set[name] = true
		}
		kept := env[:0]
		for _, e := range env {
			name, _, _ := strings.Cut(e, "=")
			if !set[name] {
				kept = append(kept, e)
			}
		}
		env = append(kept, extra...)
	}
	return env
}

// runFlags are the flags of run.
type runFlags struct {
	name         string
	size         string
	dir          string
	env          []string
	cleanEnv     bool
	scrollback   string
	detachedIdle time.Duration
	maxLifetime  time.Duration
	record       bool
	recordFormat string
	recordFile   string
	recordInput  bool
	recordMax    time.Duration
	passwords    bool
	recSecrets   string
	recSealKey   string
	alerts       []string
	noDefAlerts  bool
	ifExists     string
	group        string
	member       string
	meta         []string
	lease        bool
	clipboard    bool
	selfMeta     []string
	assistYield  string
	assistQuiet  time.Duration
	assistWait   time.Duration
	attach       bool
	att          attachFlags
	lock         bool
	over         string
	title        string
	backdrop     string
	grab         string
}

func (a *app) runCommand() *cobra.Command {
	var rf runFlags
	var w waitFlags
	idleFlag := durationFlag{d: &rf.detachedIdle}
	lifeFlag := durationFlag{d: &rf.maxLifetime}
	recMaxFlag := durationFlag{d: &rf.recordMax}
	quietFlag := durationFlag{d: &rf.assistQuiet}
	assistWaitFlag := durationFlag{d: &rf.assistWait}
	cmd := &cobra.Command{
		Use:   "run [options] [--] <cmd...>",
		Short: "start a session and print its id",
		Long: `Runs <cmd...> in a new emulated terminal and prints the new session's id. The program runs in your current
directory with your environment, without the variables that describe your own terminal (TERM_PROGRAM, TMUX, STY, ...);
TERM is wisp's. The session keeps running after this command exits: 'stop' ends it, 'remove' forgets it.

With conditions (see '` + "wisp help conditions" + `'), run prints the id and then waits as 'wait' does, from the program's
first byte, and exits as 'wait' does; when the wait fails, the session keeps running.

With --over, the new session is a box: a drawn attach of SESSION shows it over that session, and it is an ordinary
session otherwise. run prints the box's id, waits until the box's program has ended, removes the box, and prints one
line:

  ended <id> exit=N held=yes|no shown=yes|no
  stopped <id> reason=unseen|under|stopped held=yes|no shown=yes|no
  lost <id>

held says that a client typed into the box, shown that one showed it. -t stops the box when it was not held (shown,
with --grab never) within DUR. The exit code is the program's own when it ended by itself in a box that was held, 3
for reason=unseen, and 4 otherwise. Interrupted, run stops the box first.

A name works wherever an id does: 1 to 64 letters, digits, '.', '_', and '-', starting with a letter or digit, not
all digits. While a running session has the name, run fails unless --if-exists says otherwise. An ended session
with the name gives it up to the new one and stays, unnamed, under its number.

--lock locks the session from its start with a new token of role own, which run prints once on stderr ("token"
in the JSON): other processes of yours then reach the session only with it, through ` + a.prefix + "TOKEN" + ` (or several in
` + a.prefix + "TOKENS" + `). Group members and leased sessions cannot be locked.

Alerts watch the session from its first byte: those --alert gives, and the [alerts] of the config file unless
--no-default-alerts.`,
		Example: `  wisp run vim
  wisp run -m 'Listening on' -t 1m -- npm start
  wisp run -a htop
  wisp run -n build --if-exists replace -s 120x40 -- make -j8
  wisp run -n agent --alert 'approve=Do you want to proceed?' -- ./agent
  wisp run --over agent --title 'confirm deploy' -t 10m -- ./confirm`,
		Args: minArgs(1, "the command to run"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.doRun(cmd, args, &rf, &w)
		},
	}
	f := cmd.Flags()
	f.SetInterspersed(false)
	f.StringVarP(&rf.name, "name", "n", "", "name the session")
	f.StringVarP(&rf.size, "size", "s", "", "terminal size WxH (default 120x40; "+a.prefix+"SIZE, [run] size)")
	f.StringVarP(&rf.dir, "cwd", "C", "", "working directory (default: the current one)")
	f.StringArrayVarP(&rf.env, "env", "E", nil, "set an environment variable K=V (K= sets it empty)")
	f.BoolVar(&rf.cleanEnv, "clean-env", false, "start with an empty environment plus the -E entries")
	f.StringVar(&rf.scrollback, "scrollback", "", "history memory in bytes, or with K, M, or G ("+a.prefix+"SCROLLBACK)")
	f.Var(&idleFlag, "detached-idle", "stop after DUR without a viewer or writer attached")
	f.Var(&lifeFlag, "max-lifetime", "stop DUR after the program started")
	f.BoolVarP(&rf.record, "record", "r", false, "record from the first byte into the server's recording directory")
	f.StringVar(&rf.recordFormat, "record-format", "", "with -r or --record-file: cast (default) or trace")
	f.StringVar(&rf.recordFile, "record-file", "", "record from the first byte into FILE (.cast or .trace)")
	f.BoolVar(&rf.recordInput, "record-input", false, "with -r or --record-file: record input in a cast too")
	f.Var(&recMaxFlag, "record-max", "with -r or --record-file: stop recording after DUR")
	f.BoolVar(&rf.passwords, "passwords", false, "with -r or --record-file: record every line as typed, unmarked")
	f.StringVar(&rf.recSecrets, "record-secrets", "", "with -r or --record-file: mark (default), seal, or drop suspected secrets")
	f.StringVar(&rf.recSealKey, "record-seal-key", "", "with -r or --record-file: seal suspected secrets to this public key (or key file)")
	f.StringArrayVar(&rf.alerts, "alert", nil, "watch for TEXT under NAME (NAME=TEXT)")
	f.BoolVar(&rf.noDefAlerts, "no-default-alerts", false, "leave out the config file's alerts")
	f.StringVar(&rf.ifExists, "if-exists", "", "when a running session has the name: fail, keep, replace, or suffix")
	f.StringVar(&rf.group, "group", "", "make the session a member of group G")
	f.StringVar(&rf.member, "member", "", "with --group: the member's name (default: the program's name)")
	f.StringArrayVar(&rf.meta, "meta", nil, "caller metadata K=V")
	f.BoolVar(&rf.lease, "lease", false, "print the id and keep the session alive only while this command runs")
	f.BoolVar(&rf.clipboard, "clipboard", false, "let the program's clipboard writes (OSC 52) reach attached terminals")
	f.StringSliceVar(&rf.selfMeta, "self-meta", nil, "let the program set these meta keys of its own session")
	f.StringVar(&rf.assistYield, "assistant-yield", "", "assistant input waits for people: writer (default), typing, or off")
	f.Var(&quietFlag, "assistant-quiet", "assistant input waits DUR after a person typed (default 2s)")
	f.Var(&assistWaitFlag, "assistant-wait", "assistant input waits at most DUR for people, then fails (default 0)")
	f.BoolVarP(&rf.attach, "attach", "a", false, "attach this terminal to the session instead of printing its id")
	f.BoolVar(&rf.lock, "lock", false, "lock the session with a new own token, printed once (feature locks)")
	f.StringVar(&rf.over, "over", "", "start the session as a box drawn over SESSION, and wait until it ends")
	f.StringVar(&rf.title, "title", "", "with --over: the text on the box's border")
	f.StringVar(&rf.backdrop, "backdrop", "", "with --over: how SESSION shows while the box has the keys: frozen or live")
	f.StringVar(&rf.grab, "grab", "", "with --over: when the box takes the keys: pause (default), now, or never")
	rf.att.define(f, false)
	w.define(cmd, true, false)
	f.BoolVarP(&w.jsonOut, "json", "j", false, "print the session as JSON (with the wait's result under \"wait\")")
	return cmd
}

func (a *app) doRun(cmd *cobra.Command, args []string, rf *runFlags, w *waitFlags) error {
	ctx := cmd.Context()
	if args[0] == "--" {
		args = args[1:]
		if len(args) == 0 {
			return usage("missing the command to run")
		}
	}
	conds, err := w.conds()
	if err != nil {
		return err
	}
	if rf.attach && len(conds) > 0 {
		return usage("-a cannot be combined with conditions")
	}
	if rf.lease && len(conds) > 0 {
		return usage("--lease cannot be combined with conditions")
	}
	if rf.attach && rf.lease {
		return usage("-a cannot be combined with --lease")
	}
	if rf.over == "" && (rf.title != "" || rf.backdrop != "" || rf.grab != "") {
		return usage("--title, --backdrop, and --grab go with --over")
	}
	if rf.over != "" && (rf.attach || len(conds) > 0 || rf.ifExists != "" || rf.group != "" || rf.lease) {
		return usage("--over cannot be combined with -a, conditions, --if-exists, --group, or --lease")
	}
	cfg, err := a.config(cmd)
	if err != nil {
		return err
	}
	spec, err := a.buildSpec(cmd, args, rf, cfg)
	if err != nil {
		return err
	}
	var term Terminal
	if rf.attach {
		term = a.terminal()
		if term == nil {
			return usage("-a needs a terminal; run without -a and use 'view' or 'wait'")
		}
		// With -a the session follows this terminal unless -s fixed its size.
		if !cmd.Flags().Changed("size") {
			if c, r, err := term.Size(); err == nil && c > 0 && r > 0 {
				spec.Cols, spec.Rows = min(c, api.MaxCols), min(r, api.MaxRows)
				rf.att.sizeFromTerminal = true
			}
		}
	}
	if rf.over != "" {
		spec.Over = &api.OverSpec{Session: rf.over, Title: rf.title, Backdrop: api.Backdrop(rf.backdrop),
			Grab: api.Grab(rf.grab)}
		if cmd.Flags().Changed("timeout") {
			spec.Over.Unseen = api.Duration(w.timeout)
		}
		if !cmd.Flags().Changed("size") && a.env("SIZE") == "" && cfg.Run.Size == "" {
			spec.Cols, spec.Rows = 64, 12
		}
	}
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	if spec.Over != nil {
		if id, err := svc.Resolve(ctx, rf.over); err == nil {
			spec.Over.Session = string(id)
		}
	}
	var token string
	if rf.lock {
		if rf.lease || rf.group != "" {
			return usage("--lock cannot be combined with --lease or --group")
		}
		if token, err = api.NewToken(nil); err != nil {
			return err
		}
		spec.Lock = &api.LockSpec{Tokens: []api.TokenSpec{{Label: "owner", Role: api.RoleOwn, Secret: token}}}
	}
	s, err := svc.Start(ctx, spec)
	if err != nil {
		return err
	}
	if token != "" {
		// From here on this command reaches the locked session only with its token.
		a.addToken(token)
		if svc, err = a.service(ctx); err != nil {
			return err
		}
		s = svc.Session(s.ID())
		stored := a.keepToken(ctx, svc, s.ID(), token)
		where := ""
		if stored {
			where = " (kept in this user's token store, so your commands reach it)"
		}
		fmt.Fprintf(a.stderr, "%s: %s is locked; its token, shown only now%s: %s\n", a.name, s.ID(), where, token)
	}
	if spec.Over != nil {
		return a.waitBox(ctx, s, w.jsonOut, token)
	}
	if rf.attach {
		if !rf.att.sizeFromTerminal {
			rf.att.noResize = true
		}
		return a.attachTo(ctx, cmd, s, &rf.att, term)
	}
	if rf.lease {
		return a.holdLease(ctx, s, w.jsonOut)
	}
	if len(conds) == 0 {
		if w.jsonOut {
			info, err := s.Status(ctx)
			if err != nil {
				return err
			}
			if token != "" {
				return a.printJSON(map[string]any{"session": info, "token": token})
			}
			return a.printJSON(info)
		}
		fmt.Fprintln(a.stdout, s.ID())
		return nil
	}
	info, err := s.Status(ctx)
	if err != nil {
		return err
	}
	if !w.jsonOut {
		fmt.Fprintln(a.stdout, s.ID())
	}
	if info.Activity != nil && info.Activity.StartSeq > 0 {
		applyStart(conds, info.Activity.StartSeq, api.InputRef{})
	}
	hitsAfterInput(conds)
	view, err := w.view.spec(0, api.InputRef{})
	if err != nil {
		return err
	}
	res, err := s.Wait(ctx, api.Until{Any: conds, Timeout: api.Duration(w.timeout), View: view})
	if err != nil {
		return err
	}
	if w.jsonOut {
		out := map[string]any{"session": info, "wait": res}
		if token != "" {
			out["token"] = token
		}
		if w.view.stats && info.Activity != nil {
			zero := api.SessionInfo{Activity: &api.ActivityInfo{Seq: info.Activity.StartSeq}}
			if st := (waited{s: s, before: &zero, from: info.Created}).stats(ctx); st != nil {
				out["stats"] = st
			}
		}
		if err := a.printJSON(out); err != nil {
			return err
		}
		if c := outcomeCode(res.Outcome); c != exitOK {
			a.printRecent(ctx, s)
			return exitWith(c, "")
		}
		return nil
	}
	wt := waited{s: s, res: res, conds: conds}
	if w.view.stats && info.Activity != nil {
		// The counters start at zero with the program; its start is when they began.
		zero := api.SessionInfo{Activity: &api.ActivityInfo{Seq: info.Activity.StartSeq}}
		wt.before, wt.from = &zero, info.Created
	}
	err = a.printWait(ctx, wt, view, w.view.numbers, false)
	if err != nil && res.Outcome != api.OutcomeEnded && res.Outcome != api.OutcomeGone {
		fmt.Fprintf(a.stderr, "%s: the session keeps running; '%s stop %s' ends it\n", a.name, a.name, s.ID())
	}
	return err
}

// buildSpec turns run's flags, the environment, and the config file into a session spec.
func (a *app) buildSpec(cmd *cobra.Command, argv []string, rf *runFlags, cfg *fileConfig) (api.Spec, error) {
	spec := api.Spec{Name: rf.name, Program: api.Program{Argv: argv}}
	fl := cmd.Flags()
	if rf.name != "" {
		if err := api.CheckName(rf.name); err != nil {
			return spec, usage("--name %q: %v", rf.name, err)
		}
	}
	switch rf.ifExists {
	case "", "fail", "keep", "replace", "suffix":
		spec.IfExists = api.IfExists(rf.ifExists)
	default:
		return spec, usage("--if-exists %q: expected fail, keep, replace, or suffix", rf.ifExists)
	}
	if size := setting(rf.size, fl.Changed("size"), a.env("SIZE"), cfg.Run.Size); size != "" {
		c, r, err := parseSize(size)
		if err != nil {
			return spec, usage("%v", err)
		}
		spec.Cols, spec.Rows = c, r
	}
	if sb := setting(rf.scrollback, fl.Changed("scrollback"), a.env("SCROLLBACK"), cfg.Run.Scrollback); sb != "" {
		n, err := parseBytes(sb)
		if err != nil {
			return spec, usage("%v", err)
		}
		spec.Scrollback = n
	}
	if cfg.Run.Colors != "" {
		c, err := parseColors(cfg.Run.Colors)
		if err != nil {
			return spec, usage("run.colors: %v", err)
		}
		spec.Colors = &c
	}
	dir := rf.dir
	if dir == "" {
		d, err := wd(a.cfg.Getwd)
		if err != nil {
			return spec, err
		}
		dir = d
	} else if !filepath.IsAbs(dir) {
		d, err := wd(a.cfg.Getwd)
		if err != nil {
			return spec, err
		}
		dir = filepath.Join(d, dir)
	}
	spec.Program.Dir = dir
	for _, e := range rf.env {
		if k, _, ok := strings.Cut(e, "="); !ok || k == "" {
			return spec, usage("-E %q: expected K=V", e)
		}
	}
	spec.Program.Env = a.programEnv(rf.cleanEnv, rf.env)
	idle := rf.detachedIdle
	if !fl.Changed("detached-idle") && cfg.Run.DetachedIdle != "" {
		idle, _ = parseDuration(cfg.Run.DetachedIdle)
	}
	life := rf.maxLifetime
	if !fl.Changed("max-lifetime") && cfg.Run.MaxLifetime != "" {
		life, _ = parseDuration(cfg.Run.MaxLifetime)
	}
	spec.Limits = api.SessionLimits{Idle: api.Duration(idle), Lifetime: api.Duration(life)}
	if rf.record || rf.recordFile != "" {
		if rf.record && rf.recordFile != "" {
			return spec, usage("give -r or --record-file, not both")
		}
		rs, err := recordSpec(rf.recordFile, rf.recordFormat, a.cfg.Getwd)
		if err != nil {
			return spec, err
		}
		rs.Input, rs.Passwords, rs.Max = rf.recordInput, rf.passwords, api.Duration(rf.recordMax)
		if rs.Secrets, rs.SealKey, err = a.secretsArgs(rf.recSecrets, rf.recSealKey); err != nil {
			return spec, err
		}
		spec.Record = &rs
	} else if rf.recordFormat != "" || rf.recordInput || rf.recordMax != 0 || rf.passwords || rf.recSecrets != "" || rf.recSealKey != "" {
		return spec, usage("--record-format, --record-input, --record-max, --record-secrets, --record-seal-key, and --passwords go with -r or --record-file")
	}
	if !rf.noDefAlerts {
		spec.Alerts = append(spec.Alerts, cfg.alerts...)
	}
	for _, al := range rf.alerts {
		name, text, err := parseKV(al, "--alert")
		if err != nil {
			return spec, usage("%v", err)
		}
		if text == "" {
			return spec, usage("--alert %q needs a text", al)
		}
		replaced := false
		for i := range spec.Alerts {
			if spec.Alerts[i].Name == name {
				spec.Alerts[i] = api.Alert{Name: name, When: api.Condition{Text: text}}
				replaced = true
			}
		}
		if !replaced {
			spec.Alerts = append(spec.Alerts, api.Alert{Name: name, When: api.Condition{Text: text}})
		}
	}
	if rf.member != "" && rf.group == "" {
		return spec, usage("--member goes with --group")
	}
	if rf.group != "" {
		if rf.name != "" {
			return spec, usage("a group member is named GROUP/MEMBER: give --member, not --name")
		}
		spec.Group, spec.Member = rf.group, rf.member
		if spec.Member == "" {
			spec.Member = memberFromArgv(argv)
			if spec.IfExists == "" {
				spec.IfExists = api.IfExistsSuffix
			}
		}
	}
	if len(rf.meta) > 0 {
		spec.Meta = map[string]string{}
		for _, m := range rf.meta {
			k, v, err := parseKV(m, "--meta")
			if err != nil {
				return spec, usage("%v", err)
			}
			spec.Meta[k] = v
		}
	}
	spec.Lease = rf.lease
	if rf.clipboard {
		spec.Policy.Clipboard = api.ClipboardAllow
	}
	spec.Policy.SelfMeta = rf.selfMeta
	spec.Policy.Assistant = api.AssistantPolicy{Yield: rf.assistYield, Quiet: api.Duration(rf.assistQuiet),
		Wait: api.Duration(rf.assistWait)}
	if err := spec.Validate(api.DefaultLimits()); err != nil {
		return spec, usage("%s", describeAPIError(api.AsError(err)))
	}
	return spec, nil
}

// memberFromArgv derives a member name from the program's name.
func memberFromArgv(argv []string) string {
	base := argv[0]
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimSuffix(base, ".exe")
	var b strings.Builder
	for _, r := range base {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	name := strings.TrimLeft(b.String(), "._-")
	if api.CheckName(name) != nil {
		return "member"
	}
	return name
}

// holdLease prints the id and keeps the session alive until this command ends or the session does.
func (a *app) holdLease(ctx context.Context, s wisp.Session, jsonOut bool) error {
	l, err := s.Lease(ctx, api.LeaseOptions{Label: a.name + " lease"})
	if err != nil {
		return err
	}
	if jsonOut {
		info, err := s.Status(ctx)
		if err == nil {
			_ = a.printJSON(info)
		}
	} else {
		fmt.Fprintln(a.stdout, s.ID())
	}
	heartbeat := l.Ready().Heartbeat.Std()
	if heartbeat <= 0 {
		heartbeat = api.DefaultHeartbeat
	}
	recv := make(chan error, 1)
	go func() {
		for {
			f, err := l.Recv(ctx)
			if err != nil {
				recv <- err
				return
			}
			if _, ok := f.(api.End); ok {
				recv <- nil
				return
			}
		}
	}()
	tick := time.NewTicker(heartbeat / 2)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = l.Close(context.WithoutCancel(ctx))
			return ctx.Err()
		case err := <-recv:
			if err != nil && ctx.Err() == nil {
				return err
			}
			return nil
		case <-tick.C:
			_ = l.Send(ctx, api.Ping{})
		}
	}
}

func (a *app) leaseCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "lease <session>",
		Short: "keep a session alive only while this command runs",
		Long: `Prints the session's id and waits. When this command ends for any reason, the server stops the session;
when the session ends first, this command exits 0. 'run --lease' starts a session and holds its lease the same way.`,
		Args: exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.session(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.holdLease(cmd.Context(), s, jsonOut)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) listCommand() *cobra.Command {
	var group, state string
	var meta []string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:     "list [<session>...]",
		Aliases: []string{"ls"},
		Short:   "list sessions",
		Long: `Prints one table, the same in a terminal and in a pipe:

  !  #   ID                 NAME  STATE     AGE  CMD
      3  _sk3m9q2x7a4b5c6d  web   running    2m  npm start
  !  12  _sa7b2c4d6e8f2g3h  -     failed 2   5s  make

STATE is running, "quiet 3m" (its screen text has not changed for that long), "password?" (reading input without
echo), the name of an alert that hit since it was last seen, bell, notify, pending, done (exit 0), stopped, failed N
(exit code or signal), the limit that ended it (idle, lifetime, lease), or lost. ! marks a session that needs you:
since it was last seen it rang the bell, sent a notification, had an alert hit, was flagged, or ended by itself; 'ack'
marks it seen. With sessions given, only those are listed.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			f := api.Filter{Group: group}
			switch state {
			case "", "pending", "running", "ended", "lost":
				f.State = api.State(state)
			case "exited":
				f.State = api.StateEnded
			default:
				return usage("--state %q: expected pending, running, ended, or lost", state)
			}
			if len(meta) > 0 {
				f.Meta = map[string]string{}
				for _, m := range meta {
					k, v, err := parseKV(m, "--meta")
					if err != nil {
						return usage("%v", err)
					}
					f.Meta[k] = v
				}
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			list, err := svc.List(ctx, f)
			if err != nil {
				return err
			}
			if len(args) > 0 {
				ps, _, err := a.pick(ctx, args, pickOptions{lenient: true})
				if err != nil {
					return err
				}
				keep := map[api.ID]bool{}
				for _, p := range ps {
					keep[p.id] = true
				}
				filtered := list[:0]
				for _, s := range list {
					if keep[s.ID] {
						filtered = append(filtered, s)
					}
				}
				list = filtered
			}
			if jsonOut {
				if list == nil {
					list = []api.SessionInfo{}
				}
				return a.printJSON(api.SessionList{Sessions: list})
			}
			sort.SliceStable(list, func(i, j int) bool { return list[i].Number < list[j].Number })
			now := time.Now()
			rows := [][]string{{"!", "#", "ID", "NAME", "STATE", "AGE", "CMD"}}
			for _, s := range list {
				mark := ""
				if needsAttention(s) {
					mark = "!"
				}
				name := s.Name
				if name == "" {
					name = "-"
				}
				age, argv := "-", ""
				if p := s.Process; p != nil {
					if !p.Started.IsZero() {
						age = formatAge(now.Sub(p.Started))
					}
					argv = argvString(p.Argv)
				}
				num := "-"
				if s.Number > 0 {
					num = fmt.Sprint(s.Number)
				}
				rows = append(rows, []string{mark, num, string(s.ID), name, sessionState(s, now), age, argv})
			}
			table(a.stdout, rows)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&group, "group", "", "only the sessions of group NAME")
	f.StringVar(&state, "state", "", "only sessions in state pending, running, ended, or lost")
	f.StringArrayVar(&meta, "meta", nil, "only sessions whose metadata has K=V (repeatable)")
	f.BoolVarP(&jsonOut, "json", "j", false, `print {"sessions": [...]} with each session's full status`)
	return cmd
}

func (a *app) statusCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status <session>",
		Short: "show one session's status",
		Long:  `Prints what the server knows about the session: its program, terminal, activity, attention, and clients.`,
		Args:  exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			info, err := s.Status(ctx)
			if err != nil {
				return err
			}
			if jsonOut {
				return a.printJSON(info)
			}
			a.printStatus(info)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the full session object as JSON")
	return cmd
}

// printStatus writes the session object as labelled lines.
func (a *app) printStatus(info api.SessionInfo) {
	now := time.Now()
	var rows [][]string
	add := func(k, v string) {
		if v != "" {
			rows = append(rows, []string{k + ":", v})
		}
	}
	add("id", string(info.ID))
	if info.Number > 0 {
		add("number", fmt.Sprint(info.Number))
	}
	add("name", info.Name)
	add("group", info.Group)
	add("state", sessionState(info, now))
	if info.Locked {
		add("locked", "yes")
	}
	if p := info.Process; p != nil {
		add("command", argvString(p.Argv))
		add("transport", string(p.Transport))
		if p.PID > 0 {
			add("pid", fmt.Sprint(p.PID))
		}
		add("dir", p.Dir)
		if !p.Started.IsZero() {
			add("started", p.Started.Local().Format(time.DateTime)+" ("+formatAge(now.Sub(p.Started))+" ago)")
		}
		if !p.Ended.IsZero() {
			add("ended", p.Ended.Local().Format(time.DateTime)+" (exit "+exitField(p.Exit)+")")
		}
		if p.Foreground != nil && p.Foreground.Name != "" {
			add("foreground", p.Foreground.Name)
		}
	}
	if t := info.Terminal; t != nil {
		add("size", fmt.Sprintf("%dx%d", t.Cols, t.Rows))
		add("title", t.Title)
		if t.Dir != nil {
			add("cwd", t.Dir.Path)
		}
		if t.AltScreen {
			add("screen", "alternate")
		}
		if t.HiddenInput != nil && *t.HiddenInput {
			add("input", "hidden (a password prompt)")
		}
		add("history", fmt.Sprintf("%d rows", t.History))
	}
	if act := info.Activity; act != nil {
		add("seq", fmt.Sprintf("%d (input_seq %d)", act.Seq, act.InputSeq))
		if !act.LastText.IsZero() {
			add("last change", formatAge(now.Sub(act.LastText))+" ago")
		}
	}
	if at := info.Attention; at != nil {
		add("flag", at.Flag)
		if at.Bells > 0 || at.Notifications > 0 || at.Hit > 0 {
			add("attention", fmt.Sprintf("%d bells, %d notifications, %d alert hits (seen %d, %d, %d)",
				at.Bells, at.Notifications, at.Hit, at.Seen.Bells, at.Seen.Notifications, at.Seen.Hit))
		}
		add("alerts", strings.Join(at.Alerts, ", "))
		add("assistants", assistantStatus(at.Assistant, now))
	}
	if r := info.Recording; r != nil && r.Active {
		add("recording", fmt.Sprintf("%s (%s)", r.Path, r.Format))
	}
	if sh := info.Shell; sh != nil && sh.State != "" && sh.State != api.ShellUnknown {
		add("shell", fmt.Sprintf("%s, %d commands", sh.State, sh.Commands))
	}
	if c := info.Clients; c != nil {
		w := "none"
		if c.Writer != nil {
			w = string(c.Writer.ID)
			if c.Writer.Label != "" {
				w += " (" + c.Writer.Label + ")"
			}
		}
		add("clients", fmt.Sprintf("writer %s, %d viewers, %d previews", w, c.Viewers, c.Previews))
	}
	for _, k := range sortedKeys(info.Meta) {
		add("meta "+k, info.Meta[k])
	}
	table(a.stdout, rows)
}

// waitBox waits until a box's program ended, removes the box, and prints how it ended; token is the box's lock token,
// empty when it has none, which the first JSON line carries as the other run outputs do.
func (a *app) waitBox(ctx context.Context, s wisp.Session, jsonOut bool, token string) error {
	if jsonOut {
		info, err := s.Status(ctx)
		if err != nil {
			return err
		}
		var first any = info
		if token != "" {
			first = map[string]any{"session": info, "token": token}
		}
		if err := a.printJSONLine(first); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(a.stdout, s.ID())
	}
	var res api.WaitResult
	var err error
	for {
		res, err = s.Wait(ctx, api.Until{Any: []api.Condition{{Ended: true}}, Timeout: api.Duration(10 * time.Minute)})
		if err != nil || res.Outcome != api.OutcomeTimeout {
			break
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			// Interrupted: stop the box, so it does not wait for a person who is gone.
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = s.Stop(sctx, api.StopOptions{})
			_ = s.Remove(sctx, api.RemoveOptions{Force: true})
			return err
		}
		if e, ok := errors.AsType[*api.Error](err); ok && e.Code == api.CodeNoSession {
			return a.boxLine(nil, s.ID(), jsonOut, res)
		}
		return err
	}
	info, err := s.Status(ctx)
	if err != nil {
		return a.boxLine(nil, s.ID(), jsonOut, res)
	}
	_ = s.Remove(ctx, api.RemoveOptions{})
	return a.boxLine(&info, s.ID(), jsonOut, res)
}

// boxLine prints a box's end line and returns its exit code's error; info is nil for a lost box.
func (a *app) boxLine(info *api.SessionInfo, id api.ID, jsonOut bool, res api.WaitResult) error {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	var box api.Box
	if info != nil && info.Over != nil && info.Over.Under != nil {
		box = *info.Over.Under
	}
	var exit *api.Exit
	if info != nil && info.Process != nil {
		exit = info.Process.Exit
	}
	line, code := "", exitEnded
	switch {
	case info == nil || exit == nil || exit.EndedBy == api.EndedByLost:
		line = fmt.Sprintf("lost %s", id)
	case exit.EndedBy == "":
		line = fmt.Sprintf("ended %s exit=%s held=%s shown=%s", id, exitField(exit), yes(box.Held), yes(box.Shown))
		if box.Held || (box.Grab == api.GrabNever && box.Shown) {
			code = exitCodeOfProgram(0)
			switch {
			case exit.Code != nil:
				code = exitCodeOfProgram(*exit.Code)
			case exit.Signal != "":
				code = 128 + signalNumber(exit.Signal)
			}
		}
	default:
		reason := "stopped"
		switch exit.EndedBy {
		case api.EndedByUnseen:
			reason, code = "unseen", exitTimeout
		case api.EndedByUnder:
			reason = "under"
		}
		line = fmt.Sprintf("stopped %s reason=%s held=%s shown=%s", id, reason, yes(box.Held), yes(box.Shown))
	}
	if jsonOut {
		if err := a.printJSONLine(map[string]any{"session": id, "wait": res, "box": line}); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(a.stdout, line)
	}
	if code != 0 {
		return exitWith(code, "")
	}
	return nil
}
