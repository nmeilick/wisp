package cli

import (
	"os"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pausing lets a read of the console stop for a pager: a read waits on the console's input handle and a wake event
// together, and reads only once a key with text is waiting, so it never blocks in ReadConsole where nothing could
// stop it. It reads UTF-16 with ReadConsoleW and keeps what does not fit the caller's buffer itself, since what the
// console handle signals is only what the console still holds.
type pausing struct {
	mu     sync.Mutex // held while a read checks for keys and reads them, so Pause waits for a read in progress
	resume chan struct{}
	wake   windows.Handle
	ok     bool
	left   []byte // read and converted, not yet returned
	high   uint16 // the first half of a surrogate pair whose second half is still in the console
}

func newOSTerminal(in, out *os.File) *osTerminal {
	t := &osTerminal{in: in, out: out}
	if ev, err := windows.CreateEvent(nil, 0, 0, nil); err == nil {
		t.wake, t.ok = ev, true
	}
	return t
}

func (t *osTerminal) Read(p []byte) (int, error) {
	if !t.ok {
		return t.in.Read(p)
	}
	if len(p) == 0 {
		return 0, nil
	}
	in := windows.Handle(t.in.Fd())
	for {
		t.mu.Lock()
		paused := t.resume
		if paused == nil && len(t.left) > 0 {
			n := copy(p, t.left)
			t.left = t.left[n:]
			t.mu.Unlock()
			return n, nil
		}
		t.mu.Unlock()
		if paused != nil {
			<-paused
			continue
		}
		ev, err := windows.WaitForMultipleObjects([]windows.Handle{in, t.wake}, false, windows.INFINITE)
		if err != nil {
			return 0, err
		}
		if ev != windows.WAIT_OBJECT_0 {
			continue // woken by Pause, or the wait gave up
		}
		t.mu.Lock()
		if t.resume != nil {
			t.mu.Unlock()
			continue
		}
		n, err := t.readKeys(in, p)
		t.mu.Unlock()
		if err != nil || n > 0 {
			return n, err
		}
	}
}

// readKeys reads what the console holds into p, keeping the rest, once a key with text waits; t.mu is held.
func (t *osTerminal) readKeys(in windows.Handle, p []byte) (int, error) {
	ready, err := keyWaiting(in)
	if err != nil || !ready {
		return 0, err
	}
	var buf [1024]uint16
	var got uint32
	if err := windows.ReadConsole(in, &buf[0], uint32(len(buf)), &got, nil); err != nil {
		return 0, err
	}
	units := buf[:got]
	if t.high != 0 {
		units = append([]uint16{t.high}, units...)
		t.high = 0
	}
	if k := len(units); k > 0 && units[k-1] >= 0xd800 && units[k-1] < 0xdc00 {
		t.high, units = units[k-1], units[:k-1]
	}
	text := []byte(string(utf16.Decode(units)))
	n := copy(p, text)
	t.left = append(t.left[:0:0], text[n:]...)
	return n, nil
}

// Pause stops reading the console until resume is called.
func (t *osTerminal) Pause() (func(), bool) {
	if !t.ok {
		return nil, false
	}
	t.mu.Lock()
	ch := make(chan struct{})
	t.resume = ch
	t.mu.Unlock()
	_ = windows.SetEvent(t.wake)
	return func() {
		t.mu.Lock()
		if t.resume == ch {
			t.resume = nil
		}
		t.mu.Unlock()
		close(ch)
	}, true
}

// inputRecord is the console's INPUT_RECORD as far as a key event goes.
type inputRecord struct {
	eventType uint16
	_         uint16
	keyDown   int32
	repeat    uint16
	vk        uint16
	scan      uint16
	char      uint16
	state     uint32
}

// vkMenu is the Alt key's virtual key code.
const vkMenu = 0x12

var (
	procPeekConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekConsoleInputW")
	procReadConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")
)

// keyWaiting reports whether the console's input holds a key press with text, which a read returns at once. Records
// before it that a read would skip and then wait (focus, mouse, and size events, key releases) are taken out when no
// such key follows them.
func keyWaiting(in windows.Handle) (bool, error) {
	var recs [64]inputRecord
	var n uint32
	if r, _, err := procPeekConsoleInput.Call(uintptr(in), uintptr(unsafe.Pointer(&recs[0])), uintptr(len(recs)),
		uintptr(unsafe.Pointer(&n))); r == 0 {
		return false, err
	}
	for _, r := range recs[:n] {
		// Alt with the number pad, and some pasted characters, arrive on the release of Alt.
		if r.eventType == windows.KEY_EVENT && r.char != 0 && (r.keyDown != 0 || r.vk == vkMenu) {
			return true, nil
		}
	}
	if n > 0 {
		var got uint32
		if r, _, err := procReadConsoleInput.Call(uintptr(in), uintptr(unsafe.Pointer(&recs[0])), uintptr(n),
			uintptr(unsafe.Pointer(&got))); r == 0 {
			return false, err
		}
	}
	return false, nil
}

func isTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// MakeRaw turns off line input, echo, and Ctrl-C processing on the console's input, and turns on virtual terminal
// input (keys arrive as escape sequences) and output (escape sequences are interpreted), with UTF-8 code pages.
func (t *osTerminal) MakeRaw() (func(), error) {
	in, out := windows.Handle(t.in.Fd()), windows.Handle(t.out.Fd())
	var inMode, outMode uint32
	if err := windows.GetConsoleMode(in, &inMode); err != nil {
		return nil, err
	}
	if err := windows.GetConsoleMode(out, &outMode); err != nil {
		return nil, err
	}
	inCP, _ := windows.GetConsoleCP()
	outCP, _ := windows.GetConsoleOutputCP()
	raw := inMode &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT |
		windows.ENABLE_MOUSE_INPUT | windows.ENABLE_QUICK_EDIT_MODE)
	raw |= windows.ENABLE_VIRTUAL_TERMINAL_INPUT | windows.ENABLE_EXTENDED_FLAGS
	if err := windows.SetConsoleMode(in, raw); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(out, outMode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.DISABLE_NEWLINE_AUTO_RETURN); err != nil {
		_ = windows.SetConsoleMode(in, inMode)
		return nil, err
	}
	_ = windows.SetConsoleCP(cpUTF8)
	_ = windows.SetConsoleOutputCP(cpUTF8)
	return func() {
		_ = windows.SetConsoleMode(in, inMode)
		_ = windows.SetConsoleMode(out, outMode)
		if inCP != 0 {
			_ = windows.SetConsoleCP(inCP)
		}
		if outCP != 0 {
			_ = windows.SetConsoleOutputCP(outCP)
		}
	}, nil
}

func (t *osTerminal) Size() (int, int, error) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(t.out.Fd()), &info); err != nil {
		return 0, 0, err
	}
	return int(info.Window.Right-info.Window.Left) + 1, int(info.Window.Bottom-info.Window.Top) + 1, nil
}

// Resized polls the console size: Windows sends no signal on a resize, and window events would need the console's
// event input, which virtual terminal input replaces.
func (t *osTerminal) Resized() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		c0, r0, _ := t.Size()
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				c, r, err := t.Size()
				if err == nil && (c != c0 || r != r0) {
					c0, r0 = c, r
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			case <-done:
				return
			}
		}
	}()
	return ch, func() { close(done) }
}

func (t *osTerminal) Name() string { return "console" }

// signalNumber returns 0: Windows programs end with exit codes, not signals.
func signalNumber(string) int { return 0 }

// cpUTF8 is the UTF-8 console code page.
const cpUTF8 = 65001
