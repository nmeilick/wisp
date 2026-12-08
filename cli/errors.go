package cli

import (
	"fmt"

	"github.com/nmeilick/wisp/api"
)

// Exit codes: scripts tell a timeout from an ended program from a refused guard.
const (
	exitOK      = 0
	exitError1  = 1 // a runtime failure, or a --fail condition held
	exitUsage   = 2 // bad arguments
	exitTimeout = 3 // a wait timed out
	exitEnded   = 4 // the session ended or was removed first
	exitGuard   = 5 // a guard refused the input
)

// exitError ends a command with a code and an optional message for stderr.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.msg
}

// usage reports bad arguments (exit 2) with a hint to the command's help.
func usage(format string, args ...any) error {
	return &exitError{code: exitUsage, msg: fmt.Sprintf(format, args...)}
}

// fail reports a runtime failure (exit 1).
func fail(format string, args ...any) error {
	return &exitError{code: exitError1, msg: fmt.Sprintf(format, args...)}
}

// exitWith ends the command with code; the message, when not empty, goes to stderr.
func exitWith(code int, format string, args ...any) error {
	msg := ""
	if format != "" {
		msg = fmt.Sprintf(format, args...)
	}
	return &exitError{code: code, msg: msg}
}

// notYet reports a command whose server side has not landed yet.
func notYet(what, why string) error {
	return fail("%s is not available yet: %s", what, why)
}

// exitCodeOf maps a server error to its exit code.
func exitCodeOf(e *api.Error) int {
	switch {
	case e.Code == api.CodeEnded:
		return exitEnded
	case e.Guard != "" || e.Class == api.ClassPrecondition:
		return exitGuard
	case e.Code == api.CodeBadRequest:
		return exitUsage
	}
	return exitError1
}

// describeAPIError words a server error for people: the message, and the member or guard it is about.
func describeAPIError(e *api.Error) string {
	msg := e.Message
	if msg == "" {
		msg = string(e.Code)
	}
	switch {
	case e.Field != "":
		msg += " (" + e.Field + ")"
	case e.Guard != "":
		msg += " (guard " + e.Guard + ")"
	}
	if e.Need != "" {
		msg += fmt.Sprintf("; needs a token with role %s", e.Need)
	}
	return msg
}
