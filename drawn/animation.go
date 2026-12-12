package drawn

import (
	"fmt"
	"math"
	"time"

	animation "github.com/nmeilick/wisp/ext/anim"
)

// A playback belongs to one open surface, never to its reusable ID.
type playback struct {
	target      *surface
	player      *animation.Player
	start, next time.Time
	sampling    bool
}

func (s *surface) stopAnimation() {
	if a := s.animation; a != nil {
		a.player.Stop()
		s.animation = nil
	}
}

func (u *nativeView) Animate(id int, clip animation.Clip) error {
	player, err := clip.Start()
	if err != nil {
		return err
	}
	v := u.n.ui.v
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.surfaceLocked(u.n.ui.x, id)
	if s == nil {
		return fmt.Errorf("no surface %d", id)
	}
	s.stopAnimation()
	if player != nil {
		s.animation = &playback{target: s, player: player}
		v.wakeLocked()
	}
	return nil
}

func (u *nativeView) SetOpacity(id int, opacity float64) error {
	if math.IsNaN(opacity) {
		return fmt.Errorf("invalid layer opacity")
	}
	v := u.n.ui.v
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.surfaceLocked(u.n.ui.x, id)
	if s == nil || s.band {
		return fmt.Errorf("no layer %d", id)
	}
	s.transparency = 255 - uint8(math.Round(255*min(max(opacity, 0), 1)))
	if s.animation == nil || !s.animation.sampling {
		v.wakeLocked()
	}
	return nil
}

// animationInterval follows the same motion preference and slow-link measurements as the view.
// Avoid tearing on terminals that cannot present a whole frame at once.
func (m *motion) animationInterval() time.Duration {
	if !m.on() {
		return 0
	}
	if !m.sync {
		return time.Second / 20
	}
	return time.Second / 60
}

// advanceAnimations runs only due callbacks on the view loop. A callback can close or replace
// any surface, including itself, so take a snapshot and check identity before scheduling again.
func (v *view) advanceAnimations(now time.Time) {
	if len(v.native) == 0 {
		return
	}
	interval := v.motion.animationInterval()
	v.animationNext = time.Time{}
	var due []*playback
	v.mu.Lock()
	for _, s := range v.surfaces {
		if a := s.animation; a != nil {
			if interval == 0 || !now.Before(a.next) {
				due = append(due, a)
			} else {
				v.animationNext = soonest(v.animationNext, a.next)
			}
		}
	}
	v.mu.Unlock()
	for _, a := range due {
		s := a.target
		if s.animation != a {
			continue
		}
		if a.start.IsZero() {
			a.start = now
		}
		// The sample may cancel its own playback after changing what Draw should show.
		s.dirty = true
		a.sampling = true
		delay := a.player.Advance(now.Sub(a.start), interval)
		a.sampling = false
		if s.animation != a {
			continue
		}
		if delay == 0 {
			s.animation = nil
		} else {
			a.next = now.Add(delay)
			v.animationNext = soonest(v.animationNext, a.next)
		}
	}
}
