package soak

import (
	"bytes"
	"fmt"
	"strconv"
)

// Generator lines look like "G <run> <n> <padding>": run names one start of the program and n counts its lines from
// 1. A generator that exits on purpose ends with "X <run> <code>".

// lineChecker follows the raw output of one generator session and reports lines that arrive out of order, twice, or
// not at all. Only a gap the stream reported (gap) lets the numbers jump.
type lineChecker struct {
	partial []byte
	skip    bool              // drop bytes up to the next newline: the stream resumed in the middle of a line
	jump    bool              // the next line may skip ahead, once
	last    map[string]uint64 // newest n per run
	run     string            // the run of the newest line
	exits   map[string]int    // exit codes the X lines announced
	lines   uint64
}

func newLineChecker() *lineChecker {
	return &lineChecker{last: map[string]uint64{}, exits: map[string]int{}, skip: true, jump: true}
}

// gap tells the checker that output was skipped: the next bytes may start in the middle of a line, and the next
// line's number may jump ahead.
func (c *lineChecker) gap() {
	c.partial = c.partial[:0]
	c.skip, c.jump = true, true
}

// begin tells the checker that output continues at the very start of the session, so nothing may be missing.
func (c *lineChecker) begin() {
	c.partial = c.partial[:0]
	c.skip, c.jump = false, false
}

// feed checks the next output bytes and returns a description of every violation in them.
func (c *lineChecker) feed(data []byte) []string {
	var bad []string
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			if !c.skip {
				c.partial = append(c.partial, data...)
				if len(c.partial) > 4096 {
					bad = append(bad, fmt.Sprintf("a line longer than 4096 bytes: %.60q", c.partial))
					c.partial = c.partial[:0]
				}
			}
			return bad
		}
		line := data[:i]
		data = data[i+1:]
		if c.skip {
			c.skip = false
			continue
		}
		if len(c.partial) > 0 {
			line = append(c.partial, line...)
			c.partial = c.partial[:0]
		}
		if v := c.line(bytes.TrimRight(line, "\r")); v != "" {
			bad = append(bad, v)
		}
	}
	return bad
}

func (c *lineChecker) line(l []byte) string {
	f := bytes.Fields(l)
	switch {
	case len(f) >= 3 && string(f[0]) == "G":
		n, err := strconv.ParseUint(string(f[2]), 10, 64)
		if err != nil {
			return fmt.Sprintf("garbled line %.80q", l)
		}
		run := string(f[1])
		c.lines++
		jump := c.jump
		c.jump = false
		last, seen := c.last[run]
		c.last[run], c.run = n, run
		switch {
		case !seen && (n == 1 || jump):
			return ""
		case !seen:
			return fmt.Sprintf("run %s starts at line %d without a reported gap", run, n)
		case n == last+1:
			return ""
		case n <= last:
			return fmt.Sprintf("run %s: line %d after line %d (duplicate)", run, n, last)
		case jump:
			return ""
		default:
			return fmt.Sprintf("run %s: line %d after line %d without a reported gap (%d lines lost)", run, n, last,
				n-last-1)
		}
	case len(f) == 3 && string(f[0]) == "X":
		code, err := strconv.Atoi(string(f[2]))
		if err != nil {
			return fmt.Sprintf("garbled exit line %.80q", l)
		}
		c.exits[string(f[1])] = code
		c.jump = false
		return ""
	case len(f) == 0:
		return ""
	}
	return fmt.Sprintf("unexpected line %.80q", l)
}

// genLine formats line n of a run, padded to vary line lengths without ever reaching width columns.
func genLine(b []byte, run string, n uint64, width int) []byte {
	b = append(b, "G "...)
	b = append(b, run...)
	b = append(b, ' ')
	b = strconv.AppendUint(b, n, 10)
	b = append(b, ' ')
	room := width - len(b) - 2
	pad := int(n*7%41) + 1
	if pad > room {
		pad = room
	}
	for i := range pad {
		b = append(b, byte('a'+(int(n)+i)%26))
	}
	return append(b, '\n')
}

// tuiRows is the text the TUI helper shows for a frame at a size, one string per row, without trailing blanks.
func tuiRows(id string, frame, cols, rows int) []string {
	out := make([]string, rows)
	out[0] = fmt.Sprintf("TUI %s f=%d %dx%d", id, frame, cols, rows)
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789#@%&"
	for r := 1; r < rows; r++ {
		w := cols - 1 - (frame+r)%7
		if w < 0 {
			w = 0
		}
		b := make([]byte, w)
		for c := range b {
			b[c] = alphabet[(frame*31+r*17+c*7)%len(alphabet)]
		}
		out[r] = string(b)
	}
	return out
}
