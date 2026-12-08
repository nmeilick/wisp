package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
)

func running(s api.SessionInfo) bool {
	return s.Process != nil && (s.Process.State == api.StateRunning || s.Process.State == api.StatePending)
}

func (a *app) stopCommand() *cobra.Command {
	var jsonOut, kill bool
	var grace time.Duration
	graceFlag := durationFlag{d: &grace}
	cmd := &cobra.Command{
		Use:   "stop <session>...",
		Short: "end the programs of sessions",
		Long: `Hangs up each program's terminal (SIGHUP, then SIGTERM; the console close on Windows), as closing a
terminal would, and kills what is left after the grace period (2s unless --grace). The sessions stay listed with
their final screens until 'remove'.

Each session is stopped once, however many arguments pick it, and all at the same time. A pattern must match at least
one running session. When a session cannot be stopped, the others still are, and the exit code is 1.`,
		Example: `  wisp stop build
  wisp stop 3 4 'ci-*'
  wisp stop '*'`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			o := api.StopOptions{Kill: kill, Grace: api.Duration(grace)}
			if kill && grace != 0 {
				return usage("--kill takes no --grace")
			}
			ps, errs, err := a.pick(ctx, args, pickOptions{keep: running})
			if err != nil {
				return err
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			results := make([]result, len(ps))
			var wg sync.WaitGroup
			for i, p := range ps {
				wg.Go(func() {
					results[i] = resultOf(p.ref, p.id, svc.Session(p.id).Stop(ctx, o))
				})
			}
			wg.Wait()
			for _, ref := range args {
				if e, ok := errs[ref]; ok {
					results = append(results, resultOf(ref, "", e))
				}
			}
			return a.finishResults(results, jsonOut, true)
		},
	}
	f := cmd.Flags()
	f.Var(&graceFlag, "grace", "time between the hang-up and the kill (default 2s)")
	f.BoolVar(&kill, "kill", false, "kill the programs at once")
	f.BoolVarP(&jsonOut, "json", "j", false, `print {"results": [...]}: per session the reference, id, ok, and on failure code and error`)
	return cmd
}

func (a *app) removeCommand() *cobra.Command {
	var jsonOut, force bool
	cmd := &cobra.Command{
		Use:     "remove <session>...",
		Aliases: []string{"rm"},
		Short:   "forget ended sessions",
		Long: `Forgets each session and everything kept about it: its screen, its exit status, and a recording kept in the
server's directory (never one written to a file you named). Only ended sessions can be removed unless -f stops them
first. A pattern skips running sessions (with -f it picks them too).`,
		Example: `  wisp remove build
  wisp remove '*'
  wisp remove -f 'job-*'`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			keep := func(s api.SessionInfo) bool { return force || !running(s) }
			ps, errs, err := a.pick(ctx, args, pickOptions{keep: keep, lenient: force})
			if err != nil {
				return err
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			var results []result
			for _, p := range ps {
				results = append(results, resultOf(p.ref, p.id, svc.Session(p.id).Remove(ctx, api.RemoveOptions{Force: force})))
			}
			for _, ref := range args {
				if e, ok := errs[ref]; ok {
					results = append(results, resultOf(ref, "", e))
				}
			}
			return a.finishResults(results, jsonOut, false)
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&force, "force", "f", false, "stop running sessions first, and do not fail when a session matches nothing")
	f.BoolVarP(&jsonOut, "json", "j", false, `print {"results": [...]}, as 'stop -j' does`)
	return cmd
}

func (a *app) ackCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "ack <session>...",
		Short: "mark sessions as seen",
		Long: `Marks what each session shows now as seen: its bells, notifications, alert hits, and its end, so 'list'
no longer marks it with !. What comes later marks it again.`,
		Example: `  wisp ack build
  wisp ack '*'`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ps, errs, err := a.pick(ctx, args, pickOptions{})
			if err != nil {
				return err
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			var results []result
			for _, p := range ps {
				_, err := svc.Session(p.id).Ack(ctx, api.Ack{})
				results = append(results, resultOf(p.ref, p.id, err))
			}
			for _, ref := range args {
				if e, ok := errs[ref]; ok {
					results = append(results, resultOf(ref, "", e))
				}
			}
			return a.finishResults(results, jsonOut, false)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, `print {"results": [...]}, as 'stop -j' does`)
	return cmd
}

