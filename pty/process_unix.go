//go:build linux || darwin

package pty

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// exitRetryInterval is how often the exit of a program is checked when the system's exit notification fails.
const exitRetryInterval = 100 * time.Millisecond

// maxWriteBackoff bounds the wait between attempts to write to a master that claims room it does not have.
const maxWriteBackoff = 50 * time.Millisecond

// Process is a program running on a PTY whose master this process holds.
//
// Read and Write may run concurrently with each other and with every other method. Reads are serialized among
// themselves, and so are writes, so that one write's bytes never interleave with another's.
type Process struct {
	master int
	pid    int
	exit   exitWatcher

	rmu   sync.Mutex // one Read at a time, so one wake byte reaches the only poller
	wmu   sync.Mutex // one write at a time; the guard check and the write happen under it
	rwake [2]int     // wakes a Read blocked in poll
	wwake [2]int     // wakes a write blocked in poll

	mu      sync.Mutex
	cond    *sync.Cond
	paused  bool
	parked  bool        // a Read waits for Resume
	pausedA atomic.Bool // mirrors paused for the write loop's cheap check between chunks
	closed  bool
	reading bool
	writing bool
	eof     bool
	hold    int // macOS: a slave descriptor kept until the output is read; see releaseHoldLocked
	reaped  bool
	stopped bool
	status  ExitStatus
	waitErr error
	done    chan struct{}
}

// Start starts spec's program on a new PTY. ctx bounds only the start; the program's lifetime is independent of it.
//
// The program inherits the signals the calling process ignores. A Go process keeps SIGHUP and SIGINT ignored when it
// started with them ignored (nohup, a script's background job) unless signal.Notify handles them while Start runs,
// and it passes on what signal.Ignore ignores; then Stop's hang-up or a typed Ctrl-C does not reach the program.
// Start does not change the caller's signals; wisp's holder handles these signals for its programs.
func Start(ctx context.Context, spec Spec) (*Process, error) {
	if err := validateArgv(spec.Argv); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env := spec.Env
	if env == nil {
		env = os.Environ()
	}
	path, err := lookPath(spec.Argv[0], env)
	if err != nil {
		return nil, err
	}
	master, slaveName, err := openPTY()
	if err != nil {
		return nil, fmt.Errorf("pty: open: %w", err)
	}
	slave, err := openSlave(slaveName)
	if err != nil {
		unix.Close(master)
		return nil, err
	}
	size := spec.Size.orDefault()
	if err := unix.IoctlSetWinsize(slave, unix.TIOCSWINSZ, &unix.Winsize{Col: size.Cols, Row: size.Rows}); err != nil {
		unix.Close(slave)
		unix.Close(master)
		return nil, fmt.Errorf("pty: set size: %w", err)
	}
	pidfd := -1
	attr := &syscall.ProcAttr{
		Dir:   spec.Dir,
		Env:   env,
		Files: []uintptr{uintptr(slave), uintptr(slave), uintptr(slave)},
		Sys:   sysProcAttr(&pidfd),
	}
	pid, err := syscall.ForkExec(path, spec.Argv, attr)
	if err != nil {
		unix.Close(slave)
		unix.Close(master)
		return nil, fmt.Errorf("pty: start %s: %w", spec.Argv[0], err)
	}
	if !holdSlave {
		unix.Close(slave)
		slave = -1
	}
	p, err := newProcess(master, pid, pidfd, slave, nil)
	if err != nil {
		closeFD(slave)
		unix.Kill(pid, unix.SIGKILL)
		var ws unix.WaitStatus
		unix.Wait4(pid, &ws, 0, nil)
		unix.Close(master)
		return nil, err
	}
	return p, nil
}

// openSlave opens the PTY slave without making it this process's controlling terminal and restricts it to its owner.
func openSlave(name string) (int, error) {
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("pty: open slave: %w", err)
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("pty: chmod slave: %w", err)
	}
	return fd, nil
}

