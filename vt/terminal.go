package vt

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"math"

	"github.com/nmeilick/wisp/vt/internal/abi"
	"github.com/nmeilick/wisp/vt/internal/engine"
)

// DefaultMemoryCap is the memory cap of a terminal whose Options leave
// MemoryCap at zero.
const DefaultMemoryCap = 1 << 30

// Unlimited removes a scrollback limit.
const Unlimited = -1

const writeChunk = 64 << 10

// Options configure a new Terminal. The zero value is an 80x24 terminal with
// the engine's defaults.
type Options struct {
	// Cols and Rows are the size in cells; zero means 80 and 24.
	Cols, Rows uint16

	// CellWidth and CellHeight are the size of one cell in pixels, used for
	// pixel size reports and images. Zero leaves them unset.
	CellWidth, CellHeight uint32

	// ScrollbackBytes limits scrollback memory. Zero keeps the engine
	// default (10,000 bytes, applied in whole pages of about 400 KB);
	// Unlimited removes the limit. Use SetScrollbackBytes(0) to turn
	// scrollback off.
	ScrollbackBytes int64

	// ScrollbackLines limits scrollback to about this many lines, applied in
	// whole pages. Zero means no line limit.
	ScrollbackLines int64

	// ContinuationMaxBytes enables tracking of an unfinished escape sequence
	// at the end of the last write, up to this size, so a snapshot taken
	// mid-sequence restores exactly. Zero disables tracking; snapshots then
	// fail while the parser is inside a sequence.
	ContinuationMaxBytes int64

	// MemoryCap is the hard cap on the engine's memory in bytes; zero means
	// DefaultMemoryCap. The cap is reserved as address space up front. When
	// it is reached the engine keeps working but drops what it cannot
	// allocate.
	MemoryCap int64

	// Logger receives the engine's own log messages (info and above), such
	// as sequences it could not apply. Nil discards them.
	Logger *slog.Logger

	// Effects receives the terminal's callbacks. It may implement any of the
	// effect interfaces in effects.go; only the ones it implements are
	// registered.
	Effects any
}

// Terminal is one terminal emulator: write the program's output into it and
// read the screen back. Each Terminal runs in its own engine instance with
// its own memory.
//
// A Terminal is not safe for concurrent use. Callbacks run synchronously on
// the goroutine that called into the terminal and may call its read methods,
// but not Write.
type Terminal struct {
	in *abi.Instance
	h  int32 // GhosttyTerminal

	effects  any
	logger   *slog.Logger
	fnIdx    map[int32]int32 // terminal option -> function-table index
	reply    int32           // persistent buffer for callback return values
	replyCap int32
	writing  bool
	wbuf     int32

	unknownMax int64

	sink      io.Writer // target of the engine writer callback
	sinkErr   error
	source    io.Reader // source of the engine reader callback
	sourceErr error
	writerFn  int32
	readerFn  int32
}

// New creates a terminal.
func New(opts Options) (*Terminal, error) {
	t, err := newInstance(opts)
	if err != nil {
		return nil, err
	}
	if opts.Cols == 0 {
		opts.Cols = 80
	}
	if opts.Rows == 0 {
		opts.Rows = 24
	}
	err = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_terminal_new", m.Xghostty_terminal_new(0, p, int32(opts.Cols), int32(opts.Rows))); err != nil {
			return err
		}
		t.h = int32(t.in.U32(p))
		return nil
	})
	if err == nil {
		err = t.configure(opts)
	}
	if err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func newInstance(opts Options) (*Terminal, error) {
	capBytes := opts.MemoryCap
	if capBytes == 0 {
		capBytes = DefaultMemoryCap
	}
	in, err := abi.New(capBytes)
	if err != nil {
		return nil, err
	}
	t := &Terminal{in: in, fnIdx: map[int32]int32{}, logger: opts.Logger}
	if err := t.installSys(); err != nil {
		in.Close()
		return nil, err
	}
	return t, nil
}

