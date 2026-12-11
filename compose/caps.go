package compose

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// Colors is how many colors a terminal shows, from most to fewest. The zero value is the most.
type Colors uint8

// Color tiers.
const (
	// ColorsTrue is 24-bit color.
	ColorsTrue Colors = iota
	// Colors256 is the 256-color palette.
	Colors256
	// Colors16 is the 16 ANSI colors, written as SGR 30 to 37, 90 to 97, and their backgrounds.
	Colors16
	// ColorsNone is no color at all: attributes only.
	ColorsNone
)

// String returns the tier's name: "truecolor", "256", "16", or "mono".
func (c Colors) String() string {
	switch c {
	case Colors256:
		return "256"
	case Colors16:
		return "16"
	case ColorsNone:
		return "mono"
	}
	return "truecolor"
}

// ParseColors parses a color tier as people write it: "truecolor" (or "24bit"), "256", "16", or "mono".
func ParseColors(s string) (Colors, error) {
	switch s {
	case "truecolor", "24bit":
		return ColorsTrue, nil
	case "256":
		return Colors256, nil
	case "16":
		return Colors16, nil
	case "mono":
		return ColorsNone, nil
	}
	return 0, fmt.Errorf("colors %q is not truecolor, 256, 16, or mono", s)
}

// Caps is what the person's terminal can show, as far as a view knows. The zero value claims everything, which is
// what Screen writes when nobody says otherwise; DetectCaps starts from the environment and stays on the safe side,
// and Learn upgrades it as the terminal answers CapsQuery.
//
// Screen downgrades every style it writes to its Caps (see Screen.SetCaps), so nothing above it needs to know the
// tier to stay correct; a Theme uses it to choose the tones that look best at the tier.
type Caps struct {
	// Colors is the color tier.
	Colors Colors
	// PlainUnderline writes curly, double, dotted, and dashed underlines as single ones; terminals that do not know
	// the colon forms of SGR 4 may take them for other attributes.
	PlainUnderline bool
	// NoUnderlineColor leaves underline colors (SGR 58) out.
	NoUnderlineColor bool
	// NoLinks leaves hyperlinks (OSC 8) out.
	NoLinks bool
	// AmbiguousWide is for a terminal that may draw East Asian ambiguous characters, box drawing and block elements
	// among them, two cells wide: Screen then writes box drawing and block elements as ASCII look-alikes (- | + #)
	// and places the cursor again after every other cell that is not plain ASCII.
	AmbiguousWide bool
	// NoColor is the person's request for no color in what the view draws itself (NO_COLOR): a Theme then uses
	// bold, underline, and inverse only. It changes nothing in how a session's own colors are written.
	NoColor bool
	// Sync reports that the terminal confirmed synchronized output (mode 2026).
	Sync bool
	// Kitty reports that the terminal answered the kitty keyboard protocol's query.
	Kitty bool
	// Tmux reports that the view runs inside tmux, which answers queries itself and passes on only what its own
	// configuration allows.
	Tmux bool
	// Background is the terminal's background color from its OSC 11 reply; the zero color while unknown.
	Background api.Color
	// Foreground is the terminal's foreground color from its OSC 10 reply; the zero color while unknown.
	Foreground api.Color
	// Terminal is the terminal's name and version from its XTVERSION reply, such as "kitty(0.35.2)".
	Terminal string
	// Answered reports that the reply to the last query (primary device attributes) came: every reply the terminal
	// gives has arrived.
	Answered bool
}

// CapsQuery asks a terminal what it is and can do: its name and version (XTVERSION), whether it knows synchronized
// output (DECRQM 2026), and its foreground and background colors (OSC 10 and 11). The primary device attributes
// request comes last: every terminal answers it, and in order, so its reply marks the end of the others. A view
// writes this once and never waits for the answers; see ScanReply and Caps.Learn.
//
// It deliberately does not query the kitty keyboard flags. Kitty stops honoring its own scroll shortcuts after a
// client reads that reply and then enables the protocol, so wisp only mirrors the session's flags when it has to.
const CapsQuery = "\x1b[>0q\x1b[?2026$p\x1b]10;?\x1b\\\x1b]11;?\x1b\\\x1b[c"

