package cli

import (
	"context"
	_ "embed"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/render/fonts"
)

//go:embed agent.md
var agentHelp string

const conditionsHelp = `Conditions are what wait, run, do, and record start wait for. Several are alternatives: the first that
holds wins. --and joins the conditions before and after it into one that needs both (up to 8).

conditions:
  -m, --match TEXT   TEXT is on a line of the screen, or was on a line that scrolled into the history while waiting.
                     Lines are matched as the program wrote them: wrapped rows are joined, empty cells inside a line
                     are spaces, and spaces it wrote at the end of a screen line count, so -m '$ ' meets a bare
                     prompt. TEXT has at most 4 KiB and no line breaks.
  --gone TEXT        TEXT, on the screen when the wait started or later, is gone from it. Text that never came never
                     meets it.
  --fail TEXT        ends the wait at once with outcome failed (exit 1) when TEXT appears; not with --and
  -e, --ended        the program has ended, however it ended
  --settled DUR      the screen changed (text or a style) after the start, and then its text stayed the same for DUR
                     with no output left to process. Use it, not -i, after a key or a resize.
  -i, --idle DUR     the screen's text has not changed for DUR
  --changed          the text of some line changed after the start
  --hidden-input     the terminal reads input without echo, as password prompts do (not on Windows ConPTY)
  --hit NAME         the alert NAME ('*': any alert) hit after the latest input (see 'alert')
  --prompt           the shell shows its primary prompt (OSC 133)
  --command-ended    a shell command ended (OSC 133); -j carries its record
  --alt-screen       the terminal shows its alternate screen; --no-alt-screen its normal one
  --foreground NAME  the terminal's foreground program is NAME

modifiers:
  --icase            --match, --gone, and --fail ignore case
  --regex            --match, --gone, and --fail take an RE2 regular expression, matched per line; ^ and $ are
                     the line's ends
  --after-input      only what is new since the latest input counts: --match needs TEXT on a line that did not show
                     it at the input; -e, --prompt, --hit need an event after it
  --since SEQ        only what changed after the session seq SEQ counts (from an outcome line or a status)
  --after-hit N      with --hit: hits numbered above N count, instead of those after the latest input
  -t, --timeout DUR  give up after DUR (default 30s, at most the server's limit of 10m)

Without a condition, --since SEQ or --after-input alone waits until some line's text changes after that point.

--after-input makes a prompt a reliable sign that a command is done: after typing 'make' and Enter at '$ ', the echo
on the prompt's row does not meet -m '$ ', and the next prompt does. In 'do', conditions right after input always
count from that input, and the typed text's echo on the cursor's line is no match unless --no-echo.`

func (a *app) envHelp() string {
	p := a.prefix
	return fmt.Sprintf(`Environment variables (flags override them; they override the config file):

  %[1]sSOCKET   the server's socket or named pipe; commands never start a server then
  %[1]sREMOTE   a remote server's name or URL, used when no socket is set
  %[1]sCONFIG   the config file (empty: read none)
  %[1]sTOKEN    a token to present on every request
  %[1]sTOKENS   several tokens, separated by spaces, commas, tabs, or line breaks
  %[1]sSIZE     default terminal size for run and sweep -- CMD (WxH)
  %[1]sSCROLLBACK  default history memory for run (8M, 1G, ...)
  %[1]sKEY      the attach detach key (^Q, <C-a>, Ctrl-b)
  %[1]sSTART    the start file of start and do --use (empty: read none)
  %[1]sEDITOR   the editor of 'config edit' and start's e (then VISUAL, EDITOR)
  %[1]sSESSION  set inside sessions to the session's id
  %[1]sASSISTANT  1 marks input from key, type, paste, and do as an assistant's (do --assistant)
  SHELL         the program of new shell sessions in the drawn view and of start --record (else sh;
                COMSPEC on Windows)
  PAGER         pages a session's history from the drawn view's menu (else less -R; more on Windows)
  XDG_CONFIG_HOME, XDG_STATE_HOME, XDG_RUNTIME_DIR, HOME   where the config file, the state directory, and the
                server's socket live (APPDATA and LOCALAPPDATA on Windows)
  NO_COLOR      no effect: the CLI prints no colors`, p)
}

func (a *app) helpTopics() []*cobra.Command {
	return []*cobra.Command{
		{Use: "conditions", Short: "what wait, run, and do wait for", Long: conditionsHelp},
		{Use: "env", Short: "the environment variables the CLI reads", Long: a.envHelp()},
		{Use: "agent", Short: "a guide for coding assistants that drive " + a.name, Long: a.agentText()},
	}
}

func (a *app) agentText() string {
	return strings.ReplaceAll(agentHelp, "wisp ", a.name+" ")
}

