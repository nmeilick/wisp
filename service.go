package wisp

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Service is a set of sessions: the in-process session registry, the manager of holder-backed sessions, or a
// remote server reached through a client. Host code and the command-line interface use the same interface for all
// of them.
//
// Rules for every method of Service, Session, and the streams:
//
//   - A context cancels the call; it never bounds the work the call starts. A session lives on after the context
//     that started it ends, and a wait whose timeout passes returns a result with outcome timeout, not an error.
//   - Failures are *api.Error values (use api.AsError), with the classes and codes of the wire API. A canceled
//     context gives the context's error instead.
//   - References resolve once. Start returns a session by ID, Resolve turns a reference into an ID, and every later
//     call acts on that ID even if a name moves to another session.
//   - Every request is validated with the api types' Validate methods against the service's limits before anything
//     happens.
//   - A scoped service (see [Scoper]) checks every call with its Authorizer; requests that would show a session the
//     principal may not see fail as if the session did not exist.
type Service interface {
	// Discover returns the version, features, instance ID, listener kind, and limits.
	Discover(ctx context.Context) (api.Discovery, error)

	// Start starts a session from the spec and returns it once its program runs (or, for leases and bridges, once it
	// is pending). With IfExistsKeep and a running session of that name, it returns that session unchanged.
	Start(ctx context.Context, spec api.Spec) (Session, error)

	// Session returns the session with the ID without checking that it exists; operations on a missing session fail
	// with no_session. It never blocks.
	Session(id api.ID) Session

	// Resolve turns a session reference (an ID, a number, or a name; see api.ParseRef) into the ID of the session it
	// names at this moment.
	Resolve(ctx context.Context, ref string) (api.ID, error)

	// List returns the full status of every session the filter matches, ordered by number.
	List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error)

	// Events opens an events stream: a snapshot of matching sessions as upserts, a synced frame, then changes as
	// they happen.
	Events(ctx context.Context, f api.EventFilter) (EventStream, error)

	// Groups lists the groups.
	Groups(ctx context.Context) ([]api.GroupInfo, error)

	// Group returns one group; a group exists while it has a spec or sessions.
	Group(ctx context.Context, name string) (api.GroupInfo, error)

	// PutGroup declares a group, creating it or making an existing group match the spec (see api.GroupSpec).
	PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error)

	// DeleteGroup removes a group and its sessions; running members need Force.
	DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error

	// Topics opens a group's topics stream in the given role.
	Topics(ctx context.Context, group string, o api.TopicOptions) (TopicStream, error)

	// Daemon returns diagnostics of the managing process.
	Daemon(ctx context.Context) (api.DaemonInfo, error)
}

// Scoper is implemented by services that can act on behalf of a principal: As returns a view of the same sessions in
// which every operation is authorized for p. A service that serves a public API holds only scoped views; the unscoped
// service is reachable only as As(System()), for trusted code inside the host.
type Scoper interface {
	As(p api.Principal) Service
}

// System returns the principal of trusted code inside the host process, which is allowed everything. It is never a
// default: code passes it explicitly, so every unrestricted call is visible at its call site.
func System() api.Principal { return api.Principal{Kind: api.PrincipalSystem} }

// Authorizer decides whether a principal may perform an action on a target. A scoped service calls it for every
// operation, and for every session a list or events stream would show.
//
// Authorize returns nil to allow, or an *api.Error to refuse: unauthorized when the principal has no credential for
// the target (the error must not reveal whether the target exists), and forbidden with Need set when a valid
// credential's role is too low. discover is allowed to everyone, and self only to the self credential of the target
// session. The other actions for which api.Action.Role reports no role (spawn, record.file, group.define, and the
// daemon actions) must only be allowed to principals with authority over the server itself.
// Authorize must be safe for concurrent use and should not block; it runs on every request.
type Authorizer interface {
	Authorize(ctx context.Context, p api.Principal, a api.Action, t api.Target) error
}

// AuthorizerFunc adapts a function to the Authorizer interface.
type AuthorizerFunc func(ctx context.Context, p api.Principal, a api.Action, t api.Target) error

// Authorize calls f.
func (f AuthorizerFunc) Authorize(ctx context.Context, p api.Principal, a api.Action, t api.Target) error {
	return f(ctx, p, a, t)
}