// installSys sets the engine's process-wide system hooks, which are
// per-instance here: a secure random source (the freestanding build has
// none, and protocols such as Kitty paste events need one) and, when a
// logger is set, the log callback.
func (t *Terminal) installSys() error {
	return t.in.Do(func(m *engine.Module) error {
		random := t.in.AddFunc(fnSysRandomSecure(func(_, buf, n int32) int32 {
			_, err := rand.Read(t.in.View(buf, n))
			return boolInt(err == nil)
		}))
		if err := check("ghostty_sys_set", m.Xghostty_sys_set(sysOptionRandomSecure, random)); err != nil {
			return err
		}
		if t.logger == nil {
			return nil
		}
		logFn := t.in.AddFunc(fnSysLog(func(_, level, scope, scopeLen, msg, msgLen int32) {
			lv := slog.LevelDebug
			switch level {
			case sysLogLevelError:
				lv = slog.LevelError
			case sysLogLevelWarning:
				lv = slog.LevelWarn
			case sysLogLevelInfo:
				lv = slog.LevelInfo
			}
			s, text := t.in.String(scope, scopeLen), t.in.String(msg, msgLen)
			t.effect(func() { t.logger.Log(context.Background(), lv, text, "scope", s) })
		}))
		return check("ghostty_sys_set", m.Xghostty_sys_set(sysOptionLog, logFn))
	})
}

// configure applies the options that New and Restore share.
func (t *Terminal) configure(opts Options) error {
	if opts.CellWidth != 0 || opts.CellHeight != 0 {
		cols, rows := t.Size()
		if err := t.Resize(cols, rows, opts.CellWidth, opts.CellHeight); err != nil {
			return err
		}
	}
	if opts.ScrollbackBytes != 0 {
		if err := t.SetScrollbackBytes(opts.ScrollbackBytes); err != nil {
			return err
		}
	}
	if opts.ScrollbackLines != 0 {
		if err := t.SetScrollbackLines(opts.ScrollbackLines); err != nil {
			return err
		}
	}
	if opts.ContinuationMaxBytes != 0 {
		if err := t.SetContinuationMaxBytes(opts.ContinuationMaxBytes); err != nil {
			return err
		}
	}
	return t.SetEffects(opts.Effects)
}

// Close releases the terminal and its engine memory at once. Called from
// inside a callback, it takes effect when the outermost call into the
// terminal returns; until then further calls fail with ErrClosed. Close is
// idempotent.
func (t *Terminal) Close() error { return t.in.Close() }

// Err returns the error that made the terminal unusable: ErrClosed after
// Close, a *TrapError after an engine trap, or nil. Read methods that return
// no error return zero values in those states.
func (t *Terminal) Err() error {
	if err := t.in.Err(); err != nil {
		return err
	}
	if t.in.Closed() {
		return ErrClosed
	}
	return nil
}

// MemoryPages returns the engine's current memory size in 64 KiB pages, and
// its cap.
func (t *Terminal) MemoryPages() (size, cap int64) { return t.in.Pages(), t.in.CapPages() }

// Write feeds program output to the terminal. It never fails on malformed
// input; it fails only if the terminal is closed or broken, or when called
// from inside one of the terminal's callbacks (ErrReentrant).
func (t *Terminal) Write(p []byte) (int, error) {
	if t.writing || t.in.Active() {
		return 0, ErrReentrant
	}
	n := 0
	err := t.in.Do(func(m *engine.Module) error {
		if err := t.writeBuf(); err != nil {
			return err
		}
		t.writing = true
		defer func() { t.writing = false }()
		for n < len(p) && !t.in.Closed() {
			c := min(len(p)-n, writeChunk)
			t.in.PutBytes(t.wbuf, p[n:n+c])
			m.Xghostty_terminal_vt_write(t.h, t.wbuf, int32(c))
			n += c
		}
		return nil
	})
	return n, err
}

// WriteString is Write for a string.
func (t *Terminal) WriteString(s string) (int, error) { return t.Write([]byte(s)) }

func (t *Terminal) writeBuf() error {
	if t.wbuf != 0 {
		return nil
	}
	p, err := t.in.Malloc(writeChunk)
	t.wbuf = p
	return err
}

