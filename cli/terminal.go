package cli

import (
	"context"
	"io"
	"os"
	"sync"
)

// Terminal is the user's own terminal, which attach and play take over. The CLI derives one from stdin and stdout
// when both are terminals; tests and host programs may inject their own.
type Terminal interface {
	// Read reads keys.
	io.Reader
	// Write writes to the screen.
	io.Writer
	// MakeRaw switches the terminal to raw mode (no echo, no line editing, no signals from keys, and on Windows
	// virtual terminal input and output) and returns a function that restores the previous mode.
	MakeRaw() (restore func(), err error)
	// Size returns the terminal's size in cells.
	Size() (cols, rows int, err error)
	// Resized delivers a value whenever the size may have changed, until stop is called.
	Resized() (ch <-chan struct{}, stop func())
	// Name describes the terminal for labels, such as "pts/3"; empty when unknown.
	Name() string
}

// terminal returns the injected terminal, or the process's own when stdin and stdout are terminals; nil otherwise.
func (a *app) terminal() Terminal {
	if a.cfg.Terminal != nil {
		return a.cfg.Terminal
	}
	if a.osTerm != nil {
		return a.osTerm
	}
	in, ok1 := a.stdin.(*os.File)
	out, ok2 := a.stdout.(*os.File)
	if !ok1 || !ok2 || !isTerminal(in) || !isTerminal(out) {
		return nil
	}
	a.osTerm = newOSTerminal(in, out)
	return a.osTerm
}

// keyReader reads the terminal for one reader at a time without losing keys: a read that its caller gave up on (a
// cancelled prompt, an attach that ended) keeps going, and its keys go to the next reader. Otherwise no read runs
// while nobody asks, so a program this command starts (an editor) gets the keys itself; after a read was given up
// on, the first key typed into such a program still goes to that read.
type keyReader struct {
	r       io.Reader
	mu      sync.Mutex
	pending chan keyRead // the read in progress, nil when none
	rest    []byte       // read, not yet returned
	err     error        // the error that came with rest, returned after it
}

type keyRead struct {
	b   []byte
	err error
}

// read returns keys, or ctx's error when ctx ends first; the read then stays pending for the next call.
func (k *keyReader) read(ctx context.Context, p []byte) (int, error) {
	k.mu.Lock()
	if len(k.rest) > 0 {
		n := copy(p, k.rest)
		k.rest = k.rest[n:]
		k.mu.Unlock()
		return n, nil
	}
	if k.err != nil {
		err := k.err
		k.err = nil
		k.mu.Unlock()
		return 0, err
	}
	ch := k.pending
	if ch == nil {
		ch = make(chan keyRead, 1)
		k.pending = ch
		go func() {
			buf := make([]byte, 4096)
			n, err := k.r.Read(buf)
			ch <- keyRead{buf[:n], err}
		}()
	}
	k.mu.Unlock()
	select {
	case r := <-ch:
		k.mu.Lock()
		k.pending = nil
		n := copy(p, r.b)
		k.rest = r.b[n:]
		if n == 0 {
			k.mu.Unlock()
			return 0, r.err
		}
		k.err = r.err
		k.mu.Unlock()
		return n, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// Read reads keys, waiting as long as it takes.
func (k *keyReader) Read(p []byte) (int, error) { return k.read(context.Background(), p) }

// keyReaderFor returns the reader of term's keys, made once.
func (a *app) keyReaderFor(term Terminal) *keyReader {
	if a.keys == nil {
		a.keys = &keyReader{r: term}
	}
	return a.keys
}

// readKeys reads term's keys through the drawn views' console once one runs, and through the key reader before.
func (a *app) readKeys(ctx context.Context, term Terminal, p []byte) (int, error) {
	if a.con != nil {
		return a.con.ReadContext(ctx, p)
	}
	return a.keyReaderFor(term).read(ctx, p)
}

// pauser is a terminal whose reading can stop for a while, so another program (a pager) reads the keys meanwhile.
type pauser interface {
	// Pause stops reading until resume is called; ok is false when this terminal cannot stop a read in progress.
	Pause() (resume func(), ok bool)
}

// osTerminal is a terminal on the process's own files.
type osTerminal struct {
	in  *os.File
	out *os.File
	pausing
}

func (t *osTerminal) Write(p []byte) (int, error) { return t.out.Write(p) }
