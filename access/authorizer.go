package access

import (
	"context"
	"log/slog"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Authorizer is the standalone server's wisp.Authorizer: tokens and roles over a [Store] (see the package
// documentation for the rules). Create it with [NewAuthorizer].
type Authorizer struct {
	store *Store
	log   *slog.Logger
}

var _ wisp.Authorizer = (*Authorizer)(nil)

// NewAuthorizer returns the authorizer that decides with the store's tokens. A nil logger discards.
func NewAuthorizer(store *Store, log *slog.Logger) *Authorizer {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Authorizer{store: store, log: log}
}

// Store returns the store the authorizer decides with.
func (a *Authorizer) Store() *Store { return a.store }

// Ambient reports whether the principal has the ambient authority of the server's own user: a same-user peer on
// the local socket, or an identity the embedding host vouches for. Ambient principals use open sessions without
// tokens; locked objects still need theirs.
func Ambient(p api.Principal) bool {
	return p.Kind == api.PrincipalLocal || p.Kind == api.PrincipalHost
}

// Authorize decides whether p may perform act on t. Refusals are unauthorized when p has no valid credential for
// the target, so they never reveal whether a locked object exists, and forbidden (with Need for role actions) when
// a valid credential is not enough.
func (a *Authorizer) Authorize(ctx context.Context, p api.Principal, act api.Action, t api.Target) error {
	switch {
	case act == api.ActionDiscover, p.Kind == api.PrincipalSystem:
		return nil
	case p.Kind == api.PrincipalSelf && act == api.ActionSelf:
		return nil
	case p.Kind == api.PrincipalSelf:
		return api.Errorf(api.CodeForbidden, "a self credential reaches only its own session's self endpoint")
	case act == api.ActionSelf:
		return api.Errorf(api.CodeForbidden, "only a self credential reaches the self endpoint")
	case !Ambient(p) && p.Kind != api.PrincipalRemote:
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	}
	if act == api.ActionPersonInput {
		return a.personInput(ctx, p, t)
	}
	ambient := Ambient(p)
	presented := hashes(p.Tokens)

	if act == api.ActionDaemonAdmin || act == api.ActionBreakLock {
		if ambient {
			return nil
		}
		return a.refuse(p, presented, act, "only the server's own user on its local socket may do this")
	}

	daemonRole, daemon := a.store.role(Daemon(), presented)
	obj, locked := a.store.LockOf(t)
	need, granted := act.Role()
	if !granted {
		// spawn, record.file, group.define, daemon.read: authority over the server itself, and on a locked target
		// also one of its own tokens.
		if !ambient && daemonRole != api.RoleOwn {
			return a.refuse(p, presented, act, "this needs the server's local socket or the daemon token")
		}
		if locked {
			return a.need(obj, presented, api.RoleOwn)
		}
		return nil
	}
	if locked {
		if err := a.need(obj, presented, need); err != nil {
			return err
		}
		if act == api.ActionMeta {
			role, _ := a.store.role(obj, presented)
			return metaAllowed(role, a.store.SuggestMeta(obj), t.Key)
		}
		return nil
	}
	switch {
	case ambient:
		return nil
	case daemon && daemonRole.Includes(need) && act == api.ActionMeta:
		return metaAllowed(daemonRole, nil, t.Key)
	case daemon && daemonRole.Includes(need):
		return nil
	case daemon:
		return needRole(need)
	}
	return api.Errorf(api.CodeUnauthorized, "no valid credential")
}

// metaAllowed limits a token below operate to the meta keys its lock allows suggest tokens to write.
func metaAllowed(role api.Role, allow []string, key string) error {
	if role.Includes(api.RoleOperate) || api.SuggestMetaAllows(allow, key) {
		return nil
	}
	return needRole(api.RoleOperate)
}

// personInput allows input that counts as a person's to whoever may input, unless only tokens marked as an
// assistant's give them that right.
func (a *Authorizer) personInput(ctx context.Context, p api.Principal, t api.Target) error {
	if err := a.Authorize(ctx, p, api.ActionInput, t); err != nil {
		return err
	}
	presented := hashes(p.Tokens)
	obj, locked := a.store.LockOf(t)
	if !locked {
		if Ambient(p) {
			return nil
		}
		obj = Daemon()
	}
	if r, ok := a.store.personRole(obj, presented); ok && r.Includes(api.RoleOperate) {
		return nil
	}
	return api.Errorf(api.CodeForbidden, "the token is marked as an assistant's, so its input counts as an assistant's")
}

// need checks that a presented token of the locked object grants role.
func (a *Authorizer) need(obj Object, presented []Hash, role api.Role) error {
	got, ok := a.store.role(obj, presented)
	if !ok {
		// The same text as every other refusal for a missing credential, so it tells nothing about the object.
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	}
	if !got.Includes(role) {
		return needRole(role)
	}
	return nil
}

// refuse is the refusal of an action no role grants: forbidden when the principal holds any valid token, else
// unauthorized.
func (a *Authorizer) refuse(p api.Principal, presented []Hash, act api.Action, msg string) error {
	if len(presented) > 0 && a.store.check(presented) {
		a.log.Debug("refused an action no role grants", "principal", p, "action", act)
		return api.Errorf(api.CodeForbidden, "%s", msg)
	}
	return api.Errorf(api.CodeUnauthorized, "no valid credential")
}

// needRole is the refusal of a valid token whose role is too low.
func needRole(r api.Role) error {
	e := api.Errorf(api.CodeForbidden, "this needs a token with role %s", r)
	e.Need = r
	return e
}
