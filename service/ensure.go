package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/httpapi/local"
	roles "github.com/nmeilick/wisp/internal/entry"
	"github.com/nmeilick/wisp/persist"
	"github.com/nmeilick/wisp/session"
)

// DefaultEnsureTimeout bounds how long Ensure waits for a manager to answer.
const DefaultEnsureTimeout = 10 * time.Second

const (
	// maxLaunches bounds how often one Ensure call starts a manager through EnsureConfig.Launch.
	maxLaunches = 5
	// relaunchGrace is how long a manager from a launcher that does not report its process's end gets to take the
	// realm lock before Ensure, finding the lock free and no manager answering, launches again.
	relaunchGrace = time.Second
)

// Launcher starts a manager for the realm in another process. It returns once the process is started; Ensure then
// connects to the realm's endpoint until the manager answers. The started manager must serve the endpoint
// (Config.Serve) for the same realm directories, and exit quietly when another manager holds the realm
// (*ErrRealmLocked). Ensure may call the launcher again, a few times at most, when no manager answers and the realm
// lock is free: the manager it started found an older one still stopping, and exited.
type Launcher func(ctx context.Context, dirs RealmDirs) error

// launchWatch follows one launch. A launcher that knows its process (Reexec) reports through it when the process
// ends, so Ensure launches again as soon as the realm is free instead of after relaunchGrace.
type launchWatch struct {
	at      time.Time
	watched atomic.Bool   // set by the launcher before it returns
	once    sync.Once     // a host launcher could call Reexec's launcher twice with one context
	exited  chan struct{} // closed when the first watched process ended
}

type launchWatchKey struct{}

// ended reports whether the launched manager is gone, or for an unwatched launch, had its grace to take the lock.
func (w *launchWatch) ended() bool {
	if !w.watched.Load() {
		return time.Since(w.at) >= relaunchGrace
	}
	select {
	case <-w.exited:
		return true
	default:
		return false
	}
}

// EnsureConfig configures [Ensure].
type EnsureConfig struct {
	// Config configures a manager this process starts in-process. Its Realm names the realm and is required, usually
	// DefaultRealmDirs with the host's own name; Ensure refuses a zero Dir rather than guess a realm, which could be
	// the user's own wisp realm. Serve is always turned on, so other processes can connect.
	Config Config
	// Launch starts the manager in another process instead, for example [Reexec]; nil starts it in this process.
	Launch Launcher
	// Timeout bounds the wait for a manager to answer; zero means DefaultEnsureTimeout.
	Timeout time.Duration
	// Tokens are presented by the client on every request.
	Tokens []string
	// AllowLowerServer lets an elevated process on Windows use a running manager that is not elevated (see
	// local.DialOptions). Without it Ensure fails at once with *ErrLowerManager instead. Any other identity failure
	// of the endpoint (local.ErrPeer) also fails at once.
	AllowLowerServer bool
	Logger           *slog.Logger
}

// Ensured is the service Ensure returns: a client of the realm's manager, or the manager itself when this process
// started it in-process. Close releases it; closing an in-process manager ends its sessions.
type Ensured struct {
	wisp.Service
	// Manager is the manager when this process runs it, else nil.
	Manager *Service
	close   func() error
}

// Close releases the client, or stops the in-process manager.
func (e *Ensured) Close() error { return e.close() }

