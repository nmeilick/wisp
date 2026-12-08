//go:build unix

package session_test

import (
	"os"

	"golang.org/x/sys/unix"
)

// setEcho turns the helper's terminal echo on or off.
func setEcho(on bool) {
	fd := int(os.Stdin.Fd())
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return
	}
	if on {
		t.Lflag |= unix.ECHO
	} else {
		t.Lflag &^= unix.ECHO
	}
	_ = unix.IoctlSetTermios(fd, ioctlSetTermios, t)
}

// setCanonical turns the helper's line-at-a-time input on or off; off, a read returns each byte as it arrives.
func setCanonical(on bool) {
	fd := int(os.Stdin.Fd())
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return
	}
	if on {
		t.Lflag |= unix.ICANON
	} else {
		t.Lflag &^= unix.ICANON
		t.Cc[unix.VMIN], t.Cc[unix.VTIME] = 1, 0
	}
	_ = unix.IoctlSetTermios(fd, ioctlSetTermios, t)
}
