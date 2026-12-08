package persist_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/persist"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session/sessiontest"
)

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// manager runs a manager in the realm at dir; stop ends it and releases the realm.
func manager(t *testing.T, dir string, p service.Persister, mut ...func(*service.Config)) (svc *service.Service,
	stop func()) {
	t.Helper()
	cfg := service.Config{Realm: service.RealmDirs{Dir: dir}}
	if p != nil {
		cfg.Persister = p
	}
	for _, m := range mut {
		m(&cfg)
	}
	s, err := service.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		s.Close()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}
	t.Cleanup(stop)
	return s, stop
}

// endedBridge starts a bridge session, feeds it output, and ends it with the exit code.
func endedBridge(t *testing.T, svc wisp.Service, name, output string, code int) api.ID {
	t.Helper()
	ctx := ctxT(t)
	s := must[wisp.Session](t)(svc.Start(ctx, api.Spec{Name: name, Transport: api.TransportBridge}))
	f := must[wisp.Feed](t)(s.Feed(ctx, api.FeedOptions{}))
	if err := f.Send(ctx, api.Output{Data: []byte(output)}); err != nil {
		t.Fatal(err)
	}
	if err := f.Send(ctx, api.Exited{Exit: api.Exit{Code: &code}}); err != nil {
		t.Fatal(err)
	}
	for {
		fr, err := f.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := fr.(api.End); ok {
			break
		}
	}
	return s.ID()
}

