package vt

import (
	"bytes"
	"io"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

// FormatOptions choose what a Formatter produces.
type FormatOptions struct {
	// Format is plain text (the zero value), VT sequences, or HTML.
	Format Format

	// Unwrap joins rows the terminal soft-wrapped into one line.
	Unwrap bool

	// KeepTrailingSpace keeps spaces at the end of lines; by default they
	// are trimmed. Blank lines at the end are always dropped, except in VT
	// output that keeps trailing space, which fills the screen's rows.
	KeepTrailingSpace bool

	// Extras is the terminal state VT output restores besides text and
	// styles. The zero value is ExtrasNone; ExtrasDefault is the engine's
	// default (palette, cursor style, cursor hyperlink) and ExtrasAll
	// recreates the terminal as closely as possible. Plain text and HTML
	// ignore it.
	Extras Extras

	// Selection limits the output to the selected cells; nil formats the
	// whole active screen including scrollback.
	Selection *Selection
}

// Formatter turns a terminal's active screen into plain text, VT sequences,
// or HTML, as often as needed. Each call reflects the terminal at that
// moment. A Formatter belongs to its terminal and dies with it.
type Formatter struct {
	t    *Terminal
	h    int32 // GhosttyFormatter
	opts FormatOptions
}

// NewFormatter creates a reusable formatter.
func (t *Terminal) NewFormatter(opts FormatOptions) (*Formatter, error) {
	f := &Formatter{t: t, opts: opts}
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_formatter_terminal_new", m.Xghostty_formatter_terminal_new(0, p, t.h)); err != nil {
			return err
		}
		f.h = int32(t.in.U32(p))
		return f.apply(m)
	})
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// SetOptions replaces the formatter's options.
func (f *Formatter) SetOptions(opts FormatOptions) error {
	return f.do(func(m *engine.Module) error {
		f.opts = opts
		return f.apply(m)
	})
}

// apply sends every option except the selection, which is sent right
// before each format because its grid references expire when the terminal
// changes.
func (f *Formatter) apply(m *engine.Module) error {
	in := f.t.in
	p, err := in.Alloc(4)
	if err != nil {
		return err
	}
	set := func(opt int32) error {
		return check("ghostty_formatter_set", m.Xghostty_formatter_set(f.h, opt, p))
	}
	in.PutI32(p, int32(f.opts.Format))
	if err := set(formatterOptionEmit); err != nil {
		return err
	}
	in.PutU32(p, 0)
	in.PutBool(p, f.opts.Unwrap)
	if err := set(formatterOptionUnwrap); err != nil {
		return err
	}
	in.PutBool(p, !f.opts.KeepTrailingSpace)
	if err := set(formatterOptionTrim); err != nil {
		return err
	}
	in.PutU32(p, uint32(f.opts.Extras))
	return set(formatterOptionExtras)
}

func (f *Formatter) setSelection(m *engine.Module) error {
	if f.opts.Selection == nil {
		return check("ghostty_formatter_set", m.Xghostty_formatter_set(f.h, formatterOptionSelection, 0))
	}
	p, err := f.t.in.Alloc(szSelection)
	if err != nil {
		return err
	}
	if err := f.t.putSelection(m, p, *f.opts.Selection); err != nil {
		return err
	}
	return check("ghostty_formatter_set", m.Xghostty_formatter_set(f.h, formatterOptionSelection, p))
}

// Format returns the formatted terminal.
func (f *Formatter) Format() ([]byte, error) {
	var b bytes.Buffer
	if err := f.FormatTo(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// FormatTo streams the formatted terminal to w without holding the whole
// output in engine memory.
func (f *Formatter) FormatTo(w io.Writer) error {
	t := f.t
	if t.sink != nil {
		return ErrReentrant
	}
	t.sink, t.sinkErr = w, nil
	defer func() { t.sink, t.sinkErr = nil, nil }()
	err := f.do(func(m *engine.Module) error {
		if err := f.setSelection(m); err != nil {
			return err
		}
		wr, err := t.writer()
		if err != nil {
			return err
		}
		return check("ghostty_formatter_format", m.Xghostty_formatter_format(f.h, wr))
	})
	if t.sinkErr != nil {
		return t.sinkErr
	}
	return err
}

// Close releases the formatter. It is idempotent and safe after the
// terminal closed.
func (f *Formatter) Close() error {
	if f.h == 0 || f.t.in.Closed() {
		f.h = 0
		return nil
	}
	h := f.h
	f.h = 0
	return f.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_formatter_free(h)
		return nil
	})
}

func (f *Formatter) do(fn func(m *engine.Module) error) error {
	if f.h == 0 {
		return ErrClosed
	}
	return f.t.in.Do(fn)
}

// Format formats the terminal once; use NewFormatter to format repeatedly.
func (t *Terminal) Format(opts FormatOptions) ([]byte, error) {
	f, err := t.NewFormatter(opts)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Format()
}

// FormatTo formats the terminal once into w.
func (t *Terminal) FormatTo(w io.Writer, opts FormatOptions) error {
	f, err := t.NewFormatter(opts)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.FormatTo(w)
}
