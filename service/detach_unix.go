//go:build unix

package service

import (
	"os/exec"
	"syscall"
)

// startDetached starts the command in its own session, away from this process's terminal.
func startDetached(mk func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := mk()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, cmd.Start()
}
