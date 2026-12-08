package session_test

import (
	"context"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// TestRequireNoBoxesIsCheckedWithTheRole checks that a session told of a box refuses a writer that requires no
// boxes, on attach and on acquire, while the writer that already holds the role keeps it.
func TestRequireNoBoxesIsCheckedWithTheRole(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	ctx := context.Background()
	w, err := p.Session.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, RequireNoBoxes: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close(ctx)
	if err := p.Session.SetBoxed(ctx, true); err != nil {
		t.Fatal(err)
	}
	wantGuard := func(err error) {
		t.Helper()
		if e := api.AsError(err); e == nil || e.Code != api.CodeGuard || e.Guard != "no_boxes" {
			t.Fatalf("got %v, want guard no_boxes", err)
		}
	}
	_, err = p.Session.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Force: true, RequireNoBoxes: true})
	wantGuard(err)
	v, err := p.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close(ctx)
	_, err = v.Acquire(ctx, api.AcquireOptions{Force: true, RequireNoBoxes: true})
	wantGuard(err)
	in, err := p.Session.Status(ctx)
	if err != nil || in.Clients == nil || in.Clients.Writer == nil || in.Clients.Writer.ID != w.Ready().Client {
		t.Fatalf("the writer lost its role: %+v, %v", in.Clients, err)
	}
	if err := p.Session.SetBoxed(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Acquire(ctx, api.AcquireOptions{Force: true, RequireNoBoxes: true}); err != nil {
		t.Fatalf("acquire after the box went: %v", err)
	}
}
