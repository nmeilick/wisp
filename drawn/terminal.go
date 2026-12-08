package drawn

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/nmeilick/wisp/compose"
)

// Terminal is the host's terminal a drawn view runs on: the person's keys come from Read and the view's bytes go to
// Write.
type Terminal interface {
	io.Reader
	io.Writer
	// Size returns the window size in cells.
	Size() (cols, rows int, err error)
	// Resized delivers a value after each change of the window size; nil when the terminal never reports one.
	Resized() <-chan struct{}
	// Raw puts the terminal into raw mode (no echo, no line editing, no signals from keys) and returns the function
	// that restores it. A terminal that is raw already returns a restore that does nothing.
	Raw() (restore func() error, err error)
}

// Console is a Terminal whose input one goroutine reads, so drawn views, the launcher, and the attaches it opens can
// take turns on one terminal without a read left over from an earlier view taking the next view's keys. A host that
// runs drawn views on its terminal more than once, or reads the terminal itself in between, wraps it in a Console
// once and passes that, and reads its own input through Console.Read.
//
// Attach and Launch wrap any other Terminal themselves. When the terminal can interrupt a read (it has
// SetReadDeadline, and an interrupted Read fails with os.ErrDeadlineExceeded, as with an *os.File in non-blocking
// mode), they stop reading when they return, so no read stays
// outstanding. Otherwise the read they started stays outstanding until a key comes; for a terminal passed as a
// pointer they keep that one reader with the input it read, and a later Attach or Launch on the same terminal
// takes it over, so no key is lost and two reads never run at once. A terminal that is neither gets a reader of its
// own each time, which a host avoids by passing a Console.
type Console struct {
	t       Terminal
	chunks  chan []byte
	errOnce sync.Once
	errCh   chan struct{}
	err     error
	mu      sync.Mutex
	rest    []byte        // part of a chunk a Read had no room for
	reading bool          // a reader goroutine runs
	pausing bool          // pause asked the reader to stop at its interrupted read
	stopped chan struct{} // closed when the running reader returns
	kept    bool          // consoles holds it
	caps    compose.Caps  // what the terminal shows, as the views on it learned
	capsSet bool          // caps holds what the environment said, and the terminal was asked
}

// takeCaps returns what the terminal shows as far as earlier views learned, and whether this view is the first and
// must ask the terminal; the first gets what getenv says.
func (c *Console) takeCaps(getenv func(string) string) (compose.Caps, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.capsSet {
		return c.caps, false
	}
	c.caps, c.capsSet = compose.DetectCaps(getenv), true
	return c.caps, true
}

// currentCaps returns what the views on the terminal learned of it so far.
func (c *Console) currentCaps() compose.Caps {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps
}

// keepCaps keeps what a view learned of the terminal for the views after it.
func (c *Console) keepCaps(caps compose.Caps) {
	c.mu.Lock()
	c.caps = caps
	c.mu.Unlock()
}

// NewConsole wraps t; its reading starts with the first view.
func NewConsole(t Terminal) *Console {
	if c, ok := t.(*Console); ok {
		return c
	}
	return &Console{t: t, chunks: make(chan []byte, 16), errCh: make(chan struct{})}
}

// consoles are the Consoles Attach and Launch made for terminals the host passed as pointers without wrapping them,
// so a later view on the same terminal takes over its reader and the input it read instead of starting a second
// read. An entry goes once its reader stopped with no input left to hand over. It is the package's only state
// outside a call.
var consoles = struct {
	sync.Mutex
	m map[Terminal]*Console
}{m: map[Terminal]*Console{}}

// consoleFor returns the Console a view runs on, and whether the call made it (or took it from consoles) rather
// than the host passing it.
func consoleFor(t Terminal) (*Console, bool) {
	if c, ok := t.(*Console); ok {
		return c, false
	}
	if reflect.ValueOf(t).Kind() != reflect.Pointer {
		return NewConsole(t), true
	}
	consoles.Lock()
	defer consoles.Unlock()
	c := consoles.m[t]
	if c == nil || c.failed() {
		c = NewConsole(t)
		c.kept = true
		consoles.m[t] = c
	}
	return c, true
}

// forget drops the Console from consoles once nothing of it needs keeping: its reader stopped, and no input waits.
func (c *Console) forget() {
	if !c.kept {
		return
	}
	consoles.Lock()
	defer consoles.Unlock()
	if consoles.m[c.t] == c {
		delete(consoles.m, c.t)
	}
}

