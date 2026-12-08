package netserve_test

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/netserve"
)

// TestAnonymousIdentitiesHaveNoAuthority checks that a request served without a credential (the UI's static files,
// discovery) maps to a principal allowed nothing but discovery, while turning authentication off still grants the
// daemon token's authority.
func TestAnonymousIdentitiesHaveNoAuthority(t *testing.T) {
	st, err := access.Open(access.Options{})
	if err != nil {
		t.Fatal(err)
	}
	az := access.NewAuthorizer(st, nil)
	hook := netserve.AccessPrincipal(st)
	addr := netip.MustParseAddr("192.0.2.7")
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		id    netserve.Identity
		spawn bool
	}{
		{"static UI file", netserve.Identity{Addr: addr, Anonymous: true}, false},
		{"discovery with a token", netserve.Identity{Addr: addr, Anonymous: true, Tokens: []string{st.InternalCredential()}}, false},
		{"authentication off", netserve.Identity{Addr: addr, Anonymous: true, AuthDisabled: true}, true},
		{"browser login", netserve.Identity{Addr: addr, Login: "web"}, true},
	} {
		p, err := hook(httptest.NewRequest("GET", "/index.html", nil), c.id)
		if err != nil {
			t.Fatal(err)
		}
		if !c.spawn && (p.Kind != api.PrincipalAnonymous || len(p.Tokens) != 0) {
			t.Errorf("%s: principal %v with %d tokens, want anonymous without tokens", c.name, p, len(p.Tokens))
		}
		got := az.Authorize(ctx, p, api.ActionSpawn, api.Target{}) == nil
		if got != c.spawn {
			t.Errorf("%s: may start programs %v, want %v", c.name, got, c.spawn)
		}
		if az.Authorize(ctx, p, api.ActionDiscover, api.Target{}) != nil {
			t.Errorf("%s: discovery refused", c.name)
		}
	}
	if p := netserve.DefaultPrincipal(netserve.Identity{Addr: addr, Anonymous: true, Tokens: []string{"x"}}); p.Kind != api.PrincipalAnonymous || len(p.Tokens) != 0 {
		t.Errorf("DefaultPrincipal of an anonymous identity: %v", p)
	}
}

// TestAuthDisabledReachesThePrincipalHook sends a credential-less API request through a listener with
// authentication off and checks that the hook saw it as such and granted the daemon credential.
func TestAuthDisabledReachesThePrincipalHook(t *testing.T) {
	st, err := access.Open(access.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := serve(t, netserve.Config{Auth: netserve.Auth{Disabled: true}, Principal: netserve.AccessPrincipal(st)})
	if resp := f.do(t, "GET", "/v1/sessions", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("a credential-less request with authentication off: %d", resp.StatusCode)
	}
	ps := f.svc.Principals()
	if len(ps) == 0 || !slices.Contains(ps[len(ps)-1].Tokens, st.InternalCredential()) {
		t.Fatalf("the request's principal lacks the daemon credential: %v", ps)
	}
}
