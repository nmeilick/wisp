package compose

import (
	"fmt"

	"github.com/nmeilick/wisp/api"
)

// Token names a role in what a view draws itself, such as the bar or a pill that says a box waits. A Theme gives
// each token a style for the terminal's color tier, so drawing code names roles and never colors.
type Token uint8

// Tokens. Foreground tokens set only a foreground and attributes; background tokens set a background and the text
// color that reads on it, which a foreground token added after them replaces (Theme.Add).
const (
	// TokSurface is the terminal's own background.
	TokSurface Token = iota
	// TokSurfaceAlt is a background a little off the surface, for alternate rows and headers.
	TokSurfaceAlt
	// TokBorder is the foreground of quiet lines and frames.
	TokBorder
	// TokMuted is the foreground of secondary text.
	TokMuted
	// TokSelection is the background of the selected row.
	TokSelection
	// TokAccent is the foreground of what has the person's focus: keys go here.
	TokAccent
	// TokOK is the foreground of success.
	TokOK
	// TokError is the foreground of failure.
	TokError
	// TokAttention is the foreground of what waits for the person.
	TokAttention
	// TokBar is the background and foreground of the bar and the menu strip.
	TokBar
	// TokKey is a key cap: a key the person can press.
	TokKey
	// TokPanel is the background of a box, the help card, and other panels.
	TokPanel
	// TokPanelEdge is the foreground of a focused panel's frame.
	TokPanelEdge
	// TokPillOK is a small badge that says all is well.
	TokPillOK
	// TokPillWarn is a badge that says something waits.
	TokPillWarn
	// TokPillErr is a badge that says something failed.
	TokPillErr
	// TokGlow is a faint accent background behind what has the focus.
	TokGlow
	// TokShadow is the background of the one-cell shadow a panel throws; nothing below 256 colors.
	TokShadow

	tokenCount
)

var tokenNames = [tokenCount]string{
	"surface", "surface_alt", "border", "muted", "selection", "accent", "ok", "error", "attention", "bar", "key",
	"panel", "panel_edge", "pill_ok", "pill_warn", "pill_err", "glow", "shadow",
}

// String returns the token's name, as extensions write it in tone words.
func (t Token) String() string {
	if t < tokenCount {
		return tokenNames[t]
	}
	return fmt.Sprintf("Token(%d)", uint8(t))
}

// TokenNamed returns the token of a name, such as "pill_warn".
func TokenNamed(name string) (Token, bool) {
	for i, n := range tokenNames {
		if n == name {
			return Token(i), true
		}
	}
	return 0, false
}

// ThemeMode is the look a person asks for: [attach] theme in the configuration.
type ThemeMode uint8

// Theme modes.
const (
	// ThemeAuto is dark or light after the terminal's background, dark while it is unknown.
	ThemeAuto ThemeMode = iota
	// ThemeDark is light text on a dark background.
	ThemeDark
	// ThemeLight is dark text on a light background.
	ThemeLight
	// ThemeMono is no color: bold, underline, and inverse only.
	ThemeMono
)

// String returns the mode's configuration word.
func (m ThemeMode) String() string {
	switch m {
	case ThemeDark:
		return "dark"
	case ThemeLight:
		return "light"
	case ThemeMono:
		return "mono"
	}
	return "auto"
}

// ParseThemeMode parses "auto", "dark", "light", or "mono"; empty is auto.
func ParseThemeMode(s string) (ThemeMode, error) {
	for _, m := range [...]ThemeMode{ThemeAuto, ThemeDark, ThemeLight, ThemeMono} {
		if s == m.String() {
			return m, nil
		}
	}
	if s == "" {
		return ThemeAuto, nil
	}
	return 0, fmt.Errorf("theme %q is not auto, dark, light, or mono", s)
}

// Glyphs is which characters drawing may use beyond ASCII: [attach] glyphs in the configuration.
type Glyphs uint8