// helpCommand prints help for a command or a topic; 'help agent' prints the assistant guide as it is, ready to save
// as a skill file.
func (a *app) helpCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:   "help [command|topic]",
		Short: "help for a command, or a topic: conditions, config, env, agent",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "agent" || args[0] == "llm-skill") {
				fmt.Fprint(a.stdout, a.agentText())
				return nil
			}
			c, rest, err := root.Find(args)
			if err != nil || c == nil || len(rest) > 0 {
				return usage("unknown help topic %q; '%s help' lists the commands", strings.Join(args, " "), a.name)
			}
			c.SetOut(a.stdout)
			return c.Help()
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
			var out []cobra.Completion
			for _, c := range root.Commands() {
				if !c.Hidden && strings.HasPrefix(c.Name(), toComplete) {
					out = append(out, c.Name())
				}
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		},
	}
}

func (a *app) versionCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "print the version",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.printVersion(jsonOut)
		},
	}
	cmd.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the version and capabilities as JSON")
	return cmd
}

func (a *app) printVersion(jsonOut bool) error {
	v := a.cfg.Version
	if v == "" {
		v = "dev"
	}
	commit := a.cfg.Commit
	if commit == "" {
		commit = "unknown"
	}
	if jsonOut {
		return a.printJSON(map[string]any{
			"product":   a.name,
			"version":   v,
			"commit":    commit,
			"api":       api.APIVersion,
			"platform":  platform(),
			"go":        runtime.Version(),
			"fonts":     fonts.Pack(),
			"daemon":    a.cfg.RunDaemon != nil,
			"autostart": a.cfg.Connect != nil,
			"limits":    api.DefaultLimits(),
		})
	}
	fmt.Fprintf(a.stdout, "%s %s (%s, %s, fonts %s)\n", a.name, v, commit, platform(), fonts.Pack())
	return nil
}

func (a *app) completionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:       "completion bash|zsh|fish|powershell",
		Short:     "print a shell completion script",
		ValidArgs: []string{"bash", "zsh", "fish", "powershell"},
		Long: `Prints a completion script for the shell. Session arguments complete with the names and numbers of running
sessions; completing never starts a server.`,
		Example: `  eval "$(wisp completion bash)"
  wisp completion zsh > "${fpath[1]}/_wisp"
  wisp completion fish | source
  wisp completion powershell | Out-String | Invoke-Expression`,
		Args: exactArgs(1, "the shell: bash, zsh, fish, or powershell"),
		RunE: func(cmd *cobra.Command, args []string) error {
			root := cmd.Root()
			switch args[0] {
			case "bash":
				return root.GenBashCompletionV2(a.stdout, true)
			case "zsh":
				return root.GenZshCompletion(a.stdout)
			case "fish":
				return root.GenFishCompletion(a.stdout, true)
			case "powershell":
				return root.GenPowerShellCompletionWithDesc(a.stdout)
			}
			return usage("unknown shell %q: expected bash, zsh, fish, or powershell", args[0])
		},
	}
	return cmd
}

// hiddenCommands keep older command names working: shutdown, diag, llm-skill.
func (a *app) hiddenCommands() []*cobra.Command {
	var ifIdle, jsonOut bool
	shutdown := &cobra.Command{
		Use:   "shutdown",
		Short: "stop the server and its sessions (daemon stop)",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.forward(cmd, []string{"daemon", "stop"}, map[string]bool{"if-idle": ifIdle, "json": jsonOut})
		},
	}
	shutdown.Flags().BoolVar(&ifIdle, "if-idle", false, "refuse unless nothing runs")
	shutdown.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the result as JSON")
	var diagJSON bool
	diag := &cobra.Command{
		Use:   "diag",
		Short: "the server's state (daemon status)",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.forward(cmd, []string{"daemon", "status"}, map[string]bool{"json": diagJSON})
		},
	}
	diag.Flags().BoolVarP(&diagJSON, "json", "j", false, "print as JSON")
	skill := &cobra.Command{
		Use:   "llm-skill",
		Short: "the assistant guide (help agent)",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(a.stdout, a.agentText())
			return nil
		},
	}
	return []*cobra.Command{shutdown, diag, skill}
}

// forward runs another command of the tree with boolean flags set.
func (a *app) forward(cmd *cobra.Command, path []string, flags map[string]bool) error {
	target, _, err := cmd.Root().Find(path)
	if err != nil {
		return err
	}
	for name, on := range flags {
		if on {
			if err := target.Flags().Set(name, "true"); err != nil {
				return err
			}
		}
	}
	target.SetContext(cmd.Context())
	return target.RunE(target, nil)
}

// completeSessions offers the names and numbers of sessions, without ever starting a server.
func (a *app) completeSessions(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
	if len(args) > 0 && !strings.Contains(cmd.Use, "<session>...") {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Second)
	defer cancel()
	svc, err := a.connect(ctx, false)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	list, err := svc.List(ctx, api.Filter{})
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var out []cobra.Completion
	for _, s := range list {
		desc := sessionState(s, time.Now())
		if s.Process != nil {
			desc += ": " + argvString(s.Process.Argv)
		}
		if s.Name != "" && strings.HasPrefix(s.Name, toComplete) {
			out = append(out, cobra.CompletionWithDesc(s.Name, desc))
		} else if n := fmt.Sprint(s.Number); s.Number > 0 && strings.HasPrefix(n, toComplete) {
			out = append(out, cobra.CompletionWithDesc(n, desc))
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}
