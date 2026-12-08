package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// KeyEvent is one keyboard event to encode for the program.
type KeyEvent struct {
	// Action is press, release, or repeat. Note that the zero value is
	// KeyActionRelease.
	Action KeyAction
	// Key is the physical key, independent of the keyboard layout.
	Key Key
	// Mods are the modifiers held.
	Mods Mods
	// ConsumedMods are modifiers the layout used to produce Text, such as
	// Shift for "A".
	ConsumedMods Mods
	// Composing marks an event that is part of an input method composition.
	Composing bool
	// Text is what the key produces in the current layout, before Ctrl or
	// Meta change it. Leave it empty for control characters and function
	// keys; the encoder then works from Key.
	Text string
	// UnshiftedCodepoint is the character the key produces without
	// modifiers, used by the Kitty keyboard protocol.
	UnshiftedCodepoint rune
}

// KeyEncoderOptions configure a KeyEncoder. SyncFromTerminal sets all of
// them except OptionAsAlt from the terminal's modes.
type KeyEncoderOptions struct {
	CursorKeyApplication    bool // DEC mode 1
	KeypadKeyApplication    bool // DEC mode 66
	IgnoreKeypadWithNumLock bool // DEC mode 1035
	AltESCPrefix            bool // DEC mode 1036: Alt sends an ESC prefix
	ModifyOtherKeys2        bool // xterm modifyOtherKeys state 2
	KittyFlags              KittyKeyFlags
	OptionAsAlt             OptionAsAlt // which macOS Option keys act as Alt
	BackarrowKeyMode        bool        // Backspace sends BS (0x08) instead of DEL
}

// KeyEncoder turns key events into the bytes a program expects, following
// the legacy, modifyOtherKeys, or Kitty keyboard encodings. It belongs to the
// terminal that created it.
type KeyEncoder struct {
	t       *Terminal
	enc, ev int32
}

// NewKeyEncoder creates a key encoder with default options. Call
// SyncFromTerminal before encoding to follow the program's modes.
func (t *Terminal) NewKeyEncoder() (*KeyEncoder, error) {
	e := &KeyEncoder{t: t}
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_key_encoder_new", m.Xghostty_key_encoder_new(0, p)); err != nil {
			return err
		}
		e.enc = int32(t.in.U32(p))
		if err := check("ghostty_key_event_new", m.Xghostty_key_event_new(0, p+4)); err != nil {
			m.Xghostty_key_encoder_free(e.enc)
			e.enc = 0
			return err
		}
		e.ev = int32(t.in.U32(p + 4))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return e, nil
}

func (e *KeyEncoder) do(f func(m *engine.Module) error) error {
	if e.enc == 0 {
		return ErrClosed
	}
	return e.t.in.Do(f)
}

// SetOptions replaces all encoder options.
func (e *KeyEncoder) SetOptions(o KeyEncoderOptions) error {
	in := e.t.in
	return e.do(func(m *engine.Module) error {
		p, err := in.Alloc(4)
		if err != nil {
			return err
		}
		set := func(opt int32, fill func()) error {
			in.PutU32(p, 0)
			fill()
			return check("ghostty_key_encoder_set", m.Xghostty_key_encoder_set(e.enc, opt, p))
		}
		for _, b := range []struct {
			opt int32
			v   bool
		}{
			{keyEncoderOptionCursorKeyApplication, o.CursorKeyApplication},
			{keyEncoderOptionKeypadKeyApplication, o.KeypadKeyApplication},
			{keyEncoderOptionIgnoreKeypadWithNumlock, o.IgnoreKeypadWithNumLock},
			{keyEncoderOptionAltESCPrefix, o.AltESCPrefix},
			{keyEncoderOptionModifyOtherKeysState2, o.ModifyOtherKeys2},
			{keyEncoderOptionBackarrowKeyMode, o.BackarrowKeyMode},
		} {
			if err := set(b.opt, func() { in.PutBool(p, b.v) }); err != nil {
				return err
			}
		}
		if err := set(keyEncoderOptionKittyFlags, func() { in.PutU8(p, uint8(o.KittyFlags)) }); err != nil {
			return err
		}
		return set(keyEncoderOptionMacosOptionAsAlt, func() { in.PutI32(p, int32(o.OptionAsAlt)) })
	})
}

// SyncFromTerminal sets the options from the terminal's current modes and
// Kitty keyboard flags. It resets OptionAsAlt, which no mode carries; set it
// again with SetOptions if needed. Call it before encoding, since programs
// change these modes at any time.
func (e *KeyEncoder) SyncFromTerminal() error {
	return e.do(func(m *engine.Module) error {
		return check("ghostty_key_encoder_set_from_terminal", m.Xghostty_key_encoder_set_from_terminal(e.enc, e.t.h))
	})
}

// Encode returns the bytes for ev; many events, such as a modifier pressed
// alone, produce none.
func (e *KeyEncoder) Encode(ev KeyEvent) ([]byte, error) {
	in := e.t.in
	var out []byte
	err := e.do(func(m *engine.Module) error {
		for _, r := range []struct {
			op   string
			code int32
		}{
			{"ghostty_key_event_set_action", m.Xghostty_key_event_set_action(e.ev, int32(ev.Action))},
			{"ghostty_key_event_set_key", m.Xghostty_key_event_set_key(e.ev, int32(ev.Key))},
			{"ghostty_key_event_set_mods", m.Xghostty_key_event_set_mods(e.ev, int32(ev.Mods))},
			{"ghostty_key_event_set_consumed_mods", m.Xghostty_key_event_set_consumed_mods(e.ev, int32(ev.ConsumedMods))},
			{"ghostty_key_event_set_composing", m.Xghostty_key_event_set_composing(e.ev, boolInt(ev.Composing))},
			{"ghostty_key_event_set_unshifted_codepoint", m.Xghostty_key_event_set_unshifted_codepoint(e.ev, int32(ev.UnshiftedCodepoint))},
		} {
			if err := check(r.op, r.code); err != nil {
				return err
			}
		}
		// The event keeps a pointer to its text, which lives in scratch
		// memory only for this call; it is cleared again below.
		s, err := in.Alloc(szString)
		if err != nil {
			return err
		}
		if err := in.PutGhosttyString(s, ev.Text); err != nil {
			return err
		}
		if err := check("ghostty_key_event_set_utf8", m.Xghostty_key_event_set_utf8(e.ev, s)); err != nil {
			return err
		}
		out, err = encodeInto(in, "ghostty_key_encoder_encode", func(buf, n, w int32) int32 {
			return m.Xghostty_key_encoder_encode(e.enc, e.ev, buf, n, w)
		})
		in.PutU32(s+offStringPtr, 0)
		in.PutU32(s+offStringLen, 0)
		m.Xghostty_key_event_set_utf8(e.ev, s)
		return err
	})
	return out, err
}

// Close releases the encoder. It is idempotent and safe after the terminal
// closed.
func (e *KeyEncoder) Close() error {
	if e.enc == 0 || e.t.in.Closed() {
		e.enc = 0
		return nil
	}
	enc, ev := e.enc, e.ev
	e.enc, e.ev = 0, 0
	return e.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_key_event_free(ev)
		m.Xghostty_key_encoder_free(enc)
		return nil
	})
}
