//go:build unix

package persist

import (
	"fmt"
	"os"
	"syscall"
)

// makeDir creates dir with mode 0700 and checks that it belongs to this user and is closed to others.
func makeDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s belongs to uid %d, not to this user", dir, st.Uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// makePrivate makes a file readable and writable only by its owner: it holds everything the session showed.
func makePrivate(f *os.File, _ string) error { return f.Chmod(0o600) }
