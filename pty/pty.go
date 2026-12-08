// Package pty starts programs on pseudo-terminals and manages them: input and output through the PTY master, window
// size, signals, exit status, process trees, terminal sampling for the hidden-input guard, and hand-over of the PTY
// across execve.
//
// On Linux and macOS a program runs in a new session with the PTY slave as its controlling terminal, so its process
// group id and session id equal its process id. On Windows it runs in a ConPTY and in a job object created with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so the program's tree ends with its job.
//
// macOS discards a PTY master's unread output when the last slave descriptor closes. To keep a program's last output,
// a Process on macOS holds a slave descriptor until the program has been collected and its output read. As a
// consequence a program's exit there completes only once its output has been read, as with any other output that
// fills the PTY's buffer.
//
// Windows lacks several facilities: terminal sampling (foreground process group, echo, canonical mode) is unavailable,
// so guarded writes fail with an error matching errors.ErrUnsupported; there are no Unix signals, so Stop ends the job
// at once; and a ConPTY cannot be handed across exec, so Handoff, Adopt, and Exec fail.
package pty

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// Size is a terminal size in character cells.
type Size struct {
	Cols uint16
	Rows uint16
}

func (s Size) orDefault() Size {
	if s.Cols == 0 {
		s.Cols = 80
	}
	if s.Rows == 0 {
		s.Rows = 24
	}
	return s
}

// Spec describes a program to start on a new PTY.
type Spec struct {
	// Argv is the program and its arguments. A program name without a path separator is looked up in the PATH of
	// Env (Unix) or by CreateProcess's search rules (Windows).
	Argv []string
	// Env is the program's complete environment as "key=value" entries; nil means the current process's environment.
	Env []string
	// Dir is the program's working directory; empty means the current one.
	Dir string
	// Size is the initial window size; zero fields default to 80 columns and 24 rows.
	Size Size
	// Windows holds options that apply only on Windows.
	Windows WindowsOptions
}

// WindowsOptions are Spec options that apply only on Windows.
type WindowsOptions struct {
	// Breakaway starts the program with CREATE_BREAKAWAY_FROM_JOB, so it leaves the job the calling process runs in
	// before it joins its own job. Start fails with an error matching ErrBreakawayDenied when that job forbids
	// breakaway; CurrentJob reports this in advance.
	Breakaway bool
}

// ExitStatus describes how a program ended.
type ExitStatus struct {
	// Code is the exit code, or -1 when a signal ended the program.
	Code int `json:"code"`
	// Signal is the signal that ended the program (Unix), or 0.
	Signal syscall.Signal `json:"signal,omitempty"`
	// CoreDumped reports that the program left a core dump.
	CoreDumped bool `json:"core_dumped,omitempty"`
	// Stopped reports that Stop or Kill was called on the Process before the program ended, so the end was most
	// likely caused by this package rather than by the program itself.
	Stopped bool `json:"stopped,omitempty"`
}

// String describes the status in words, such as "exit 3" or "signal killed (stopped)".
func (s ExitStatus) String() string {
	var out string
	if s.Signal != 0 {
		out = "signal " + s.Signal.String()
		if s.CoreDumped {
			out += " (core dumped)"
		}
	} else {
		out = fmt.Sprintf("exit %d", s.Code)
	}
	if s.Stopped {
		out += " (stopped)"
	}
	return out
}

// Fields is a set of Sample fields that hold real values.
type Fields uint8

// The Sample fields a platform can fill.
const (
	// FieldForeground marks Sample.Foreground as valid.
	FieldForeground Fields = 1 << iota
	// FieldName marks Sample.Leader and Sample.Name as valid.
	FieldName
	// FieldModes marks Sample.Echo and Sample.Canonical as valid.
	FieldModes
)

// Sample is a snapshot of facts read from the PTY rather than from the program's output.
type Sample struct {
	// Fields tells which of the other fields hold real values. On Windows it is empty.
	Fields Fields
	// Foreground is the terminal's foreground process group id.
	Foreground int
	// Leader is the process whose name is reported: the foreground group's leader, or another member when the
	// leader has exited.
	Leader int
	// Name is Leader's command name as the kernel reports it (at most 15 or 16 bytes).
	Name string
	// Echo reports that the terminal echoes input.
	Echo bool
	// Canonical reports that the terminal reads input a line at a time.
	Canonical bool
}

