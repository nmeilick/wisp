package session

import "github.com/nmeilick/wisp/api"

// maxEvents bounds the event log. A resume from before the oldest event it dropped replays the output and reports a
// gap for the frames it can no longer replay.
const maxEvents = 1024

// timedFrame is a frame placed at an output offset: it came after the output before offset. n orders frames at the
// same offset across the resize and event logs.
type timedFrame struct {
	offset uint64
	n      uint64
	frame  api.Frame
}

// eventLog keeps the marks, command boundaries, and mode changes within the ring's output, so a resumed attach
// stream gets them in order with the output it replays. It lives in memory only and starts empty after an upgrade.
type eventLog struct {
	entries []timedFrame
	// floor is the offset of the newest event dropped while the ring still held its output, or where the log
	// started; a resume from at or before it may miss events.
	floor    uint64
	hasFloor bool
}

// add records a frame at offset and drops the entries older than the ring's oldest byte.
func (l *eventLog) add(f timedFrame, oldest uint64) {
	l.entries = append(l.entries, f)
	drop := 0
	for drop < len(l.entries) && (l.entries[drop].offset < oldest || len(l.entries)-drop > maxEvents) {
		if e := l.entries[drop]; e.offset >= oldest {
			l.floor, l.hasFloor = e.offset, true
		}
		drop++
	}
	// Reslicing keeps an add cheap; the next growth of the slice copies only the live entries.
	l.entries = l.entries[drop:]
}

// reaches reports whether the log holds every event a resume from offset needs.
func (l *eventLog) reaches(from uint64) bool { return !l.hasFloor || from > l.floor }

// since returns the events at or after offset from, oldest first.
func (l *eventLog) since(from uint64) []timedFrame {
	for i, e := range l.entries {
		if e.offset >= from {
			return l.entries[i:]
		}
	}
	return nil
}
