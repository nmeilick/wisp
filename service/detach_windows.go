package service

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

const detachFlags = windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP

// startDetached starts the command without a console and outside this process's job where the job allows it, so the
// manager survives the job's end (an SSH session, a terminal); a job that forbids breakaway gets a manager inside it.
func startDetached(mk func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := mk()
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachFlags | windows.CREATE_BREAKAWAY_FROM_JOB, HideWindow: true}
	err := cmd.Start()
	if err == nil {
		return cmd, nil
	}
	retry := mk()
	retry.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachFlags, HideWindow: true}
	if err2 := retry.Start(); err2 == nil {
		return retry, nil
	}
	return nil, err
}
