package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn/sweep"
)

func (a *app) sweepCommand() *cobra.Command {
	var (
		sizes, minSize, save, match, dir string
		step                             int
		finds                            []string
		icase, png, force, jsonOut       bool
		refine                           bool
		settled, timeout, maxTime        time.Duration
	)
	maxTime = 90 * time.Second
	maxFlag := durationFlag{d: &maxTime}
	settledFlag := durationFlag{d: &settled}
	timeoutFlag := durationFlag{d: &timeout}
	cmd := &cobra.Command{
		Use:   "sweep <session> -s SIZES [options] | sweep -s SIZES [options] -- <cmd...>",
		Short: "resize through many sizes and report what was drawn",
		Long: `Resizes the session to each size in turn and reports, for each, what the program did and where the texts given
with --find sit. It judges nothing: a screen that did not change, or a find in its place, is not a correct layout, and
the report ends with what it did not check.

The sweep attaches as the session's writer, labelled "sweep", and resizes through that stream, so the session gets its
size back however the sweep ends. It never takes over: an attached writer refuses the sweep (exit 5), and so do viewers
unless -f, and sizes below 20x5 unless --min-size.

At each size it waits until the screen changed after the resize and then stayed quiet for --settled, within -t, and
reads it. SCREEN says what the program did: same size, changed K/N rows, unchanged (it wrote but the screen did not
change), wrote nothing, still changing, or ended. A find's column is R:C where it sits, prefix, split, or absent, with
xN when it is there N times and stale when its row did not change after the resize. 'back at WxH' then compares the
screen back at the starting size with the one before the sweep.

SIZES is WxH, where either side can be a range A..B, taken every --step cells with B last: 60..160x40, 80x10..50, or
60..160x20..40 (all the widths at each height); several go with commas: 80x24,120x40. At most 256.

With -- CMD, the sweep runs CMD in a session of its own, waits until its screen settled (or showed --match), sweeps
it with no smallest size, and removes it afterwards.

--refine also sweeps between neighbouring sizes whose facts differ, until the edge between them is exact. --max-time
stops the sweep after DUR (default 90s), goes back to the starting size, and reports what it swept.

exit codes: 0 the sweep finished, or --max-time ran out, whatever it found; 1 error, interference, or a command
after -- that never got ready, or a sweep stopped early (a takeover, the session removed); 2 bad arguments; 4 the
program ended; 5 refused.`,
		Example: `  wisp sweep 3 -s 60..160x40 --step 10 --find prompt='$ '
  wisp sweep -s 80x24,120x40,200x60 --save out --png -- htop`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if sizes == "" {
				return usage("give the sizes with -s")
			}
			list, err := sweep.ParseSizes(sizes, step)
			if err != nil {
				return usage("-s: %v", err)
			}
			if maxTime <= 0 || maxTime > time.Hour {
				return usage("--max-time must be longer than 0 and at most 1h")
			}
			o := sweep.Options{Sizes: list, ICase: icase, Settled: settled, Timeout: timeout, Force: force,
				Dir: save, PNG: png, Refine: refine, MaxTime: maxTime, Logger: a.log}
			if png && save == "" {
				return usage("--png goes with --save DIR")
			}
			for _, f := range finds {
				name, text, ok := strings.Cut(f, "=")
				if !ok || name == "" || text == "" {
					return usage("--find %q: expected NAME=TEXT", f)
				}
				o.Finds = append(o.Finds, sweep.Find{Name: name, Text: text})
			}
			if minSize != "" {
				if o.MinCols, o.MinRows, err = parseSize(minSize); err != nil {
					return usage("--min-size: %v", err)
				}
			}
			dash := cmd.ArgsLenAtDash()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			var sessArgs, argv []string
			if dash >= 0 {
				sessArgs, argv = args[:dash], args[dash:]
			} else {
				sessArgs = args
			}
			if len(argv) > 0 {
				if len(sessArgs) > 0 {
					return usage("give a session or a command after --, not both")
				}
				d, err := wd(a.cfg.Getwd)
				if err != nil {
					return err
				}
				if dir != "" {
					d = filepath.Join(d, dir)
					if filepath.IsAbs(dir) {
						d = dir
					}
				}
				spec := api.Spec{Program: api.Program{Argv: argv, Dir: d, Env: a.programEnv(false, nil)}}
				if c, r, err := parseSize(a.env("SIZE")); err == nil {
					spec.Cols, spec.Rows = c, r
				}
				s, err := svc.Start(ctx, spec)
				if err != nil {
					return err
				}
				defer func() {
					cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					_ = s.Stop(cctx, api.StopOptions{})
					_ = s.Remove(cctx, api.RemoveOptions{Force: true})
				}()
				ready := api.Condition{Idle: api.Duration(max(settled, sweep.DefaultSettled))}
				if match != "" {
					ready = api.Condition{Text: match}
				}
				wt := max(timeout, 10*time.Second)
				res, err := s.Wait(ctx, api.Until{Any: []api.Condition{ready}, Timeout: api.Duration(wt)})
				if err != nil {
					return err
				}
				switch res.Outcome {
				case api.OutcomeMet:
				case api.OutcomeTimeout:
					return exitWith(exitError1, "the program was not ready within %s", formatDuration(wt))
				default:
					return exitWith(exitEnded, "the program ended before the sweep")
				}
				o.MinCols, o.MinRows = 1, 1
				return a.printSweep(ctx, s, o, jsonOut)
			}
			if match != "" || dir != "" {
				return usage("--match and -C go with a command after --")
			}
			if len(sessArgs) != 1 {
				return usage("give one session, or a command after --")
			}
			s, err := a.session(ctx, sessArgs[0])
			if err != nil {
				return err
			}
			return a.printSweep(ctx, s, o, jsonOut)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&sizes, "sizes", "s", "", "the sizes, in order")
	f.IntVar(&step, "step", 1, "cells between the sizes of a range")
	f.StringArrayVar(&finds, "find", nil, "report where TEXT sits, as the column NAME (NAME=TEXT)")
	f.BoolVar(&icase, "icase", false, "finds ignore the case of ASCII letters")
	f.Var(&settledFlag, "settled", "how long the screen stays quiet to count as drawn (default 300ms)")
	f.VarP(&timeoutFlag, "timeout", "t", "deadline per size (default 5s)")
	f.StringVar(&save, "save", "", "write WxH.txt per size into DIR (created when missing)")
	f.BoolVar(&png, "png", false, "with --save: also render WxH.png")
	f.StringVar(&minSize, "min-size", "", "allow sizes down to WxH (default 20x5)")
	f.BoolVarP(&force, "force", "f", false, "sweep although viewers watch")
	f.StringVar(&match, "match", "", "with a command: wait for TEXT before the sweep instead of a settled screen")
	f.StringVarP(&dir, "cwd", "C", "", "with a command: where it runs")
	f.BoolVar(&refine, "refine", false, "also sweep between neighbouring sizes that differ, until the edge is exact")
	f.Var(&maxFlag, "max-time", "stop after DUR, go back to the starting size, and report (default 90s, at most 1h)")
	f.BoolVarP(&jsonOut, "json", "j", false, "print the report as JSON")
	return cmd
}

func (a *app) printSweep(ctx context.Context, s wisp.Session, o sweep.Options, jsonOut bool) error {
	rep, err := sweep.Sweep(ctx, s, o)
	if err != nil {
		if e, ok := errors.AsType[*api.Error](err); ok && e.Code == api.CodeBusy {
			return exitWith(exitGuard, "%s", describeAPIError(e))
		}
		return err
	}
	if jsonOut {
		if err := a.printJSON(rep); err != nil {
			return err
		}
	} else {
		fmt.Fprint(a.stdout, rep.Text(o.Finds))
	}
	for _, st := range rep.Steps {
		if st.What == sweep.WhatEnded {
			return exitWith(exitEnded, "")
		}
	}
	// A takeover, another client's input, or a broken stream stops the sweep early; the time limit does not count.
	if rep.Stopped != "" && rep.Stopped != "the time limit ran out" {
		return exitWith(exitError1, "the sweep stopped early: %s", rep.Stopped)
	}
	return nil
}
