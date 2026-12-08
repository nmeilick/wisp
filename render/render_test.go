package render

import (
	"bytes"
	"flag"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/render/fonts"
)

var update = flag.Bool("update", false, "rewrite the golden PNGs in testdata")

// run is a shorthand for a grid run.
func run(col int, text string, style int) api.GridRun {
	return api.GridRun{Col: col, Text: text, Style: style}
}

// wide is a run of one grapheme filling two cells.
func wide(col int, text string, style int) api.GridRun {
	return api.GridRun{Col: col, Text: text, Cells: 2, Style: style}
}

func line(row int64, runs ...api.GridRun) api.GridLine { return api.GridLine{Row: row, Runs: runs} }

// goldenCases are rendered with Unifont alone, so they look the same in every font pack.
func goldenCases() []struct {
	name string
	grid api.Grid
	opts Options
} {
	pal := api.PaletteColor
	ascii := api.Grid{
		Styles: []api.Style{{}},
		Lines: []api.GridLine{
			line(1, run(1, "$ echo 'Hello, world!'", 0)),
			line(2, run(1, "Hello, world!", 0)),
			line(3, run(1, "~/src $ ls -la | grep {[x]} && true", 0)),
		},
	}
	colors := api.Grid{
		Styles: []api.Style{{}, {Fg: pal(1)}, {Fg: pal(1), Bold: true}, {Bg: pal(4)}, {Fg: api.RGB(255, 128, 0)},
			{Bg: api.RGB(0, 80, 40)}, {Fg: pal(2), Inverse: true}, {Fg: pal(3), Faint: true}, {Fg: pal(196)},
			{Bg: pal(240)}, {Fg: pal(5), Blink: true}},
		Lines: []api.GridLine{
			line(1, run(1, "red", 1), run(5, "bold", 2), run(10, "blue bg", 3)),
			line(2, run(1, "orange", 4), run(8, "green bg", 5)),
			line(3, run(1, "inverse", 6), run(9, "faint", 7), run(15, "c196", 8), run(20, "g240", 9)),
			line(4, run(1, "blink", 10)),
		},
		Colors: api.GridColors{Palette: []api.PaletteEntry{{Index: 1, Color: api.RGB(255, 0, 255)}}},
	}
	styles := api.Grid{
		Styles: []api.Style{{}, {Bold: true}, {Italic: true}, {Underline: api.UnderlineSingle},
			{Underline: api.UnderlineDouble}, {Underline: api.UnderlineCurly, UnderlineColor: api.RGB(255, 0, 0)},
			{Underline: api.UnderlineDotted}, {Underline: api.UnderlineDashed}, {Strikethrough: true}, {Overline: true},
			{Invisible: true, Bg: api.PaletteColor(1)}},
		Lines: []api.GridLine{
			line(1, run(1, "bold", 1), run(6, "italic", 2), run(13, "single", 3)),
			line(2, run(1, "double", 4), run(8, "curly", 5), run(14, "dotted", 6)),
			line(3, run(1, "dashed", 7), run(8, "strike", 8), run(15, "over", 9), run(20, "hide", 10)),
		},
	}
	box := api.Grid{
		Styles: []api.Style{{}, {Fg: pal(6)}},
		Lines: []api.GridLine{
			line(1, run(1, "┌─┬─┐╔═╦═╗╭─╮┏━┓", 0), run(17, "▀▄█▌▐░▒▓", 1)),
			line(2, run(1, "│ │ │║ ║ ║│ │┃ ┃", 0), run(17, "⠁⠃⠇⡇⣇⣧⣷⣿", 1)),
			line(3, run(1, "├─┼─┤╠═╬═╣╰─╯┗━┛", 0), run(17, "", 1)),
			line(4, run(1, "└─┴─┘╚═╩═╝╱╲╳┄┅", 0), run(17, "🬀🬁🬂🬃🬄🬅🬆🬇", 1)),
		},
	}
	cjk := api.Grid{
		Styles: []api.Style{{}, {Bg: pal(4)}},
		Lines: []api.GridLine{
			line(1, wide(1, "日", 0), wide(3, "本", 0), wide(5, "語", 1), run(7, "ab", 0), wide(9, "한", 0)),
			line(2, run(1, "x", 0), wide(2, "界", 0), run(4, "y", 0)),
		},
	}
	emoji := api.Grid{
		Styles: []api.Style{{}},
		Lines: []api.GridLine{
			line(1, wide(1, "🙂", 0), wide(3, "👍🏽", 0), wide(5, "👨‍👩‍👧", 0), wide(7, "🇩🇪", 0),
				wide(9, "1️⃣", 0)),
			line(2, run(1, "❤", 0), wide(2, "❤️", 0), run(4, "ok", 0)),
		},
	}
	marks := api.Grid{
		Styles: []api.Style{{}},
		Lines: []api.GridLine{
			line(1, api.GridRun{Col: 1, Text: "é", Cells: 1}, run(2, "é", 0),
				api.GridRun{Col: 3, Text: "x́", Cells: 1}, run(4, "x", 0),
				api.GridRun{Col: 5, Text: "한", Cells: 2}, wide(7, "한", 0),
				api.GridRun{Col: 9, Text: "ậ", Cells: 1}, api.GridRun{Col: 10, Text: "q̣̇", Cells: 1}),
		},
	}
	cursorGrid := api.Grid{
		Styles: []api.Style{{}},
		Lines:  []api.GridLine{line(1, run(1, "block", 0)), line(2, run(1, "bar", 0)), line(3, run(1, "under", 0))},
	}
	reverse := cursorGrid
	reverse.Reverse = true
	history := api.Grid{
		Styles: []api.Style{{}, {Fg: pal(2)}},
		Lines: []api.GridLine{
			line(-1, run(1, "old line", 1)), line(0, run(1, "older", 1)),
			line(1, run(1, "top of screen", 0)), line(2, run(1, "$ _", 0)),
		},
	}
	unifont := fonts.Settings{Fonts: []string{"unifont"}}
	nord, _ := ParseTheme("nord")
	return []struct {
		name string
		grid api.Grid
		opts Options
	}{
		{"ascii", ascii, Options{Font: unifont, Cols: 40, Rows: 3}},
		{"colors", colors, Options{Font: unifont, Cols: 24, Rows: 4}},
		{"styles", styles, Options{Font: unifont, Cols: 24, Rows: 3}},
		{"box", box, Options{Font: unifont, Cols: 24, Rows: 4}},
		{"cjk", cjk, Options{Font: unifont, Cols: 12, Rows: 2}},
		{"emoji", emoji, Options{Font: unifont, Cols: 12, Rows: 2}},
		{"marks", marks, Options{Font: unifont, Cols: 12, Rows: 1}},
		{"cursor-block", cursorGrid, Options{Font: unifont, Cols: 6, Rows: 3,
			Cursor: &api.Cursor{Row: 1, Col: 2, Visible: true, Style: api.CursorBlock}}},
		{"cursor-bar", cursorGrid, Options{Font: unifont, Cols: 6, Rows: 3,
			Cursor: &api.Cursor{Row: 2, Col: 2, Visible: true, Style: api.CursorBar}}},
		{"cursor-underline", cursorGrid, Options{Font: unifont, Cols: 6, Rows: 3,
			Cursor: &api.Cursor{Row: 3, Col: 2, Visible: true, Style: api.CursorUnderline}}},
		{"theme-reverse-scale-padding", reverse, Options{Font: unifont, Cols: 6, Rows: 3, Theme: &nord, Scale: 2, Padding: 4}},
		{"history-region", history, Options{Font: unifont, Cols: 16, Rows: 2, Region: &api.Region{Row: 2, Col: 1, Rows: 3, Cols: 8}}},
	}
}