// WriteStop says where WriteUntil stopped.
type WriteStop struct {
	Consumed   int              // input bytes consumed, including the stopping byte
	Reached    Boundary         // boundaries the stopping byte reached; 0 if none
	Kind       StringKind       // valid when Reached has a start or end flag
	Introducer StringIntroducer // valid when Reached has a start flag
	End        StringEnd        // valid when Reached has an end flag
	Byte       byte             // the byte that started or ended the string
}

// WriteUntil writes p but stops right after the first byte that reaches one
// of the boundaries in b. Pass the rest of p in the next call. Reached is
// zero when all of p was consumed without reaching a boundary.
func (t *Terminal) WriteUntil(p []byte, b Boundary) (WriteStop, error) {
	if t.writing || t.in.Active() {
		return WriteStop{}, ErrReentrant
	}
	var stop WriteStop
	err := t.in.Do(func(m *engine.Module) error {
		if err := t.writeBuf(); err != nil {
			return err
		}
		out, err := t.in.Alloc(szTerminalWriteStop)
		if err != nil {
			return err
		}
		t.in.PutU32(out+offTerminalWriteStopSize, szTerminalWriteStop)
		t.writing = true
		defer func() { t.writing = false }()
		for len(p) > 0 {
			c := min(len(p), writeChunk)
			t.in.PutBytes(t.wbuf, p[:c])
			r := m.Xghostty_terminal_vt_write_until(t.h, t.wbuf, int32(c), int32(b), out)
			if r != resultSuccess && r != resultNoValue {
				return check("ghostty_terminal_vt_write_until", r)
			}
			consumed := int(t.in.U32(out + offTerminalWriteStopConsumed))
			stop.Consumed += consumed
			p = p[consumed:]
			if r == resultSuccess {
				stop.Reached = Boundary(t.in.U32(out + offTerminalWriteStopReached))
				stop.Kind = StringKind(t.in.I32(out + offTerminalWriteStopKind))
				stop.Introducer = StringIntroducer(t.in.I32(out + offTerminalWriteStopIntroducer))
				stop.End = StringEnd(t.in.I32(out + offTerminalWriteStopEnd))
				stop.Byte = t.in.U8(out + offTerminalWriteStopByte)
				return nil
			}
		}
		return nil
	})
	return stop, err
}

// Resize changes the size in cells and the cell size in pixels. The primary
// screen reflows if wraparound is on.
func (t *Terminal) Resize(cols, rows uint16, cellWidth, cellHeight uint32) error {
	return t.in.Do(func(m *engine.Module) error {
		return check("ghostty_terminal_resize", m.Xghostty_terminal_resize(t.h, int32(cols), int32(rows), int32(cellWidth), int32(cellHeight)))
	})
}

// Reset performs a full reset (RIS), keeping the size.
func (t *Terminal) Reset() error {
	return t.in.Do(func(m *engine.Module) error {
		m.Xghostty_terminal_reset(t.h)
		return nil
	})
}

// get reads one value with ghostty_terminal_get into size bytes of scratch
// memory and passes its address to read.
func (t *Terminal) get(key, size int32, read func(p int32)) error {
	return t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(size)
		if err != nil {
			return err
		}
		if err := check("ghostty_terminal_get", m.Xghostty_terminal_get(t.h, key, p)); err != nil {
			return err
		}
		read(p)
		return nil
	})
}

func (t *Terminal) getU16(key int32) uint16 {
	var v uint16
	_ = t.get(key, 2, func(p int32) { v = t.in.U16(p) })
	return v
}

func (t *Terminal) getU32(key int32) uint32 {
	var v uint32
	_ = t.get(key, 4, func(p int32) { v = t.in.U32(p) })
	return v
}

func (t *Terminal) getBool(key int32) bool {
	var v bool
	_ = t.get(key, 1, func(p int32) { v = t.in.Bool(p) })
	return v
}

func (t *Terminal) getString(key int32) string {
	var v string
	_ = t.get(key, szString, func(p int32) { v = t.in.GhosttyString(p) })
	return v
}

// getLimit reads a size_t limit; ErrNoValue means unlimited.
func (t *Terminal) getLimit(key int32) int64 {
	var v int64
	err := t.get(key, 4, func(p int32) { v = int64(t.in.U32(p)) })
	if err != nil {
		return Unlimited
	}
	return v
}

