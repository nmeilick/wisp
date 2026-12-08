package soak

import (
	"strings"
	"testing"
)

// The checker accepts contiguous lines split anywhere, a jump only after a reported gap, and flags loss and
// duplicates otherwise.
func TestLineChecker(t *testing.T) {
	var out []byte
	for n := uint64(1); n <= 6; n++ {
		out = genLine(out, "r1", n, 40)
	}
	lines := strings.SplitAfter(string(out), "\n")
	c := newLineChecker()
	c.begin()
	all := strings.Join(lines[:3], "")
	for i := 0; i < len(all); i += 7 { // split in the middle of lines
		if bad := c.feed([]byte(all[i:min(i+7, len(all))])); len(bad) > 0 {
			t.Fatalf("contiguous lines: %v", bad)
		}
	}
	if bad := c.feed([]byte(lines[4])); len(bad) != 1 || !strings.Contains(bad[0], "1 lines lost") {
		t.Fatalf("a skipped line without a gap: %v", bad)
	}
	if bad := c.feed([]byte(lines[4])); len(bad) != 1 || !strings.Contains(bad[0], "duplicate") {
		t.Fatalf("a repeated line: %v", bad)
	}
	c.gap()
	if bad := c.feed([]byte("partial tail\n" + lines[5][:5])); len(bad) != 0 {
		t.Fatalf("after a gap: %v", bad)
	}
	if bad := c.feed([]byte(lines[5][5:] + "X r1 3\n")); len(bad) != 0 || c.exits["r1"] != 3 {
		t.Fatalf("line after a gap and the exit line: %v %v", bad, c.exits)
	}
	if bad := c.feed(genLine(nil, "r2", 5, 40)); len(bad) != 1 {
		t.Fatalf("a new run that does not start at 1: %v", bad)
	}
}
