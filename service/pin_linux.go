package service

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// pinBinary pins the binary at path, or this program's own when path is empty. On Linux the pin is an open
// descriptor run through /proc/self/fd: a child resolves that path before its exec closes the descriptor. The
// descriptor sits at 3 or above, since a child gets its standard streams on 0 to 2 before the exec.
func pinBinary(path, _ string) (*pinnedExe, error) {
	if path == "" {
		path = "/proc/self/exe"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	return &pinnedExe{path: fmt.Sprintf("/proc/self/fd/%d", fd), release: func() { unix.Close(fd) }}, nil
}
