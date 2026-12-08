package record

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The echo check of a recording without passwords: a line typed outside the alternate screen is written as typed
// only when the program echoed it. Both sides fail closed: a key whose text cannot be told counts as text no echo
// can hold, and output that is not a plain echo of the line (a line break before Enter, a screen erase, a resize)
// makes the line hidden.

// typedKeys decodes typed input: the text of printable keys (also kitty and modifyOtherKeys encodings), and whether a
// key ends the line (Enter, interrupt, end of file, suspend, quit). Cursor, function, focus, mouse, and paste-marker
// sequences count for nothing; any other sequence counts with all its bytes, so it never matches an echo.
func typedKeys(text, b []byte) ([]byte, bool) {
	end := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '\r' || c == '\n' || c == 3 || c == 4 || c == 0x1a || c == 0x1c:
			end = true
		case c == 0x1b && i+1 < len(b) && b[i+1] == '[':
			j, params, final, ok := csi(b, i+2)
			if !ok {
				// Cut off or malformed (also Alt+[ at the end of a read): it all counts as text.
				text = append(text, b[i:]...)
				return text, end
			}
			t, e, opaque := csiKey(params, final)
			if j != i+2+len(params) {
				opaque = true // intermediate bytes: no key has them
			}
			switch {
			case opaque:
				text = append(text, b[i:j+1]...)
			default:
				text = append(text, t...)
				end = end || e
			}
			i = j
		case c == 0x1b && i+1 < len(b) && b[i+1] == 'O':
			if i+2 >= len(b) {
				text = append(text, b[i:]...)
				i = len(b)
				continue
			}
			t, e, opaque := ss3Key(b[i+2])
			if opaque {
				text = append(text, b[i:i+3]...)
			} else {
				text = append(text, t...)
				end = end || e
			}
			i += 2
		case c == 0x1b && i+1 < len(b):
			// An Alt chord or a lone Esc and a key: its byte is a key the program echoes not as typed, so the
			// line can never match by it.
			text = append(text, b[i:i+2]...)
			i++
		case c >= 0x20 && c != 0x7f:
			text = append(text, c)
		}
	}
	return text, end
}

// ss3Key reads the key of "ESC O x": the keypad's characters in application keypad mode, keypad Enter, or a cursor
// or function key; opaque for anything else.
func ss3Key(x byte) (text []byte, end, opaque bool) {
	switch {
	case x >= 'p' && x <= 'y':
		return []byte{'0' + x - 'p'}, false, false
	case x == 'M':
		return nil, true, false
	case strings.IndexByte("ABCDHFPQRS", x) >= 0:
		return nil, false, false
	}
	if c, ok := map[byte]byte{'n': '.', 'j': '*', 'k': '+', 'l': ',', 'm': '-', 'o': '/', 'X': '='}[x]; ok {
		return []byte{c}, false, false
	}
	return nil, false, true
}

// csi reads a well-formed control sequence from b[i:] (after "ESC ["): parameter bytes, intermediate bytes, and a
// final byte. It returns the index of the final byte.
func csi(b []byte, i int) (end int, params string, final byte, ok bool) {
	start := i
	for i < len(b) && b[i] >= 0x30 && b[i] <= 0x3f {
		i++
	}
	p := string(b[start:i])
	for i < len(b) && b[i] >= 0x20 && b[i] <= 0x2f {
		i++
	}
	if i >= len(b) || b[i] < 0x40 || b[i] > 0x7e {
		return 0, "", 0, false
	}
	return i, p, b[i], true
}

// csiKey reads a key from a control sequence: its text, whether it ends the line, or opaque when it cannot tell.
// Only the parameter shapes terminals send count for nothing; any other shape is opaque, so no text hides in it.
func csiKey(params string, final byte) (text []byte, end, opaque bool) {
	switch final {
	case 'A', 'B', 'C', 'D', 'E', 'F', 'H', 'P', 'Q', 'R', 'S', 'Z', 'I', 'O':
		// Cursor keys, Home/End, F1-F4, Shift-Tab, focus; a cursor position report (ROW;COL R).
		if params == "" || params == "1" || strings.HasPrefix(params, "1;") && keyMods(params[2:]) ||
			final == 'R' && numbers(params, 2) {
			return nil, false, false
		}
	case 'M', 'm':
		if strings.HasPrefix(params, "<") && numbers(params[1:], 3) {
			return nil, false, false // SGR mouse
		}
	case '~':
		f := strings.Split(params, ";")
		if f[0] == "27" && len(f) == 3 { // modifyOtherKeys: 27;MODS;CODE~
			return keyText(f[2], f[1])
		}
		if n, err := strconv.Atoi(f[0]); err == nil && tildeKey(n) && f[0] == strconv.Itoa(n) &&
			(len(f) == 1 || len(f) == 2 && keyMods(f[1])) {
			return nil, false, false // editing and function keys, paste markers
		}
	case 'u':
		f := strings.Split(params, ";")
		mods := ""
		if len(f) > 1 {
			mods = f[1]
		}
		return keyText(strings.Split(f[0], ":")[0], mods)
	}
	return nil, false, true
}

