package session

import (
	"bytes"
	"fmt"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// pasteBytes prepares pasted text: CR LF and LF become CR, as a terminal sends Enter, and with bracketed paste the
// text is wrapped in the paste markers, with any end marker inside it removed so the paste cannot end early.
func pasteBytes(text string, bracketed bool) []byte {
	const start, end = "\x1b[200~", "\x1b[201~"
	var out []byte
	if bracketed {
		out = append(out, start...)
	}
	body := len(out)
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\r' && i+1 < len(text) && text[i+1] == '\n' {
			continue
		}
		if c == '\n' {
			c = '\r'
		}
		out = append(out, c)
		if bracketed && bytes.HasSuffix(out[body:], []byte(end)) {
			out = out[:len(out)-len(end)]
		}
	}
	if bracketed {
		out = append(out, end...)
	}
	return out
}

var namedKeys = map[string]vt.Key{
	"enter": vt.KeyEnter, "tab": vt.KeyTab, "escape": vt.KeyEscape, "backspace": vt.KeyBackspace,
	"delete": vt.KeyDelete, "insert": vt.KeyInsert, "home": vt.KeyHome, "end": vt.KeyEnd, "up": vt.KeyArrowUp,
	"down": vt.KeyArrowDown, "left": vt.KeyArrowLeft, "right": vt.KeyArrowRight, "pageup": vt.KeyPageUp,
	"pagedown": vt.KeyPageDown,
}

// asciiKey describes the US-layout key that types a character.
type asciiKey struct {
	key                vt.Key
	unshifted, shifted rune
}

func lookupASCII(r rune) (asciiKey, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return asciiKey{vt.KeyA + vt.Key(r-'a'), r, r - 'a' + 'A'}, true
	case r >= 'A' && r <= 'Z':
		return asciiKey{vt.KeyA + vt.Key(r-'A'), r - 'A' + 'a', r}, true
	}
	pairs := []struct {
		un, sh rune
		key    vt.Key
	}{
		{'0', ')', vt.KeyDigit0}, {'1', '!', vt.KeyDigit1}, {'2', '@', vt.KeyDigit2}, {'3', '#', vt.KeyDigit3},
		{'4', '$', vt.KeyDigit4}, {'5', '%', vt.KeyDigit5}, {'6', '^', vt.KeyDigit6}, {'7', '&', vt.KeyDigit7},
		{'8', '*', vt.KeyDigit8}, {'9', '(', vt.KeyDigit9}, {'`', '~', vt.KeyBackquote}, {'\\', '|', vt.KeyBackslash},
		{'[', '{', vt.KeyBracketLeft}, {']', '}', vt.KeyBracketRight}, {',', '<', vt.KeyComma}, {'=', '+', vt.KeyEqual},
		{'-', '_', vt.KeyMinus}, {'.', '>', vt.KeyPeriod}, {'\'', '"', vt.KeyQuote}, {';', ':', vt.KeySemicolon},
		{'/', '?', vt.KeySlash}, {' ', ' ', vt.KeySpace},
	}
	for _, p := range pairs {
		if r == p.un || r == p.sh {
			return asciiKey{p.key, p.un, p.sh}, true
		}
	}
	return asciiKey{}, false
}

// keyEvent builds the key event for a parsed key name.
func keyEvent(k api.Key) (vt.KeyEvent, error) {
	var mods vt.Mods
	if k.Ctrl {
		mods |= vt.ModCtrl
	}
	if k.Alt {
		mods |= vt.ModAlt
	}
	if k.Shift {
		mods |= vt.ModShift
	}
	if k.Super {
		mods |= vt.ModSuper
	}
	ev := vt.KeyEvent{Action: vt.KeyActionPress, Mods: mods}
	name := k.Name
	r := k.Rune
	if name == "space" {
		name, r = "", ' '
	}
	if name != "" {
		if key, ok := namedKeys[name]; ok {
			ev.Key = key
			return ev, nil
		}
		var n int
		if _, err := fmt.Sscanf(name, "f%d", &n); err == nil && n >= 1 && n <= 25 {
			ev.Key = vt.KeyF1 + vt.Key(n-1)
			return ev, nil
		}
		return ev, fmt.Errorf("unknown key %q", name)
	}
	info, ok := lookupASCII(r)
	if !ok && mods != 0 && mods != vt.ModAlt {
		return ev, fmt.Errorf("the character %q has no key that takes modifiers other than Alt", r)
	}
	produced := r
	if ok {
		ev.Key = info.key
		ev.UnshiftedCodepoint = info.unshifted
		switch {
		case r == info.shifted && info.shifted != info.unshifted:
			ev.Mods |= vt.ModShift
			ev.ConsumedMods |= vt.ModShift
		case mods&vt.ModShift != 0:
			produced = info.shifted
			ev.ConsumedMods |= vt.ModShift
		}
	} else {
		ev.Key = vt.KeyUnidentified
		ev.UnshiftedCodepoint = r
	}
	ev.Text = string(produced)
	return ev, nil
}

