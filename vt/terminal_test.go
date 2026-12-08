package vt

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type recorder struct {
	pty    bytes.Buffer
	bells  int
	titles []string
	onBell func()
}

func (r *recorder) WritePTY(p []byte)         { r.pty.Write(p) }
func (r *recorder) TitleChanged(title string) { r.titles = append(r.titles, title) }
func (r *recorder) Bell() {
	r.bells++
	if r.onBell != nil {
		r.onBell()
	}
}

func newTerm(t *testing.T, opts Options) *Terminal {
	t.Helper()
	term, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	return term
}

func TestCallbacksReplyToQueries(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Cols: 40, Rows: 10, Effects: rec})
	term.WriteString("ab\x1b[6n\x1b[c\x07\x1b]2;hello\x07")
	got := rec.pty.String()
	if !strings.HasPrefix(got, "\x1b[1;3R") || !strings.Contains(got, "\x1b[?62;22c") {
		t.Fatalf("replies %q", got)
	}
	if rec.bells != 1 || len(rec.titles) != 1 || rec.titles[0] != "hello" || term.Title() != "hello" {
		t.Fatalf("bells %d titles %q", rec.bells, rec.titles)
	}
	if c := term.Cursor(); c.X != 2 || c.Y != 0 {
		t.Fatalf("cursor %+v", c)
	}
}

func TestTrackedRefFollowsScrollback(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 5, ScrollbackLines: 1000})
	term.WriteString("first\r\nsecond")
	ref, err := term.Track(Point{Space: SpaceActive, X: 0, Y: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	for range 10 {
		term.WriteString("\r\nmore")
	}
	p, ok := ref.Point(SpaceScreen)
	if !ok || p.Y != 1 || p.X != 0 {
		t.Fatalf("screen point %+v %v", p, ok)
	}
	if _, ok := ref.Point(SpaceActive); ok {
		t.Fatal("scrolled-off cell still has an active position")
	}
	c, err := ref.Cell()
	if err != nil || c.Text != "s" {
		t.Fatalf("cell %+v %v", c, err)
	}
	term.Reset()
	if ref.Valid() {
		t.Fatal("ref survived a full reset")
	}
}

func TestCellAtReadsStyleAndText(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 5})
	term.WriteString("a\x1b[1;31mé\x1b]8;;http://x\x07L\x1b]8;;\x07\x1b[0m界")
	c, err := term.CellAt(Point{Space: SpaceActive, X: 1})
	if err != nil {
		t.Fatal(err)
	}
	if c.Text != "é" || !c.Style.Has(StyleBold) || c.Style.FG != (Color{Kind: ColorPalette, Index: 1}) {
		t.Fatalf("cell %+v", c)
	}
	if c, _ := term.CellAt(Point{Space: SpaceActive, X: 2}); c.Hyperlink != "http://x" {
		t.Fatalf("hyperlink cell %+v", c)
	}
	if c, _ := term.CellAt(Point{Space: SpaceActive, X: 3}); c.Text != "界" || c.Wide != WideWide {
		t.Fatalf("wide cell %+v", c)
	}
}

func TestSnapshotRoundTripWithContinuation(t *testing.T) {
	term := newTerm(t, Options{Cols: 30, Rows: 6, ContinuationMaxBytes: 4096})
	term.WriteString("\x1b]2;restored\x07hello\r\n\x1b[3")
	snap, err := term.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	r, err := Restore(bytes.NewReader(snap), RestoreOptions{Options: Options{ContinuationMaxBytes: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if cont, err := r.Continuation(); err != nil || string(cont) != "\x1b[3" {
		t.Fatalf("continuation %q %v", cont, err)
	}
	r.WriteString("1mX")
	c, err := r.CellAt(Point{Space: SpaceActive, Y: 1})
	if err != nil || c.Text != "X" || c.Style.FG != (Color{Kind: ColorPalette, Index: 1}) {
		t.Fatalf("cell after continuation %+v %v", c, err)
	}
	if r.Title() != "restored" {
		t.Fatalf("title %q", r.Title())
	}
	if cols, rows := r.Size(); cols != 30 || rows != 6 {
		t.Fatalf("size %dx%d", cols, rows)
	}
}

func TestIncrementalDecoder(t *testing.T) {
	term := newTerm(t, Options{Cols: 40, Rows: 4, ScrollbackBytes: Unlimited})
	for i := range 3000 {
		term.WriteString(strings.Repeat("x", i%40) + "\r\n")
	}
	snap, err := term.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDecoder(bytes.NewReader(snap), RestoreOptions{Options: Options{ScrollbackBytes: Unlimited}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := d.Ready()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	steps := 0
	for {
		_, err := d.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		steps++
	}
	if steps == 0 || r.TotalRows() != term.TotalRows() {
		t.Fatalf("steps %d rows %d want %d", steps, r.TotalRows(), term.TotalRows())
	}
}

func TestCloseDuringCallbackIsDeferred(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Effects: rec})
	rec.onBell = func() {
		if err := term.Close(); err != nil {
			t.Errorf("close in callback: %v", err)
		}
		if size, _ := term.MemoryPages(); size == 0 {
			t.Error("memory released while the engine still runs")
		}
		if _, err := term.Write([]byte("x")); err == nil {
			t.Error("write after close succeeded")
		}
	}
	if _, err := term.WriteString("\x07more text after the bell"); err != nil {
		t.Fatalf("outer write: %v", err)
	}
	if size, _ := term.MemoryPages(); size != 0 {
		t.Fatalf("memory not released after the call returned: %d pages", size)
	}
	if !errors.Is(term.Err(), ErrClosed) {
		t.Fatalf("Err = %v", term.Err())
	}
}

func TestWriteFromCallbackRefused(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Effects: rec})
	var werr error
	rec.onBell = func() { _, werr = term.WriteString("x") }
	term.WriteString("\x07")
	if !errors.Is(werr, ErrReentrant) {
		t.Fatalf("nested write: %v", werr)
	}
}

func TestEngineTrapBecomesError(t *testing.T) {
	term := newTerm(t, Options{})
	term.h = 0x7ffffff0 // a handle pointing outside engine memory
	_, err := term.WriteString("boom")
	var trap *TrapError
	if !errors.As(err, &trap) {
		t.Fatalf("err = %v", err)
	}
	if _, err := term.WriteString("again"); !errors.As(err, &trap) {
		t.Fatalf("second call: %v", err)
	}
	if err := term.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCallbackPanicPropagates(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Effects: rec})
	rec.onBell = func() { panic("handler bug") }
	defer func() {
		if r := recover(); r != "handler bug" {
			t.Fatalf("recovered %v", r)
		}
		var trap *TrapError
		if !errors.As(term.Err(), &trap) {
			t.Fatalf("terminal still usable after a handler panic: %v", term.Err())
		}
	}()
	term.WriteString("\x07")
}

