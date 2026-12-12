package drawn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext"
	"github.com/nmeilick/wisp/ext/lua"
)

func TestNativeOverlayFollowsTheSessionWithoutResizingIt(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 60, Rows: 12})
	b.print("ready")
	m := newMemTerm(t, 60, 12)
	ready := make(chan ext.View, 1)
	var height atomic.Int32
	var closed int
	start := func(ctx context.Context, ui ext.View) (ext.Callbacks, error) {
		if _, ok := ui.(interface{ PassKey(string) error }); ok {
			return ext.Callbacks{}, errors.New("native view exposes key injection")
		}
		ready <- ui
		open := false
		var state ext.State
		return ext.Callbacks{
			Update: func(s ext.State) {
				state = s
				h := int(height.Load())
				spec := ext.LayerSpec{Anchor: "bottom", Rows: ext.Extent{N: h}}
				var err error
				switch {
				case h == 0 || s.AltScreen:
					if open {
						err = ui.Close(1)
						open = false
					}
				case open:
					err = ui.MoveLayer(1, spec)
				default:
					err = ui.OpenLayer(1, spec)
					open = err == nil
				}
				if err != nil {
					t.Error(err)
				}
			},
			Draw: func(id int, c ext.Canvas) {
				if id != 1 || state.Session != b.sess.ID() || !state.Writer {
					t.Errorf("unexpected surface %d or state %+v", id, state)
				}
				w, h := c.Size()
				c.Text(1, 1, fmt.Sprintf("hint %dx%d cursor %d", w, h, state.Cursor.Col), "accent", 0)
			},
			Close: func() {
				closed++
				if ctx.Err() == nil {
					t.Error("closed before context cancellation")
				}
			},
		}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true,
		Extensions: []Extension{{Name: "hint", Native: start}}})
	m.waitText("ready")
	ui := <-ready
	height.Store(2)
	ui.Redraw()
	m.waitText("hint 60x2 cursor 6")
	m.typeKeys("a\x1b[D\x1b[200~hello\x1b[201~")
	b.waitTyped("a\x1b[Dhello")
	height.Store(6)
	ui.Redraw()
	b.print("\x1b[2D")
	m.waitText("hint 60x6 cursor 4")
	b.print("\x1b[?1049heditor")
	m.waitScreen("editor without hint", func(s string) bool { return strings.Contains(s, "editor") && !strings.Contains(s, "hint") })
	b.print("\x1b[?1049l")
	m.waitText("hint 60x6")
	height.Store(0)
	ui.Redraw()
	m.waitScreen("hint dismissed", func(s string) bool { return strings.Contains(s, "ready") && !strings.Contains(s, "hint") })
	if sizes := sizesOf(b); len(sizes) != 0 {
		t.Errorf("overlay resized session: %v", sizes)
	}
	m.resize(40, 10)
	height.Store(1)
	ui.Redraw()
	m.waitText("hint 40x1")
	m.typeKeys("\x11d")
	waitResult(t, done)
	if closed != 1 {
		t.Errorf("closed %d times", closed)
	}
}

func TestNativeLayerKeepsTypingAndPasteOutOfTheSession(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 60, Rows: 12})
	b.print("ready")
	m := newMemTerm(t, 60, 12)
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		var draft string
		open := func() {
			draft = ""
			if err := ui.OpenLayer(1, ext.LayerSpec{Anchor: "top", Modal: true, Rows: ext.Extent{N: 2}}); err != nil {
				t.Error(err)
			}
		}
		return ext.Callbacks{
			Bindings: map[string]func(){"F7": open},
			Key: func(k string, id int) {
				if k == "Enter" {
					if err := ui.Close(id); err != nil {
						t.Error(err)
					}
					return
				}
				draft += k
			},
			Paste: func(text string, id int) { draft += text },
			Draw:  func(id int, c ext.Canvas) { c.Text(1, 1, "draft "+draft, "plain", 0) },
			LayerClosed: func(id int) {
				if id != 1 {
					t.Errorf("closed layer %d", id)
				}
				if err := ui.OpenBand(id, ext.BandSpec{Edge: "bottom", Size: 1}); err != nil {
					t.Error(err)
				}
				draft = "cancelled"
			},
		}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true, Extensions: []Extension{{Name: "draft", Native: start}}})
	m.waitText("ready")
	m.typeKeys("a\x1b[18~")
	m.waitText("draft")
	m.typeKeys("x\x1b[200~private\x1b[201~")
	m.waitText("draft xprivate")
	for i, key := range []string{"\r", "\x11"} {
		if i == 1 {
			m.typeKeys("\x1b[18~")
			m.waitText("draft")
		}
		// The close key, trailing text and paste arrive in the same terminal read.
		queries := strings.Count(m.output(), "\x1b[6n")
		m.typeKeys(key + "tail\x1b[200~private\x1b[201~")
		waitFor(t, "focus confirmation", func() bool { return strings.Count(m.output(), "\x1b[6n") > queries })
		m.typeKeys("z")
		b.waitTyped(strings.Repeat("z", i+1))
	}
	m.waitText("draft cancelled")
	m.typeKeys("\x11d")
	waitResult(t, done)
	if got := b.typedNow(); got != "azz" {
		t.Errorf("session received %q", got)
	}
}

