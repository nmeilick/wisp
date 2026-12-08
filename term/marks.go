package term

import (
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Shell marks (OSC 133): where the shell's primary prompt waits, the commands it ran, and how they ended, as the
// marks it prints say. Marks are taken as they come; nothing checks who printed them.

// maxCommandLine caps a command line in its record.
const maxCommandLine = 4096

// commandSpanRows bounds how many rows of a command's output are formatted: a longer output keeps its first
// commandHeadRows and its last rows up to the bound.
const (
	commandSpanRows = 4096
	commandHeadRows = 512
)

type marks struct {
	maxCommands, head, tail int

	shell api.ShellState
	// promptSeq counts primary prompts (B); promptAtSeq, promptAt, and promptInput are the seq, time, and input_seq
	// of the latest one.
	promptSeq   uint64
	promptAtSeq uint64
	promptAt    time.Time
	promptInput uint64
	primary     bool
	prompting   bool // a primary prompt started (OSC 133 A or B) and no command since
	lastExit    *int

	// inputAt and outputAt follow where the command line (B) and its output (C) start, on the primary screen.
	inputAt, outputAt       *vt.Ref
	inputAfter, outputAfter bool
	line                    string
	started                 time.Time
	startSeq                uint64
	dir                     string
	count                   uint64
	endedAtSeq              uint64
	endedAt                 time.Time
	endedInput              uint64
	commands                []api.Command
	paused                  bool   // the session's assistants are paused
	pauses                  uint64 // counts pauses, so a command that ran during one ends with Paused set
	startPauses             uint64 // pauses when the marked command started
	by                      string // who sent the latest input before the marked command started
	assistant               bool

	guess guess
}

func (m *marks) init(o Options) {
	m.maxCommands, m.head, m.tail = o.MaxCommands, o.CommandHead, o.CommandTail
	m.shell = api.ShellUnknown
	m.primary = true
}

func (m *marks) unplace() {
	unplaceRef(&m.inputAt)
	unplaceRef(&m.outputAt)
	unplaceRef(&m.guess.at)
}

func unplaceRef(r **vt.Ref) {
	if *r != nil {
		(*r).Close()
		*r = nil
	}
}

// reset forgets the prompt and command in progress after a full reset; records stay.
func (m *marks) reset() {
	m.unplace()
	m.shell = api.ShellUnknown
	m.primary = true
	m.prompting = false
	m.line = ""
	m.guess.phase, m.guess.typed, m.guess.edited = guessIdle, m.guess.typed[:0], false
}

// semantic takes one OSC 133 event after the engine applied it.
func (t *Terminal) semantic(e vt.SemanticPromptEvent) {
	m := &t.marks
	now := t.now()
	t.guessYield()
	switch e.Kind {
	case vt.SemanticPromptStart:
		m.primary = e.PromptKind == vt.PromptPrimary
		m.prompting = m.prompting || m.primary
		unplaceRef(&m.inputAt)
		if m.shell == api.ShellRunning {
			t.finishCommand(nil, now)
		}
		if m.primary && m.shell != api.ShellUnknown {
			m.shell = api.ShellUnknown
			t.markShell()
		}
	case vt.SemanticInputStart:
		if !m.primary {
			if m.shell != api.ShellUnknown {
				m.shell = api.ShellUnknown
				t.markShell()
			}
			unplaceRef(&m.inputAt)
			return
		}
		m.shell = api.ShellPrompt
		m.prompting = true
		m.promptSeq++
		m.promptAtSeq = t.seq + 1
		m.promptAt = now
		m.promptInput = t.input.seq
		m.inputAt, m.inputAfter = t.placeAtCursor(m.inputAt)
		t.markShell()
		t.emit(CommandBoundary{Mark: api.CommandMark{Phase: api.CommandPrompt, At: now}})
	case vt.SemanticOutputStart:
		if m.shell == api.ShellRunning {
			t.finishCommand(nil, now)
		}
		m.shell = api.ShellRunning
		m.prompting = false
		switch {
		case e.Command != "":
			m.line = cutStart(e.Command, maxCommandLine)
		case m.inputAt != nil:
			m.line, _ = t.textFrom(m.inputAt, m.inputAfter, maxCommandLine, 0)
		default:
			m.line = ""
		}
		unplaceRef(&m.inputAt)
		m.started = now
		m.startSeq = t.seq + 1
		m.startPauses = m.pauses
		m.by, m.assistant = t.input.by, t.input.assistant
		m.dir = ""
		if t.dir != nil {
			m.dir = t.dir.Path
		}
		m.outputAt, m.outputAfter = t.placeAtCursor(m.outputAt)
		t.markShell()
		t.emit(CommandBoundary{Mark: api.CommandMark{Phase: api.CommandStart, N: m.count + 1, Line: m.line, At: now}})
	case vt.SemanticCommandEnd:
		if m.shell != api.ShellRunning {
			return
		}
		var code *int
		if e.HasExitCode {
			c := int(e.ExitCode)
			code = &c
		}
		t.finishCommand(code, now)
	}
}

func (t *Terminal) markShell() {
	t.bump = true
	t.sections.add(api.SectionShell)
}

// finishCommand records the running command as ended.
func (t *Terminal) finishCommand(code *int, now time.Time) {
	m := &t.marks
	m.shell = api.ShellUnknown
	m.lastExit = code
	head, tail, cut := t.commandOutput()
	unplaceRef(&m.outputAt)
	m.count++
	m.endedAtSeq = t.seq + 1
	m.endedAt = now
	m.endedInput = t.input.seq
	c := api.Command{
		N: m.count, Line: m.line, Exit: clonePtr(code), StartSeq: m.startSeq, EndSeq: t.seq + 1,
		Started: m.started, Ended: now, Duration: api.Duration(now.Sub(m.started)), Dir: m.dir,
		Head: head, Tail: tail, Cut: cut, Paused: m.pauses != m.startPauses, By: m.by, Assistant: m.assistant,
	}
	m.line = ""
	t.emit(CommandBoundary{Mark: api.CommandMark{Phase: api.CommandEnd, N: c.N, Exit: clonePtr(code), At: now}})
	t.addCommand(c)
}

// addCommand keeps a finished record and reports it.
func (t *Terminal) addCommand(c api.Command) {
	m := &t.marks
	c.Paused = c.Paused || m.paused
	m.commands = append(m.commands, c)
	if len(m.commands) > m.maxCommands {
		m.commands = append(m.commands[:0:0], m.commands[len(m.commands)-m.maxCommands:]...)
	}
	t.markShell()
	t.emit(CommandEnded{Command: c})
}

// placeAtCursor moves (or creates) a reference to the cursor's cell on the primary screen; after reports that the
// cursor waits to wrap, so the text starts on the next row.
func (t *Terminal) placeAtCursor(r *vt.Ref) (*vt.Ref, bool) {
	unplaceRef(&r)
	if t.vt.ActiveScreen() != vt.ScreenPrimary {
		return nil, false
	}
	c := t.vt.Cursor()
	ref, err := t.vt.Track(vt.Point{Space: vt.SpaceActive, X: c.X, Y: uint32(c.Y)})
	if err != nil {
		return nil, false
	}
	return ref, c.PendingWrap
}

// textFrom returns the text from the reference to the cursor, soft wraps joined, at most head bytes of its start
// and tail bytes of its end; cut reports what was left out.
func (t *Terminal) textFrom(r *vt.Ref, after bool, head, tail int) (string, bool) {
	h, tl, cut := t.spanText(r, after, false, head, tail)
	if tl != "" {
		return h + tl, true
	}
	return h, cut
}

// commandOutput returns the head and tail of the running command's output.
func (t *Terminal) commandOutput() (head, tail string, cut bool) {
	m := &t.marks
	if m.outputAt == nil {
		return "", "", false
	}
	return t.spanText(m.outputAt, m.outputAfter, false, m.head, m.tail)
}

// spanText formats the primary screen from r to the cursor, or with aboveCursor to the end of the row above the
// cursor's row. Output that fits head+tail is all in head.
func (t *Terminal) spanText(r *vt.Ref, after, aboveCursor bool, head, tail int) (string, string, bool) {
	if t.vt.ActiveScreen() != vt.ScreenPrimary {
		return "", "", false
	}
	cut := false
	var start vt.Point
	if p, ok := r.Point(vt.SpaceScreen); ok && r.Valid() {
		start = p
		if after {
			start.X, start.Y = 0, start.Y+1
		}
	} else {
		start, cut = vt.Point{Space: vt.SpaceScreen}, true
	}
	cols, _ := t.vt.Size()
	c := t.vt.Cursor()
	end := vt.Point{Space: vt.SpaceScreen, X: c.X, Y: uint32(t.vt.ScrollbackRows()) + uint32(c.Y)}
	if aboveCursor {
		end.X = 0
	}
	if c.PendingWrap && !aboveCursor {
		// The cursor's cell holds the last printed character.
	} else if end.X > 0 {
		end.X--
	} else if end.Y > 0 {
		end.X, end.Y = cols-1, end.Y-1
	} else {
		return "", "", cut
	}
	if end.Y < start.Y || (end.Y == start.Y && end.X < start.X) {
		return "", "", cut
	}
	format := func(a, b vt.Point) string {
		out, err := t.vt.Format(vt.FormatOptions{Format: vt.FormatPlain, Unwrap: true, Selection: &vt.Selection{Start: a, End: b}})
		if err != nil {
			return ""
		}
		return string(out)
	}
	var text string
	if end.Y-start.Y < commandSpanRows {
		text = format(start, end)
	} else {
		cut = true
		mid := vt.Point{Space: vt.SpaceScreen, X: cols - 1, Y: start.Y + commandHeadRows - 1}
		from := vt.Point{Space: vt.SpaceScreen, Y: end.Y - (commandSpanRows - commandHeadRows) + 1}
		h := format(start, mid)
		tl := format(from, end)
		return cutStart(h, head), cutEnd(tl, tail), true
	}
	if len(text) <= head+tail {
		return text, "", cut
	}
	return cutStart(text, head), cutEnd(text, tail), true
}

// cutStart returns the longest start of s of at most n bytes that ends on a character boundary.
func cutStart(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// cutEnd returns the longest end of s of at most n bytes that starts on a character boundary.
func cutEnd(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// SetPaused says whether the session's assistants are paused: commands that run during a pause end with Paused set.
// A change takes a seq, so a status read before it never looks newer than one after it.
func (t *Terminal) SetPaused(on bool) {
	if t.marks.paused == on {
		return
	}
	t.stateCall(func() {
		t.marks.paused = on
		if on {
			t.marks.pauses++
		}
		t.bump = true
	})
}

// Commands returns at most last of the newest command records numbered above after, oldest first; last zero means
// all that are kept.
func (t *Terminal) Commands(last int, after uint64) []api.Command {
	var out []api.Command
	for _, c := range t.marks.commands {
		if c.N > after {
			out = append(out, c)
		}
	}
	if last > 0 && len(out) > last {
		out = out[len(out)-last:]
	}
	return append([]api.Command(nil), out...)
}
