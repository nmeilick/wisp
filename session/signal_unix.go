//go:build unix

package session

import (
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// signalName returns a signal's name, such as "SIGTERM".
func signalName(sig syscall.Signal) string {
	if n := unix.SignalName(sig); n != "" {
		return n
	}
	return "SIG" + strconv.Itoa(int(sig))
}
