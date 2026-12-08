package session

import (
	"strconv"
	"syscall"
)

// signalName returns a signal's name; Windows programs never end by a signal.
func signalName(sig syscall.Signal) string { return "SIG" + strconv.Itoa(int(sig)) }