// newProcess wraps an open master and a child. hold is a slave descriptor to keep until the output is read, or -1.
// With exited set, the child has already been collected.
func newProcess(master, pid, pidfd, hold int, exited *ExitStatus) (*Process, error) {
	p := &Process{master: master, pid: pid, hold: hold, done: make(chan struct{})}
	p.cond = sync.NewCond(&p.mu)
	var err error
	if p.rwake, err = wakePipe(); err != nil {
		closeFD(pidfd)
		return nil, err
	}
	if p.wwake, err = wakePipe(); err != nil {
		closePipe(p.rwake)
		closeFD(pidfd)
		return nil, err
	}
	if exited != nil {
		closeFD(pidfd)
		p.reaped = true
		p.status = *exited
		p.releaseHoldLocked()
		close(p.done)
		return p, nil
	}
	p.exit = newExitWatcher(pid, pidfd)
	go p.reap()
	return p, nil
}

// lookPath resolves name like execvp, using the PATH found in env. Relative PATH entries are skipped.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	pathEnv := "/usr/local/bin:/usr/bin:/bin"
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			pathEnv = v
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("pty: %q: executable file not found in PATH", name)
}

// releaseHoldLocked closes the held slave descriptor once the program has been collected and the master has no
// unread output. macOS discards a master's unread output when the last slave descriptor closes, so without the hold a
// program's last output could vanish before Read got to it.
func (p *Process) releaseHoldLocked() {
	if p.hold < 0 || !p.reaped || p.closed {
		return
	}
	if n, err := unix.IoctlGetInt(p.master, ioctlPending); err == nil && n > 0 {
		return
	}
	unix.Close(p.hold)
	p.hold = -1
}

// Pid returns the program's process id, which is also its process group and session id.
func (p *Process) Pid() int { return p.pid }

// Done returns a channel that is closed once the program has ended and its status was collected.
func (p *Process) Done() <-chan struct{} { return p.done }

// Wait blocks until the program has ended and returns its status.
func (p *Process) Wait() (ExitStatus, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, p.waitErr
}

// reap collects the child's status once it has ended. It never collects while the Process is paused, so a successor
// image after execve still finds the child.
func (p *Process) reap() {
	var ws unix.WaitStatus
	var err, waitErr error
	for {
		waitErr = p.exit.wait()
		p.mu.Lock()
		for p.paused && !p.closed {
			p.cond.Wait()
		}
		var pid int
		for {
			pid, err = unix.Wait4(p.pid, &ws, unix.WNOHANG, nil)
			if err != unix.EINTR {
				break
			}
		}
		if err != nil || pid != 0 {
			break
		}
		// The exit notification failed without the program having ended; never block holding the lock.
		p.mu.Unlock()
		time.Sleep(exitRetryInterval)
	}
	defer p.mu.Unlock()
	p.reaped = true
	p.exit.close()
	p.releaseHoldLocked()
	switch {
	case err != nil && waitErr != nil:
		p.waitErr = fmt.Errorf("pty: wait: %w (exit notification: %v)", err, waitErr)
	case err != nil:
		p.waitErr = fmt.Errorf("pty: wait: %w", err)
	default:
		p.status = statusFromWait(ws, p.stopped)
	}
	close(p.done)
	p.cond.Broadcast()
}

func statusFromWait(ws unix.WaitStatus, stopped bool) ExitStatus {
	s := ExitStatus{Code: ws.ExitStatus(), Stopped: stopped}
	if ws.Signaled() {
		s.Code = -1
		s.Signal = ws.Signal()
		s.CoreDumped = ws.CoreDump()
	}
	return s
}

// Read reads output from the PTY master. It returns io.EOF once no process holds the slave any more, and ErrClosed
// after Close. While the Process is paused, Read blocks without touching the master.
func (p *Process) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	p.rmu.Lock()
	defer p.rmu.Unlock()
	for {
		p.mu.Lock()
		for p.paused && !p.closed {
			p.parked = true
			p.cond.Wait()
		}
		p.parked = false
		if p.closed {
			p.mu.Unlock()
			return 0, ErrClosed
		}
		if p.eof {
			p.mu.Unlock()
			return 0, io.EOF
		}
		p.reading = true
		p.mu.Unlock()

		n, err, woke := p.pollRead(b)

		p.mu.Lock()
		p.reading = false
		if err == io.EOF {
			p.eof = true
		}
		if n > 0 {
			p.releaseHoldLocked()
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		if !woke {
			return n, err
		}
	}
}

