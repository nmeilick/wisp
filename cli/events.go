package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
)

func (a *app) eventsCommand() *cobra.Command {
	var group string
	var meta []string
	var idle, timeout time.Duration
	idleFlag := durationFlag{d: &idle}
	tFlag := durationFlag{d: &timeout}
	var count int
	var verbose, jsonOut bool
	cmd := &cobra.Command{
		Use:   "events [<session>...]",
		Short: "follow what happens to sessions",
		Long: `Prints a line for each thing that happens to the sessions, as it happens: the time, the session, and what
happened:

  14:02:07  3 build  started: make -j8
  14:02:31  3 build  bell
  14:02:40  3 build  notification: Build: done
  14:02:41  3 build  hit 1 error: make: *** [all] Error 2
  14:02:41  3 build  failed 2

Sessions start, end (done, failed N, stopped, ...), are removed, and renamed; programs ring the bell, send
notifications, and ask for a password ("password?"); alerts hit; writers attach and detach; shells report the end of a
command ("command_ended N exit=CODE"). Without sessions every session counts, also those started later.

It runs until interrupted, until --count events came (exit 0), until -t passes (exit 0, or 3 with --count), or until
the server shuts down (exit 0, or 4 with --count).`,
		Example: `  wisp events
  wisp events 'ci-*' -i 30s
  wisp events build --count 1 -t 10m -j`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			f := api.EventFilter{Group: group}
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
			if count < 0 {
				return usage("--count must not be negative")
			}
			if len(args) == 1 && isPattern(args[0]) && args[0] != "*" {
				if err := checkRef(args[0]); err != nil {
					return err
				}
				f.Match = args[0]
			} else if len(args) > 0 && !(len(args) == 1 && args[0] == "*") {
				ps, errs, err := a.pick(ctx, args, pickOptions{})
				if err != nil {
					return err
				}
				for ref, e := range errs {
					return fmt.Errorf("%s: %w", ref, e)
				}
				for _, p := range ps {
					f.Sessions = append(f.Sessions, p.id)
				}
			}
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			es, err := svc.Events(ctx, f)
			if err != nil {
				return err
			}
			defer func() { _ = es.Close(context.WithoutCancel(ctx)) }()
			ev := &eventPrinter{a: a, verbose: verbose, json: jsonOut, idle: idle, known: map[api.ID]api.SessionInfo{},
				quiet: map[api.ID]bool{}}
			frames := make(chan received)
			go func() {
				for {
					fr, err := es.Recv(ctx)
					select {
					case frames <- received{fr, err}:
					case <-ctx.Done():
						return
					}
					if err != nil {
						return
					}
				}
			}()
			var tick <-chan time.Time
			if idle > 0 {
				t := time.NewTicker(min(idle/4+time.Millisecond, time.Second))
				defer t.Stop()
				tick = t.C
			}
			for {
				select {
				case it := <-frames:
					if err := it.err; err != nil {
						if errors.Is(err, io.EOF) {
							if count > 0 {
								return exitWith(exitEnded, "")
							}
							return nil
						}
						if errors.Is(err, context.DeadlineExceeded) && timeout > 0 {
							if count > 0 {
								return exitWith(exitTimeout, "%d of %d events came within %s", ev.n, count, formatDuration(timeout))
							}
							return nil
						}
						return err
					}
					fr := it.f
					if end, ok := fr.(api.End); ok {
						fmt.Fprintf(a.stderr, "%s: the events stream ended (%s)\n", a.name, end.Reason)
						if count > 0 {
							return exitWith(exitEnded, "")
						}
						return nil
					}
					ev.frame(fr)
				case <-tick:
					ev.checkIdle(time.Now())
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.DeadlineExceeded) && timeout > 0 {
						if count > 0 {
							return exitWith(exitTimeout, "%d of %d events came within %s", ev.n, count, formatDuration(timeout))
						}
						return nil
					}
					return ctx.Err()
				}
				if count > 0 && ev.n >= count {
					return nil
				}
			}
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&group, "group", "", "only the sessions of group NAME")
	fl.StringArrayVar(&meta, "meta", nil, "only sessions whose metadata has K=V (repeatable)")
	fl.VarP(&idleFlag, "idle", "i", `also print "idle" when a session's text has not changed for DUR, and "active" after`)
	fl.IntVar(&count, "count", 0, "exit after N events")
	fl.VarP(&tFlag, "timeout", "t", "exit after DUR")
	fl.BoolVar(&verbose, "verbose", false, "also print changes of the title, directory, foreground program, size, and viewers")
	fl.BoolVarP(&jsonOut, "json", "j", false, "print the stream's frames as JSON lines")
	return cmd
}

