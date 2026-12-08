package netserve

import (
	"context"
	"net/http"
	"slices"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// AccessPrincipal returns the principal hook for a server whose service decides with package access's tokens and
// roles (the standalone server). A request authenticated by a password, a browser login, or a verified client
// certificate gets the daemon token's authority through the store's internal credential: open sessions with the own
// role, and starting programs. So does a request that Auth.Disabled let through without a credential, which is what
// turning authentication off means. Locked sessions and groups still need their own tokens, and shutdown and
// break-lock stay with the local socket. A request served without a credential for any other reason (discovery, the
// UI's static files) is anonymous and allowed only what is public.
func AccessPrincipal(st *access.Store) PrincipalFunc {
	return func(_ *http.Request, id Identity) (api.Principal, error) {
		p := DefaultPrincipal(id)
		if id.User != "" || id.Login != "" || id.ClientCert != nil || id.AuthDisabled {
			p.Tokens = append(slices.Clone(id.Tokens), st.InternalCredential())
		}
		return p, nil
	}
}

// AccessTokenCheck returns the token check (Config.TokenCheck) of a store. It accepts a request only when every
// presented token is valid (a daemon token, or a token of a locked session or group), so a client cannot hide a
// guess next to a token it holds: every request with a wrong token is refused and counts toward the backoff.
func AccessTokenCheck(st *access.Store) func(ctx context.Context, tokens []string) (bool, error) {
	return func(_ context.Context, tokens []string) (bool, error) {
		for _, t := range tokens {
			if !st.Check([]string{t}) {
				return false, nil
			}
		}
		return len(tokens) > 0, nil
	}
}

// LoginCode issues a browser login code with the URL the browser posts it to, in the form the local socket's
// POST /v1/daemon/login answers (see service.Service.SetLoginIssuer).
func (s *Server) LoginCode(context.Context) (api.LoginCode, error) {
	code, expires, err := s.IssueLogin()
	if err != nil {
		return api.LoginCode{}, err
	}
	return api.LoginCode{Code: code, Expires: expires, URL: s.URL() + LoginPath}, nil
}

// WriteLoginPage writes a page into dir (a private directory) that posts the login code to its URL at once, as
// [Server.WriteLoginFile] does for a code issued elsewhere, such as through the local socket's
// POST /v1/daemon/login. The file is mode 0600; opening it in a browser logs the browser in.
func WriteLoginPage(dir string, c api.LoginCode) (string, error) {
	return writeLoginFile(dir, c.URL, c.Code)
}
