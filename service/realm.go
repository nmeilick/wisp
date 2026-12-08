package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/nmeilick/wisp/api"
)

// RealmDirs are the directories of a realm. Dir identifies the realm and holds its lock; RuntimeDir holds the
// manager's socket and the holders' rendezvous endpoints; StateDir holds what persistence keeps. Zero fields take
// [DefaultRealmDirs] values derived from Dir.
type RealmDirs struct {
	Dir        string
	RuntimeDir string
	StateDir   string
}

// DefaultRealmDirs returns the default directories of the realm named app (for example "wisp", or the host's own
// name): on Unix the realm and runtime directories are $XDG_RUNTIME_DIR/app (or a per-user directory under the
// temporary directory) and the state directory is $XDG_STATE_HOME/app (~/.local/state/app); on Windows all three live
// under %LOCALAPPDATA%\app.
func DefaultRealmDirs(app string) (RealmDirs, error) {
	if app == "" {
		app = "wisp"
	}
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			dir, err := os.UserCacheDir()
			if err != nil {
				return RealmDirs{}, fmt.Errorf("finding the local application data directory: %w", err)
			}
			base = dir
		}
		d := filepath.Join(base, app)
		return RealmDirs{Dir: d, RuntimeDir: filepath.Join(d, "run"), StateDir: filepath.Join(d, "state")}, nil
	}
	run := os.Getenv("XDG_RUNTIME_DIR")
	if run == "" {
		run = filepath.Join(os.TempDir(), fmt.Sprintf("%s-%d", app, os.Getuid()))
	} else {
		run = filepath.Join(run, app)
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return RealmDirs{}, fmt.Errorf("finding the home directory: %w", err)
		}
		state = filepath.Join(home, ".local", "state")
	}
	return RealmDirs{Dir: run, RuntimeDir: run, StateDir: filepath.Join(state, app)}, nil
}

// fill completes the zero fields from Dir.
func (d RealmDirs) fill() (RealmDirs, error) {
	if d.Dir == "" {
		return d, errors.New("service: the realm needs a directory")
	}
	abs, err := filepath.Abs(d.Dir)
	if err != nil {
		return d, err
	}
	d.Dir = abs
	if d.RuntimeDir == "" {
		d.RuntimeDir = d.Dir
	}
	if d.StateDir == "" {
		d.StateDir = filepath.Join(d.Dir, "state")
	}
	return d, nil
}

// Endpoint is where a realm's manager serves the wire API: a unix socket path, or on Windows a named pipe name.
type Endpoint struct {
	Unix string
	Pipe string
}

// Endpoint returns the address of the realm's manager API.
func (d RealmDirs) Endpoint() Endpoint {
	if runtime.GOOS == "windows" {
		return Endpoint{Pipe: pipeName(d.Dir, "api")}
	}
	return Endpoint{Unix: filepath.Join(d.RuntimeDir, "manager.sock")}
}

// RealmEndpoints name every endpoint the processes of one realm listen on, for sandbox rules that must keep a
// program away from one realm (the host's) while it may still reach another (the person's own wisp). Every name
// derives from the realm's directories, so two realms never share one.
//
// On Linux and macOS all of them lie inside RuntimeDir, which a rule may deny as a whole. On Windows named pipes
// share one machine-wide namespace: deny the full names that start with PipePrefix and with Holders.
type RealmEndpoints struct {
	// Manager is the manager's API endpoint (Endpoint).
	Manager Endpoint
	// Token is the token-only endpoint (TokenEndpoint), the one to hand a sandboxed program instead.
	Token Endpoint
	// Holders starts the endpoint of every holder of the realm: on Unix a path prefix inside RuntimeDir (the holder
	// sockets are Holders + session ID + ".sock"); on Windows a full pipe name prefix such as
	// `\\.\pipe\wisp-0123456789abcdef-`, which each holder's pipe extends with its session ID.
	Holders string
	// PipePrefix, on Windows only, starts the full names of the manager and token pipes: `\\.\pipe\` followed
	// by Endpoint.Pipe without its last part ("api" or "token").
	PipePrefix string
}

