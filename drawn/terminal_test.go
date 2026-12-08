package drawn

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// chunkTerm is a Terminal whose keys come from one reader.
type chunkTerm struct{ io.Reader }

func (chunkTerm) Write(p []byte) (int, error) { return len(p), nil }
func (chunkTerm) Size() (int, int, error)     { return 80, 24, nil }
func (chunkTerm) Resized() <-chan struct{}    { return nil }
func (chunkTerm) Raw() (func() error, error)  { return func() error { return nil }, nil }

func TestConsoleReadKeepsWhatDoesNotFit(t *testing.T) {
	paste := strings.Repeat("0123456789", 100)
	c := NewConsole(chunkTerm{strings.NewReader(paste)})
	var got bytes.Buffer
	buf := make([]byte, 256)
	for got.Len() < len(paste) {
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("after %d bytes: %v", got.Len(), err)
		}
		got.Write(buf[:n])
	}
	if got.String() != paste {
		t.Fatalf("the paste came back as %d bytes, changed", got.Len())
	}
}

// deadlineTerm is a memory terminal whose reads a deadline interrupts, as an *os.File's can be, and which counts
// the reads in progress.
type deadlineTerm struct {
	*memTerm
	mu       sync.Mutex
	deadline chan struct{} // closed when the read deadline passes
	reading  int
}

func newDeadlineTerm(t *testing.T) *deadlineTerm {
	return &deadlineTerm{memTerm: newMemTerm(t, 30, 8), deadline: make(chan struct{})}
}

func (d *deadlineTerm) Read(p []byte) (int, error) {
	d.mu.Lock()
	d.reading++
	stop := d.deadline
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.reading--
		d.mu.Unlock()
	}()
	select {
	case b := <-d.in:
		return copy(p, b), nil
	case <-d.closed:
		return 0, io.EOF
	case <-stop:
		return 0, os.ErrDeadlineExceeded
	}
}

func (d *deadlineTerm) SetReadDeadline(at time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if at.IsZero() {
		d.deadline = make(chan struct{})
	} else {
		close(d.deadline)
	}
	return nil
}

func (d *deadlineTerm) reads() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reading
}

func TestAttachLeavesNoReadOutstanding(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	d := newDeadlineTerm(t)
	done := attachOn(t, f.svc, d, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	d.typeKeys("x")
	b.waitTyped("x")
	d.typeKeys("\x11")
	waitResult(t, done)
	if n := d.reads(); n != 0 {
		t.Fatalf("%d reads outstanding after Attach returned", n)
	}
	done = attachOn(t, f.svc, d, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	d.typeKeys("y")
	b.waitTyped("xy")
	d.typeKeys("\x11")
	waitResult(t, done)
}

func TestALaterAttachTakesOverTheReaderAndItsKeys(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	m := newMemTerm(t, 30, 8)
	done := attach(t, f.svc, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	m.typeKeys("x")
	b.waitTyped("x")
	m.typeKeys("\x11")
	waitResult(t, done)
	// Typed between the views: the first view's reader takes it, and the next view gets it.
	m.typeKeys("y")
	done = attach(t, f.svc, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	b.waitTyped("xy")
	m.typeKeys("\x11")
	waitResult(t, done)
}
