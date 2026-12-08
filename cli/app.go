// Package cli is wisp's command-line interface as a library: the command tree, its parsing, help, completion, and
// output. cmd/wisp wires it to a real service; tests and host programs wire it to any wisp.Service.
//
// The CLI reaches sessions only through the seams in [Config]: Connect returns the wisp.Service every session command
// uses, and the optional daemon hooks run or upgrade the managing process. Everything else (stdin, stdout, stderr,
// the environment, the terminal) is injected too, so a test runs the whole CLI in memory.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn"
	"github.com/nmeilick/wisp/internal/endpoint"
)

// Target says which managing process the CLI talks to.
type Target struct {
	// Socket is an explicit socket or named pipe path (--socket or the SOCKET environment variable). A CLI given one
	// never starts a manager of its own: it fails when nothing listens there.
	Socket string
	// Remote names a remote server (--remote or the REMOTE environment variable): a name from the remotes list, or an
	// https URL. A CLI given one never starts a manager.
	Remote string
	// Start asks Connect to start a manager when none runs. It is false for commands that must never start one,
	// such as daemon status and daemon stop.
	Start bool
	// Persist asks a manager that Connect starts to keep ended sessions across restarts ([daemon] persist). A manager
	// that already runs keeps its own setting.
	Persist bool
	// NoCleanStart asks a manager that Connect starts without Persist to keep what earlier runs kept: the config file
	// could not be read, so whether persistence is on is unknown.
	NoCleanStart bool
	// KeepEnded is how long a manager that Connect starts keeps ended sessions ([daemon] keep_ended): zero means the
	// server's default, a negative value until they are removed.
	KeepEnded time.Duration
	// RecordMax and RecordQuota are a started manager's size cap per recording and quota for its recording directory
	// ([daemon] record_max, record_quota): zero means the server's default, a negative value no limit.
	RecordMax, RecordQuota int64
	// AllowLowerServer lets an elevated CLI on Windows use a server that is not elevated (--allow-lower-server or
	// [client] allow_lower_server). Without it such a server is refused with ErrLowerServer.
	AllowLowerServer bool
	// Tokens are presented on every request: from the TOKEN and TOKENS environment variables (TOKENS holds several,
	// separated by spaces or commas), and tokens this command made, such as run --lock's.
	Tokens []string
}

// DaemonOptions are what 'daemon run' passes to Config.RunDaemon.
type DaemonOptions struct {
	// Socket is where the manager listens; empty means the default endpoint.
	Socket string
	// Persist keeps ended sessions across manager restarts.
	Persist bool
	// NoCleanStart keeps what earlier runs kept when Persist is off, because the config file could not be read.
	NoCleanStart bool
	// KeepEnded is how long the manager keeps ended sessions: zero means the server's default, a negative value
	// until they are removed.
	KeepEnded time.Duration
	// RecordMax and RecordQuota are the size cap per recording and the quota of the recording directory: zero means
	// the server's default, a negative value no limit.
	RecordMax, RecordQuota int64
	// Ready, when not nil, is written "ready\n" once the manager listens.
	Ready io.Writer
	// Listen is a TCP address to serve the API and web UI on as well (network access), such as "0.0.0.0:8443".
	Listen string
	// TLS is "auto" (TLS unless the address is loopback), "on", or "off"; empty means auto.
	TLS string
	// CertFile and KeyFile name a certificate and key; without them the server generates a self-signed pair.
	CertFile, KeyFile string
	// NoAuth lets network requests without a credential through with the daemon token's authority.
	NoAuth bool
	// TokenFile names a file whose content is added as a daemon token at start, for network clients.
	TokenFile string
	// WeakTokens accepts human-chosen token secrets.
	WeakTokens bool
	// RecordPolicy is the server's floor for recordings of typed input; clients cannot lower it.
	RecordPolicy api.RecordPolicy
}

