// Package anim builds finite animations for native Wisp extensions.
// A Clip describes what changes. The view supplies the clock through ext.View.Animate.
package anim

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Ease maps progress from 0 to 1. Spring and Elastic may overshoot.
type Ease func(float64) float64

// Linear moves at a constant speed.
func Linear(t float64) float64 { return t }

// Smooth starts and ends at rest.
func Smooth(t float64) float64 { return t * t * (3 - 2*t) }

// OutCubic starts fast and slows to a stop.
func OutCubic(t float64) float64 { return 1 - (1-t)*(1-t)*(1-t) }

// Spring is a damped spring with a small overshoot.
func Spring(t float64) float64 { return 1 - math.Exp(-7*t)*(math.Cos(10*t)+0.7*math.Sin(10*t))*(1-t*t) }

// Elastic bounces around the destination before settling.
func Elastic(t float64) float64 { return 1 - math.Cos(6*math.Pi*t)*math.Pow(1-t, 4) }

// Cells interpolates a coordinate or size, rounding to the nearest terminal cell.
func Cells(from, to int, p float64) int {
	return int(math.Round(float64(from) + (float64(to)-float64(from))*p))
}

// Color interpolates two 0xRRGGBB colors and returns a "#rrggbb" foreground tone.
// Prefix the result with "bg:" for a background. Overshoot stops at the endpoint colors.
func Color(from, to uint32, p float64) string {
	p = min(max(p, 0), 1)
	channel := func(shift uint) int {
		return Cells(int(from>>shift&255), int(to>>shift&255), p)
	}
	return fmt.Sprintf("#%02x%02x%02x", channel(16), channel(8), channel(0))
}

// MaxTracks bounds the callbacks in one clip, including nested sequences and parallel groups.
const MaxTracks = 256

// A Clip is a reusable description of an animation. Its zero value cancels a surface's animation.
type Clip struct {
	duration time.Duration
	tracks   []track
	err      error
}

type track struct {
	start, end time.Duration
	ease       Ease
	apply      func(float64)
}

// Tween runs apply with eased progress over d. A nil easing function means linear.
// Even when frames are skipped the final call receives exactly 1. Zero duration only runs the final call.
func Tween(d time.Duration, ease Ease, apply func(float64)) Clip {
	if d < 0 || apply == nil {
		return Clip{err: errors.New("anim: a tween needs a nonnegative duration and a callback")}
	}
	return Clip{duration: d, tracks: []track{{end: d, ease: ease, apply: apply}}}
}

// Hold waits for d without requesting intermediate frames.
func Hold(d time.Duration) Clip {
	if d < 0 {
		return Clip{err: errors.New("anim: negative hold duration")}
	}
	return Clip{duration: d}
}

// Sequence plays clips one after another.
func Sequence(clips ...Clip) Clip { return combine(clips, false) }

// Parallel starts the clips together and ends with the longest.
// Callbacks due in the same frame run in declaration order.
func Parallel(clips ...Clip) Clip { return combine(clips, true) }

func combine(clips []Clip, parallel bool) Clip {
	var c Clip
	for _, part := range clips {
		if part.err != nil {
			return part
		}
		if len(c.tracks)+len(part.tracks) > MaxTracks {
			return Clip{err: fmt.Errorf("anim: more than %d tracks", MaxTracks)}
		}
		var offset time.Duration
		if !parallel {
			offset = c.duration
			if part.duration > math.MaxInt64-offset {
				return Clip{err: errors.New("anim: duration overflow")}
			}
		}
		c.duration = max(c.duration, offset+part.duration)
		for _, t := range part.tracks {
			t.start += offset
			t.end += offset
			c.tracks = append(c.tracks, t)
		}
	}
	return c
}

// Duration is the clip's total playing time.
func (c Clip) Duration() time.Duration { return c.duration }

// Player samples a clip on the view's clock. Each playback has independent progress.
type Player struct {
	clip    Clip
	last    time.Duration
	stopped bool
}

// Start validates the clip and returns a player. An empty clip returns a nil player.
func (c Clip) Start() (*Player, error) {
	if len(c.tracks) == 0 {
		return nil, c.err
	}
	return &Player{clip: c, last: -1}, nil
}

// Stop cancels all remaining callbacks, even when called from a callback.
func (p *Player) Stop() { p.stopped = true }

// Advance samples only the newest frame and returns the delay until another sample
// is due, or zero when finished. An interval of zero requests the final state immediately.
// Call it serially with nondecreasing elapsed times.
func (p *Player) Advance(elapsed, interval time.Duration) time.Duration {
	if p.stopped {
		return 0
	}
	if interval <= 0 {
		elapsed = p.clip.duration
	}
	elapsed = min(max(0, elapsed), p.clip.duration)
	next := p.clip.duration - elapsed
	for _, t := range p.clip.tracks {
		if p.stopped {
			return 0
		}
		switch {
		case t.end <= p.last:
			continue
		case elapsed < t.start:
			next = min(next, t.start-elapsed)
		case elapsed >= t.end:
			t.apply(1)
		default:
			progress := float64(elapsed-t.start) / float64(t.end-t.start)
			if t.ease != nil && progress > 0 {
				progress = t.ease(progress)
				if p.stopped {
					return 0
				}
			}
			t.apply(progress)
			next = min(next, interval, t.end-elapsed)
		}
	}
	p.last = elapsed
	if p.stopped {
		return 0
	}
	return next
}
