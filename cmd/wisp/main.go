// Command wisp runs programs in emulated terminals and drives them from scripts. It is a thin wrapper over the cli
// package, which holds the command tree; this file wires it to the process: the wisp roles this binary can be started
// for, arguments, signals, and the manager it talks to or starts.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/cli"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/httpapi/local"
	"github.com/nmeilick/wisp/internal/endpoint"
	"github.com/nmeilick/wisp/persist"
	"github.com/nmeilick/wisp/servenet"
	"github.com/nmeilick/wisp/service"
)

// Set at build time with -ldflags "-X main.version=... -X main.commit=...". Without them, main fills them in from the
// build information Go records (see buildVersion).
var (
	version = "dev"
	commit  = "unknown"
)

// buildVersion fills in what -ldflags left unset from the build information: the module version that
// 'go install github.com/nmeilick/wisp/cmd/wisp@VERSION' records, and the VCS revision of a build in a checkout.
func buildVersion(version, commit string) (string, string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version, commit
	}
	if version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		version = info.Main.Version
	}
	for _, s := range info.Settings {
		if commit == "unknown" && s.Key == "vcs.revision" && len(s.Value) >= 12 {
			commit = s.Value[:12]
		}
	}
	return version, commit
}

func main() {
	version, commit = buildVersion(version, commit)
	// The manager this binary starts on first use also serves the browser login of 'wisp web'; package service's
	// own manager role knows nothing of the network.
	service.RegisterManagerRole(service.ManagerRole{Configure: configureManager, Setup: setupNetwork})
	// A process started as the realm's manager (or later a holder) runs that role and exits here.
	if wisp.Main(wisp.WithVersion(version)) {
		return
	}
	// Commands appear in help in the order of the tasks they serve, not alphabetically.
	cobra.EnableCommandSorting = false
	ctx, stop := signalContext()
	code := cli.Main(ctx, cli.Config{
		Version:   version,
		Commit:    commit,
		Connect:   connect,
		RunDaemon: runDaemon,
		OpenURL:   openURL,
	}, os.Args[1:])
	stop()
	os.Exit(code)
}

// Size limits of recordings unless [daemon] record_max and record_quota set others.
const (
	defaultRecordMax   = 1 << 30
	defaultRecordQuota = 8 << 30
)

// configureManager adjusts the manager this binary starts on first use, and the one 'daemon run' starts: the user's
// own local connection records to any path it names (network and token clients only inside the recording
// directory), recordings without a path go to the recording directory under the realm's state directory unless one
// is set (~/.local/state/wisp/recordings; the recorder creates it 0700 on first use), and recordings have a size cap
// and the directory a quota unless the configuration set others (negative: none).
func configureManager(cfg *service.Config) error {
	cfg.Session.Record.AllowOutsideDir = true
	if cfg.Session.Record.MaxBytes == 0 {
		cfg.Session.Record.MaxBytes = defaultRecordMax
	}
	if cfg.RecordQuota == 0 {
		cfg.RecordQuota = defaultRecordQuota
	}
	if cfg.Session.Record.Dir == "" && cfg.Realm.Dir != "" {
		state := cfg.Realm.StateDir
		if state == "" {
			state = filepath.Join(cfg.Realm.Dir, "state") // what service.RealmDirs fills in
		}
		dir, err := filepath.Abs(filepath.Join(state, "recordings"))
		if err != nil {
			return err
		}
		cfg.Session.Record.Dir = dir
	}
	return nil
}

// signalContext ends the context on SIGINT, SIGTERM, or SIGHUP with cli.Interrupted as its cause, so the CLI exits
// 128 plus the signal's number; a second signal exits at once.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	number := func(s os.Signal) int {
		if ss, ok := s.(syscall.Signal); ok {
			return int(ss)
		}
		return 1
	}
	go func() {
		select {
		case s := <-sig:
			cancel(cli.Interrupted{Signal: number(s)})
		case <-done:
			return
		}
		select {
		case s := <-sig:
			os.Exit(128 + number(s))
		case <-done:
		}
	}()
	return ctx, func() {
		signal.Stop(sig)
		close(done)
		cancel(nil)
	}
}

