package drawn

import (
	"os"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// What the terminal can show, and the look that follows from it: the view starts from the environment, on the safe
// side, asks the terminal once per Console (compose.CapsQuery), and upgrades when the replies come; it never waits
// for them. The decoder takes the replies out of the input wherever they come (evReply), so no program sees one.

// startCaps sets what the terminal shows from what earlier views on the Console learned, or from the environment;
// it returns the query to write when this view is the first.
func (v *view) startCaps() []byte {
	getenv := v.o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	caps, ask := v.con.takeCaps(getenv)
	v.caps = v.forced(caps)
	v.applyTheme()
	if ask {
		return []byte(compose.CapsQuery)
	}
	return nil
}

// learnCaps takes a reply of the terminal to the capability query.
func (v *view) learnCaps(raw []byte) {
	r, ok := compose.ParseReply(raw)
	if !ok {
		return
	}
	c := v.con.currentCaps()
	if !c.Learn(r) {
		return
	}
	v.con.keepCaps(c)
	v.caps = v.forced(c)
	v.applyTheme()
	if colors := v.termColors(); colors != nil {
		// The replies usually come after the view took the writer role.
		for _, p := range v.panes {
			p.tellColors(v.ctx, v.label, colors)
		}
	}
}

// termColors returns the colors of the view's terminal, for the sessions it writes to, once the terminal told both;
// nil while it has not, or when the server does not take them.
func (v *view) termColors() *api.Colors {
	if !v.takesColors || v.caps.Foreground.IsZero() || v.caps.Background.IsZero() {
		return nil
	}
	return &api.Colors{Fg: v.caps.Foreground, Bg: v.caps.Background}
}

// forced returns c with the color tier Options.Colors asks for, if any. Glyphs "ascii" also sets
// compose.Caps.AmbiguousWide, for a terminal that draws ambiguous characters wide.
func (v *view) forced(c compose.Caps) compose.Caps {
	c.AmbiguousWide = v.o.Glyphs == "ascii"
	if t, err := compose.ParseColors(v.o.Colors); err == nil {
		c.Colors = t
	}
	return c
}

// applyTheme makes the theme and the screen follow the caps, and has everything drawn again in the new look.
func (v *view) applyTheme() {
	mode, _ := compose.ParseThemeMode(v.o.Theme)
	glyphs, _ := compose.ParseGlyphs(v.o.Glyphs)
	v.theme = compose.NewTheme(mode, glyphs, v.caps)
	if v.scr != nil {
		v.scr.SetCaps(v.caps)
	}
	v.motion.sync = v.caps.Sync
	v.mu.Lock()
	v.themeShared = v.theme
	for _, s := range v.surfaces {
		s.dirty = true
	}
	v.layoutDirty = true
	v.mu.Unlock()
	v.wakeUp()
}

// tones returns the tone words' styles in the view's theme.
func (v *view) tones() *tones { return &tones{theme: v.theme} }

// Motion: small movements of the view's own layers, such as a box unfolding, on one clock that the view's
// nextDeadline drives. With Options.Motion "auto" they run unless the link is measured to be really slow: the round
// trip of the view's cursor reports stays above slowTrip, or writing frames backs up. Without synchronized output
// (mode 2026) they take fewer steps, which tear less. A link being remote, such as ssh, is never a reason by itself.
const (
	slowTrip      = 100 * time.Millisecond
	slowWrite     = 100 * time.Millisecond
	motionSamples = 4
	// unfoldFor is how long a box takes to unfold; it ends well inside settlePause.
	unfoldFor = 120 * time.Millisecond
)

// motion decides whether the view moves things, and how finely.
type motion struct {
	off    bool
	sync   bool
	trips  []time.Duration // the round trips of the last cursor reports, newest last
	writes []time.Duration // how long the last frames took to write
	asked  time.Time       // when the last cursor report was asked; zero when none is out
}

// on reports whether motion runs now.
func (m *motion) on() bool { return !m.off && !m.slow() }

// slow reports a link measured to be really slow: every one of the last (at least three) round trips above slowTrip,
// or most of the last frames slow to write.
func (m *motion) slow() bool {
	if len(m.trips) >= motionSamples-1 {
		all := true
		for _, d := range m.trips {
			all = all && d > slowTrip
		}
		if all {
			return true
		}
	}
	n := 0
	for _, d := range m.writes {
		if d > slowWrite {
			n++
		}
	}
	return n*2 > motionSamples
}

// steps is how many pictures a movement takes.
func (m *motion) steps() int {
	if m.sync {
		return 5
	}
	return 2
}

func keep(s []time.Duration, d time.Duration) []time.Duration {
	s = append(s, d)
	if len(s) > motionSamples {
		s = s[len(s)-motionSamples:]
	}
	return s
}

// noteAsk records that a cursor report was asked at now.
func (m *motion) noteAsk(now time.Time) { m.asked = now }

// noteReport records that a cursor report came at now.
func (m *motion) noteReport(now time.Time) {
	if !m.asked.IsZero() {
		m.trips = keep(m.trips, now.Sub(m.asked))
		m.asked = time.Time{}
	}
}

// noteWrite records how long writing a frame took.
func (m *motion) noteWrite(d time.Duration) { m.writes = keep(m.writes, d) }

// anim is one movement on the view's clock: it starts at start, lasts dur, and shows steps pictures.
type anim struct {
	start time.Time
	dur   time.Duration
	steps int
}

// at returns how far the movement is at now (above 0 up to 1, in whole steps), and when its next picture is due;
// zero once it shows its end.
func (a anim) at(now time.Time) (float64, time.Time) {
	if a.start.IsZero() || a.steps < 2 {
		return 1, time.Time{}
	}
	step := a.dur / time.Duration(a.steps)
	n := int(now.Sub(a.start)/step) + 1
	if n >= a.steps {
		return 1, time.Time{}
	}
	return float64(n) / float64(a.steps), a.start.Add(time.Duration(n) * step)
}
