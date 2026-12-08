//go:build !windows

package main

import "time"

// reapOrphanConsoles does nothing outside Windows, where no console host outlives a terminal.
func reapOrphanConsoles(_, _ time.Time) []string { return nil }