// eventPrinter turns events frames into lines, remembering each session to tell what changed.
type eventPrinter struct {
	a       *app
	verbose bool
	json    bool
	idle    time.Duration
	synced  bool
	n       int
	known   map[api.ID]api.SessionInfo
	quiet   map[api.ID]bool
}

func (p *eventPrinter) frame(f api.Frame) {
	if p.json {
		if p.synced {
			p.n++
		}
		if _, ok := f.(api.Synced); ok {
			p.synced = true
		}
		if data, bin, err := api.EncodeFrame(f); err == nil && !bin {
			fmt.Fprintf(p.a.stdout, "%s\n", data)
		}
		p.track(f)
		return
	}
	switch fr := f.(type) {
	case api.Synced:
		p.synced = true
	case api.Resync:
		p.synced = false
		p.known = map[api.ID]api.SessionInfo{}
	case api.Upsert:
		old, had := p.known[fr.ID]
		cur := merge(old, fr)
		p.known[fr.ID] = cur
		if p.synced {
			for _, what := range p.changes(old, cur, had, fr.Sections) {
				p.line(cur, what)
			}
		}
	case api.Gone:
		info := p.known[fr.ID]
		delete(p.known, fr.ID)
		if info.ID == "" {
			info.ID = fr.ID
		}
		switch fr.Reason {
		case api.GoneRemoved:
			p.line(info, "removed")
		default:
			p.line(info, "no longer picked")
		}
	case api.Happened:
		info := p.known[fr.ID]
		if info.ID == "" {
			info.ID = fr.ID
		}
		p.line(info, happenedText(fr))
	}
}

// track keeps the table current in JSON mode too, for idle lines.
func (p *eventPrinter) track(f api.Frame) {
	switch fr := f.(type) {
	case api.Upsert:
		p.known[fr.ID] = merge(p.known[fr.ID], fr)
	case api.Gone:
		delete(p.known, fr.ID)
	}
}

func merge(old api.SessionInfo, u api.Upsert) api.SessionInfo {
	cur := u.Session
	keep := func(s api.Section) bool {
		for _, x := range u.Sections {
			if x == s {
				return false
			}
		}
		return true
	}
	if keep(api.SectionProcess) && cur.Process == nil {
		cur.Process = old.Process
	}
	if keep(api.SectionTerminal) && cur.Terminal == nil {
		cur.Terminal = old.Terminal
	}
	if keep(api.SectionActivity) && cur.Activity == nil {
		cur.Activity = old.Activity
	}
	if keep(api.SectionAttention) && cur.Attention == nil {
		cur.Attention = old.Attention
	}
	if keep(api.SectionRecording) && cur.Recording == nil {
		cur.Recording = old.Recording
	}
	if keep(api.SectionShell) && cur.Shell == nil {
		cur.Shell = old.Shell
	}
	if keep(api.SectionPolicy) && cur.Policy == nil {
		cur.Policy = old.Policy
	}
	if keep(api.SectionClients) && cur.Clients == nil {
		cur.Clients = old.Clients
	}
	if keep(api.SectionOver) && cur.Over == nil {
		cur.Over = old.Over
	}
	return cur
}

