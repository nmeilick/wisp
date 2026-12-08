package pty

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// closeDrainTimeout bounds how long Close drains a ConPTY's last output.
const closeDrainTimeout = 5 * time.Second

// Process is a program running in a ConPTY and in its own job object.
//
// Read and Write may run concurrently with each other and with every other method. Reads are serialized among
// themselves, and so are writes, so that one write's bytes never interleave with another's.
type Process struct {
	in   *os.File // overlapped pipe to the ConPTY's input
	out  *os.File // overlapped pipe from the ConPTY's output
	pid  int
	proc windows.Handle

	rmu sync.Mutex
	wmu sync.Mutex

	mu      sync.Mutex
	cond    *sync.Cond
	hpc     windows.Handle // zero once ClosePseudoConsole was started
	pcDone  chan struct{}  // closed when ClosePseudoConsole has returned
	job     windows.Handle // zero once closed
	size    Size
	paused  bool
	parked  bool // a Read waits for Resume
	pausedA atomic.Bool
	closed  bool
	reading bool
	writing bool
	eof     bool
	reaped  bool
	stopped bool
	status  ExitStatus
	waitErr error
	done    chan struct{}
}

// Start starts spec's program in a new ConPTY, in a new job object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE. ctx
// bounds only the start; the program's lifetime is independent of it. The program is found by CreateProcess's
// search rules, which use the current process's PATH rather than Spec.Env's.
func Start(ctx context.Context, spec Spec) (*Process, error) {
	if err := validateArgv(spec.Argv); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(spec.Argv))
	if err != nil {
		return nil, fmt.Errorf("pty: command line: %w", err)
	}
	envp, err := envBlock(spec.Env)
	if err != nil {
		return nil, err
	}
	var dirp *uint16
	if spec.Dir != "" {
		if dirp, err = windows.UTF16PtrFromString(spec.Dir); err != nil {
			return nil, fmt.Errorf("pty: dir: %w", err)
		}
	}
	size := spec.Size.orDefault()

	var cleanup []func()
	fail := func(err error) (*Process, error) {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
		return nil, err
	}
	inHost, inChild, err := pipePair(false)
	if err != nil {
		return fail(err)
	}
	cleanup = append(cleanup, func() { windows.CloseHandle(inHost) })
	outHost, outChild, err := pipePair(true)
	if err != nil {
		windows.CloseHandle(inChild)
		return fail(err)
	}
	cleanup = append(cleanup, func() { windows.CloseHandle(outHost) })
	var hpc windows.Handle
	err = windows.CreatePseudoConsole(coord(size), inChild, outChild, 0, &hpc)
	windows.CloseHandle(inChild)
	windows.CloseHandle(outChild)
	if err != nil {
		return fail(fmt.Errorf("pty: CreatePseudoConsole: %w", err))
	}
	cleanup = append(cleanup, func() { windows.ClosePseudoConsole(hpc) })
	job, err := newJob()
	if err != nil {
		return fail(fmt.Errorf("pty: job: %w", err))
	}
	cleanup = append(cleanup, func() { windows.CloseHandle(job) })

	attr, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return fail(fmt.Errorf("pty: attributes: %w", err))
	}
	defer attr.Delete()
	// The attribute's value is the HPCON itself, not a pointer to it. It points into the Windows heap, never Go's.
	hpcValue := *(*unsafe.Pointer)(unsafe.Pointer(&hpc))
	if err := attr.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, hpcValue, unsafe.Sizeof(hpc)); err != nil {
		return fail(fmt.Errorf("pty: attributes: %w", err))
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attr.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	// Null standard handles make the program use the ConPTY; without this flag it would inherit this process's
	// standard handles whenever they are redirected.
	si.Flags = windows.STARTF_USESTDHANDLES
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT)
	if spec.Windows.Breakaway {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	var pi windows.ProcessInformation
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, envp, dirp, &si.StartupInfo, &pi); err != nil {
		if spec.Windows.Breakaway && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return fail(fmt.Errorf("pty: start %s: %w (%v)", spec.Argv[0], ErrBreakawayDenied, err))
		}
		return fail(fmt.Errorf("pty: start %s: %w", spec.Argv[0], err))
	}
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Thread)
		windows.CloseHandle(pi.Process)
		return fail(fmt.Errorf("pty: assign job: %w", err))
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)

	p := &Process{
		in:     os.NewFile(uintptr(inHost), "pty-input"),
		out:    os.NewFile(uintptr(outHost), "pty-output"),
		pid:    int(pi.ProcessId),
		proc:   pi.Process,
		hpc:    hpc,
		job:    job,
		size:   size,
		done:   make(chan struct{}),
		pcDone: make(chan struct{}),
	}
	p.cond = sync.NewCond(&p.mu)
	go p.reap()
	return p, nil
}