func (t *Terminal) getRGB(key int32) (RGB, bool) {
	var c RGB
	err := t.get(key, szColorRgb, func(p int32) { c = readRGB(t.in, p) })
	return c, err == nil
}

func (t *Terminal) getPalette(key int32) [256]RGB {
	var pal [256]RGB
	_ = t.get(key, 256*szColorRgb, func(p int32) {
		for i := range pal {
			pal[i] = readRGB(t.in, p+int32(i)*szColorRgb)
		}
	})
	return pal
}

// Size returns the size in cells.
func (t *Terminal) Size() (cols, rows uint16) {
	return t.getU16(terminalDataCols), t.getU16(terminalDataRows)
}

// PixelSize returns the size in pixels: the size in cells times the cell
// size given to Resize.
func (t *Terminal) PixelSize() (width, height uint32) {
	return t.getU32(terminalDataWidthPx), t.getU32(terminalDataHeightPx)
}

// Cursor is the cursor's state.
type Cursor struct {
	X, Y        uint16 // position in the active area
	PendingWrap bool   // the next printed character wraps first
	Visible     bool   // DEC mode 25
	Style       Style  // the style newly printed text gets
}

// Cursor returns the cursor's state.
func (t *Terminal) Cursor() Cursor {
	var c Cursor
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szStyle)
		if err != nil {
			return err
		}
		get := func(key int32) bool { return m.Xghostty_terminal_get(t.h, key, p) == resultSuccess }
		if get(terminalDataCursorX) {
			c.X = t.in.U16(p)
		}
		if get(terminalDataCursorY) {
			c.Y = t.in.U16(p)
		}
		if get(terminalDataCursorPendingWrap) {
			c.PendingWrap = t.in.Bool(p)
		}
		if get(terminalDataCursorVisible) {
			c.Visible = t.in.Bool(p)
		}
		if get(terminalDataCursorSGRStyle) {
			c.Style = readStyle(t.in, p)
		}
		return nil
	})
	return c
}

// ActiveScreen returns which screen is showing.
func (t *Terminal) ActiveScreen() Screen { return Screen(t.getU32(terminalDataActiveScreen)) }

// KittyKeyboardFlags returns the Kitty keyboard protocol flags the program
// enabled.
func (t *Terminal) KittyKeyboardFlags() KittyKeyFlags {
	var v uint8
	_ = t.get(terminalDataKittyKeyboardFlags, 1, func(p int32) { v = t.in.U8(p) })
	return KittyKeyFlags(v)
}

// Scrollbar describes the scrollable area in rows.
type Scrollbar struct {
	Total  uint64 // rows in scrollback and the active area
	Offset uint64 // first visible row
	Len    uint64 // visible rows
}

// Scrollbar returns the viewport's position in the scrollable area.
func (t *Terminal) Scrollbar() Scrollbar {
	var s Scrollbar
	_ = t.get(terminalDataScrollbar, szTerminalScrollbar, func(p int32) {
		s = Scrollbar{
			Total:  t.in.U64(p + offTerminalScrollbarTotal),
			Offset: t.in.U64(p + offTerminalScrollbarOffset),
			Len:    t.in.U64(p + offTerminalScrollbarLen),
		}
	})
	return s
}

// MouseTracking reports whether the program enabled any mouse tracking mode.
func (t *Terminal) MouseTracking() bool { return t.getBool(terminalDataMouseTracking) }

// MouseShape returns the pointer shape the program asked for with OSC 22.
func (t *Terminal) MouseShape() MouseShape { return MouseShape(t.getU32(terminalDataMouseShape)) }

// Title returns the title set by the program (OSC 0 or 2) or SetTitle.
func (t *Terminal) Title() string { return t.getString(terminalDataTitle) }

// PWD returns the working directory the program reported (OSC 7, 9, or
// 1337), unparsed: for OSC 7 it is usually a file:// URI.
func (t *Terminal) PWD() string { return t.getString(terminalDataPWD) }

// TotalRows returns the rows of the active screen including scrollback.
func (t *Terminal) TotalRows() int { return int(t.getU32(terminalDataTotalRows)) }

// ScrollbackRows returns the rows in scrollback.
func (t *Terminal) ScrollbackRows() int { return int(t.getU32(terminalDataScrollbackRows)) }