// tildeKey reports whether n is the number of a key sent as "CSI n ~": editing keys (also Home and End as tmux, the
// Linux console, and rxvt send them), F5-F20, paste markers.
func tildeKey(n int) bool {
	return n >= 1 && n <= 8 || n >= 11 && n <= 15 || n >= 17 && n <= 21 || n >= 23 && n <= 26 ||
		n == 28 || n == 29 || n >= 31 && n <= 34 || n == 200 || n == 201
}

// kittyKey reports whether cp is one of kitty's functional keys in the private use area (Caps Lock to Menu, F13 and
// up); the codes between are characters a layout may type.
func kittyKey(cp int) bool {
	return cp >= 57358 && cp <= 57363 || cp >= 57376 && cp <= 57454
}

// keyMods reports whether s is a modifier field: MODS or MODS:EVENT, in digits.
func keyMods(s string) bool {
	ms, ev, cut := strings.Cut(s, ":")
	return numbers(ms, 1) && (!cut || numbers(ev, 1))
}

// numbers reports whether s is n fields of digits separated by ";".
func numbers(s string, n int) bool {
	f := strings.Split(s, ";")
	if len(f) != n {
		return false
	}
	for _, x := range f {
		if x == "" || strings.Trim(x, "0123456789") != "" {
			return false
		}
	}
	return true
}

// keyText is the text of a key by its code and modifiers (1 + bits: shift 1, alt 2, ctrl 4; ":EVENT" with 3 for a
// release), as the kitty protocol and modifyOtherKeys report them.
func keyText(code, mods string) (text []byte, end, opaque bool) {
	cp, err := strconv.Atoi(code)
	if err != nil {
		return nil, false, true
	}
	m, event := 1, 1
	if mods != "" {
		ms, ev, _ := strings.Cut(mods, ":")
		if m, err = strconv.Atoi(ms); err != nil || m < 1 {
			return nil, false, true
		}
		if ev != "" {
			if event, err = strconv.Atoi(ev); err != nil {
				return nil, false, true
			}
		}
	}
	if event == 3 {
		// A release types nothing, but the release of a text key names that key: such a line is never written as
		// typed (it may follow the Enter of a hidden line).
		if cp >= 57399 && cp <= 57416 && cp != 57414 || cp >= 0x20 && cp != 127 && !kittyKey(cp) {
			return nil, false, true
		}
		return nil, false, false
	}
	bits := m - 1
	// The keypad under the kitty protocol: digits, operators, and Enter have codes of their own.
	if cp >= 57399 && cp <= 57416 {
		if cp == 57414 {
			return nil, true, false
		}
		k := "0123456789./*-+?=,"[cp-57399]
		if bits&^1 == 0 && k != '?' {
			return []byte{k}, false, false
		}
		return nil, false, true
	}
	switch {
	case cp == 13 || cp == 10:
		return nil, true, false
	case bits&4 != 0 && (cp == 'c' || cp == 'd' || cp == 'z' || cp == '\\'):
		return nil, true, false // interrupt, end of file, suspend, quit
	case cp == 9 || cp == 27 || cp == 127 || cp == 8:
		return nil, false, false // Tab, Esc, Backspace
	case kittyKey(cp):
		return nil, false, false // kitty's other functional keys (modifiers, media, F13 and up)
	case bits&^1 == 0 && cp >= 0x20 && utf8.ValidRune(rune(cp)):
		return utf8.AppendRune(nil, rune(cp)), false, false
	}
	return nil, false, true
}

// echoOf adds output's printable text to the echo of a waiting line, keeping the last maxEcho bytes. The erase of a
// character ("\b \b") leaves it in place: what was typed and erased again was still echoed. It reports whether the
// output erased the screen, which no echo does.
func echoOf(echo, b []byte) ([]byte, bool) {
	erased := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == 0x1b && i+1 < len(b) && b[i+1] == '[':
			j, _, final, ok := csi(b, i+2)
			if !ok {
				i++
				continue
			}
			erased = erased || final == 'J'
			i = j
		case c == 0x1b && i+1 < len(b) && (b[i+1] == ']' || b[i+1] == 'P' || b[i+1] == '_'):
			// A string sequence (title, hyperlink): up to BEL or ST.
			i += 2
			for i < len(b) && b[i] != 7 && !(b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\') {
				i++
			}
			if i < len(b) && b[i] == 0x1b {
				i++
			}
		case c == 0x1b:
			i++
		case c == 8 && i+2 < len(b) && b[i+1] == ' ' && b[i+2] == 8:
			i += 2
		case c >= 0x20 && c != 0x7f:
			echo = append(echo, c)
		}
	}
	if len(echo) > maxEcho {
		echo = append(echo[:0:0], echo[len(echo)-maxEcho:]...)
	}
	return echo, erased
}

// echoEndsWith reports whether the echo ends with the typed text, blanks after it aside: text the program printed
// after the typed text (a prompt that came late, progress, a suggestion) means the match may be chance.
func echoEndsWith(echo, typed []byte) bool {
	k := bytes.LastIndex(echo, typed)
	return k >= 0 && len(bytes.TrimRight(echo[k+len(typed):], " ")) == 0
}