// coord converts s to a console size, which cannot exceed 32767 cells either way.
func coord(s Size) windows.Coord {
	return windows.Coord{X: int16(min(s.Cols, 32767)), Y: int16(min(s.Rows, 32767))}
}

// pipePair creates a named pipe whose server end, kept by this process, is overlapped so that Go's I/O completion
// port serves it (reads and writes hold no thread and honour deadlines), and whose client end, handed to the ConPTY,
// is synchronous. The pipe has a private DACL, one instance, and rejects remote clients.
func pipePair(inbound bool) (host, child windows.Handle, err error) {
	var rnd [16]byte
	rand.Read(rnd[:])
	name, err := windows.UTF16PtrFromString(`\\.\pipe\wisp-pty-` + hex.EncodeToString(rnd[:]))
	if err != nil {
		return 0, 0, err
	}
	sa, err := privateSA()
	if err != nil {
		return 0, 0, err
	}
	access, childAccess := uint32(windows.PIPE_ACCESS_OUTBOUND), uint32(windows.GENERIC_READ)
	if inbound {
		access, childAccess = windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE
	}
	host, err = windows.CreateNamedPipe(name, access|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 64<<10, 64<<10, 0, sa)
	if err != nil {
		return 0, 0, fmt.Errorf("pty: pipe: %w", err)
	}
	child, err = windows.CreateFile(name, childAccess, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		windows.CloseHandle(host)
		return 0, 0, fmt.Errorf("pty: pipe client: %w", err)
	}
	return host, child, nil
}

// privateSA returns security attributes that grant access only to the current user.
func privateSA() (*windows.SecurityAttributes, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("pty: current user: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + u.User.Sid.String() + ")")
	if err != nil {
		return nil, fmt.Errorf("pty: security descriptor: %w", err)
	}
	return &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}, nil
}

func newJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// envBlock builds a CREATE_UNICODE_ENVIRONMENT block; nil env means inheriting the current environment.
func envBlock(env []string) (*uint16, error) {
	if env == nil {
		return nil, nil
	}
	var b []uint16
	for _, e := range env {
		if strings.IndexByte(e, 0) >= 0 {
			return nil, fmt.Errorf("pty: environment entry contains NUL")
		}
		u, err := windows.UTF16FromString(e)
		if err != nil {
			return nil, err
		}
		b = append(b, u...)
	}
	if len(b) == 0 {
		b = append(b, 0)
	}
	b = append(b, 0)
	return &b[0], nil
}

// Pid returns the program's process id.
func (p *Process) Pid() int { return p.pid }

// Done returns a channel that is closed once the program has ended.
func (p *Process) Done() <-chan struct{} { return p.done }

// Wait blocks until the program has ended and returns its status.
func (p *Process) Wait() (ExitStatus, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, p.waitErr
}

// reap waits for the program to end. Then, as closing a terminal window would, it closes the job, which kills what
// the program left behind, and the ConPTY, so that Read reports io.EOF after the last output.
func (p *Process) reap() {
	_, werr := windows.WaitForSingleObject(p.proc, windows.INFINITE)
	var code uint32
	cerr := windows.GetExitCodeProcess(p.proc, &code)
	p.mu.Lock()
	p.reaped = true
	switch {
	case werr != nil:
		p.waitErr = fmt.Errorf("pty: wait: %w", werr)
	case cerr != nil:
		p.waitErr = fmt.Errorf("pty: exit code: %w", cerr)
	default:
		p.status = ExitStatus{Code: int(code), Stopped: p.stopped}
	}
	windows.CloseHandle(p.proc)
	hpc, job := p.hpc, p.job
	p.hpc, p.job = 0, 0
	close(p.done)
	p.cond.Broadcast()
	p.mu.Unlock()
	if job != 0 {
		windows.CloseHandle(job)
	}
	if hpc != 0 {
		windows.ClosePseudoConsole(hpc)
		close(p.pcDone)
	}
}

// Read reads output from the ConPTY. It returns io.EOF once the ConPTY has closed, which happens after the program
// ends, and ErrClosed after Close. While the Process is paused, Read blocks.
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

		n, err := p.out.Read(b)

		p.mu.Lock()
		p.reading = false
		p.cond.Broadcast()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			// Pause or Close interrupted the read.
			p.mu.Unlock()
			if n > 0 {
				return n, nil
			}
			continue
		}
		if err == io.EOF || errors.Is(err, windows.ERROR_BROKEN_PIPE) {
			p.eof = true
			err = io.EOF
		}
		p.mu.Unlock()
		if n > 0 && err == io.EOF {
			err = nil
		}
		return n, err
	}
}