// ViewportAtBottom reports whether the viewport follows the active area
// rather than showing scrollback.
func (t *Terminal) ViewportAtBottom() bool { return t.getBool(terminalDataViewportActive) }

// ProcessingError reports whether the engine ever failed to apply part of
// the input (for example for lack of memory). It cannot be cleared.
func (t *Terminal) ProcessingError() bool { return t.getBool(terminalDataVTProcessingError) }

// AtGround reports whether the input stream is between sequences, the safe
// point to insert sequences of your own.
func (t *Terminal) AtGround() bool { return t.getBool(terminalDataVTGround) }

// CursorAtPrompt reports whether the cursor is in a shell prompt or its
// input area, as marked by shell integration (OSC 133).
func (t *Terminal) CursorAtPrompt() bool { return t.getBool(terminalDataCursorAtPrompt) }

// ScrollbackBytes returns the scrollback byte limit, or Unlimited.
func (t *Terminal) ScrollbackBytes() int64 { return t.getLimit(terminalDataScrollbackMaxBytes) }

// ScrollbackLines returns the scrollback line limit, or Unlimited.
func (t *Terminal) ScrollbackLines() int64 { return t.getLimit(terminalDataScrollbackMaxLines) }

// ContinuationMaxBytes returns the continuation tracking limit; zero means
// tracking is off.
func (t *Terminal) ContinuationMaxBytes() int64 {
	return int64(t.getU32(terminalDataContinuationMaxBytes))
}

// Foreground returns the effective default foreground color, if one is set.
func (t *Terminal) Foreground() (RGB, bool) { return t.getRGB(terminalDataColorForeground) }

// Background returns the effective default background color, if one is set.
func (t *Terminal) Background() (RGB, bool) { return t.getRGB(terminalDataColorBackground) }

// CursorColor returns the effective cursor color, if one is set.
func (t *Terminal) CursorColor() (RGB, bool) { return t.getRGB(terminalDataColorCursor) }

// Palette returns the current 256-color palette, including changes the
// program made.
func (t *Terminal) Palette() [256]RGB { return t.getPalette(terminalDataColorPalette) }

// DefaultPalette returns the palette set with SetPalette, ignoring changes
// the program made.
func (t *Terminal) DefaultPalette() [256]RGB { return t.getPalette(terminalDataColorPaletteDefault) }

// Mode returns the current value of a terminal mode.
func (t *Terminal) Mode(mode Mode) (bool, error) {
	var v bool
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szTerminalModeConfig)
		if err != nil {
			return err
		}
		t.in.PutU16(p+offTerminalModeConfigMode, uint16(mode))
		if err := check("ghostty_terminal_get", m.Xghostty_terminal_get(t.h, terminalDataMode, p)); err != nil {
			return err
		}
		v = t.in.Bool(p + offTerminalModeConfigValue)
		return nil
	})
	return v, err
}

// SetMode sets the current value of a terminal mode, without changing what
// a reset restores.
func (t *Terminal) SetMode(mode Mode, on bool) error { return t.setMode(terminalOptionMode, mode, on) }

// SetModeDefault sets a mode's value and the value a reset restores.
func (t *Terminal) SetModeDefault(mode Mode, on bool) error {
	return t.setMode(terminalOptionModeDefault, mode, on)
}

func (t *Terminal) setMode(opt int32, mode Mode, on bool) error {
	return t.set(opt, szTerminalModeConfig, func(p int32) error {
		t.in.PutU16(p+offTerminalModeConfigMode, uint16(mode))
		t.in.PutBool(p+offTerminalModeConfigValue, on)
		return nil
	})
}

// MemoryUsage is the memory a terminal's screens hold, as the engine counts
// it. Add the primary and alternate figures for the total.
type MemoryUsage struct {
	CompressionSupported bool
	Primary, Alternate   ScreenMemory
}

// ScreenMemory is the memory one screen holds.
type ScreenMemory struct {
	Pages           uint64
	VirtualBytes    uint64
	ResidentBytes   uint64 // the figure to budget against
	CompressedPages uint64
	CompressedBytes uint64
	ImageBytes      uint64 // Kitty images, not included in ResidentBytes
}

