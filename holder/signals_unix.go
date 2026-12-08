//go:build linux || darwin

package holder

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nmeilick/wisp/holder/internal/execsig"
)

// signals is the holder's signal handling.
type signals struct {
	ch   chan os.Signal
	list []os.Signal
	term chan struct{}
}

// handleSignals takes over the signals a holder might have inherited as ignored (a manager started under nohup, or
// one that ignores SIGPIPE). Go resets the signals it handles to their defaults in every child it starts, so
// handling them here keeps the manager's dispositions from leaking into programs. A holder runs detached, so
// hang-ups and interrupts mean nothing to it; SIGTERM stops the program (see terminate).
func handleSignals() *signals {
	s := &signals{ch: make(chan os.Signal, 8), term: make(chan struct{}), list: []os.Signal{syscall.SIGHUP,
		syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGPIPE, syscall.SIGUSR1, syscall.SIGUSR2,
		syscall.SIGALRM, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU, syscall.SIGWINCH, syscall.SIGURG}}
	signal.Notify(s.ch, s.list...)
	early := execsig.Take()
	go func() {
		closed := false
		if early {
			closed = true
			close(s.term)
		}
		for sig := range s.ch {
			if sig == syscall.SIGTERM && !closed {
				closed = true
				close(s.term)
			}
		}
	}()
	return s
}

// terminate returns a channel that is closed on SIGTERM.
func (s *signals) terminate() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.term
}

// holdForExec ignores the signals that would kill the holder between execve and the new image's handleSignals:
// an ignored disposition survives execve. Go keeps an inherited SIG_IGN for SIGHUP and SIGINT until the new image
// handles them; for SIGTERM it installs its own handler while the runtime starts, which package execsig takes over
// right after and hands to handleSignals.
func (s *signals) holdForExec() {
	if s != nil {
		signal.Ignore(syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	}
}

// rearm undoes holdForExec after an exec that failed.
func (s *signals) rearm() {
	if s != nil {
		signal.Notify(s.ch, s.list...)
	}
}

// detachStdout points file descriptor 1 at the null device.
func detachStdout() {
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	unix.Dup2(int(f.Fd()), 1)
	f.Close()
}
