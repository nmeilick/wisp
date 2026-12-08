package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
)

// assistantInput reports whether input the CLI sends is an assistant's: the flag, or a true ASSISTANT environment
// variable.
func (a *app) assistantInput(flag bool) bool {
	switch strings.ToLower(a.env("ASSISTANT")) {
	case "1", "true", "yes", "on":
		return true
	}
	return flag
}

func (a *app) pauseCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "pause <session>",
		Short: "pause the session's assistants",
		Long: `Pauses the assistants of a session until 'resume': tokens that may watch or suggest but not type see nothing
of the session (every request fails with paused, and their streams end), and input marked as an assistant's waits.
Afterwards assistants never get the records of the commands that ran meanwhile, only their count; what stays on the
screen stays readable, so clear it if it shows something private. Pausing and resuming need the operate role, so an
assistant cannot resume itself.`,
		Example: "  wisp pause sh\n  wisp resume sh",
		Args:    exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.patch(cmd.Context(), args[0], api.SessionPatch{Paused: api.Some(true)}, jsonOut)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) resumeCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "resume <session>",
		Short: "let the session's assistants see it again",
		Args:  exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.patch(cmd.Context(), args[0], api.SessionPatch{Paused: api.Some(false)}, jsonOut)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the session as JSON")
	return cmd
}

func (a *app) suggestionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "suggestion",
		Aliases: []string{"suggestions", "suggest"},
		Short:   "input an assistant proposes for a person to accept: add, list, accept, dismiss",
		Long: `An assistant that may watch a session but not type into it (a suggest token) proposes input with
'suggestion add'. A person sees open proposals with 'suggestion list', in 'status', and in drawn views, and types one
with their own rights with 'suggestion accept', which pastes it at the cursor (and presses Enter with --enter). A
session has at most one open proposal; a new one replaces it, and 'suggestion dismiss' withdraws it. The session
keeps the proposal, so it survives a restart of the server's manager.`,
		Args: noArgs,
	}
	var note, by string
	add := &cobra.Command{
		Use:     "add <session> TEXT",
		Short:   "propose input for a session",
		Example: "  wisp suggestion add sh 'make test' --note 'the build passed; run the tests next'",
		Args:    exactArgs(2, "<session> and TEXT"),
		RunE: func(cmd *cobra.Command, args []string) error {
			sg := api.Suggestion{Text: args[1], Note: note, By: by}
			if err := sg.Validate(); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			return a.patch(cmd.Context(), args[0], api.SessionPatch{Suggestion: api.Some(sg)}, false)
		},
	}
	add.Flags().StringVar(&note, "note", "", "explain the proposal to the person")
	add.Flags().StringVar(&by, "by", "assistant", "the name the person sees")
	var listJSON bool
	list := &cobra.Command{
		Use:     "list [<session>...]",
		Aliases: []string{"ls"},
		Short:   "list open proposals (of every session by default)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.service(ctx)
			if err != nil {
				return err
			}
			var infos []api.SessionInfo
			if len(args) == 0 {
				if infos, err = svc.List(ctx, api.Filter{}); err != nil {
					return err
				}
			}
			for _, ref := range args {
				s, err := a.session(ctx, ref)
				if err != nil {
					return err
				}
				in, err := s.Status(ctx)
				if err != nil {
					return err
				}
				infos = append(infos, in)
			}
			type row struct {
				Session    string         `json:"session"`
				Suggestion api.Suggestion `json:"suggestion"`
			}
			rows := []row{}
			for _, in := range infos {
				if sg := suggestionOf(in); sg != nil {
					rows = append(rows, row{Session: sessionLabel(in), Suggestion: *sg})
				}
			}
			if listJSON {
				return a.printJSON(rows)
			}
			for _, r := range rows {
				by := r.Suggestion.By
				if by == "" {
					by = "-"
				}
				fmt.Fprintf(a.stdout, "%s\t%s\t%q", r.Session, by, r.Suggestion.Text)
				if r.Suggestion.Note != "" {
					fmt.Fprintf(a.stdout, "\t%q", r.Suggestion.Note)
				}
				fmt.Fprintln(a.stdout)
			}
			return nil
		},
	}
	list.Flags().BoolVarP(&listJSON, "json", "j", false, "print the proposals as JSON")
	var enter bool
	accept := &cobra.Command{
		Use:   "accept <session>",
		Short: "type the session's open proposal with your own rights, and withdraw it",
		Long: `Pastes the session's open proposal at the cursor as your own input, prints it, and withdraws it. Nothing runs
unless --enter presses Enter after it; the assistant may replace its proposal at any time, so check the list first.
Accepting needs the operate role on the session, like any input.`,
		Example: "  wisp suggestion accept sh\n  wisp suggestion accept sh --enter",
		Args:    exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			in, err := s.Status(ctx)
			if err != nil {
				return err
			}
			sg := suggestionOf(in)
			if sg == nil {
				return fail("%s has no open suggestion", args[0])
			}
			steps := []api.Step{{Paste: sg.Text}}
			if enter {
				steps = append(steps, api.Step{Keys: []string{"enter"}})
			}
			if _, err := s.Input(ctx, api.Batch{Steps: steps}); err != nil {
				return err
			}
			fmt.Fprintln(a.stdout, sg.Text)
			// Withdraw only what was typed: a proposal the assistant replaced meanwhile stays open.
			if in, err = s.Status(ctx); err != nil {
				return err
			}
			if now := suggestionOf(in); now == nil || now.Text != sg.Text || !now.At.Equal(sg.At) {
				fmt.Fprintf(a.stderr, "%s: the assistant changed its proposal meanwhile; the new one stays open\n", a.name)
				return nil
			}
			_, err = s.Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{})})
			return err
		},
	}
	accept.Flags().BoolVar(&enter, "enter", false, "press Enter after the proposal")
	dismiss := &cobra.Command{
		Use:   "dismiss <session>",
		Short: "withdraw the session's open proposal",
		Args:  exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.patch(cmd.Context(), args[0], api.SessionPatch{Suggestion: api.Some(api.Suggestion{})}, false)
		},
	}
	cmd.AddCommand(add, list, accept, dismiss)
	return cmd
}

func suggestionOf(in api.SessionInfo) *api.Suggestion {
	if in.Attention == nil {
		return nil
	}
	return in.Attention.Assistant.Suggestion
}

// assistantStatus words the assistant part of the attention section for status; empty when there is nothing to say.
func assistantStatus(as api.AssistantInfo, now time.Time) string {
	var parts []string
	if as.Paused {
		parts = append(parts, "paused "+formatAge(now.Sub(as.PausedAt))+" ago")
	}
	if as.Unseen > 0 {
		parts = append(parts, fmt.Sprintf("%d commands unseen", as.Unseen))
	}
	if as.Waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d inputs waiting (%s)", as.Waiting, as.Yield))
	}
	if as.Refused > 0 {
		parts = append(parts, fmt.Sprintf("%d inputs refused", as.Refused))
	}
	return strings.Join(parts, ", ")
}
