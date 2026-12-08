// Package sweep resizes a session through many terminal sizes and reports, for each, what the program did and
// where given texts sit, optionally saving each screen as text and as a PNG. It judges nothing: a screen that did not
// change, or a text in its place, is not a correct layout.
//
// The sweep attaches as the session's writer, labelled "sweep", and resizes through that stream, so the session
// gets its size back however the sweep ends. It never takes over: a session with a writer refuses the sweep, and a
// takeover during it stops it with a partial report.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/render"
)

// Defaults and limits.
const (
	DefaultSettled = 300 * time.Millisecond
	DefaultTimeout = 5 * time.Second
	MaxSizes       = 256
	DefaultMinCols = 20
	DefaultMinRows = 5
)

// Size is a terminal size.
type Size struct{ Cols, Rows int }

func (s Size) String() string { return strconv.Itoa(s.Cols) + "x" + strconv.Itoa(s.Rows) }

// ParseSizes reads sizes such as "80x24,120x40", where either side may be a range A..B taken every step cells with
// B last: "60..160x40", "80x10..50", or "60..160x20..40" (all the widths at each height). At most MaxSizes.
func ParseSizes(s string, step int) ([]Size, error) {
	if step <= 0 {
		step = 1
	}
	var out []Size
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		w, h, ok := strings.Cut(item, "x")
		if !ok {
			return nil, fmt.Errorf("size %q is not WxH", item)
		}
		ws, err := span(w, step, api.MaxCols)
		if err != nil {
			return nil, fmt.Errorf("size %q: %w", item, err)
		}
		hs, err := span(h, step, api.MaxRows)
		if err != nil {
			return nil, fmt.Errorf("size %q: %w", item, err)
		}
		for _, r := range hs {
			for _, c := range ws {
				out = append(out, Size{c, r})
				if len(out) > MaxSizes {
					return nil, fmt.Errorf("more than %d sizes", MaxSizes)
				}
			}
		}
	}
	return out, nil
}

func span(s string, step, limit int) ([]int, error) {
	a, b, isRange := strings.Cut(s, "..")
	from, err := strconv.Atoi(a)
	if err != nil || from < 1 || from > limit {
		return nil, fmt.Errorf("%q is not 1 to %d", a, limit)
	}
	if !isRange {
		return []int{from}, nil
	}
	to, err := strconv.Atoi(b)
	if err != nil || to < 1 || to > limit {
		return nil, fmt.Errorf("%q is not 1 to %d", b, limit)
	}
	var out []int
	if from <= to {
		for v := from; v < to; v += step {
			out = append(out, v)
		}
	} else {
		for v := from; v > to; v -= step {
			out = append(out, v)
		}
	}
	return append(out, to), nil
}

// Find is a text whose place the sweep reports, as the column Name.
type Find struct {
	Name, Text string
}

// Options configure a sweep.
type Options struct {
	Sizes []Size
	Finds []Find
	// ICase makes finds ignore the case of ASCII letters.
	ICase bool
	// Settled is how long the screen stays quiet after it changed before the sweep reads it; Timeout bounds the
	// wait at each size.
	Settled, Timeout time.Duration
	// MinCols and MinRows refuse smaller sizes; zero means DefaultMinCols and DefaultMinRows.
	MinCols, MinRows int
	// Force sweeps a session that has viewers.
	Force bool
	// Refine also sweeps between neighbouring sizes whose facts differ (what the program did, and each find's state,
	// row, count, and staleness), until the edge between them is exact.
	Refine bool
	// MaxTime, when set, stops the sweep after this long; it then goes back to the starting size and reports what it
	// swept.
	MaxTime time.Duration
	// Dir, when set, receives each size's screen as WxH.txt, and as WxH.png with PNG. Sweep creates it (0700) when it
	// does not exist.
	Dir string
	PNG bool
	// Render configures the PNGs.
	Render render.Options
	Logger *slog.Logger
}

// What says what the program did at a size.
type What string

// What the program did.
const (
	WhatSame     What = "same size"     // the session had that size already
	WhatChanged  What = "changed"       // it changed some rows
	WhatQuiet    What = "unchanged"     // it wrote, and its output then stayed quiet, but the screen did not change
	WhatNothing  What = "wrote nothing" // it wrote nothing within the timeout
	WhatChanging What = "still changing"
	WhatEnded    What = "ended" // the program ended; the sweep stops there
)

// State says how a find sits at one size.
type State string

