package session

import "github.com/nmeilick/wisp/api"

// maxResizeMarks bounds the resize log. A resume from before the oldest size change it dropped starts with a reset.
const maxResizeMarks = 256

// resizeMark is a size change at an output offset: it came after the output before offset and before the output
// from offset on.
type resizeMark struct {
	offset uint64
	n      uint64 // orders it among events at the same offset (timedFrame.n); zero after an upgrade
	frame  api.Resized
}

// resizeLog keeps the size changes within the ring's output, so a resumed attach stream gets them in order with
// the output it replays.
type resizeLog struct {
	marks []resizeMark
	// floor is the offset of the newest mark dropped while the ring still held its output; resumes must start
	// after it.
	floor    uint64
	hasFloor bool
}

// add records a size change at offset and drops the marks older than the ring's oldest byte.
func (l *resizeLog) add(f api.Resized, offset, n, oldest uint64) {
	l.marks = append(l.marks, resizeMark{offset: offset, n: n, frame: f})
	drop := 0
	for drop < len(l.marks) && (l.marks[drop].offset < oldest || len(l.marks)-drop > maxResizeMarks) {
		if m := l.marks[drop]; m.offset >= oldest {
			l.floor, l.hasFloor = m.offset, true
		}
		drop++
	}
	if drop > 0 {
		l.marks = append(l.marks[:0], l.marks[drop:]...)
	}
}

// reaches reports whether the log still holds every size change a resume from offset needs.
func (l *resizeLog) reaches(from uint64) bool { return !l.hasFloor || from > l.floor }

// since returns the size changes at or after offset from, oldest first.
func (l *resizeLog) since(from uint64) []resizeMark {
	for i, m := range l.marks {
		if m.offset >= from {
			return l.marks[i:]
		}
	}
	return nil
}
