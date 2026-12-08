package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// PasteOptions describe a paste.
type PasteOptions struct {
	Location ClipboardLocation // reported to the program on a Kitty paste event
	Source   PasteSource       // why the paste happened
	MIME     string            // the data's type; empty means "text/plain"
	// AllowUnsafe writes text that could inject commands. Paste first
	// without it, confirm with the user on ErrRejected, then paste again
	// with it.
	AllowUnsafe bool
}

// pasteReaderKey keys the paste reader in the terminal's function-table
// index map, apart from the effect options (which are all positive).
const pasteReaderKey = -1

// Paste pastes data as the terminal's modes require: bracketed (mode 2004)
// or plain text, or as a Kitty paste event when the program enabled mode
// 5522 and a ClipboardReader is registered. The bytes go to the program
// through the PTYWriter effect, which must be registered. pasted is false
// when there was nothing to paste. Unsafe text fails with ErrRejected unless
// opts.AllowUnsafe is set.
func (t *Terminal) Paste(data []byte, opts PasteOptions) (pasted bool, err error) {
	mime := opts.MIME
	if mime == "" {
		mime = "text/plain"
	}
	err = t.in.Do(func(m *engine.Module) error {
		reader, err := t.pasteReader()
		if err != nil {
			return err
		}
		src, err := t.in.Alloc(8 + szString + szPaste + 4)
		if err != nil {
			return err
		}
		mimes, p := src+8, src+8+szString
		out := p + szPaste
		d, err := t.in.AllocBytes(data)
		if err != nil {
			return err
		}
		t.in.PutU32(src, uint32(d))
		t.in.PutU32(src+4, uint32(len(data)))
		if err := t.in.PutGhosttyString(mimes, mime); err != nil {
			return err
		}
		t.in.PutU32(p+offPasteSize, szPaste)
		t.in.PutI32(p+offPasteLocation, int32(opts.Location))
		t.in.PutI32(p+offPasteSource, int32(opts.Source))
		t.in.PutU32(p+offPasteMimes, uint32(mimes))
		t.in.PutU32(p+offPasteMimesLen, 1)
		t.in.PutU32(p+offPasteReader+offMimeReaderRead, uint32(reader))
		t.in.PutU32(p+offPasteReader+offMimeReaderUserdata, uint32(src))
		t.in.PutBool(p+offPasteAllowUnsafe, opts.AllowUnsafe)
		if err := check("ghostty_terminal_paste", m.Xghostty_terminal_paste(t.h, p, out)); err != nil {
			return err
		}
		pasted = t.in.Bool(out)
		return nil
	})
	return pasted, err
}

// pasteReader returns the function-table index of the MIME reader that
// serves paste data. Its userdata points at {ptr, len} of the data in engine
// memory, so the reader itself holds no state.
func (t *Terminal) pasteReader() (int32, error) {
	if idx, ok := t.fnIdx[pasteReaderKey]; ok {
		return idx, nil
	}
	in := t.in
	idx := in.AddFunc(fnMimeReader(func(src, _, writer int32) int32 {
		write, ok := in.Func(int32(in.U32(writer + offWriterWrite))).(fnWriter)
		if !ok {
			return 0
		}
		return write(int32(in.U32(writer+offWriterUserdata)), int32(in.U32(src)), int32(in.U32(src+4)))
	}))
	t.fnIdx[pasteReaderKey] = idx
	return idx, nil
}

// IsPasteSafe reports whether data is safe to paste regardless of the
// terminal's modes: it has no line breaks and no bracketed paste end
// sequence.
func (t *Terminal) IsPasteSafe(data []byte) bool {
	safe := false
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.AllocBytes(data)
		if err != nil {
			return err
		}
		safe = m.Xghostty_paste_is_safe(p, int32(len(data)))&1 != 0
		return nil
	})
	return safe
}

// EncodePaste prepares data for the program without a terminal's modes:
// control bytes become spaces, and the result is wrapped in bracketed paste
// sequences when bracketed is set, or has newlines turned into carriage
// returns otherwise.
func (t *Terminal) EncodePaste(data []byte, bracketed bool) ([]byte, error) {
	var out []byte
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.AllocBytes(data)
		if err != nil {
			return err
		}
		out, err = encodeInto(t.in, "ghostty_paste_encode", func(buf, n, w int32) int32 {
			return m.Xghostty_paste_encode(p, int32(len(data)), boolInt(bracketed), buf, n, w)
		})
		return err
	})
	return out, err
}