// Find states.
const (
	StateAt     State = "at"     // the text is there
	StateAbsent State = "absent" // it is not, nor its first part where a neighbouring size had it
	// StatePrefix: its first part (half of it or more, at least 3 characters) is where a neighbouring size, or the
	// starting size, had the text, on the same row and as far from the left or the right edge.
	StatePrefix State = "prefix"
	// StateSplit: its first part ends that row, and the rest starts the next row at its first non-blank cell.
	StateSplit State = "split"
)

// Place is where a find sits at one size.
type Place struct {
	State State
	// Row and Col count from 1; zero when absent.
	Row, Col int
	// Right counts from 1 at the right edge to the text's last cell.
	Right int
	// Prefix is the part found, for prefix and split.
	Prefix string
	// Count is how many times the text is on the screen.
	Count int
	// Stale reports that its row did not change after the resize.
	Stale bool
}

// Absent reports whether the find is not on the screen.
func (p Place) Absent() bool { return p.State == StateAbsent || p.State == "" }

func (p Place) String() string { return placeText(p, p, modeCol, p.Col, p.Col) }

// Step is the report of one size.
type Step struct {
	Size Size
	What What
	// Changed of Rows rows changed, the program writing Bytes bytes.
	Changed, Rows int
	Bytes         uint64
	// Late reports that the screen changed after the read, before the next resize; Blank that it was empty.
	Late, Blank bool
	Exit        *api.Exit
	Finds       []Place
	// Text is the screen as read.
	Text string

	lines []string
	moved bool // the size changed for this step, so staleness means something
}

// Summary says what the program did, as the report prints it.
func (s Step) Summary() string {
	var out string
	switch s.What {
	case WhatChanged:
		out = fmt.Sprintf("changed %d/%d rows, %d bytes", s.Changed, s.Rows, s.Bytes)
	case WhatQuiet:
		out = fmt.Sprintf("unchanged, wrote %d bytes", s.Bytes)
	case WhatEnded:
		out = "ended"
		if s.Exit != nil && s.Exit.Code != nil {
			out += " exit=" + strconv.Itoa(*s.Exit.Code)
		}
	default:
		out = string(s.What)
	}
	if s.Late {
		out += ", late"
	}
	if s.Blank {
		out += ", blank"
	}
	return out
}

// Report is what a sweep found.
type Report struct {
	Start Size
	Steps []Step
	// Stopped says why the sweep stopped early; empty when it went through every size.
	Stopped string
	// Back compares the screen back at the starting size with the one before the sweep: "same", or the rows that
	// differ. OwnRows are rows that changed on their own before the sweep and are left out of the comparison.
	Back    string
	OwnRows []int
	// Warnings are finds that were not on the screen where the sweep started.
	Warnings []string
}

// Text renders the report as the table a person reads: sizes in a row whose facts are equal print as one range.
func (r Report) Text(finds []Find) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-14s %-40s", "SIZE", "SCREEN")
	for _, f := range finds {
		fmt.Fprintf(&b, " %-24s", strings.ToUpper(f.Name))
	}
	b.WriteString("\n")
	for _, rg := range ranges(r.Steps) {
		b.WriteString(rg.text())
		b.WriteString("\n")
	}
	if r.Stopped != "" {
		fmt.Fprintf(&b, "stopped: %s\n", r.Stopped)
	}
	if r.Back != "" {
		fmt.Fprintf(&b, "back at %s: %s\n", r.Start, r.Back)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	b.WriteString("not checked: whether any layout is correct\n")
	return b.String()
}