// Hidden reports whether the terminal reads a line without echoing it, which most likely means a password prompt.
func (s Sample) Hidden() bool {
	return s.Fields&FieldModes != 0 && s.Canonical && !s.Echo
}

// Guard holds conditions that WriteGuarded checks right before it writes. The zero Guard has no conditions.
type Guard struct {
	// EchoOff writes only while the terminal does not echo input.
	EchoOff bool
	// Foreground, when not zero, writes only while this process group is the terminal's foreground group.
	Foreground int
}

func (g Guard) active() bool { return g.EchoOff || g.Foreground != 0 }

// check returns a *GuardError when s does not satisfy g.
func (g Guard) check(s Sample) error {
	if g.EchoOff {
		if s.Fields&FieldModes == 0 {
			return &GuardError{Guard: g, Sample: s, Reason: "terminal modes unknown"}
		}
		if s.Echo {
			return &GuardError{Guard: g, Sample: s, Reason: "terminal echoes input"}
		}
	}
	if g.Foreground != 0 {
		if s.Fields&FieldForeground == 0 {
			return &GuardError{Guard: g, Sample: s, Reason: "foreground process group unknown"}
		}
		if s.Foreground != g.Foreground {
			return &GuardError{Guard: g, Sample: s,
				Reason: fmt.Sprintf("foreground process group is %d, not %d", s.Foreground, g.Foreground)}
		}
	}
	return nil
}

// GuardError reports that WriteGuarded wrote nothing because its guard did not hold. It matches ErrGuard.
type GuardError struct {
	// Guard is the guard that failed.
	Guard Guard
	// Sample is what the terminal looked like when the guard was checked.
	Sample Sample
	// Reason says which condition failed.
	Reason string
}

func (e *GuardError) Error() string { return "pty: input guard failed: " + e.Reason }

// Is makes errors.Is(err, ErrGuard) true for every *GuardError.
func (e *GuardError) Is(target error) bool { return target == ErrGuard }

var (
	// ErrGuard is matched by every *GuardError.
	ErrGuard = errors.New("pty: input guard failed")
	// ErrClosed is returned by operations on a closed Process.
	ErrClosed = fs.ErrClosed
	// ErrExited is returned when an operation needs the program to be running and it has ended.
	ErrExited = errors.New("pty: program has exited")
	// ErrNotPaused is returned by Handoff when the Process is not paused.
	ErrNotPaused = errors.New("pty: process is not paused")
	// ErrBreakawayDenied is returned on Windows when the program was to break away from the caller's job and that job
	// does not allow it.
	ErrBreakawayDenied = errors.New("pty: the current job does not allow breakaway")
)

// ProcInfo describes one process in a process tree.
type ProcInfo struct {
	Pid  int
	PPid int
	// Pgid and Sid are the process group and session ids (Unix); 0 on Windows.
	Pgid int
	Sid  int
	// Name is the command name as the system reports it.
	Name string
}

// Handoff describes a paused Process so that a successor image started with execve can rebuild it with Adopt.
type Handoff struct {
	// Master is the PTY master's descriptor number. It must survive the exec; see Exec.
	Master int `json:"master"`
	// Pid is the program's process id; the program stays a child of the process across the exec.
	Pid int `json:"pid"`
	// Exit is the program's exit status when it had already been collected before the hand-over.
	Exit *ExitStatus `json:"exit,omitempty"`
	// Hold is the slave descriptor a Process on macOS holds until the program's output is read; nil when it holds
	// none. Like Master, it must survive the exec, or the output the master has not read yet is lost.
	Hold *int `json:"hold,omitzero"`
}

// JobStatus describes the Windows job the current process runs in.
type JobStatus struct {
	// InJob reports that the current process belongs to a job.
	InJob bool
	// BreakawayAllowed reports that a child may be started with CREATE_BREAKAWAY_FROM_JOB.
	BreakawayAllowed bool
	// SilentBreakaway reports that children leave the job without asking.
	SilentBreakaway bool
	// KillOnClose reports that closing the job's last handle kills its processes.
	KillOnClose bool
}

func validateArgv(argv []string) error {
	if len(argv) == 0 || argv[0] == "" {
		return errors.New("pty: empty argv")
	}
	return nil
}
