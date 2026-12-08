//go:build linux || darwin

// Package execsig catches the termination signals of a holder image that a self-upgrade started, from the moment
// its Go code first runs until the holder handles signals itself.
//
// A holder ignores SIGTERM, SIGHUP, and SIGINT across execve, and an ignored disposition survives the exec. The Go
// runtime keeps an inherited SIG_IGN for SIGHUP and SIGINT, but installs its own handler for SIGTERM while it
// starts, and that handler ends a process that has not asked for the signal. Package initialization of a large
// binary can take tens of milliseconds, so this package asks for the signals in its init, which runs early because
// it imports almost nothing. It does so only in a process started as a resumed holder; any other process is left
// alone. This is the one init with an effect in wisp, because no later point exists.
package execsig

import (
	"os"
	"os/signal"
	"syscall"
)

// Arg and Resume are the arguments that start a resumed holder: os.Args[1] and os.Args[2].
const (
	Arg    = "__wisp-holder"
	Resume = "resume"
)

// caught receives SIGHUP and SIGINT that arrive before Take, and term SIGTERM: a channel of its own, so a burst of
// the others can never crowd a SIGTERM out.
var caught, term chan os.Signal

func init() {
	if len(os.Args) >= 3 && os.Args[1] == Arg && os.Args[2] == Resume {
		caught, term = make(chan os.Signal, 8), make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		signal.Notify(caught, syscall.SIGHUP, syscall.SIGINT)
	}
}

// Take stops catching and reports whether a SIGTERM arrived. Call it after installing the holder's own handling,
// so no signal falls between.
func Take() bool {
	if caught == nil {
		return false
	}
	signal.Stop(term)
	signal.Stop(caught)
	select {
	case <-term:
		return true
	default:
		return false
	}
}