// MemoryUsage returns the memory the screens hold. It looks at every page,
// so avoid calling it after every write.
func (t *Terminal) MemoryUsage() (MemoryUsage, error) {
	var u MemoryUsage
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szTerminalMemoryUsage)
		if err != nil {
			return err
		}
		t.in.PutU32(p+offTerminalMemoryUsageSize, szTerminalMemoryUsage)
		if err := check("ghostty_terminal_get", m.Xghostty_terminal_get(t.h, terminalDataMemoryUsage, p)); err != nil {
			return err
		}
		u.CompressionSupported = t.in.Bool(p + offTerminalMemoryUsageCompressionSupported)
		u.Primary = ScreenMemory{
			Pages:           t.in.U64(p + offTerminalMemoryUsagePrimaryPages),
			VirtualBytes:    t.in.U64(p + offTerminalMemoryUsagePrimaryVirtualBytes),
			ResidentBytes:   t.in.U64(p + offTerminalMemoryUsagePrimaryResidentBytes),
			CompressedPages: t.in.U64(p + offTerminalMemoryUsagePrimaryCompressedPages),
			CompressedBytes: t.in.U64(p + offTerminalMemoryUsagePrimaryCompressedBytes),
			ImageBytes:      t.in.U64(p + offTerminalMemoryUsagePrimaryImageBytes),
		}
		u.Alternate = ScreenMemory{
			Pages:           t.in.U64(p + offTerminalMemoryUsageAlternatePages),
			VirtualBytes:    t.in.U64(p + offTerminalMemoryUsageAlternateVirtualBytes),
			ResidentBytes:   t.in.U64(p + offTerminalMemoryUsageAlternateResidentBytes),
			CompressedPages: t.in.U64(p + offTerminalMemoryUsageAlternateCompressedPages),
			CompressedBytes: t.in.U64(p + offTerminalMemoryUsageAlternateCompressedBytes),
			ImageBytes:      t.in.U64(p + offTerminalMemoryUsageAlternateImageBytes),
		}
		return nil
	})
	return u, err
}

// set calls ghostty_terminal_set with size bytes of scratch memory that fill
// prepares. A nil fill passes NULL, which restores the option's default.
func (t *Terminal) set(opt, size int32, fill func(p int32) error) error {
	return t.in.Do(func(m *engine.Module) error {
		var p int32
		if fill != nil {
			var err error
			if p, err = t.in.Alloc(size); err != nil {
				return err
			}
			if err := fill(p); err != nil {
				return err
			}
		}
		return check("ghostty_terminal_set", m.Xghostty_terminal_set(t.h, opt, p))
	})
}

func (t *Terminal) setBool(opt int32, v bool) error {
	return t.set(opt, 1, func(p int32) error { t.in.PutBool(p, v); return nil })
}

// setSize sets a size_t option; negative values mean SIZE_MAX.
func (t *Terminal) setSize(opt int32, v int64) error {
	return t.set(opt, 4, func(p int32) error {
		if v < 0 || v > math.MaxUint32 {
			t.in.PutU32(p, math.MaxUint32)
		} else {
			t.in.PutU32(p, uint32(v))
		}
		return nil
	})
}

func (t *Terminal) setString(opt int32, s string) error {
	return t.set(opt, szString, func(p int32) error { return t.in.PutGhosttyString(p, s) })
}

func (t *Terminal) setRGB(opt int32, c *RGB) error {
	if c == nil {
		return t.set(opt, 0, nil)
	}
	return t.set(opt, szColorRgb, func(p int32) error { putRGB(t.in, p, *c); return nil })
}

// SetTitle sets the title, as OSC 2 would.
func (t *Terminal) SetTitle(s string) error { return t.setString(terminalOptionTitle, s) }

// SetPWD sets the working directory, as OSC 7 would.
func (t *Terminal) SetPWD(s string) error { return t.setString(terminalOptionPWD, s) }

// SetForeground sets the default foreground color; nil unsets it.
func (t *Terminal) SetForeground(c *RGB) error { return t.setRGB(terminalOptionColorForeground, c) }

