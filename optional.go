package wisp

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Optional interfaces. The wire server (package httpapi) serves the operations below when the service, scoped
// service, or session implements them, and answers unsupported otherwise; the remote client (package client)
// implements all of them.

// Shutdowner is implemented by services that can shut their server down: the standalone manager behind
// POST /v1/daemon/shutdown. It is authorized as api.ActionDaemonAdmin.
type Shutdowner interface {
	Shutdown(ctx context.Context, r api.ShutdownRequest) error
}

// SessionUpgrader is implemented by services whose sessions' holders can move to the binary new holders start from
// without ending (architecture section 5.3), behind POST /v1/daemon/upgrade. It is authorized as api.ActionDaemonAdmin. The
// upgrade stops at the first holder that fails or falls back, so a bad binary reaches at most one session.
type SessionUpgrader interface {
	UpgradeSessions(ctx context.Context) ([]api.SessionUpgrade, error)
}

// Selfer is implemented by a service scoped to a self principal (api.PrincipalSelf, whose Tokens hold the self
// credential), behind GET and PATCH /v1/self (docs/embedding.md E10). Both act on the session the credential
// belongs to; a credential that belongs to no session fails with unauthorized.
type Selfer interface {
	// Self returns the credential's own session object.
	Self(ctx context.Context) (api.SessionInfo, error)
	// PatchSelf sets meta keys from the session's Policy.SelfMeta and the attention flag; any other key fails
	// with forbidden (see api.SelfPatch.Validate).
	PatchSelf(ctx context.Context, p api.SelfPatch) (api.SessionInfo, error)
}

// TokenKeeper is implemented by sessions that hold tokens (feature locks), behind {S}/tokens. Every method is
// authorized as api.ActionTokens.
type TokenKeeper interface {
	// Tokens lists the session's tokens, without secrets.
	Tokens(ctx context.Context) ([]api.TokenInfo, error)
	// AddToken adds a token; a label in use fails with exists.
	AddToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error)
	// DeleteToken removes a token; streams opened with it end with reason revoked.
	DeleteToken(ctx context.Context, label string) error
}

// Locker is implemented by sessions that can be locked after they started and unlocked (feature locks), behind
// PUT and DELETE {S}/lock. Both are authorized as api.ActionTokens.
type Locker interface {
	// Lock locks an open session with the spec's tokens and returns the locked session object. Every stream open
	// on the session ends with reason revoked unless one of the new tokens opened it, and its recording and alerts
	// are removed, since nobody can tell who set them up. A locked session fails with locked; group members,
	// leased sessions, and bridges cannot be locked this way.
	Lock(ctx context.Context, spec api.LockSpec) (api.SessionInfo, error)
	// Unlock removes the session's lock and every one of its tokens.
	Unlock(ctx context.Context) (api.SessionInfo, error)
}

// DaemonTokenKeeper is implemented by services that hold daemon tokens (feature locks), behind /v1/daemon/tokens.
// Every method is authorized as api.ActionDaemonAdmin, so only the server's own user manages them. A daemon token
// has its role on every open session, never on a locked one; with the own role it also starts programs.
type DaemonTokenKeeper interface {
	DaemonTokens(ctx context.Context) ([]api.TokenInfo, error)
	AddDaemonToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error)
	// DeleteDaemonToken removes a daemon token; streams that needed it end with reason revoked.
	DeleteDaemonToken(ctx context.Context, label string) error
}

// LoginIssuer is implemented by services that hand out browser login codes for a network listener, behind
// POST /v1/daemon/login. It is authorized as api.ActionDaemonAdmin, so only the server's own user gets a code.
type LoginIssuer interface {
	IssueLogin(ctx context.Context) (api.LoginCode, error)
}

// Creator is implemented by services that report whether a start or a group declaration created something, which
// decides between 201 and 200 on POST /v1/sessions and PUT /v1/groups/{g}. A service without it answers 201 for
// every start that is not IfExistsKeep and guesses the rest from timestamps.
type Creator interface {
	// StartCreated is Start, and reports false when IfExistsKeep returned a running session instead.
	StartCreated(ctx context.Context, spec api.Spec) (Session, bool, error)
	// PutGroupCreated is PutGroup, and reports whether the group did not exist before.
	PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error)
}

// PolicyReducer is implemented by services that can lower a group's policy without its full declaration, behind
// PATCH /v1/groups/{g}/policy. Each set field of the policy replaces the group's value if it allows no more than
// that value; a field that would raise the policy fails the whole call with refused and changes nothing. It is
// authorized as api.ActionControl on the group.
type PolicyReducer interface {
	ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error)
}
