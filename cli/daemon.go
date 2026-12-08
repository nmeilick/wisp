package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// ErrNotRunning is what Config.Connect returns (wrapped is fine) when it was asked not to start a server and none
// answers. Commands that inspect or stop the server tell it apart from other failures.
var ErrNotRunning = errors.New("no server is running")

// ErrLowerServer is what Config.Connect returns (wrapped is fine) when the running server is not elevated while the
// CLI is (Windows), and the user did not allow that.
var ErrLowerServer = errors.New("the running server is not elevated; pass --allow-lower-server or stop it")

func (a *app) daemonCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "daemon",
		Aliases: []string{"server"},
		Short:   "the background server: run, start, status, stop, upgrade",
		Long: `The server owns the sessions; every session command starts it when it cannot reach one, so running it by
hand is needed only under a supervisor or for debugging. Sessions live in holder processes that outlive the server: a
server that stops without stopping them (stop --keep, upgrade) is followed by one that adopts them.

With --socket PATH (or ` + a.prefix + `SOCKET) commands talk to the server on PATH and never start one.`,
		Args: noArgs,
	}
	var persist bool
	var keepEnded string
	var readyFD int
	var socket string
	var net DaemonOptions
	run := &cobra.Command{
		Use:   "run [--socket PATH] [--persist] [--keep-ended DUR] [--ready-fd FD] [--listen ADDR [--tls MODE] [--cert F --key F] [--token-file F] [--no-auth]]",
		Short: "run the server in the foreground",
		Long: `Runs the server in this process until it is interrupted or stopped. --ready-fd FD writes "ready" and a line
break to the inherited file descriptor FD once the server listens, for supervisors.

--listen ADDR also serves the API and the web dashboard on TCP for other machines, for example 0.0.0.0:8443. Every
request needs a credential there: a token (the daemon token reaches open sessions and starts programs; locked
sessions need their own), or the login of '` + a.name + ` web'. TLS is on unless ADDR is a loopback address (--tls auto);
without --cert and --key the server generates a self-signed certificate and logs its key's pin, which clients
trust with '` + a.name + ` remote add --pin'. --token-file F adds F's content as a daemon token. --no-auth lets requests
without a credential through with the daemon token's authority, which includes running commands as you: use it only
on a trusted network. --tls off sends everything, tokens included, in the clear.

A server starts clean: it deletes the ended sessions earlier runs kept. --persist, or persist = true in the [daemon]
section of the config file (which also applies to the server commands start on demand), keeps ended sessions with
their final screens across restarts instead, in the state directory. Sessions that still run when the server stops
are not saved; their holders keep them running for the next server (with --socket, the next 'daemon run' on the
same PATH).

The server removes an ended session 8 hours after its program ended, also when it was kept across a restart or is
locked. --keep-ended DUR, or keep_ended in the [daemon] section, sets another time; off keeps ended sessions until
they are removed.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if a.cfg.RunDaemon == nil {
				return notYet("'daemon run'", "this build of "+a.name+" has no server built in")
			}
			cfg, err := a.config(cmd)
			if err != nil {
				if path, off := a.configPath(cmd); !off && setsPolicy(path) {
					// Starting without the file would record without the server's recording policy.
					return fail("the config file may set the recording policy but does not load: %v", err)
				}
				a.log.Warn("ignoring the config file", "err", err)
				cfg = &fileConfig{}
			}
			o := net
			o.Socket, o.Persist = socket, persist || cfg.Daemon.Persist
			o.NoCleanStart = err != nil
			if keep := cmp.Or(keepEnded, cfg.Daemon.KeepEnded); keep != "" {
				if o.KeepEnded, err = parseKeepEnded(keep); err != nil {
					return usage("--keep-ended %v", err)
				}
			}
			if o.RecordPolicy, err = a.recordPolicy(o.RecordPolicy, cfg.Daemon); err != nil {
				return err
			}
			o.RecordMax, _ = parseRecordSize(cfg.Daemon.RecordMax) // checked when the file was read
			o.RecordQuota, _ = parseRecordSize(cfg.Daemon.RecordQuota)
			switch o.TLS {
			case "", "auto", "on", "off":
			default:
				return usage("--tls must be auto, on, or off")
			}
			if (o.CertFile == "") != (o.KeyFile == "") {
				return usage("give both --cert and --key, or neither")
			}
			if o.Listen == "" && (o.TLS != "" || o.CertFile != "" || o.NoAuth || o.TokenFile != "") {
				return usage("--tls, --cert, --key, --token-file, and --no-auth need --listen")
			}
			if o.Socket == "" {
				o.Socket = a.target(false).Socket
			}
			if cmd.Flags().Changed("ready-fd") {
				if readyFD < 0 {
					return usage("--ready-fd must be 0 or more")
				}
				f := os.NewFile(uintptr(readyFD), "ready")
				if f == nil {
					return usage("--ready-fd %d is not an open file", readyFD)
				}
				// A holder that inherited the descriptor would keep the supervisor's pipe open after the server ends.
				keepFromChildren(readyFD)
				defer f.Close()
				o.Ready = f
			}
			if o.Socket != "" {
				// 'daemon stop --all' finds managers on explicit sockets through this registry.
				a.registerManager(o.Socket)
			}
			return a.cfg.RunDaemon(cmd.Context(), o)
		},
	}
	run.Flags().StringVar(&socket, "socket", "", "listen on PATH")
	run.Flags().BoolVar(&persist, "persist", false, "keep ended sessions across server restarts ([daemon] persist)")
	run.Flags().StringVar(&keepEnded, "keep-ended", "", "remove ended sessions this long after they ended, or off; default 8h ([daemon] keep_ended)")
	run.Flags().IntVar(&readyFD, "ready-fd", -1, "write a ready line to file descriptor FD once listening")
	run.Flags().StringVar(&net.Listen, "listen", "", "also serve the API and web UI on TCP address ADDR")
	run.Flags().StringVar(&net.TLS, "tls", "", "TLS on the network listener: auto (off on loopback), on, or off")
	run.Flags().StringVar(&net.CertFile, "cert", "", "the network listener's certificate chain (PEM)")
	run.Flags().StringVar(&net.KeyFile, "key", "", "the network listener's private key (PEM)")
	run.Flags().StringVar(&net.TokenFile, "token-file", "", "add the content of F as a daemon token")
	run.Flags().BoolVar(&net.NoAuth, "no-auth", false, "let network requests without a credential through (unsafe)")
	run.Flags().BoolVar(&net.WeakTokens, "weak-tokens", false, "accept human-chosen token secrets (easier to guess)")
	run.Flags().StringVar(&net.RecordPolicy.SealKey, "seal-key", "", "every recording seals suspected secrets to this public key or key file ([daemon] seal_key)")
	run.Flags().StringVar((*string)(&net.RecordPolicy.Secrets), "record-secrets", "", "the weakest secrets mode recordings may use: drop, mark, or seal ([daemon] record_secrets)")
	run.Flags().BoolVar(&net.RecordPolicy.Input, "record-input", false, "every cast recording records typed input ([daemon] record_input)")
	var startJSON bool
	start := &cobra.Command{
		Use:   "start",
		Short: "start the server in the background unless it runs",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if a.target(true).Socket != "" {
				return fail("with --socket or %sSOCKET nothing is started; run '%s daemon run --socket PATH' instead", a.prefix, a.name)
			}
			svc, err := a.connect(ctx, true)
			if err != nil {
				return err
			}
			return a.printDaemon(ctx, svc, startJSON)
		},
	}
	start.Flags().BoolVarP(&startJSON, "json", "j", false, "print the server's diagnostics as JSON")
	var statusJSON bool
	status := &cobra.Command{
		Use:     "status",
		Aliases: []string{"diag"},
		Short:   "show the server's state without ever starting one",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.connect(ctx, false)
			if errors.Is(err, ErrNotRunning) {
				if statusJSON {
					_ = a.printJSON(map[string]any{"running": false, "socket": a.target(false).Socket})
				}
				return exitWith(exitError1, "no server is running")
			}
			if err != nil {
				return err
			}
			return a.printDaemon(ctx, svc, statusJSON)
		},
	}
	status.Flags().BoolVarP(&statusJSON, "json", "j", false, "print the discovery document and diagnostics as JSON")
	var ifIdle, keep, reset, stopJSON bool
	var all bool
	stop := &cobra.Command{
		Use:     "stop [--keep | --reset] [--if-idle] [--all]",
		Aliases: []string{"shutdown"},
		Short:   "stop the server and the sessions it runs",
		Long: `Asks the server to stop every running session and exit; ended sessions are forgotten unless the server
persists them. --keep stops only the server: the sessions keep running in their holders and the next server adopts
them. --reset also removes every session and group first, kept ended sessions included, so the next server starts
with nothing and numbers sessions from 1 again. --if-idle refuses unless no session runs and no stream is open. With
no server running it says so and exits 0; it never starts one. It waits until the server is gone (exit 3 after 30s).
--all first stops every server this user started with 'daemon run --socket' (they are kept in a list in the state
directory, which forgets those that no longer answer), then this one.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if reset && (keep || ifIdle) {
				return usage("--reset goes without --keep and --if-idle")
			}
			if all {
				a.stopRegistered(ctx, api.ShutdownRequest{IfIdle: ifIdle, Stop: !keep}, reset)
			}
			svc, err := a.connect(ctx, false)
			if errors.Is(err, ErrNotRunning) {
				if stopJSON {
					return a.printJSON(map[string]any{"running": false})
				}
				fmt.Fprintln(a.stderr, "no server is running")
				return nil
			}
			if err != nil {
				return err
			}
			var removed []api.ID
			if reset {
				if removed, err = a.removeEverything(ctx, svc); err != nil {
					return err
				}
			}
			if err := a.shutdown(ctx, svc, api.ShutdownRequest{IfIdle: ifIdle, Stop: !keep}); err != nil {
				return err
			}
			if stopJSON {
				out := map[string]any{"running": false, "stopped_sessions": !keep}
				if reset {
					out["removed"] = removed
				}
				return a.printJSON(out)
			}
			if reset {
				fmt.Fprintf(a.stderr, "removed %d sessions\n", len(removed))
			}
			return nil
		},
	}
	stop.Flags().BoolVar(&keep, "keep", false, "leave the sessions running for the next server")
	stop.Flags().BoolVar(&ifIdle, "if-idle", false, "refuse unless nothing runs")
	stop.Flags().BoolVar(&reset, "reset", false, "remove every session and group first, kept ones included")
	stop.Flags().BoolVarP(&stopJSON, "json", "j", false, "print the result as JSON")
	stop.Flags().BoolVar(&all, "all", false, "first stop every server this user started on an explicit socket")
	var upJSON bool
	upgrade := &cobra.Command{
		Use:   "upgrade",
		Short: "restart the server on the installed binary, keeping every session",
		Long: `Stops the server without stopping its sessions and starts it again from this binary, which adopts them, so
an update takes effect without ending anything. Holders keep their own code; 'sessions upgrade' switches them.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t := a.target(true)
			if t.Socket != "" {
				return fail("with --socket or %sSOCKET nothing is started: restart that server where it runs", a.prefix)
			}
			if t.Remote != "" {
				// Shutting a remote server down would leave nothing here that can start it again.
				return fail("with --remote or %sREMOTE nothing is started: upgrade that server where it runs", a.prefix)
			}
			svc, err := a.connect(ctx, false)
			switch {
			case errors.Is(err, ErrNotRunning):
			case err != nil:
				return err
			default:
				if err := a.shutdown(ctx, svc, api.ShutdownRequest{}); err != nil {
					return err
				}
				if c, ok := svc.(interface{ Close() error }); ok {
					_ = c.Close()
				}
				a.svc = nil
			}
			svc, err = a.connect(ctx, true)
			if err != nil {
				return err
			}
			return a.printDaemon(ctx, svc, upJSON)
		},
	}
	upgrade.Flags().BoolVarP(&upJSON, "json", "j", false, "print the new server's diagnostics as JSON")
	cmd.AddCommand(status, start, run, upgrade, stop)
	return cmd
}

// stopRegistered stops the managers of the registry other than the one this command talks to, and forgets those that
// no longer answer.
func (a *app) stopRegistered(ctx context.Context, r api.ShutdownRequest, reset bool) {
	here := a.where(false).Socket
	var gone []string
	for _, sock := range a.managers() {
		if sock == here {
			continue
		}
		t := a.target(false)
		t.Socket, t.Remote = sock, ""
		svc, err := a.cfg.Connect(ctx, t)
		if err != nil {
			if errors.Is(err, ErrNotRunning) {
				gone = append(gone, sock)
			} else {
				fmt.Fprintf(a.stderr, "%s: %s: %v\n", a.name, sock, err)
			}
			continue
		}
		if reset {
			if _, err := a.removeEverything(ctx, svc); err != nil {
				fmt.Fprintf(a.stderr, "%s: %s: %v\n", a.name, sock, err)
			}
		}
		if err := a.shutdown(ctx, svc, r); err != nil {
			fmt.Fprintf(a.stderr, "%s: %s: %v\n", a.name, sock, err)
		} else {
			fmt.Fprintf(a.stderr, "stopped the server at %s\n", sock)
			gone = append(gone, sock)
		}
		if c, ok := svc.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	}
	a.forgetManagers(gone)
}

// removeEverything removes every group and session, running or kept, and returns the sessions' IDs.
func (a *app) removeEverything(ctx context.Context, svc wisp.Service) ([]api.ID, error) {
	groups, err := svc.Groups(ctx)
	if err != nil {
		return nil, err
	}
	self := a.env("SESSION")
	for _, g := range groups {
		if self != "" && slices.ContainsFunc(g.Sessions, func(s api.GroupSession) bool { return string(s.ID) == self }) {
			// Deleting the group would stop this command's own session, as removing the session would.
			fmt.Fprintf(a.stderr, "%s: kept the group %s, which holds this terminal's session %s, for the shutdown to stop\n",
				a.name, g.Name, self)
			continue
		}
		if err := svc.DeleteGroup(ctx, g.Name, api.RemoveOptions{Force: true}); err != nil {
			if e, ok := errors.AsType[*api.Error](err); ok && (e.Class == api.ClassUnauthorized ||
				e.Class == api.ClassForbidden || e.Code == api.CodeLocked) {
				fmt.Fprintf(a.stderr, "%s: kept the locked group %s\n", a.name, g.Name)
				continue
			}
			return nil, fmt.Errorf("group %s: %w", g.Name, err)
		}
	}
	list, err := svc.List(ctx, api.Filter{})
	if err != nil {
		return nil, err
	}
	removed := []api.ID{}
	for _, info := range list {
		if string(info.ID) == self {
			// Removing the session this command runs in would end the command before the reset is done; the
			// shutdown that follows stops it.
			fmt.Fprintf(a.stderr, "%s: left this terminal's session %s for the shutdown to stop\n", a.name, info.ID)
			continue
		}
		if err := svc.Session(info.ID).Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
			if e, ok := errors.AsType[*api.Error](err); ok {
				switch {
				case e.Code == api.CodeNoSession:
					continue
				case e.Class == api.ClassUnauthorized || e.Class == api.ClassForbidden || e.Code == api.CodeLocked:
					// A reset never breaks a lock; 'remove --break-lock' does that on purpose.
					fmt.Fprintf(a.stderr, "%s: kept the locked session %s\n", a.name, info.ID)
					continue
				}
			}
			return removed, fmt.Errorf("%s: %w", info.ID, err)
		}
		removed = append(removed, info.ID)
	}
	return removed, nil
}

// shutdown asks the server to exit and waits until it no longer answers.
func (a *app) shutdown(ctx context.Context, svc wisp.Service, r api.ShutdownRequest) error {
	sd, ok := svc.(wisp.Shutdowner)
	if !ok {
		return fail("this server cannot be shut down from here")
	}
	before, _ := svc.Daemon(ctx)
	if err := sd.Shutdown(ctx, r); err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		info, err := svc.Daemon(ctx)
		if err != nil || (before.PID != 0 && info.PID != before.PID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return exitWith(exitTimeout, "the server did not exit within 30s")
}

func (a *app) printDaemon(ctx context.Context, svc wisp.Service, jsonOut bool) error {
	disc, err := svc.Discover(ctx)
	if err != nil {
		return err
	}
	info, err := svc.Daemon(ctx)
	if err != nil {
		return err
	}
	if jsonOut {
		return a.printJSON(map[string]any{"running": true, "discovery": disc, "daemon": info})
	}
	s := info.Sessions
	table(a.stdout, [][]string{
		{"server:", fmt.Sprintf("%s %s (pid %d, api %s)", disc.Product, info.Version, info.PID, disc.API)},
		{"started:", info.Started.Local().Format(time.DateTime) + " (" + formatAge(time.Since(info.Started)) + " ago)"},
		{"instance:", fmt.Sprintf("%s epoch %d", info.Instance, info.Epoch)},
		{"sessions:", fmt.Sprintf("%d running, %d ended, %d pending, %d lost", s.Running, s.Ended, s.Pending, s.Lost)},
		{"streams:", fmt.Sprintf("%d attach, %d events, %d leases, %d feeds, %d topics", info.Streams.Attach,
			info.Streams.Events, info.Streams.Lease, info.Streams.Feed, info.Streams.Topics)},
		{"memory:", memoryText(info.Memory)},
		{"features:", joinComma(disc.Features)},
	})
	return nil
}

func memoryText(m api.MemoryInfo) string {
	mib := func(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
	if m.Budget == 0 {
		return mib(m.Used) + " used, no budget"
	}
	return fmt.Sprintf("%s of %s used, %d sessions trimmed", mib(m.Used), mib(m.Budget), m.Trimmed)
}

func (a *app) sessionsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "act on every session's holder: upgrade",
		Args:  noArgs,
	}
	var upJSON bool
	upgrade := &cobra.Command{
		Use:   "upgrade",
		Short: "switch every running holder to the installed holder binary",
		Long: `Makes each running session's holder replace its own code with the holder binary (this program, as installed in
place), keeping the
program, its terminal, and its screen (Linux and macOS; on Windows holders keep their code until their session is
respawned). Install the new binary first, then run this; 'daemon upgrade' restarts the server itself. Holders upgrade
one after another, and the first that fails or falls back to its old code stops the run, so a bad binary reaches at
most one session. It prints a line per holder: its session, the versions, and how it went.

