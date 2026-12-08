package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn"
	"github.com/nmeilick/wisp/render"
	"github.com/nmeilick/wisp/render/fonts"
)

// screenFlags are the flags that shape a printed screen, shared by view, wait, run, and do.
type screenFlags struct {
	tail     int
	region   string
	maxBytes int64
	numbers  bool
	styles   bool
}

func (s *screenFlags) define(fs *pflag.FlagSet) {
	fs.IntVar(&s.tail, "tail", 0, "only the last N lines")
	fs.StringVar(&s.region, "region", "", "only the 1-based rectangle ROW:COL:ROWS:COLS")
	fs.Int64Var(&s.maxBytes, "max-bytes", 0, "cut the text to at most N bytes")
	fs.BoolVar(&s.numbers, "numbers", false, "put row numbers before the lines: 1 for the top visible row, 0 and below for history")
	fs.BoolVar(&s.styles, "styles", false, "after the text, the runs of cells styled other than most")
}

// spec fills the shared members of a view spec.
func (s *screenFlags) spec(v *api.ViewSpec) error {
	if s.tail < 0 || s.maxBytes < 0 {
		return usage("--tail and --max-bytes must not be negative")
	}
	v.Tail = s.tail
	v.MaxBytes = s.maxBytes
	if s.region != "" {
		r, err := parseRegion(s.region)
		if err != nil {
			return usage("--region: %v", err)
		}
		v.Region = r
	}
	return nil
}

// viewAfterFlags are --view and --view-changed of commands that wait.
type viewAfterFlags struct {
	view    bool
	changed bool
	stats   bool
	screenFlags
}

func (f *viewAfterFlags) define(fs *pflag.FlagSet) {
	fs.BoolVar(&f.view, "view", false, "print the screen after the outcome line")
	fs.BoolVar(&f.stats, "stats", false, "add what the program did while waiting to the outcome line")
	fs.BoolVar(&f.changed, "view-changed", false, "print only the lines that changed since the start")
	f.screenFlags.define(fs)
}

// spec returns the view a wait adds to its result, or nil.
func (f *viewAfterFlags) spec(since uint64, after api.InputRef) (*api.ViewSpec, error) {
	if !f.view && !f.changed {
		if f.tail != 0 || f.region != "" || f.maxBytes != 0 || f.numbers || f.styles {
			return nil, usage("--tail, --region, --max-bytes, --numbers, and --styles go with --view or --view-changed")
		}
		return nil, nil
	}
	if f.view && f.changed {
		return nil, usage("give --view or --view-changed, not both")
	}
	v := &api.ViewSpec{}
	if f.styles {
		v.Format = api.FormatGrid
	}
	if err := f.screenFlags.spec(v); err != nil {
		return nil, err
	}
	if f.changed {
		if since != 0 {
			v.Since = since
		} else if !after.IsZero() {
			v.AfterInput = after
		} else {
			v.AfterInput = api.LatestInput()
		}
	}
	return v, nil
}

