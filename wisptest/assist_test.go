package wisptest_test

import (
	"context"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// TestSuggestionNeedsAnExistingSession checks that the fake, like the server, keeps a suggestion only on a session
// that exists: a group member that is not there takes none.
func TestSuggestionNeedsAnExistingSession(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	ctx := context.Background()
	s, err := svc.Start(ctx, api.Spec{Group: "pair", Member: "sh", Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		t.Fatal(err)
	}
	set := api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "make test"})}
	if _, err := svc.Resolve(ctx, "pair/nobody"); api.AsError(err) == nil || api.AsError(err).Code != api.CodeNoSession {
		t.Fatalf("resolving a missing member: %v", err)
	}
	if _, err := svc.Session("_snotthere").Patch(ctx, set); api.AsError(err) == nil || api.AsError(err).Code != api.CodeNoSession {
		t.Fatalf("a suggestion for a missing session: %v", err)
	}
	in, err := s.Patch(ctx, set)
	if err != nil || in.Attention.Assistant.Suggestion == nil || in.Attention.Assistant.Suggestion.At.IsZero() {
		t.Fatalf("a suggestion for the member: %+v, %v", in.Attention, err)
	}
}

// TestPauseRefusesAssistants checks that the fake, like the server, refuses a principal that may not type as a
// person while the session's assistants are paused.
func TestPauseRefusesAssistants(t *testing.T) {
	svc := wisptest.New(wisptest.Options{Authorizer: wisp.AuthorizerFunc(
		func(_ context.Context, p api.Principal, a api.Action, _ api.Target) error {
			if p.ID == "assistant" && (a == api.ActionInput || a == api.ActionPersonInput) {
				return api.Errorf(api.CodeForbidden, "no")
			}
			return nil
		})})
	ctx := context.Background()
	s, err := svc.Start(ctx, api.Spec{Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Patch(ctx, api.SessionPatch{Paused: api.Some(true)}); err != nil {
		t.Fatal(err)
	}
	asst := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "assistant"}).Session(s.ID())
	_, err = asst.Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "x"})})
	if e := api.AsError(err); e == nil || e.Code != api.CodePaused {
		t.Fatalf("a suggestion while paused: %v", err)
	}
}
