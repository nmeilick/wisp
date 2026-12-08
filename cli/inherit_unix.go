//go:build !windows

package cli

import "syscall"

// keepFromChildren marks an inherited descriptor close-on-exec, so the programs this process starts (holders and
// their sessions' programs) do not inherit it too.
func keepFromChildren(fd int) { syscall.CloseOnExec(fd) }
