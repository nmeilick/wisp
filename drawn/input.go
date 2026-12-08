package drawn

import (
	"bytes"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nmeilick/wisp/compose"
)

// eventKind says what a unit of the person's input is.
type eventKind uint8

const (
	evKey    eventKind = iota // a key press: name (when it has one) and the bytes the terminal sent
	evPaste                   // a bracketed paste: its text
	evMouse                   // an SGR mouse report
	evFocus                   // focus in or out
	evReport                  // a cursor position report
	evReply                   // the terminal's reply to a capability query (raw); never a key, never passed on
)

// event is one unit of the person's input.
type event struct {
	kind eventKind
	// key is the key's name as extensions and the launcher see it ("Enter", "Ctrl-C", "S-Tab", "q"); empty for a
	// sequence that names none, such as Alt with a character.
	key string
	// raw is what the terminal sent for a key, a mouse or focus report, passed on as is.
	raw   []byte
	paste string
	mouse mouseEvent
	focus bool // focus in
	row   int  // cursor report, from 1
	col   int
	// release reports a key's release, which only the kitty keyboard protocol reports.
	release bool
	// alt names a key pressed with Alt (see altKey), which key leaves unnamed; extensions may bind it.
	alt string
}

// mouseEvent is an SGR mouse report in window cells, counted from 0.
type mouseEvent struct {
	button  int // 0 left, 1 middle, 2 right, 3 none (motion), 64.. wheel, 128.. buttons 8 and up
	release bool
	motion  bool
	shift   bool
	alt     bool
	ctrl    bool
	x, y    int
}

// wheel reports whether the report is a wheel turn.
func (m mouseEvent) wheel() bool { return m.button >= 64 && m.button < 128 }

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
	// maxPaste bounds one paste; the rest is dropped.
	maxPaste = 1 << 20
)

// decoder splits the bytes a terminal sends into events. It keeps an incomplete sequence until more bytes come, or
// until flush says no more are coming (a lone Esc).
type decoder struct {
	buf     []byte
	inPaste bool
	paste   []byte
}

// feed adds bytes and returns the complete events.
func (d *decoder) feed(p []byte) []event {
	d.buf = append(d.buf, p...)
	var out []event
	for len(d.buf) > 0 {
		if d.inPaste {
			i := bytes.Index(d.buf, []byte(pasteEnd))
			if i < 0 {
				// Keep a possible start of the end marker.
				keep := min(len(d.buf), len(pasteEnd)-1)
				d.addPaste(d.buf[:len(d.buf)-keep])
				d.buf = append(d.buf[:0], d.buf[len(d.buf)-keep:]...)
				return out
			}
			d.addPaste(d.buf[:i])
			d.buf = d.buf[i+len(pasteEnd):]
			d.inPaste = false
			out = append(out, event{kind: evPaste, paste: string(d.paste)})
			d.paste = d.paste[:0]
			continue
		}
		// Replies to capability queries are taken out wherever they come, late ones too, so no program sees them.
		if n, partial := compose.ScanReply(d.buf); n > 0 {
			out = append(out, event{kind: evReply, raw: bytes.Clone(d.buf[:n])})
			d.buf = d.buf[n:]
			continue
		} else if partial {
			break
		}
		ev, n := parseOne(d.buf, false)
		if n == 0 {
			break
		}
		d.buf = d.buf[n:]
		if ev.kind == evPaste {
			d.inPaste = true
			continue
		}
		out = append(out, ev)
	}
	if len(d.buf) == 0 {
		d.buf = nil
	}
	return out
}

func (d *decoder) addPaste(p []byte) {
	room := maxPaste - len(d.paste)
	if room > 0 {
		d.paste = append(d.paste, p[:min(len(p), room)]...)
	}
}

// replyWait is how long the start of a capability reply waits for its rest before it counts as keys: longer than a
// lone Esc, since a reply cut by the link may come in two parts.
const replyWait = 500 * time.Millisecond