exit codes: 0 every holder upgraded (or none runs); 1 one failed or fell back, or the server cannot upgrade them.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			svc, err := a.connect(ctx, false)
			if err != nil {
				return err
			}
			u, ok := svc.(wisp.SessionUpgrader)
			if !ok {
				return fail("this server cannot upgrade its sessions")
			}
			out, err := u.UpgradeSessions(ctx)
			if upJSON {
				if out == nil {
					out = []api.SessionUpgrade{}
				}
				if jerr := a.printJSON(map[string]any{"upgrades": out}); jerr != nil {
					return jerr
				}
			} else {
				for _, o := range out {
					how := "ok " + o.Method
					switch {
					case o.Error != "":
						how = "failed: " + o.Error
					case o.Fallback:
						how = "fell back to the old binary"
					}
					fmt.Fprintf(a.stdout, "%s %s -> %s %s (%s)\n", o.ID, o.From, o.To, how, formatDuration(o.Duration.Std()))
				}
				if err == nil && len(out) == 0 {
					fmt.Fprintln(a.stderr, "no running holder to upgrade")
				}
			}
			if err != nil {
				return err
			}
			for _, o := range out {
				if o.Error != "" || o.Fallback {
					return exitWith(exitError1, "")
				}
			}
			return nil
		},
	}
	upgrade.Flags().BoolVarP(&upJSON, "json", "j", false, "print the outcomes as JSON")
	cmd.AddCommand(upgrade)
	return cmd
}

