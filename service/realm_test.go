package service_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

// lockFromChild tries to take the realm in a new process and returns its exit code.
func lockFromChild(t *testing.T, dir string) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), roleEnv+"=lock", dirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("running the child: %v", err)
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 && code != 10 {
		t.Fatalf("child failed (%d): %s", code, out)
	}
	return cmd.ProcessState.ExitCode()
}

// TestRealmLockSurvivesGC guards the lock against Go's finalizer closing an unreferenced lock file: after garbage
// collections, another process still finds the realm locked, and finds it free once the manager closes.
func TestRealmLockSurvivesGC(t *testing.T) {
	dir := t.TempDir()
	s, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtime.GC()
	}
	if code := lockFromChild(t, dir); code != 10 {
		t.Fatalf("another process took the realm while the manager held it (exit %d)", code)
	}
	s.Close()
	if code := lockFromChild(t, dir); code != 0 {
		t.Fatalf("the realm stayed locked after the manager closed (exit %d)", code)
	}
}

func shortDir(t *testing.T) string {
	t.Helper()
	// Unix socket paths are limited to about 100 bytes, which test temporary directories can exceed.
	dir, err := os.MkdirTemp("", "wsv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "realm")
}

func TestEnsureStartsThenConnects(t *testing.T) {
	ctx := ctxT(t)
	cfg := service.EnsureConfig{Config: service.Config{Realm: service.RealmDirs{Dir: shortDir(t)}}}
	first, err := service.Ensure(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if first.Manager == nil {
		t.Fatal("the first Ensure did not start a manager")
	}
	second, err := service.Ensure(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.Manager != nil {
		t.Fatal("the second Ensure started another manager")
	}
	s, err := second.Start(ctx, api.Spec{Name: "remote", Transport: api.TransportBridge})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := first.Resolve(ctx, "remote"); err != nil || id != s.ID() {
		t.Fatalf("the manager resolves remote to %s, %v", id, err)
	}
}

func TestEnsureLaunchesManagerProcess(t *testing.T) {
	ctx := ctxT(t)
	cfg := service.EnsureConfig{Config: service.Config{Realm: service.RealmDirs{Dir: shortDir(t)}},
		Launch: service.Reexec(service.ReexecConfig{EnvPrefix: "WSVT_"}), Timeout: 15 * time.Second}
	svc, err := service.Ensure(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if svc.Manager != nil {
		t.Fatal("Ensure with a launcher ran the manager in this process")
	}
	d, err := svc.Daemon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d.PID == os.Getpid() {
		t.Fatal("the manager runs in the test process")
	}
	sd := svc.Service.(interface {
		Shutdown(context.Context, api.ShutdownRequest) error
	})
	if err := sd.Shutdown(ctx, api.ShutdownRequest{Stop: true}); err != nil {
		t.Fatal(err)
	}
	// The realm becomes free once the manager has exited.
	for lockFromChild(t, cfg.Config.Realm.Dir) != 0 {
		if ctx.Err() != nil {
			t.Fatal("the launched manager did not exit after shutdown")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A manager starting while Ensure probes the realm lock, which takes it for a moment, still gets the realm.
func TestNewOutlastsLockProbe(t *testing.T) {
	dirs := service.RealmDirs{Dir: shortDir(t)}
	stop := make(chan struct{})
	probed := make(chan struct{})
	go func() {
		defer close(probed)
		for {
			select {
			case <-stop:
				return
			default:
				service.RealmFree(dirs)
			}
		}
	}()
	defer func() {
		close(stop)
		<-probed
	}()
	for i := range 20 {
		s, err := service.New(service.Config{Realm: dirs})
		if err != nil {
			t.Fatalf("manager %d: %v", i, err)
		}
		s.Close()
	}
}

// closeGate is the in-process backend with a Close that waits for release, which holds a stopping manager between
// giving up its endpoint and releasing the realm lock.
type closeGate struct {
	*service.InProcess
	closing, release chan struct{}
}

func (b *closeGate) Close(ctx context.Context, stop bool) error {
	close(b.closing)
	<-b.release
	return b.InProcess.Close(ctx, stop)
}

// TestEnsureRelaunchesAfterOldManagerStops replaces an idle manager that is still stopping: its endpoint is gone but
// it holds the realm lock, so the first manager Ensure re-executes finds the realm locked and exits. Once the old one
// has released the realm, Ensure must launch again and connect, well before its timeout.
func TestEnsureRelaunchesAfterOldManagerStops(t *testing.T) {
	ctx := ctxT(t)
	dir := shortDir(t)
	// The launched manager leaves its mark after it released the realm, which can be after shutdownLaunched
	// returned, so the directory is removed without t.TempDir's check that it stayed empty.
	marks, err := os.MkdirTemp("", "wsvmarks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(marks) })
	gate := &closeGate{InProcess: service.NewInProcess(), closing: make(chan struct{}), release: make(chan struct{})}
	old, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Serve: true, Backend: gate})
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() { ran <- old.Run(context.Background()) }()
	released := false
	release := func() {
		if !released {
			released = true
			close(gate.release)
		}
	}
	defer func() {
		release()
		old.Close()
		<-ran
	}()
	if err := old.Shutdown(ctx, api.ShutdownRequest{IfIdle: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.closing:
	case <-ctx.Done():
		t.Fatal("the old manager did not reach its backend's Close")
	}

	timeout := 15 * time.Second
	cfg := service.EnsureConfig{Config: service.Config{Realm: service.RealmDirs{Dir: dir}}, Timeout: timeout,
		Launch: service.Reexec(service.ReexecConfig{EnvPrefix: "WSVT_", Env: []string{exitMarkEnv + "=" + marks}})}
	type result struct {
		svc *service.Ensured
		err error
	}
	done := make(chan result, 1)
	began := time.Now()
	go func() {
		svc, err := service.Ensure(context.Background(), cfg)
		done <- result{svc, err}
	}()
	// The first launched manager has met the old one's lock and exited.
	for {
		if entries, _ := os.ReadDir(marks); len(entries) > 0 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("no launched manager exited while the old manager held the realm")
		}
		time.Sleep(10 * time.Millisecond)
	}
	release()
	r := <-done
	if r.err != nil {
		t.Fatalf("Ensure after %v: %v", time.Since(began), r.err)
	}
	defer shutdownLaunched(t, r.svc, dir)
	if d := time.Since(began); d > timeout/2 {
		t.Errorf("Ensure took %v of its %v timeout", d, timeout)
	}
	if d, err := r.svc.Daemon(ctx); err != nil || d.PID == os.Getpid() {
		t.Fatalf("the manager Ensure reached: %+v, %v", d, err)
	}
}

func TestReexecDropsCredentials(t *testing.T) {
	environ := []string{"PATH=/bin", "WSVT_TOKEN=a", "WSVT_TOKENS=b c", "WSVT_SELF=d", "WSVT_DAEMON_SECRET=e",
		"WSVT_SOCKET=/s", "WISP_TOKEN=f"}
	got := service.ReexecEnv(environ, service.ReexecConfig{EnvPrefix: "WSVT_", Env: []string{"X=1"}}, "WSVT_ENTRY={}")
	want := []string{"PATH=/bin", "WSVT_SOCKET=/s", "WISP_TOKEN=f", "X=1", "WSVT_ENTRY={}"}
	if !slices.Equal(got, want) {
		t.Errorf("re-exec environment %q, want %q", got, want)
	}
}

// A program's registered manager role configures the managers its Reexec launchers start, but cannot move them to
// another realm or keep them from serving it.
func TestManagerRoleConfiguresReexecManager(t *testing.T) {
	dir := t.TempDir()
	auth := hostAuth{}
	cfg, err := service.ManagerConfig(service.ManagerRole{Configure: func(c *service.Config) error {
		c.Authorizer, c.MaxSessions = auth, 3
		c.Realm, c.Serve = service.RealmDirs{Dir: "/elsewhere"}, false
		return nil
	}}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Authorizer != auth || cfg.MaxSessions != 3 || cfg.Realm.Dir != dir || !cfg.Serve {
		t.Fatalf("the re-executed manager's configuration: %+v", cfg)
	}
	if _, ok := cfg.Backend.(*service.Holders); !ok {
		t.Fatalf("backend %T, want holders", cfg.Backend)
	}
}

// A manager that Reexec starts keeps ended sessions as long as the launching side asked, also "until removed".
func TestReexecPassesTheEndedRetention(t *testing.T) {
	for _, keep := range []time.Duration{-1, 0, 90 * time.Minute} {
		cfg, err := service.ReexecManagerConfig(service.ReexecConfig{EndedRetention: keep}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.EndedRetention; (got < 0) != (keep < 0) || keep >= 0 && got != keep {
			t.Errorf("retention %v arrived as %v", keep, got)
		}
	}
}

type hostAuth struct{}

func (hostAuth) Authorize(context.Context, api.Principal, api.Action, api.Target) error {
	return api.Errorf(api.CodeUnauthorized, "no")
}

func TestEnsureNeedsRealm(t *testing.T) {
	if _, err := service.Ensure(context.Background(), service.EnsureConfig{}); err == nil {
		t.Fatal("Ensure without a realm succeeded; it must not fall back to the user's own wisp realm")
	}
}

// TestRealmEndpointsNameWhatTheRealmListensOn checks that the names a sandbox rule gets cover the manager's endpoint
// and every holder's, and that another realm's names differ.
func TestRealmEndpointsNameWhatTheRealmListensOn(t *testing.T) {
	dir := shortDir(t)
	svc, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Serve: true,
		Backend: service.NewHolders(service.HolderConfig{})})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Remove(context.Background(), api.RemoveOptions{Force: true})
	ep, err := service.RealmDirs{Dir: dir}.Endpoints()
	if err != nil {
		t.Fatal(err)
	}
	if ep.Manager != (service.RealmDirs{Dir: dir, RuntimeDir: dir}).Endpoint() || ep.Holders == "" {
		t.Fatalf("endpoints %+v", ep)
	}
	var names []string
	if runtime.GOOS == "windows" {
		if !strings.HasPrefix(`\\.\pipe\`+ep.Manager.Pipe, ep.PipePrefix) ||
			!strings.HasPrefix(`\\.\pipe\`+ep.Token.Pipe, ep.PipePrefix) {
			t.Fatalf("pipe prefix %q does not cover %+v", ep.PipePrefix, ep)
		}
		// Only pipes the realm created start with its holder prefix; the session's holder is one of them.
		entries, err := os.ReadDir(`\\.\pipe\`)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, `\\.\pipe\`+e.Name())
		}
	} else {
		if !strings.HasPrefix(ep.Manager.Unix, dir) || !strings.HasPrefix(ep.Token.Unix, dir) {
			t.Fatalf("unix endpoints %+v outside the runtime directory %s", ep, dir)
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "*", "*"))
		names = matches
	}
	if !slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, ep.Holders+string(s.ID())) }) {
		t.Fatalf("no endpoint of the session's holder starts with %q: %q", ep.Holders, names)
	}
	other, err := service.RealmDirs{Dir: shortDir(t)}.Endpoints()
	if err != nil {
		t.Fatal(err)
	}
	if other.Holders == ep.Holders || other.Manager == ep.Manager {
		t.Fatalf("two realms share endpoint names: %+v and %+v", ep, other)
	}
}