// wait returns how long what waits may wait for the rest of its sequence.
func (d *decoder) wait() time.Duration {
	if n, partial := compose.ScanReply(d.buf); n == 0 && partial && len(d.buf) > 2 {
		return replyWait
	}
	return escWait
}

// pending reports whether bytes wait for the rest of their sequence.
func (d *decoder) pending() bool { return len(d.buf) > 0 && !d.inPaste }

// flush takes what waits as complete: a lone Esc, or Alt-Esc, or the bytes of a cut-off sequence as keys.
func (d *decoder) flush() []event {
	var out []event
	for len(d.buf) > 0 && !d.inPaste {
		ev, n := parseOne(d.buf, true)
		if n == 0 {
			n = 1
			ev = event{kind: evKey, raw: []byte{d.buf[0]}}
		}
		d.buf = d.buf[n:]
		out = append(out, ev)
	}
	if len(d.buf) == 0 {
		d.buf = nil
	}
	return out
}

// parseOne parses the event at the start of b and returns it with its length; 0 when b holds only part of it. With
// final set, an Esc that may start a sequence is taken as the Esc key.
func parseOne(b []byte, final bool) (event, int) {
	c := b[0]
	if c != 0x1b {
		if c < 0x80 {
			return keyEvent(b[:1]), 1
		}
		if !utf8.FullRune(b) && !final {
			return event{}, 0
		}
		_, n := utf8.DecodeRune(b)
		return keyEvent(b[:n]), n
	}
	if len(b) == 1 {
		if !final {
			return event{}, 0
		}
		return keyEvent(b[:1]), 1
	}
	switch b[1] {
	case '[':
		return parseCSI(b, final)
	case 'O':
		if len(b) < 3 {
			if !final {
				return event{}, 0
			}
			return keyEvent(b[:2]), 2 // Alt-O
		}
		return keyEvent(b[:3]), 3
	case 0x1b:
		// Esc Esc: Alt-Esc, or Esc before a sequence; take the first as Esc.
		return keyEvent(b[:1]), 1
	}
	// Alt with a character or a control key.
	if b[1] >= 0x80 {
		if !utf8.FullRune(b[1:]) && !final {
			return event{}, 0
		}
		_, n := utf8.DecodeRune(b[1:])
		return keyEvent(b[:1+n]), 1 + n
	}
	return keyEvent(b[:2]), 2
}

// parseCSI parses ESC [ params final.
func parseCSI(b []byte, final bool) (event, int) {
	i := 2
	for i < len(b) && b[i] >= 0x20 && b[i] <= 0x3f {
		i++
	}
	if i >= len(b) {
		if final || i > 64 {
			return keyEvent(b[:2]), 2
		}
		return event{}, 0
	}
	if b[i] < 0x40 || b[i] > 0x7e {
		// Not a CSI sequence after all: Alt-[.
		return keyEvent(b[:2]), 2
	}
	seq := b[:i+1]
	params := string(b[2:i])
	switch fin := b[i]; {
	case string(seq) == pasteStart:
		return event{kind: evPaste}, len(seq)
	case fin == 'I' && params == "":
		return event{kind: evFocus, focus: true, raw: seq}, len(seq)
	case fin == 'O' && params == "":
		return event{kind: evFocus, raw: seq}, len(seq)
	case (fin == 'M' || fin == 'm') && strings.HasPrefix(params, "<"):
		if m, ok := parseSGRMouse(params[1:], fin == 'm'); ok {
			return event{kind: evMouse, mouse: m, raw: seq}, len(seq)
		}
	case fin == 'R' && strings.Contains(params, ";") && !strings.HasPrefix(params, "1;"):
		// A cursor position report; CSI 1;m R is F3 with modifiers, so a report on row 1 is never asked for.
		r, c, ok := twoInts(params)
		if ok {
			return event{kind: evReport, row: r, col: c, raw: seq}, len(seq)
		}
	}
	return keyEvent(seq), len(seq)
}

