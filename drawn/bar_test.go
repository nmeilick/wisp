package drawn

import (
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestBarNamesProductionAndOthersAndBangSwitchesInPlace(t *testing.T) {
	f := newFixture(t)
	prod := f.bridge(api.Spec{Name: "api", Meta: map[string]string{"env": "prod", "host": "db1"}})
	prod.print("API SCREEN\r\n")
	build := f.bridge(api.Spec{Name: "build"})
	build.print("BUILD SCREEN\r\n")
	m := newMemTerm(t, 80, 12)
	done := attachOn(t, f.svc, shotTerm{m}, Options{Session: "api", Bar: BarAuto, Stop: true})
	m.waitText("API SCREEN")
	m.waitText("PROD")
	m.waitText("db1")
	waitFor(t, "a truecolor bar once the terminal answered", func() bool { return strings.Contains(m.output(), ";48;2;") })
	build.print("\a")
	m.waitText("#2 bell")

	// Narrow, the key hint goes before the environment does.
	m.resize(34, 12)
	s := m.waitScreen("the bar narrowed", func(s string) bool { return !strings.Contains(s, "menu") })
	if !strings.Contains(s, "PROD") || !strings.Contains(s, "#1 api") {
		t.Fatalf("the narrow bar lost the session's identity:\n%s", s)
	}
	m.resize(80, 12)

	m.typeKeys("\x11!")
	m.waitText("BUILD SCREEN")
	m.waitScreen("the production bar gone", func(s string) bool { return !strings.Contains(s, "PROD") })
	select {
	case r := <-done:
		t.Fatalf("the view ended instead of switching in place: %+v", r)
	default:
	}
	if strings.Contains(m.output(), "wisp: left") {
		t.Fatal("switching in place wrote an end line")
	}
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.How != HowDetached || r.Session != build.sess.ID() {
		t.Fatalf("result %+v", r)
	}
	// Stop was asked of the first session; the one switched to keeps running.
	if in, err := build.sess.Status(ctxT(t)); err != nil || !running(in) {
		t.Fatalf("the session switched to was stopped: %+v, %v", in.Process, err)
	}
}

func TestBoxOverProductionWaitsToBeOpened(t *testing.T) {
	f := newFixture(t)
	under := f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12, Meta: map[string]string{"env": "prod"}})
	under.print("UNDER\r\n")
	m := newMemTerm(t, 40, 12)
	done := attach(t, f.svc, m, Options{Session: "u", Quiet: true})
	m.waitText("UNDER")
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "deploy?"}, Cols: 20, Rows: 3})
	box.print("BOX")
	m.waitText("deploy?")
	time.Sleep(boxPause + 100*time.Millisecond)
	m.typeKeys("u")
	under.waitTyped("u")
	if strings.Contains(m.screen(), "BOX") || strings.Contains(box.typedNow(), "u") {
		t.Fatalf("the box took the keyboard over production:\n%s", m.screen())
	}
	m.typeKeys("\x11") // the detach key opens it
	m.waitText("BOX")
	under.exit(0)
	waitResult(t, done)
}

func TestGateHoldsKeysAfterAMoveIntoProduction(t *testing.T) {
	var g focusGate
	t0 := time.Unix(1000, 0)
	g.hold(prodHold, t0)
	p, ok := g.ask(80, 24)
	if !ok {
		t.Fatal("the gate asked for no report")
	}
	if !g.report(p.Y+1, p.X+1, t0.Add(50*time.Millisecond)) || !g.drops(event{kind: evKey, key: "a"}, t0.Add(60*time.Millisecond)) {
		t.Fatal("a key right after the move was not held")
	}
	g.tick(t0.Add(prodHold - time.Millisecond))
	if !g.on || g.deadline() != t0.Add(prodHold) {
		t.Fatalf("the gate opened before the hold ended: on %v, deadline %v", g.on, g.deadline())
	}
	g.tick(t0.Add(prodHold))
	if g.on || g.droppedNote(t0.Add(prodHold)) != "1 key dropped" {
		t.Fatalf("after the hold: on %v, note %q", g.on, g.droppedNote(t0.Add(prodHold)))
	}
}

func TestMotionStopsOnlyOnAReallySlowLink(t *testing.T) {
	var m motion
	t0 := time.Unix(1000, 0)
	trip := func(d time.Duration) { m.noteAsk(t0); m.noteReport(t0.Add(d)) }
	trip(300 * time.Millisecond) // one slow round trip, as over a long ssh hop, is not enough
	if !m.on() {
		t.Fatal("one slow round trip stopped motion")
	}
	trip(150 * time.Millisecond)
	trip(120 * time.Millisecond)
	if m.on() {
		t.Fatal("round trips above 100 ms did not stop motion")
	}
	trip(20 * time.Millisecond)
	if !m.on() {
		t.Fatal("a fast round trip did not bring motion back")
	}
	for range 3 {
		m.noteWrite(200 * time.Millisecond)
	}
	if m.on() {
		t.Fatal("frames backing up did not stop motion")
	}
	a := anim{start: t0, dur: unfoldFor, steps: 2}
	if p, next := a.at(t0); p != 0.5 || next != t0.Add(unfoldFor/2) {
		t.Fatalf("first step %v, next %v", p, next)
	}
	if p, next := a.at(t0.Add(unfoldFor / 2)); p != 1 || !next.IsZero() {
		t.Fatalf("last step %v, next %v", p, next)
	}
}

