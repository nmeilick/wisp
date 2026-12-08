package vt

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

// Snapshots hold a terminal's complete state in Ghostty's binary snapshot
// format. The format is versioned separately from the engine and is not
// covered by its ABI promise: a newer engine may refuse an older snapshot.

// Snapshot encodes the terminal's complete state.
func (t *Terminal) Snapshot() ([]byte, error) {
	var b bytes.Buffer
	if err := t.WriteSnapshot(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// WriteSnapshot streams the terminal's complete state to w, without holding
// the encoded snapshot in engine memory. If the parser is inside a sequence,
// continuation tracking must have been on when that sequence started (see
// Options.ContinuationMaxBytes).
func (t *Terminal) WriteSnapshot(w io.Writer) error {
	if t.sink != nil {
		return ErrReentrant
	}
	t.sink, t.sinkErr = w, nil
	defer func() { t.sink, t.sinkErr = nil, nil }()
	err := t.in.Do(func(m *engine.Module) error {
		wr, err := t.writer()
		if err != nil {
			return err
		}
		return check("ghostty_snapshot_encode", m.Xghostty_snapshot_encode(t.h, wr))
	})
	if t.sinkErr != nil {
		return t.sinkErr
	}
	return err
}

// writer returns a GhosttyWriter in scratch memory that sends bytes to
// t.sink.
func (t *Terminal) writer() (int32, error) {
	if t.writerFn == 0 {
		t.writerFn = t.in.AddFunc(fnWriter(func(_, p, n int32) int32 {
			ok := false
			t.effect(func() {
				if t.sinkErr != nil {
					return
				}
				var err error
				t.in.Exclusive(func() { _, err = t.sink.Write(t.in.View(p, n)) })
				if err != nil {
					t.sinkErr = err
					return
				}
				ok = true
			})
			return boolInt(ok)
		}))
	}
	wr, err := t.in.Alloc(szWriter)
	if err != nil {
		return 0, err
	}
	t.in.PutU32(wr+offWriterWrite, uint32(t.writerFn))
	return wr, nil
}

// reader returns a GhosttyReader in scratch memory that reads from
// t.source.
func (t *Terminal) reader() (int32, error) {
	if t.readerFn == 0 {
		t.readerFn = t.in.AddFunc(fnReader(func(_, buf, capacity, out int32) int32 {
			ok := false
			t.in.PutU32(out, 0)
			t.effect(func() {
				if t.sourceErr != nil || t.source == nil {
					return
				}
				var n int
				var err error
				t.in.Exclusive(func() { n, err = io.ReadAtLeast(t.source, t.in.View(buf, capacity), 1) })
				t.in.PutU32(out, uint32(n))
				switch {
				case err == nil, n > 0:
					ok = true
				case errors.Is(err, io.EOF):
					ok = true // a zero-byte successful read is end of file
				default:
					t.sourceErr = err
				}
			})
			return boolInt(ok)
		}))
	}
	rd, err := t.in.Alloc(szReader)
	if err != nil {
		return 0, err
	}
	t.in.PutU32(rd+offReaderRead, uint32(t.readerFn))
	return rd, nil
}

// RestoreOptions configure Restore and NewDecoder.
type RestoreOptions struct {
	// Options apply to the restored terminal except Cols, Rows, CellWidth,
	// and CellHeight, which come from the snapshot. A nonzero
	// ContinuationMaxBytes also keeps an unfinished sequence from the
	// snapshot tracked, so the restored terminal can be snapshotted again
	// mid-sequence.
	Options

	// CompressHistory compresses scrollback while restoring it, where the
	// platform supports compression.
	CompressHistory bool

	// KittyImageStorageLimit is the Kitty image storage limit of the restored
	// screens; zero keeps a new terminal's default. The limit is not part of
	// the snapshot.
	KittyImageStorageLimit uint64
}

// Restore creates a terminal from a snapshot read from r. Bytes after the
// snapshot are left unread in r only if r does not buffer ahead; read
// exactly the snapshot when it is followed by other data.
func Restore(r io.Reader, opts RestoreOptions) (*Terminal, error) {
	d, err := NewDecoder(r, opts)
	if err != nil {
		return nil, err
	}
	t := d.t
	err = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_snapshot_decoder_decode", m.Xghostty_snapshot_decoder_decode(d.h, p)); err != nil {
			return d.sourceError(err)
		}
		t.h = int32(t.in.U32(p))
		return nil
	})
	d.free()
	if err == nil {
		err = t.configureRestored(opts)
	}
	if err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

// Decoder restores a snapshot in steps: Ready returns a usable terminal with
// the screen restored, and Next restores older scrollback and image data one
// record at a time, while the terminal may already be drawn and fed input.
type Decoder struct {
	t    *Terminal
	h    int32 // GhosttySnapshotDecoder
	opts RestoreOptions
	done bool
}

// DecodeStep describes what one Next call restored.
type DecodeStep struct {
	Screen Screen
	Image  bool   // image pixels rather than a history page
	Rows   int    // history rows added (pages)
	Left   int    // history pages left on this screen (pages)
	ID     uint32 // image ID (images)
	Frame  uint32 // image frame, 1 for the image itself (images)
	Bytes  int    // pixel bytes attached (images)
}