// legacyControl returns the C0 byte a legacy terminal sends for Ctrl+i, Ctrl+m, Ctrl+[, or Ctrl+@ (Tab, CR, Esc,
// NUL), which the encoder would otherwise tell apart as CSI u.
func legacyControl(ev vt.KeyEvent) (byte, bool) {
	mods := ev.Mods &^ vt.ModAlt &^ vt.ModCapsLock &^ vt.ModNumLock
	if len(ev.Text) != 1 {
		return 0, false
	}
	ch := ev.Text[0]
	if ch == '@' {
		mods &^= vt.ModShift
	}
	if mods != vt.ModCtrl {
		return 0, false
	}
	switch ch {
	case 'i':
		return '\t', true
	case 'm':
		return '\r', true
	case '[':
		return 0x1b, true
	case '@':
		return 0, true
	}
	return 0, false
}

// encodeKeys encodes key names for the terminal's current keyboard modes. A key the mode cannot express fails
// rather than vanishing from the input.
func encodeKeys(t *vt.Terminal, keys []string, field string) ([]byte, error) {
	enc, err := t.NewKeyEncoder()
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	if err := enc.SyncFromTerminal(); err != nil {
		return nil, err
	}
	legacy := t.KittyKeyboardFlags() == 0
	var out []byte
	for i, name := range keys {
		f := fmt.Sprintf("%s.keys[%d]", field, i)
		k, err := api.ParseKey(name)
		if err != nil {
			return nil, api.Invalid(f, "%v", err)
		}
		ev, err := keyEvent(k)
		if err != nil {
			return nil, api.Invalid(f, "%v", err)
		}
		if legacy {
			if b, ok := legacyControl(ev); ok {
				if ev.Mods&vt.ModAlt != 0 {
					out = append(out, 0x1b)
				}
				out = append(out, b)
				continue
			}
		}
		p, err := enc.Encode(ev)
		if err != nil {
			return nil, err
		}
		csiU := ev.Mods&vt.ModCtrl != 0 && len(p) > 3 && bytes.HasPrefix(p, []byte("\x1b[")) && p[len(p)-1] == 'u'
		switch {
		case legacy && (len(p) == 0 || csiU):
			return nil, api.Invalid(f, "key %q needs the kitty keyboard protocol, which the program has not enabled", name)
		case len(p) == 0:
			return nil, api.Invalid(f, "key %q cannot be encoded in the program's keyboard mode", name)
		}
		out = append(out, p...)
	}
	return out, nil
}

var mouseButtons = map[api.MouseButton]vt.MouseButton{
	api.MouseNone: vt.MouseButtonUnknown, api.MouseLeft: vt.MouseButtonLeft, api.MouseMiddle: vt.MouseButtonMiddle,
	api.MouseRight: vt.MouseButtonRight, api.MouseWheelUp: vt.MouseButtonFour, api.MouseWheelDown: vt.MouseButtonFive,
	api.MouseWheelLeft: vt.MouseButtonSix, api.MouseWheelRight: vt.MouseButtonSeven, api.MouseButton8: vt.MouseButtonEight,
	api.MouseButton9: vt.MouseButtonNine,
}

// encodeMouse encodes a mouse event for the terminal's mouse mode; nil when the program reports none.
func encodeMouse(t *vt.Terminal, m api.MouseStep, cols, rows int, field string) ([]byte, error) {
	if m.X > cols || m.Y > rows {
		return nil, api.Invalid(field+".mouse", "x and y must lie on the %dx%d terminal", cols, rows)
	}
	enc, err := t.NewMouseEncoder()
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	if err := enc.SyncFromTerminal(); err != nil {
		return nil, err
	}
	g := vt.MouseGeometry{ScreenWidth: uint32(cols), ScreenHeight: uint32(rows), CellWidth: 1, CellHeight: 1}
	if err := enc.SetGeometry(g); err != nil {
		return nil, err
	}
	action := vt.MouseActionPress
	switch m.Action {
	case api.MouseRelease:
		action = vt.MouseActionRelease
	case api.MouseMotion:
		action = vt.MouseActionMotion
	}
	if err := enc.SetAnyButtonPressed(action == vt.MouseActionMotion && m.Button != api.MouseNone); err != nil {
		return nil, err
	}
	var mods vt.Mods
	for _, mod := range m.Mods {
		switch mod {
		case api.ModCtrl:
			mods |= vt.ModCtrl
		case api.ModAlt:
			mods |= vt.ModAlt
		case api.ModShift:
			mods |= vt.ModShift
		case api.ModSuper:
			mods |= vt.ModSuper
		}
	}
	return enc.Encode(vt.MouseEvent{Action: action, Button: mouseButtons[m.Button], Mods: mods,
		X: float32(m.X-1) + 0.5, Y: float32(m.Y-1) + 0.5})
}