// Ensure returns a service for the realm: it connects to the realm's running manager, or starts one (in this process,
// or through cfg.Launch) and connects to it. Many short-lived processes therefore share one realm, each as a client
// of its manager. When two processes race to start a manager, one wins the realm lock and the other connects to it.
// The realm is never implied: a host that forgot it would otherwise share the user's own wisp sessions.
func Ensure(ctx context.Context, cfg EnsureConfig) (*Ensured, error) {
	if cfg.Config.Realm.Dir == "" {
		return nil, errors.New("service: Ensure needs EnsureConfig.Config.Realm, such as DefaultRealmDirs(program name)")
	}
	dirs, err := cfg.Config.Realm.fill()
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultEnsureTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var launch *launchWatch
	launches := 0
	wait := 10 * time.Millisecond
	var lastErr error
	for {
		c, err := dial(ctx, dirs, cfg)
		if err == nil {
			return &Ensured{Service: c, close: c.Close}, nil
		}
		// A server that failed the identity check stays refused; launching or retrying cannot change that.
		if errors.Is(err, local.ErrLowerServer) {
			return nil, &ErrLowerManager{Realm: dirs.Dir, Err: err}
		}
		if errors.Is(err, local.ErrPeer) {
			return nil, err
		}
		lastErr = err
		switch {
		case cfg.Launch == nil:
			mc := cfg.Config
			mc.Realm, mc.Serve = dirs, true
			if mc.Logger == nil {
				mc.Logger = cfg.Logger
			}
			s, err := New(mc)
			if err == nil {
				go func() {
					if err := s.Run(context.Background()); err != nil {
						s.log.Error("the manager stopped", "err", err)
					}
				}()
				return &Ensured{Service: s, Manager: s, close: s.Close}, nil
			}
			if _, locked := errors.AsType[*ErrRealmLocked](err); !locked {
				return nil, err
			}
		// A launched manager that met an older one still stopping (its endpoint already gone, its lock still held)
		// exits; once the old one has released the realm, launch again.
		case launches == 0 || (launches < maxLaunches && launch.ended() && realmFree(dirs)):
			launch = &launchWatch{at: time.Now(), exited: make(chan struct{})}
			if err := cfg.Launch(context.WithValue(ctx, launchWatchKey{}, launch), dirs); err != nil {
				return nil, fmt.Errorf("launching the manager: %w", err)
			}
			launches++
		}
		select {
		case <-ctx.Done():
			e := api.Errorf(api.CodeUnavailable, "no manager answered for realm %s: %v", dirs.Dir, lastErr)
			return nil, e
		case <-time.After(wait):
		}
		wait = min(2*wait, 200*time.Millisecond)
	}
}