// pollRead waits for output or a wake byte. woke reports that it returned because of the wake pipe.
func (p *Process) pollRead(b []byte) (n int, err error, woke bool) {
	fds := []unix.PollFd{
		{Fd: int32(p.master), Events: unix.POLLIN},
		{Fd: int32(p.rwake[0]), Events: unix.POLLIN},
	}
	for {
		if _, err := unix.Poll(fds, -1); err != nil {
			if err == unix.EINTR {
				continue
			}
			return 0, fmt.Errorf("pty: poll: %w", err), false
		}
		if fds[1].Revents != 0 {
			drain(p.rwake[0])
			return 0, nil, true
		}
		rev := fds[0].Revents
		if rev&unix.POLLNVAL != 0 {
			return 0, ErrClosed, false
		}
		if rev&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) == 0 {
			continue
		}
		n, err := unix.Read(p.master, b)
		switch {
		case n > 0:
			return n, nil, false
		case err == unix.EINTR:
		case err == unix.EAGAIN:
			// macOS reports a closed slave as POLLHUP while read says EAGAIN.
			if rev&(unix.POLLHUP|unix.POLLERR) != 0 {
				return 0, io.EOF, false
			}
		case err == nil || err == unix.EIO:
			return 0, io.EOF, false
		default:
			return 0, fmt.Errorf("pty: read: %w", err), false
		}
	}
}

// Write writes input to the PTY master. It blocks while the program does not read its input, and while the Process
// is paused.
func (p *Process) Write(b []byte) (int, error) {
	return p.WriteGuarded(context.Background(), b, Guard{})
}

// WriteGuarded writes b to the PTY master if g holds right before the first byte is written, with no other write of
// this Process in between. When g fails it writes nothing and returns a *GuardError. Cancelling ctx stops a write
// that is blocked because the program does not read or because the Process is paused; the bytes written so far are
// reported.
func (p *Process) WriteGuarded(ctx context.Context, b []byte, g Guard) (int, error) {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		if p.writing {
			wake(p.wwake[1])
		}
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	if err := p.beginWrite(ctx); err != nil {
		return 0, err
	}
	written := 0
	var backoff time.Duration
	pollReady := false
	for written < len(b) {
		if p.pausedA.Load() {
			p.endWrite()
			if err := p.beginWrite(ctx); err != nil {
				return written, err
			}
		}
		if err := ctx.Err(); err != nil {
			p.endWrite()
			return written, err
		}
		if written == 0 && g.active() {
			s, err := p.sample(false)
			if err == nil {
				err = g.check(s)
			}
			if err != nil {
				p.endWrite()
				return 0, err
			}
		}
		n, err := unix.Write(p.master, b[written:])
		if n > 0 {
			written += n
			backoff, pollReady = 0, false
		}
		switch err {
		case nil, unix.EINTR:
			continue
		case unix.EAGAIN:
		default:
			p.endWrite()
			if err == unix.EIO {
				return written, fmt.Errorf("pty: write: %w", ErrExited)
			}
			return written, fmt.Errorf("pty: write: %w", err)
		}
		// Linux reports a master as writable while its slave's reader has stopped and every write fails, which
		// would make this loop spin. After such a false report, wait with a growing timeout instead.
		if pollReady || backoff > 0 {
			backoff = min(max(2*backoff, time.Millisecond), maxWriteBackoff)
		}
		fds := []unix.PollFd{
			{Fd: int32(p.master), Events: unix.POLLOUT},
			{Fd: int32(p.wwake[0]), Events: unix.POLLIN},
		}
		timeout := -1
		if backoff > 0 {
			fds[0].Fd = -1
			timeout = int(backoff.Milliseconds())
		}
		if _, err := unix.Poll(fds, timeout); err != nil && err != unix.EINTR {
			p.endWrite()
			return written, fmt.Errorf("pty: poll: %w", err)
		}
		pollReady = fds[0].Revents != 0
		if fds[1].Revents != 0 {
			drain(p.wwake[0])
			p.endWrite()
			if err := p.beginWrite(ctx); err != nil {
				return written, err
			}
		}
	}
	p.endWrite()
	return written, nil
}