// Sweep resizes sess through o.Sizes and reports each. It fails before resizing anything when the session has a
// writer (busy), or viewers without Force, or when a size is below the minimum.
func Sweep(ctx context.Context, sess wisp.Session, o Options) (Report, error) {
	if o.Settled <= 0 {
		o.Settled = DefaultSettled
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Settled > o.Timeout {
		return Report{}, errors.New("sweep: the settle time is longer than the timeout")
	}
	if o.MinCols <= 0 {
		o.MinCols = DefaultMinCols
	}
	if o.MinRows <= 0 {
		o.MinRows = DefaultMinRows
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if len(o.Sizes) == 0 {
		return Report{}, errors.New("sweep: no sizes")
	}
	for _, s := range o.Sizes {
		if s.Cols < o.MinCols || s.Rows < o.MinRows {
			return Report{}, fmt.Errorf("sweep: %s is below the minimum %dx%d", s, o.MinCols, o.MinRows)
		}
	}
	if o.Dir != "" {
		if err := os.MkdirAll(o.Dir, 0o700); err != nil {
			return Report{}, fmt.Errorf("sweep: %w", err)
		}
	}
	in, err := sess.Status(ctx)
	if err != nil {
		return Report{}, err
	}
	if in.Clients != nil {
		if in.Clients.Writer != nil {
			return Report{}, api.Errorf(api.CodeBusy, "the session has a writer (%s); the sweep never takes over", in.Clients.Writer.Label)
		}
		if in.Clients.Viewers > 0 && !o.Force {
			return Report{}, api.Errorf(api.CodeBusy, "the session has viewers; force the sweep to resize under them")
		}
	}
	rep := Report{Start: Size{in.Terminal.Cols, in.Terminal.Rows}}
	// The screen before the sweep, read twice: rows that change on their own are left out of the comparison.
	before, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid})
	if err != nil {
		return rep, err
	}
	gap := max(o.Settled, time.Second)
	select {
	case <-time.After(gap):
	case <-ctx.Done():
		return rep, ctx.Err()
	}
	again, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid})
	if err != nil {
		return rep, err
	}
	rep.OwnRows = diffRows(rowsOf(before), rowsOf(again))
	for _, f := range o.Finds {
		if p := find(rowsOf(again), again.Cols, f.Text, o.ICase, nil); p.Absent() {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s (%q) is not on the screen where the sweep starts", f.Name, f.Text))
		}
	}

	att, err := sess.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Label: "sweep"})
	if err != nil {
		return rep, err
	}
	taken := make(chan struct{})
	go func() {
		for {
			f, err := att.Recv(context.Background())
			if err != nil {
				return
			}
			if w, ok := f.(api.Writer); ok && w.Change == api.WriterTaken {
				close(taken)
				return
			}
		}
	}()
	m := &measurer{sess: sess, att: att, o: o, cur: rep.Start, prev: rowsOf(again), taken: taken,
		startLines: rowsOf(again), startCols: again.Cols}
	runCtx, cancelRun := ctx, context.CancelFunc(func() {})
	if o.MaxTime > 0 {
		runCtx, cancelRun = context.WithTimeout(ctx, o.MaxTime)
	}
	rep.Stopped = m.run(runCtx)
	if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		rep.Stopped = "the time limit ran out"
	}
	cancelRun()
	m.resolve()
	rep.Steps = m.steps
	var seq uint64
	if in, err := sess.Status(ctx); err == nil && in.Activity != nil {
		seq = in.Activity.Seq
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = att.Close(closeCtx)
	if rep.Stopped == "" || rep.Stopped == "another client took the writer role" {
		rep.Back = backAt(ctx, sess, rep.Start, seq, rowsOf(again), rep.OwnRows, o)
	}
	return rep, nil
}

// step resizes to size and reads what the program drew.
func step(ctx context.Context, sess wisp.Session, att wisp.Attachment, size, cur Size, prev []string, o Options) (Step, []string, error) {
	st := Step{Size: size, Rows: size.Rows}
	if size == cur {
		st.What = WhatSame
		scr, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid})
		if err != nil {
			return st, nil, err
		}
		rows := rowsOf(scr)
		st.Text, st.Blank, st.lines = strings.Join(rows, "\n"), blank(rows), rows
		st.Finds = places(rows, size.Cols, nil, o)
		return st, rows, nil
	}
	in, err := sess.Status(ctx)
	if err != nil {
		return st, nil, err
	}
	seq, offset := in.Activity.Seq, in.Activity.Offset
	if err := att.Send(ctx, api.Resize{Cols: size.Cols, Rows: size.Rows}); err != nil {
		return st, nil, err
	}
	res, err := sess.Wait(ctx, api.Until{Any: []api.Condition{
		{Settled: api.Duration(o.Settled), Since: seq}, {Ended: true},
	}, Timeout: api.Duration(o.Timeout), View: &api.ViewSpec{Format: api.FormatGrid}})
	if err != nil {
		return st, nil, err
	}
	after, err := sess.Status(ctx)
	if err != nil {
		return st, nil, err
	}
	st.Bytes = after.Activity.Offset - offset
	var rows []string
	if res.Screen != nil {
		rows = rowsOf(*res.Screen)
	}
	switch {
	case res.Outcome == api.OutcomeEnded || res.Outcome == api.OutcomeMet && res.Met != nil && *res.Met == 1:
		st.What = WhatEnded
		if after.Process != nil {
			st.Exit = after.Process.Exit
		}
	case res.Outcome == api.OutcomeMet:
		st.Changed = len(diffRows(prev, rows))
		st.What = WhatChanged
		if st.Changed == 0 {
			st.What = WhatQuiet
		}
	case st.Bytes == 0:
		st.What = WhatNothing
	case len(diffRows(prev, rows)) > 0:
		st.What = WhatChanging
	default:
		st.What = WhatQuiet
	}
	if st.What != WhatEnded {
		// A change between the read and now came late.
		if late, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid}); err == nil {
			st.Late = !slices.Equal(rowsOf(late), rows)
		}
	}
	st.Text, st.Blank, st.lines, st.moved = strings.Join(rows, "\n"), blank(rows), rows, true
	st.Finds = places(rows, size.Cols, prev, o)
	if res.Screen != nil {
		st.Rows = res.Screen.Rows
	}
	return st, rows, nil
}

