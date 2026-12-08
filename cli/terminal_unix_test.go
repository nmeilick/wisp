//go:build linux || darwin

package cli

import (
	"os"
	"testing"
	"time"
)

// TestPauseLeavesKeysToAnotherReader checks that a paused terminal read takes nothing typed meanwhile, as a pager
// needs, and reads again after resume.
func TestPauseLeavesKeysToAnotherReader(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	term := newOSTerminal(r, w)
	got := make(chan string, 4)
	go func() {
		buf := make([]byte, 16)
		for {
			n, err := term.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				got <- string(buf[:n])
			}
		}
	}()
	resume, ok := term.Pause()
	if !ok {
		t.Fatal("no pause")
	}
	if _, err := w.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	// The pager reads the key, not the paused reader.
	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil || buf[0] != 'q' {
		t.Fatalf("the other reader got %q, %v", buf, err)
	}
	resume()
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		if s != "x" {
			t.Fatalf("after resume the terminal read %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no read after resume")
	}
}