// changes lists what an upsert changed, in words.
func (p *eventPrinter) changes(old, cur api.SessionInfo, had bool, sections []api.Section) []string {
	var out []string
	if !had {
		if cur.Process != nil {
			out = append(out, "started: "+argvString(cur.Process.Argv))
		} else {
			out = append(out, "appeared")
		}
		return out
	}
	if old.Name != cur.Name {
		if cur.Name == "" {
			out = append(out, "unnamed")
		} else {
			out = append(out, "renamed to "+cur.Name)
		}
	}
	if op, cp := old.Process, cur.Process; cp != nil {
		switch {
		case op != nil && op.State != cp.State && cp.State == api.StateEnded:
			out = append(out, exitWord(cp.Exit))
		case op != nil && op.State != cp.State && cp.State == api.StateLost:
			out = append(out, "lost")
		case op != nil && op.State != cp.State && cp.State == api.StateRunning:
			out = append(out, "started: "+argvString(cp.Argv))
		}
		if p.verbose && op != nil && fgName(op) != fgName(cp) && fgName(cp) != "" {
			out = append(out, "foreground: "+fgName(cp))
		}
	}
	if ot, ct := old.Terminal, cur.Terminal; ct != nil {
		if hidden(ct) && (ot == nil || !hidden(ot)) {
			out = append(out, "password?")
		}
		if p.verbose && ot != nil {
			if ot.Title != ct.Title {
				out = append(out, fmt.Sprintf("title: %q", ct.Title))
			}
			if dirOf(ot) != dirOf(ct) {
				out = append(out, "cwd: "+dirOf(ct))
			}
			if ot.Cols != ct.Cols || ot.Rows != ct.Rows {
				out = append(out, fmt.Sprintf("size: %dx%d", ct.Cols, ct.Rows))
			}
		}
	}
	if oc, cc := old.Clients, cur.Clients; cc != nil && oc != nil {
		switch {
		case oc.Writer == nil && cc.Writer != nil:
			out = append(out, "writer attached: "+writerName(cc.Writer))
		case oc.Writer != nil && cc.Writer == nil:
			out = append(out, "writer detached")
		case oc.Writer != nil && cc.Writer != nil && oc.Writer.ID != cc.Writer.ID:
			out = append(out, "writer changed: "+writerName(cc.Writer))
		}
		if p.verbose && oc.Viewers != cc.Viewers {
			out = append(out, fmt.Sprintf("viewers: %d", cc.Viewers))
		}
	}
	if oa, ca := old.Attention, cur.Attention; p.verbose && oa != nil && ca != nil && oa.Seen != ca.Seen {
		out = append(out, "seen")
	}
	if oa, ca := old.Attention, cur.Attention; ca != nil && (oa == nil || oa.Flag != ca.Flag) {
		if ca.Flag != "" {
			out = append(out, "attention: "+ca.Flag)
		} else if oa != nil {
			out = append(out, "attention cleared")
		}
	}
	return out
}

func fgName(p *api.ProcessInfo) string {
	if p == nil || p.Foreground == nil {
		return ""
	}
	return p.Foreground.Name
}

func hidden(t *api.TerminalInfo) bool { return t != nil && t.HiddenInput != nil && *t.HiddenInput }

func dirOf(t *api.TerminalInfo) string {
	if t == nil || t.Dir == nil {
		return ""
	}
	return t.Dir.Path
}

func writerName(w *api.ClientRef) string {
	if w.Label != "" {
		return w.Label
	}
	return string(w.ID)
}

func happenedText(h api.Happened) string {
	switch h.Kind {
	case api.EventBell:
		return "bell"
	case api.EventNotification:
		if n := h.Notification; n != nil {
			if n.Title != "" {
				return "notification: " + n.Title + ": " + n.Text
			}
			return "notification: " + n.Text
		}
		return "notification"
	case api.EventAlert:
		if hit := h.Hit; hit != nil {
			return fmt.Sprintf("hit %d %s: %s", hit.N, strings.Join(hit.Alerts, ","), hit.Line)
		}
		return "hit"
	case api.EventCommand:
		if c := h.Command; c != nil {
			exit := "-"
			if c.Exit != nil {
				exit = fmt.Sprint(*c.Exit)
			}
			return fmt.Sprintf("command_ended %d exit=%s", c.N, exit)
		}
		return "command_ended"
	case api.EventRecording:
		if s := h.Segment; s != nil {
			return fmt.Sprintf("recording %s: %s", s.Reason, s.Path)
		}
		return "recording"
	}
	return string(h.Kind)
}

func (p *eventPrinter) line(info api.SessionInfo, what string) {
	p.n++
	num := string(info.ID)
	if info.Number > 0 {
		num = fmt.Sprint(info.Number)
	}
	name := info.Name
	if name == "" {
		name = "-"
	}
	fmt.Fprintf(p.a.stdout, "%s  %s %s  %s\n", time.Now().Format("15:04:05"), num, name, what)
}

// checkIdle prints idle and active transitions from the sessions' last text change.
func (p *eventPrinter) checkIdle(now time.Time) {
	if p.idle <= 0 || !p.synced {
		return
	}
	for id, info := range p.known {
		if info.Activity == nil || info.Process == nil || info.Process.State != api.StateRunning {
			continue
		}
		quiet := now.Sub(info.Activity.LastText) >= p.idle
		if quiet == p.quiet[id] {
			continue
		}
		p.quiet[id] = quiet
		word := "active"
		if quiet {
			word = "idle"
		}
		if p.json {
			p.n++
			_ = p.a.printJSONLine(map[string]any{"type": word, "id": id})
		} else {
			p.line(info, word)
		}
	}
}