func parseSGRMouse(p string, release bool) (mouseEvent, bool) {
	parts := strings.Split(p, ";")
	if len(parts) != 3 {
		return mouseEvent{}, false
	}
	var n [3]int
	for i, s := range parts {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return mouseEvent{}, false
		}
		n[i] = v
	}
	cb := n[0]
	m := mouseEvent{
		release: release, shift: cb&4 != 0, alt: cb&8 != 0, ctrl: cb&16 != 0, motion: cb&32 != 0,
		button: cb &^ (4 | 8 | 16 | 32), x: max(n[1]-1, 0), y: max(n[2]-1, 0),
	}
	return m, true
}

func twoInts(p string) (int, int, bool) {
	a, b, ok := strings.Cut(p, ";")
	if !ok {
		return 0, 0, false
	}
	x, err1 := strconv.Atoi(a)
	y, err2 := strconv.Atoi(b)
	return x, y, err1 == nil && err2 == nil && x > 0 && y > 0
}

func keyEvent(raw []byte) event {
	if name, release, ok := kittyKey(raw); ok {
		return event{kind: evKey, key: name, raw: raw, release: release, alt: altKey(raw)}
	}
	return event{kind: evKey, key: keyName(raw), raw: raw, alt: altKey(raw)}
}

// kittyKey names a key in the kitty keyboard protocol's forms, CSI code[:alternates];mods[:event][;text] u and the
// legacy finals with an event type, as keyName names the legacy ones. It reports a release, and false for a sequence
// in neither form.
func kittyKey(raw []byte) (string, bool, bool) {
	if len(raw) < 4 || raw[0] != 0x1b || raw[1] != '[' {
		return "", false, false
	}
	fin := raw[len(raw)-1]
	params := string(raw[2 : len(raw)-1])
	if fin != 'u' && !strings.Contains(params, ":") {
		return "", false, false
	}
	fields := strings.Split(params, ";")
	codeText, _, _ := strings.Cut(fields[0], ":")
	mods, kind := 1, 1
	if len(fields) > 1 {
		m, e, _ := strings.Cut(fields[1], ":")
		if v, err := strconv.Atoi(m); err == nil && v >= 1 {
			mods = v
		}
		if v, err := strconv.Atoi(e); err == nil {
			kind = v
		}
	}
	release := kind == 3
	bits := (mods - 1) &^ (64 | 128) // Caps Lock and Num Lock do not change the key
	shift, ctrl := bits&1 != 0, bits&4 != 0
	other := bits&^(1|4) != 0
	if fin != 'u' {
		if bits != 0 {
			return "", release, true
		}
		return csiKeyName([]byte("\x1b[" + codeText + string(fin))), release, true
	}
	code, err := strconv.Atoi(codeText)
	if err != nil || code < 0 || code > unicode.MaxRune {
		return "", release, true
	}
	r := rune(code)
	switch {
	case other:
		return "", release, true
	case ctrl && !shift:
		if r >= 'a' && r <= 'z' || r >= '@' && r <= '_' {
			return "Ctrl-" + string(unicode.ToUpper(r)), release, true
		}
		return "", release, true
	case ctrl:
		return "", release, true
	case shift && r == '\t':
		return "S-Tab", release, true
	}
	switch r {
	case '\r':
		return "Enter", release, true
	case 0x1b:
		return "Esc", release, true
	case '\t':
		return "Tab", release, true
	case 0x7f:
		return "Backspace", release, true
	case ' ':
		return "Space", release, true
	}
	if r > ' ' && r != 0x7f && r < 0xe000 && unicode.IsPrint(r) {
		if shift {
			r = unicode.ToUpper(r)
		}
		return string(r), release, true
	}
	return "", release, true
}

