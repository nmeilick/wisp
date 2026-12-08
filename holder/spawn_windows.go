package holder

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nmeilick/wisp/pty"
)

// spawnAttr starts the holder outside the caller's job, without a console, in its own process group, so it
// survives the end of the caller and of the caller's job (an SSH session, a service). The program's own job, with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, ends the program tree when the holder ends.
func spawnAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB | windows.DETACHED_PROCESS |
		windows.CREATE_NEW_PROCESS_GROUP}
}

// spawnCheck refuses early when the caller's job forbids breakaway, because the holder would die with the job.
func spawnCheck() error {
	js, err := pty.CurrentJob()
	if err != nil {
		return nil
	}
	if js.InJob && !js.BreakawayAllowed && !js.SilentBreakaway {
		return fmt.Errorf("holder: %w", pty.ErrBreakawayDenied)
	}
	return nil
}

func spawnError(err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("holder: %w: %v", pty.ErrBreakawayDenied, err)
	}
	return err
}

// bindLifetime puts the holder into a job of its own with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, whose only handle it
// never closes, so the processes it starts later end with it however it ends. This covers its pseudo console's host
// (conhost.exe), which CreatePseudoConsole starts as the holder's child: killed with TerminateProcess, the holder
// would otherwise leave it running, and the host keeps its working directory in use. The job allows breakaway, so a
// program started with pty's Breakaway still leaves it (its own job still ends it with the holder).
func bindLifetime() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("holder: job: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("holder: job limits: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("holder: join job: %w", err)
	}
	return nil
}
