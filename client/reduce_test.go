package client_test

import (
	"context"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// reducer adds wisp.PolicyReducer to the in-memory service, refusing raises the way the manager does.
type reducer struct {
	wisp.Service
	policy api.GroupPolicy
}

func (r *reducer) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	if p.Type == "free" {
		return api.GroupInfo{}, api.Errorf(api.CodeRefused, "a group's policy can only be lowered here")
	}
	r.policy = p
	return api.GroupInfo{Name: name, Policy: p}, nil
}

func TestReduceGroupCrossesTheWire(t *testing.T) {
	ctx := testCtx(t)
	// Embedding hides the fake's own PolicyReducer.
	plain := serve(t, &struct{ wisp.Service }{wisptest.New(wisptest.Options{})})
	_, err := plain.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "prompt"})
	wantCode(t, err, api.CodeUnsupported)

	svc := &reducer{Service: wisptest.New(wisptest.Options{})}
	c := serve(t, svc)
	g, err := c.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "prompt"})
	if err != nil || g.Name != "g" || g.Policy.Type != "prompt" || svc.policy.Type != "prompt" {
		t.Fatalf("reduce answered %+v, %v; the service got %+v", g, err, svc.policy)
	}
	_, err = c.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "free"})
	wantCode(t, err, api.CodeRefused)
}