// Write writes input to the ConPTY. It blocks while the ConPTY does not read its input, and while the Process is
// paused.
func (p *Process) Write(b []byte) (int, error) {
	return p.WriteGuarded(context.Background(), b, Guard{})
}

// WriteGuarded writes b like Write. ConPTY offers no terminal modes or process groups to check, so a Guard with any
// condition fails with an error matching errors.ErrUnsupported and nothing is written. Cancelling ctx stops a write
// that is blocked because the ConPTY does not read or because the Process is paused; the bytes written so far are
// reported.
func (p *Process) WriteGuarded(ctx context.Context, b []byte, g Guard) (int, error) {
	if g.active() {
		return 0, fmt.Errorf("pty: input guards on Windows: %w", errors.ErrUnsupported)
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		if p.writing {
			p.in.SetWriteDeadline(time.Unix(1, 0))
		}
		p.cond.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	if err := p.beginWrite(ctx); err != nil {
		return 0, err
	}
	written := 0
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
		n, err := p.in.Write(b[written:])
		written += n
		if err == nil {
			continue
		}
		p.endWrite()
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			if errors.Is(err, windows.ERROR_NO_DATA) || errors.Is(err, windows.ERROR_BROKEN_PIPE) {
				return written, fmt.Errorf("pty: write: %w", ErrExited)
			}
			return written, fmt.Errorf("pty: write: %w", err)
		}
		if err := p.beginWrite(ctx); err != nil {
			return written, err
		}
	}
	p.endWrite()
	return written, nil
}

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

// endWrite ends a write and clears any deadline that a cancelled context set.
func (p *Process) endWrite() {
	p.mu.Lock()
	p.writing = false
	if !p.paused && !p.closed {
		p.in.SetWriteDeadline(time.Time{})
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

// Resize sets the ConPTY's size.
func (p *Process) Resize(s Size) error {
	s = s.orDefault()
	s.Cols, s.Rows = min(s.Cols, 32767), min(s.Rows, 32767)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if p.hpc == 0 {
		return ErrExited
	}
	if err := windows.ResizePseudoConsole(p.hpc, coord(s)); err != nil {
		return fmt.Errorf("pty: resize: %w", err)
	}
	p.size = s
	return nil
}

// Size returns the size last set; ConPTY cannot be asked for it.
func (p *Process) Size() (Size, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Size{}, ErrClosed
	}
	return p.size, nil
}

// Sample returns an empty Sample: ConPTY exposes no foreground process group and no terminal modes.
func (p *Process) Sample() (Sample, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Sample{}, ErrClosed
	}
	return Sample{}, nil
}

// Signal delivers os.Interrupt by typing Ctrl-C into the ConPTY, which raises CTRL_C_EVENT in every program
// attached to it, and os.Kill by terminating the program. Other signals fail with errors.ErrUnsupported.
func (p *Process) Signal(sig os.Signal) error {
	switch sig {
	case os.Interrupt:
		_, err := p.Write([]byte{0x03})
		return err
	case os.Kill:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.reaped {
			return ErrExited
		}
		return windows.TerminateProcess(p.proc, 1)
	}
	return fmt.Errorf("pty: signal %v on Windows: %w", sig, errors.ErrUnsupported)
}

// SignalGroup delivers os.Interrupt like Signal, and os.Kill by terminating the program's job.
func (p *Process) SignalGroup(sig os.Signal) error {
	if sig == os.Kill {
		return p.Kill()
	}
	return p.Signal(sig)
}

// Kill terminates every process in the program's job.
func (p *Process) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	switch {
	case p.job != 0:
		return windows.TerminateJobObject(p.job, 1)
	case !p.reaped:
		return windows.TerminateProcess(p.proc, 1)
	}
	return ErrExited
}

// Stop terminates the program's job and waits for the program to end. Windows has no signal a console program can
// treat like SIGHUP, so grace is not used.
func (p *Process) Stop(ctx context.Context, grace time.Duration) (ExitStatus, error) {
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

// Descendants lists the program's descendant processes that are still in its job, children first.
func (p *Process) Descendants() ([]ProcInfo, error) {
	procs, err := allProcs()
	if err != nil {
		return nil, err
	}
	out := descendantsOf(p.pid, procs)
	p.mu.Lock()
	members, merr := jobMembers(p.job)
	p.mu.Unlock()
	if merr != nil {
		return out, nil
	}
	kept := out[:0]
	for _, pi := range out {
		if members[pi.Pid] {
			kept = append(kept, pi)
		}
	}
	return kept, nil
}

// Pause stops all activity on the ConPTY pipes: when it returns, no read or write is in flight and none starts until
// Resume. Blocked Read and Write calls wait and then continue.
func (p *Process) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused || p.closed {
		return
	}
	p.paused = true
	p.pausedA.Store(true)
	p.out.SetReadDeadline(time.Unix(1, 0))
	p.in.SetWriteDeadline(time.Unix(1, 0))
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
	if !p.paused {
		return
	}
	if !p.closed {
		p.out.SetReadDeadline(time.Time{})
		p.in.SetWriteDeadline(time.Time{})
	}
	p.paused = false
	p.pausedA.Store(false)
	p.cond.Broadcast()
}

