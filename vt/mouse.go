package vt

import (
	"math"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

// MouseEvent is one mouse event to encode for the program.
type MouseEvent struct {
	Action MouseAction
	// Button is the button pressed or released; zero (MouseButtonUnknown)
	// means no button, as for motion with no button held.
	Button MouseButton
	Mods   Mods
	// X and Y are the pointer position in pixels on the rendered surface,
	// with (0, 0) at its top left; MouseGeometry maps them to cells.
	X, Y float32
}

// MouseGeometry describes the rendered terminal, used to turn pixel
// positions into cells. CellWidth and CellHeight must not be zero.
type MouseGeometry struct {
	ScreenWidth, ScreenHeight uint32
	CellWidth, CellHeight     uint32
	PaddingTop, PaddingBottom uint32
	PaddingLeft, PaddingRight uint32
}

// MouseEncoder turns mouse events into the reports a program asked for. It
// belongs to the terminal that created it.
type MouseEncoder struct {
	t       *Terminal
	enc, ev int32
}

// NewMouseEncoder creates a mouse encoder with tracking off. Call
// SyncFromTerminal and SetGeometry before encoding.
func (t *Terminal) NewMouseEncoder() (*MouseEncoder, error) {
	e := &MouseEncoder{t: t}
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_mouse_encoder_new", m.Xghostty_mouse_encoder_new(0, p)); err != nil {
			return err
		}
		e.enc = int32(t.in.U32(p))
		if err := check("ghostty_mouse_event_new", m.Xghostty_mouse_event_new(0, p+4)); err != nil {
			m.Xghostty_mouse_encoder_free(e.enc)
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

func (e *MouseEncoder) do(f func(m *engine.Module) error) error {
	if e.enc == 0 {
		return ErrClosed
	}
	return e.t.in.Do(f)
}

func (e *MouseEncoder) set(opt, size int32, fill func(p int32)) error {
	return e.do(func(m *engine.Module) error {
		p, err := e.t.in.Alloc(size)
		if err != nil {
			return err
		}
		fill(p)
		return check("ghostty_mouse_encoder_set", m.Xghostty_mouse_encoder_set(e.enc, opt, p))
	})
}

// SetTracking sets which events are reported.
func (e *MouseEncoder) SetTracking(mode MouseTracking) error {
	return e.set(mouseEncoderOptionEvent, 4, func(p int32) { e.t.in.PutI32(p, int32(mode)) })
}

// SetFormat sets the report encoding.
func (e *MouseEncoder) SetFormat(f MouseFormat) error {
	return e.set(mouseEncoderOptionFormat, 4, func(p int32) { e.t.in.PutI32(p, int32(f)) })
}

// SetGeometry sets the rendered size. Setting the same geometry again does
// nothing, so it is fine to call before every event.
func (e *MouseEncoder) SetGeometry(g MouseGeometry) error {
	in := e.t.in
	return e.set(mouseEncoderOptionSize, szMouseEncoderSize, func(p int32) {
		in.PutU32(p+offMouseEncoderSizeSize, szMouseEncoderSize)
		in.PutU32(p+offMouseEncoderSizeScreenWidth, g.ScreenWidth)
		in.PutU32(p+offMouseEncoderSizeScreenHeight, g.ScreenHeight)
		in.PutU32(p+offMouseEncoderSizeCellWidth, g.CellWidth)
		in.PutU32(p+offMouseEncoderSizeCellHeight, g.CellHeight)
		in.PutU32(p+offMouseEncoderSizePaddingTop, g.PaddingTop)
		in.PutU32(p+offMouseEncoderSizePaddingBottom, g.PaddingBottom)
		in.PutU32(p+offMouseEncoderSizePaddingRight, g.PaddingRight)
		in.PutU32(p+offMouseEncoderSizePaddingLeft, g.PaddingLeft)
	})
}

// SetAnyButtonPressed tells the encoder whether a button is held, which
// button-event tracking needs for motion.
func (e *MouseEncoder) SetAnyButtonPressed(on bool) error {
	return e.set(mouseEncoderOptionAnyButtonPressed, 1, func(p int32) { e.t.in.PutBool(p, on) })
}

// SetTrackLastCell skips motion events within the cell of the last reported
// event, as xterm does and most programs expect.
func (e *MouseEncoder) SetTrackLastCell(on bool) error {
	return e.set(mouseEncoderOptionTrackLastCell, 1, func(p int32) { e.t.in.PutBool(p, on) })
}

// SyncFromTerminal sets tracking mode and format from the terminal's modes.
func (e *MouseEncoder) SyncFromTerminal() error {
	return e.do(func(m *engine.Module) error {
		return check("ghostty_mouse_encoder_set_from_terminal", m.Xghostty_mouse_encoder_set_from_terminal(e.enc, e.t.h))
	})
}

// Reset forgets the last reported cell.
func (e *MouseEncoder) Reset() error {
	return e.do(func(m *engine.Module) error {
		return check("ghostty_mouse_encoder_reset", m.Xghostty_mouse_encoder_reset(e.enc))
	})
}

// Encode returns the report for ev; it is empty when the current tracking
// mode does not report the event.
func (e *MouseEncoder) Encode(ev MouseEvent) ([]byte, error) {
	in := e.t.in
	var out []byte
	err := e.do(func(m *engine.Module) error {
		pos, err := in.Alloc(szMousePosition)
		if err != nil {
			return err
		}
		in.PutU32(pos+offMousePositionX, math.Float32bits(ev.X))
		in.PutU32(pos+offMousePositionY, math.Float32bits(ev.Y))
		btn := m.Xghostty_mouse_event_clear_button(e.ev)
		if ev.Button != MouseButtonUnknown {
			btn = m.Xghostty_mouse_event_set_button(e.ev, int32(ev.Button))
		}
		for _, r := range []struct {
			op   string
			code int32
		}{
			{"ghostty_mouse_event_set_action", m.Xghostty_mouse_event_set_action(e.ev, int32(ev.Action))},
			{"ghostty_mouse_event_set_button", btn},
			{"ghostty_mouse_event_set_mods", m.Xghostty_mouse_event_set_mods(e.ev, int32(ev.Mods))},
			{"ghostty_mouse_event_set_position", m.Xghostty_mouse_event_set_position(e.ev, pos)},
		} {
			if err := check(r.op, r.code); err != nil {
				return err
			}
		}
		out, err = encodeInto(in, "ghostty_mouse_encoder_encode", func(buf, n, w int32) int32 {
			return m.Xghostty_mouse_encoder_encode(e.enc, e.ev, buf, n, w)
		})
		return err
	})
	return out, err
}

// Close releases the encoder. It is idempotent and safe after the terminal
// closed.
func (e *MouseEncoder) Close() error {
	if e.enc == 0 || e.t.in.Closed() {
		e.enc = 0
		return nil
	}
	enc, ev := e.enc, e.ev
	e.enc, e.ev = 0, 0
	return e.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_mouse_event_free(ev)
		m.Xghostty_mouse_encoder_free(enc)
		return nil
	})
}