func (a *app) tokenCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "token",
		Aliases: []string{"tokens"},
		Short:   "the tokens of locked sessions: list, add, remove",
		Long: `A locked session accepts only clients that present one of its tokens, each with a role: watch (see),
suggest (watch plus the group's topics), operate (type, resize, stop), or own (everything, tokens included). Servers
without the locks feature refuse these commands.`,
		Args: noArgs,
	}
	var jsonOut bool
	list := &cobra.Command{
		Use:   "list <session>",
		Short: "list a session's tokens (never their secrets)",
		Args:  exactArgs(1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			tk, err := a.tokenKeeper(ctx, args[0])
			if err != nil {
				return err
			}
			list, err := tk.Tokens(ctx)
			if err != nil {
				return err
			}
			if jsonOut {
				if list == nil {
					list = []api.TokenInfo{}
				}
				return a.printJSON(api.TokenList{Tokens: list})
			}
			rows := [][]string{{"LABEL", "ROLE", "CREATED", "EXPIRES"}}
			for _, t := range list {
				exp := "-"
				if !t.Expires.IsZero() {
					exp = t.Expires.Local().Format(time.DateTime)
				}
				rows = append(rows, []string{t.Label, string(t.Role), t.Created.Local().Format(time.DateTime), exp})
			}
			table(a.stdout, rows)
			return nil
		},
	}
	list.Flags().BoolVarP(&jsonOut, "json", "j", false, `print {"tokens": [...]}`)
	var ttl time.Duration
	var assistant bool
	ttlFlag := durationFlag{d: &ttl}
	add := &cobra.Command{
		Use:   "add <session> LABEL ROLE",
		Short: "add a token and print its secret, once",
		Long: `Generates a token, adds it to the session with the role (watch, suggest, operate, or own), and prints the
secret on stdout. The server keeps only a hash: the secret cannot be shown again. --assistant marks the token as an
assistant's: input with it always counts as an assistant's and waits for people ('wisp help agent').`,
		Args: exactArgs(3, "<session>, LABEL, and ROLE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			secret, err := api.NewToken(nil)
			if err != nil {
				return err
			}
			spec := api.TokenSpec{Label: args[1], Role: api.Role(args[2]), Secret: secret, TTL: api.Duration(ttl),
				Assistant: assistant}
			if err := spec.Validate(""); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			tk, err := a.tokenKeeper(ctx, args[0])
			if err != nil {
				return err
			}
			if _, err := tk.AddToken(ctx, spec); err != nil {
				return err
			}
			fmt.Fprintln(a.stdout, secret)
			return nil
		},
	}
	add.Flags().Var(&ttlFlag, "ttl", "the token expires DUR after it was added")
	add.Flags().BoolVar(&assistant, "assistant", false, "mark the token as an assistant's")
	remove := &cobra.Command{
		Use:     "remove <session> LABEL",
		Aliases: []string{"rm"},
		Short:   "remove a token; streams opened with it end",
		Args:    exactArgs(2, "<session> and LABEL"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			tk, err := a.tokenKeeper(ctx, args[0])
			if err != nil {
				return err
			}
			return tk.DeleteToken(ctx, args[1])
		},
	}
	cmd.AddCommand(list, add, remove)
	return cmd
}

