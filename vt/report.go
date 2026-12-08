package vt

import (
	"github.com/nmeilick/wisp/vt/internal/abi"
	"github.com/nmeilick/wisp/vt/internal/engine"
)

// encodeInto runs an engine encoder that writes to a caller buffer, growing
// the buffer once if the encoder reports the size it needs. It must run
// inside a Do.
func encodeInto(in *abi.Instance, op string, f func(buf, n, out int32) int32) ([]byte, error) {
	const first = 128
	out, err := in.Alloc(4 + first)
	if err != nil {
		return nil, err
	}
	buf := out + 4
	r := f(buf, first, out)
	if r == resultOutOfSpace {
		n := int32(in.U32(out))
		if buf, err = in.Alloc(n); err != nil {
			return nil, err
		}
		r = f(buf, n, out)
	}
	if err := check(op, r); err != nil {
		return nil, err
	}
	return in.Bytes(buf, int32(in.U32(out))), nil
}

// encode is encodeInto in its own engine call.
func (t *Terminal) encode(op string, f func(m *engine.Module, buf, n, out int32) int32) ([]byte, error) {
	var b []byte
	err := t.in.Do(func(m *engine.Module) error {
		var err error
		b, err = encodeInto(t.in, op, func(buf, n, out int32) int32 { return f(m, buf, n, out) })
		return err
	})
	return b, err
}

// EncodeModeReport encodes a DECRPM reply: CSI ? mode ; state $ y for a DEC
// private mode, CSI mode ; state $ y for an ANSI mode.
func (t *Terminal) EncodeModeReport(mode Mode, state ModeReportState) ([]byte, error) {
	return t.encode("ghostty_mode_report_encode", func(m *engine.Module, buf, n, out int32) int32 {
		return m.Xghostty_mode_report_encode(int32(mode), int32(state), buf, n, out)
	})
}

// EncodeSizeReport encodes a size report in the given style, for answering
// size queries without a SizeReporter effect.
func (t *Terminal) EncodeSizeReport(style SizeReportStyle, size SizeReport) ([]byte, error) {
	var b []byte
	err := t.in.Do(func(m *engine.Module) error {
		s, err := t.in.Alloc(szSizeReportSize)
		if err != nil {
			return err
		}
		t.in.PutU16(s+offSizeReportSizeRows, size.Rows)
		t.in.PutU16(s+offSizeReportSizeColumns, size.Cols)
		t.in.PutU32(s+offSizeReportSizeCellWidth, size.CellWidth)
		t.in.PutU32(s+offSizeReportSizeCellHeight, size.CellHeight)
		b, err = encodeInto(t.in, "ghostty_size_report_encode", func(buf, n, out int32) int32 {
			return m.Xghostty_size_report_encode(int32(style), s, buf, n, out)
		})
		return err
	})
	return b, err
}

// EncodeColorSchemeReport encodes an unsolicited color scheme report
// (CSI ? 997 ; 1 n for dark, 2 for light). Send it only while the program
// has mode 2031 (ModeReportColorScheme) set.
func (t *Terminal) EncodeColorSchemeReport(scheme ColorScheme) ([]byte, error) {
	return t.encode("ghostty_color_scheme_report_encode", func(m *engine.Module, buf, n, out int32) int32 {
		return m.Xghostty_color_scheme_report_encode(int32(scheme), buf, n, out)
	})
}
