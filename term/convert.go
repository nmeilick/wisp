package term

import (
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Info is the terminal's part of the session object. The session layer fills the remaining members (process
// state, input timestamps it owns, clients, policy) around it.
type Info struct {
	Terminal  api.TerminalInfo
	Activity  api.ActivityInfo
	Attention api.AttentionInfo // bells, notifications, hits, alerts; Flag and Seen belong to the session
	Shell     api.ShellInfo
	// Foreground and TTY are what the setters recorded, for the process section.
	Foreground *api.Foreground
	TTY        *api.TTY
}

// Info returns the terminal's sections of the session object.
func (t *Terminal) Info() Info {
	cols, rows := t.Size()
	var in Info
	in.Terminal = api.TerminalInfo{
		Cols: cols, Rows: rows, Title: t.title, Dir: clonePtr(t.dir), AltScreen: t.AltScreen(),
		HiddenInput: clonePtr(t.hidden), Modes: t.modes.Modes,
	}
	if t.vt != nil {
		in.Terminal.History = int64(t.vt.ScrollbackRows())
		if t.AltScreen() {
			in.Terminal.History = int64(t.tr.sb)
		}
		gc := t.gridColors()
		if !gc.Fg.IsZero() || !gc.Bg.IsZero() {
			in.Terminal.Colors = &api.Colors{Fg: gc.Fg, Bg: gc.Bg}
		}
	}
	in.Activity = api.ActivityInfo{
		Seq: t.seq, StartSeq: t.startSeq, InputSeq: t.input.seq, ResizeSeq: t.resizeSeq, Offset: t.offset,
		LastOutput: t.lastOutput, LastText: t.lastText, LastChange: t.lastChange, LastInput: t.lastInput,
	}
	in.Attention = api.AttentionInfo{
		Bells: t.bells, Notifications: t.notifications, Notification: clonePtr(t.notification),
		Hit: t.alerts.n, Alerts: t.Alerts(),
	}
	if n := len(t.alerts.hits); n > 0 && t.alerts.hits[n-1].N == t.alerts.n {
		in.Attention.HitAlerts = append([]string(nil), t.alerts.hits[n-1].Alerts...)
	}
	in.Shell = api.ShellInfo{
		State: t.marks.shell, PromptSeq: t.marks.promptSeq, Commands: t.marks.count,
		LastExit: clonePtr(t.marks.lastExit), LastLine: t.lastLine(),
	}
	in.Foreground, in.TTY = clonePtr(t.fg), clonePtr(t.tty)
	return in
}

// Mode returns the current modes, as an attach stream's ready and mode frames carry them.
func (t *Terminal) Mode() api.Mode {
	m := t.modes
	m.HiddenInput, m.TTY = clonePtr(m.HiddenInput), clonePtr(m.TTY)
	return m
}

// gridStyle converts a cell's style.
func gridStyle(c *vt.RenderCell) api.Style {
	s := c.Style
	st := api.Style{Fg: apiColor(s.FG), Bg: apiColor(s.BG), UnderlineColor: apiColor(s.UnderlineColor)}
	if st.Bg.IsZero() && c.HasBG && c.Text == "" {
		st.Bg = api.RGB(c.BG.R, c.BG.G, c.BG.B)
	}
	st.Bold = s.Has(vt.StyleBold)
	st.Faint = s.Has(vt.StyleFaint)
	st.Italic = s.Has(vt.StyleItalic)
	st.Blink = s.Has(vt.StyleBlink)
	st.Inverse = s.Has(vt.StyleInverse)
	st.Invisible = s.Has(vt.StyleInvisible)
	st.Strikethrough = s.Has(vt.StyleStrikethrough)
	st.Overline = s.Has(vt.StyleOverline)
	switch s.Underline() {
	case vt.UnderlineSingle:
		st.Underline = api.UnderlineSingle
	case vt.UnderlineDouble:
		st.Underline = api.UnderlineDouble
	case vt.UnderlineCurly:
		st.Underline = api.UnderlineCurly
	case vt.UnderlineDotted:
		st.Underline = api.UnderlineDotted
	case vt.UnderlineDashed:
		st.Underline = api.UnderlineDashed
	}
	return st
}

func apiColor(c vt.Color) api.Color {
	switch c.Kind {
	case vt.ColorPalette:
		return api.PaletteColor(c.Index)
	case vt.ColorRGB:
		return api.RGB(c.RGB.R, c.RGB.G, c.RGB.B)
	}
	return api.Color{}
}

func rgbColor(c vt.RGB) api.Color { return api.RGB(c.R, c.G, c.B) }

// gridColors returns the colors the program set: defaults, cursor, and changed palette entries. The default colors
// the terminal reports (Options.Colors) are left out, so a view keeps its own unless the program chose others.
func (t *Terminal) gridColors() api.GridColors {
	var gc api.GridColors
	fg, bg := t.reported()
	if c, ok := t.vt.Foreground(); ok && c != fg {
		gc.Fg = rgbColor(c)
	}
	if c, ok := t.vt.Background(); ok && c != bg {
		gc.Bg = rgbColor(c)
	}
	if c, ok := t.vt.CursorColor(); ok && c != fg {
		gc.Cursor = rgbColor(c)
	}
	pal, def := t.vt.Palette(), t.vt.DefaultPalette()
	for i := range pal {
		if pal[i] != def[i] {
			gc.Palette = append(gc.Palette, api.PaletteEntry{Index: i, Color: rgbColor(pal[i])})
		}
	}
	return gc
}

// currentMode returns the modes an attach stream's mode frame carries.
func (t *Terminal) currentMode() api.Mode {
	m := api.Mode{AltScreen: t.vt.ActiveScreen() == vt.ScreenAlternate, HiddenInput: clonePtr(t.hidden), TTY: clonePtr(t.tty)}
	on := func(mode vt.Mode) bool { v, _ := t.vt.Mode(mode); return v }
	m.Modes.BracketedPaste = on(vt.ModeBracketedPaste)
	m.Modes.FocusEvents = on(vt.ModeFocusEvent)
	m.Modes.CursorKeys = on(vt.ModeCursorKeys)
	m.Modes.KittyKeyboard = int(t.vt.KittyKeyboardFlags())
	switch {
	case on(vt.ModeMouseEventAny):
		m.Modes.Mouse = "any"
	case on(vt.ModeMouseEventButton):
		m.Modes.Mouse = "button"
	case on(vt.ModeMouseEventNormal):
		m.Modes.Mouse = "normal"
	case on(vt.ModeMouseEventX10):
		m.Modes.Mouse = "x10"
	}
	return m
}

func modeEqual(a, b api.Mode) bool {
	return a.AltScreen == b.AltScreen && a.Modes == b.Modes && boolPtrEqual(a.HiddenInput, b.HiddenInput) &&
		(a.TTY == nil) == (b.TTY == nil) && (a.TTY == nil || *a.TTY == *b.TTY)
}

// Cursor returns where the cursor is and how it looks. A cursor move takes no sequence, so live views must compare
// it themselves.
func (t *Terminal) Cursor() api.Cursor { return t.cursor() }

// cursor returns the cursor in API terms.
func (t *Terminal) cursor() api.Cursor {
	c := t.vt.Cursor()
	rc := t.rs.Cursor()
	style := api.CursorBlock
	switch rc.Style {
	case vt.CursorStyleBar:
		style = api.CursorBar
	case vt.CursorStyleUnderline:
		style = api.CursorUnderline
	}
	return api.Cursor{Row: int(c.Y) + 1, Col: int(c.X) + 1, Visible: c.Visible, Style: style, Blinking: rc.Blinking}
}