// beginWrite waits until the Process is not paused and marks a write in flight.
func (p *Process) beginWrite(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.paused && !p.closed && ctx.Err() == nil {
		p.cond.Wait()
	}
	if p.closed {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.writing = true
	return nil
}

func (p *Process) endWrite() {
	p.mu.Lock()
	p.writing = false
	p.cond.Broadcast()
	p.mu.Unlock()
}

// Resize sets the window size; the kernel sends SIGWINCH to the foreground process group.
func (p *Process) Resize(s Size) error {
	s = s.orDefault()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	return setWinsize(p.master, &unix.Winsize{Col: s.Cols, Row: s.Rows})
}

// Size returns the current window size.
func (p *Process) Size() (Size, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Size{}, ErrClosed
	}
	ws, err := getWinsize(p.master)
	if err != nil {
		return Size{}, err
	}
	return Size{Cols: ws.Col, Rows: ws.Row}, nil
}

// Sample reads the foreground process group, its leader's name, and the terminal's echo and canonical modes.
func (p *Process) Sample() (Sample, error) { return p.sample(true) }

func (p *Process) sample(names bool) (Sample, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return Sample{}, ErrClosed
	}
	var s Sample
	t, terr := unix.IoctlGetTermios(p.master, ioctlGetTermios)
	if terr == nil {
		s.Fields |= FieldModes
		s.Echo = t.Lflag&unix.ECHO != 0
		s.Canonical = t.Lflag&unix.ICANON != 0
	}
	pg, gerr := unix.IoctlGetInt(p.master, unix.TIOCGPGRP)
	if gerr == nil && pg > 0 {
		s.Fields |= FieldForeground
		s.Foreground = pg
	}
	p.mu.Unlock()
	if terr != nil && gerr != nil {
		return s, fmt.Errorf("pty: sample: %w", terr)
	}
	if names && s.Fields&FieldForeground != 0 {
		if pid, name, ok := groupName(s.Foreground); ok {
			s.Fields |= FieldName
			s.Leader, s.Name = pid, name
		}
	}
	return s, nil
}

// Signal sends sig to the program itself. It fails with ErrExited once the program's status has been collected, so
// a signal never reaches a process that reused the pid.
func (p *Process) Signal(sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("pty: unsupported signal %v: %w", sig, errors.ErrUnsupported)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reaped {
		return ErrExited
	}
	return unix.Kill(p.pid, s)
}

// SignalGroup sends sig to the program's process group and, if it differs, to the terminal's foreground process
// group (where shells run foreground jobs).
func (p *Process) SignalGroup(sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("pty: unsupported signal %v: %w", sig, errors.ErrUnsupported)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.groupOwnedLocked() {
		return ErrExited
	}
	err := unix.Kill(-p.pid, s)
	if fg := p.foregroundLocked(); fg > 0 && fg != p.pid {
		if ferr := unix.Kill(-fg, s); err != nil && ferr == nil {
			err = nil
		}
	}
	if err == unix.ESRCH {
		return ErrExited
	}
	return err
}

// groupOwnedLocked reports whether the process group and session named by the program's pid are still the
// program's. Until the program is collected its pid cannot be reused. After that the system hands the pid to a new
// process only once its group and session are empty, so a live process with that pid means they are someone else's.
func (p *Process) groupOwnedLocked() bool {
	if !p.reaped {
		return true
	}
	return unix.Kill(p.pid, 0) == unix.ESRCH
}

