package service_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/entry"
	"github.com/nmeilick/wisp/internal/testproc"
	"github.com/nmeilick/wisp/service"
)

// Roles of the test binary when a test starts it again.
const (
	roleEnv = "WISP_SERVICE_TEST_ROLE"
	dirEnv  = "WISP_SERVICE_TEST_DIR"
	// exitMarkEnv names a directory where a re-executed manager leaves a file once its manager role returned.
	exitMarkEnv = "WISP_SERVICE_TEST_EXIT_MARKS"
)

func TestMain(m *testing.M) {
	entry.Register(entry.RoleManager, markManagerExit)
	if wisp.Main(wisp.WithEnvPrefix("WSVT_")) {
		return
	}
	switch os.Getenv(roleEnv) {
	case "":
		os.Exit(testproc.Main(m))
	case "shell":
		os.Exit(helperShell())
	case "lock":
		os.Exit(tryLock(os.Getenv(dirEnv)))
	case "deleted":
		os.Exit(startAfterDelete(os.Getenv(dirEnv)))
	default:
		fmt.Fprintln(os.Stderr, "unknown role")
		os.Exit(3)
	}
}

// markManagerExit runs package service's manager role and, when exitMarkEnv is set, leaves a file named after the
// process once the role returned, such as a manager that found the realm locked.
func markManagerExit(env entry.Env) (func() int, bool) {
	run, ok := service.ManagerMatcher(nil)(env)
	dir := os.Getenv(exitMarkEnv)
	if !ok || dir == "" {
		return run, ok
	}
	return func() int {
		code := run()
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("exit-%d", os.Getpid())), []byte(fmt.Sprint(code)), 0o600)
		return code
	}, true
}

// helperShell prints READY and the self credential, then echoes lines until stdin ends.
func helperShell() int {
	fmt.Printf("READY %s\r\n", os.Getenv("WISP_SELF"))
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		fmt.Printf("GOT:%s\r\n", strings.TrimSpace(sc.Text()))
	}
	return 0
}

// tryLock exits 0 when it took the realm, 10 when the realm was locked, and 1 on other failures.
func tryLock(dir string) int {
	r, err := service.OpenRealm(service.RealmDirs{Dir: dir})
	if err != nil {
		if _, ok := err.(*service.ErrRealmLocked); ok {
			return 10
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	r.Close()
	return 0
}

// newService starts a manager without a realm and runs it until the test ends.
func newService(t *testing.T, mut func(*service.Config)) *service.Service {
	t.Helper()
	var cfg service.Config
	if mut != nil {
		mut(&cfg)
	}
	s, err := service.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	t.Cleanup(func() {
		s.Close()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return s
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// bridge starts a bridge session, which needs no PTY.
func bridge(t *testing.T, svc wisp.Service, spec api.Spec) wisp.Session {
	t.Helper()
	spec.Transport = api.TransportBridge
	s, err := svc.Start(ctxT(t), spec)
	if err != nil {
		t.Fatalf("starting %+v: %v", spec, err)
	}
	return s
}

// shellProgram runs the test binary as a line-echoing program.
func shellProgram(t *testing.T) api.Program {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return api.Program{Argv: []string{exe}, Env: []string{roleEnv + "=shell"}}
}

func code(err error) api.Code {
	if e := api.AsError(err); e != nil {
		return e.Code
	}
	return ""
}

func wantCode(t *testing.T, err error, c api.Code) {
	t.Helper()
	if code(err) != c {
		t.Fatalf("got error %v, want code %s", err, c)
	}
}

func status(t *testing.T, s wisp.Session) api.SessionInfo {
	t.Helper()
	in, err := s.Status(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// recv reads frames until one satisfies want, failing on the end of the stream.
func recv[F api.Frame](t *testing.T, st interface {
	Recv(context.Context) (api.Frame, error)
}, want func(F) bool) F {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		f, err := st.Recv(ctx)
		if err != nil {
			t.Fatalf("waiting for a %T: %v", *new(F), err)
		}
		if x, ok := f.(F); ok && (want == nil || want(x)) {
			return x
		}
		if _, ok := f.(api.End); ok {
			t.Fatalf("stream ended while waiting for a %T: %+v", *new(F), f)
		}
	}
}

func strp(s string) *string { return &s }