// Handoff fails on Windows: a ConPTY cannot be handed to a successor image.
func (p *Process) Handoff() (Handoff, error) {
	return Handoff{}, fmt.Errorf("pty: handoff on Windows: %w", errors.ErrUnsupported)
}

// Close closes the ConPTY and the program's job, which ends every program in it. Wait still works.
func (p *Process) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.out.SetReadDeadline(time.Unix(1, 0))
	p.in.SetWriteDeadline(time.Unix(1, 0))
	for p.reading || p.writing {
		p.cond.Wait()
	}
	p.cond.Broadcast()
	hpc, job := p.hpc, p.job
	p.hpc, p.job = 0, 0
	p.mu.Unlock()
	if job != 0 {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
	}
	if hpc != 0 {
		go func() {
			windows.ClosePseudoConsole(hpc)
			close(p.pcDone)
		}()
	}
	// Before Windows 11 24H2, ClosePseudoConsole returns only after the ConPTY wrote its last output, and it hangs if
	// the output pipe is closed under it. Whoever started it, the output is drained until the ConPTY closes its end.
	select {
	case <-p.pcDone:
	default:
		p.out.SetReadDeadline(time.Now().Add(closeDrainTimeout))
		io.Copy(io.Discard, p.out)
	}
	return errors.Join(p.out.Close(), p.in.Close())
}

// Adopt fails on Windows; see Handoff.
func Adopt(Handoff) (*Process, error) {
	return nil, fmt.Errorf("pty: adopt on Windows: %w", errors.ErrUnsupported)
}

// Exec fails on Windows, which has no execve.
func Exec(string, []string, []string, []int) error {
	return fmt.Errorf("pty: exec on Windows: %w", errors.ErrUnsupported)
}

// CloseOnExec fails on Windows, which has no execve.
func CloseOnExec(int, bool) error {
	return fmt.Errorf("pty: close-on-exec on Windows: %w", errors.ErrUnsupported)
}

// Harden does nothing on Windows: processes of the same user can always open each other, and Windows Error Reporting
// is configured system-wide.
func Harden() error { return nil }

// CurrentJob reports the job the current process runs in and whether it allows breakaway.
func CurrentJob() (JobStatus, error) {
	var in int32
	isInJob := windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")
	if r, _, err := isInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&in))); r == 0 {
		return JobStatus{}, fmt.Errorf("pty: IsProcessInJob: %w", err)
	}
	if in == 0 {
		return JobStatus{}, nil
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return JobStatus{InJob: true}, fmt.Errorf("pty: query job: %w", err)
	}
	f := info.BasicLimitInformation.LimitFlags
	return JobStatus{
		InJob:            true,
		BreakawayAllowed: f&(windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK|windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK) != 0,
		SilentBreakaway:  f&windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK != 0,
		KillOnClose:      f&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE != 0,
	}, nil
}

// allProcs lists every process from a Toolhelp32 snapshot.
func allProcs() ([]ProcInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("pty: process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []ProcInfo
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		out = append(out, ProcInfo{
			Pid:  int(e.ProcessID),
			PPid: int(e.ParentProcessID),
			Name: windows.UTF16ToString(e.ExeFile[:]),
		})
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("pty: process snapshot: %w", err)
	}
	return out, nil
}

// jobMembers returns the ids of the processes in job.
func jobMembers(job windows.Handle) (map[int]bool, error) {
	if job == 0 {
		return nil, ErrExited
	}
	var list struct {
		assigned, listed uint32
		pids             [4096]uintptr
	}
	err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&list)), uint32(unsafe.Sizeof(list)), nil)
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return nil, err
	}
	m := make(map[int]bool, list.listed)
	for _, pid := range list.pids[:min(int(list.listed), len(list.pids))] {
		m[int(pid)] = true
	}
	return m, nil
}

// Descendants lists the descendants of process pid, children first. Windows keeps parent ids after the parent
// exits, so a process whose parent's id was reused may show up under the wrong parent.
func Descendants(pid int) ([]ProcInfo, error) {
	procs, err := allProcs()
	if err != nil {
		return nil, err
	}
	return descendantsOf(pid, procs), nil
}