// foregroundLocked returns the terminal's foreground process group if it has a member in the program's session, so
// that a stale group id that was reused elsewhere is not signalled; otherwise 0.
func (p *Process) foregroundLocked() int {
	if p.closed {
		return 0
	}
	pg, err := unix.IoctlGetInt(p.master, unix.TIOCGPGRP)
	if err != nil || pg <= 0 {
		return 0
	}
	if !groupInSession(pg, p.pid) {
		return 0
	}
	return pg
}

// Descendants lists the program's descendant processes, children first.
func (p *Process) Descendants() ([]ProcInfo, error) { return Descendants(p.pid) }

// Stop ends the program and its session: SIGHUP and SIGCONT to the program's process group and the foreground group,
// then, after grace or once the program has ended, SIGKILL to every process left in its group and session. It returns
// the program's status, or ctx's error if ctx ends first. Processes that started their own session are not reached.
func (p *Process) Stop(ctx context.Context, grace time.Duration) (ExitStatus, error) {
	p.mu.Lock()
	p.stopped = true
	if p.groupOwnedLocked() {
		groups := []int{p.pid}
		if fg := p.foregroundLocked(); fg > 0 && fg != p.pid {
			groups = append(groups, fg)
		}
		for _, g := range groups {
			unix.Kill(-g, unix.SIGHUP)
			unix.Kill(-g, unix.SIGCONT)
		}
	}
	p.mu.Unlock()

	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-p.done:
	case <-t.C:
	case <-ctx.Done():
		return ExitStatus{}, ctx.Err()
	}
	if err := p.Kill(); err != nil && err != ErrExited {
		return ExitStatus{}, err
	}
	select {
	case <-p.done:
		return p.Wait()
	case <-ctx.Done():
		return ExitStatus{}, ctx.Err()
	}
}

// Kill sends SIGKILL to the program, its process group, and every process in its session.
func (p *Process) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if !p.groupOwnedLocked() {
		return ErrExited
	}
	if !p.reaped {
		unix.Kill(p.pid, unix.SIGKILL)
	}
	unix.Kill(-p.pid, unix.SIGKILL)
	members, err := sessionMembers(p.pid)
	for _, m := range members {
		killSessionMember(m, p.pid)
	}
	return err
}

// Pause stops all activity on the PTY master: when it returns, no read or write is in flight and none starts until
// Resume, and the program's exit status is not collected. Blocked Read and Write calls wait and then continue.
// Pause makes it safe to call execve; see Handoff.
func (p *Process) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused || p.closed {
		return
	}
	p.paused = true
	p.pausedA.Store(true)
	if p.reading {
		wake(p.rwake[1])
	}
	if p.writing {
		wake(p.wwake[1])
	}
	for p.reading || p.writing {
		p.cond.Wait()
	}
}

// Parked reports whether a Read waits for Resume: everything earlier Reads returned has reached their caller's
// hands, and nothing more is read until Resume.
func (p *Process) Parked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parked
}

// Resume undoes Pause.
func (p *Process) Resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
	p.pausedA.Store(false)
	p.cond.Broadcast()
}

// Handoff describes the paused Process for a successor image. The caller passes Handoff.Master, and Handoff.Hold when
// set, to Exec in its list of descriptors to keep, and the successor calls Adopt. If the exec fails, the caller calls
// Resume and carries on.
func (p *Process) Handoff() (Handoff, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Handoff{}, ErrClosed
	}
	if !p.paused {
		return Handoff{}, ErrNotPaused
	}
	h := Handoff{Master: p.master, Pid: p.pid}
	if p.hold >= 0 {
		hold := p.hold
		h.Hold = &hold
	}
	if p.reaped {
		st := p.status
		if p.waitErr != nil {
			st = ExitStatus{Code: -1, Stopped: p.stopped}
		}
		h.Exit = &st
	}
	return h, nil
}