// Glyph tiers, from fewest to most.
const (
	// GlyphsASCII is plain ASCII: frames of + - |.
	GlyphsASCII Glyphs = iota
	// GlyphsUnicode adds box drawing and a few common symbols every terminal font has.
	GlyphsUnicode
	// GlyphsNerd adds the icons of a Nerd Font, which the person must have installed.
	GlyphsNerd
)

// String returns the tier's configuration word.
func (g Glyphs) String() string {
	switch g {
	case GlyphsASCII:
		return "ascii"
	case GlyphsNerd:
		return "nerd"
	}
	return "unicode"
}

// ParseGlyphs parses "ascii", "unicode", or "nerd"; empty is unicode.
func ParseGlyphs(s string) (Glyphs, error) {
	switch s {
	case "ascii":
		return GlyphsASCII, nil
	case "unicode", "":
		return GlyphsUnicode, nil
	case "nerd":
		return GlyphsNerd, nil
	}
	return 0, fmt.Errorf("glyphs %q is not ascii, unicode, or nerd", s)
}

// Theme gives each Token a style for one terminal. Make one with NewTheme, and a new one when the Caps change.
type Theme struct {
	// Mode is the look in use: dark, light, or mono, never auto.
	Mode ThemeMode
	// Tier is the color tier the styles are made for.
	Tier Colors
	// Glyphs is which characters drawing may use.
	Glyphs Glyphs

	styles [tokenCount]api.Style
}

// The colors of the truecolor tier, dark and light ("Marsh Light").
var (
	darkInk    = rgb(0x14181f) // the background assumed while the terminal's is unknown
	darkText   = rgb(0xe6e2d6)
	darkTeal   = rgb(0x5fe0c0)
	darkAmber  = rgb(0xffb454)
	darkRed    = rgb(0xff6b6b)
	darkGreen  = rgb(0x8fd18a)
	lightPaper = rgb(0xf7f5ef)
	lightText  = rgb(0x1c2027)
	lightTeal  = rgb(0x0f8a72)
	lightAmber = rgb(0xb35c00)
	lightRed   = rgb(0xc4302b)
	lightGreen = rgb(0x2f7d32)
)

type rgbValue struct{ r, g, b uint8 }

func rgb(v uint32) rgbValue { return rgbValue{uint8(v >> 16), uint8(v >> 8), uint8(v)} }

func (c rgbValue) color() api.Color { return api.RGB(c.r, c.g, c.b) }

// mix returns the color a share t (0 to 1) of the way from c to o.
func (c rgbValue) mix(o rgbValue, t float64) rgbValue {
	m := func(a, b uint8) uint8 { return uint8(float64(a) + (float64(b)-float64(a))*t + 0.5) }
	return rgbValue{m(c.r, o.r), m(c.g, o.g), m(c.b, o.b)}
}

// dark reports whether c is a dark color.
func (c rgbValue) dark() bool {
	return 0.2126*float64(c.r)+0.7152*float64(c.g)+0.0722*float64(c.b) < 128
}

// NewTheme returns the theme for mode on a terminal with caps, drawing with glyphs. Mono comes from the mode, from
// NO_COLOR (Caps.NoColor), or from a terminal without color. Auto follows the terminal's background when it is known,
// and is dark until then. Panel and bar backgrounds are mixed from the terminal's real background toward the text
// color, so they sit close to whatever background the person chose.
func NewTheme(mode ThemeMode, glyphs Glyphs, caps Caps) *Theme {
	t := &Theme{Tier: caps.Colors, Glyphs: glyphs}
	var bg rgbValue
	r, g, b, known := paletteRGB(caps.Background)
	if known {
		bg = rgbValue{r, g, b}
	}
	switch {
	case mode == ThemeMono || caps.NoColor || caps.Colors == ColorsNone:
		t.Mode = ThemeMono
	case mode == ThemeAuto && known && !bg.dark():
		t.Mode = ThemeLight
	case mode == ThemeAuto:
		t.Mode = ThemeDark
	default:
		t.Mode = mode
	}
	switch {
	case t.Mode == ThemeMono:
		t.styles = monoStyles()
	case t.Tier == Colors16:
		t.styles = ansiStyles()
	default:
		if !known {
			bg = darkInk
			if t.Mode == ThemeLight {
				bg = lightPaper
			}
		}
		t.styles = trueStyles(t.Mode == ThemeLight, bg)
		if t.Tier == Colors256 {
			for i := range t.styles {
				st := &t.styles[i]
				st.Fg, st.Bg = to256(st.Fg), to256(st.Bg)
			}
		}
	}
	return t
}

