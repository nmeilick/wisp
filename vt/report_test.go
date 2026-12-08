package vt

import "testing"

func TestReportEncoders(t *testing.T) {
	term := newTerm(t, Options{})
	check := func(name string, b []byte, err error, want string) {
		t.Helper()
		if err != nil || string(b) != want {
			t.Errorf("%s = %q %v, want %q", name, b, err, want)
		}
	}
	b, err := term.EncodeModeReport(ModeBracketedPaste, ModeReportSet)
	check("DEC mode report", b, err, "\x1b[?2004;1$y")
	b, err = term.EncodeModeReport(ModeInsert, ModeReportReset)
	check("ANSI mode report", b, err, "\x1b[4;2$y")
	b, err = term.EncodeSizeReport(SizeReportCSI18T, SizeReport{Rows: 24, Cols: 80})
	check("size report", b, err, "\x1b[8;24;80t")
	b, err = term.EncodeColorSchemeReport(ColorSchemeDark)
	check("color scheme report", b, err, "\x1b[?997;1n")
	b, err = term.EncodeFocus(FocusGained)
	check("focus in", b, err, "\x1b[I")
	b, err = term.EncodeFocus(FocusLost)
	check("focus out", b, err, "\x1b[O")
}
