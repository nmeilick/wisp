package service

import (
	"context"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
)

// Backend runs the manager's sessions. The manager owns the registry, names, numbers, groups, events, limits, and
// authorization; a backend only starts sessions and hands back their handles.
type Backend interface {
	// Start starts a session as cfg describes. cfg is complete: the manager has filled the ID, number, limits,
	// session defaults, the Sink for the session's events, and the Admit hook for its streams. The session lives on
	// after ctx ends; ctx bounds only the start.
	Start(ctx context.Context, cfg session.Config) (BackendSession, error)

	// Close releases the backend when the manager ends. With stop, every session's program is ended; otherwise a
	// backend whose sessions survive the manager (holders) leaves them running for the next manager.
	Close(ctx context.Context, stop bool) error
}

// BackendSession is a session as a backend runs it.
type BackendSession interface {
	wisp.Session

	// StopWith is Stop with the end cause the exit reports, for stops the manager makes for its own reasons
	// (replace, shutdown).
	StopWith(ctx context.Context, o api.StopOptions, reason api.EndedBy) error

	// Close releases the manager's hold on the session. In-process sessions end at once; holder-backed sessions keep
	// running.
	Close() error
}

// InProcess is the backend that runs sessions inside the manager's own process through package session. Its
// sessions end with the manager.
type InProcess struct{}

// NewInProcess returns the in-process backend.
func NewInProcess() *InProcess { return &InProcess{} }

// Start starts an in-process session.
func (*InProcess) Start(ctx context.Context, cfg session.Config) (BackendSession, error) {
	s, err := session.New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Close does nothing: the manager closes its in-process sessions itself.
func (*InProcess) Close(context.Context, bool) error { return nil }

// Adopter is implemented by backends whose sessions outlive a manager (holders). New calls Adopt once, after it took
// the realm lock and before it serves anything, so a crash and a planned restart take the same path.
type Adopter interface {
	// Adopt finds the sessions that still run in the realm, takes them over, and returns them. Sessions it cannot
	// take over are left alone or cleaned up as the backend sees fit; only a failure that leaves the realm unusable
	// is an error.
	Adopt(ctx context.Context, r AdoptRequest) (AdoptResult, error)
}

// AdoptRequest carries what adopted sessions need from the manager.
type AdoptRequest struct {
	// Realm is the realm the manager holds; stale endpoints may be removed only while it is held.
	Realm *Realm
	// Config is the template of the manager's session configuration: Logger, Clock, Limits, MaxAttach, Admit, Sink,
	// and the session defaults, as Start would pass them. Adopted sessions report their events to its Sink.
	Config session.Config
	// Version is the manager's version, for the sessions' logs.
	Version string
	// Fenced is called when a newer manager took over one of the sessions: this manager lost the realm and ends.
	Fenced func()
	// AdmitOpen counts a stream that is open already, even beyond the manager's limits (holder.AdoptOptions).
	AdmitOpen func(kind api.StreamKind, role api.AttachRole) (release func())
}

// selfMinter is implemented by backends that derive self credentials themselves, so they survive the manager.
type selfMinter interface {
	SelfCredential(id api.ID) string
}

// memoryReporter is implemented by backends whose sessions use memory outside the manager's process.
type memoryReporter interface {
	Memory() int64
}

// memoryDetailer is implemented by backends that report the memory of each of their processes.
type memoryDetailer interface {
	MemoryDetail() []api.ProcessMemory
}

// compactor is implemented by backends that can return their sessions' unused memory to the system; Compact returns
// the memory they use afterwards.
type compactor interface {
	Compact(ctx context.Context) int64
}

// AdoptResult is what adoption found.
type AdoptResult struct {
	// Instance is the server instance the adopted sessions belong to; empty when nothing was adopted, which starts a
	// fresh instance.
	Instance api.ID
	// Epoch is the highest manager epoch the sessions reported; the new manager runs at Epoch+1.
	Epoch uint64
	// Sessions are the adopted sessions.
	Sessions []Adopted
}

// Adopted is one adopted session with what the registry needs to know about it.
type Adopted struct {
	Session BackendSession
	// Info is the session's status at adoption (ID, number, name, group, member, state).
	Info api.SessionInfo
	// Self is the session's self credential and SelfMeta the meta keys it may set, when the session has one.
	Self     string
	SelfMeta []string
	// Lock is the lock the backend kept for the session (see LockKeeper): its own or its group's, nil when the
	// backend keeps none. It counts only when its revision is higher than the token file's copy of that object (or
	// the file has none, or another adopted session's copy is older); otherwise the manager hands the backend the
	// lock it decided on. A copy that cannot be read comes as a lock without tokens and revision zero, never nil.
	Lock *access.Lock
}
