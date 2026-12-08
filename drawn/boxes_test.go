package drawn

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	lua "github.com/nmeilick/wisp/ext/lua"
)

func overInfo(t *testing.T, b *bridge) *api.Box {
	t.Helper()
	in, err := b.sess.Status(ctxT(t))
	if err != nil || in.Over == nil {
		return nil
	}
	return in.Over.Under
}

func TestBoxTakesTheKeysOverAFrozenBackdropAndGoesAside(t *testing.T) {
	f := newFixture(t)
	under := f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	under.print("UNDER-1\r\n")
	m := newMemTerm(t, 40, 12)
	done := attach(t, f.svc, m, Options{Session: "u", NoBar: true, Quiet: true})
	m.waitText("UNDER-1")

	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "deploy?", Grab: api.GrabNow}, Cols: 20, Rows: 3})
	box.print("BOX")
	m.waitText("deploy?")
	m.waitText("BOX")
	waitFor(t, "the box shown and held", func() bool { o := overInfo(t, box); return o != nil && o.Shown && o.Held })
	under.print("UNDER-2\r\n")
	time.Sleep(50 * time.Millisecond)
	if s := m.screen(); strings.Contains(s, "UNDER-2") {
		t.Fatalf("the frozen backdrop changed:\n%s", s)
	}
	m.typeKeys("y")
	box.waitTyped("y")

	m.typeKeys("\x11") // the detach key sets the box aside
	m.waitScreen("the box gone aside", func(s string) bool { return !strings.Contains(s, "BOX") })
	m.waitText("UNDER-2")
	m.waitText("deploy? waits · Ctrl-q o opens it")
	// Keys go to the session underneath only after they paused.
	time.Sleep(settlePause + 100*time.Millisecond)
	m.typeKeys("u")
	under.waitTyped("u")
	if strings.Contains(box.typedNow(), "u") {
		t.Fatal("a key after setting the box aside reached it")
	}

	// A box that ends while set aside leaves a receipt, which the detach key dismisses.
	box.exit(0)
	m.waitText("deploy? closed · keys go to u")
	m.typeKeys("\x11")
	m.waitScreen("the receipt gone", func(s string) bool { return !strings.Contains(s, "deploy?") })
	m.typeKeys("\x11d")
	if r := waitResult(t, done); r.How != HowDetached {
		t.Fatalf("result %+v", r)
	}
}

func TestKeepBoxOnEscSendsEscToTheBox(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	m := newMemTerm(t, 40, 12)
	ctx, cancel := context.WithCancel(ctxT(t))
	ended := make(chan struct{})
	go func() {
		_, _ = Attach(ctx, f.svc, m, Options{Session: "u", NoBar: true, Quiet: true, KeepBoxOnEsc: true})
		close(ended)
	}()
	defer func() { cancel(); <-ended }()
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "vim", Grab: api.GrabNow}, Cols: 20, Rows: 3})
	box.print("BOX")
	waitFor(t, "the box shown and held", func() bool { o := overInfo(t, box); return o != nil && o.Shown && o.Held })
	m.typeKeys("i")
	box.waitTyped("i")
	m.typeKeys("\x1b")
	box.waitTyped("i\x1b")
	if s := m.screen(); !strings.Contains(s, "BOX") || !strings.Contains(s, "Ctrl-q later") {
		t.Fatalf("Esc set the box aside, or the frame still offers Esc:\n%s", s)
	}
	m.typeKeys("\x11") // the detach key still sets the box aside
	m.waitScreen("the box gone aside", func(s string) bool { return !strings.Contains(s, "BOX") })
}

func TestABoxFrameNamesEveryKeyThatSetsItAside(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	m := newMemTerm(t, 40, 12)
	src := `wisp.box_frame(function(c, box) c:text(1, 1, "KEYS " .. table.concat(box.aside_keys or {}, ",")) end)`
	done := attach(t, f.svc, m, Options{Session: "u", NoBar: true, Quiet: true, NoMenu: true,
		Extensions: []Extension{{Name: "frames", Modules: []lua.Module{{Name: "frames", Source: src}}}}})
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "ask", Grab: api.GrabNow}, Cols: 20, Rows: 3})
	box.print("BOX")
	waitFor(t, "the box held", func() bool { o := overInfo(t, box); return o != nil && o.Held })
	m.waitText("KEYS Esc,Ctrl-q")
	m.close()
	waitResult(t, done)
}