func TestMemoryCapHoldsUnderFlood(t *testing.T) {
	const capBytes = 16 << 20
	term := newTerm(t, Options{Cols: 200, Rows: 50, ScrollbackBytes: Unlimited, MemoryCap: capBytes})
	line := []byte(strings.Repeat("\x1b[38;5;3mcolor\x1b[0m text ", 8) + "\r\n")
	for written := 0; written < 64<<20; written += len(line) {
		if _, err := term.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	size, capPages := term.MemoryPages()
	if size > capPages || capPages*abiPageSize > capBytes {
		t.Fatalf("memory %d pages, cap %d pages", size, capPages)
	}
	term.WriteString("\x1b[2J\x1b[Hstill alive")
	if c, err := term.CellAt(Point{Space: SpaceActive}); err != nil || c.Text != "s" {
		t.Fatalf("after flood: %+v %v", c, err)
	}
}

func TestSelectionRoundTrip(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 5})
	term.WriteString("hello world\r\nsecond")
	want := Selection{Start: Point{Space: SpaceScreen, X: 6}, End: Point{Space: SpaceScreen, X: 2, Y: 1}}
	if err := term.SetSelection(&want); err != nil {
		t.Fatal(err)
	}
	got, ok := term.Selection()
	if !ok || got != want {
		t.Fatalf("selection %+v %v", got, ok)
	}
	term.SetSelection(nil)
	if _, ok := term.Selection(); ok {
		t.Fatal("selection not cleared")
	}
}

type clipboardRecorder struct{ recorder }

func (c *clipboardRecorder) ClipboardRead(ClipboardReadRequest) ClipboardReadReply {
	return ClipboardReadReply{Result: ClipboardReadDenied}
}

func TestKittyPasteEventUsesSecureRandom(t *testing.T) {
	rec := &clipboardRecorder{}
	term := newTerm(t, Options{Effects: rec})
	term.WriteString("\x1b[?5522h")
	pasted, err := term.Paste([]byte("hi"), PasteOptions{})
	if err != nil || !pasted {
		t.Fatalf("paste: %v %v", pasted, err)
	}
	if got := rec.pty.String(); !strings.Contains(got, "5522") || strings.Contains(got, "hi") {
		t.Fatalf("pty got %q, want a Kitty paste event", got)
	}
}

func TestDecoderReadyTwiceKeepsTerminal(t *testing.T) {
	src := newTerm(t, Options{})
	src.WriteString("hello")
	snap, err := src.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDecoder(bytes.NewReader(snap), RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := d.Ready()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := d.Ready(); err == nil {
		t.Fatal("second Ready succeeded")
	}
	if r.Err() != nil {
		t.Fatalf("first terminal broken by second Ready: %v", r.Err())
	}
}

type pasteWriter struct {
	term *Terminal
	err  error
}

func (p *pasteWriter) WritePTY([]byte) { _, p.err = p.term.WriteString("x") }

func TestWriteFromNonWriteCallbackRefused(t *testing.T) {
	pw := &pasteWriter{}
	term := newTerm(t, Options{Effects: pw})
	pw.term = term
	if _, err := term.Paste([]byte("hi"), PasteOptions{}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(pw.err, ErrReentrant) {
		t.Fatalf("write during paste: %v", pw.err)
	}
}

func TestRecoveredTrapStillFailsTheCall(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Effects: rec})
	rec.onBell = func() {
		defer func() { recover() }()
		term.h = 0x7ffffff0
		term.Cursor()
	}
	_, err := term.WriteString("\x07")
	var trap *TrapError
	if !errors.As(err, &trap) {
		t.Fatalf("write returned %v after a recovered trap", err)
	}
}