// tokenKeeper returns the session's token operations when the server has locks.
func (a *app) tokenKeeper(ctx context.Context, ref string) (wisp.TokenKeeper, error) {
	svc, err := a.service(ctx)
	if err != nil {
		return nil, err
	}
	d, err := svc.Discover(ctx)
	if err != nil {
		return nil, err
	}
	if !d.HasFeature(api.FeatureLocks) {
		return nil, notYet("tokens", "this server has no locked sessions (feature locks)")
	}
	s, err := a.session(ctx, ref)
	if err != nil {
		return nil, err
	}
	tk, ok := s.(wisp.TokenKeeper)
	if !ok {
		return nil, notYet("tokens", "this connection cannot manage tokens")
	}
	return tk, nil
}

// setsPolicy reports whether the config file at path may set the recording policy although it does not load: it
// mentions one of its keys in any form, or it exists but cannot be read.
func setsPolicy(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	text := string(b)
	return strings.Contains(text, "seal_key") || strings.Contains(text, "record_secrets") || strings.Contains(text, "record_input")
}

// recordPolicy merges the recording policy of the flags (which win) and the config file, reads a key file, and
// checks the result.
func (a *app) recordPolicy(p api.RecordPolicy, c daemonFileConfig) (api.RecordPolicy, error) {
	if p.SealKey == "" {
		p.SealKey = c.SealKey
	}
	if p.Secrets == "" {
		p.Secrets = api.SecretMode(c.RecordSecrets)
	}
	p.Input = p.Input || c.RecordInput
	var err error
	if _, p.SealKey, err = a.secretsArgs("", p.SealKey); err != nil {
		return p, err
	}
	if err := p.Validate(); err != nil {
		return p, usage("recording policy: %s", describeAPIError(api.AsError(err)))
	}
	return p, nil
}