// trueStyles returns the styles of the truecolor tier on background bg.
func trueStyles(light bool, bg rgbValue) [tokenCount]api.Style {
	text, accent, amber, red, green, ink := darkText, darkTeal, darkAmber, darkRed, darkGreen, darkInk
	if light {
		text, accent, amber, red, green, ink = lightText, lightTeal, lightAmber, lightRed, lightGreen, lightPaper
	}
	return [tokenCount]api.Style{
		TokSurface:    {},
		TokSurfaceAlt: {Bg: bg.mix(text, 0.06).color(), Fg: text.color()},
		TokBorder:     {Fg: bg.mix(text, 0.32).color()},
		TokMuted:      {Fg: bg.mix(text, 0.58).color()},
		TokSelection:  {Bg: bg.mix(accent, 0.20).color(), Fg: text.color()},
		TokAccent:     {Fg: accent.color()},
		TokOK:         {Fg: green.color()},
		TokError:      {Fg: red.color()},
		TokAttention:  {Fg: amber.color()},
		TokBar:        {Bg: bg.mix(text, 0.12).color(), Fg: bg.mix(text, 0.85).color()},
		TokKey:        {Bg: bg.mix(text, 0.26).color(), Fg: text.color(), Bold: true},
		TokPanel:      {Bg: bg.mix(text, 0.05).color(), Fg: text.color()},
		TokPanelEdge:  {Fg: bg.mix(accent, 0.75).color()},
		TokPillOK:     {Bg: green.color(), Fg: ink.color(), Bold: true},
		TokPillWarn:   {Bg: amber.color(), Fg: ink.color(), Bold: true},
		TokPillErr:    {Bg: red.color(), Fg: ink.color(), Bold: true},
		TokGlow:       {Bg: bg.mix(accent, 0.10).color(), Fg: text.color()},
		TokShadow:     {Bg: bg.mix(rgb(0), shadowShare(light)).color()},
	}
}

// shadowShare is how far a shadow darkens the background.
func shadowShare(light bool) float64 {
	if light {
		return 0.18
	}
	return 0.45
}

// The palette entries of the 16-color tier; the person's terminal theme decides how they look.
const (
	ansiRed    = 1
	ansiGreen  = 2
	ansiYellow = 3
	ansiCyan   = 6
)

// ansiStyles returns the styles of the 16-color tier: the tones wisp drew with before themes.
func ansiStyles() [tokenCount]api.Style {
	fg := func(i uint8) api.Color { return api.PaletteColor(i) }
	return [tokenCount]api.Style{
		TokSurface:    {},
		TokSurfaceAlt: {},
		TokBorder:     {Faint: true},
		TokMuted:      {Faint: true},
		TokSelection:  {Inverse: true},
		TokAccent:     {Fg: fg(ansiCyan)},
		TokOK:         {Fg: fg(ansiGreen)},
		TokError:      {Fg: fg(ansiRed)},
		TokAttention:  {Fg: fg(ansiYellow)},
		TokBar:        {Inverse: true},
		TokKey:        {Inverse: true, Bold: true},
		TokPanel:      {},
		TokPanelEdge:  {Fg: fg(ansiCyan)},
		TokPillOK:     {Inverse: true, Fg: fg(ansiGreen)},
		TokPillWarn:   {Inverse: true, Fg: fg(ansiYellow)},
		TokPillErr:    {Inverse: true, Fg: fg(ansiRed)},
		TokGlow:       {Bold: true},
	}
}