// DetectCaps returns what the environment tells of the terminal (COLORTERM, NO_COLOR, TERM, TMUX), erring on the
// side of less: a terminal that can do more says so when it answers CapsQuery.
func DetectCaps(getenv func(string) string) Caps {
	term := strings.ToLower(getenv("TERM"))
	colorterm := strings.ToLower(getenv("COLORTERM"))
	c := Caps{
		Colors:           Colors16,
		PlainUnderline:   true,
		NoUnderlineColor: true,
		NoColor:          getenv("NO_COLOR") != "",
		Tmux:             getenv("TMUX") != "",
	}
	switch {
	case term == "dumb":
		c.Colors, c.NoLinks = ColorsNone, true
		return c
	case term == "linux":
		c.NoLinks = true
		return c
	case colorterm == "truecolor" || colorterm == "24bit" || strings.HasSuffix(term, "-direct"):
		c.Colors = ColorsTrue
	case strings.Contains(term, "256color"):
		c.Colors = Colors256
	}
	if !c.Tmux && modernTerm(term) {
		c.Colors, c.PlainUnderline, c.NoUnderlineColor = ColorsTrue, false, false
	}
	return c
}

// modernTerm reports whether a TERM value or a terminal's XTVERSION name belongs to a terminal known to show 24-bit
// color, styled and colored underlines, and hyperlinks.
func modernTerm(name string) bool {
	name = strings.ToLower(name)
	for _, p := range [...]string{"xterm-kitty", "kitty", "xterm-ghostty", "ghostty", "foot", "wezterm", "contour",
		"iterm2", "alacritty"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ReplyKind says what a terminal's reply to CapsQuery answers.
type ReplyKind uint8

// Reply kinds.
const (
	// ReplyVersion is the terminal's name and version (XTVERSION): Text.
	ReplyVersion ReplyKind = iota + 1
	// ReplyMode is a private mode's state (DECRPM): Mode and State.
	ReplyMode
	// ReplyKitty is the kitty keyboard protocol's flags: State.
	ReplyKitty
	// ReplyBackground is the background color (OSC 11): Color.
	ReplyBackground
	// ReplyAttributes is the primary device attributes, the last reply.
	ReplyAttributes
	// ReplyForeground is the foreground color (OSC 10): Color.
	ReplyForeground
)

// Reply is one reply of a terminal to CapsQuery; Kind says which of the other fields it fills.
type Reply struct {
	Kind ReplyKind
	// Text is the terminal's name and version (ReplyVersion).
	Text string
	// Mode and State are a private mode and its DECRPM state (ReplyMode): 1 or 2 known, 3 always set, 0 or 4 not.
	// State also holds the kitty keyboard protocol's flags (ReplyKitty).
	Mode, State int
	// Color is the background or foreground color (ReplyBackground, ReplyForeground).
	Color api.Color
}

// maxReply bounds a reply; longer input is never taken for one.
const maxReply = 256

// ScanReply looks for a reply to CapsQuery at the start of b, as a terminal sends it among the person's keys. It
// returns the reply's length when b starts with a whole one, or partial when b could be the start of one and more
// bytes are needed to tell. Replies are recognized by their shape, so one that comes late, or answers a query sent
// by a view before this one, is still found: no reply is ever a key, and none must reach a program.
//
// The shapes are DCS > | ... ST, CSI ? ... $ y, CSI ? ... u, CSI ? ... c, and OSC 10, 11, or 12 ending in ST or BEL.
// The beginnings of DCS and OSC are also Alt-P and Alt-]; a caller that waits for more bytes after them takes them
// as keys when none follow.
func ScanReply(b []byte) (n int, partial bool) {
	if len(b) == 0 || b[0] != 0x1b {
		return 0, false
	}
	if len(b) == 1 {
		return 0, true
	}
	switch b[1] {
	case '[':
		return scanCSIReply(b)
	case 'P':
		return scanStringReply(b, ">|")
	case ']':
		for _, p := range [...]string{"10;", "11;", "12;"} {
			if n, partial := scanStringReply(b, p); n > 0 || partial {
				return n, partial
			}
		}
	}
	return 0, false
}

// scanCSIReply scans CSI ? params ( $ y | u | c ).
func scanCSIReply(b []byte) (int, bool) {
	if len(b) == 2 {
		return 0, true
	}
	if b[2] != '?' {
		return 0, false
	}
	for i := 3; i < len(b) && i < maxReply; i++ {
		switch c := b[i]; {
		case c >= '0' && c <= '9' || c == ';':
		case c == 'u' || c == 'c':
			return i + 1, false
		case c == '$':
			if i+1 == len(b) {
				return 0, true
			}
			if b[i+1] == 'y' {
				return i + 2, false
			}
			return 0, false
		default:
			return 0, false
		}
	}
	return 0, len(b) < maxReply
}

// scanStringReply scans ESC x prefix ... ST (or BEL), where b[1] is x.
func scanStringReply(b []byte, prefix string) (int, bool) {
	rest := b[2:]
	if len(rest) < len(prefix) {
		return 0, strings.HasPrefix(prefix, string(rest))
	}
	if string(rest[:len(prefix)]) != prefix {
		return 0, false
	}
	for i := 2 + len(prefix); i < len(b) && i < maxReply; i++ {
		switch c := b[i]; {
		case c == 0x07:
			return i + 1, false
		case c == 0x1b:
			if i+1 == len(b) {
				return 0, true
			}
			if b[i+1] == '\\' {
				return i + 2, false
			}
			return 0, false
		case c < 0x20 || c == 0x7f:
			return 0, false
		}
	}
	return 0, len(b) < maxReply
}

// ParseReply reads one reply that ScanReply found; ok is false for a reply it cannot read.
func ParseReply(seq []byte) (r Reply, ok bool) {
	if n, _ := ScanReply(seq); n != len(seq) || n == 0 {
		return Reply{}, false
	}
	switch seq[1] {
	case 'P':
		body := stringBody(seq[4:])
		return Reply{Kind: ReplyVersion, Text: string(body)}, true
	case ']':
		kind := ReplyBackground
		switch string(seq[2:5]) {
		case "11;":
		case "10;":
			kind = ReplyForeground
		default:
			return Reply{}, false
		}
		c, ok := parseXColor(string(stringBody(seq[5:])))
		return Reply{Kind: kind, Color: c}, ok
	}
	params := seq[3 : len(seq)-1]
	switch seq[len(seq)-1] {
	case 'c':
		return Reply{Kind: ReplyAttributes}, true
	case 'u':
		n, _ := strconv.Atoi(string(params))
		return Reply{Kind: ReplyKitty, State: n}, true
	}
	mode, state, found := bytes.Cut(bytes.TrimSuffix(params, []byte("$")), []byte(";"))
	if !found {
		return Reply{}, false
	}
	m, err1 := strconv.Atoi(string(mode))
	s, err2 := strconv.Atoi(string(state))
	if err1 != nil || err2 != nil {
		return Reply{}, false
	}
	return Reply{Kind: ReplyMode, Mode: m, State: s}, true
}

// stringBody returns the text of a string sequence without its terminator.
func stringBody(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == 0x07 {
		return b[:n-1]
	}
	return bytes.TrimSuffix(b, []byte("\x1b\\"))
}

// parseXColor reads a color as terminals report it: rgb:R/G/B with one to four hex digits per channel, rgba: with
// an alpha that is ignored, or #rrggbb.
func parseXColor(s string) (api.Color, bool) {
	if strings.HasPrefix(s, "#") {
		c, err := api.ParseColor(s)
		return c, err == nil
	}
	var body string
	switch {
	case strings.HasPrefix(s, "rgb:"):
		body = s[4:]
	case strings.HasPrefix(s, "rgba:"):
		body = s[5:]
	default:
		return api.Color{}, false
	}
	parts := strings.Split(body, "/")
	if len(parts) < 3 {
		return api.Color{}, false
	}
	var ch [3]uint8
	for i := range ch {
		p := parts[i]
		if len(p) < 1 || len(p) > 4 {
			return api.Color{}, false
		}
		v, err := strconv.ParseUint(p, 16, 16)
		if err != nil {
			return api.Color{}, false
		}
		// Scale to eight bits: "f" is 255, as is "ffff".
		maxV := uint64(1)<<(4*len(p)) - 1
		ch[i] = uint8((v*255 + maxV/2) / maxV)
	}
	return api.RGB(ch[0], ch[1], ch[2]), true
}

// Learn adds what a reply tells and reports whether c changed. A reply never lowers what c claims, except that
// tmux, which answers for itself, keeps the outer terminal's abilities unknown.
func (c *Caps) Learn(r Reply) bool {
	was := *c
	switch r.Kind {
	case ReplyVersion:
		c.Terminal = r.Text
		if strings.HasPrefix(strings.ToLower(r.Text), "tmux") {
			c.Tmux = true
		} else if !c.Tmux && modernTerm(r.Text) {
			c.Colors, c.PlainUnderline, c.NoUnderlineColor, c.NoLinks = ColorsTrue, false, false, false
		}
	case ReplyMode:
		if r.Mode == 2026 && r.State >= 1 && r.State <= 3 {
			c.Sync = true
		}
	case ReplyKitty:
		c.Kitty = true
	case ReplyBackground:
		c.Background = r.Color
	case ReplyForeground:
		c.Foreground = r.Color
	case ReplyAttributes:
		c.Answered = true
	}
	return *c != was
}

// writing returns the part of c that changes what Screen writes.
func (c Caps) writing() Caps {
	return Caps{Colors: c.Colors, PlainUnderline: c.PlainUnderline, NoUnderlineColor: c.NoUnderlineColor, NoLinks: c.NoLinks,
		AmbiguousWide: c.AmbiguousWide}
}

// style returns st as the terminal can show it.
func (c Caps) style(st api.Style) api.Style {
	if c.PlainUnderline && st.Underline != "" {
		st.Underline = api.UnderlineSingle
	}
	if c.NoUnderlineColor || c.Colors == ColorsNone {
		st.UnderlineColor = api.Color{}
	}
	if c.NoLinks {
		st.Link = ""
	}
	switch c.Colors {
	case Colors256:
		st.Fg, st.Bg, st.UnderlineColor = to256(st.Fg), to256(st.Bg), to256(st.UnderlineColor)
	case Colors16:
		st.Fg, st.Bg, st.UnderlineColor = to16(st.Fg), to16(st.Bg), to16(st.UnderlineColor)
	case ColorsNone:
		// A background color marks something, such as a selection; inverse keeps it visible.
		if !st.Bg.IsZero() && !st.Inverse {
			st.Inverse = true
		}
		st.Fg, st.Bg = api.Color{}, api.Color{}
	}
	return st
}

// to256 returns c as a palette color: an RGB color becomes the nearest entry of the color cube or the gray ramp,
// which, unlike entries 0 to 15, the person's terminal theme does not change.
func to256(c api.Color) api.Color {
	r, g, b, ok := c.RGB()
	if !ok {
		return c
	}
	return api.PaletteColor(Nearest256(r, g, b))
}

// to16 returns c as one of the 16 ANSI colors.
func to16(c api.Color) api.Color {
	if i, ok := c.Palette(); ok && i < 16 {
		return c
	}
	r, g, b, ok := paletteRGB(c)
	if !ok {
		return c
	}
	best, bestD := 0, -1
	for i, p := range ansi16 {
		if d := distance(r, g, b, p[0], p[1], p[2]); bestD < 0 || d < bestD {
			best, bestD = i, d
		}
	}
	return api.PaletteColor(uint8(best))
}

// ansi16 is xterm's default look of the 16 ANSI colors.
var ansi16 = [16][3]uint8{
	{0, 0, 0}, {205, 0, 0}, {0, 205, 0}, {205, 205, 0}, {0, 0, 238}, {205, 0, 205}, {0, 205, 205}, {229, 229, 229},
	{127, 127, 127}, {255, 0, 0}, {0, 255, 0}, {255, 255, 0}, {92, 92, 255}, {255, 0, 255}, {0, 255, 255},
	{255, 255, 255},
}

// cubeLevels are the channel values of the 256-color palette's 6x6x6 cube.
var cubeLevels = [6]uint8{0, 95, 135, 175, 215, 255}

// paletteRGB returns the RGB value of an RGB color, or of a palette color as xterm shows it by default.
func paletteRGB(c api.Color) (r, g, b uint8, ok bool) {
	if r, g, b, ok := c.RGB(); ok {
		return r, g, b, true
	}
	i, ok := c.Palette()
	switch {
	case !ok:
		return 0, 0, 0, false
	case i < 16:
		p := ansi16[i]
		return p[0], p[1], p[2], true
	case i < 232:
		i -= 16
		return cubeLevels[i/36], cubeLevels[i/6%6], cubeLevels[i%6], true
	}
	v := 8 + 10*(i-232)
	return v, v, v, true
}

// Nearest256 returns the entry of the 256-color palette's cube or gray ramp (16 to 255) closest to an RGB color.
func Nearest256(r, g, b uint8) uint8 {
	level := func(v uint8) int {
		best := 0
		for i, l := range cubeLevels {
			if absDiff(v, l) < absDiff(v, cubeLevels[best]) {
				best = i
			}
		}
		return best
	}
	ri, gi, bi := level(r), level(g), level(b)
	cube := uint8(16 + 36*ri + 6*gi + bi)
	cubeD := distance(r, g, b, cubeLevels[ri], cubeLevels[gi], cubeLevels[bi])
	avg := (int(r) + int(g) + int(b)) / 3
	gi2 := min(max((avg-8+5)/10, 0), 23)
	gv := uint8(8 + 10*gi2)
	if distance(r, g, b, gv, gv, gv) < cubeD {
		return uint8(232 + gi2)
	}
	return cube
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

// distance is the squared distance of two colors, weighted for how strongly the eye tells the channels apart.
func distance(r1, g1, b1, r2, g2, b2 uint8) int {
	dr, dg, db := int(r1)-int(r2), int(g1)-int(g2), int(b1)-int(b2)
	return 2*dr*dr + 4*dg*dg + 3*db*db
}
