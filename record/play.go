package record

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vtfilter"
)

// longestPause bounds every pause during playback.
const longestPause = 24 * time.Hour

// MaxPlayBytes bounds the recording Play and Marks read, since they hold it in memory.
const MaxPlayBytes = 512 << 20

// PlayControl changes a running playback.
type PlayControl int

// Playback controls.
const (
	// PlayTogglePause pauses or resumes. After a resume the pause that was running continues for what was left of
	// it.
	PlayTogglePause PlayControl = iota + 1
	// PlayNextMark writes everything up to the next mark at once and continues from there.
	PlayNextMark
)

// PlayOptions control [Play].
type PlayOptions struct {
	// Speed multiplies the playback speed; zero means 1.
	Speed float64
	// IdleCap shortens longer pauses to this. Zero uses the recording's idle_time_limit, if it has one.
	IdleCap time.Duration
	// StartAtMark starts after the first mark with this label, or else the first whose label contains it, ignoring
	// case. The output before it is written at once, so the terminal shows what it showed then.
	StartAtMark string
	// StartAt starts at this time into the recording, like StartAtMark; ignored when StartAtMark is set.
	StartAt time.Duration
	// Controls, when set, pauses and skips the playback while it runs.
	Controls <-chan PlayControl
	// Raw writes the recorded output unchanged. Without it, sequences that make a terminal answer, clipboard and
	// other OSC commands (except titles and hyperlinks), DCS, APC, PM, and SOS strings, and keyboard, mouse, focus,
	// and reporting modes are removed (vtfilter's strict mode), so playing a recording from someone else cannot type
	// into the terminal, reach its clipboard, or change how it sends input afterwards.
	Raw bool
	// Clock defaults to the system clock.
	Clock Clock
}

// ErrNoMark reports that StartAtMark matched no mark in the recording.
var ErrNoMark = errors.New("record: no such mark in the recording")

// Mark is a mark in a recording.
type Mark struct {
	At    time.Duration
	Label string
}

type playEvent struct {
	at     time.Duration
	out    []byte
	mark   string
	isMark bool
}

// playable is a recording loaded for playback.
type playable struct {
	idle   time.Duration
	events []playEvent
}

// load reads an asciicast v2 recording or a trace. A truncated last line ends the recording early.
func load(r io.Reader) (*playable, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxPlayBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPlayBytes {
		return nil, fmt.Errorf("record: recording is larger than %d bytes", MaxPlayBytes)
	}
	p := &playable{}
	if cr, cerr := NewCastReader(bytes.NewReader(data)); cerr == nil {
		p.idle = cr.Header().IdleTimeLimit
		for {
			ev, err := cr.Next()
			if err == io.EOF || errors.Is(err, ErrTruncated) {
				return p, nil
			}
			if err != nil {
				return nil, err
			}
			switch ev.Code {
			case CodeOutput:
				p.events = append(p.events, playEvent{at: ev.Time, out: []byte(ev.Data)})
			case CodeMarker:
				label := ev.Data
				if strings.HasPrefix(label, SealedMarkPrefix) {
					// The sealed message is no label to show.
					prompt, _ := splitSealed(label)
					label = strings.TrimSpace("secret sealed: " + prompt)
				}
				p.events = append(p.events, playEvent{at: ev.Time, mark: label, isMark: true})
			}
		}
	} else if tr, terr := NewTraceReader(bytes.NewReader(data)); terr == nil {
		for {
			ev, err := tr.Next()
			if err == io.EOF || errors.Is(err, ErrTruncated) {
				return p, nil
			}
			if err != nil {
				return nil, err
			}
			switch f := ev.Frame.(type) {
			case api.Output:
				p.events = append(p.events, playEvent{at: ev.At, out: f.Data})
			case api.Redraw:
				p.events = append(p.events, playEvent{at: ev.At, out: f.Data})
			case api.Marked:
				p.events = append(p.events, playEvent{at: ev.At, mark: f.Label, isMark: true})
			}
		}
	} else {
		return nil, fmt.Errorf("record: neither an asciicast v2 recording (%v) nor a trace (%v)", cerr, terr)
	}
}

// Marks lists the marks of an asciicast v2 recording or a trace, in order.
func Marks(r io.Reader) ([]Mark, error) {
	p, err := load(r)
	if err != nil {
		return nil, err
	}
	var marks []Mark
	for _, ev := range p.events {
		if ev.isMark {
			marks = append(marks, Mark{At: ev.at, Label: ev.mark})
		}
	}
	return marks, nil
}

