package api

import (
	"errors"
	"fmt"
	"net/http"
)

// Class groups error codes by how a client should react. Each class maps to exactly one HTTP status.
type Class string

// Error classes.
const (
	ClassInvalid      Class = "invalid"      // the request is malformed; fix it before retrying
	ClassUnauthorized Class = "unauthorized" // no valid credential for the object (also hides its existence)
	ClassForbidden    Class = "forbidden"    // the credential is valid but its role or the object's policy forbids it
	ClassNotFound     Class = "not_found"    // the object does not exist
	ClassConflict     Class = "conflict"     // the object's state does not allow it right now
	ClassPrecondition Class = "precondition" // a guard the request carried did not hold
	ClassTooLarge     Class = "too_large"    // the request or its answer exceeds a size limit
	ClassLimit        Class = "limit"        // a count, rate, or budget is exhausted; retry later or with less
	ClassUnsupported  Class = "unsupported"  // this server, platform, or session cannot do it
	ClassUnavailable  Class = "unavailable"  // the server or a needed peer is not ready; retry later
	ClassTimeout      Class = "timeout"      // the server gave up waiting on the program or a peer
	ClassInternal     Class = "internal"     // a server-side failure
)

// Error makes a class a sentinel error for errors.Is; see [Error.Is].
func (c Class) Error() string { return "wisp: " + string(c) }

