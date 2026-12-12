package drawn

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/ext"
	animation "github.com/nmeilick/wisp/ext/anim"
)

func TestNativeAnimationKeepsTheShellLive(t *testing.T) {
	for _, mode := range []string{"auto", "off"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			b := f.bridge(api.Spec{Name: "shell", Cols: 64, Rows: 10})
			b.print("ready")
			m := newMemTerm(t, 64, 10)
			var samples []float64
			start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
				spec := ext.LayerSpec{Anchor: "bottom-right", Cols: ext.Extent{N: 10}, Rows: ext.Extent{N: 2}}
				if err := ui.OpenLayer(1, spec); err != nil {
					return ext.Callbacks{}, err
				}
				duration := 300 * time.Millisecond
				if mode == "off" {
					duration = time.Hour
				}
				color := "accent"
				clip := animation.Parallel(
					animation.Tween(duration, animation.Smooth, func(p float64) {
						samples = append(samples, p)
						spec.Cols.N = animation.Cells(10, 30, p)
						if err := ui.MoveLayer(1, spec); err != nil {
							t.Error(err)
						}
						color = animation.Color(0x1b2c3d, 0x243546, p)
					}),
					animation.Tween(duration/2, nil, func(p float64) {
						if err := ui.SetOpacity(1, p); err != nil {
							t.Error(err)
						}
					}),
				)
				return ext.Callbacks{Draw: func(_ int, c ext.Canvas) {
					w, _ := c.Size()
					c.Text(1, 1, fmt.Sprintf("width %d", w), color+"+bg:#56789a", 0)
				}}, ui.Animate(1, clip)
			}
			done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true, Colors: "truecolor", Getenv: shotEnv, Motion: mode,
				Extensions: []Extension{{Name: "overlay", Native: start}}})
			m.waitText("ready")
			m.typeKeys("x\x1b[D")
			b.waitTyped("x\x1b[D")
			screen := m.waitText("width 30")
			if !strings.HasPrefix(strings.Split(screen, "\n")[8], strings.Repeat(" ", 34)+"width 30") {
				t.Error(screen)
			}
			m.typeKeys("\x11d")
			waitResult(t, done)
			out := m.output()
			if !strings.Contains(out, "38;2;36;53;70") || !strings.Contains(out, "48;2;86;120;154") {
				t.Error("missing foreground or background")
			}
			if len(sizesOf(b)) > 0 || b.typedNow() != "x\x1b[D" {
				t.Error("animation changed session size or consumed a key")
			}
			if mode == "off" && len(samples) != 1 || mode == "auto" && (len(samples) < 3 || samples[0] != 0) || samples[len(samples)-1] != 1 {
				t.Errorf("progress %v", samples)
			}
		})
	}
}

func TestNativeAnimationReplacementAndClose(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 40, Rows: 10})
	b.print("ready")
	m := newMemTerm(t, 40, 10)
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		check := func(err error) {
			if err != nil {
				t.Error(err)
			}
		}
		bad := animation.Tween(time.Second, nil, func(float64) { t.Error("cancelled callback ran") })
		check(ui.OpenLayer(1, ext.LayerSpec{Anchor: "bottom", Rows: ext.Extent{N: 1}}))
		check(ui.OpenBand(2, ext.BandSpec{Edge: "top", Size: 1}))
		if ui.Animate(3, bad) == nil || ui.SetOpacity(2, .5) == nil {
			t.Error("invalid animation target accepted")
		}
		check(ui.Animate(2, bad))
		check(ui.Animate(2, animation.Clip{}))
		check(ui.Animate(1, bad))
		text := "start"
		replace := animation.Tween(0, nil, func(float64) {
			check(ui.Animate(1, animation.Sequence(animation.Tween(0, nil, func(float64) {
				check(ui.Close(1))
				check(ui.OpenLayer(1, ext.LayerSpec{Anchor: "bottom", Rows: ext.Extent{N: 1}}))
				text = "reused"
			}), bad)))
		})
		check(ui.Animate(1, animation.Sequence(replace, bad)))
		return ext.Callbacks{Draw: func(id int, c ext.Canvas) {
			if id == 1 {
				c.Text(1, 1, text, "accent", 0)
			}
		}}, nil
	}
	done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true,
		Extensions: []Extension{{Name: "replace", Native: start}}})
	m.waitText("reused")
	m.typeKeys("\x11d")
	waitResult(t, done)
}

func TestNativeAnimationKeepsLastSampleAndRoutesVisibleClicks(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "shell", Cols: 40, Rows: 10})
	b.print("ready")
	m := newMemTerm(t, 40, 10)
	clicks := 0
	start := func(_ context.Context, ui ext.View) (ext.Callbacks, error) {
		if err := ui.OpenLayer(1, ext.LayerSpec{Anchor: "top", Rows: ext.Extent{N: 1}}); err != nil {
			return ext.Callbacks{}, err
		}
		label := "starting"
		clip := animation.Tween(time.Second, nil, func(p float64) {
			if p > 0 {
				label = "stopped"
				if err := ui.Animate(1, animation.Clip{}); err != nil {
					t.Error(err)
				}
			}
		})
		return ext.Callbacks{
			Draw: func(id int, c ext.Canvas) { c.Text(1, 1, label, "accent", 1) },
			Click: func(id, span, row, col int) {
				clicks++
				if err := ui.SetOpacity(id, 0); err != nil {
					t.Error(err)
				}
			},
		}, ui.Animate(1, clip)
	}
	done := attach(t, f.svc, m, Options{Session: "shell", NoBar: true, Quiet: true,
		Extensions: []Extension{{Name: "stop", Native: start}}})
	m.waitText("stopped")
	m.typeKeys("\x1b[<0;2;1M\x1b[<0;2;1M")
	m.waitText("ready")
	m.typeKeys("\x11d")
	waitResult(t, done)
	if clicks != 2 {
		t.Errorf("the visible layer got %d of 2 clicks", clicks)
	}
}
