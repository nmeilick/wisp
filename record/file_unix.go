//go:build unix

package record

import (
	"os"
	"syscall"
)

// makePrivate makes a recording readable only by its owner: recordings capture everything typed into a session.
func makePrivate(f *os.File, _ string) error {
	return f.Chmod(0o600)
}

// openNoBlock opens without blocking, so a FIFO cannot stall the opener; it changes nothing for regular files.
const openNoBlock = syscall.O_NONBLOCK

// ownedByUser reports whether this process's user owns the file.
func ownedByUser(_ *os.File, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