func places(rows []string, cols int, prev []string, o Options) []Place {
	var out []Place
	for _, f := range o.Finds {
		out = append(out, find(rows, cols, f.Text, o.ICase, prev))
	}
	return out
}

// find locates text in the rows: the first place in reading order, how often it is there, and whether its row is
// the same as before the resize.
func find(rows []string, cols int, text string, icase bool, prev []string) Place {
	p := Place{State: StateAbsent}
	needle := text
	if icase {
		needle = asciiLower(text)
	}
	for r, row := range rows {
		hay := row
		if icase {
			hay = asciiLower(row)
		}
		for from := 0; ; {
			i := strings.Index(hay[from:], needle)
			if i < 0 {
				break
			}
			at := from + i
			p.Count++
			if p.Count == 1 {
				p.State, p.Row = StateAt, r+1
				p.Col = compose.TextWidth(row[:at]) + 1
				p.Right = rightOf(cols, p.Col, compose.TextWidth(text))
				p.Stale = prev != nil && r < len(prev) && prev[r] == row
			}
			from = at + max(len(needle), 1)
		}
	}
	return p
}

// rowsOf returns the screen's rows as plain text with trailing blanks trimmed.
func rowsOf(s api.Screen) []string {
	c, err := compose.FromScreen(&s)
	if err != nil {
		return nil
	}
	cols, n := c.Size()
	rows := make([]string, n)
	for y := range n {
		var b strings.Builder
		for _, cell := range c.Row(y)[:cols] {
			if cell.Width == compose.Tail {
				continue
			}
			if cell.Text == "" {
				b.WriteByte(' ')
			} else {
				b.WriteString(cell.Text)
			}
		}
		rows[y] = strings.TrimRight(b.String(), " ")
	}
	return rows
}

func diffRows(a, b []string) []int {
	var out []int
	for i := range max(len(a), len(b)) {
		var x, y string
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			out = append(out, i+1)
		}
	}
	return out
}

func blank(rows []string) bool {
	return !slices.ContainsFunc(rows, func(r string) bool { return r != "" })
}

// save writes a step's screen into the directory.
func save(ctx context.Context, o Options, st Step, sess wisp.Session) error {
	if o.Dir == "" {
		return nil
	}
	base := filepath.Join(o.Dir, st.Size.String())
	if err := os.WriteFile(base+".txt", []byte(st.Text+"\n"), 0o644); err != nil {
		return err
	}
	if !o.PNG {
		return nil
	}
	scr, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid})
	if err != nil {
		return err
	}
	f, err := os.Create(base + ".png")
	if err != nil {
		return err
	}
	if err := render.Screen(f, &scr, o.Render); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// backAt compares the screen back at the starting size with the one before the sweep.
func backAt(ctx context.Context, sess wisp.Session, start Size, seq uint64, before []string, own []int, o Options) string {
	// The program draws again once the size came back: wait for that, or for the timeout when it draws nothing.
	res, err := sess.Wait(ctx, api.Until{Any: []api.Condition{{Settled: api.Duration(o.Settled), Since: seq}},
		Timeout: api.Duration(o.Timeout), View: &api.ViewSpec{Format: api.FormatGrid}})
	if err != nil || res.Screen == nil {
		return "not read"
	}
	if res.Screen.Cols != start.Cols || res.Screen.Rows != start.Rows {
		return fmt.Sprintf("the session is %dx%d", res.Screen.Cols, res.Screen.Rows)
	}
	var differ []string
	for _, r := range diffRows(before, rowsOf(*res.Screen)) {
		if !slices.Contains(own, r) {
			differ = append(differ, strconv.Itoa(r))
		}
	}
	if len(differ) == 0 {
		return "same"
	}
	return "differs in rows " + strings.Join(differ, ", ")
}

// asciiLower lowers ASCII letters only, so byte offsets stay those of the original text.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
