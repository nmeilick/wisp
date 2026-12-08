package service

import (
	"context"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// SameUser returns the default authorizer. It trusts the principals whose identity the transport already checked to
// be the server's own user or the host itself: system, local (a same-user peer on the ambient socket), and host
// principals may do everything. A self principal may only use its self endpoint, and anonymous principals only
// discovery. Remote principals need tokens, which this authorizer does not know, so they are refused; a host that
// serves token or network listeners supplies its own authorizer.
func SameUser() wisp.Authorizer {
	return wisp.AuthorizerFunc(func(_ context.Context, p api.Principal, a api.Action, _ api.Target) error {
		switch {
		case a == api.ActionDiscover:
			return nil
		case p.Kind == api.PrincipalSystem, p.Kind == api.PrincipalLocal, p.Kind == api.PrincipalHost:
			return nil
		case p.Kind == api.PrincipalSelf && a == api.ActionSelf:
			return nil
		case p.Kind == api.PrincipalSelf:
			return api.Errorf(api.CodeForbidden, "a self credential reaches only its own session's self endpoint")
		default:
			return api.Errorf(api.CodeUnauthorized, "no valid credential")
		}
	})
}
