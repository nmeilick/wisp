//go:build !linux && !darwin && !windows

package testproc

// list is not implemented on this platform, so nothing is ever found.
func list() []Proc { return nil }
