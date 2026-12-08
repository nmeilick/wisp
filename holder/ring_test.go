package holder

import (
	"bytes"
	"testing"

	"github.com/nmeilick/wisp/holder/proto"
)

func TestRingOffsetsGapsAndRestore(t *testing.T) {
	r := NewRing(8, 0)
	r.Append([]byte("abcdef"))
	r.Append([]byte("ghijk")) // wraps: holds "defghijk" at offsets [3, 11)
	if r.Oldest() != 3 || r.End() != 11 {
		t.Fatalf("oldest %d end %d, want 3 11", r.Oldest(), r.End())
	}
	if d, gap := r.Read(1, 100); d != nil || gap != 3 {
		t.Fatalf("read before oldest: %q gap %d, want gap 3", d, gap)
	}
	if d, _ := r.Read(5, 4); string(d) != "fghi" {
		t.Fatalf("read across the wrap: %q", d)
	}
	if d, ok := r.Since(3); !ok || string(d) != "defghijk" {
		t.Fatalf("since: %q %v", d, ok)
	}
	if _, ok := r.Since(2); ok {
		t.Fatal("since before oldest reported ok")
	}
	r.Append(bytes.Repeat([]byte("x"), 20)) // longer than the ring
	if r.End() != 31 || r.Oldest() != 23 {
		t.Fatalf("after a long append: oldest %d end %d", r.Oldest(), r.End())
	}

	start, data := r.Contents()
	back := RestoreRing(8, start+uint64(len(data)), data)
	if back.Oldest() != r.Oldest() || back.End() != r.End() {
		t.Fatalf("restored ring [%d, %d), want [%d, %d)", back.Oldest(), back.End(), r.Oldest(), r.End())
	}
	back.Append([]byte("yz"))
	if d, _ := back.Since(back.Oldest()); string(d) != "xxxxxxyz" {
		t.Fatalf("restored ring keeps the wrap position: %q", d)
	}
}

// A ring that starts at an offset holds nothing before it: a reader from earlier gets a gap, not zero bytes.
func TestRingStartingLateReportsAGap(t *testing.T) {
	r := NewRing(8, 100)
	if d, gap := r.Read(96, 10); d != nil || gap != 100 {
		t.Fatalf("read before the start: %q gap %d, want gap 100", d, gap)
	}
	r.Append([]byte("ab"))
	if d, ok := r.Since(r.Oldest()); !ok || string(d) != "ab" || r.Oldest() != 100 {
		t.Fatalf("since oldest %d: %q %v", r.Oldest(), d, ok)
	}
}

func TestJournalReportsMissedEntries(t *testing.T) {
	j := journal{max: 3, base: 1}
	for i := 0; i < 5; i++ {
		j.append(proto.Event{Seq: uint64(i)})
	}
	if j.last() != 5 {
		t.Fatalf("last %d", j.last())
	}
	evs, through, missed := j.read(0, 10)
	if missed != 2 || through != 2 || len(evs) != 3 || evs[0].N != 3 {
		t.Fatalf("read(0): %d entries from %d, through %d, missed %d", len(evs), evs[0].N, through, missed)
	}
	evs, _, missed = j.read(4, 10)
	if missed != 0 || len(evs) != 1 || evs[0].N != 5 {
		t.Fatalf("read(4): %+v missed %d", evs, missed)
	}
}