func TestSummaryCountsWhatOthersRanSinceLastSeen(t *testing.T) {
	one, zero := 1, 0
	recs := []api.Command{
		{EndSeq: 5, By: "agent-x", Assistant: true, Exit: &zero},
		{EndSeq: 12, By: "agent-x", Assistant: true, Exit: &zero},
		{EndSeq: 13, By: "agent-x", Assistant: true, Exit: &one},
		{EndSeq: 14, By: "drawn", Exit: &zero},
		{EndSeq: 15, By: "ops@laptop", Exit: &zero},
	}
	if got, want := summary(recs, 10, "drawn"), "agent ran 2 commands, 1 failed; ops@laptop ran 1 command"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := summary(recs, 0, "drawn"); got != "" {
		t.Fatalf("a session never seen got %q", got)
	}
}

func TestRefusedReattachEndsWithoutSayingRemoved(t *testing.T) {
	err := &api.Error{Code: api.CodeForbidden, Message: "token revoked"}
	line := endLine(Result{How: HowUnreachable, Err: err, Number: 3, Name: "db"})
	if !strings.Contains(line, "refused access to #3 db: token revoked") {
		t.Fatalf("end line %q", line)
	}
}

func TestListSwitchesInPlaceAndRecordsOpen(t *testing.T) {
	f := newFixture(t)
	a := f.bridge(api.Spec{Name: "alpha"})
	a.print("ALPHA\r\n")
	b := f.bridge(api.Spec{Name: "beta"})
	b.print("BETA\r\n")
	m := newMemTerm(t, 70, 14)
	done := attach(t, f.svc, m, Options{Session: "alpha", Quiet: true})
	m.waitText("ALPHA")
	m.typeKeys("\x11C")
	m.waitText("no commands recorded yet")
	m.typeKeys("q")
	m.typeKeys("\x11l")
	m.waitScreen("beta in the list", func(s string) bool { return strings.Contains(s, "sessions") && strings.Contains(s, "beta") })
	m.typeKeys("\r")
	m.waitText("BETA")
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.Session != b.sess.ID() {
		t.Fatalf("result %+v", r)
	}
}

// At narrow widths a waiting box's note keeps its key hint whole and cuts the box's title instead.
func TestNarrowBarKeepsTheBoxKeyHint(t *testing.T) {
	for _, bar := range []BarMode{BarAlways, BarAuto} {
		v := lineView(t, 44, 10, Options{Session: "api", Bar: bar})
		v.boxes.add(&clientBox{id: "s-box", title: "deploy the release candidate to staging?", grab: api.GrabNow})
		_, scr := renderLines(t, v, time.Unix(1000, 0))
		if !strings.Contains(scr, "Ctrl-q o") || !strings.Contains(scr, "deploy") {
			t.Fatalf("bar %s: the note lost its key hint or its title:\n%s", bar, scr)
		}
	}
}

// The bar shows at the top with bar_position top, and as a pill that takes no row with pill, growing for news.
func TestBarPositions(t *testing.T) {
	now := time.Unix(1000, 0)
	var all strings.Builder
	top := lineView(t, 80, 6, Options{Session: "api", Bar: BarAlways, BarPosition: BarTop})
	_, scr := renderLines(t, top, now)
	if first, _, _ := strings.Cut(scr, "\n"); !strings.Contains(first, "#1 api") {
		t.Fatalf("the top bar is not on the first row:\n%s", scr)
	}
	all.WriteString(section("top", scr))
	pill := lineView(t, 80, 6, Options{Session: "api", Bar: BarAuto, BarPosition: BarPill})
	_, scr = renderLines(t, pill, now.Add(time.Hour))
	if pill.barRows(now) != 0 || !strings.Contains(scr, "#1 api  Ctrl-q") {
		t.Fatalf("the quiet pill:\n%s", scr)
	}
	all.WriteString(section("pill quiet", scr))
	pill.notice, pill.noticeUntil = "wisp: copied screen to clipboard", now.Add(2*time.Hour)
	_, scr = renderLines(t, pill, now.Add(time.Hour))
	if !strings.Contains(scr, "copied screen") || !strings.Contains(scr, "Ctrl-q") {
		t.Fatalf("the pill did not grow for a note:\n%s", scr)
	}
	all.WriteString(section("pill with a note", scr))
	// A pill takes no row even where the bar always shows, such as in a group's view.
	always := lineView(t, 80, 6, Options{Group: "ops", Bar: BarAlways, BarPosition: BarPill})
	if n := always.barRows(now); n != 0 {
		t.Fatalf("the pill of a group's view takes %d rows", n)
	}
	golden(t, "barpos", all.String())
}

// With the bar on top, the session's picture starts on the second row.
func TestTopBarMovesTheSessionDown(t *testing.T) {
	f := newFixture(t)
	s := f.bridge(api.Spec{Name: "api"})
	s.print("FIRST LINE\r\n")
	m := newMemTerm(t, 60, 10)
	done := attach(t, f.svc, m, Options{Session: "api", BarPosition: BarTop, Quiet: true})
	scr := m.waitText("FIRST LINE")
	if rows := strings.Split(scr, "\n"); !strings.Contains(rows[0], "#1 api") || !strings.Contains(rows[1], "FIRST LINE") {
		t.Fatalf("the bar is not above the session:\n%s", scr)
	}
	s.exit(0)
	waitResult(t, done)
}
