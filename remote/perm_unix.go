//go:build unix

package remote

import (
	"fmt"
	"os"
)

// checkPrivate refuses a token file that other users may read or write, as ssh refuses such keys.
func checkPrivate(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("remote: reading the token: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("remote: the token file %s is accessible to other users (mode %v); chmod 600 it", path,
			fi.Mode().Perm())
	}
	return nil
}
