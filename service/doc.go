// Package service is the manager: it implements wisp.Service over many sessions, owns the realm, and is the only
// public API (package httpapi serves it).
//
// A [Service] keeps a registry of sessions with their short numbers and names, merges the sessions' events into one
// events stream with opaque cursors, holds groups (labels plus topics with retained pushes), enforces server-wide
// limits, and authorizes every call of a scoped view ([Service.As]) with a [wisp.Authorizer].
//
// Sessions run in a [Backend]. The in-process backend ([NewInProcess]) runs them inside the manager through package
// session; it suits tests, bridges, and hosts that do not want holder processes.
//
// A realm ([OpenRealm]) is one manager and its sessions, identified by a directory the host chooses. The manager
// holds the realm lock for its whole life; a second manager for the same realm fails with [ErrRealmLocked].
// [Ensure] connects to the realm's manager or starts one.
package service