func TestBoxWithGrabPauseHoldsKeysUntilShownAndSettled(t *testing.T) {
	f := newFixture(t)
	under := f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	m := newMemTerm(t, 40, 12)
	done := attach(t, f.svc, m, Options{Session: "u", NoBar: true, Quiet: true, NoMenu: true})
	waitFor(t, "raw mode", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.raw
	})

	m.typeKeys("a")
	under.waitTyped("a")
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "ask"}, Cols: 20, Rows: 3})
	box.print("QUESTION")
	m.waitText("ask waits · opens when") // it waits for a pause in typing
	m.typeKeys("b")
	under.waitTyped("b")
	m.waitText("QUESTION")
	// Shown on the screen, but keys have not paused since: they go nowhere.
	m.typeKeys("z")
	waitFor(t, "the box shown", func() bool { o := overInfo(t, box); return o != nil && o.Shown })
	waitFor(t, "the box held", func() bool { o := overInfo(t, box); return o != nil && o.Held })
	m.typeKeys("k")
	box.waitTyped("k")
	if strings.Contains(box.typedNow(), "z") || strings.Contains(under.typedNow(), "z") {
		t.Fatalf("a key typed during the hand-over reached a session: box %q, under %q", box.typedNow(), under.typedNow())
	}
	m.close()
	if r := waitResult(t, done); r.How != HowDetached {
		t.Fatalf("result %+v", r)
	}
}

func TestExtensionsHearOfBoxes(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Group: "dev", Member: "web"})
	src := `
local seen = 0
local band = wisp.band{edge = "top", size = 1}
band:draw(function(c) c:text(1, 1, "BOXES " .. #wisp.boxes() .. " EVENTS " .. seen) end)
wisp.on("box", function() seen = seen + 1 end)
`
	m := newMemTerm(t, 40, 10)
	done := attach(t, f.svc, m, Options{Group: "dev", Quiet: true, NoMenu: true,
		Extensions: []Extension{{Name: "bar", Modules: []lua.Module{{Name: "bar", Source: src}}}}})
	m.waitText("BOXES 0 EVENTS 0")
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "dev/web", Grab: api.GrabNever}})
	m.waitText("BOXES 1 EVENTS 1")
	box.exit(0)
	m.waitText("BOXES 0 EVENTS 2")
	m.close()
	waitResult(t, done)
}

func TestAGroupViewRunsTheGroupsDeclaredExtensions(t *testing.T) {
	f := newFixture(t)
	src := `wisp.band{edge = "top", size = 1}:draw(function(c) c:text(1, 1, "DECLARED BAR") end)`
	if _, err := f.svc.PutGroup(ctxT(t), "dev", api.GroupSpec{Extensions: []api.Extension{{Name: "bar", Source: src}}}); err != nil {
		t.Fatal(err)
	}
	f.bridge(api.Spec{Group: "dev", Member: "web"})
	m := newMemTerm(t, 40, 10)
	done := attach(t, f.svc, m, Options{Group: "dev", Quiet: true, NoMenu: true})
	m.waitText("DECLARED BAR")
	m.close()
	waitResult(t, done)
}

func TestReceiptsTellThatABoxClosed(t *testing.T) {
	now := time.Now()
	var b boxSet
	b.lastKey = now.Add(-time.Hour)
	open := func(id api.ID) *clientBox {
		x := &clientBox{id: id, title: string(id), grab: api.GrabPause, rect: compose.Rect{Cols: 5, Rows: 3}}
		b.add(x)
		b.tick(now)
		p, _ := b.ask()
		b.asked(p, now)
		b.report(p.Y+1, p.X+1, now)
		now = now.Add(settlePause)
		b.tick(now)
		if x.phase != phaseKeys {
			t.Fatalf("%s is %s, not keys", id, x.phase)
		}
		return x
	}
	open("typed")
	if b.route(now) != routeBox {
		t.Fatal("the key did not go to the box")
	}
	b.remove("typed", now)
	if r := b.receipt; r == nil || r.byKey || !r.until.Equal(now.Add(receiptFor)) {
		t.Fatalf("receipt of a box that got a key: %+v", r)
	}
	now = now.Add(receiptFor)
	b.tick(now)
	if b.receipt != nil {
		t.Fatal("the receipt stayed past its time")
	}
	now = now.Add(time.Hour)
	b.lastKey = now.Add(-time.Hour)
	open("untyped")
	b.remove("untyped", now)
	if r := b.receipt; r == nil || !r.byKey {
		t.Fatalf("receipt of a box that got no key: %+v", r)
	}
	now = now.Add(time.Hour)
	if b.route(now) != routeUnder || b.receipt != nil {
		t.Fatal("the first key after the pause did not take the receipt away and go on")
	}
}
