package session

import (
	"bytes"
	"slices"

	"github.com/nmeilick/wisp/vtfilter"
)

// markEvery is the least output between two filter marks.
const markEvery = 16 << 10

// filterMarks follows the session's output with a filter of one kind and remembers the offsets, within the ring,
// where it stood idle. A resumed stream's filter starts fresh at the latest mark at or before the resume offset and
// reads up to it, which puts it exactly where the dropped stream's filter stood, however long the output in between
// held no escape sequence and wherever a string the filter removes began.
//
// The filters of attach streams come in two kinds that hold output back at different places: those that remove
// queries (with or without the clipboard) and those that remove only the clipboard.
type filterMarks struct {
	shadow  *vtfilter.Filter
	offsets []uint64 // ascending
	synced  bool     // the shadow reads the output as a filter that saw all of it would
}

func newFilterMarks(o vtfilter.Options) *filterMarks { return &filterMarks{shadow: vtfilter.New(o)} }

// start begins following the output with what the ring holds, read from its oldest byte. Output before the ring's
// oldest byte is unknown unless that byte is the session's first (offset 0): the ring may start inside a string, so
// marks wait for the first ESC, CAN, or SUB, which end any sequence or string.
func (m *filterMarks) start(ring Ring) {
	oldest := ring.Oldest()
	m.synced = oldest == 0
	if m.synced {
		m.offsets = append(m.offsets, 0)
	}
	if data, ok := ring.Since(oldest); ok && len(data) > 0 {
		m.feed(data, ring.End(), ring.Oldest())
	}
}

// feed follows output p that ends at offset end; oldest is the ring's oldest offset after it.
func (m *filterMarks) feed(p []byte, end, oldest uint64) {
	if !m.synced {
		i := bytes.IndexAny(p, "\x1b\x18\x1a")
		if i < 0 {
			return
		}
		if p[i] != 0x1b {
			i++
		}
		m.synced = true
		m.shadow.Reset()
		p = p[i:]
	}
	m.shadow.Feed(p)
	if m.shadow.Idle() && (len(m.offsets) == 0 || end-m.offsets[len(m.offsets)-1] >= markEvery) {
		m.offsets = append(m.offsets, end)
	}
	n := 0
	for n < len(m.offsets) && m.offsets[n] < oldest {
		n++
	}
	m.offsets = m.offsets[n:]
}

// restore adds the marks a previous image of the session kept, those the ring still reaches, to the ones start
// found. idle reports that the previous image's filter stood idle at the ring's end, so following goes on from there
// exactly.
func (m *filterMarks) restore(offsets []uint64, idle bool, ring Ring) {
	oldest, end := ring.Oldest(), ring.End()
	var kept []uint64
	for _, off := range offsets {
		if off >= oldest && off <= end {
			kept = append(kept, off)
		}
	}
	if idle {
		m.shadow.Reset()
		m.synced = true
		kept = append(kept, end)
	}
	if len(kept) == 0 {
		return
	}
	m.offsets = append(m.offsets, kept...)
	slices.Sort(m.offsets)
	m.offsets = slices.Compact(m.offsets)
}

// at returns the latest mark at or before off.
func (m *filterMarks) at(off uint64) (uint64, bool) {
	for i := len(m.offsets) - 1; i >= 0; i-- {
		if m.offsets[i] <= off {
			return m.offsets[i], true
		}
	}
	return 0, false
}
