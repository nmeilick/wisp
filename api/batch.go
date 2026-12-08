package api

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Batch is one input request: steps typed in order while the batch holds the session's write lock, so no other input
// lands in between. Guards are checked under that lock before the first byte. Keys and mouse events are encoded when
// their step runs, against the terminal's modes at that moment. The batch answers once, with its input_seq; a client
// that wants to see the effect waits with AfterInput.
//
// A batch contains no condition waits: holding the write lock across an open-ended wait would starve attached
// writers. A client that needs "type, wait, type" chains batches and keeps them atomic with Require.InputSeq.
type Batch struct {
	Steps   []Step  `json:"steps"`
	Require Require `json:"require,omitzero"`
	// Assistant marks the batch as an assistant's input: before its first step it waits for people as the session's
	// Policy.Assistant says, and fails with guard "assistant" when they do not finish in time (feature assistant).
	Assistant bool `json:"assistant,omitzero"`
	// Display marks the batch as typed on someone's behalf by a display of the session's group (an extension, or a
	// key it passes in drawn's group view): the server then applies the group's GroupPolicy.Type. Unmarked input,
	// such as the person's own typing, is judged by the principal's rights alone.
	Display bool `json:"display,omitzero"`
	// Label names who types, for the command records the input starts (Command.By), as a writer's attach label does.
	// The server sets it to the caller's principal when it is empty.
	Label string `json:"label,omitzero"`
}

// Step is one input step; exactly one of its kinds is set.
type Step struct {
	// Text is written as is.
	Text string `json:"text,omitzero"`
	// Paste is written as a bracketed paste when the program enabled bracketed paste, else as is.
	Paste string `json:"paste,omitzero"`
	// Keys are key names with optional modifiers, encoded for the terminal's current keyboard modes (see ParseKey).
	Keys []string `json:"keys,omitzero"`
	// Mouse is a mouse event, encoded for the terminal's current mouse mode; dropped when the program asked for none.
	Mouse *MouseStep `json:"mouse,omitzero"`
	// Focus reports focus in or out, when the program asked for focus events.
	Focus FocusEvent `json:"focus,omitzero"`
	// Sleep pauses between steps, for programs that tell keys apart by timing (a lone Escape). The batch keeps the
	// write lock and still answers the program's terminal queries while it sleeps.
	Sleep Duration `json:"sleep_ms,omitzero"`
	// Secret, with Text or Paste, keeps the text out of recordings and live input frames.
	Secret bool `json:"secret,omitzero"`
}

// FocusEvent is a focus change.
type FocusEvent string

// Focus events.
const (
	FocusIn  FocusEvent = "in"
	FocusOut FocusEvent = "out"
)

// MouseButton names a mouse button or wheel direction.
type MouseButton string

// Mouse buttons.
const (
	MouseNone       MouseButton = "none" // motion without a button
	MouseLeft       MouseButton = "left"
	MouseMiddle     MouseButton = "middle"
	MouseRight      MouseButton = "right"
	MouseWheelUp    MouseButton = "wheel-up"
	MouseWheelDown  MouseButton = "wheel-down"
	MouseWheelLeft  MouseButton = "wheel-left"
	MouseWheelRight MouseButton = "wheel-right"
	MouseButton8    MouseButton = "8"
	MouseButton9    MouseButton = "9"
)

// MouseAction is what a mouse event does.
type MouseAction string

// Mouse actions; the zero value is press.
const (
	MousePress   MouseAction = "press"
	MouseRelease MouseAction = "release"
	MouseMotion  MouseAction = "motion"
)

// Modifier is a keyboard modifier carried by a mouse event.
type Modifier string

// Modifiers.
const (
	ModCtrl  Modifier = "ctrl"
	ModAlt   Modifier = "alt"
	ModShift Modifier = "shift"
	ModSuper Modifier = "super"
)

// MouseStep is a mouse event at a cell. X and Y count from 1 (column and row).
type MouseStep struct {
	Button MouseButton `json:"button"`
	Action MouseAction `json:"action,omitzero"`
	Mods   []Modifier  `json:"mods,omitzero"`
	X      int         `json:"x"`
	Y      int         `json:"y"`
}