// SetBackground sets the default background color; nil unsets it.
func (t *Terminal) SetBackground(c *RGB) error { return t.setRGB(terminalOptionColorBackground, c) }

// SetCursorColor sets the default cursor color; nil unsets it.
func (t *Terminal) SetCursorColor(c *RGB) error { return t.setRGB(terminalOptionColorCursor, c) }

// SetPalette sets the default 256-color palette; nil restores the built-in
// palette.
func (t *Terminal) SetPalette(pal *[256]RGB) error {
	if pal == nil {
		return t.set(terminalOptionColorPalette, 0, nil)
	}
	return t.set(terminalOptionColorPalette, 256*szColorRgb, func(p int32) error {
		for i, c := range pal {
			putRGB(t.in, p+int32(i)*szColorRgb, c)
		}
		return nil
	})
}

// SetScrollbackBytes limits scrollback memory, in whole pages. Zero turns
// scrollback off and erases it; Unlimited removes the limit.
func (t *Terminal) SetScrollbackBytes(n int64) error {
	return t.setSize(terminalOptionScrollbackMaxBytes, n)
}

// SetScrollbackLines limits scrollback to about n lines, in whole pages.
// Unlimited removes the limit.
func (t *Terminal) SetScrollbackLines(n int64) error {
	return t.setSize(terminalOptionScrollbackMaxLines, n)
}

// SetContinuationMaxBytes sets the continuation tracking limit (see
// Options.ContinuationMaxBytes); zero turns tracking off.
func (t *Terminal) SetContinuationMaxBytes(n int64) error {
	return t.setSize(terminalOptionContinuationMaxBytes, n)
}

// SetDefaultCursor sets the cursor shape and blinking that DECSCUSR 0
// restores.
func (t *Terminal) SetDefaultCursor(style CursorStyle, blink bool) error {
	err := t.set(terminalOptionDefaultCursorStyle, 4, func(p int32) error { t.in.PutI32(p, int32(style)); return nil })
	if err != nil {
		return err
	}
	return t.setBool(terminalOptionDefaultCursorBlink, blink)
}

// SetTitleReport allows title reports (CSI 21 t). They are off by default
// because a program could set a title and read it back as input.
func (t *Terminal) SetTitleReport(on bool) error { return t.setBool(terminalOptionTitleReport, on) }

// SetChecksumReport allows DECRQCRA checksum reports. They are off by
// default because a program could read the whole screen through them.
func (t *Terminal) SetChecksumReport(on bool) error {
	return t.setBool(terminalOptionXtChecksumReport, on)
}

// SetGlyphProtocol turns Glyph Protocol APC handling on or off (off by
// default).
func (t *Terminal) SetGlyphProtocol(on bool) error { return t.setBool(terminalOptionGlyphProtocol, on) }

// SetResizePullScrollback sets whether growing the terminal pulls rows back
// from scrollback (the default). Turn it off when the PTY keeps its own
// screen without scrollback, such as Windows ConPTY.
func (t *Terminal) SetResizePullScrollback(on bool) error {
	return t.setBool(terminalOptionResizePullScrollback, on)
}

// SetTerminfoName sets the terminfo name reported for an XTGETTCAP "TN"
// query, such as "xterm-256color".
func (t *Terminal) SetTerminfoName(name string) error {
	return t.setString(terminalOptionTerminfoName, name)
}

// SetAPCMaxBytes limits how much an APC sequence may buffer; negative
// restores the built-in limits.
func (t *Terminal) SetAPCMaxBytes(n int64) error {
	if n < 0 {
		return t.set(terminalOptionAPCMaxBytes, 0, nil)
	}
	return t.setSize(terminalOptionAPCMaxBytes, n)
}

// SetClipboardWriteMaxBytes limits one Kitty clipboard (OSC 5522) write;
// Unlimited removes the limit.
func (t *Terminal) SetClipboardWriteMaxBytes(n int64) error {
	return t.setSize(terminalOptionClipboardWriteMaxBytes, n)
}

// SetUnknownMaxBytes sets how much of each unsupported sequence is kept for
// UnknownSequenceHandler; zero turns reporting off.
func (t *Terminal) SetUnknownMaxBytes(n int64) error {
	if err := t.setSize(terminalOptionUnknownMaxBytes, n); err != nil {
		return err
	}
	t.unknownMax = n
	return nil
}