// NewDecoder prepares to restore a snapshot from r into a new engine
// instance. r is read during Ready, Next, and Restore.
func NewDecoder(r io.Reader, opts RestoreOptions) (*Decoder, error) {
	t, err := newInstance(opts.Options)
	if err != nil {
		return nil, err
	}
	t.source = r
	d := &Decoder{t: t, opts: opts}
	err = t.in.Do(func(m *engine.Module) error {
		rd, err := t.reader()
		if err != nil {
			return err
		}
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_snapshot_decoder_new", m.Xghostty_snapshot_decoder_new(0, p, rd)); err != nil {
			return err
		}
		d.h = int32(t.in.U32(p))
		set := func(opt int32, fill func(p int32)) error {
			fill(p)
			return check("ghostty_snapshot_decoder_set", m.Xghostty_snapshot_decoder_set(d.h, opt, p))
		}
		if n := opts.ContinuationMaxBytes; n > 0 {
			if err := set(snapshotDecoderOptionMaxContinuationBytes, func(p int32) { t.in.PutU32(p, uint32(min(n, 1<<32-1))) }); err != nil {
				return err
			}
			if err := set(snapshotDecoderOptionRetainContinuation, func(p int32) { t.in.PutBool(p, true) }); err != nil {
				return err
			}
		}
		if opts.CompressHistory {
			if err := set(snapshotDecoderOptionCompressHistory, func(p int32) { t.in.PutBool(p, true) }); err != nil {
				return err
			}
		}
		if n := opts.KittyImageStorageLimit; n > 0 {
			if err := set(snapshotDecoderOptionKittyImageStorageLimit, func(p int32) { t.in.PutU64(p, n) }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Close()
		return nil, err
	}
	return d, nil
}

func (d *Decoder) sourceError(err error) error {
	if d.t.sourceErr != nil {
		return d.t.sourceErr
	}
	return err
}

// Ready restores the screen and returns the terminal. Scrollback older than
// the screen follows through Next. The decoder borrows the terminal until
// Next reports io.EOF or the decoder is closed; closing the terminal ends
// the decoder too.
func (d *Decoder) Ready() (*Terminal, error) {
	t := d.t
	if t.h != 0 || d.h == 0 {
		return nil, fmt.Errorf("vt: Decoder.Ready after Ready or after the decoder finished: %w", ErrInvalidValue)
	}
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_snapshot_decoder_ready", m.Xghostty_snapshot_decoder_ready(d.h, p)); err != nil {
			return d.sourceError(err)
		}
		t.h = int32(t.in.U32(p))
		return nil
	})
	if err == nil {
		err = t.configureRestored(d.opts)
	}
	if err != nil {
		d.free()
		t.Close()
		return nil, err
	}
	return t, nil
}

// Next restores one history page or the pixels of one image. It returns
// io.EOF when the snapshot is complete.
func (d *Decoder) Next() (DecodeStep, error) {
	var st DecodeStep
	if d.done {
		return st, io.EOF
	}
	t := d.t
	err := t.in.Do(func(m *engine.Module) error {
		r := m.Xghostty_snapshot_decoder_next(d.h)
		if r == resultNoValue {
			d.done = true
			return io.EOF
		}
		if err := check("ghostty_snapshot_decoder_next", r); err != nil {
			return d.sourceError(err)
		}
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		get := func(key int32) bool {
			t.in.PutU64(p, 0)
			return m.Xghostty_snapshot_decoder_get(d.h, key, p) == resultSuccess
		}
		if get(snapshotDecoderDataProgressScreen) {
			st.Screen = Screen(t.in.I32(p))
		}
		if get(snapshotDecoderDataProgressKind) {
			st.Image = t.in.I32(p) == snapshotDecoderProgressKindImage
		}
		if !st.Image {
			if get(snapshotDecoderDataProgressRows) {
				st.Rows = int(t.in.U32(p))
			}
			if get(snapshotDecoderDataProgressRemaining) {
				st.Left = int(t.in.U32(p))
			}
			return nil
		}
		if get(snapshotDecoderDataProgressImageID) {
			st.ID = t.in.U32(p)
		}
		if get(snapshotDecoderDataProgressImageFrame) {
			st.Frame = t.in.U32(p)
		}
		if get(snapshotDecoderDataProgressImageBytes) {
			st.Bytes = int(t.in.U32(p))
		}
		return nil
	})
	if err != nil {
		d.free()
	}
	return st, err
}

// Close releases the decoder. A terminal returned by Ready stays usable with
// the history restored so far; if Ready was never called, the engine
// instance is released too.
func (d *Decoder) Close() error {
	d.free()
	if d.t.h == 0 {
		return d.t.Close()
	}
	return nil
}

func (d *Decoder) free() {
	if d.h == 0 {
		return
	}
	h := d.h
	d.h = 0
	d.done = true
	_ = d.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_snapshot_decoder_free(h)
		return nil
	})
	d.t.source, d.t.sourceErr = nil, nil
}

// configureRestored applies the options a restored terminal takes from
// RestoreOptions.
func (t *Terminal) configureRestored(opts RestoreOptions) error {
	o := opts.Options
	o.CellWidth, o.CellHeight = 0, 0
	if opts.ContinuationMaxBytes > 0 {
		o.ContinuationMaxBytes = 0 // the decoder already applied it
	}
	return t.configure(o)
}