// Require holds the guards of a batch. Each zero field checks nothing; a guard that fails refuses the whole batch with
// code guard and Error.Guard set to the member's name, before any byte is written.
type Require struct {
	// Unattended requires that no writer is attached.
	Unattended bool `json:"unattended,omitzero"`
	// InputSeq requires that the latest input is this one (0: no input yet), so nothing was typed in between; the
	// failure is code stale.
	InputSeq *uint64 `json:"input_seq,omitzero"`
	// HiddenInput requires that the terminal reads without echo (true) or with echo (false). It is checked right
	// before each write, not only before the first.
	HiddenInput *bool `json:"hidden_input,omitzero"`
	// AltScreen requires the alternate screen to be showing (true) or not (false).
	AltScreen *bool `json:"alt_screen,omitzero"`
	// ForegroundPgid requires this foreground process group. Like HiddenInput, it is checked right before each write.
	ForegroundPgid int `json:"foreground_pgid,omitzero"`
	// Prompt requires the shell to wait at its primary prompt with this prompt_seq, with nothing typed yet. The batch
	// must then be one paste of one line of printable text.
	Prompt uint64 `json:"prompt,omitzero"`
	// Hit requires the latest alert hit to be this one.
	Hit uint64 `json:"hit,omitzero"`
	// ReplyTo requires that no input happened since this alert hit, which the hit log still holds.
	ReplyTo uint64 `json:"reply_to,omitzero"`
	// NoBoxes requires that no box is shown over the session or starting over it (feature over).
	NoBoxes bool `json:"no_boxes,omitzero"`
}

// Validate checks the batch.
func (b Batch) Validate(l Limits) error {
	if len(b.Steps) == 0 {
		return Invalid("steps", "needs at least one step")
	}
	if len(b.Steps) > l.MaxSteps {
		return Invalid("steps", "takes at most %d steps", l.MaxSteps)
	}
	var slept Duration
	for i, s := range b.Steps {
		f := fmt.Sprintf("steps[%d]", i)
		if err := s.validate(f, l); err != nil {
			return err
		}
		slept += s.Sleep
	}
	if slept > l.MaxSleepTotal {
		return Invalid("steps", "sleeps add up to more than %d ms", l.MaxSleepTotal.Millis())
	}
	if err := checkLabel(b.Label, "label"); err != nil {
		return err
	}
	if b.Require.ForegroundPgid < 0 {
		return Invalid("require.foreground_pgid", "must be positive")
	}
	if b.Require.Prompt != 0 {
		if len(b.Steps) != 1 || b.Steps[0].Paste == "" {
			return Invalid("require.prompt", "the prompt guard takes one paste step")
		}
		if err := checkPromptLine(b.Steps[0].Paste); err != nil {
			return Invalid("steps[0].paste", "the prompt guard takes %v", err)
		}
	}
	return nil
}

func checkPromptLine(s string) error {
	if len(s) > MaxPromptPaste {
		return fmt.Errorf("at most %d bytes", MaxPromptPaste)
	}
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return fmt.Errorf("one line of printable text")
		}
	}
	return nil
}

func (s Step) validate(f string, l Limits) error {
	kinds := 0
	for _, on := range []bool{s.Text != "", s.Paste != "", len(s.Keys) > 0, s.Mouse != nil, s.Focus != "", s.Sleep != 0} {
		if on {
			kinds++
		}
	}
	if kinds != 1 {
		return Invalid(f, "a step is exactly one of text, paste, keys, mouse, focus, or sleep_ms")
	}
	if s.Secret && s.Text == "" && s.Paste == "" {
		return Invalid(f+".secret", "secret goes with text or paste")
	}
	if (s.Text != "" && !utf8.ValidString(s.Text)) || (s.Paste != "" && !utf8.ValidString(s.Paste)) {
		return Invalid(f, "text must be UTF-8")
	}
	for i, k := range s.Keys {
		if _, err := ParseKey(k); err != nil {
			return Invalid(fmt.Sprintf("%s.keys[%d]", f, i), "%v", err)
		}
	}
	if m := s.Mouse; m != nil {
		switch m.Button {
		case MouseNone, MouseLeft, MouseMiddle, MouseRight, MouseWheelUp, MouseWheelDown, MouseWheelLeft,
			MouseWheelRight, MouseButton8, MouseButton9:
		default:
			return Invalid(f+".mouse.button", "unknown button %q", m.Button)
		}
		switch m.Action {
		case "", MousePress, MouseRelease, MouseMotion:
		default:
			return Invalid(f+".mouse.action", "unknown action %q", m.Action)
		}
		for i, mod := range m.Mods {
			switch mod {
			case ModCtrl, ModAlt, ModShift, ModSuper:
			default:
				return Invalid(fmt.Sprintf("%s.mouse.mods[%d]", f, i), "unknown modifier %q", mod)
			}
		}
		if m.X < 1 || m.Y < 1 || m.X > l.MaxCols || m.Y > l.MaxRows {
			return Invalid(f+".mouse", "x and y count from 1 and must lie on the terminal")
		}
	}
	switch s.Focus {
	case "", FocusIn, FocusOut:
	default:
		return Invalid(f+".focus", "must be \"in\" or \"out\"")
	}
	if s.Sleep > l.MaxSleep {
		return Invalid(f+".sleep_ms", "must be at most %d ms", l.MaxSleep.Millis())
	}
	return nil
}

