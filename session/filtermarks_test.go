package session

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/vtfilter"
)

// TestFilterMarksAfterRestore checks that a ring that does not start at the session's first byte gets marks only
// after an ESC, unless the previous image's filter stood idle at the ring's end, in which case plain output goes on
// getting marks at once.
func TestFilterMarksAfterRestore(t *testing.T) {
	ring := NewRing(1<<20, 1000)
	ring.Append([]byte("inside a string?" + strings.Repeat("x", markEvery)))
	plain := []byte(strings.Repeat("y", markEvery))

	m := newFilterMarks(vtfilter.Options{Clipboard: true})
	m.start(ring)
	ring.Append(plain)
	m.feed(plain, ring.End(), ring.Oldest())
	if _, ok := m.at(ring.End()); ok {
		t.Fatalf("marks %v before any ESC after a restore", m.offsets)
	}

	m = newFilterMarks(vtfilter.Options{Clipboard: true})
	m.start(ring)
	m.restore(nil, true, ring)
	end := ring.End()
	ring.Append(plain)
	m.feed(plain, ring.End(), ring.Oldest())
	if at, ok := m.at(ring.End()); !ok || at != ring.End() {
		t.Fatalf("marks %v after a restore at idle; want one at %d and %d", m.offsets, end, ring.End())
	}
}
