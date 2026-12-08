package drawn

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// ovFixture is a view of #1 api (production) with four other sessions: a failed build, a web server, a vault reading
// a password, and top on the alternate screen; each with a snapshot already read at its seq.
func ovFixture(t *testing.T, cols, rows int) *view {
	t.Helper()
	v := lineView(t, cols, rows, Options{Session: "api"})
	code := 1
	yes := true
	run := &api.ProcessInfo{State: api.StateRunning}
	act := &api.ActivityInfo{Seq: 5}
	infos := []api.SessionInfo{
		{ID: "s-api", Number: 1, Name: "api", Process: run, Activity: act, Meta: map[string]string{"env": "prod"}},
		{ID: "s-build", Number: 2, Name: "build", Activity: act,
			Process: &api.ProcessInfo{State: api.StateEnded, Exit: &api.Exit{Code: &code}}},
		{ID: "s-web", Number: 3, Name: "web", Process: run, Activity: act},
		{ID: "s-vault", Number: 4, Name: "vault", Process: run, Activity: act, Terminal: &api.TerminalInfo{HiddenInput: &yes}},
		{ID: "s-top", Number: 5, Name: "top", Process: run, Activity: act},
	}
	v.members[""] = infos[0]
	v.area = compose.Rect{Cols: cols, Rows: rows - 1} // the production bar takes the last row
	screens := map[api.ID][]string{
		"s-api":   {"$ systemctl status api", "Active: active (running)", "$ "},
		"s-build": {"go build ./...", "main.go:3: undefined: x", "make: *** Error 1"},
		"s-web":   {"listening on :8080", "GET / 200", "GET /health 200"},
		"s-vault": {"vault login", "Password: "},
		"s-top":   {"top - 12:00 up 3 days", "Tasks: 211", "", "  PID USER  %CPU", "    1 root   0.0", "", "", "", "", "footer"},
	}
	v.ov.snaps = map[api.ID]*ovSnap{}
	for _, in := range infos {
		c := compose.NewCanvas(40, 10)
		for y, l := range screens[in.ID] {
			c.Text(0, y, l, api.Style{})
		}
		v.ov.snaps[in.ID] = &ovSnap{seq: 5, canvas: c, alt: in.ID == "s-top"}
		if in.ID != "s-api" {
			v.others = append(v.others, other{info: in, state: sessionstate.Of(in, false, time.Unix(1000, 0), false)})
		}
	}
	v.ov.read = func(context.Context, api.ID) (api.Screen, error) {
		t.Error("a tile was read again although its session did not change")
		return api.Screen{}, nil
	}
	return v
}

// TestOverviewGolden keeps the overview at 120 columns: tiles with names, state words, the production badge, the
// last rows of a shell, the middle of an alternate screen, and no content for a session reading a password.
func TestOverviewGolden(t *testing.T) {
	now := time.Unix(1000, 0)
	v := ovFixture(t, 120, 32)
	v.openOverview()
	v.drawOverview(now)
	out, scr := renderLines(t, v, now)
	for _, want := range []string{"#1 api", " PROD ", "failed 1", "input masked", "Tasks: 211", "GET /health 200"} {
		if !strings.Contains(scr, want) {
			t.Fatalf("the overview misses %q:\n%s", want, scr)
		}
	}
	if strings.Contains(scr, "Password") {
		t.Fatalf("the overview shows a session reading a password:\n%s", scr)
	}
	if len(out) > 20000 {
		t.Fatalf("the overview cost %d bytes", len(out))
	}
	v.ovKey(event{kind: evKey, key: "Right"}, now)
	v.drawOverview(now)
	out, moved := renderLines(t, v, now)
	if len(out) > 6000 {
		t.Fatalf("moving the choice cost %d bytes", len(out))
	}
	golden(t, "overview", section("overview 120", scr)+section("after Right", moved))
}