func TestGolden(t *testing.T) {
	lib := fonts.NewLibrary(fonts.Config{})
	for _, tc := range goldenCases() {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Fonts = lib
			var buf bytes.Buffer
			if err := PNG(&buf, tc.grid, tc.opts); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", tc.name+".png")
			if *update {
				if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			got, err := png.Decode(&buf)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatalf("%v (run go test ./render -run TestGolden -update)", err)
			}
			defer f.Close()
			want, err := png.Decode(f)
			if err != nil {
				t.Fatal(err)
			}
			if diff := comparePixels(got, want); diff != "" {
				t.Errorf("%s differs from %s: %s", tc.name, path, diff)
			}
		})
	}
}

// comparePixels returns "" when a and b are the same image, else what differs.
func comparePixels(a, b image.Image) string {
	if a.Bounds() != b.Bounds() {
		return "size " + a.Bounds().String() + ", want " + b.Bounds().String()
	}
	n, first := 0, image.Point{}
	r := a.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			ar, ag, ab, aa := a.At(x, y).RGBA()
			br, bg, bb, ba := b.At(x, y).RGBA()
			if ar != br || ag != bg || ab != bb || aa != ba {
				if n == 0 {
					first = image.Pt(x, y)
				}
				n++
			}
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d pixels, the first at %v", n, first)
}

