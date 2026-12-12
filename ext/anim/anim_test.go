package anim_test

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/nmeilick/wisp/ext/anim"
)

func TestTimelineSkipsMissedFramesAndFinishesEachTrackOnce(t *testing.T) {
	var a, b, c []float64
	clip := anim.Sequence(
		anim.Hold(100*time.Millisecond),
		anim.Parallel(
			anim.Tween(time.Second, anim.Smooth, func(p float64) { a = append(a, p) }),
			anim.Tween(200*time.Millisecond, nil, func(p float64) { b = append(b, p) }),
		),
		anim.Tween(0, nil, func(p float64) { c = append(c, p) }),
	)
	if d := clip.Duration(); d != 1100*time.Millisecond {
		t.Fatal(d)
	}
	player, err := clip.Start()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ now, next time.Duration }{{0, 100}, {100, 30}, {600, 30}, {1500, 0}, {1800, 0}} {
		if got := player.Advance(tt.now*time.Millisecond, 30*time.Millisecond); got != tt.next*time.Millisecond {
			t.Fatalf("at %dms: next %v", tt.now, got)
		}
	}
	if !slices.Equal(a, []float64{0, .5, 1}) || !slices.Equal(b, []float64{0, 1}) || !slices.Equal(c, []float64{1}) {
		t.Fatalf("samples %v %v %v", a, b, c)
	}
}

func TestStopAndReplay(t *testing.T) {
	var player *anim.Player
	var order string
	clip := anim.Sequence(
		anim.Tween(time.Second, anim.Elastic, func(p float64) {
			if p != 1 {
				t.Error(p)
			}
			order += "a"
			if order == "a" {
				player.Stop()
			}
		}),
		anim.Tween(time.Second, anim.Spring, func(p float64) { order += "b" }),
	)
	for range 2 {
		var err error
		player, err = clip.Start()
		if err != nil {
			t.Fatal(err)
		}
		if next := player.Advance(0, 0); next != 0 {
			t.Fatal(next)
		}
	}
	if order != "aab" {
		t.Fatal(order)
	}
}

func TestAnimationLimits(t *testing.T) {
	single := anim.Tween(1, nil, func(float64) {})
	many := slices.Repeat([]anim.Clip{single}, anim.MaxTracks)
	if _, err := anim.Sequence(many...).Start(); err != nil {
		t.Fatal(err)
	}
	for _, clip := range []anim.Clip{
		anim.Tween(1, nil, nil), anim.Sequence(single, anim.Hold(-1)),
		anim.Sequence(anim.Hold(math.MaxInt64), single),
		anim.Parallel(anim.Sequence(many...), single),
	} {
		if _, err := clip.Start(); err == nil {
			t.Error("accepted invalid clip")
		}
	}
}

func TestAnimationInterpolation(t *testing.T) {
	for _, ease := range []anim.Ease{anim.Smooth, anim.OutCubic, anim.Linear, anim.Spring, anim.Elastic} {
		if ease(0) != 0 || ease(1) != 1 {
			t.Fatalf("endpoints %v, %v", ease(0), ease(1))
		}
	}
	if anim.Spring(.3) <= 1 || anim.Elastic(.15) <= 1 {
		t.Error("missing overshoot")
	}
	if anim.Cells(9, 4, .5) != 7 || anim.Color(0x001020, 0xff2040, .5) != "#801830" || anim.Color(0, 0x123456, 1.2) != "#123456" {
		t.Error("bad interpolation")
	}
}

func TestAnimationStopDuringEasing(t *testing.T) {
	var player *anim.Player
	var samples []float64
	clip := anim.Tween(time.Second, func(p float64) float64 {
		player.Stop()
		return p
	}, func(p float64) { samples = append(samples, p) })
	var err error
	player, err = clip.Start()
	if err != nil {
		t.Fatal(err)
	}
	player.Advance(0, time.Millisecond)
	player.Advance(time.Second/2, time.Millisecond)
	if !slices.Equal(samples, []float64{0}) {
		t.Errorf("called after cancellation: %v", samples)
	}
}
