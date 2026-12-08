//go:build linux || darwin

package cli

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// pausing lets a read of the terminal stop for a pager: reads wait on the terminal and a wake pipe together.
type pausing struct {
	mu     sync.Mutex
	resume chan struct{} // set while paused
	wakeR  int
	wakeW  int
	ok     bool
}

func newOSTerminal(in, out *os.File) *osTerminal {
	t := &osTerminal{in: in, out: out}
	var p [2]int
	// Programs this command starts (a pager, an editor, a manager) must not inherit the pipe; the fork lock keeps a
	// start on another goroutine from catching it between the two calls.
	syscall.ForkLock.RLock()
	err := unix.Pipe(p[:])
	if err == nil {
		unix.CloseOnExec(p[0])
		unix.CloseOnExec(p[1])
	}
	syscall.ForkLock.RUnlock()
	if err == nil {
		t.wakeR, t.wakeW, t.ok = p[0], p[1], true
	}
	return t
}

func (t *osTerminal) Read(p []byte) (int, error) {
	if !t.ok {
		return t.in.Read(p)
	}
	fd := int(t.in.Fd())
	for {
		t.mu.Lock()
		paused := t.resume
		t.mu.Unlock()
		if paused != nil {
			<-paused
			continue
		}
		fdReady, wakeReady, err := waitReadable(fd, t.wakeR)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, err
		}
		if wakeReady {
			var b [1]byte
			_, _ = unix.Read(t.wakeR, b[:])
			continue
		}
		if !fdReady {
			continue
		}
		n, err := unix.Read(fd, p)
		switch {
		case errors.Is(err, unix.EINTR), errors.Is(err, unix.EAGAIN):
			continue
		case err != nil:
			return 0, err
		case n == 0:
			return 0, io.EOF
		}
		return n, nil
	}
}

// Pause stops reading the terminal until resume is called.
func (t *osTerminal) Pause() (func(), bool) {
	if !t.ok {
		return nil, false
	}
	t.mu.Lock()
	ch := make(chan struct{})
	t.resume = ch
	t.mu.Unlock()
	_, _ = unix.Write(t.wakeW, []byte{1})
	return func() {
		t.mu.Lock()
		if t.resume == ch {
			t.resume = nil
		}
		t.mu.Unlock()
		close(ch)
	}, true
}

func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlGetTermios)
	return err == nil
}

// MakeRaw puts the input side into raw mode as cfmakeraw does, and turns off output processing on the same
// terminal, so the program's bytes reach the screen unchanged.
func (t *osTerminal) MakeRaw() (func(), error) {
	fd := int(t.in.Fd())
	old, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	raw := *old
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &raw); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, ioctlSetTermios, old) }, nil
}

func (t *osTerminal) Size() (int, int, error) {
	ws, err := unix.IoctlGetWinsize(int(t.out.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return int(ws.Col), int(ws.Row), nil
}

func (t *osTerminal) Resized() (<-chan struct{}, func()) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGWINCH)
	ch := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-sig:
				select {
				case ch <- struct{}{}:
				default:
				}
			case <-done:
				return
			}
		}
	}()
	return ch, func() {
		signal.Stop(sig)
		close(done)
	}
}

func (t *osTerminal) Name() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(t.in.Fd())))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(p, "/dev/")
}

// signalNumber returns the number of a signal such as "SIGTERM", or 0 when unknown.
func signalNumber(name string) int {
	return int(unix.SignalNum(name))
}
