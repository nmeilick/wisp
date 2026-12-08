package drawn

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	lua "github.com/nmeilick/wisp/ext/lua"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// TestCardAndSearchGoldens keeps the which-key card and the search at 80 and 120 columns, through a terminal engine,
// and bounds the bytes each picture costs.
func TestCardAndSearchGoldens(t *testing.T) {
	var all strings.Builder
	now := time.Unix(1000, 0)
	for _, cols := range []int{80, 120} {
		v := lineView(t, cols, 24, Options{Session: "api", Bar: BarAlways})
		v.others = []other{
			{info: api.SessionInfo{ID: "s-b", Number: 2, Name: "build", Attention: &api.AttentionInfo{Bells: 1}},
				state: sessionstate.State{Word: "bell", Tone: sessionstate.ToneAttention, Needs: true}},
			{info: api.SessionInfo{ID: "s-w", Number: 3, Name: "web"}, state: sessionstate.State{Word: "quiet"}},
		}
		v.openMenu()
		out, card := renderLines(t, v, now)
		if !strings.Contains(card, "Session") || !strings.Contains(card, "detach") || !strings.Contains(card, "Space search") {
			t.Fatalf("%d columns: the card misses its keys:\n%s", cols, card)
		}
		// About 5.9 and 6.2 KB while every cell of the card's frame was placed with a cursor move of its own.
		if len(out) > 5000 {
			t.Fatalf("%d columns: the card cost %d bytes", cols, len(out))
		}
		all.WriteString(section(fmt.Sprintf("card %d", cols), card))
		v.startSearch("bui")
		out, search := renderLines(t, v, now)
		if len(v.pal.hits) == 0 || v.pal.hits[0].e.label != "#2 build" {
			t.Fatalf("%d columns: bui found %+v", cols, v.pal.hits)
		}
		if len(out) > 4000 {
			t.Fatalf("%d columns: a search frame cost %d bytes", cols, len(out))
		}
		all.WriteString(section(fmt.Sprintf("search bui %d", cols), search))
	}
	// Too small for the card: the strip.
	v := lineView(t, 40, 8, Options{Session: "api", Bar: BarAlways})
	v.openMenu()
	_, strip := renderLines(t, v, now)
	all.WriteString(section("strip 40x8", strip))
	golden(t, "palette", all.String())
}

// Single keys act from the card as from the strip, Space searches, and Enter on a session switches to it in place.
func TestCardKeysActAndSearchSwitches(t *testing.T) {
	f := newFixture(t)
	api1 := f.bridge(api.Spec{Name: "api"})
	api1.print("API SCREEN\r\n")
	build := f.bridge(api.Spec{Name: "build"})
	build.print("BUILD SCREEN\r\n")
	m := newMemTerm(t, 100, 24)
	done := attach(t, f.svc, m, Options{Session: "api", Stop: true})
	m.waitText("API SCREEN")
	m.typeKeys("\x11")
	m.waitText("Space search")
	m.typeKeys("b") // the bar's key, at once
	m.waitScreen("the card closed", func(s string) bool { return !strings.Contains(s, "Space search") })
	m.typeKeys("\x11 bui")
	m.waitText("#2 build")
	m.typeKeys("\r")
	m.waitText("BUILD SCREEN")
	select {
	case r := <-done:
		t.Fatalf("the view ended instead of switching in place: %+v", r)
	default:
	}
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.How != HowDetached || r.Session != build.sess.ID() {
		t.Fatalf("result %+v", r)
	}
}

// An extension's action with a palette label is found by the search and runs from it.
func TestSearchRunsAnExtensionsPaletteAction(t *testing.T) {
	f := newFixture(t)
	s := f.bridge(api.Spec{Name: "api"})
	s.print("API SCREEN\r\n")
	src := `wisp.action("hello", function()
  local l = wisp.layer{anchor = "center", cols = 12, rows = 1}
  l:draw(function(c) c:text(1, 1, "HELLO THERE", "plain") end)
end, {palette = "Say hello"})`
	m := newMemTerm(t, 100, 24)
	done := attach(t, f.svc, m, Options{Session: "api", Extensions: []Extension{{Name: "greet",
		Modules: []lua.Module{{Name: "greet", Source: src}}}}})
	m.waitText("API SCREEN")
	m.typeKeys("\x11 say")
	m.waitText("Say hello")
	m.typeKeys("\r")
	m.waitText("HELLO THERE")
	s.exit(0)
	waitResult(t, done)
}

// A menu key the card does not list right now acts as it always did, and does not start a search that would swallow
// what is typed next.
func TestUnlistedMenuKeysKeepActing(t *testing.T) {
	f := newFixture(t)
	s := f.bridge(api.Spec{Name: "api"})
	s.print("API SCREEN\r\n")
	m := newMemTerm(t, 100, 24)
	done := attach(t, f.svc, m, Options{Session: "api"})
	m.waitText("API SCREEN")
	m.typeKeys("\x11w") // already in control: the card lists r, not w
	m.waitText("already in control")
	m.typeKeys("make\r")
	s.waitTyped("make\r")
	s.exit(0)
	waitResult(t, done)
}

// Copy mode and the open menu turn mouse reports on, so the wheel and clicks reach them.
func TestCopyModeAndMenuTakeTheMouse(t *testing.T) {
	v := lineView(t, 80, 24, Options{Session: "api"})
	v.syncModes()
	v.copy.on = true
	if out := string(v.syncModes()); !strings.Contains(out, mouseOn) {
		t.Fatalf("copy mode left the mouse off: %q", out)
	}
	v.copy.on = false
	v.syncModes()
	v.openMenu()
	if out := string(v.syncModes()); !strings.Contains(out, mouseOn) {
		t.Fatalf("the menu left the mouse off: %q", out)
	}
}