func TestNativeAndLuaDrawTogether(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell"})
	b.print("program")
	m := newMemTerm(t, 100, 24)
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		label := "Go band"
		return ext.Callbacks{
			Draw:      func(id int, c ext.Canvas) { c.Text(1, 1, label, "accent", 7) },
			Click:     func(id, span, row, col int) { label = fmt.Sprintf("clicked %d %d %d %d", id, span, row, col) },
			Palette:   []ext.PaletteAction{{ID: "greet", Label: "Greet visitor"}},
			RunAction: func(id, arg string) bool { label = "action " + id; return true },
		}, ui.OpenBand(1, ext.BandSpec{Edge: "top", Size: 1})
	}
	src := "wisp.band{edge='bottom',size=1}:draw(function(c) c:text(1,1,'Lua band','plain') end)"
	done := attach(t, f.svc, m, Options{Session: "shell", Quiet: true, NoBar: true, Extensions: []Extension{
		{Name: "native", Native: start}, {Name: "script", Modules: []lua.Module{{Name: "script", Source: src}}},
	}})
	m.waitText("Lua band")
	m.waitText("Go band")
	m.waitText("program")
	m.typeKeys("\x1b[<0;2;1M")
	m.waitText("clicked 1 7 1 2")
	m.typeKeys("\x11 greet")
	m.waitText("Greet visitor")
	m.typeKeys("\r")
	m.waitText("action greet")
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestNativeRegistrationAndStartupFailure(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "shell"})
	m := newMemTerm(t, 60, 12)
	closed := 0
	var started int
	first := func(ctx context.Context, ui ext.View) (ext.Callbacks, error) {
		started++
		return ext.Callbacks{Close: func() {
			if ctx.Err() == nil {
				t.Error("live context")
			}
			closed++
		}}, nil
	}
	for _, e := range []Extension{
		{Name: "!", Native: first},
		{Name: "both", Native: first, Modules: []lua.Module{{Name: "script"}}},
	} {
		if _, err := Attach(ctxT(t), f.svc, m, Options{Session: "shell", Extensions: []Extension{e}}); err == nil {
			t.Errorf("accepted %q", e.Name)
		}
	}
	fail := errors.New("start failed")
	_, err := Attach(ctxT(t), f.svc, m, Options{Session: "shell", Extensions: []Extension{
		{Name: "one", Native: first}, {Name: "two", Native: func(context.Context, ext.View) (ext.Callbacks, error) { return ext.Callbacks{}, fail }},
	}})
	if !errors.Is(err, fail) || started != 1 || closed != 1 {
		t.Fatalf("started %d, closed %d: %v", started, closed, err)
	}
}

func TestNativeWindowBindings(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 60, Rows: 12})
	b.print("ready")
	m := newMemTerm(t, 60, 12)
	var got string
	start := func(context.Context, ext.View) (ext.Callbacks, error) {
		return ext.Callbacks{Bindings: map[string]func(){
			"Ctrl-c":     func() { got += "c" },
			"M-pgup":     func() { got += "u" },
			"M-pagedown": func() { got += "d" },
		}}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "shell", Quiet: true, NoBar: true, Extensions: []Extension{{Name: "keys", Native: start}}})
	m.waitText("ready")
	m.typeKeys("\x03\x1b[5;3~\x1b[6;3~\x1b[5;2~\x1b[6;2~\x1b[Cz")
	b.waitTyped("z")
	m.typeKeys("\x11d")
	waitResult(t, done)
	if got != "cud" || b.typedNow() != "\x1b[5;2~\x1b[6;2~\x1b[Cz" {
		t.Errorf("bindings %q, session received %q", got, b.typedNow())
	}
}