func dial(ctx context.Context, dirs RealmDirs, cfg EnsureConfig) (*client.Client, error) {
	ep := dirs.Endpoint()
	t := client.Target{Unix: ep.Unix, Pipe: ep.Pipe, Tokens: cfg.Tokens, Logger: cfg.Logger,
		AllowLowerServer: cfg.AllowLowerServer}
	if ep.Unix != "" {
		if _, err := os.Stat(ep.Unix); err != nil {
			return nil, err
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return client.Dial(dctx, t)
}

// ErrLowerManager reports that the realm's running manager is not elevated while this process is (Windows), so the
// connection was refused: a normal process of the user could otherwise pose as the manager. Retrying cannot help;
// set EnsureConfig.AllowLowerServer to use it, or stop it.
type ErrLowerManager struct {
	Realm string // the realm directory
	Err   error  // the refused dial, wrapping local.ErrLowerServer
}

func (e *ErrLowerManager) Error() string {
	return "the running manager of realm " + e.Realm + " is not elevated and this process is; allow a lower server or stop it"
}

// Unwrap returns the refused dial's error.
func (e *ErrLowerManager) Unwrap() error { return e.Err }

// ReexecConfig configures [Reexec].
type ReexecConfig struct {
	// Exe is the program to start; empty means this program.
	Exe string
	// Args are passed to the program.
	Args []string
	// Env entries are added to this process's environment.
	Env []string
	// EnvPrefix is the prefix of wisp's environment variables, as the program passes it to wisp.Main
	// (wisp.WithEnvPrefix); empty means "WISP_". The manager gives its sessions the same prefix.
	EnvPrefix string
	// InProcess runs the manager's sessions inside its process instead of in holders, so they end with it.
	InProcess bool
	// Persist keeps ended sessions across manager restarts in the realm's state directory (package persist, with its
	// default bounds); without it the manager deletes what earlier runs kept.
	Persist bool
	// NoCleanStart keeps what earlier runs kept when Persist is off (Config.NoCleanStart).
	NoCleanStart bool
	// EndedRetention is how long the manager keeps ended sessions (Config.EndedRetention).
	EndedRetention time.Duration
	// RecordMaxBytes and RecordQuota are the manager's Session.Record.MaxBytes and RecordQuota: zero leaves what its
	// role's Configure sets, a negative value means no limit.
	RecordMaxBytes, RecordQuota int64
}

// managerArgs are the role arguments of a re-executed manager.
type managerArgs struct {
	InProcess bool `json:"in_process,omitzero"`
	Persist   bool `json:"persist,omitzero"`
	NoClean   bool `json:"no_clean,omitzero"`
	// RetentionMS is Config.EndedRetention in milliseconds.
	RetentionMS int64 `json:"ended_retention_ms,omitzero"`
	// RecordMaxBytes and RecordQuota are ReexecConfig's.
	RecordMaxBytes int64 `json:"record_max_bytes,omitzero"`
	RecordQuota    int64 `json:"record_quota,omitzero"`
}

// managerArgs encodes the role arguments a re-executed manager reads in managerConfig.
func (rc ReexecConfig) managerArgs() ([]byte, error) {
	ms := rc.EndedRetention.Milliseconds()
	if rc.EndedRetention < 0 {
		ms = -1 // keeps "until removed" when it is less than a millisecond
	}
	return json.Marshal(managerArgs{InProcess: rc.InProcess, Persist: rc.Persist, NoClean: rc.NoCleanStart,
		RetentionMS: ms, RecordMaxBytes: rc.RecordMaxBytes, RecordQuota: rc.RecordQuota})
}

// Reexec returns a Launcher that starts a program (by default this one) again as the realm's manager, detached
// from this process, its terminal, and its job. The program must call wisp.Main first thing in main, with the same
// prefix; the manager then runs with the default configuration for the realm's directories, its sessions in holder
// processes unless InProcess is set. A program that registers a ManagerRole (RegisterManagerRole) before wisp.Main
// adjusts that configuration, for example with its Authorizer, HolderConfig, and limits.
func Reexec(rc ReexecConfig) Launcher {
	return func(ctx context.Context, dirs RealmDirs) error {
		path := rc.Exe
		if path == "" {
			p, err := os.Executable()
			if err != nil {
				return err
			}
			path = p
		}
		args, err := rc.managerArgs()
		if err != nil {
			return err
		}
		req, err := roles.Request{Role: roles.RoleManager, Dir: dirs.Dir, RuntimeDir: dirs.RuntimeDir,
			StateDir: dirs.StateDir, Args: args}.Encode(rc.EnvPrefix)
		if err != nil {
			return err
		}
		cmd, err := startDetached(func() *exec.Cmd {
			cmd := exec.Command(path, rc.Args...)
			cmd.Env = reexecEnv(os.Environ(), rc, req)
			return cmd
		})
		if err != nil {
			return err
		}
		w, _ := ctx.Value(launchWatchKey{}).(*launchWatch)
		if w != nil {
			w.watched.Store(true)
		}
		go func() {
			_ = cmd.Wait()
			if w != nil {
				w.once.Do(func() { close(w.exited) })
			}
		}()
		return nil
	}
}

// ManagerSetup prepares a manager the manager role started, before it serves: for example, its network listeners.
// It returns a function that waits for what it started to stop once ctx ends, or nil.
type ManagerSetup func(ctx context.Context, s *Service) (wait func())

// ManagerRole is how a program runs the managers its Reexec launchers start; see RegisterManagerRole.
type ManagerRole struct {
	// Configure adjusts a re-executed manager's configuration before the manager is created, as the program would
	// configure a manager it runs in-process: its Authorizer, its Backend (such as NewHolders with the program's
	// HolderConfig), its limits. The configuration it gets names the realm and has Serve, Logger, Version,
	// Session.Env.Prefix, and the Backend, Persister, and NoCleanStart that the ReexecConfig asked for. Realm and
	// Serve are set back after it returns, since the launching process waits for this realm's endpoint. An error
	// stops the manager with exit code 2.
	Configure func(cfg *Config) error
	// Setup runs on the created manager before it serves; see ManagerSetup.
	Setup ManagerSetup
}

// RegisterManagerRole makes r the manager role that wisp.Main runs in a process a Reexec launcher started, in place
// of the default role, which runs the manager with the default configuration. A program calls it first thing in
// main, before wisp.Main, every time it runs.
func RegisterManagerRole(r ManagerRole) {
	roles.Register(roles.RoleManager, r.matcher())
}

// ManagerMatcher returns the manager role with setup run on every manager it starts. A program inside this module
// registers it for roles.RoleManager before calling wisp.Main, in place of the role this package registers, so the
// manager it starts on first use (Reexec) gets the program's own setup. Programs outside the module use
// RegisterManagerRole.
func ManagerMatcher(setup ManagerSetup) roles.Matcher {
	return ManagerRole{Setup: setup}.matcher()
}

func (r ManagerRole) matcher() roles.Matcher {
	return func(env roles.Env) (func() int, bool) { return matchManager(env, r) }
}

// matchManager recognizes a process a Reexec launcher started.
func matchManager(env roles.Env, r ManagerRole) (func() int, bool) {
	req, ok, err := roles.FromEnv(env.Prefix)
	switch {
	case !ok || (err == nil && req.Role != roles.RoleManager):
		return nil, false
	case err != nil:
		return func() int {
			fmt.Fprintln(os.Stderr, "wisp:", err)
			return 2
		}, true
	}
	os.Unsetenv(roles.Var(env.Prefix))
	return func() int { return runManagerRole(req, env, r) }, true
}

// managerConfig is the configuration of a re-executed manager: the default one for the request, adjusted by the
// role's Configure.
func managerConfig(req roles.Request, env roles.Env, r ManagerRole, log *slog.Logger) (Config, error) {
	realm := RealmDirs{Dir: req.Dir, RuntimeDir: req.RuntimeDir, StateDir: req.StateDir}
	cfg := Config{Realm: realm, Serve: true, Logger: log, Version: env.Version}
	cfg.Session.Env.Prefix = env.Prefix
	var ma managerArgs
	if len(req.Args) > 0 {
		if err := json.Unmarshal(req.Args, &ma); err != nil {
			return Config{}, fmt.Errorf("bad manager arguments: %w", err)
		}
	}
	if !ma.InProcess {
		cfg.Backend = NewHolders(HolderConfig{})
	}
	if ma.Persist {
		cfg.Persister = persist.New(persist.Options{Logger: log})
	}
	cfg.NoCleanStart = ma.NoClean
	cfg.EndedRetention = time.Duration(ma.RetentionMS) * time.Millisecond
	cfg.Session.Record.MaxBytes, cfg.RecordQuota = ma.RecordMaxBytes, ma.RecordQuota
	if r.Configure != nil {
		if err := r.Configure(&cfg); err != nil {
			return Config{}, fmt.Errorf("configuring the manager: %w", err)
		}
		cfg.Realm, cfg.Serve = realm, true
	}
	return cfg, nil
}

// runManagerRole is the manager role of wisp.Main: it serves the realm until it is shut down or signaled.
func runManagerRole(req roles.Request, env roles.Env, r ManagerRole) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := managerConfig(req, env, r, log)
	if err != nil {
		log.Error("starting the manager failed", "err", err)
		return 2
	}
	setup := r.Setup
	s, err := New(cfg)
	if err != nil {
		if _, locked := errors.AsType[*ErrRealmLocked](err); locked {
			return 0 // another manager serves the realm
		}
		log.Error("starting the manager failed", "err", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sctx, cancel := context.WithCancel(ctx)
	var wait func()
	if setup != nil {
		wait = setup(sctx, s)
	}
	err = s.Run(ctx)
	cancel()
	if wait != nil {
		wait()
	}
	if err != nil {
		log.Error("the manager failed", "err", err)
		return 1
	}
	return 0
}

// matchHolder recognizes a holder process that the holder backend spawned (or a holder's self-upgrade started).
func matchHolder(env roles.Env) (func() int, bool) {
	if !holder.IsHolderInvocation(env.Args) {
		return nil, false
	}
	return func() int { return holder.Main(holder.MainConfig{Version: env.Version, Args: env.Args}) }, true
}

func init() {
	roles.Register(roles.RoleManager, ManagerMatcher(nil))
	roles.Register(roles.RoleHolder, matchHolder)
}

// reexecEnv is a re-executed manager's environment: this process's without wisp's credentials (a CLI's TOKEN
// variables must not become the manager's), then rc.Env, then the role request.
func reexecEnv(environ []string, rc ReexecConfig, req string) []string {
	prefix := rc.EnvPrefix
	if prefix == "" {
		prefix = roles.DefaultPrefix
	}
	return append(append(session.ScrubEnv(environ, prefix), rc.Env...), req)
}
