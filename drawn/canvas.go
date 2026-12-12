package drawn

import (
	"strings"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// spanRect is where a clickable span of text lies on a surface, counted from 0.
type spanRect struct {
	id       int
	row, col int
	cols     int
}

// extCanvas is the ext.Canvas of one band, layer, or box frame during one Draw call: a compose.Canvas that records
// its clickable spans.
type extCanvas struct {
	c     *compose.Canvas
	tones *tones
	spans []spanRect
	state string // the tone word "state" of a box frame
}

func (lc *extCanvas) Size() (int, int) { return lc.c.Size() }

func (lc *extCanvas) Width(text string) int { return compose.TextWidth(text) }

func (lc *extCanvas) Text(row, col int, text, tone string, span int) int {
	st := lc.tones.style(tone, lc.state)
	end := lc.c.Text(col-1, row-1, text, st)
	if span > 0 && end > col-1 {
		lc.spans = append(lc.spans, spanRect{id: span, row: row - 1, col: col - 1, cols: end - (col - 1)})
	}
	return end + 1
}

func (lc *extCanvas) Box(row, col, rows, cols int, tone, kind string) {
	th := lc.tones.theme
	b := th.Frame(kind == "heavy")
	if kind == "dashed" {
		b = th.DashedFrame()
	}
	lc.c.Border(compose.Rect{X: col - 1, Y: row - 1, Cols: cols, Rows: rows}, b, lc.tones.style(tone, lc.state))
}

func (lc *extCanvas) Fill(row, col, rows, cols int, tone string, ch rune) {
	s := " "
	if ch != 0 {
		s = string(ch)
	}
	lc.c.Fill(compose.Rect{X: col - 1, Y: row - 1, Cols: cols, Rows: rows}, s, lc.tones.style(tone, lc.state))
}

// spanAt returns the span at a cell of the surface, 0 when none.
func spanAt(spans []spanRect, x, y int) int {
	for i := len(spans) - 1; i >= 0; i-- {
		s := spans[i]
		if y == s.row && x >= s.col && x < s.col+s.cols {
			return s.id
		}
	}
	return 0
}

// tones turns the tone words extensions use into styles of the view's theme. Unknown words are ignored.
type tones struct {
	theme *compose.Theme
	rgb   bool
}

func (t *tones) style(tone, state string) api.Style {
	var st api.Style
	th := t.theme
	if th == nil {
		th = compose.NewTheme(compose.ThemeDark, compose.GlyphsUnicode, compose.Caps{Colors: compose.Colors16})
	}
	for w := range strings.SplitSeq(tone, "+") {
		w = strings.TrimSpace(w)
		if t.rgb && th.Mode != compose.ThemeMono {
			color, background := strings.CutPrefix(w, "bg:")
			if len(color) == 7 && color[0] == '#' {
				if c, err := api.ParseColor(color); err == nil {
					if background {
						st.Bg = c
					} else {
						st.Fg = c
					}
				}
				continue
			}
		}
		switch w {
		case "dim":
			st.Faint = true
		case "bold":
			st.Bold = true
		case "underline":
			st.Underline = api.UnderlineSingle
		case "inverse":
			st.Inverse = true
		case "state", "state_bold":
			switch state {
			case "attention":
				st = th.Add(st, compose.TokAttention)
			case "ok":
				st = th.Add(st, compose.TokOK)
			case "dim":
				st = th.Add(st, compose.TokMuted)
			default:
				st = th.Add(st, compose.TokAccent)
			}
			if w == "state_bold" {
				st.Bold = true
			}
		default:
			if tok, ok := compose.TokenNamed(w); ok {
				st = th.Add(st, tok)
			}
		}
	}
	return st
}