// Close closes the PTY master. A program that still holds the slave usually ends: the kernel sends SIGHUP to its
// session. The program's status is still collected and Wait still works.
func (p *Process) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	if p.reading {
		wake(p.rwake[1])
	}
	if p.writing {
		wake(p.wwake[1])
	}
	for p.reading || p.writing {
		p.cond.Wait()
	}
	p.cond.Broadcast()
	closeFD(p.hold)
	p.hold = -1
	err := unix.Close(p.master)
	p.master = -1
	p.mu.Unlock()
	// Read and write calls take the locks before they look at these descriptors, and closed keeps them away now.
	p.rmu.Lock()
	closePipe(p.rwake)
	p.rwake = [2]int{-1, -1}
	p.rmu.Unlock()
	p.wmu.Lock()
	p.mu.Lock()
	closePipe(p.wwake)
	p.wwake = [2]int{-1, -1}
	p.mu.Unlock()
	p.wmu.Unlock()
	return err
}

// Adopt rebuilds a Process in a successor image from a Handoff made before execve. It restores close-on-exec on the
// master and the held slave and checks that the program is still this process's child. A failed Adopt leaves the
// handed-over descriptors open.
func Adopt(h Handoff) (*Process, error) {
	if h.Master < 0 || h.Pid <= 0 {
		return nil, errors.New("pty: adopt: invalid handoff")
	}
	if err := CloseOnExec(h.Master, true); err != nil {
		return nil, fmt.Errorf("pty: adopt: master: %w", err)
	}
	if err := unix.SetNonblock(h.Master, true); err != nil {
		return nil, fmt.Errorf("pty: adopt: master: %w", err)
	}
	if _, err := unix.IoctlGetTermios(h.Master, ioctlGetTermios); err != nil {
		return nil, fmt.Errorf("pty: adopt: master is not a terminal: %w", err)
	}
	pidfd := -1
	if h.Exit == nil {
		if err := checkChild(h.Pid); err != nil {
			return nil, fmt.Errorf("pty: adopt: pid %d: %w", h.Pid, err)
		}
		pidfd = openPidfd(h.Pid)
	}
	hold, reopened := -1, false
	switch {
	case h.Hold != nil:
		if err := CloseOnExec(*h.Hold, true); err != nil {
			closeFD(pidfd)
			return nil, fmt.Errorf("pty: adopt: held slave: %w", err)
		}
		hold = *h.Hold
	case holdSlave && h.Exit == nil:
		hold, reopened = reopenSlave(h.Master), true
	}
	p, err := newProcess(h.Master, h.Pid, pidfd, hold, h.Exit)
	if err != nil && reopened {
		closeFD(hold)
	}
	return p, err
}

// Exec replaces the current process image with path, keeping the descriptors in keep open across the exec. It
// clears close-on-exec under syscall.ForkLock, so no concurrent fork in this process inherits them, and sets it again
// if the exec fails. The successor should call CloseOnExec on every kept descriptor right away (Adopt does so for the
// master). Exec returns only on failure.
func Exec(path string, argv, env []string, keep []int) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	for i, fd := range keep {
		if err := CloseOnExec(fd, false); err != nil {
			for _, back := range keep[:i] {
				CloseOnExec(back, true)
			}
			return fmt.Errorf("pty: exec: fd %d: %w", fd, err)
		}
	}
	err := syscall.Exec(path, argv, env)
	for _, fd := range keep {
		CloseOnExec(fd, true)
	}
	return fmt.Errorf("pty: exec %s: %w", path, err)
}

// CloseOnExec sets or clears the close-on-exec flag of fd.
func CloseOnExec(fd int, on bool) error {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		return err
	}
	if on {
		flags |= unix.FD_CLOEXEC
	} else {
		flags &^= unix.FD_CLOEXEC
	}
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFD, flags)
	return err
}

// CurrentJob reports the Windows job of the current process; on Linux and macOS there are no jobs.
func CurrentJob() (JobStatus, error) { return JobStatus{}, nil }

func wake(fd int) {
	if fd >= 0 {
		unix.Write(fd, []byte{1})
	}
}

func drain(fd int) {
	var buf [64]byte
	for {
		n, err := unix.Read(fd, buf[:])
		if n <= 0 && err != unix.EINTR {
			return
		}
	}
}

func closeFD(fd int) {
	if fd >= 0 {
		unix.Close(fd)
	}
}

func closePipe(p [2]int) {
	closeFD(p[0])
	closeFD(p[1])
}