// Endpoints returns the names of every endpoint of the realm. Relative directories are made absolute first, as a
// manager does.
func (d RealmDirs) Endpoints() (RealmEndpoints, error) {
	d, err := d.fill()
	if err != nil {
		return RealmEndpoints{}, err
	}
	e := RealmEndpoints{Manager: d.Endpoint(), Token: d.TokenEndpoint(), Holders: holderRendezvous(d).Prefix()}
	if runtime.GOOS == "windows" {
		e.PipePrefix = `\\.\pipe\` + pipeName(d.Dir, "")
	}
	return e, nil
}

// pipeName derives a per-user, per-realm pipe name, since named pipes share one machine-wide namespace.
func pipeName(dir, what string) string {
	sum := sha256.Sum256([]byte(dir))
	return fmt.Sprintf("wisp-%s-%s-%s", userTag(), hex.EncodeToString(sum[:8]), what)
}

// ErrRealmLocked is the error of a manager that cannot take its realm because another manager holds it. It unwraps
// to an *api.Error of class conflict and code realm_locked, so errors.Is(err, api.CodeRealmLocked) matches it.
type ErrRealmLocked struct {
	// Dir is the realm directory.
	Dir string
}

// Error names the realm directory.
func (e *ErrRealmLocked) Error() string {
	return fmt.Sprintf("realm_locked: another manager holds the realm %s", e.Dir)
}

// Unwrap returns the wire form of the error.
func (e *ErrRealmLocked) Unwrap() error {
	return api.Errorf(api.CodeRealmLocked, "another manager holds the realm %s", e.Dir)
}

// Realm is a realm taken by this process: its directories exist with mode 0700, and its lock is held until Close.
type Realm struct {
	dirs RealmDirs
	// lock is the open lock file. It must stay referenced for the realm's whole life: Go's finalizer closes an
	// unreferenced *os.File, which would silently release the lock.
	lock *os.File
}

// OpenRealm creates the realm's directories (mode 0700, owned by the current user) and takes the realm lock. It fails
// with *ErrRealmLocked when another process holds the lock.
func OpenRealm(dirs RealmDirs) (*Realm, error) {
	dirs, err := dirs.fill()
	if err != nil {
		return nil, err
	}
	for _, d := range []string{dirs.Dir, dirs.RuntimeDir} {
		if err := privateDir(d); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(filepath.Join(dirs.Dir, "manager.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the realm lock: %w", err)
	}
	locked, err := lockFile(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("locking the realm %s: %w", dirs.Dir, err)
	}
	if !locked {
		f.Close()
		return nil, &ErrRealmLocked{Dir: dirs.Dir}
	}
	return &Realm{dirs: dirs, lock: f}, nil
}

// realmLockWait is how long New keeps trying a realm another process holds before it fails with *ErrRealmLocked.
// Ensure's probe (realmFree) holds the lock for microseconds, and a manager starting in that moment, Ensure's or not,
// must not take the probe for a running manager.
const realmLockWait = time.Second

// openRealmWaiting is OpenRealm that tries a locked realm again, with backoff, for realmLockWait.
func openRealmWaiting(dirs RealmDirs) (*Realm, error) {
	deadline := time.Now().Add(realmLockWait)
	wait := 5 * time.Millisecond
	for {
		r, err := OpenRealm(dirs)
		if _, locked := errors.AsType[*ErrRealmLocked](err); !locked || time.Now().Add(wait).After(deadline) {
			return r, err
		}
		time.Sleep(wait)
		wait = min(2*wait, 100*time.Millisecond)
	}
}

// realmFree reports whether no process holds the realm's lock. It takes the lock for a moment to find out; a manager
// starting in that moment tries again (openRealmWaiting).
func realmFree(dirs RealmDirs) bool {
	f, err := os.OpenFile(filepath.Join(dirs.Dir, "manager.lock"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	defer f.Close()
	locked, err := lockFile(f)
	if err != nil || !locked {
		return false
	}
	_ = unlockFile(f)
	return true
}

// Dirs returns the realm's directories, completed.
func (r *Realm) Dirs() RealmDirs { return r.dirs }

// StateDir creates the state directory on first use and returns it; nothing is written there unless persistence is
// on.
func (r *Realm) StateDir() (string, error) {
	if err := privateDir(r.dirs.StateDir); err != nil {
		return "", err
	}
	return r.dirs.StateDir, nil
}

// Close releases the lock.
func (r *Realm) Close() error {
	if r.lock == nil {
		return nil
	}
	err := r.lock.Close()
	r.lock = nil
	return err
}

// privateDir creates dir with mode 0700 and checks that it belongs to the current user and is not open to others.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return checkPrivate(dir, fi)
}
