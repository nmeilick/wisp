package service_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session"
)

// poll waits until cond holds for the session's status.
func poll(t *testing.T, s wisp.Session, what string, cond func(api.SessionInfo) bool) api.SessionInfo {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		in := status(t, s)
		if cond(in) {
			return in
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened; last status %+v", what, in)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func endedBy(in api.SessionInfo) api.EndedBy {
	if in.Process == nil || in.Process.Exit == nil {
		return ""
	}
	return in.Process.Exit.EndedBy
}

func TestBoxLifecycleShownHeldGuardAndEndWithUnder(t *testing.T) {
	svc := newService(t, nil)
	under := bridge(t, svc, api.Spec{Name: "under"})
	box := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under", Title: "deploy?"}})

	in := status(t, under)
	if in.Over == nil || !slices.Equal(in.Over.Boxes, []api.ID{box.ID()}) {
		t.Fatalf("under's over section %+v, want the box", in.Over)
	}
	b := status(t, box).Over
	if b == nil || b.Under == nil || b.Under.Session != under.ID() || b.Under.Grab != api.GrabPause ||
		b.Under.Backdrop != api.BackdropFrozen || b.Under.Title != "deploy?" || b.Under.Shown {
		t.Fatalf("box's over section %+v", b)
	}
	if _, err := svc.Start(ctxT(t), api.Spec{Transport: api.TransportBridge,
		Over: &api.OverSpec{Session: string(box.ID())}}); code(err) != api.CodeBadRequest {
		t.Fatalf("a box over a box: %v", err)
	}

	_, err := under.Input(ctxT(t), api.Batch{Steps: []api.Step{{Text: "x"}}, Require: api.Require{NoBoxes: true}})
	if e := api.AsError(err); e == nil || e.Code != api.CodeGuard || e.Guard != "no_boxes" {
		t.Fatalf("input with no_boxes under a box: %v", err)
	}

	att, err := box.Attach(ctxT(t), api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctxT(t))
	if r := att.Ready(); r.Session == nil || r.Session.Over == nil || r.Session.Over.Under == nil {
		t.Fatalf("ready frame without the over section: %+v", r.Session)
	}
	poll(t, box, "shown", func(in api.SessionInfo) bool { return in.Over.Under.Shown && !in.Over.Under.Held })
	if _, err := att.Acquire(ctxT(t), api.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	poll(t, box, "held", func(in api.SessionInfo) bool { return in.Over.Under.Held })

	if err := under.Stop(ctxT(t), api.StopOptions{Kill: true}); err != nil {
		t.Fatal(err)
	}
	poll(t, box, "the box ending with its session", func(in api.SessionInfo) bool { return endedBy(in) == api.EndedByUnder })
	poll(t, under, "the box leaving", func(in api.SessionInfo) bool { return len(in.Over.Boxes) == 0 })
	if _, err := svc.Start(ctxT(t), api.Spec{Transport: api.TransportBridge,
		Over: &api.OverSpec{Session: "under"}}); code(err) != api.CodeEnded {
		t.Fatalf("a box over an ended session: %v", err)
	}
}

func TestUnseenBoxStopsUnlessShownForGrabNever(t *testing.T) {
	svc := newService(t, nil)
	bridge(t, svc, api.Spec{Name: "under"})
	unseen := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under", Unseen: api.Duration(30 * time.Millisecond)}})
	never := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under", Grab: api.GrabNever,
		Unseen: api.Duration(300 * time.Millisecond)}})
	att, err := never.Attach(ctxT(t), api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctxT(t))
	poll(t, unseen, "the unseen stop", func(in api.SessionInfo) bool { return endedBy(in) == api.EndedByUnseen })
	time.Sleep(400 * time.Millisecond)
	if in := status(t, never); endedBy(in) != "" || !in.Over.Under.Shown {
		t.Fatalf("a shown grab-never box stopped: %+v %+v", in.Process, in.Over)
	}
}

