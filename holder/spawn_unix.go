//go:build linux || darwin

package holder

import "syscall"

// spawnAttr starts the holder in a new session, so it has no controlling terminal and leaves the caller's process
// group: signals to the caller's group or terminal do not reach it, and a launchd job with AbandonProcessGroup
// leaves it running.
func spawnAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

func spawnCheck() error { return nil }

// bindLifetime does nothing: Unix has no console host, and the program's terminal hangs up when the holder ends.
func bindLifetime() error { return nil }

func spawnError(err error) error { return err }