// Config wires the CLI to its environment. Only Connect is required to reach sessions; the zero value of every other
// field picks the process's own (os.Stdin, os.Getenv, ...).
type Config struct {
	// Name is the program name shown in help and messages; empty means "wisp".
	Name string
	// EnvPrefix prefixes every environment variable the CLI reads, such as SOCKET and CONFIG; empty means "WISP_".
	EnvPrefix string
	// Version and Commit describe the build for 'version'.
	Version, Commit string

	// Connect returns the service session commands use. It is called at most once per command, lazily.
	Connect func(ctx context.Context, t Target) (wisp.Service, error)
	// RunDaemon runs the managing process in the foreground until ctx ends. Nil means this build cannot run one.
	RunDaemon func(ctx context.Context, o DaemonOptions) error
	// OpenURL opens a file or URL in the user's browser, for 'web'. Nil means 'web' prints the login page's path.
	OpenURL func(string) error
	// RemotesPath is the remotes list; empty means remotes.toml beside the default config file.
	RemotesPath string

	// Logger receives diagnostics; nil logs warnings and errors to Stderr, except while a drawn view owns the
	// terminal: without a Logger, the view's and its extensions' diagnostics are dropped.
	Logger *slog.Logger
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// LookupEnv reads the environment; nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// Environ lists the environment that 'run' passes to programs; nil means os.Environ.
	Environ func() []string
	// Getwd returns the working directory 'run' starts programs in; nil means os.Getwd.
	Getwd func() (string, error)
	// Terminal is the user's terminal for attach and play; nil derives one from Stdin and Stdout when they are
	// terminals.
	Terminal Terminal
}

// app is one run of the CLI.
type app struct {
	cfg    Config
	name   string
	prefix string
	log    *slog.Logger
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	lookup func(string) (string, bool)

	socket     string
	remoteRef  string
	allowLower bool     // --allow-lower-server
	tokens     []string // made by this command, presented from the next connection on
	configFile string
	verbose    int

	svc     wisp.Service
	con     *drawn.Console
	keys    *keyReader
	osTerm  *osTerminal
	file    *fileConfig
	fileErr error
	cmd     *cobra.Command // the command that runs, for reading the config file on connect
}

// Main runs the CLI with args (without the program name) and returns the exit code. ctx ends the command; when its
// cause is an [Interrupted], the exit code is 128 plus the signal number.
func Main(ctx context.Context, cfg Config, args []string) int {
	a := newApp(cfg)
	code := a.run(ctx, args)
	if svc, ok := a.svc.(io.Closer); ok {
		_ = svc.Close()
	}
	return code
}