// SetKittyImageStorageLimit sets the Kitty image storage limit in bytes per
// screen; zero turns the Kitty graphics protocol off.
func (t *Terminal) SetKittyImageStorageLimit(n uint64) error {
	return t.set(terminalOptionKittyImageStorageLimit, 8, func(p int32) error { t.in.PutU64(p, n); return nil })
}

// SetKittyImageMedia allows Kitty images to load from files, from temporary
// files inside tempDir (empty disables), and from shared memory. All are off
// by default: they let the program make the terminal read local files.
func (t *Terminal) SetKittyImageMedia(file bool, tempDir string, sharedMem bool) error {
	if err := t.setBool(terminalOptionKittyImageMediumFile, file); err != nil {
		return err
	}
	var err error
	if tempDir == "" {
		err = t.set(terminalOptionKittyImageMediumTempFile, 0, nil)
	} else {
		err = t.setString(terminalOptionKittyImageMediumTempFile, tempDir)
	}
	if err != nil {
		return err
	}
	return t.setBool(terminalOptionKittyImageMediumSharedMem, sharedMem)
}

func (t *Terminal) scroll(tag int32, v int64) error {
	return t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szTerminalScrollViewport)
		if err != nil {
			return err
		}
		t.in.PutI32(p+offTerminalScrollViewportTag, tag)
		t.in.PutU32(p+offTerminalScrollViewportValue, uint32(v))
		return check("ghostty_terminal_scroll_viewport", m.Xghostty_terminal_scroll_viewport(t.h, p))
	})
}

// ScrollToTop shows the top of the scrollback.
func (t *Terminal) ScrollToTop() error { return t.scroll(terminalScrollViewportTagTop, 0) }

// ScrollToBottom shows the active area.
func (t *Terminal) ScrollToBottom() error { return t.scroll(terminalScrollViewportTagBottom, 0) }

// ScrollBy moves the viewport by delta rows; negative moves up.
func (t *Terminal) ScrollBy(delta int) error {
	return t.scroll(terminalScrollViewportTagDelta, int64(delta))
}

// ScrollToRow makes row (counted from the top of the scrollback, as in
// Scrollbar.Offset) the first visible row.
func (t *Terminal) ScrollToRow(row uint32) error {
	return t.scroll(terminalScrollViewportTagRow, int64(row))
}

// ScrollByPrompts moves the viewport by n shell prompts; negative moves
// back. It needs shell integration (OSC 133).
func (t *Terminal) ScrollByPrompts(n int) error {
	return t.scroll(terminalScrollViewportTagDeltaPrompt, int64(n))
}

// CompressionActivity returns a token that changes whenever scrollback
// changes in a way that may make compression worthwhile.
func (t *Terminal) CompressionActivity() uint64 {
	var v uint64
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_terminal_compression_activity", m.Xghostty_terminal_compression_activity(t.h, p)); err != nil {
			return err
		}
		v = t.in.U64(p)
		return nil
	})
	return v
}

// Compress compresses eligible scrollback.
func (t *Terminal) Compress(mode CompressionMode) (CompressionResult, error) {
	var res CompressionResult
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_terminal_compress", m.Xghostty_terminal_compress(t.h, int32(mode), p)); err != nil {
			return err
		}
		res = CompressionResult(t.in.I32(p))
		return nil
	})
	return res, err
}

// Continuation returns the bytes of the escape sequence or UTF-8 character
// left unfinished by the last write: writing them into an equivalent
// terminal recreates the parser state. It is empty at ground and fails when
// tracking is off (see Options.ContinuationMaxBytes).
func (t *Terminal) Continuation() ([]byte, error) {
	var out []byte
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_terminal_continuation_alloc", m.Xghostty_terminal_continuation_alloc(t.h, 0, p, p+4)); err != nil {
			return err
		}
		ptr, n := int32(t.in.U32(p)), int32(t.in.U32(p+4))
		out = t.in.Bytes(ptr, n)
		m.Xghostty_free(0, ptr, n)
		return nil
	})
	return out, err
}