func TestBoxStopsWhenItsSessionIsRemovedRunning(t *testing.T) {
	svc := newService(t, nil)
	under := bridge(t, svc, api.Spec{Name: "under"})
	box := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under"}})
	if err := under.Remove(ctxT(t), api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	poll(t, box, "the box ending with its removed session", func(in api.SessionInfo) bool { return endedBy(in) != "" })
}

// restartingBackend lets a second manager of one instance adopt sessions with the IDs the first one started.
type restartingBackend struct {
	service.InProcess
	instance api.ID
	ids      []api.ID
	keep     []*session.Session
}

func (b *restartingBackend) Adopt(ctx context.Context, r service.AdoptRequest) (service.AdoptResult, error) {
	res := service.AdoptResult{Instance: b.instance}
	for i, id := range b.ids {
		cfg := r.Config
		cfg.Spec = api.Spec{Transport: api.TransportBridge}
		cfg.ID, cfg.Number = id, i+1
		s, err := session.New(ctx, cfg)
		if err != nil {
			return res, err
		}
		in, err := s.Status(ctx)
		if err != nil {
			return res, err
		}
		b.keep = append(b.keep, s)
		res.Sessions = append(res.Sessions, service.Adopted{Session: s, Info: in})
	}
	return res, nil
}

func TestBoxRelationSurvivesManagerRestart(t *testing.T) {
	dir := t.TempDir()
	inst, _ := api.NewID(api.KindInstance, nil)
	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}, Backend: &restartingBackend{instance: inst}})
	if err != nil {
		t.Fatal(err)
	}
	under := bridge(t, first, api.Spec{Name: "under"})
	box := bridge(t, first, api.Spec{Over: &api.OverSpec{Session: "under", Title: "deploy?", Grab: api.GrabNow}})
	if _, err := box.Attach(ctxT(t), api.AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	poll(t, box, "shown", func(in api.SessionInfo) bool { return in.Over.Under != nil && in.Over.Under.Shown })
	first.Close()

	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = &restartingBackend{instance: inst, ids: []api.ID{under.ID(), box.ID()}}
	})
	if in := status(t, second.Session(under.ID())); !slices.Equal(in.Over.Boxes, []api.ID{box.ID()}) {
		t.Fatalf("under after the restart %+v", in.Over)
	}
	b := status(t, second.Session(box.ID())).Over.Under
	if b == nil || b.Session != under.ID() || b.Title != "deploy?" || b.Grab != api.GrabNow || !b.Shown {
		t.Fatalf("box after the restart %+v", b)
	}
}

// slowGate is a backend session that takes its time to hear that the boxes over it went.
type slowGate struct{ service.BackendSession }

func (g slowGate) SetBoxed(ctx context.Context, boxed bool) error {
	if !boxed {
		time.Sleep(100 * time.Millisecond)
	}
	return g.BackendSession.(interface {
		SetBoxed(context.Context, bool) error
	}).SetBoxed(ctx, boxed)
}

type slowGateBackend struct{ *service.InProcess }

func (b slowGateBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	s, err := b.InProcess.Start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return slowGate{s}, nil
}

// TestBoxGoneBeforeStopAndRemoveReturn checks that once a box's Stop or Remove returns, a writer that requires no
// boxes takes the role over the session underneath, however long the session takes to hear of it.
func TestBoxGoneBeforeStopAndRemoveReturn(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.Backend = slowGateBackend{service.NewInProcess()} })
	ctx := ctxT(t)
	under := bridge(t, svc, api.Spec{Name: "under"})
	v, err := under.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close(ctx)
	for _, end := range []string{"stop", "remove"} {
		box := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under"}})
		if _, err := v.Acquire(ctx, api.AcquireOptions{RequireNoBoxes: true}); code(err) != api.CodeGuard {
			t.Fatalf("acquire under a box: %v", err)
		}
		if end == "stop" {
			err = box.Stop(ctx, api.StopOptions{Kill: true})
		} else {
			err = box.Remove(ctx, api.RemoveOptions{Force: true})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Acquire(ctx, api.AcquireOptions{RequireNoBoxes: true}); err != nil {
			t.Fatalf("acquire right after the box's %s: %v", end, err)
		}
		if err := v.Release(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
