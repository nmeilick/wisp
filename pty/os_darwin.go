package pty

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const ioctlGetTermios = unix.TIOCGETA

// holdSlave is true: macOS discards a master's unread output when the last slave descriptor closes.
const holdSlave = true

// ioctlPending counts the master's unread output. On a macOS master FIONREAD counts the slave's unread input instead.
const ioctlPending = unix.TIOCOUTQ

// reopenSlave opens the slave of master again, or returns -1.
func reopenSlave(master int) int {
	name, err := slaveName(master)
	if err != nil {
		return -1
	}
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1
	}
	return fd
}

// openPTY opens a new PTY master (non-blocking, close-on-exec) and returns the slave's path.
func openPTY() (int, string, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return -1, "", err
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("grant: %w", err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("unlock: %w", err)
	}
	name, err := slaveName(fd)
	if err != nil {
		unix.Close(fd)
		return -1, "", err
	}
	return fd, name, nil
}

// slaveName asks for the slave's path with a raw TIOCPTYGNAME call: x/sys/unix has no wrapper that passes a buffer.
func slaveName(master int) (string, error) {
	var buf [128]byte
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(master), uintptr(unix.TIOCPTYGNAME),
		uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return "", fmt.Errorf("slave name: %w", e)
	}
	if i := bytes.IndexByte(buf[:], 0); i >= 0 {
		return string(buf[:i]), nil
	}
	return "", errors.New("slave name: not terminated")
}

// withSlave runs f on a short-lived descriptor of the slave. macOS refuses window-size calls on the master.
func withSlave(master int, f func(fd int) error) error {
	name, err := slaveName(master)
	if err != nil {
		return err
	}
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open slave: %w", err)
	}
	defer unix.Close(fd)
	return f(fd)
}

func setWinsize(master int, ws *unix.Winsize) error {
	if err := unix.IoctlSetWinsize(master, unix.TIOCSWINSZ, ws); err == nil {
		return nil
	}
	return withSlave(master, func(fd int) error { return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, ws) })
}

func getWinsize(master int) (*unix.Winsize, error) {
	if ws, err := unix.IoctlGetWinsize(master, unix.TIOCGWINSZ); err == nil {
		return ws, nil
	}
	var ws *unix.Winsize
	err := withSlave(master, func(fd int) error {
		var err error
		ws, err = unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
		return err
	})
	return ws, err
}

func sysProcAttr(*int) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
}

// wakePipe returns a non-blocking, close-on-exec pipe. macOS has no pipe2, so close-on-exec is set under the fork
// lock, which keeps a concurrent fork from inheriting the pipe in between.
func wakePipe() ([2]int, error) {
	var p [2]int
	syscall.ForkLock.RLock()
	err := unix.Pipe(p[:])
	if err == nil {
		unix.CloseOnExec(p[0])
		unix.CloseOnExec(p[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return [2]int{-1, -1}, fmt.Errorf("pty: pipe: %w", err)
	}
	for _, fd := range p {
		if err := unix.SetNonblock(fd, true); err != nil {
			closePipe(p)
			return [2]int{-1, -1}, fmt.Errorf("pty: pipe: %w", err)
		}
	}
	return p, nil
}

func openPidfd(int) int { return -1 }

// checkChild reports an error unless pid is a child of this process.
func checkChild(pid int) error {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return err
	}
	if int(kp.Proc.P_pid) != pid {
		return unix.ESRCH
	}
	if int(kp.Eproc.Ppid) != os.Getpid() {
		return unix.ECHILD
	}
	return nil
}

// exitWatcher waits for a child to end without collecting it, through kqueue's EVFILT_PROC.
type exitWatcher struct{ pid int }

func newExitWatcher(pid, _ int) exitWatcher { return exitWatcher{pid: pid} }

func (w exitWatcher) wait() error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)
	unix.CloseOnExec(kq)
	var change [1]unix.Kevent_t
	unix.SetKevent(&change[0], w.pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(kq, change[:], events[:], nil)
		switch {
		case err == unix.EINTR:
			continue
		case err == unix.ESRCH:
			return nil // already ended
		case err != nil:
			return err
		case n > 0 && events[0].Flags&unix.EV_ERROR != 0:
			if unix.Errno(events[0].Data) == unix.ESRCH {
				return nil
			}
			return unix.Errno(events[0].Data)
		case n > 0:
			return nil
		}
	}
}

func (exitWatcher) close() {}

func kinfoToProc(kp *unix.KinfoProc) ProcInfo {
	name := kp.Proc.P_comm[:]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	return ProcInfo{
		Pid:  int(kp.Proc.P_pid),
		PPid: int(kp.Eproc.Ppid),
		Pgid: int(kp.Eproc.Pgid),
		Name: string(name),
	}
}

func allProcs() ([]ProcInfo, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]ProcInfo, 0, len(kps))
	for i := range kps {
		out = append(out, kinfoToProc(&kps[i]))
	}
	return out, nil
}

// groupName returns the name of process group pgid's leader, or of another member when the leader has exited.
func groupName(pgid int) (int, string, bool) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil || len(kps) == 0 {
		return 0, "", false
	}
	pick := kinfoToProc(&kps[0])
	for i := range kps {
		if int(kps[i].Proc.P_pid) == pgid {
			pick = kinfoToProc(&kps[i])
		}
	}
	return pick.Pid, pick.Name, true
}

// groupInSession reports whether process group pgid has a member in session sid. The leader may have exited while
// the rest of the group (say, the end of a pipeline) still runs.
func groupInSession(pgid, sid int) bool {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false
	}
	for i := range kps {
		if s, err := unix.Getsid(int(kps[i].Proc.P_pid)); err == nil && s == sid {
			return true
		}
	}
	return false
}

// sessionMembers lists the processes in session sid.
func sessionMembers(sid int) ([]int, error) {
	procs, err := allProcs()
	if err != nil {
		return nil, err
	}
	var out []int
	for _, pi := range procs {
		if s, err := unix.Getsid(pi.Pid); err == nil && s == sid {
			out = append(out, pi.Pid)
		}
	}
	return out, nil
}

// killSessionMember sends SIGKILL to pid if it is still in session sid. macOS has no pidfd, so pid could in principle
// be reused between the check and the signal.
func killSessionMember(pid, sid int) {
	if s, err := unix.Getsid(pid); err == nil && s == sid {
		unix.Kill(pid, unix.SIGKILL)
	}
}

// Descendants lists the descendants of process pid, children first.
func Descendants(pid int) ([]ProcInfo, error) {
	procs, err := allProcs()
	if err != nil {
		return nil, fmt.Errorf("pty: list processes: %w", err)
	}
	out := descendantsOf(pid, procs)
	for i := range out {
		if s, err := unix.Getsid(out[i].Pid); err == nil {
			out[i].Sid = s
		}
	}
	return out, nil
}

// Harden sets the current process's soft core-file limit to 0. macOS has no equivalent of Linux's PR_SET_DUMPABLE
// that pure Go can reach, so other processes of the same user may still attach a debugger. Programs started later
// inherit the soft limit but may raise it again.
func Harden() error { return limitCore() }
