package cli

import (
	"bytes"
	"strconv"
	"strings"
)

// detacher finds the detach key in what the user types. A program that turned on the kitty keyboard protocol or
// modifyOtherKeys switches the user's terminal too (a plain attach passes its output through), and Ctrl-key presses
// then arrive as CSI sequences such as ESC[113;5u or ESC[27;5;113~ instead of one control byte. Releases of the key
// are swallowed, the key inside a bracketed paste is text, and a sequence split across reads is held until it is
// complete. A held sequence ("ESC[1" and longer) is forwarded with the next keystroke.
type detacher struct {
	key     byte
	pending []byte
	inPaste bool
}

var (
	pasteStart = []byte("\x1b[200~")
	pasteEnd   = []byte("\x1b[201~")
)

// feed returns the bytes to forward to the program and whether the detach key was pressed; when it was, forward holds
// only what came before it.
func (d *detacher) feed(data []byte) (forward []byte, detach bool) {
	buf := append(d.pending, data...)
	d.pending = nil
	out := make([]byte, 0, len(buf))
	for i := 0; i < len(buf); {
		// A paste marker split across reads waits for its end. Inside a paste more bytes follow at once, so even a
		// lone ESC may wait; outside one only "ESC[2" and longer do, so Esc and Alt-[ are never held back.
		if rest := buf[i:]; len(rest) < len(pasteEnd) {
			if (d.inPaste && bytes.HasPrefix(pasteEnd, rest)) || (!d.inPaste && len(rest) >= 3 && bytes.HasPrefix(pasteStart, rest)) {
				d.pending = append([]byte(nil), rest...)
				return out, false
			}
		}
		if bytes.HasPrefix(buf[i:], pasteStart) {
			d.inPaste = true
			out = append(out, pasteStart...)
			i += len(pasteStart)
			continue
		}
		if bytes.HasPrefix(buf[i:], pasteEnd) {
			d.inPaste = false
			out = append(out, pasteEnd...)
			i += len(pasteEnd)
			continue
		}
		c := buf[i]
		if !d.inPaste && c == d.key {
			return out, true
		}
		if c == 0x1b && i+1 < len(buf) && buf[i+1] == '[' && !d.inPaste && d.key < 0x20 {
			n, kind := ctrlSequence(buf[i+1:], d.key)
			switch kind {
			case seqIncomplete:
				d.pending = append([]byte(nil), buf[i:]...)
				return out, false
			case seqPress:
				return out, true
			case seqRelease:
				i += 1 + n
				continue
			}
		}
		out = append(out, c)
		i++
	}
	return out, false
}

type seqKind int

const (
	seqOther seqKind = iota
	seqIncomplete
	seqPress
	seqRelease
)

// ctrlSequence checks whether seq (from its '[') is the control key key pressed or released, in the kitty keyboard
// protocol form (CSI code;mods[:event] u) or the modifyOtherKeys form (CSI 27;mods;code ~). It returns the sequence's
// length when it is the key.
func ctrlSequence(seq []byte, key byte) (int, seqKind) {
	end := 1
	for end < len(seq) && (seq[end] >= '0' && seq[end] <= '9' || seq[end] == ';' || seq[end] == ':') {
		end++
	}
	if end == len(seq) {
		// "ESC[" alone is Alt-[: forward it rather than wait for a digit that may never come.
		if end == 1 || end > 32 {
			return 0, seqOther
		}
		return 0, seqIncomplete
	}
	final := seq[end]
	params := strings.Split(string(seq[1:end]), ";")
	base := ctrlBase(key)
	if base == 0 {
		return 0, seqOther
	}
	field := func(s string) (int, int) {
		main, sub, _ := strings.Cut(s, ":")
		a, err := strconv.Atoi(main)
		if err != nil {
			return -1, 0
		}
		b, _ := strconv.Atoi(sub)
		return a, b
	}
	var code, mods, event int
	switch {
	case final == 'u' && len(params) == 2:
		code, _ = field(params[0])
		mods, event = field(params[1])
	case final == '~' && len(params) == 3 && params[0] == "27":
		mods, _ = field(params[1])
		code, _ = field(params[2])
	default:
		return 0, seqOther
	}
	// Modifier bits after subtracting 1: shift 1, alt 2, ctrl 4, ...; caps lock (64) and num lock (128) are ignored.
	if code != int(base) || mods < 1 || (mods-1)&^(64|128) != 4 {
		return 0, seqOther
	}
	if event == 3 {
		return end + 1, seqRelease
	}
	return end + 1, seqPress
}

// ctrlBase is the key a control byte is typed with: 0x11 is 'q', 0x1d is ']'; 0 for bytes that are no Ctrl key.
func ctrlBase(key byte) byte {
	switch {
	case key >= 1 && key <= 26:
		return key + 'a' - 1
	case key >= 0x1b && key <= 0x1f:
		return key + 0x40
	}
	return 0
}
