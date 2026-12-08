package drawn

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/sessionstate"
	"github.com/nmeilick/wisp/render"
	"github.com/nmeilick/wisp/term"
)

var shotsDir = flag.String("shots", "", "render TestShots's pictures into this directory")

// shotTerm is a memTerm that answers the capability queries as a modern terminal would, with the render theme's
// background, so the pictures show what such a terminal shows.
type shotTerm struct{ *memTerm }

func (s shotTerm) Write(p []byte) (int, error) {
	n, err := s.memTerm.Write(p)
	if bytes.Contains(p, []byte("\x1b[>0q")) {
		s.in <- []byte("\x1bP>|kitty(0.35.2)\x1b\\\x1b[?2026;2$y\x1b[?0u\x1b]11;rgb:1f1f/1f1f/2828\x1b\\\x1b[?62;22c")
	}
	return n, err
}

// TestShots renders the bar, the menu, the help card, a box, and the launcher at 80 and 120 columns as PNGs into the
// directory -shots names, for people to review the look. It is skipped without -shots.
func TestShots(t *testing.T) {
	dir := *shotsDir
	if dir == "" {
		t.Skip("-shots is not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{80, 24}, {120, 32}} {
		cols, rows := size[0], size[1]
		t.Run(fmt.Sprint(cols), func(t *testing.T) {
			f := newFixture(t)
			api1 := f.bridge(api.Spec{Name: "api", Cols: cols, Rows: rows, Meta: map[string]string{"env": "prod", "host": "db1"}})
			api1.print("$ systemctl status api\r\n● api.service - API server\r\n   Active: \x1b[32mactive (running)\x1b[0m since Mon\r\n" +
				"$ tail -n 3 /var/log/api.log\r\n12:01:07 GET /health 200\r\n12:01:09 POST /orders 201\r\n12:01:12 GET /orders/7 \x1b[31m500\x1b[0m\r\n$ ")
			build := f.bridge(api.Spec{Name: "build", Cols: 60, Rows: 10})
			build.print("make: *** [all] Error 1\r\n")
			build.exit(1)
			web := f.bridge(api.Spec{Name: "web", Cols: 60, Rows: 10})
			web.print("listening on :8080\r\n")
			f.bridge(api.Spec{Group: "ops", Member: "logs", Cols: 60, Rows: 10})
			f.bridge(api.Spec{Group: "ops", Member: "shell", Cols: 60, Rows: 10})

			shoot := func(m *memTerm, name string) {
				t.Helper()
				settle(m)
				m.mu.Lock()
				scr, err := m.vt.Screen(api.ViewSpec{Format: api.FormatGrid})
				m.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				var b bytes.Buffer
				if err := render.Screen(&b, &scr, render.Options{Scale: 1}); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, cols)), b.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			m := newMemTerm(t, cols, rows)
			ctx, cancel := context.WithCancel(ctxT(t))
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = Attach(ctx, f.svc, shotTerm{m}, Options{Session: "api", Bar: BarAlways, Menu: MenuFull,
					Getenv: shotEnv})
			}()
			m.waitText("orders/7")
			shoot(m, "bar")
			m.typeKeys("\x11")
			m.waitText("detach")
			shoot(m, "menu")
			m.typeKeys("?")
			shoot(m, "help")
			m.typeKeys("\x1b")
			settle(m)
			m.typeKeys("\x1b")
			box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "api", Title: "deploy?", Grab: api.GrabNow}, Cols: 44, Rows: 6})
			box.print("Deploy api 2.4.1 to prod?\r\n\r\n  y  deploy now\r\n  n  cancel")
			m.waitText("deploy now")
			shoot(m, "box")
			cancel()
			<-done

			lm := newMemTerm(t, cols, rows)
			lctx, lcancel := context.WithCancel(ctxT(t))
			ldone := make(chan struct{})
			go func() {
				defer close(ldone)
				_, _ = Launch(lctx, f.svc, shotTerm{lm}, LaunchOptions{Attach: Options{Getenv: shotEnv}})
			}()
			lm.waitText("web")
			shoot(lm, "launcher")
			lcancel()
			<-ldone
		})
	}
}

// shotEnv is the environment of the pictures' terminal.
func shotEnv(k string) string {
	return map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"}[k]
}