// TestConcurrentRenders renders the golden grids from several goroutines with one library.
func TestConcurrentRenders(t *testing.T) {
	lib := fonts.NewLibrary(fonts.Config{})
	cases := goldenCases()
	want := make([][]byte, len(cases))
	for i, tc := range cases {
		tc.opts.Fonts = lib
		img, err := Image(tc.grid, tc.opts)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = img.Pix
	}
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			lib := fonts.NewLibrary(fonts.Config{GlyphCacheBytes: 1})
			for i, tc := range cases {
				tc.opts.Fonts = lib
				img, err := Image(tc.grid, tc.opts)
				if err == nil && !bytes.Equal(img.Pix, want[i]) {
					err = fmt.Errorf("%s differs", tc.name)
				}
				if err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// benchGrid is a cols x rows screen of styled text with some wide characters and box drawing.
func benchGrid(cols, rows int) api.Grid {
	g := api.Grid{Styles: []api.Style{{}, {Fg: api.PaletteColor(2), Bold: true}, {Fg: api.PaletteColor(4), Underline: api.UnderlineSingle},
		{Bg: api.RGB(40, 40, 60)}}}
	words := []string{"func", "main()", "{", "fmt.Println(\"hello\")", "}", "──", "日本", "if", "err", "!=", "nil", "return"}
	for y := 1; y <= rows; y++ {
		l := api.GridLine{Row: int64(y)}
		col := 1
		for i := 0; col <= cols; i++ {
			w := words[(y*7+i)%len(words)]
			if w == "日本" {
				if col+3 > cols {
					break
				}
				l.Runs = append(l.Runs, wide(col, "日", 3), wide(col+2, "本", 3))
				col += 5
				continue
			}
			if col+len([]rune(w))-1 > cols {
				break
			}
			l.Runs = append(l.Runs, run(col, w, i%4))
			col += len([]rune(w)) + 1
		}
		g.Lines = append(g.Lines, l)
	}
	return g
}

func benchmarkRender(b *testing.B, cols, rows int) {
	lib := fonts.NewLibrary(fonts.Config{})
	g := benchGrid(cols, rows)
	o := Options{Fonts: lib, Cols: cols, Rows: rows, Cursor: &api.Cursor{Row: rows, Col: 1, Style: api.CursorBlock}}
	var buf bytes.Buffer
	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		if err := PNG(&buf, g, o); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(buf.Len()), "png-bytes")
}

func BenchmarkPNG80x24(b *testing.B)  { benchmarkRender(b, 80, 24) }
func BenchmarkPNG200x60(b *testing.B) { benchmarkRender(b, 200, 60) }

// TestHostileGrids renders grids a client could send, which must fail or draw, never panic or allocate without bound.
func TestHostileGrids(t *testing.T) {
	lib := fonts.NewLibrary(fonts.Config{})
	for name, g := range map[string]api.Grid{
		"no styles":    {Lines: []api.GridLine{line(1, run(1, "x", 0))}},
		"lowest row":   {Styles: []api.Style{{}}, Lines: []api.GridLine{line(math.MinInt64)}},
		"rows apart":   {Styles: []api.Style{{}}, Lines: []api.GridLine{line(0), line(math.MaxInt64)}},
		"far column":   {Styles: []api.Style{{}}, Lines: []api.GridLine{line(256, run(math.MaxInt, "x", 0), run(65536, "y", 0))}},
		"empty cells":  {Styles: []api.Style{{}}, Lines: []api.GridLine{line(1, api.GridRun{Col: 1, Cells: 2})}},
		"bad style":    {Styles: []api.Style{{}}, Lines: []api.GridLine{line(1, run(1, "x", 7))}},
		"many columns": {Styles: []api.Style{{}}, Lines: []api.GridLine{line(1, run(1, "x", 0))}},
	} {
		o := Options{Fonts: lib}
		if name == "many columns" {
			o.Cols, o.Rows = 1<<16, 1<<10
		}
		img, err := Image(g, o)
		if name == "empty cells" && (err != nil || img.Bounds().Dx() != 16) {
			t.Errorf("%s: %v", name, err)
		}
		if name != "empty cells" && name != "no styles" && err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