// A tile is read again only after its session's seq moved, and no sooner than ovFastGap after its last read.
func TestOverviewReadsOnlyChangedSessions(t *testing.T) {
	now := time.Unix(1000, 0)
	v := ovFixture(t, 120, 32)
	var reads atomic.Int32
	v.ov.read = func(_ context.Context, id api.ID) (api.Screen, error) {
		reads.Add(1)
		return api.Screen{Format: api.FormatGrid, Grid: &api.Grid{}, Cols: 10, Rows: 2}, nil
	}
	drained := int32(0)
	settle := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for reads.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("%d reads, want %d", reads.Load(), want)
			}
			time.Sleep(time.Millisecond)
		}
		for ; drained < want; drained++ {
			select {
			case f := <-v.later:
				f(v)
			case <-time.After(5 * time.Second):
				t.Fatal("a read never came back")
			}
		}
	}
	v.openOverview()
	v.drawOverview(now)
	v.drawOverview(now.Add(time.Second))
	if n := reads.Load(); n != 0 {
		t.Fatalf("%d reads of unchanged sessions", n)
	}
	o := &v.others[1] // web
	o.info.Activity = &api.ActivityInfo{Seq: 6}
	v.drawOverview(now.Add(2 * time.Second))
	settle(1)
	o.info.Activity = &api.ActivityInfo{Seq: 7}
	v.drawOverview(now.Add(2*time.Second + 100*time.Millisecond))
	if n := reads.Load(); n != 1 || v.ov.deadline() != now.Add(2*time.Second+ovFastGap) {
		t.Fatalf("a read %v after the last: %d reads, next due %v", 100*time.Millisecond, n, v.ov.deadline())
	}
	v.drawOverview(now.Add(2*time.Second + ovFastGap))
	settle(2)
}

// TestOverviewZoomGoldens keeps the chosen tile's frame growing over the area at its start, middle, and end on an
// injected clock, with a byte cap per motion frame.
func TestOverviewZoomGoldens(t *testing.T) {
	t0 := time.Unix(1000, 0)
	v := ovFixture(t, 120, 32)
	renderLines(t, v, t0) // the picture before; only the motion's own frames count below
	v.startZoom(compose.Rect{X: 40, Y: 10, Cols: 40, Rows: 10})
	var all strings.Builder
	for _, d := range []time.Duration{0, 60 * time.Millisecond, zoomFor + 30*time.Millisecond} {
		now := t0.Add(d)
		v.drawOverview(now)
		out, scr := renderLines(t, v, now)
		if len(out) > 6000 {
			t.Fatalf("the zoom at %v cost %d bytes", d, len(out))
		}
		all.WriteString(section(fmt.Sprintf("zoom at %v", d), scr))
	}
	if !v.ov.deadline().IsZero() {
		t.Fatalf("the zoom still wants a frame at %v", v.ov.deadline())
	}
	golden(t, "overview-zoom", all.String())
}

// Enter in the overview switches to the chosen session in place.
func TestOverviewEnterSwitchesInPlace(t *testing.T) {
	f := newFixture(t)
	a := f.bridge(api.Spec{Name: "api"})
	a.print("API SCREEN\r\n")
	b := f.bridge(api.Spec{Name: "build"})
	b.print("BUILD SCREEN\r\n")
	m := newMemTerm(t, 100, 24)
	done := attach(t, f.svc, m, Options{Session: "api"})
	m.waitText("API SCREEN")
	m.typeKeys("\x11\t")
	m.waitText("overview · 2 sessions")
	m.typeKeys("\x1b[C")
	m.waitText("BUILD SCREEN") // the build tile's snapshot
	m.typeKeys("\r")
	m.waitScreen("the build session in front", func(s string) bool {
		return strings.Contains(s, "BUILD SCREEN") && !strings.Contains(s, "overview")
	})
	select {
	case r := <-done:
		t.Fatalf("the view ended instead of switching in place: %+v", r)
	default:
	}
	m.typeKeys("x")
	b.waitTyped("x")
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.How != HowDetached || r.Session != b.sess.ID() {
		t.Fatalf("result %+v", r)
	}
}