// settle waits until the view wrote nothing for a moment.
func settle(m *memTerm) {
	last, since := -1, time.Now()
	for time.Since(since) < 400*time.Millisecond {
		if n := len(m.output()); n != last {
			last, since = n, time.Now()
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestShotsPhase3to5 renders the card, the search, a split group with its rail, the overview, and a toast in the middle
// of its movement at 120 columns into the directory -shots names. It is skipped without -shots.
func TestShotsPhase3to5(t *testing.T) {
	dir := *shotsDir
	if dir == "" {
		t.Skip("-shots is not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const cols, rows = 120, 32
	png := func(name string, scr *api.Screen) {
		t.Helper()
		var b bytes.Buffer
		if err := render.Screen(&b, scr, render.Options{Scale: 1}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".png"), b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shoot := func(m *memTerm, name string) {
		t.Helper()
		settle(m)
		m.mu.Lock()
		scr, err := m.vt.Screen(api.ViewSpec{Format: api.FormatGrid})
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		png(name, &scr)
	}
	f := newFixture(t)
	api1 := f.bridge(api.Spec{Name: "api", Cols: cols, Rows: rows, Meta: map[string]string{"env": "prod", "host": "db1"}})
	api1.print("$ tail -n 3 /var/log/api.log\r\n12:01:07 GET /health 200\r\n12:01:09 POST /orders 201\r\n" +
		"12:01:12 GET /orders/7 \x1b[31m500\x1b[0m\r\n$ ")
	build := f.bridge(api.Spec{Name: "build", Cols: 60, Rows: 10})
	build.print("go test ./...\r\nok   wisp/compose 0.05s\r\nFAIL wisp/drawn 11.2s\r\n")
	build.exit(1)
	web := f.bridge(api.Spec{Name: "web", Cols: 60, Rows: 10})
	web.print("listening on :8080\r\nGET / 200 1.2ms\r\n")
	logs := f.bridge(api.Spec{Group: "ops", Member: "logs", Cols: 60, Rows: 10})
	logs.print("Dec 08 12:01:07 api[812]: ready\r\nDec 08 12:01:09 api[812]: order 7 failed\r\n")
	shell := f.bridge(api.Spec{Group: "ops", Member: "shell", Cols: 60, Rows: 10})
	shell.print("$ uptime\r\n 12:02  up 41 days,  load 0.31\r\n$ ")

	run := func(o Options) (*memTerm, func()) {
		m := newMemTerm(t, cols, rows)
		ctx, cancel := context.WithCancel(ctxT(t))
		done := make(chan struct{})
		o.Getenv = shotEnv
		go func() {
			defer close(done)
			_, _ = Attach(ctx, f.svc, shotTerm{m}, o)
		}()
		return m, func() { cancel(); <-done }
	}

	m, stop := run(Options{Session: "api", Bar: BarAlways})
	m.waitText("orders/7")
	m.typeKeys("\x11")
	m.waitText("Space search")
	shoot(m, "palette")
	m.typeKeys(" bu")
	m.waitText("#2 build")
	shoot(m, "search")
	m.typeKeys("\x1b\x1b\x1b")
	m.typeKeys("\x11\t")
	m.waitText("#3 web")
	shoot(m, "overview")
	stop()

	m, stop = run(Options{Group: "ops", Bar: BarAlways})
	m.waitText("ready")
	m.typeKeys("\x11|")
	m.waitText("╭─ shell")
	shoot(m, "split")
	m.typeKeys("\x11g")
	m.waitScreen("the rail", func(s string) bool { return strings.Contains(s, "logs") && strings.Count(s, "shell") >= 2 })
	shoot(m, "rail")
	stop()

	// A toast halfway into the window, on a clock the test sets.
	v := lineView(t, cols, rows, Options{Session: "api", Bar: BarAlways})
	v.caps.Background = api.RGB(0x1f, 0x1f, 0x28)
	v.applyTheme()
	failed := api.SessionInfo{ID: "s-b", Number: 2, Name: "build"}
	v.others = []other{{info: failed, state: sessionstate.State{Word: "failed 1", Tone: sessionstate.ToneError, Needs: true}}}
	v.showToast(failed, "failed 1")
	t0 := time.Unix(1000, 0)
	renderLines(t, v, t0) // the toast's movement starts with its first picture
	renderLines(t, v, t0.Add(toastIn/2))
	e, _ := lineTerms.Load(v)
	scr, err := e.(*term.Terminal).Screen(api.ViewSpec{Format: api.FormatGrid})
	if err != nil {
		t.Fatal(err)
	}
	png("motion-toast-mid", &scr)
}