// connect reaches the manager: on an explicit socket or pipe it only dials; otherwise it dials the default realm's
// endpoint and, when asked to, starts a manager for the realm as a detached copy of this program.
func connect(ctx context.Context, t cli.Target) (wisp.Service, error) {
	if t.Remote != "" || t.Socket != "" {
		target, err := endpoint.Target(t.Socket, t.Remote, os.Getenv)
		if err != nil {
			return nil, err
		}
		target.Tokens = append(target.Tokens, t.Tokens...)
		if t.Remote != "" {
			return client.Dial(ctx, target)
		}
		target.AllowLowerServer = t.AllowLowerServer
		return dial(ctx, target, t.Socket)
	}
	dirs, err := service.DefaultRealmDirs("wisp")
	if err != nil {
		return nil, err
	}
	if !t.Start {
		ep := dirs.Endpoint()
		where := ep.Unix + ep.Pipe
		return dial(ctx, client.Target{Unix: ep.Unix, Pipe: ep.Pipe, Tokens: t.Tokens,
			AllowLowerServer: t.AllowLowerServer}, where)
	}
	launch := service.Reexec(service.ReexecConfig{Persist: t.Persist, NoCleanStart: t.NoCleanStart,
		EndedRetention: t.KeepEnded, RecordMaxBytes: t.RecordMax, RecordQuota: t.RecordQuota})
	e, err := service.Ensure(ctx, service.EnsureConfig{
		Config:           service.Config{Realm: dirs, Version: version},
		Launch:           launch,
		Tokens:           t.Tokens,
		AllowLowerServer: t.AllowLowerServer,
	})
	if err != nil {
		return nil, identityErr(err)
	}
	// With a launcher Ensure always returns a client, which also offers shutdown and tokens.
	return e.Service, nil
}

// identityErr explains a server that failed the identity check; other errors pass unchanged.
func identityErr(err error) error {
	switch {
	case errors.Is(err, local.ErrLowerServer):
		return fmt.Errorf("%w (%v)", cli.ErrLowerServer, err)
	case errors.Is(err, local.ErrLowPipe):
		return fmt.Errorf("a lower-integrity process holds the server's pipe; stop it (%v)", err)
	}
	return err
}

func dial(ctx context.Context, target client.Target, where string) (wisp.Service, error) {
	if target.Unix != "" {
		if _, err := os.Stat(target.Unix); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w at %s", cli.ErrNotRunning, where)
		}
	}
	c, err := client.Dial(ctx, target)
	if errors.Is(err, local.ErrPeer) {
		return nil, identityErr(err)
	}
	if errors.Is(err, api.CodeUnavailable) {
		return nil, fmt.Errorf("%w at %s", cli.ErrNotRunning, where)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// runDaemon runs the manager in the foreground: for the default realm, or for an explicit socket (or pipe), whose
// directory then names the realm.
func runDaemon(ctx context.Context, o cli.DaemonOptions) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	dirs, err := service.DefaultRealmDirs("wisp")
	if err != nil {
		return err
	}
	if o.Socket != "" {
		dirs = socketRealm(dirs, o.Socket)
	}
	// Sessions run in holders, as with the manager commands start on demand, so they outlive this process.
	cfg := service.Config{Realm: dirs, Serve: o.Socket == "", Logger: log, Version: version,
		WeakTokens: o.WeakTokens, NoCleanStart: o.NoCleanStart, Backend: service.NewHolders(service.HolderConfig{})}
	cfg.Session.Record.Policy = o.RecordPolicy
	cfg.EndedRetention = o.KeepEnded
	cfg.Session.Record.MaxBytes, cfg.RecordQuota = o.RecordMax, o.RecordQuota
	if err := configureManager(&cfg); err != nil {
		return err
	}
	if o.Persist {
		cfg.Persister = persist.New(persist.Options{Logger: log})
	}
	s, err := service.New(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	nw := servenet.New(ctx, s, "", log)
	defer func() {
		cancel()
		nw.Wait()
	}()
	if err := listenNetwork(ctx, s, nw, o); err != nil {
		_ = s.Close()
		return err
	}
	if o.Socket != "" {
		stopServing, err := serve(s, o.Socket, log)
		if err != nil {
			_ = s.Close()
			return err
		}
		defer stopServing()
	}
	if o.Ready != nil {
		_, _ = io.WriteString(o.Ready, "ready\n")
	}
	return s.Run(ctx)
}

// socketRealm gives a manager on an explicit endpoint a realm of its own, so it never competes with the default one.
func socketRealm(base service.RealmDirs, socket string) service.RealmDirs {
	if runtime.GOOS == "windows" {
		name := strings.Map(func(r rune) rune {
			if r == '\\' || r == '/' || r == ':' {
				return '_'
			}
			return r
		}, socket)
		d := filepath.Join(filepath.Dir(base.Dir), "wisp-"+name)
		return service.RealmDirs{Dir: d}
	}
	d := filepath.Join(filepath.Dir(socket), "."+filepath.Base(socket)+".realm")
	return service.RealmDirs{Dir: d}
}

// serve serves the wire API of s on an explicit socket or pipe, for the same user only.
func serve(s *service.Service, socket string, log *slog.Logger) (func(), error) {
	var l net.Listener
	var err error
	if runtime.GOOS == "windows" {
		l, err = local.ListenPipe(socket, local.ListenOptions{Logger: log})
	} else {
		l, err = local.ListenUnix(socket, local.ListenOptions{Logger: log})
	}
	if err != nil {
		return nil, err
	}
	h := httpapi.New(s, httpapi.Options{Listener: api.ListenerAmbient, Logger: log})
	srv := httpapi.NewServer(h, log)
	go func() { _ = srv.Serve(l) }()
	return func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = h.Shutdown(ctx)
		_ = srv.Close()
		_ = l.Close()
	}, nil
}
