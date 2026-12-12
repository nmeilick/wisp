package drawn

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext/lua"
)

func TestLauncherAttachKeepsTerminalHistory(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "count", Cols: 60, Rows: 12})
	for i := 1; i <= 40; i++ {
		b.print(fmt.Sprintf("Line %02d\r\n", i))
	}
	m := newMemTerm(t, 60, 12)
	done := make(chan error, 1)
	go func() {
		_, err := Launch(ctxT(t), f.svc, m, LaunchOptions{Attach: Options{History: 40, NoBar: true}})
		done <- err
	}()
	m.waitText("1 session")
	m.typeKeys("a")
	m.waitScreen("the attached counter", func(s string) bool {
		return strings.Contains(s, "Line 40") && !strings.Contains(s, "1 session")
	})
	for i := 41; i <= 80; i++ {
		b.print(fmt.Sprintf("Line %02d\r\n", i))
	}
	m.waitText("Line 80")
	history := m.scrollback()
	for i := 1; i <= 80; i++ {
		if strings.Count(history, fmt.Sprintf("Line %02d", i)) != 1 {
			t.Fatalf("line %d missing or duplicated in the terminal's history:\n%s", i, history)
		}
	}
	m.typeKeys("\x11")
	m.waitText("1 session")
	m.typeKeys("q")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the launcher did not quit")
	}
}

func TestLauncherAttachesAndReturnsThenQuits(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "web", Cols: 60, Rows: 14})
	b.print("WEB SCREEN\r\n")
	m := newMemTerm(t, 60, 14)
	type out struct {
		code int
		err  error
	}
	done := make(chan out, 1)
	go func() {
		code, err := Launch(ctxT(t), f.svc, m, LaunchOptions{})
		done <- out{code, err}
	}()
	m.waitText("web")
	// The preview's title joins only the fields that say something: a bridge has no command.
	if s := m.waitText("#1 web · running"); strings.Contains(s, "·  ·") {
		t.Fatalf("an empty field between separators:\n%s", s)
	}
	m.typeKeys("a")
	m.waitText("WEB SCREEN")
	m.waitText("#1 web")
	m.typeKeys("x")
	b.waitTyped("x")
	m.typeKeys("\x11") // detaches back to the launcher
	m.waitText("1 session")
	m.typeKeys("q")
	select {
	case o := <-done:
		if o.err != nil || o.code != 0 {
			t.Fatalf("launcher ended with %d, %v", o.code, o.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the launcher did not quit; screen:\n%s", m.screen())
	}
}

// n starts a shell and attaches to it at once. When the shell exits, the launcher shows its list again, with the
// session ended and its final screen in the preview.
func TestLauncherNewShellAttachesAndItsExitReturnsToTheList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shell is sh")
	}
	f := newFixture(t)
	m := newMemTerm(t, 60, 20)
	done := make(chan error, 1)
	go func() {
		code, err := Launch(ctxT(t), f.svc, m, LaunchOptions{Shell: []string{"sh", "-c", "echo NEW-SHELL; read l; echo LAST-$l; exit 3"}})
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		done <- err
	}()
	m.waitText("No sessions yet")
	m.typeKeys("n")
	m.waitText("NEW-SHELL")
	// Only an attach passes these keys to the shell; the list would take them as its own.
	m.typeKeys("ok\r")
	m.waitText("#1 exited with code 3")
	m.waitText("LAST-ok")
	m.typeKeys("q")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the launcher ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the launcher did not quit; screen:\n%s", m.screen())
	}
}

