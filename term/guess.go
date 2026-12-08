package term

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Guessed command records. A shell without integration prints no OSC 133 marks, so its commands are guessed: a
// command is the line typed at a prompt-looking line, up to the next prompt-looking line. Guessing pauses while the
// shell marks its prompt and while a marked command runs, so a command is recorded either from marks or guessed,
// never both; records say which with Guessed.

// promptChars are the characters a prompt-looking line ends with, before one space.
const promptChars = "$#%>❯➜»λ›"

// maxPromptBytes bounds the text of a row that can look like a prompt.
const maxPromptBytes = 512

type guessPhase uint8

const (
	guessIdle    guessPhase = iota
	guessPrompt             // the cursor waits at a prompt-looking line
	guessRunning            // a typed line was entered; it runs until the next prompt-looking line
)

type guess struct {
	phase guessPhase
	// at follows where typing started on the prompt-looking line; while a command runs, its output starts on the
	// row after it.
	at      *vt.Ref
	after   bool
	input   uint64 // input_seq when the prompt was placed
	typed   []rune // the line as typed, with the simple editing keys applied
	edited  bool   // a key changed the line in a way only the screen shows (arrows, completion, history)
	line    string
	started time.Time
	start   uint64
	pauses  uint64 // marks.pauses when the command started
	dir     string
	by      string // who typed the Enter that started the command
	assist  bool
}

// marked reports whether the shell marks its prompt or a marked command runs, which pauses guessing: a guessed
// record inside a marked command would take the number its start mark announced.
func (m *marks) marked() bool { return m.shell != api.ShellUnknown || m.prompting }

// Typed takes text about to be written to the program's input, after Input recorded it, to guess command records
// when the shell prints no marks. Call it before the write, so the program's answer comes after it. Text typed while input is hidden is ignored, and the session leaves secret steps out.
func (t *Terminal) Typed(p []byte) {
	if len(p) == 0 || t.usable() != nil {
		return
	}
	g := &t.marks.guess
	if t.marks.marked() || t.hiddenNow() {
		if g.phase == guessPrompt {
			t.guessIdle()
		}
		return
	}
	if g.phase != guessPrompt {
		return
	}
	t.stateCall(func() { t.guessKeys(p) })
}

func (t *Terminal) hiddenNow() bool { return t.hidden != nil && *t.hidden }

// guessKeys applies typed bytes to the line at a prompt-looking line; Enter starts the command.
func (t *Terminal) guessKeys(p []byte) {
	g := &t.marks.guess
	for len(p) > 0 && g.phase == guessPrompt {
		r, n := utf8.DecodeRune(p)
		p = p[n:]
		switch {
		case r == '\r' || r == '\n':
			t.guessEnter()
		case r == 0x03 || r == 0x04: // ^C, ^D: the line is dropped or the shell ends
			t.guessIdle()
		case r == 0x7f || r == 0x08:
			if len(g.typed) > 0 {
				g.typed = g.typed[:len(g.typed)-1]
			}
		case r == 0x15: // ^U
			g.typed = g.typed[:0]
		case r == 0x17: // ^W
			i := len(g.typed)
			for i > 0 && g.typed[i-1] == ' ' {
				i--
			}
			for i > 0 && g.typed[i-1] != ' ' {
				i--
			}
			g.typed = g.typed[:i]
		case r < 0x20 || r == utf8.RuneError:
			// Tab, escape sequences, and other keys edit the line in ways only the screen shows.
			g.edited = true
		default:
			if len(g.typed) < maxCommandLine {
				g.typed = append(g.typed, r)
			}
		}
	}
}

// guessEnter starts a guessed command from the line typed at the prompt; an empty line starts none.
func (t *Terminal) guessEnter() {
	g := &t.marks.guess
	line := string(g.typed)
	if g.edited {
		line, _ = t.textFrom(g.at, g.after, maxCommandLine, 0)
	}
	line = cutStart(strings.TrimSpace(line), maxCommandLine)
	if line == "" {
		t.guessIdle()
		return
	}
	now := t.now()
	g.phase = guessRunning
	g.line, g.started, g.start, g.pauses = line, now, t.seq+1, t.marks.pauses
	g.by, g.assist = t.input.by, t.input.assistant
	g.dir = ""
	if t.dir != nil {
		g.dir = t.dir.Path
	}
	// The output starts on the row after the command line.
	g.after = true
}

// guessIdle forgets the prompt and the line typed at it.
func (t *Terminal) guessIdle() {
	g := &t.marks.guess
	unplaceRef(&g.at)
	g.phase, g.typed, g.edited, g.line = guessIdle, g.typed[:0], false, ""
}

// guessOutput looks at the screen after output settled: a prompt-looking line ends the guessed command that runs
// and waits for the next one.
func (t *Terminal) guessOutput() {
	m := &t.marks
	g := &m.guess
	if m.marked() || !t.promptLike() {
		return
	}
	if g.phase == guessRunning {
		t.finishGuess(true)
	}
	// A prompt redrawn before anyone typed moves; once typing started, the line it shows may look like a prompt too.
	if g.phase == guessIdle || g.input == t.input.seq {
		g.at, g.after = t.placeAtCursor(g.at)
		if g.at == nil {
			t.guessIdle()
			return
		}
		g.phase, g.input, g.typed, g.edited = guessPrompt, t.input.seq, g.typed[:0], false
	}
}

// guessYield ends guessing when the shell starts marking its prompt: a guessed command that runs ended there.
func (t *Terminal) guessYield() {
	if t.marks.guess.phase == guessRunning {
		t.finishGuess(false)
	}
	t.guessIdle()
}

// finishGuess records the guessed command that runs. At a prompt its output ends before the prompt's row.
func (t *Terminal) finishGuess(atPrompt bool) {
	m := &t.marks
	g := &m.guess
	head, tail, cut := t.spanText(g.at, g.after, atPrompt, m.head, m.tail)
	now := t.now()
	m.count++
	// A guessed record has no exit code, so the shell section's last exit, which is the latest record's, has none.
	m.lastExit = nil
	c := api.Command{
		N: m.count, Line: g.line, StartSeq: g.start, EndSeq: t.seq + 1, Started: g.started, Ended: now,
		Duration: api.Duration(now.Sub(g.started)), Dir: g.dir, Head: head, Tail: tail, Cut: cut, Guessed: true,
		Paused: m.pauses != g.pauses, By: g.by, Assistant: g.assist,
	}
	t.guessIdle()
	t.addCommand(c)
}

// promptLike reports whether the cursor waits at the end of a prompt-looking line on the primary screen: the row's
// text ends with a prompt character and the cursor stands one space after it (or right after a '>', as cmd.exe
// prompts end).
func (t *Terminal) promptLike() bool {
	if t.tr.screen != vt.ScreenPrimary || t.hiddenNow() {
		return false
	}
	c := t.vt.Cursor()
	if c.PendingWrap || int(c.Y) >= len(t.tr.rows) {
		return false
	}
	text := t.tr.rows[c.Y].text
	if text == "" || len(text) > maxPromptBytes {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	if !strings.ContainsRune(promptChars, last) {
		return false
	}
	w := t.vt.StringWidth(text)
	return int(c.X) == w+1 || (last == '>' && int(c.X) == w)
}