func TestNativeFirstUpdateOnMemberSwitch(t *testing.T) {
	f := newFixture(t)
	editor, _ := groupOf(t, f)
	editor.print("\x1b[?1049hEDITOR")
	waitFor(t, "alternate screen", func() bool {
		s, err := editor.sess.Status(ctxT(t))
		return err == nil && s.Terminal != nil && s.Terminal.AltScreen
	})
	m := newMemTerm(t, 60, 10)
	seen := false
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		return ext.Callbacks{
			Bindings: map[string]func(){
				"F2": func() {
					if err := ui.Focus("logs", 0); err != nil {
						t.Error(err)
					}
				},
			},
			Update: func(s ext.State) {
				if s.Member == "logs" && !seen {
					seen = true
					if s.Session != editor.sess.ID() || !s.AltScreen || s.Cursor.Row == 0 {
						t.Errorf("first editor update %+v", s)
					}
				}
			},
		}, nil
	}
	done := attach(t, f.svc, m, Options{Group: "ops", Front: "shell", Quiet: true, NoBar: true, Extensions: []Extension{{Name: "switch", Native: start}}})
	m.waitText("SHELL LINE")
	m.typeKeys("\x1bOQ")
	m.waitText("EDITOR")
	m.typeKeys("\x11d")
	waitResult(t, done)
	if !seen {
		t.Error("no update for editor")
	}
}

func TestNativeBoxFrameCanUseTheDefault(t *testing.T) {
	f := newFixture(t)
	f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	m := newMemTerm(t, 40, 12)
	var declined bool
	start := func(context.Context, ext.View) (ext.Callbacks, error) {
		return ext.Callbacks{DrawBoxFrame: func(_ ext.Canvas, box ext.BoxInfo) bool {
			declined = box.Title == "vim"
			return false
		}}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "u", NoBar: true, Quiet: true, KeepBoxOnEsc: true, Extensions: []Extension{{Name: "frame", Native: start}}})
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "vim", Grab: api.GrabNow}, Cols: 20, Rows: 3})
	box.print("BOX")
	waitFor(t, "the box held", func() bool { o := overInfo(t, box); return o != nil && o.Held })
	m.typeKeys("x")
	box.waitTyped("x")
	screen := m.screen()
	m.close()
	waitResult(t, done)
	if !declined || !strings.Contains(screen, "Ctrl-q later") {
		t.Fatalf("default frame missing after custom frame declined: %s", screen)
	}
}

func TestNativeSurfaceIDsAndStacking(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 60, Rows: 12})
	b.print("ready")
	m := newMemTerm(t, 60, 12)
	var dismissed []int
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		for _, err := range []error{
			ui.OpenLayer(0, ext.LayerSpec{}),
			ui.OpenLayer(1, ext.LayerSpec{Anchor: "outside"}),
			ui.OpenLayer(1, ext.LayerSpec{Cols: ext.Extent{N: 101, Percent: true}}),
			ui.OpenBand(1, ext.BandSpec{Edge: "left", Size: -1}),
			ui.Place("", ext.Placement{LastRows: -1}),
		} {
			if err == nil {
				return ext.Callbacks{}, errors.New("invalid surface accepted")
			}
		}
		for id := 1; id <= 64; id++ {
			if err := ui.OpenLayer(id, ext.LayerSpec{}); err != nil {
				return ext.Callbacks{}, err
			}
		}
		if ui.OpenLayer(65, ext.LayerSpec{}) == nil {
			return ext.Callbacks{}, errors.New("65th surface accepted")
		}
		for id := 1; id <= 64; id++ {
			if err := ui.Close(id); err != nil {
				return ext.Callbacks{}, err
			}
		}
		for id := 1; id <= 2; id++ {
			if err := ui.OpenLayer(id, ext.LayerSpec{Modal: true, Z: 1001 - id}); err != nil {
				return ext.Callbacks{}, err
			}
			if ui.OpenBand(id, ext.BandSpec{Edge: "bottom", Size: 1}) == nil {
				return ext.Callbacks{}, errors.New("duplicate surface ID accepted")
			}
			if err := ui.MoveLayer(id, ext.LayerSpec{Rows: ext.Extent{N: 1}}); err != nil {
				return ext.Callbacks{}, err
			}
		}
		return ext.Callbacks{
			Draw:        func(id int, c ext.Canvas) { c.Text(1, 1, fmt.Sprintf("modal %d", id), "plain", 0) },
			LayerClosed: func(id int) { dismissed = append(dismissed, id) },
		}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true, Extensions: []Extension{{Name: "stack", Native: start}}})
	m.waitText("modal 2")
	m.typeKeys("\x11\x11")
	m.waitText("ready")
	m.close()
	waitResult(t, done)
	if len(dismissed) != 2 || dismissed[0] != 2 || dismissed[1] != 1 {
		t.Errorf("dismissed %v", dismissed)
	}
}