// s starts a start-file entry and attaches to the session it opened, or to the group of a group entry. The sessions
// run already, as 'wisp start' keeps a running session.
func TestLauncherStartEntryAttaches(t *testing.T) {
	f := newFixture(t)
	other := f.bridge(api.Spec{Name: "other"})
	web := f.bridge(api.Spec{Name: "web"})
	// 'wisp start GROUP' declares the group.
	if _, err := f.svc.PutGroup(ctxT(t), "pair", api.GroupSpec{}); err != nil {
		t.Fatal(err)
	}
	member := f.bridge(api.Spec{Group: "pair", Member: "m"})
	var mu sync.Mutex
	var started []string
	o := LaunchOptions{
		Entries: func() ([]lua.StartEntry, error) {
			return []lua.StartEntry{{ID: "web"}, {ID: "pair", Group: true}}, nil
		},
		Start: func(_ context.Context, id string) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			started = append(started, id)
			return 0, nil
		},
	}
	m := newMemTerm(t, 60, 20)
	done := make(chan error, 1)
	go func() {
		_, err := Launch(ctxT(t), f.svc, m, o)
		done <- err
	}()
	// The launcher drops keys other than moves for a moment after an attach ends: s waits for the menu, which is the
	// view's palette; Ctrl-U clears an s typed into it after it opened.
	openMenu := func() {
		var last time.Time
		m.waitScreen("the start menu", func(s string) bool {
			if time.Since(last) > 50*time.Millisecond {
				m.typeKeys("s")
				last = time.Now()
			}
			return strings.Contains(s, "group pair")
		})
		m.typeKeys("\x15")
	}
	// The attached view names the session in front and the detach key on its last row.
	attached := func(who string) {
		m.waitScreen("the attach to "+who, func(s string) bool {
			rows := strings.Split(strings.TrimRight(s, "\n"), "\n")
			last := rows[len(rows)-1]
			return strings.Contains(last, who) && strings.Contains(last, "Ctrl-q")
		})
	}
	m.waitText("other")
	openMenu()
	m.typeKeys("\r")
	attached("#2 web")
	m.typeKeys("x")
	web.waitTyped("x")
	m.typeKeys("\x11")
	m.waitText("detached from")
	openMenu()
	m.typeKeys("pai")
	m.waitText("❯ pai")
	m.typeKeys("\r")
	attached("#3 pair/m")
	m.typeKeys("y")
	member.waitTyped("y")
	m.typeKeys("\x11")
	m.waitText("detached from group pair")
	m.typeKeys("q")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the launcher ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the launcher did not quit; screen:\n%s", m.screen())
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(started, " "); got != "web pair" || other.typedNow() != "" {
		t.Fatalf("started %q; the other session got %q", got, other.typedNow())
	}
}

// A session taller than the preview shows its last rows there, and in the viewer when it is taller than the window:
// the bottom is where a prompt or a program's input usually is.
func TestLauncherPreviewShowsTheBottom(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "tall", Cols: 60, Rows: 30})
	var out strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&out, "ROW %02d", i)
		if i < 30 {
			out.WriteString("\r\n")
		}
	}
	b.print(out.String())
	m := newMemTerm(t, 60, 20)
	ctx, cancel := context.WithCancel(ctxT(t))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Launch(ctx, f.svc, m, LaunchOptions{})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the launcher did not stop")
		}
	})
	s := m.waitText("ROW 30")
	if strings.Contains(s, "ROW 01") {
		t.Fatalf("the preview shows the top of the session:\n%s", s)
	}
	m.typeKeys("\r")
	s = m.waitScreen("the viewer", func(s string) bool { return strings.Contains(s, "Esc back") })
	if !strings.Contains(s, "ROW 30") || strings.Contains(s, "ROW 01") {
		t.Fatalf("the viewer does not show the bottom of the session:\n%s", s)
	}
}

// The launcher shows one session at a time: a placement replaces the one before, so a session the script lost track
// of, as when the time budget stopped a callback right after it placed one, stays behind no later preview.
func TestLauncherPlacementReplacesTheOneBefore(t *testing.T) {
	v := &view{o: Options{launcher: &launcherHost{}}, memberIDs: map[string]api.ID{},
		places: map[string]lua.Placement{}, wake: make(chan struct{}, 1)}
	u := &extUI{v: v}
	a, b := "_saaaaaaaaaaaaaaaa", "_sbbbbbbbbbbbbbbbb"
	for _, id := range []string{a, b} {
		if err := u.Place(id, lua.Placement{LastRows: 10}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := v.places[b]; !ok || len(v.places) != 1 || len(v.memberIDs) != 1 {
		t.Fatalf("placed %v, members %v; want only %s", v.places, v.memberIDs, b)
	}
}