func newApp(cfg Config) *app {
	a := &app{cfg: cfg, name: cfg.Name, prefix: cfg.EnvPrefix, stdin: cfg.Stdin, stdout: cfg.Stdout, stderr: cfg.Stderr,
		lookup: cfg.LookupEnv}
	if a.name == "" {
		a.name = "wisp"
	}
	if a.prefix == "" {
		a.prefix = "WISP_"
	}
	if a.stdin == nil {
		a.stdin = os.Stdin
	}
	if a.stdout == nil {
		a.stdout = os.Stdout
	}
	if a.stderr == nil {
		a.stderr = os.Stderr
	}
	if a.lookup == nil {
		a.lookup = os.LookupEnv
	}
	a.log = cfg.Logger
	if a.log == nil {
		a.log = slog.New(slog.NewTextHandler(a.stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	return a
}

// env reads the prefixed environment variable name, such as env("SOCKET") for WISP_SOCKET.
func (a *app) env(name string) string { return a.getenv(a.prefix + name) }

// getenv reads an environment variable; unset and empty read the same.
func (a *app) getenv(name string) string {
	if v, ok := a.lookup(name); ok {
		return v
	}
	return ""
}

func (a *app) run(ctx context.Context, args []string) int {
	root := a.rootCommand()
	root.SetArgs(args)
	root.SetIn(a.stdin)
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return 0
	}
	return a.report(ctx, cmd, err)
}

// report prints err the way its kind asks and returns the exit code.
func (a *app) report(ctx context.Context, cmd *cobra.Command, err error) int {
	if cause := context.Cause(ctx); cause != nil {
		if in, ok := errors.AsType[Interrupted](cause); ok {
			return 128 + in.Signal
		}
	}
	var ex *exitError
	if errors.As(err, &ex) {
		if ex.msg != "" {
			fmt.Fprintf(a.stderr, "%s: %s\n", a.name, ex.msg)
		}
		if ex.code == exitUsage && cmd != nil {
			fmt.Fprintf(a.stderr, "Run '%s --help' for usage.\n", cmd.CommandPath())
		}
		return ex.code
	}
	if e, ok := errors.AsType[*api.Error](err); ok {
		fmt.Fprintf(a.stderr, "%s: %s\n", a.name, describeAPIError(e))
		return exitCodeOf(e)
	}
	if isUsageError(err) {
		fmt.Fprintf(a.stderr, "%s: %s\n", a.name, err)
		if cmd != nil {
			fmt.Fprintf(a.stderr, "Run '%s --help' for usage.\n", cmd.CommandPath())
		}
		return exitUsage
	}
	if errors.Is(err, context.Canceled) {
		return exitError1
	}
	fmt.Fprintf(a.stderr, "%s: %s\n", a.name, err)
	return exitError1
}

// isUsageError recognizes Cobra's and pflag's parse errors, which carry no type of their own.
func isUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{"unknown flag", "unknown shorthand flag", "unknown command", "flag needs an argument",
		"invalid argument", "accepts ", "requires at least", "requires at most", "bad flag syntax",
		"if any flags in the group"} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// service connects on first use. Commands that must never start a manager pass start false.
func (a *app) service(ctx context.Context) (wisp.Service, error) {
	return a.connect(ctx, true)
}

func (a *app) connect(ctx context.Context, start bool) (wisp.Service, error) {
	if a.svc != nil {
		return a.svc, nil
	}
	if a.cfg.Connect == nil {
		return nil, fail("this build of %s cannot reach a server", a.name)
	}
	t := a.target(start)
	if a.cmd != nil && !a.cmd.Root().PersistentFlags().Changed("allow-lower-server") {
		if cfg, err := a.config(a.cmd); err == nil && cfg != nil {
			t.AllowLowerServer = cfg.Client.AllowLowerServer
		}
	}
	if t.Start && a.cmd != nil {
		if cfg, err := a.config(a.cmd); err == nil && cfg != nil {
			t.Persist = cfg.Daemon.Persist
			if cfg.Daemon.KeepEnded != "" {
				t.KeepEnded, _ = parseKeepEnded(cfg.Daemon.KeepEnded) // checked when the file was read
			}
			t.RecordMax, _ = parseRecordSize(cfg.Daemon.RecordMax)
			t.RecordQuota, _ = parseRecordSize(cfg.Daemon.RecordQuota)
		} else {
			t.NoCleanStart = true
		}
	}
	a.log.Info("connecting", "socket", t.Socket, "start", t.Start, "persist", t.Persist)
	svc, err := a.cfg.Connect(ctx, t)
	if err != nil {
		return nil, err
	}
	a.svc = svc
	return svc, nil
}

// addToken presents tok from now on: the next call reconnects with it.
func (a *app) addToken(tok string) {
	a.tokens = append(a.tokens, tok)
	// The old connection is left open: what Connect returned may be an in-process manager.
	a.svc = nil
}

func (a *app) target(start bool) Target {
	t := a.where(start)
	t.Tokens = append(endpoint.Tokens(a.env), a.tokens...)
	// Stored tokens go only to the local servers they came from: a network server refuses every request that
	// carries a token it does not know, such as one of a session removed since.
	for _, tok := range a.storedTokensFor(t) {
		if !slices.Contains(t.Tokens, tok) {
			t.Tokens = append(t.Tokens, tok)
		}
	}
	return t
}

// where is the server a command talks to, without credentials.
func (a *app) where(start bool) Target {
	t := Target{Socket: a.socket, Remote: a.remoteRef, Start: start, AllowLowerServer: a.allowLower}
	if t.Socket == "" && t.Remote == "" {
		t.Socket, t.Remote = endpoint.FromEnv(a.env)
	}
	if t.Socket != "" || t.Remote != "" {
		t.Start = false
	}
	return t
}

func (a *app) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   a.name,
		Short: "run programs in emulated terminals and drive them from scripts",
		Long: a.name + ` runs programs in emulated terminals owned by a background manager, which starts on first use.
Start a session, type into it, wait for the screen to change, and read the screen back.

A <session> is its id (_s...), its number, its name (run --name), or GROUP/MEMBER. Commands that take several
sessions also take patterns in which * matches any run of characters and ? one character; quote them for the
shell. '*' matches every session, named or not. A DUR is a number with a unit: 500ms, 5s, 2m, 1h, or 0.`,
		SilenceUsage:      true,
		SilenceErrors:     true,
		TraverseChildren:  true,
		DisableAutoGenTag: true,
		Args:              cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if v, _ := cmd.Flags().GetBool("version"); v {
				return a.printVersion(false)
			}
			// In a terminal a bare command opens the launcher; in a script or an agent's pipe it is a usage error.
			if term := a.terminal(); term != nil {
				return a.launch(cmd.Context(), cmd, &attachFlags{}, term)
			}
			return usage("give a command; '%s help' lists them", a.name)
		},
		Example: fmt.Sprintf(`  id=$(%[1]s run vim notes.txt)
  %[1]s wait $id -m notes.txt
  %[1]s do $id -k 'ihello<Esc>' -m hello
  %[1]s view $id
  %[1]s stop $id; %[1]s remove $id`, a.name),
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usage("%v", err) })
	// The global flags go before or after the command: wisp --socket X list and wisp list --socket X.
	f := root.PersistentFlags()
	f.StringVar(&a.socket, "socket", "", "talk to the server listening on PATH and never start one ("+a.prefix+"SOCKET)")
	f.StringVar(&a.remoteRef, "remote", "", "talk to the remote server NAME or URL ('remote' lists them; "+a.prefix+"REMOTE)")
	f.BoolVar(&a.allowLower, "allow-lower-server", false,
		"on Windows, let an elevated "+a.name+" use a server that is not elevated ([client] allow_lower_server)")
	f.StringVar(&a.configFile, "config", "", "read the config file at PATH ("+a.prefix+"CONFIG; empty reads none)")
	f.CountVarP(&a.verbose, "verbose", "v", "log more diagnostics to stderr (-vv for debug)")
	root.Flags().BoolP("version", "V", false, "print the version (as 'version' does)")
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		a.cmd = cmd
		if a.verbose > 0 && a.cfg.Logger == nil {
			level := slog.LevelInfo
			if a.verbose > 1 {
				level = slog.LevelDebug
			}
			a.log = slog.New(slog.NewTextHandler(a.stderr, &slog.HandlerOptions{Level: level}))
		}
		return nil
	}

	root.AddGroup(
		&cobra.Group{ID: "sessions", Title: "Sessions:"},
		&cobra.Group{ID: "input", Title: "Input:"},
		&cobra.Group{ID: "output", Title: "Output:"},
		&cobra.Group{ID: "more", Title: "Groups, recordings, and the server:"},
		&cobra.Group{ID: "other", Title: "Other:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = group
			a.prepare(c)
			root.AddCommand(c)
		}
	}
	add("sessions", a.runCommand(), a.startCommand(), a.listCommand(), a.statusCommand(), a.stopCommand(),
		a.removeCommand(), a.respawnCommand(), a.renameCommand(), a.updateCommand(), a.ackCommand(), a.leaseCommand(),
		a.eventsCommand(), a.pauseCommand(), a.resumeCommand())
	add("input", a.doCommand(), a.keyCommand(), a.typeCommand(), a.pasteCommand(), a.resizeCommand(),
		a.suggestionCommand())
	add("output", a.viewCommand(), a.pngCommand(), a.waitCommand(), a.attachCommand(), a.sweepCommand(),
		a.commandsCommand())
	add("more", a.alertCommand(), a.recordCommand(), a.playCommand(), a.groupCommand(), a.scriptCommand(), a.daemonCommand(),
		a.sessionsCommand(), a.tokenCommand(), a.webCommand(), a.remoteCommand())
	add("other", a.configCommand(), a.completionCommand(), a.versionCommand())
	for _, c := range a.hiddenCommands() {
		a.prepare(c)
		c.Hidden = true
		root.AddCommand(c)
	}
	for _, c := range a.helpTopics() {
		root.AddCommand(c)
	}
	root.SetHelpCommand(a.helpCommand(root))
	root.SetHelpCommandGroupID("other")
	root.SetHelpTemplate(helpTemplate)
	a.prepare(root)
	return root
}

