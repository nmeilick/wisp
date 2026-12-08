//go:build linux || darwin

package pty

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// limitCore sets the soft core-file limit to 0 and leaves the hard limit alone.
func limitCore() error {
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &rl); err != nil {
		return fmt.Errorf("pty: RLIMIT_CORE: %w", err)
	}
	rl.Cur = 0
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &rl); err != nil {
		return fmt.Errorf("pty: RLIMIT_CORE: %w", err)
	}
	return nil
}