// HTTPStatus is the one HTTP status the class answers with.
func (c Class) HTTPStatus() int {
	switch c {
	case ClassInvalid:
		return http.StatusBadRequest
	case ClassUnauthorized:
		return http.StatusUnauthorized
	case ClassForbidden:
		return http.StatusForbidden
	case ClassNotFound:
		return http.StatusNotFound
	case ClassConflict:
		return http.StatusConflict
	case ClassPrecondition:
		return http.StatusPreconditionFailed
	case ClassTooLarge:
		return http.StatusRequestEntityTooLarge
	case ClassLimit:
		return http.StatusTooManyRequests
	case ClassUnsupported:
		return http.StatusUnprocessableEntity
	case ClassUnavailable:
		return http.StatusServiceUnavailable
	case ClassTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// Code names one specific failure. Codes only grow; a client that meets an unknown code treats it by its class, and
// an unknown class as [ClassInternal].
type Code string

// Error codes, grouped by class.
const (
	CodeBadRequest Code = "bad_request" // invalid: malformed JSON, unknown member, bad value or combination (Field set)

	CodeUnauthorized Code = "unauthorized" // unauthorized: missing or wrong token, or no such object behind a token

	CodeForbidden Code = "forbidden" // forbidden: the token's role is too low (Need set) or no role grants the action
	CodeRefused   Code = "refused"   // forbidden: the object's own policy refuses (read-only bridge, group policy)
	CodePaused    Code = "paused"    // forbidden: a person paused the session's assistants, and the principal is one

	CodeNoSession   Code = "no_session"   // not_found: no session matches the reference
	CodeNoGroup     Code = "no_group"     // not_found
	CodeNoAlert     Code = "no_alert"     // not_found
	CodeNoRecording Code = "no_recording" // not_found: mark, rotate, or stop without an active recording
	CodeNoClient    Code = "no_client"    // not_found: no attached client with that id
	CodeNoRoute     Code = "no_route"     // not_found: no such resource or stream
	CodeNoToken     Code = "no_token"     // not_found: no token with that label

	CodeExists      Code = "exists"       // conflict: a running session, group, or alert already has the name
	CodeRunning     Code = "running"      // conflict: the session still runs (remove without force, respawn)
	CodeEnded       Code = "ended"        // conflict: the session has ended (input, resize, recording, acquire)
	CodeBusy        Code = "busy"         // conflict: another writer, batch, or recording holds what is needed
	CodeRealmLocked Code = "realm_locked" // conflict: another manager holds the realm
	CodeFailed      Code = "failed"       // conflict: a topic call's handler answered with a failure
	CodeLocked      Code = "locked"       // conflict: the session or group is locked already
	CodeNotLocked   Code = "not_locked"   // conflict: the session or group is open, so it has no tokens
	CodeLastOwner   Code = "last_owner"   // conflict: the last own token of a lock cannot be removed

	CodeGuard Code = "guard" // precondition: a Require guard refused (Guard names it)
	CodeStale Code = "stale" // precondition: a seq or input the request refers to is no longer current

	CodeTooLarge Code = "too_large" // too_large: request body, frame, or answer over its byte limit

	CodeLimit        Code = "limit"         // limit: a queue, concurrency slot, or memory budget is exhausted
	CodeSessionLimit Code = "session_limit" // limit: the server runs its configured maximum of sessions
	CodeViewerLimit  Code = "viewer_limit"  // limit: the session or server has its maximum of attach streams
	CodeBridgeLimit  Code = "bridge_limit"  // limit: the server runs its configured maximum of bridges
	CodeAlertLimit   Code = "alert_limit"   // limit: the session has its maximum of alerts
	CodeStreamLimit  Code = "stream_limit"  // limit: the principal or server has its maximum of open streams
	CodeRequestLimit Code = "request_limit" // limit: the principal has its maximum of requests in flight

	CodeUnsupported Code = "unsupported" // unsupported: platform, transport, format, or feature not available

	CodeStopping Code = "stopping" // unavailable: the server is shutting down
	// CodeClosed: an in-process server was shut down for good. Only a server in the caller's own process says it;
	// over the wire a server going away says stopping, since a successor may adopt its sessions.
	CodeClosed      Code = "closed"
	CodeUnavailable Code = "unavailable" // unavailable: the session's holder is not reachable right now
	CodeNotShown    Code = "not_shown"   // unavailable: no display holds the group's keyboard for a topic call

	CodeStalled Code = "stalled" // timeout: the program or bridge stopped reading input for 5 s
	CodeTimeout Code = "timeout" // timeout: a topic call got no reply in time

	CodeInternal Code = "internal" // internal: an I/O or OS failure
	CodeDamaged  Code = "damaged"  // internal: a stored or handed-over session failed validation
)

// Error makes a code a sentinel error for errors.Is; see [Error.Is].
func (c Code) Error() string { return "wisp: " + string(c) }

// Class is the class the code belongs to; unknown codes are [ClassInternal].
func (c Code) Class() Class {
	switch c {
	case CodeBadRequest:
		return ClassInvalid
	case CodeUnauthorized:
		return ClassUnauthorized
	case CodeForbidden, CodeRefused, CodePaused:
		return ClassForbidden
	case CodeNoSession, CodeNoGroup, CodeNoAlert, CodeNoRecording, CodeNoClient, CodeNoRoute, CodeNoToken:
		return ClassNotFound
	case CodeExists, CodeRunning, CodeEnded, CodeBusy, CodeFailed, CodeRealmLocked, CodeLocked, CodeNotLocked,
		CodeLastOwner:
		return ClassConflict
	case CodeGuard, CodeStale:
		return ClassPrecondition
	case CodeTooLarge:
		return ClassTooLarge
	case CodeLimit, CodeSessionLimit, CodeViewerLimit, CodeBridgeLimit, CodeAlertLimit, CodeStreamLimit, CodeRequestLimit:
		return ClassLimit
	case CodeUnsupported:
		return ClassUnsupported
	case CodeStopping, CodeClosed, CodeUnavailable, CodeNotShown:
		return ClassUnavailable
	case CodeStalled, CodeTimeout:
		return ClassTimeout
	default:
		return ClassInternal
	}
}

// Error is every failure wisp reports, in Go and on the wire. Over HTTP it travels as {"error": {...}} with the
// class's status; on streams it travels inside an error or end frame.
type Error struct {
	Class   Class  `json:"class"`
	Code    Code   `json:"code"`
	Message string `json:"message"`
	// Field is the dotted path of the offending request member, such as "steps[2].keys[0]" or "any[1].regex".
	Field string `json:"field,omitzero"`
	// Guard names the Require guard that refused, such as "unattended" or "input_seq".
	Guard string `json:"guard,omitzero"`
	// Need is the lowest role that would have been allowed, set only after a valid token with too low a role.
	Need Role `json:"need,omitzero"`
	// Done counts the input steps written completely before a batch failed; a client retrying the batch skips them.
	Done int `json:"done,omitzero"`
}

// Error formats the code, the message, and the field or guard when set.
func (e *Error) Error() string {
	s := string(e.Code) + ": " + e.Message
	if e.Field != "" {
		s += " (field " + e.Field + ")"
	}
	if e.Guard != "" {
		s += " (guard " + e.Guard + ")"
	}
	return s
}

// Is makes codes and classes usable as sentinel errors: errors.Is(err, api.CodeEnded) matches an *Error with that
// code, errors.Is(err, api.ClassNotFound) one with that class, and an *Error target matches by code.
func (e *Error) Is(target error) bool {
	switch t := target.(type) {
	case Code:
		return e.Code == t
	case Class:
		return e.Class == t
	case *Error:
		return t.Code == e.Code
	}
	return false
}

// HTTPStatus is the HTTP status of the error's class.
func (e *Error) HTTPStatus() int { return e.Class.HTTPStatus() }

// Errorf returns an *Error with the code's class and a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Class: code.Class(), Code: code, Message: fmt.Sprintf(format, args...)}
}

// Invalid returns a bad_request error for the request member at field.
func Invalid(field, format string, args ...any) *Error {
	e := Errorf(CodeBadRequest, format, args...)
	e.Field = field
	return e
}

// AsError returns err as an *Error: itself when it is one (also wrapped), else an internal error carrying err's
// text. A nil err gives nil.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return &Error{Class: ClassInternal, Code: CodeInternal, Message: err.Error()}
}

// ErrorBody is the JSON body of every failed HTTP request: {"error": {...}}.
type ErrorBody struct {
	Error *Error `json:"error"`
}