// findMark returns the index of the mark StartAtMark names, or -1.
func (p *playable) findMark(label string) int {
	for i, ev := range p.events {
		if ev.isMark && ev.mark == label {
			return i
		}
	}
	lower := strings.ToLower(label)
	for i, ev := range p.events {
		if ev.isMark && strings.Contains(strings.ToLower(ev.mark), lower) {
			return i
		}
	}
	return -1
}

// pauseFor is how long to wait for a gap in the recording: the gap at speed, at most limit.
func pauseFor(gap time.Duration, speed float64, limit time.Duration) time.Duration {
	if gap <= 0 {
		return 0
	}
	d := float64(gap) / speed
	if math.IsNaN(d) || d >= float64(limit) {
		return limit
	}
	return time.Duration(d)
}

// Play writes an asciicast v2 recording or a trace to w, a terminal, with the recording's timing. Recorded input
// and size changes are not played: the terminal keeps its own size. Play returns at the end of the recording, when
// ctx ends (with its error), or when writing fails.
func Play(ctx context.Context, r io.Reader, w io.Writer, o PlayOptions) error {
	speed := o.Speed
	if speed == 0 {
		speed = 1
	}
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed < 0 {
		return fmt.Errorf("record: playback speed %v", o.Speed)
	}
	clock := o.Clock
	if clock == nil {
		clock = SystemClock{}
	}
	p, err := load(r)
	if err != nil {
		return err
	}
	limit := longestPause
	switch {
	case o.IdleCap > 0:
		limit = min(o.IdleCap, longestPause)
	case p.idle > 0:
		limit = min(p.idle, longestPause)
	}
	if !o.Raw {
		w = vtfilter.NewWriter(w, vtfilter.Options{Strict: true})
	}
	evs := p.events
	i, cur := 0, time.Duration(0)
	switch {
	case o.StartAtMark != "":
		j := p.findMark(o.StartAtMark)
		if j < 0 {
			return fmt.Errorf("%w: %q", ErrNoMark, o.StartAtMark)
		}
		i, cur = j+1, evs[j].at
	case o.StartAt > 0:
		for i < len(evs) && evs[i].at < o.StartAt {
			i++
		}
		cur = o.StartAt
	}
	if err := writeAll(w, evs[:i]); err != nil {
		return err
	}

	controls := o.Controls
	paused := false
	var left time.Duration
	last := clock.Now()
events:
	for i < len(evs) {
		pause := pauseFor(evs[i].at-cur, speed, limit)
		due := last.Add(pause)
		if paused {
			// A skip while paused: after the resume, the whole pause before the next event follows.
			left = pause
		}
		for {
			c, got, err := waitFor(ctx, clock, &controls, due, paused)
			if err != nil {
				return err
			}
			if !got {
				break
			}
			switch c {
			case PlayTogglePause:
				if paused {
					due, paused = clock.Now().Add(left), false
				} else {
					left, paused = max(due.Sub(clock.Now()), 0), true
				}
			case PlayNextMark:
				for j := i; j < len(evs); j++ {
					if evs[j].isMark {
						if err := writeAll(w, evs[i:j+1]); err != nil {
							return err
						}
						i, cur, last = j+1, evs[j].at, clock.Now()
						continue events
					}
				}
			}
		}
		if out := evs[i].out; len(out) > 0 {
			if _, err := w.Write(out); err != nil {
				return err
			}
		}
		cur, last = evs[i].at, due
		i++
	}
	return nil
}

// waitFor waits until due, or while paused until a control arrives, and returns a control that arrived first. A
// control that is already waiting goes before a due event. Closing the controls resumes a paused playback.
func waitFor(ctx context.Context, clock Clock, controls *<-chan PlayControl, due time.Time, paused bool) (PlayControl, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		select {
		case c, ok := <-*controls:
			if ok {
				return c, true, nil
			}
			*controls = nil
			if paused {
				return PlayTogglePause, true, nil
			}
			continue
		default:
		}
		now := clock.Now()
		if !paused && !due.After(now) {
			return 0, false, nil
		}
		var timer <-chan time.Time
		if !paused {
			timer = clock.After(due.Sub(now))
		}
		select {
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case c, ok := <-*controls:
			if ok {
				return c, true, nil
			}
			*controls = nil
			if paused {
				return PlayTogglePause, true, nil
			}
		case <-timer:
		}
	}
}

// writeAll writes the output of evs in one write.
func writeAll(w io.Writer, evs []playEvent) error {
	var buf []byte
	for _, ev := range evs {
		buf = append(buf, ev.out...)
	}
	if len(buf) == 0 {
		return nil
	}
	_, err := w.Write(buf)
	return err
}