// prepare applies the settings every command shares, recursively.
func (a *app) prepare(c *cobra.Command) {
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.DisableAutoGenTag = true
	c.Flags().SortFlags = false
	c.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usage("%v", err) })
	if c.ValidArgsFunction == nil && strings.Contains(c.Use, "<session>") {
		c.ValidArgsFunction = a.completeSessions
	}
	for _, sub := range c.Commands() {
		a.prepare(sub)
	}
}

// Interrupted is the cancel cause cmd/wisp gives the context when a signal arrives; Main then exits 128+Signal.
type Interrupted struct {
	Signal int
}

func (i Interrupted) Error() string { return fmt.Sprintf("interrupted by signal %d", i.Signal) }

// args validators that report usage errors in one style.

func exactArgs(n int, names string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < n {
			return usage("missing %s", names)
		}
		if len(args) > n {
			return usage("unexpected argument %q", args[n])
		}
		return nil
	}
}

func minArgs(n int, names string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < n {
			return usage("missing %s", names)
		}
		return nil
	}
}

func rangeArgs(lo, hi int, names string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < lo {
			return usage("missing %s", names)
		}
		if len(args) > hi {
			return usage("unexpected argument %q", args[hi])
		}
		return nil
	}
}

func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usage("unexpected argument %q", args[0])
	}
	return nil
}

func platform() string { return runtime.GOOS + "-" + runtime.GOARCH }
