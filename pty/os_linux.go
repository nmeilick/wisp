package pty

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const ioctlGetTermios = unix.TCGETS

// holdSlave is false: Linux keeps a master's unread output after the last slave descriptor closes.
const holdSlave = false

// ioctlPending counts the master's unread output.
const ioctlPending = unix.TIOCINQ

func reopenSlave(int) int { return -1 }

// openPTY opens a new PTY master (non-blocking, close-on-exec) and returns the slave's path.
func openPTY() (int, string, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return -1, "", err
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("unlock: %w", err)
	}
	n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
	if err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("slave number: %w", err)
	}
	return fd, "/dev/pts/" + strconv.FormatUint(uint64(n), 10), nil
}

func setWinsize(master int, ws *unix.Winsize) error {
	return unix.IoctlSetWinsize(master, unix.TIOCSWINSZ, ws)
}

func getWinsize(master int) (*unix.Winsize, error) {
	return unix.IoctlGetWinsize(master, unix.TIOCGWINSZ)
}

func sysProcAttr(pidfd *int) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0, PidFD: pidfd}
}

// wakePipe returns a non-blocking, close-on-exec pipe.
func wakePipe() ([2]int, error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return [2]int{-1, -1}, fmt.Errorf("pty: pipe: %w", err)
	}
	return p, nil
}

func openPidfd(pid int) int {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1
	}
	return fd
}

// checkChild reports an error unless pid is a child of this process that has not been collected.
func checkChild(pid int) error {
	var info unix.Siginfo
	return unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
}

// exitWatcher waits for a child to end without collecting it. With a pidfd it waits in Go's network poller, which
// holds no thread; without one it blocks a thread in waitid.
type exitWatcher struct {
	pid  int
	file *os.File
}

func newExitWatcher(pid, pidfd int) exitWatcher {
	w := exitWatcher{pid: pid}
	if pidfd >= 0 {
		if err := unix.SetNonblock(pidfd, true); err == nil {
			w.file = os.NewFile(uintptr(pidfd), "pidfd")
		} else {
			unix.Close(pidfd)
		}
	}
	return w
}

func (w exitWatcher) wait() error {
	if w.file != nil {
		rc, err := w.file.SyscallConn()
		if err == nil {
			err = rc.Read(func(fd uintptr) bool {
				fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
				n, _ := unix.Poll(fds, 0)
				return n > 0
			})
		}
		if err == nil {
			return nil
		}
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, w.pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

func (w exitWatcher) close() {
	if w.file != nil {
		w.file.Close()
	}
}

// procStat holds the fields of /proc/<pid>/stat that this package uses.
func procStat(pid int) (ProcInfo, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ProcInfo{}, err
	}
	return parseStat(pid, b)
}

// parseStat parses "pid (comm) state ppid pgrp session ...". The command name may contain spaces and parentheses, so
// the fields after it are found from the last ')'.
func parseStat(pid int, b []byte) (ProcInfo, error) {
	open := bytes.IndexByte(b, '(')
	end := bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return ProcInfo{}, errors.New("malformed stat")
	}
	f := bytes.Fields(b[end+1:])
	if len(f) < 4 {
		return ProcInfo{}, errors.New("malformed stat")
	}
	pi := ProcInfo{Pid: pid, Name: string(b[open+1 : end])}
	var errs [3]error
	pi.PPid, errs[0] = strconv.Atoi(string(f[1]))
	pi.Pgid, errs[1] = strconv.Atoi(string(f[2]))
	pi.Sid, errs[2] = strconv.Atoi(string(f[3]))
	if err := errors.Join(errs[:]...); err != nil {
		return ProcInfo{}, fmt.Errorf("malformed stat: %w", err)
	}
	return pi, nil
}

// allProcs lists every process visible in /proc.
func allProcs() ([]ProcInfo, error) {
	d, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	out := make([]ProcInfo, 0, len(names))
	for _, n := range names {
		pid, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		if pi, err := procStat(pid); err == nil {
			out = append(out, pi)
		}
	}
	return out, nil
}

// groupName returns the name of process group pgid's leader, or of another member when the leader has exited.
func groupName(pgid int) (int, string, bool) {
	if pi, err := procStat(pgid); err == nil && pi.Pgid == pgid {
		return pi.Pid, pi.Name, true
	}
	procs, err := allProcs()
	if err != nil {
		return 0, "", false
	}
	for _, pi := range procs {
		if pi.Pgid == pgid {
			return pi.Pid, pi.Name, true
		}
	}
	return 0, "", false
}

// groupInSession reports whether process group pgid has a member in session sid. The leader may have exited while
// the rest of the group (say, the end of a pipeline) still runs.
func groupInSession(pgid, sid int) bool {
	if s, err := unix.Getsid(pgid); err == nil {
		return s == sid
	}
	procs, err := allProcs()
	if err != nil {
		return false
	}
	for _, pi := range procs {
		if pi.Pgid == pgid && pi.Sid == sid {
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
		if pi.Sid == sid {
			out = append(out, pi.Pid)
		}
	}
	return out, nil
}

// killSessionMember sends SIGKILL to pid if it is still in session sid. Through a pidfd, the check and the signal
// reach the same process even if pid is reused in between.
func killSessionMember(pid, sid int) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		if s, err := unix.Getsid(pid); err == nil && s == sid {
			unix.Kill(pid, unix.SIGKILL)
		}
		return
	}
	defer unix.Close(fd)
	if s, err := unix.Getsid(pid); err == nil && s == sid {
		unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
	}
}

// Descendants lists the descendants of process pid, children first.
func Descendants(pid int) ([]ProcInfo, error) {
	procs, err := allProcs()
	if err != nil {
		return nil, fmt.Errorf("pty: list processes: %w", err)
	}
	return descendantsOf(pid, procs), nil
}

// Harden makes the current process non-dumpable, which also keeps other processes of the same user from attaching
// to it with ptrace or reading its memory, and sets its soft core-file limit to 0. Programs started later inherit the
// soft limit but may raise it again.
func Harden() error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("pty: PR_SET_DUMPABLE: %w", err)
	}
	return limitCore()
}
