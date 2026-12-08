package holder

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// stateFile puts upgrade state into a memfd, which lives in memory only.
func stateFile(state []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("wisp-holder-state", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "state")
	if _, err := f.Write(state); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// keepSelf opens an O_PATH descriptor of the running binary, which stays valid when the file on disk is replaced
// or deleted, so the holder can exec back to it.
func keepSelf() (*os.File, string, error) {
	fd, err := unix.Open("/proc/self/exe", unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}
	return os.NewFile(uintptr(fd), "exe"), "", nil
}

func dropSelf(string) {}

// exePathOf returns the path that execs the previous binary.
func exePathOf(ho *handoff) string { return fmt.Sprintf("/proc/self/fd/%d", ho.ExeFD) }