func (c *Console) failed() bool {
	select {
	case <-c.errCh:
		return true
	default:
		return false
	}
}

// deadliner is a terminal whose reads can be interrupted.
type deadliner interface {
	SetReadDeadline(t time.Time) error
}

func (c *Console) start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reading && c.pausing {
		// A pause that has not stopped the reader yet: it reads on.
		c.pausing = false
		if d, ok := c.t.(deadliner); ok {
			_ = d.SetReadDeadline(time.Time{})
		}
	}
	if c.reading || c.failed() {
		return
	}
	c.reading, c.pausing = true, false
	c.stopped = make(chan struct{})
	go c.read(c.stopped)
}

func (c *Console) read(stopped chan struct{}) {
	defer close(stopped)
	buf := make([]byte, 4096)
	for {
		n, err := c.t.Read(buf)
		if n > 0 {
			c.chunks <- append([]byte(nil), buf[:n]...)
		}
		if err == nil {
			continue
		}
		c.mu.Lock()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if !c.pausing {
				// The deadline of a pause that start called off: read on, unless it cannot be cleared.
				if d, ok := c.t.(deadliner); !ok || d.SetReadDeadline(time.Time{}) == nil {
					c.mu.Unlock()
					continue
				}
			}
			c.reading, c.pausing = false, false
			if d, ok := c.t.(deadliner); ok {
				_ = d.SetReadDeadline(time.Time{})
			}
			c.mu.Unlock()
			return
		}
		c.reading = false
		c.mu.Unlock()
		c.forget()
		c.errOnce.Do(func() {
			if errors.Is(err, io.EOF) {
				err = io.EOF
			}
			c.err = err
			close(c.errCh)
		})
		return
	}
}

// pause stops the reader when the terminal can interrupt a read, so that no read stays outstanding; the next view
// or Read starts reading again. Input read already stays in the Console.
func (c *Console) pause() {
	d, ok := c.t.(deadliner)
	if !ok {
		return
	}
	c.mu.Lock()
	if !c.reading {
		c.mu.Unlock()
		return
	}
	stopped := c.stopped
	if err := d.SetReadDeadline(time.Now()); err != nil {
		// The terminal cannot interrupt this read after all; the reader goes on.
		c.mu.Unlock()
		return
	}
	c.pausing = true
	c.mu.Unlock()
	select {
	case <-stopped:
		c.mu.Lock()
		idle := len(c.chunks) == 0 && c.rest == nil
		c.mu.Unlock()
		if idle {
			c.forget()
		}
	case <-time.After(time.Second):
		// The reader is stuck handing over input nobody takes, so it is not reading: the deadline stays set, and
		// its next read fails and stops it, unless the next view calls the pause off first.
	}
}

// Read returns input that no view has taken.
func (c *Console) Read(p []byte) (int, error) { return c.ReadContext(context.Background(), p) }

// ReadContext is Read that gives up when ctx ends, leaving the input to the next reader. What does not fit in p is
// kept for the next Read or view.
func (c *Console) ReadContext(ctx context.Context, p []byte) (int, error) {
	c.start()
	if b := c.takeRest(); b != nil {
		return c.give(p, b), nil
	}
	select {
	case b := <-c.chunks:
		return c.give(p, b), nil
	case <-c.errCh:
		select {
		case b := <-c.chunks:
			return c.give(p, b), nil
		default:
		}
		return 0, c.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// give copies b into p and keeps what does not fit.
func (c *Console) give(p, b []byte) int {
	n := copy(p, b)
	if n < len(b) {
		c.mu.Lock()
		c.rest = b[n:]
		c.mu.Unlock()
	}
	return n
}

// takeRest returns and clears the input a Read had no room for.
func (c *Console) takeRest() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.rest
	c.rest = nil
	return b
}

// input returns the channel of input chunks and the channel closed when reading failed, and the input a Read left,
// which comes before the channel's.
func (c *Console) input() (<-chan []byte, <-chan struct{}, []byte) {
	c.start()
	return c.chunks, c.errCh, c.takeRest()
}

// Write writes to the terminal.
func (c *Console) Write(p []byte) (int, error) { return c.t.Write(p) }

// Size returns the terminal's size.
func (c *Console) Size() (int, int, error) { return c.t.Size() }

// Resized returns the terminal's resize notifications.
func (c *Console) Resized() <-chan struct{} { return c.t.Resized() }

// Raw puts the terminal into raw mode.
func (c *Console) Raw() (func() error, error) { return c.t.Raw() }