func (a *app) viewCommand() *cobra.Command {
	var sf screenFlags
	var format, since, out, group, size string
	var scrollback, unwrap, jsonOut bool
	var po pngFlags
	cmd := &cobra.Command{
		Use:     "view <session> | --group NAME [--size WxH]",
		Aliases: []string{"screen"},
		Short:   "print the screen",
		Long: `Prints the visible screen of the session as text, an ended session's final screen included.

formats:
  plain   the text, trailing blanks trimmed (the default)
  vt      the text with the escape sequences that reproduce colors and attributes
  html    an HTML fragment with inline styles
  grid    the structured cell grid as JSON (text runs with styles)
  png     an image of the screen, to -o FILE or stdout (see 'png')

--group NAME shows a whole group as a drawn attach shows it instead, its extensions included (run once, without their
later timers); --size sets its size in cells (default: the front session's size, else 120x40).

--styles prints, after the text, the style most cells have ("base: ...") and a line per run of cells styled
otherwise: ROW:FIRST-LAST, the attributes that differ, and the text, such as 3:5-12 fg=1 bold "ERROR".`,
		Example: `  wisp view build
  wisp view 2 -j
  wisp view build --since 1234
  wisp view 2 --styles
  wisp view 2 -f png -o shot.png`,
		Args: rangeArgs(0, 1, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if (group == "") == (len(args) == 0) {
				return usage("give a session or --group NAME")
			}
			if size != "" && group == "" {
				return usage("--size goes with --group")
			}
			v := api.ViewSpec{Format: api.Format(format), Scrollback: scrollback, Unwrap: unwrap}
			switch format {
			case "plain", "vt", "html", "grid":
			case "png":
				v.Format = api.FormatGrid
			default:
				return usage("--format %q: expected plain, vt, html, grid, or png", format)
			}
			if sf.styles && format != "plain" {
				return usage("--styles goes with the plain format")
			}
			if err := sf.spec(&v); err != nil {
				return err
			}
			if group != "" {
				if scrollback || unwrap || since != "" {
					return usage("--group takes no --scrollback, --unwrap, or --since")
				}
				gs, err := a.groupScreen(ctx, group, size)
				if err != nil {
					return err
				}
				if format == "png" {
					return a.writePNG(ctx, cmd, gs, v, out, po, jsonOut)
				}
				if out != "" {
					return usage("-o goes with --format png")
				}
				scr, err := gs.Screen(ctx, v)
				if err != nil {
					return err
				}
				if jsonOut || format == "grid" {
					return a.printJSON(map[string]any{"screen": scr, "group": group})
				}
				var grid *api.Screen
				if sf.styles {
					gv := v
					gv.Format = api.FormatGrid
					g, err := gs.Screen(ctx, gv)
					if err != nil {
						return err
					}
					grid = &g
				}
				return a.printScreen(scr, grid, sf.numbers)
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			if err := a.viewSince(ctx, s, since, &v); err != nil {
				return err
			}
			if format == "png" {
				return a.writePNG(ctx, cmd, s, v, out, po, jsonOut)
			}
			if out != "" {
				return usage("-o goes with --format png")
			}
			scr, err := s.Screen(ctx, v)
			if err != nil {
				return err
			}
			if jsonOut {
				info, err := s.Status(ctx)
				if err != nil {
					return err
				}
				return a.printJSON(map[string]any{"screen": scr, "session": info})
			}
			if format == "grid" {
				return a.printJSON(map[string]any{"screen": scr})
			}
			var grid *api.Screen
			if sf.styles {
				gv := v
				gv.Format = api.FormatGrid
				g, err := s.Screen(ctx, gv)
				if err != nil {
					return err
				}
				grid = &g
			}
			return a.printScreen(scr, grid, sf.numbers)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&format, "format", "f", "plain", "plain, vt, html, grid, or png")
	f.BoolVarP(&scrollback, "scrollback", "s", false, "include the history above the screen")
	f.BoolVar(&unwrap, "unwrap", false, "join rows the terminal wrapped into one line")
	f.StringVar(&since, "since", "", "only lines that changed after SEQ, the latest 'input', or the program's 'start'")
	sf.define(f)
	f.StringVarP(&out, "output", "o", "", "with --format png: write the image to FILE ('-' for stdout)")
	po.define(f)
	f.BoolVarP(&jsonOut, "json", "j", false, "print the screen and the session's status as JSON")
	f.StringVar(&group, "group", "", "show group NAME as a drawn attach shows it, extensions included")
	f.StringVar(&size, "size", "", "with --group: the size WxH (default: the front session's, else 120x40)")
	return cmd
}

// viewSince applies --since SEQ|input|start.
func (a *app) viewSince(ctx context.Context, s wisp.Session, since string, v *api.ViewSpec) error {
	switch since {
	case "":
	case "input":
		v.AfterInput = api.LatestInput()
	case "start":
		info, err := s.Status(ctx)
		if err != nil {
			return err
		}
		if info.Activity != nil {
			v.Since = info.Activity.StartSeq
		}
	default:
		n, err := strconv.ParseUint(since, 10, 64)
		if err != nil {
			return usage("--since %q: expected a seq, 'input', or 'start'", since)
		}
		v.Since = n
	}
	return nil
}

// printScreen writes a screen's text, with row numbers and styles when asked.
func (a *app) printScreen(scr api.Screen, grid *api.Screen, numbers bool) error {
	text := scr.Text
	if numbers {
		text = numberLines(text, scr.LineRows)
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if _, err := io.WriteString(a.stdout, text); err != nil {
		return err
	}
	if grid != nil && grid.Grid != nil {
		_, err := io.WriteString(a.stdout, styleLines(*grid.Grid, grid.Cols))
		return err
	}
	return nil
}

// numberLines puts each line's row number in front of it: 1 for the top visible row, 0 and below for history.
func numberLines(text string, rows []int64) string {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	width := 1
	for i := range lines {
		n := int64(i + 1)
		if i < len(rows) {
			n = rows[i]
		}
		if w := len(strconv.FormatInt(n, 10)); w > width {
			width = w
		}
	}
	var b strings.Builder
	for i, l := range lines {
		n := int64(i + 1)
		if i < len(rows) {
			n = rows[i]
		}
		fmt.Fprintf(&b, "%*d  %s\n", width, n, l)
	}
	return b.String()
}

// styleLines describes a grid's styles: the base style (the one most cells have, blanks included) and every run
// styled otherwise. At most 200 runs print.
func styleLines(g api.Grid, cols int) string {
	count := map[int]int{}
	total := 0
	for _, l := range g.Lines {
		used := 0
		for _, r := range l.Runs {
			cells := r.Cells
			if cells == 0 {
				cells = runeLen(r.Text)
			}
			count[r.Style] += cells
			used += cells
		}
		if cols > used {
			count[0] += cols - used
		}
		total++
	}
	base := 0
	for s, n := range count {
		if n > count[base] || n == count[base] && s < base {
			base = s
		}
	}
	style := func(i int) api.Style {
		if i >= 0 && i < len(g.Styles) {
			return g.Styles[i]
		}
		return api.Style{}
	}
	var b strings.Builder
	b.WriteString("base: " + describeStyle(style(base), api.Style{}) + "\n")
	printed := 0
	for _, l := range g.Lines {
		for _, r := range l.Runs {
			if r.Style == base {
				continue
			}
			if printed == 200 {
				b.WriteString("...\n")
				return b.String()
			}
			cells := r.Cells
			if cells == 0 {
				cells = runeLen(r.Text)
			}
			fmt.Fprintf(&b, "%d:%d-%d %s %q\n", l.Row, r.Col, r.Col+cells-1, describeStyle(style(r.Style), style(base)), r.Text)
			printed++
		}
	}
	return b.String()
}

// describeStyle lists the attributes of s that differ from base; "default" when none do and base is empty.
func describeStyle(s, base api.Style) string {
	var parts []string
	color := func(name string, c, bc api.Color) {
		if c != bc {
			parts = append(parts, name+"="+c.String())
		}
	}
	color("fg", s.Fg, base.Fg)
	color("bg", s.Bg, base.Bg)
	if s.Underline != base.Underline {
		if s.Underline == "" {
			parts = append(parts, "underline=false")
		} else {
			parts = append(parts, "underline="+string(s.Underline))
		}
	}
	color("underline_color", s.UnderlineColor, base.UnderlineColor)
	flag := func(name string, v, bv bool) {
		switch {
		case v && !bv:
			parts = append(parts, name)
		case !v && bv:
			parts = append(parts, name+"=false")
		}
	}
	flag("bold", s.Bold, base.Bold)
	flag("faint", s.Faint, base.Faint)
	flag("italic", s.Italic, base.Italic)
	flag("blink", s.Blink, base.Blink)
	flag("inverse", s.Inverse, base.Inverse)
	flag("invisible", s.Invisible, base.Invisible)
	flag("strikethrough", s.Strikethrough, base.Strikethrough)
	flag("overline", s.Overline, base.Overline)
	if s.Link != base.Link {
		parts = append(parts, "link="+strconv.Quote(s.Link))
	}
	if len(parts) == 0 {
		return "default"
	}
	return strings.Join(parts, " ")
}

// pngFlags shape a rendered image.
type pngFlags struct {
	fonts    []string
	fontSize int
	scale    int
	theme    string
	cursor   bool
}

func (p *pngFlags) define(fs *pflag.FlagSet) {
	fs.StringSliceVar(&p.fonts, "font", nil, "fonts for the image: built-in names, 'default', 'bitmap', or font file paths")
	fs.IntVar(&p.fontSize, "font-size", 0, "TrueType font size in pixels")
	fs.IntVar(&p.scale, "scale", 0, "enlarge the image by a whole factor, 1 to 4")
	fs.StringVar(&p.theme, "palette", "", "color theme: "+strings.Join(render.ThemeNames(), ", ")+", or '#fg,#bg'")
	fs.BoolVar(&p.cursor, "cursor", false, "draw the cursor")
}

func (a *app) pngCommand() *cobra.Command {
	var sf screenFlags
	var po pngFlags
	var out, group, size string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "png <session> [FILE.png|-] | png --group NAME [--size WxH] [FILE.png|-]",
		Short: "render the screen to a PNG image",
		Long: `Takes the screen as a cell grid and renders it to a PNG file here, in this process: box drawing, blocks,
braille, and Powerline glyphs are drawn, emoji come in color. FILE '-' (or no FILE) writes to stdout. --region crops
to a 1-based rectangle of the screen. --group NAME renders a whole group as a drawn attach shows it, its extensions
included (see 'view --group').`,
		Example: `  wisp png build shot.png
  wisp png 2 - --scale 2 > shot.png
  wisp png 2 out.png --cursor --palette '#000000,#ffffff'`,
		Args: rangeArgs(0, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if group != "" {
				// With --group the arguments are only the file.
				args = append([]string{""}, args...)
				if len(args) > 2 {
					return usage("--group takes at most a FILE")
				}
			} else if len(args) == 0 {
				return usage("give a session or --group NAME")
			}
			if size != "" && group == "" {
				return usage("--size goes with --group")
			}
			if len(args) == 2 {
				if out != "" {
					return usage("give FILE or -o, not both")
				}
				out = args[1]
			}
			if sf.tail != 0 || sf.maxBytes != 0 || sf.numbers || sf.styles {
				return usage("png takes --region but not --tail, --max-bytes, --numbers, or --styles")
			}
			v := api.ViewSpec{Format: api.FormatGrid}
			if err := sf.spec(&v); err != nil {
				return err
			}
			if group != "" {
				gs, err := a.groupScreen(ctx, group, size)
				if err != nil {
					return err
				}
				return a.writePNG(ctx, cmd, gs, v, out, po, jsonOut)
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			return a.writePNG(ctx, cmd, s, v, out, po, jsonOut)
		},
	}
	f := cmd.Flags()
	f.StringVar(&group, "group", "", "render group NAME as a drawn attach shows it")
	f.StringVar(&size, "size", "", "with --group: the size WxH (default: the front session's, else 120x40)")
	f.StringVarP(&out, "output", "o", "", "write the image to FILE ('-' for stdout)")
	f.StringVar(&sf.region, "region", "", "only the 1-based rectangle ROW:COL:ROWS:COLS")
	po.define(f)
	f.BoolVarP(&jsonOut, "json", "j", false, "print the file, size, and screen seq as JSON")
	return cmd
}

// writePNG renders the session's screen. The region is cut by the renderer, so the server sends the whole grid.
func (a *app) writePNG(ctx context.Context, cmd *cobra.Command, s screener, v api.ViewSpec, out string, po pngFlags,
	jsonOut bool) error {
	region := v.Region
	v.Region = nil
	v.Format = api.FormatGrid
	scr, err := s.Screen(ctx, v)
	if err != nil {
		return err
	}
	cfg, err := a.config(cmd)
	if err != nil {
		return err
	}
	o := render.Options{Region: region, Scale: po.scale}
	if o.Scale == 0 {
		o.Scale = cfg.PNG.Scale
	}
	o.Font.Fonts = po.fonts
	if len(o.Font.Fonts) == 0 {
		o.Font.Fonts = cfg.PNG.Fonts
	}
	o.Font.Size = po.fontSize
	if o.Font.Size == 0 {
		o.Font.Size = cfg.PNG.FontSize
	}
	for _, f := range o.Font.Fonts {
		if fonts.IsPath(f) && !filepath.IsAbs(f) {
			return usage("--font %q: font files need an absolute path", f)
		}
	}
	theme := po.theme
	if theme == "" {
		theme = cfg.PNG.Theme
	}
	if theme != "" {
		t, err := render.ParseTheme(theme)
		if err != nil {
			return usage("--palette: %v", err)
		}
		o.Theme = &t
	}
	if po.cursor {
		o.Cursor = &scr.Cursor
	}
	if out == "" {
		out = "-"
	}
	var buf bytes.Buffer
	if err := render.Screen(&buf, &scr, o); err != nil {
		return fail("rendering: %v", err)
	}
	if out == "-" {
		if jsonOut {
			return usage("-j needs a FILE: the image goes to stdout otherwise")
		}
		_, err := a.stdout.Write(buf.Bytes())
		return err
	}
	if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
		return fail("%v", err)
	}
	if jsonOut {
		return a.printJSON(map[string]any{"file": out, "bytes": buf.Len(), "cols": scr.Cols, "rows": scr.Rows, "seq": scr.Seq})
	}
	return nil
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// screener is what renders a screen: a session, or a group drawn once.
type screener interface {
	Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error)
}

// groupSnapshot renders a group as a drawn attach shows it, once (drawn.Snapshot).
type groupSnapshot struct {
	svc        wisp.Service
	group      string
	cols, rows int
	log        *slog.Logger
}

func (g groupSnapshot) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	return drawn.Snapshot(ctx, g.svc, drawn.Options{Group: g.group, Logger: g.log}, g.cols, g.rows, v)
}

// groupScreen returns the renderer of a group at size, by default the front session's size, else 120x40.
func (a *app) groupScreen(ctx context.Context, group, size string) (groupSnapshot, error) {
	svc, err := a.service(ctx)
	if err != nil {
		return groupSnapshot{}, err
	}
	if _, err := svc.Group(ctx, group); err != nil {
		return groupSnapshot{}, err
	}
	g := groupSnapshot{svc: svc, group: group, cols: 120, rows: 40, log: a.log}
	if size != "" {
		if g.cols, g.rows, err = parseSize(size); err != nil {
			return g, usage("--size: %v", err)
		}
		return g, nil
	}
	if list, err := svc.List(ctx, api.Filter{Group: group}); err == nil && len(list) > 0 && list[0].Terminal != nil {
		g.cols, g.rows = list[0].Terminal.Cols, list[0].Terminal.Rows
	}
	return g, nil
}
