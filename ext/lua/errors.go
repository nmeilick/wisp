package lua

import (
	"errors"
	"fmt"
)

// Errors an extension's failures match with errors.Is.
var (
	// ErrTimeBudget: a callback ran longer than Budget.Time or used more than Budget.CPU ticks.
	ErrTimeBudget = errors.New("time budget exceeded")
	// ErrMemoryBudget: a callback allocated more than Budget.Memory, or the extension kept more than
	// Budget.Retained between callbacks.
	ErrMemoryBudget = errors.New("memory budget exceeded")
	// ErrScript: the Lua code raised an error or failed to compile.
	ErrScript = errors.New("script error")
	// ErrDisabled: the extension was disabled after repeated budget violations, or its retained memory grew too large.
	ErrDisabled = errors.New("extension disabled")
	// ErrClosed: the runtime is not running.
	ErrClosed = errors.New("extension runtime not running")
)

// Error is a failure of one extension callback.
type Error struct {
	// Extension is the extension's name.
	Extension string
	// Callback describes what ran: "main", "timer", "action NAME", "event NAME", "draw", ...
	Callback string
	// Kind is one of ErrTimeBudget, ErrMemoryBudget, ErrScript, or ErrDisabled.
	Kind error
	// Message is the Lua error message or the budget that was exceeded.
	Message string
	// Cause, for ErrDisabled, is the violation that disabled the extension.
	Cause error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("extension %s: %s: %v", e.Extension, e.Callback, e.Kind)
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Cause != nil {
		s += " (" + e.Cause.Error() + ")"
	}
	return s
}

// Unwrap returns the kind and the cause, so errors.Is matches both.
func (e *Error) Unwrap() []error {
	if e.Cause != nil {
		return []error{e.Kind, e.Cause}
	}
	return []error{e.Kind}
}