func (a *app) renameCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "rename <session> <name>",
		Short: "give a session another name",
		Long: `Names follow the rules of 'run --name'; an empty name ('') takes the name away. Group members keep their
GROUP/MEMBER name.`,
		Example: `  wisp rename 3 web
  wisp rename web ''`,
		Args: exactArgs(2, "<session> and the new name"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[1] != "" {
				if err := api.CheckName(args[1]); err != nil {
					return usage("name %q: %v", args[1], err)
				}
			}
			return a.patch(cmd.Context(), args[0], api.SessionPatch{Name: api.Some(args[1])}, jsonOut)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) patch(ctx context.Context, ref string, p api.SessionPatch, jsonOut bool) error {
	s, err := a.session(ctx, ref)
	if err != nil {
		return err
	}
	info, err := s.Patch(ctx, p)
	if err != nil {
		return err
	}
	if jsonOut {
		return a.printJSON(info)
	}
	return nil
}

func (a *app) updateCommand() *cobra.Command {
	var attention string
	var noAttention, jsonOut bool
	var meta []string
	var name string
	cmd := &cobra.Command{
		Use:     "update <session> [--attention TEXT | --no-attention] [--meta K=V]... [--name NAME]",
		Aliases: []string{"patch"},
		Short:   "change a session's metadata, attention flag, or name",
		Long: `Changes caller metadata, the attention flag, or the name of a session in one request. --meta K=V sets key
K; --meta K= deletes it. --attention TEXT flags the session for people (list marks it with !); --no-attention clears
the flag.`,
		Example: `  wisp update build --meta owner=ci --meta ticket=
  wisp update agent --attention 'needs a decision'
  wisp update agent --no-attention`,
		Args: exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p api.SessionPatch
			fl := cmd.Flags()
			if fl.Changed("attention") && noAttention {
				return usage("give --attention or --no-attention, not both")
			}
			if fl.Changed("attention") {
				p.Attention = api.Some(attention)
			}
			if noAttention {
				p.Attention = api.Some("")
			}
			if fl.Changed("name") {
				p.Name = api.Some(name)
			}
			if len(meta) > 0 {
				p.Meta = map[string]*string{}
				for _, m := range meta {
					k, v, err := parseKV(m, "--meta")
					if err != nil {
						return usage("%v", err)
					}
					if v == "" {
						p.Meta[k] = nil
					} else {
						p.Meta[k] = &v
					}
				}
			}
			if !p.Name.Set && !p.Attention.Set && p.Meta == nil {
				return usage("nothing to change: give --meta, --attention, --no-attention, or --name")
			}
			if err := p.Validate(api.DefaultLimits()); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			return a.patch(cmd.Context(), args[0], p, jsonOut)
		},
	}
	f := cmd.Flags()
	f.StringVar(&attention, "attention", "", "set the attention flag's text")
	f.BoolVar(&noAttention, "no-attention", false, "clear the attention flag")
	f.StringArrayVar(&meta, "meta", nil, "set metadata key K to V (an empty V deletes K)")
	f.StringVar(&name, "name", "", "rename the session ('' removes the name)")
	f.BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) respawnCommand() *cobra.Command {
	var env, meta []string
	var dir string
	var cleanEnv, force, jsonOut, attach bool
	var att attachFlags
	cmd := &cobra.Command{
		Use:     "respawn <session> [options] [-- <cmd...>]",
		Aliases: []string{"restart"},
		Short:   "start an ended session's program again in the same session",
		Long: `Starts the program of an ended session again in the same session: the id, number, name, alerts, and screen
stay. A command after '--' replaces what runs; -E, -C, and --clean-env change its environment and directory (by
default the previous ones stay). -f stops a running session first.`,
		Example: `  wisp respawn build
  wisp respawn -f -a web
  wisp respawn build -- make -j4`,
		Args: minArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			o := api.RespawnOptions{}
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				if dash != 1 {
					return usage("give one session before '--'")
				}
				o.Program.Argv = args[1:]
			} else if len(args) > 1 {
				return usage("unexpected argument %q: put a new command after '--'", args[1])
			}
			if dir != "" {
				d := dir
				if !filepath.IsAbs(d) {
					w, err := wd(a.cfg.Getwd)
					if err != nil {
						return err
					}
					d = filepath.Join(w, d)
				}
				o.Program.Dir = d
			}
			if cleanEnv || len(env) > 0 {
				o.Program.Env = a.programEnv(cleanEnv, env)
				if o.Program.Env == nil {
					o.Program.Env = []string{}
				}
			}
			if len(meta) > 0 {
				o.Meta = map[string]*string{}
				for _, m := range meta {
					k, v, err := parseKV(m, "--meta")
					if err != nil {
						return usage("%v", err)
					}
					if v == "" {
						o.Meta[k] = nil
					} else {
						o.Meta[k] = &v
					}
				}
			}
			var term Terminal
			if attach {
				if term = a.terminal(); term == nil {
					return usage("-a needs a terminal")
				}
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			if force {
				if err := s.Stop(ctx, api.StopOptions{}); err != nil {
					return err
				}
			}
			info, err := s.Respawn(ctx, o)
			if err != nil {
				return err
			}
			if attach {
				att.force = att.force || force
				return a.attachTo(ctx, cmd, s, &att, term)
			}
			if jsonOut {
				return a.printJSON(info)
			}
			fmt.Fprintln(a.stdout, info.ID)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVarP(&env, "env", "E", nil, "set an environment variable K=V for the new program")
	f.BoolVar(&cleanEnv, "clean-env", false, "start from an empty environment plus -E, instead of this command's")
	f.StringVarP(&dir, "cwd", "C", "", "working directory for the new program")
	f.StringArrayVar(&meta, "meta", nil, "set metadata K=V (an empty V deletes K)")
	f.BoolVarP(&force, "force", "f", false, "stop the session first if it still runs")
	f.BoolVarP(&attach, "attach", "a", false, "attach this terminal to the session afterwards")
	att.define(f, false)
	f.BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) commandsCommand() *cobra.Command {
	var last int
	var after uint64
	var jsonOut, raw bool
	cmd := &cobra.Command{
		Use:   "commands <session> [N]",
		Short: "the commands a session's shell reported or wisp guessed",
		Long: `A shell that prints OSC 133 marks tells wisp its commands: each command line, the start and end of its
output, its exit code, and its directory. Without marks (a shell without integration, or one reached through ssh),
wisp guesses: a command is the line typed at a line that looks like a prompt, up to the next such line, and has no
exit code. This prints the last N (all the session keeps by default): a line with the number, the exit code (- when
the shell reported none, ? for a guessed command), the duration, and the command, then the output indented. --raw
writes the output as captured.`,
		Example: `  wisp commands sh
  wisp commands sh 3 -j`,
		Args: rangeArgs(1, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if len(args) == 2 {
				if _, err := fmt.Sscanf(args[1], "%d", &last); err != nil || last < 1 {
					return usage("N %q: expected a count from 1", args[1])
				}
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			list, err := s.Commands(ctx, api.CommandsQuery{Last: last, After: after})
			if err != nil {
				return err
			}
			if jsonOut {
				if list == nil {
					list = []api.Command{}
				}
				return a.printJSON(api.CommandList{Commands: list})
			}
			for _, c := range list {
				exit := "-"
				if c.Guessed {
					exit = "?"
				}
				if c.Exit != nil {
					exit = fmt.Sprint(*c.Exit)
				}
				fmt.Fprintf(a.stdout, "%d exit=%s %s %s\n", c.N, exit, formatDuration(c.Duration.Std()), c.Line)
				out := c.Head
				if c.Cut {
					out += "\n[...]\n" + c.Tail
				}
				if raw {
					fmt.Fprint(a.stdout, out)
					if out != "" && !strings.HasSuffix(out, "\n") {
						fmt.Fprintln(a.stdout)
					}
					continue
				}
				for _, l := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
					if l = strings.TrimRight(l, "\r"); l != "" {
						fmt.Fprintf(a.stdout, "    %s\n", l)
					}
				}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.Uint64Var(&after, "after", 0, "only commands numbered above N")
	f.BoolVar(&raw, "raw", false, "write each command's output as captured")
	f.BoolVarP(&jsonOut, "json", "j", false, `print {"commands": [...]}`)
	return cmd
}
