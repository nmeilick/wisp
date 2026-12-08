package holder_test

import "golang.org/x/sys/unix"

func noEcho() {
	if t, err := unix.IoctlGetTermios(0, unix.TIOCGETA); err == nil {
		t.Lflag &^= unix.ECHO
		unix.IoctlSetTermios(0, unix.TIOCSETA, t)
	}
}
