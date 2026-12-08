package vt

import (
	"errors"
	"fmt"

	"github.com/nmeilick/wisp/vt/internal/abi"
)

// Errors returned by the engine's result codes, matched with errors.Is.
var (
	ErrOutOfMemory   = abi.ErrOutOfMemory
	ErrInvalidValue  = errors.New("vt: invalid value")
	ErrOutOfSpace    = errors.New("vt: buffer too small")
	ErrNoValue       = errors.New("vt: no value")
	ErrIO            = errors.New("vt: i/o error")
	ErrLimitExceeded = errors.New("vt: limit exceeded")
	ErrRejected      = errors.New("vt: rejected by a safety check")
	ErrUnsupported   = errors.New("vt: unsupported by this engine version")
)

// ErrTooLarge reports a value too large to pass into engine memory.
var ErrTooLarge = abi.ErrTooLarge

// ErrClosed reports use of a closed Terminal or of an object that belongs to
// one.
var ErrClosed = abi.ErrClosed

// ErrReentrant reports a call the engine does not allow from where it was
// made: Write or WriteUntil from inside one of the terminal's callbacks
// (the bytes would land in the middle of the sequence that triggered the
// callback), or any call on the terminal from inside the io.Writer or
// io.Reader of a snapshot, restore, or format call.
var ErrReentrant = abi.ErrReentrant

// TrapError reports that engine code trapped. The terminal is unusable
// afterwards and every later call returns the same error; rebuild it from a
// snapshot or by replaying output.
type TrapError = abi.TrapError

// CallError is a failed engine call. It wraps one of the Err* values above.
type CallError struct {
	Op   string // the C function that failed
	Code int32  // its GhosttyResult
}

func (e *CallError) Error() string { return fmt.Sprintf("vt: %s: %s", e.Op, resultName(e.Code)) }

// Unwrap returns the sentinel error for the result code.
func (e *CallError) Unwrap() error { return resultErr(e.Code) }

func resultErr(code int32) error {
	switch code {
	case resultOutOfMemory:
		return ErrOutOfMemory
	case resultInvalidValue:
		return ErrInvalidValue
	case resultOutOfSpace:
		return ErrOutOfSpace
	case resultNoValue:
		return ErrNoValue
	case resultIoError:
		return ErrIO
	case resultLimitExceeded:
		return ErrLimitExceeded
	case resultRejected:
		return ErrRejected
	case resultUnsupported:
		return ErrUnsupported
	}
	return nil
}

func resultName(code int32) string {
	if err := resultErr(code); err != nil {
		return err.Error()[len("vt: "):]
	}
	return fmt.Sprintf("result %d", code)
}

// check turns a GhosttyResult into an error.
func check(op string, code int32) error {
	if code == resultSuccess {
		return nil
	}
	return &CallError{Op: op, Code: code}
}
