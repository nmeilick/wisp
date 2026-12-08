package drawn

import (
	"strconv"
	"strings"
	"unicode"
)

// What a session's program sends for the person's terminal itself, rather than for its screen, passes through the
// view (Options.Withhold): the bell, desktop notifications (OSC 9 and OSC 777), and clipboard writes (OSC 52), which
// the session's clipboard policy already let through to attaches. A clipboard read, a window title, and every other
// sequence stay in the session.

const (
	// maxEffectBytes bounds one passed sequence; a longer one is dropped.
	maxEffectBytes = 1 << 20
	// maxNoteBytes bounds the text of a notification.
	maxNoteBytes = 1024
	// maxEffects bounds the sequences a pane holds between frames.
	maxEffects = 64
)

// Window title: pushed when the view starts, set to the session, and popped when it ends.
const (
	titlePush = "\x1b[22;0t"
	titlePop  = "\x1b[23;0t"
)

// effectScanner finds the bell and the OSC sequences worth passing in a session's output, across chunk boundaries.
type effectScanner struct {
	state uint8
	osc   []byte
	big   bool // the OSC grew past maxEffectBytes: it is dropped
}

const (
	scanText uint8 = iota
	scanEsc
	scanCSI
	scanOSC
	scanOSCEsc
	scanString    // DCS, SOS, PM, APC: skipped up to their end
	scanStringEsc //
)

// effect is one thing a session sent for the terminal.
type effect struct {
	bell      bool
	title     string // notification title, when it gave one
	body      string // notification text
	clipboard string // OSC 52 target and data: "c;SGVsbG8="
}

// feed scans b and calls emit for what it finds.
func (s *effectScanner) feed(b []byte, emit func(effect)) {
	for _, c := range b {
		switch s.state {
		case scanText:
			switch c {
			case 0x07:
				emit(effect{bell: true})
			case 0x1b:
				s.state = scanEsc
			}
		case scanEsc:
			switch c {
			case '[':
				s.state = scanCSI
			case ']':
				s.state, s.osc, s.big = scanOSC, s.osc[:0], false
			case 'P', 'X', '^', '_':
				s.state = scanString
			case 0x1b:
			default:
				s.state = scanText
			}
		case scanCSI:
			if c >= 0x40 && c <= 0x7e || c == 0x1b {
				s.state = scanText
				if c == 0x1b {
					s.state = scanEsc
				}
			}
		case scanOSC:
			switch c {
			case 0x07:
				s.endOSC(emit)
			case 0x1b:
				s.state = scanOSCEsc
			default:
				if len(s.osc) < maxEffectBytes {
					s.osc = append(s.osc, c)
				} else {
					s.big = true
				}
			}
		case scanOSCEsc:
			if c == '\\' {
				s.endOSC(emit)
			} else {
				s.state = scanEsc
				s.feed([]byte{c}, emit)
			}
		case scanString:
			switch c {
			case 0x07:
				s.state = scanText
			case 0x1b:
				s.state = scanStringEsc
			}
		case scanStringEsc:
			s.state = scanString
			if c == '\\' {
				s.state = scanText
			}
		}
	}
}

func (s *effectScanner) endOSC(emit func(effect)) {
	s.state = scanText
	if s.big {
		return
	}
	text := string(s.osc)
	num, rest, _ := strings.Cut(text, ";")
	switch num {
	case "52":
		target, data, ok := strings.Cut(rest, ";")
		if ok && data != "?" && validTarget(target) && validBase64(data) {
			emit(effect{clipboard: target + ";" + data})
		}
	case "9":
		// OSC 9;4 is a progress report and OSC 9;1 to 9;12 other ConEmu commands, not notifications.
		if first, _, found := strings.Cut(rest, ";"); found && isDigits(first) || rest == "" {
			return
		}
		emit(effect{body: rest})
	case "777":
		kind, more, _ := strings.Cut(rest, ";")
		if kind == "notify" {
			title, body, _ := strings.Cut(more, ";")
			emit(effect{title: title, body: body})
		}
	}
}

func validTarget(t string) bool {
	for _, c := range t {
		if !strings.ContainsRune("cpqs01234567", c) {
			return false
		}
	}
	return true
}

func validBase64(d string) bool {
	for _, c := range d {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// noteField cleans a notification field: control characters and ';', which would end it, become spaces, and it is cut
// to maxNoteBytes.
func noteField(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == ';' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxNoteBytes {
		s = strings.ToValidUTF8(s[:maxNoteBytes], "")
	}
	return s
}

// bytes is what the view writes for the effect, from a session called from (its number and name); nil when withhold
// keeps it back.
func (e effect) bytes(from string, withhold Pass) []byte {
	switch {
	case e.bell:
		if withhold&PassBell == 0 {
			return []byte("\a")
		}
	case e.clipboard != "":
		if withhold&PassClipboard == 0 {
			return []byte("\x1b]52;" + e.clipboard + "\x1b\\")
		}
	case e.body != "" || e.title != "":
		if withhold&PassNotifications == 0 {
			title := from
			if e.title != "" {
				title += ": " + e.title
			}
			return []byte("\x1b]777;notify;" + noteField(title) + ";" + noteField(e.body) + "\x1b\\")
		}
	}
	return nil
}

// windowTitle is the title the view sets with Options.Title.
func windowTitle(number int, name string) []byte {
	t := "wisp: #" + strconv.Itoa(number)
	if name != "" {
		t += " " + name
	}
	return []byte("\x1b]2;" + noteField(t) + "\x1b\\")
}