// keyName returns the name of the key a terminal sent as raw, in the names extensions and the launcher use: "Enter",
// "Esc", "Tab", "S-Tab", "Backspace", "Up", "Down", "Left", "Right", "Home", "End", "Insert", "Delete", "PgUp",
// "PgDn", "F1" to "F12", "Space", "Ctrl-X" for control keys, and printable characters as themselves. Sequences with
// modifiers other than Shift-Tab, and Alt with a key, have no name.
func keyName(raw []byte) string {
	s := string(raw)
	switch s {
	case "\r", "\n", "\x1b[13u", "\x1bOM":
		return "Enter"
	case "\x1b", "\x1b[27u":
		return "Esc"
	case "\t", "\x1b[9u":
		return "Tab"
	case "\x1b[Z":
		return "S-Tab"
	case "\x7f", "\x08", "\x1b[127u":
		return "Backspace"
	case " ":
		return "Space"
	}
	if len(raw) == 1 && (raw[0] < 0x20) {
		return "Ctrl-" + string(rune(raw[0]+'@'))
	}
	if len(raw) >= 3 && raw[0] == 0x1b && (raw[1] == '[' || raw[1] == 'O') {
		if n := csiKeyName(raw); n != "" {
			return n
		}
		return ""
	}
	if raw[0] == 0x1b {
		return ""
	}
	if r, n := utf8.DecodeRune(raw); n == len(raw) && r != utf8.RuneError && r >= 0x20 {
		return s
	}
	return ""
}

// altKey names a key pressed with Alt in the notation extensions bind ("M-x", "C-M-x", "M-enter", "M-S-up"), from
// the Esc prefix, the kitty keyboard protocol (CSI code;mods u), xterm's modifier parameter (CSI 1;mods A), and
// modifyOtherKeys (CSI 27;mods;code ~); "" for a key without Alt or with Super, Hyper, or Meta. A release names its
// key too, so the view can swallow the release of a key it took.
func altKey(raw []byte) string {
	if len(raw) < 2 || raw[0] != 0x1b {
		return ""
	}
	if (raw[1] == '[' || raw[1] == 'O') && len(raw) > 2 {
		if raw[1] == '[' {
			return altCSI(raw)
		}
		return "" // SS3 carries no modifiers
	}
	// Esc before a character, or before a control key, is Alt with it.
	r, n := utf8.DecodeRune(raw[1:])
	if n != len(raw)-1 || r == utf8.RuneError {
		return ""
	}
	switch {
	case r == '\r':
		return "M-enter"
	case r == '\t':
		return "M-tab"
	case r == 0x7f, r == 0x08:
		return "M-backspace"
	case r == ' ':
		return "M-space"
	case r >= 1 && r <= 26:
		return "C-M-" + string(r+'a'-1)
	case r > ' ' && unicode.IsPrint(r):
		return "M-" + string(r)
	}
	return ""
}

// altCSI is altKey for a CSI sequence.
func altCSI(raw []byte) string {
	fin := raw[len(raw)-1]
	fields := strings.Split(string(raw[2:len(raw)-1]), ";")
	var mods, code, shifted, name string
	switch {
	case fin == 'u' && len(fields) >= 2:
		// code[:shifted[:base]]: the shifted key, when the terminal reports it, is what Shift made of the key.
		alts := strings.Split(fields[0], ":")
		code = alts[0]
		if len(alts) > 1 {
			shifted = alts[1]
		}
		mods = fields[1]
	case fin == '~' && len(fields) == 3 && fields[0] == "27":
		// modifyOtherKeys reports the character Shift already made.
		mods, code, shifted = fields[1], fields[2], fields[2]
	case len(fields) == 2:
		mods = fields[1]
		name = strings.ToLower(csiKeyName([]byte("\x1b[" + fields[0] + string(fin))))
		if name == "" {
			return ""
		}
	default:
		return ""
	}
	mods, _, _ = strings.Cut(mods, ":")
	m, err := strconv.Atoi(mods)
	if err != nil || m < 1 {
		return ""
	}
	bits := (m - 1) &^ (64 | 128) // Caps Lock and Num Lock do not change the key
	if bits&2 == 0 || bits&^(1|2|4) != 0 {
		return ""
	}
	shift, ctrl := bits&1 != 0, bits&4 != 0
	if name == "" {
		c, err := strconv.Atoi(code)
		if err != nil || c < 0 || c > unicode.MaxRune {
			return ""
		}
		switch r := rune(c); {
		case r == '\r':
			name = "enter"
		case r == '\t':
			name = "tab"
		case r == 0x7f:
			name = "backspace"
		case r == 0x1b:
			name = "escape"
		case r == ' ':
			name = "space"
		case r > ' ' && r < 0xe000 && unicode.IsPrint(r):
			switch sc, err := strconv.Atoi(shifted); {
			case shift && unicode.IsLetter(r) && !ctrl:
				r, shift = unicode.ToUpper(r), false
			case shift && !unicode.IsLetter(r) && err == nil && sc > ' ' && sc < 0xe000 && unicode.IsPrint(rune(sc)):
				// Alt-Shift-1 is M-!, as the Esc prefix sends it, wherever the terminal reports the shifted key.
				r, shift = rune(sc), false
			}
			name = string(r)
		default:
			return ""
		}
	}
	prefix := "M-"
	if ctrl {
		prefix = "C-" + prefix
	}
	if shift {
		prefix += "S-"
	}
	return prefix + name
}