// monoStyles returns the styles without color: bold, underline, and inverse, so that nothing depends on color.
func monoStyles() [tokenCount]api.Style {
	return [tokenCount]api.Style{
		TokSelection: {Inverse: true},
		TokAccent:    {Bold: true},
		TokError:     {Bold: true},
		TokAttention: {Bold: true},
		TokBar:       {Inverse: true},
		TokKey:       {Inverse: true, Bold: true},
		TokPanelEdge: {Bold: true},
		TokPillOK:    {Inverse: true},
		TokPillWarn:  {Inverse: true, Bold: true},
		TokPillErr:   {Inverse: true, Bold: true, Underline: api.UnderlineSingle},
		TokGlow:      {Bold: true},
	}
}

// Style returns the style of tok; the zero style for a token the theme does not know.
func (t *Theme) Style(tok Token) api.Style {
	if t == nil || tok >= tokenCount {
		return api.Style{}
	}
	return t.styles[tok]
}

// Add returns st with tok's style laid over it: tok's colors and underline where it sets them, and its attributes
// added to st's.
func (t *Theme) Add(st api.Style, tok Token) api.Style {
	o := t.Style(tok)
	if !o.Fg.IsZero() {
		st.Fg = o.Fg
	}
	if !o.Bg.IsZero() {
		st.Bg = o.Bg
	}
	if o.Underline != "" {
		st.Underline = o.Underline
	}
	st.Bold = st.Bold || o.Bold
	st.Faint = st.Faint || o.Faint
	st.Italic = st.Italic || o.Italic
	st.Inverse = st.Inverse || o.Inverse
	return st
}

// Frame returns the border of a panel's frame at the theme's glyph tier: rounded, or heavy for emphasis, and plain
// ASCII without box drawing.
func (t *Theme) Frame(heavy bool) BorderStyle {
	switch {
	case t != nil && t.Glyphs == GlyphsASCII:
		return BorderASCII
	case heavy:
		return BorderHeavy
	}
	return BorderRounded
}

// DashedFrame returns the border of a panel set aside: dashed lines with rounded corners, or plain ASCII.
func (t *Theme) DashedFrame() BorderStyle {
	if t != nil && t.Glyphs == GlyphsASCII {
		return BorderASCII
	}
	return BorderDashed
}

// icons are the symbols Icon knows: a Nerd Font icon, a Unicode symbol, and plain ASCII. Every one is a single
// narrow cell.
var icons = map[string][3]string{
	"rec":       {"", "●", "*"},
	"ok":        {"", "✓", "+"},
	"fail":      {"", "✗", "x"},
	"warn":      {"", "▲", "!"},
	"attention": {"", "!", "!"},
	"prompt":    {"", "❯", ">"},
	"agent":     {"\U000f06a9", "◆", "*"},
	"group":     {"", "▸", ">"},
	"host":      {"", "@", "@"},
	"masked":    {"", "•", "*"},
	"wait":      {"", "…", "~"},
	"menu":      {"", "≡", "="},
	"note":      {"", "¶", "#"},
	"edge":      {"▌", "▌", "|"},
	"sep":       {"▏", "▏", "|"},
	"dot":       {"", "•", "*"},
}

// Icon returns the symbol called name at the theme's glyph tier, falling back from Nerd Font to Unicode to ASCII;
// empty for a name it does not know.
func (t *Theme) Icon(name string) string {
	return IconAt(name, t.glyphs())
}

// IconAt is Icon for a glyph tier.
func IconAt(name string, g Glyphs) string {
	i, ok := icons[name]
	if !ok {
		return ""
	}
	switch g {
	case GlyphsNerd:
		return i[0]
	case GlyphsUnicode:
		return i[1]
	}
	return i[2]
}

func (t *Theme) glyphs() Glyphs {
	if t == nil {
		return GlyphsUnicode
	}
	return t.Glyphs
}