// InputResult is the answer to an input batch.
type InputResult struct {
	// InputSeq numbers this batch's input; pass it as AfterInput to wait for its effect, or as Require.InputSeq to
	// make sure nothing else was typed before the next batch.
	InputSeq uint64 `json:"input_seq"`
	// Seq is the session's seq right after the batch was written.
	Seq uint64 `json:"seq"`
}

// Key is one parsed key: a named key or a character, with modifiers.
type Key struct {
	// Name is the canonical name of a named key ("enter", "f5", "up", ...); empty for a character key.
	Name string
	// Rune is the character of a character key.
	Rune                    rune
	Ctrl, Alt, Shift, Super bool
}

// keyName returns the canonical name for an accepted key name in lowercase.
func keyName(lower string) (string, bool) {
	switch lower {
	case "enter", "return", "cr":
		return "enter", true
	case "escape", "esc":
		return "escape", true
	case "backspace", "bs":
		return "backspace", true
	case "delete", "del":
		return "delete", true
	case "insert", "ins":
		return "insert", true
	case "pageup", "pgup":
		return "pageup", true
	case "pagedown", "pgdn", "pgdown":
		return "pagedown", true
	case "tab", "space", "home", "end", "up", "down", "left", "right":
		return lower, true
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(lower, "f")); err == nil && lower[0] == 'f' && n >= 1 && n <= 25 &&
		lower == "f"+strconv.Itoa(n) {
		return lower, true
	}
	return "", false
}

// ParseKey parses one key name with optional modifier prefixes: "C-" (Ctrl), "M-" or "A-" (Alt), "S-" (Shift), and
// "D-" (Super), in any order, then a key name or a single character. Key names ignore case: enter (return, cr), tab,
// escape (esc), space, backspace (bs), delete (del), insert (ins), home, end, up, down, left, right, pageup (pgup),
// pagedown (pgdn), and f1 to f25. Examples: "enter", "C-c", "M-x", "C-S-up", "f5", "a", "-", "C--".
//
// As in vim, Ctrl with an uppercase letter means the lowercase letter; Shift must be explicit ("C-S-c").
func ParseKey(s string) (Key, error) {
	var k Key
	rest := s
	for len(rest) >= 3 && rest[1] == '-' {
		var flag *bool
		switch rest[0] {
		case 'C':
			flag = &k.Ctrl
		case 'M', 'A':
			flag = &k.Alt
		case 'S':
			flag = &k.Shift
		case 'D':
			flag = &k.Super
		}
		if flag == nil {
			break
		}
		if *flag {
			return Key{}, fmt.Errorf("key %q repeats a modifier", s)
		}
		*flag = true
		rest = rest[2:]
	}
	if rest == "" {
		return Key{}, fmt.Errorf("key %q names no key", s)
	}
	if name, ok := keyName(strings.ToLower(rest)); ok && len(rest) > 1 {
		k.Name = name
		return k, nil
	}
	r, size := utf8.DecodeRuneInString(rest)
	if size != len(rest) {
		return Key{}, fmt.Errorf("key %q is neither a key name nor a single character", s)
	}
	if r == utf8.RuneError || !unicode.IsPrint(r) {
		return Key{}, fmt.Errorf("key %q is not a printable character", s)
	}
	if k.Ctrl && !k.Shift && r >= 'A' && r <= 'Z' {
		r += 'a' - 'A'
	}
	k.Rune = r
	return k, nil
}

// String returns the key in canonical notation, such as "C-S-up" or "M-x".
func (k Key) String() string {
	var b strings.Builder
	if k.Ctrl {
		b.WriteString("C-")
	}
	if k.Alt {
		b.WriteString("M-")
	}
	if k.Shift {
		b.WriteString("S-")
	}
	if k.Super {
		b.WriteString("D-")
	}
	if k.Name != "" {
		b.WriteString(k.Name)
	} else {
		b.WriteRune(k.Rune)
	}
	return b.String()
}