// csiKeyName names the cursor, editing, and function keys in their legacy, xterm, and SS3 forms without modifiers
// (a modifier parameter of 1 counts as none).
func csiKeyName(raw []byte) string {
	fin := raw[len(raw)-1]
	params := string(raw[2 : len(raw)-1])
	if raw[1] == 'O' {
		params = ""
	}
	first, mod, _ := strings.Cut(params, ";")
	if mod != "" && mod != "1" {
		return ""
	}
	switch fin {
	case 'A':
		return noParam(first, "Up")
	case 'B':
		return noParam(first, "Down")
	case 'C':
		return noParam(first, "Right")
	case 'D':
		return noParam(first, "Left")
	case 'H':
		return noParam(first, "Home")
	case 'F':
		return noParam(first, "End")
	case 'P', 'Q', 'R', 'S':
		if first == "" || first == "1" {
			return "F" + strconv.Itoa(int(fin-'P')+1)
		}
	case '~':
		switch first {
		case "1", "7":
			return "Home"
		case "4", "8":
			return "End"
		case "2":
			return "Insert"
		case "3":
			return "Delete"
		case "5":
			return "PgUp"
		case "6":
			return "PgDn"
		case "11", "12", "13", "14":
			return "F" + strconv.Itoa(int(first[1]-'0'))
		case "15":
			return "F5"
		case "17", "18", "19", "20", "21":
			n, _ := strconv.Atoi(first)
			return "F" + strconv.Itoa(n-11)
		case "23", "24":
			n, _ := strconv.Atoi(first)
			return "F" + strconv.Itoa(n-12)
		}
	}
	return ""
}

func noParam(first, name string) string {
	if first == "" || first == "1" {
		return name
	}
	return ""
}

// parseKeySpec turns the way people write a key ("Ctrl-q", "^Q", "C-q", "<C-q>", "F12", or one character) into the
// key name keyName gives it. The second result is false for a key that cannot be the detach key.
func parseKeySpec(s string) (string, bool) {
	t := strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
	if t == "" {
		return "", false
	}
	var rest string
	switch {
	case len(t) == 2 && t[0] == '^':
		rest = t[1:]
	case strings.HasPrefix(strings.ToLower(t), "ctrl-") && len(t) > 5:
		rest = t[5:]
	case strings.HasPrefix(strings.ToLower(t), "c-") && len(t) > 2:
		rest = t[2:]
	default:
		if n := strings.ToUpper(t); len(n) >= 2 && n[0] == 'F' {
			if v, err := strconv.Atoi(n[1:]); err == nil && v >= 1 && v <= 12 {
				return n, true
			}
		}
		if r, n := utf8.DecodeRuneInString(t); n == len(t) && r > 0x20 && r != 0x7f {
			return t, true
		}
		return "", false
	}
	if len(rest) != 1 {
		return "", false
	}
	c := rest[0]
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	if c < '@' || c > '_' {
		if c == '?' {
			return "Backspace", true
		}
		return "", false
	}
	switch c {
	case 'I':
		return "Tab", true
	case 'M', 'J':
		return "Enter", true
	case '[':
		return "Esc", true
	case 'H':
		return "Backspace", true
	}
	return "Ctrl-" + string(rune(c)), true
}