// waitFile polls until the file exists or not.
func waitFile(t *testing.T, path string, exists bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(path)
		if (err == nil) == exists {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: exists = %v, want %v", path, err == nil, exists)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// output scrolls past the screen, uses colors and a title, and records one shell command.
func output() string {
	var b strings.Builder
	b.WriteString("\x1b]2;the title\x07")
	for i := range 40 {
		fmt.Fprintf(&b, "line %d \x1b[1;3%dmcolored\x1b[0m\r\n", i, i%8)
	}
	b.WriteString("\x1b]133;A\x07$ \x1b]133;B\x07make\r\n\x1b]133;C\x07built\r\n\x1b]133;D;2\x07")
	b.WriteString("\x1b]133;A\x07$ \x1b[44mbye\x1b[0m")
	return b.String()
}

var views = []api.ViewSpec{
	{}, {Scrollback: true}, {Format: api.FormatVT}, {Format: api.FormatVT, Scrollback: true},
	{Format: api.FormatHTML, Scrollback: true}, {Format: api.FormatGrid}, {Format: api.FormatGrid, Scrollback: true},
	{Tail: 3, Unwrap: true}, {Region: &api.Region{Row: 2, Col: 3, Rows: 4, Cols: 10}},
}

type picture struct {
	screens  []api.Screen
	commands []api.Command
}

func read(t *testing.T, s wisp.Session) picture {
	t.Helper()
	ctx := ctxT(t)
	var p picture
	for _, v := range views {
		scr := must[api.Screen](t)(s.Screen(ctx, v))
		p.screens = append(p.screens, scr)
	}
	p.commands = must[[]api.Command](t)(s.Commands(ctx, api.CommandsQuery{}))
	return p
}

func TestRestartKeepsTheFinalScreen(t *testing.T) {
	realm := t.TempDir()
	store := persist.New(persist.Options{})
	svc, stop := manager(t, realm, store)
	ctx := ctxT(t)
	id := endedBridge(t, svc, "job", output(), 3)
	path := filepath.Join(store.Dir(), string(id)+".ended")
	waitFile(t, path, true)
	before := read(t, svc.Session(id))
	if len(before.commands) != 1 {
		t.Fatalf("commands before the restart = %+v", before.commands)
	}
	stop()

	store2 := persist.New(persist.Options{})
	svc2, stop2 := manager(t, realm, store2)
	got := must[api.ID](t)(svc2.Resolve(ctx, "job"))
	if got != id {
		t.Fatalf("resolve job = %s, want %s", got, id)
	}
	list := must[[]api.SessionInfo](t)(svc2.List(ctx, api.Filter{}))
	if len(list) != 1 {
		t.Fatalf("list = %+v", list)
	}
	in := list[0]
	if in.ID != id || in.Name != "job" || in.Number != 1 || in.Process.State != api.StateEnded ||
		in.Process.Exit == nil || in.Process.Exit.Code == nil || *in.Process.Exit.Code != 3 ||
		in.Terminal == nil || in.Terminal.Title != "the title" {
		t.Fatalf("restored session = %+v", in)
	}
	after := read(t, svc2.Session(id))
	for i := range views {
		if !reflect.DeepEqual(before.screens[i], after.screens[i]) {
			t.Errorf("view %+v differs after the restart:\nbefore %+v\nafter  %+v", views[i], before.screens[i],
				after.screens[i])
		}
	}
	// Compare as clients see them: JSON keeps durations in milliseconds and times without the monotonic clock.
	if a, b := must[[]byte](t)(json.Marshal(before.commands)), must[[]byte](t)(json.Marshal(after.commands)); string(a) != string(b) {
		t.Errorf("commands differ:\nbefore %+v\nafter  %+v", before.commands, after.commands)
	}
	res := must[api.WaitResult](t)(svc2.Session(id).Wait(ctx, api.Until{Any: []api.Condition{{Text: "built"}}}))
	if res.Outcome != api.OutcomeMet {
		t.Errorf("wait for text on the final screen = %+v", res)
	}
	a := must[wisp.Attachment](t)(svc2.Session(id).Attach(ctx, api.AttachOptions{}))
	var kinds []string
	for {
		f, err := a.Recv(ctx)
		if err != nil {
			break
		}
		kinds = append(kinds, fmt.Sprintf("%T", f))
	}
	if got := strings.Join(kinds, " "); got != "api.Reset api.Redraw api.Exited api.End" {
		t.Errorf("attach to a restored session sent %s", got)
	}
	_, err := svc2.Session(id).Respawn(ctx, api.RespawnOptions{})
	if e := api.AsError(err); e == nil || e.Code != api.CodeUnsupported {
		t.Errorf("respawn of a restored session: %v", err)
	}

	// A new session takes the next number.
	id2 := endedBridge(t, svc2, "", "x", 0)
	if in := must[api.SessionInfo](t)(svc2.Session(id2).Status(ctx)); in.Number != 2 {
		t.Errorf("a new session's number = %d, want 2", in.Number)
	}
	if err := svc2.Session(id).Remove(ctx, api.RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFile(t, path, false)
	stop2()

	svc3, _ := manager(t, realm, persist.New(persist.Options{}))
	if _, err := svc3.Resolve(ctx, string(id)); api.AsError(err) == nil || api.AsError(err).Code != api.CodeNoSession {
		t.Errorf("the removed session came back: %v", err)
	}
}

// A restarted manager removes the kept sessions whose program ended longer ago than the retention, by the time each
// ended, and drops their files; one that ended later stays.
func TestRestartRemovesSessionsPastTheirRetention(t *testing.T) {
	realm := t.TempDir()
	clock := sessiontest.NewClock(time.Unix(1_800_000_000, 0))
	withClock := func(c *service.Config) { c.Clock = clock }
	store := persist.New(persist.Options{})
	svc, stop := manager(t, realm, store, withClock)
	old := endedBridge(t, svc, "old", "x", 0)
	clock.Advance(2 * time.Hour)
	recent := endedBridge(t, svc, "recent", "y", 0)
	stop()
	oldPath := filepath.Join(store.Dir(), string(old)+".ended")
	waitFile(t, oldPath, true)
	waitFile(t, filepath.Join(store.Dir(), string(recent)+".ended"), true)

	clock.Advance(service.DefaultEndedRetention - 2*time.Hour + time.Minute)
	svc2, _ := manager(t, realm, persist.New(persist.Options{}), withClock)
	waitFile(t, oldPath, false)
	list := must[[]api.SessionInfo](t)(svc2.List(ctxT(t), api.Filter{}))
	if len(list) != 1 || list[0].ID != recent {
		t.Fatalf("after the restart: %+v", list)
	}
}

// TestNamesStayUniqueAcrossRestarts checks that a session that takes the name of an ended one leaves that one unnamed,
// and that the restored sessions keep it so, also once the session that took the name is gone.
func TestNamesStayUniqueAcrossRestarts(t *testing.T) {
	realm := t.TempDir()
	named := func(svc *service.Service) []api.ID {
		var ids []api.ID
		for _, in := range must[[]api.SessionInfo](t)(svc.List(ctxT(t), api.Filter{})) {
			if in.Name == "x" {
				ids = append(ids, in.ID)
			}
		}
		return ids
	}
	svc, stop := manager(t, realm, persist.New(persist.Options{}))
	old := endedBridge(t, svc, "x", "a", 0)
	cur := endedBridge(t, svc, "x", "b", 0)
	if ids := named(svc); len(ids) != 1 || ids[0] != cur {
		t.Fatalf("sessions named x: %v, want only %s", ids, cur)
	}
	stop()
	svc2, stop2 := manager(t, realm, persist.New(persist.Options{}))
	if ids := named(svc2); len(ids) != 1 || ids[0] != cur {
		t.Fatalf("sessions named x after a restart: %v, want only %s (the earlier one is %s)", ids, cur, old)
	}
	// With the newer one gone, the earlier one does not take the name back.
	if err := svc2.Session(cur).Remove(ctxT(t), api.RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	stop2()
	svc3, _ := manager(t, realm, persist.New(persist.Options{}))
	if ids := named(svc3); len(ids) != 0 {
		t.Fatalf("sessions named x after the named one was removed and the manager restarted: %v", ids)
	}
	if _, err := svc3.Session(old).Status(ctxT(t)); err != nil {
		t.Fatalf("the earlier session is gone: %v", err)
	}
}

func TestNoPersisterWritesNothing(t *testing.T) {
	realm := t.TempDir()
	svc, stop := manager(t, realm, nil)
	endedBridge(t, svc, "job", output(), 0)
	stop()
	dirs := svc.Realm().Dirs()
	if _, err := os.Stat(dirs.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the state directory exists without persistence: %v", err)
	}
}

func TestRespawnDropsTheKeptEnd(t *testing.T) {
	ctx := ctxT(t)
	store := persist.New(persist.Options{})
	svc, _ := manager(t, t.TempDir(), store)
	exe := must[string](t)(os.Executable())
	s := must[wisp.Session](t)(svc.Start(ctx, api.Spec{Program: api.Program{Argv: []string{exe},
		Env: []string{roleEnv + "=exit"}}}))
	path := filepath.Join(store.Dir(), string(s.ID())+".ended")
	waitFile(t, path, true)
	must[api.SessionInfo](t)(s.Respawn(ctx, api.RespawnOptions{Program: api.Program{Env: []string{roleEnv + "=wait"}}}))
	waitFile(t, path, false)
	if err := s.Stop(ctx, api.StopOptions{Kill: true}); err != nil {
		t.Fatal(err)
	}
	waitFile(t, path, true)

	// A program that exits at once after a respawn is kept too; Respawn returns after the old file is gone.
	must[api.SessionInfo](t)(s.Respawn(ctx, api.RespawnOptions{Program: api.Program{Env: []string{roleEnv + "=exit"}}}))
	waitFile(t, path, true)
}

func TestStartWithoutPersistenceDeletesKeptSessions(t *testing.T) {
	realm := t.TempDir()
	store := persist.New(persist.Options{})
	svc, stop := manager(t, realm, store)
	id := endedBridge(t, svc, "job", "x", 0)
	path := filepath.Join(store.Dir(), string(id)+".ended")
	waitFile(t, path, true)
	stop()

	// A host that cannot tell whether persistence is on keeps the files.
	_, stop = manager(t, realm, nil, func(c *service.Config) { c.NoCleanStart = true })
	stop()
	waitFile(t, path, true)

	var logs strings.Builder
	manager(t, realm, nil, func(c *service.Config) { c.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a manager without persistence left the kept session: %v", err)
	}
	if !strings.Contains(logs.String(), "started clean") || !strings.Contains(logs.String(), "count=1") {
		t.Errorf("the clean start was not logged:\n%s", logs.String())
	}
}

func TestShutdownSavesSessionsTheEventsMissed(t *testing.T) {
	realm := t.TempDir()
	store := persist.New(persist.Options{})
	// Events wait an hour between upserts, so only the shutdown can save the session.
	svc, stop := manager(t, realm, store, func(c *service.Config) { c.EventInterval = time.Hour })
	id := endedBridge(t, svc, "job", "saved at shutdown", 0)
	path := filepath.Join(store.Dir(), string(id)+".ended")
	stop()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the shutdown did not save the ended session: %v", err)
	}
}
