package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
)

func (a *app) alertCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "alert",
		Aliases: []string{"alerts"},
		Short:   "watch sessions for texts: add, list, remove",
		Long: `An alert watches a session's screen for TEXT, on lines as 'wait -m' matches them: a line that comes to show
it is a hit. A hit marks the session with ! in 'list' until 'ack', is an event ('events'), a mark in an active
recording, and what 'wait --hit NAME' waits for. Each line fires once: a spinner or a typed answer on it does not fire
again, so put an alert on a line that changes when a dialog is reused. 'run --alert NAME=TEXT' adds alerts from the
program's first byte, with the defaults from [alerts] in the config file.`,
		Args: noArgs,
	}
	var icase, regex, jsonOut bool
	add := &cobra.Command{
		Use:     "add <session> NAME=TEXT",
		Short:   "add an alert, or replace the one with that name",
		Example: "  wisp alert add build 'error=error:' --icase\n  wisp alert add build 'err=^ERROR:' --regex",
		Args:    exactArgs(2, "<session> and NAME=TEXT"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name, text, err := parseKV(args[1], "alert")
			if err != nil {
				return usage("%v", err)
			}
			al := api.Alert{Name: name, When: api.Condition{ICase: icase}}
			if regex {
				al.When.Regex = text
			} else {
				al.When.Text = text
			}
			if err := al.Validate("", api.DefaultLimits()); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			if err := s.PutAlert(ctx, al); err != nil {
				return err
			}
			if jsonOut {
				return a.printJSON(map[string]any{"session": s.ID(), "alert": al})
			}
			return nil
		},
	}
	add.Flags().BoolVar(&icase, "icase", false, "TEXT matches regardless of case")
	add.Flags().BoolVar(&regex, "regex", false, "TEXT is an RE2 regular expression")
	add.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the alert as JSON")
	var listJSON bool
	list := &cobra.Command{
		Use:   "list [<session>...]",
		Short: "list the alerts of sessions (all sessions by default)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				args = []string{"*"}
			}
			ps, errs, err := a.pick(ctx, args, pickOptions{lenient: len(args) == 1 && args[0] == "*"})
			if err != nil {
				return err
			}
			for ref, e := range errs {
				return fmt.Errorf("%s: %w", ref, e)
			}
			type entry struct {
				ID     api.ID      `json:"id"`
				Name   string      `json:"name,omitzero"`
				Alerts []api.Alert `json:"alerts"`
			}
			var out []entry
			rows := [][]string{{"SESSION", "ALERT", "WATCHES"}}
			for _, p := range ps {
				s := svc.Session(p.id)
				alerts, err := s.Alerts(ctx)
				if err != nil {
					return err
				}
				info := p.info
				if info.ID == "" {
					if st, err := s.Status(ctx); err == nil {
						info = st
					}
				}
				if alerts == nil {
					alerts = []api.Alert{}
				}
				out = append(out, entry{ID: p.id, Name: info.Name, Alerts: alerts})
				for _, al := range alerts {
					rows = append(rows, []string{sessionLabel(info), al.Name, describeCond(al.When)})
				}
			}
			if listJSON {
				if out == nil {
					out = []entry{}
				}
				return a.printJSON(map[string]any{"sessions": out})
			}
			if len(rows) > 1 {
				table(a.stdout, rows)
			}
			return nil
		},
	}
	list.Flags().BoolVarP(&listJSON, "json", "j", false, `print {"sessions": [{"id", "name", "alerts"}]}`)
	remove := &cobra.Command{
		Use:     "remove <session> NAME",
		Aliases: []string{"rm"},
		Short:   "remove an alert",
		Args:    exactArgs(2, "<session> and the alert's NAME"),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.session(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return s.DeleteAlert(cmd.Context(), args[1])
		},
	}
	cmd.AddCommand(list, add, remove)
	return cmd
}

// describeCond words a condition the way the condition flags would write it.
func describeCond(c api.Condition) string {
	if len(c.All) > 0 {
		s := ""
		for i, sub := range c.All {
			if i > 0 {
				s += " --and "
			}
			s += describeCond(sub)
		}
		return s
	}
	mod := ""
	if c.ICase {
		mod = " --icase"
	}
	switch c.Kind() {
	case api.CondText:
		if c.Regex != "" {
			return fmt.Sprintf("--regex %q%s", c.Regex, mod)
		}
		return fmt.Sprintf("%q%s", c.Text, mod)
	case api.CondIdle:
		return "--idle " + formatDuration(c.Idle.Std())
	case api.CondForeground:
		return "--foreground " + c.Foreground
	case api.CondAltScreen:
		if c.AltScreen != nil && !*c.AltScreen {
			return "--no-alt-screen"
		}
		return "--alt-screen"
	default:
		return "--" + c.Kind()
	}
}
