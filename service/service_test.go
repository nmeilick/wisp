package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

func TestNamesNumbersAndResolve(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	a := bridge(t, svc, api.Spec{Name: "a"})
	b := bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	if n := status(t, a).Number; n != 1 {
		t.Fatalf("first number %d", n)
	}
	if in := status(t, b); in.Number != 2 || in.Name != "g/m" {
		t.Fatalf("second session %+v", in)
	}
	for ref, want := range map[string]api.ID{"1": a.ID(), "a": a.ID(), "g/m": b.ID(), string(b.ID()): b.ID()} {
		if id, err := svc.Resolve(ctx, ref); err != nil || id != want {
			t.Errorf("Resolve(%q) = %s, %v; want %s", ref, id, err, want)
		}
	}
	_, err := svc.Resolve(ctx, "nope")
	wantCode(t, err, api.CodeNoSession)
	_, err = svc.Resolve(ctx, "-bad")
	wantCode(t, err, api.CodeBadRequest)

	if err := a.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	_, err = a.Status(ctx)
	wantCode(t, err, api.CodeNoSession)
	c := bridge(t, svc, api.Spec{Name: "c"})
	if n := status(t, c).Number; n != 1 {
		t.Fatalf("a removed session's number is reused: got %d", n)
	}
}

func TestIfExists(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	first := bridge(t, svc, api.Spec{Name: "x"})

	_, err := svc.Start(ctx, api.Spec{Name: "x", Transport: api.TransportBridge})
	wantCode(t, err, api.CodeExists)

	kept := bridge(t, svc, api.Spec{Name: "x", IfExists: api.IfExistsKeep})
	if kept.ID() != first.ID() {
		t.Fatalf("keep returned %s, want %s", kept.ID(), first.ID())
	}
	suffixed := bridge(t, svc, api.Spec{Name: "x", IfExists: api.IfExistsSuffix})
	if in := status(t, suffixed); in.Name != "x-2" {
		t.Fatalf("suffix named the session %q", in.Name)
	}

	events, err := svc.Events(ctx, api.EventFilter{Sessions: []api.ID{first.ID()}})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close(ctx)
	recv[api.Synced](t, events, nil)

	repl := bridge(t, svc, api.Spec{Name: "x", IfExists: api.IfExistsReplace})
	if repl.ID() == first.ID() {
		t.Fatal("replace kept the old session")
	}
	ended := recv(t, events, func(u api.Upsert) bool {
		return u.Session.Process != nil && u.Session.Process.Exit != nil
	})
	if ended.Session.Process.Exit.EndedBy != api.EndedByReplace {
		t.Fatalf("the replaced session ended by %q", ended.Session.Process.Exit.EndedBy)
	}
	recv(t, events, func(g api.Gone) bool { return g.ID == first.ID() && g.Reason == api.GoneRemoved })
	if id, err := svc.Resolve(ctx, "x"); err != nil || id != repl.ID() {
		t.Fatalf("x resolves to %s, %v", id, err)
	}
}

// TestStartRightAfterStopStartsAgain checks that a start with if_exists keep right after the session of that name
// stopped starts a new session instead of finding the stopped one still running.
func TestStartRightAfterStopStartsAgain(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	spec := api.Spec{Name: "x", IfExists: api.IfExistsKeep, Transport: api.TransportBridge}
	for i := range 100 {
		s, created, err := svc.StartCreated(ctx, spec)
		if err != nil || !created {
			t.Fatalf("start %d after a stop: created %v, %v", i, created, err)
		}
		if err := s.Stop(ctx, api.StopOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRespawnedMemberTakesItsNameBack checks that a group member that gave GROUP/MEMBER up to a newer session of the
// member shows unnamed also to attaches, cannot run beside it, and takes the name back when it runs again after that
// one ended.
func TestRespawnedMemberTakesItsNameBack(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	spec := api.Spec{Group: "g", Member: "m", Program: shellProgram(t)}
	start := func() wisp.Session {
		s, err := svc.Start(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	stop := func(s wisp.Session) {
		if err := s.Stop(ctx, api.StopOptions{Kill: true}); err != nil {
			t.Fatal(err)
		}
	}
	old := start()
	stop(old)
	cur := start()
	a, err := old.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if in := a.Ready().Session; in == nil || in.Name != "" || in.Number != status(t, old).Number {
		t.Fatalf("an attach to the member that gave its name up shows %+v", in)
	}
	_ = a.Close(ctx)
	_, err = old.Respawn(ctx, api.RespawnOptions{})
	wantCode(t, err, api.CodeExists)
	stop(cur)
	if _, err := old.Respawn(ctx, api.RespawnOptions{}); err != nil {
		t.Fatal(err)
	}
	if in := status(t, old); in.Name != "g/m" {
		t.Fatalf("the respawned member is named %q", in.Name)
	}
	if in := status(t, cur); in.Name != "" {
		t.Fatalf("the member that ended keeps the name %q", in.Name)
	}
}

func TestListFilter(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Name: "ci-1", Meta: map[string]string{"k": "v"}})
	bridge(t, svc, api.Spec{Name: "ci-2"})
	bridge(t, svc, api.Spec{Group: "dev", Member: "db"})
	bridge(t, svc, api.Spec{})

	names := func(f api.Filter) []string {
		list, err := svc.List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, in := range list {
			out = append(out, in.Name)
		}
		return out
	}
	for _, c := range []struct {
		f    api.Filter
		want []string
	}{
		{api.Filter{}, []string{"ci-1", "ci-2", "dev/db", ""}},
		{api.Filter{Match: "ci-*"}, []string{"ci-1", "ci-2"}},
		{api.Filter{Match: "*"}, []string{"ci-1", "ci-2"}},
		{api.Filter{Match: "dev/*"}, []string{"dev/db"}},
		{api.Filter{Group: "dev"}, []string{"dev/db"}},
		{api.Filter{Meta: map[string]string{"k": "v"}}, []string{"ci-1"}},
		{api.Filter{State: api.StateEnded}, nil},
		{api.Filter{State: api.StatePending}, []string{"ci-1", "ci-2", "dev/db", ""}},
	} {
		if got := names(c.f); !slices.Equal(got, c.want) {
			t.Errorf("List(%+v) = %q, want %q", c.f, got, c.want)
		}
	}
}

func TestRenameChecksRunningNames(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Name: "taken"})
	b := bridge(t, svc, api.Spec{Name: "b"})
	_, err := b.Patch(ctx, api.SessionPatch{Name: api.Some("taken")})
	wantCode(t, err, api.CodeExists)
	if _, err := b.Patch(ctx, api.SessionPatch{Name: api.Some("free")}); err != nil {
		t.Fatal(err)
	}
	if id, err := svc.Resolve(ctx, "free"); err != nil || id != b.ID() {
		t.Fatalf("free resolves to %s, %v", id, err)
	}
}

func TestEventsSnapshotChangesAndCursors(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	a := bridge(t, svc, api.Spec{Name: "a"})

	es, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	first := recv[api.Upsert](t, es, nil)
	if first.ID != a.ID() || len(first.Sections) != len(api.Sections()) || first.Session.Process == nil {
		t.Fatalf("snapshot upsert %+v", first)
	}
	synced := recv[api.Synced](t, es, nil)

	if _, err := a.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"k": strp("v")}}); err != nil {
		t.Fatal(err)
	}
	up := recv(t, es, func(u api.Upsert) bool { return u.Session.Meta["k"] == "v" })
	if !slices.Contains(up.Sections, api.SectionTop) {
		t.Fatalf("meta change named %v", up.Sections)
	}
	b := bridge(t, svc, api.Spec{Name: "b"})
	recv(t, es, func(u api.Upsert) bool { return u.ID == b.ID() })
	if err := b.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	gone := recv(t, es, func(g api.Gone) bool { return g.ID == b.ID() })

	// Resuming after the synced cursor replays what happened since, without a snapshot.
	resumed, err := svc.Events(ctx, api.EventFilter{Since: synced.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close(ctx)
	recv[api.Synced](t, resumed, nil)
	recv(t, resumed, func(u api.Upsert) bool { return u.Session.Meta["k"] == "v" })
	g := recv(t, resumed, func(g api.Gone) bool { return g.ID == b.ID() })
	if g.Cursor != gone.Cursor {
		t.Fatalf("the replayed gone has cursor %q, the live one %q", g.Cursor, gone.Cursor)
	}

	// A cursor of another manager gets a resync and a fresh snapshot.
	foreign, err := svc.Events(ctx, api.EventFilter{Since: "_iaaaaaaaaaaaaaaaa.1.5"})
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close(ctx)
	recv[api.Resync](t, foreign, nil)
	recv(t, foreign, func(u api.Upsert) bool { return u.ID == a.ID() })
	recv[api.Synced](t, foreign, nil)
}

func TestEventsResyncWhenBehind(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.EventRing = 4 })
	ctx := ctxT(t)
	es, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	recv[api.Synced](t, es, nil)
	var last wisp.Session
	for range 8 {
		last = bridge(t, svc, api.Spec{})
	}
	rs := recv[api.Resync](t, es, nil)
	if rs.Missed == 0 {
		t.Fatal("resync without a count of missed events")
	}
	recv(t, es, func(u api.Upsert) bool { return u.ID == last.ID() })
	recv[api.Synced](t, es, nil)
}

func TestEventsFilterComesToMatch(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	a := bridge(t, svc, api.Spec{Name: "a"})
	es, err := svc.Events(ctx, api.EventFilter{Meta: map[string]string{"show": "1"},
		Sections: []api.Section{api.SectionAttention}})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	if f := recv[api.Frame](t, es, nil); f.FrameType() != api.TypeSynced {
		t.Fatalf("a session that does not match was shown: %+v", f)
	}
	if _, err := a.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"show": strp("1")}}); err != nil {
		t.Fatal(err)
	}
	up := recv[api.Upsert](t, es, nil)
	if up.ID != a.ID() || !slices.Equal(up.Sections, []api.Section{api.SectionAttention}) ||
		up.Session.Process != nil || up.Session.Attention == nil {
		t.Fatalf("came-to-match upsert %+v", up)
	}
	if _, err := a.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"show": nil}}); err != nil {
		t.Fatal(err)
	}
	g := recv[api.Gone](t, es, nil)
	if g.ID != a.ID() || g.Reason != api.GoneUnmatched {
		t.Fatalf("gone %+v", g)
	}
}

// denyAll allows only discovery and seeing sessions of group "pub".
func denyAll(_ context.Context, p api.Principal, a api.Action, tg api.Target) error {
	if a == api.ActionDiscover || (a == api.ActionStatus && tg.Group == "pub") {
		return nil
	}
	return api.Errorf(api.CodeUnauthorized, "denied")
}

func TestScopedViewAuthorizesEveryCall(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.Authorizer = wisp.AuthorizerFunc(denyAll) })
	ctx := ctxT(t)
	hidden := bridge(t, svc, api.Spec{Name: "hidden"})
	pub := bridge(t, svc, api.Spec{Group: "pub", Member: "m"})
	v := svc.As(api.Principal{Kind: api.PrincipalRemote, ID: "tester"})

	_, err := v.Start(ctx, api.Spec{Transport: api.TransportBridge})
	wantCode(t, err, api.CodeUnauthorized)
	list, err := v.List(ctx, api.Filter{})
	if err != nil || len(list) != 1 || list[0].ID != pub.ID() {
		t.Fatalf("List = %+v, %v; want only the pub session", list, err)
	}
	_, err = v.Resolve(ctx, "hidden")
	wantCode(t, err, api.CodeUnauthorized)
	_, err = v.Session(hidden.ID()).Status(ctx)
	wantCode(t, err, api.CodeUnauthorized)
	if _, err := v.Session(pub.ID()).Status(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = v.Session(pub.ID()).Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	err = v.Session(pub.ID()).Remove(ctx, api.RemoveOptions{Force: true})
	wantCode(t, err, api.CodeUnauthorized)
	_, err = v.Daemon(ctx)
	wantCode(t, err, api.CodeUnauthorized)
	err = v.(interface {
		Shutdown(context.Context, api.ShutdownRequest) error
	}).Shutdown(ctx, api.ShutdownRequest{})
	wantCode(t, err, api.CodeUnauthorized)

	es, err := v.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	if up := recv[api.Upsert](t, es, nil); up.ID != pub.ID() {
		t.Fatalf("the events stream showed %s", up.ID)
	}
	recv[api.Synced](t, es, nil)

	// The system view is not restricted.
	if _, err := svc.As(wisp.System()).Session(hidden.ID()).Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatal(err)
	}
}

func TestLimits(t *testing.T) {
	svc := newService(t, func(c *service.Config) {
		c.MaxSessions, c.MaxBridges, c.MaxViewers = 3, 2, 1
	})
	ctx := ctxT(t)
	a := bridge(t, svc, api.Spec{})
	bridge(t, svc, api.Spec{})
	_, err := svc.Start(ctx, api.Spec{Transport: api.TransportBridge})
	wantCode(t, err, api.CodeBridgeLimit)

	at, err := a.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer at.Close(ctx)
	_, err = a.Attach(ctx, api.AttachOptions{Role: api.RolePreview})
	wantCode(t, err, api.CodeViewerLimit)
	d, err := svc.Daemon(ctx)
	if err != nil || d.Streams.Attach != 1 || d.Sessions.Pending != 2 || d.Memory.Used <= 0 {
		t.Fatalf("Daemon = %+v, %v", d, err)
	}
}

func TestShutdownIfIdle(t *testing.T) {
	s, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	ctx := ctxT(t)
	b := bridge(t, s, api.Spec{})
	wantCode(t, s.Shutdown(ctx, api.ShutdownRequest{IfIdle: true}), api.CodeBusy)
	if err := b.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(ctx, api.ShutdownRequest{IfIdle: true}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, err = s.Start(ctx, api.Spec{Transport: api.TransportBridge})
	wantCode(t, err, api.CodeClosed)
}

func TestRealmLockedNamesTheRealm(t *testing.T) {
	dir := t.TempDir()
	r, err := service.OpenRealm(service.RealmDirs{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = service.New(service.Config{Realm: service.RealmDirs{Dir: dir}})
	locked, ok := errors.AsType[*service.ErrRealmLocked](err)
	if !ok || locked.Dir != r.Dirs().Dir || !errors.Is(err, api.CodeRealmLocked) {
		t.Fatalf("second manager: %v", err)
	}
	if e := api.AsError(err); e.Class != api.ClassConflict {
		t.Fatalf("class %s", e.Class)
	}
}

func TestEventsResumeSeesRemovalOfKnownSession(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	a := bridge(t, svc, api.Spec{Name: "a"})
	es, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	synced := recv[api.Synced](t, es, nil)
	es.Close(ctx)
	if err := a.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	resumed, err := svc.Events(ctx, api.EventFilter{Since: synced.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close(ctx)
	recv(t, resumed, func(g api.Gone) bool { return g.ID == a.ID() && g.Reason == api.GoneRemoved })
}

func TestPutGroupRemovingSessionsNeedsRemove(t *testing.T) {
	svc := newService(t, func(c *service.Config) {
		c.Authorizer = wisp.AuthorizerFunc(func(_ context.Context, _ api.Principal, a api.Action, _ api.Target) error {
			if a == api.ActionRemove {
				return api.Errorf(api.CodeForbidden, "no")
			}
			return nil
		})
	})
	ctx := ctxT(t)
	m := bridge(t, svc, api.Spec{Group: "adhoc", Member: "m"})
	v := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "h"})
	_, err := v.PutGroup(ctx, "adhoc", api.GroupSpec{})
	wantCode(t, err, api.CodeForbidden)
	if _, err := m.Status(ctx); err != nil {
		t.Fatalf("the member is gone: %v", err)
	}
}

// stallingBackend starts sessions whose Status hangs until its context ends once stall is set, as a holder that
// stopped answering would.
type stallingBackend struct {
	service.InProcess
	target  api.ID // the session that stalls, set before stall
	stall   atomic.Bool
	stalled chan struct{}
}

type stallingSession struct {
	service.BackendSession
	id api.ID
	b  *stallingBackend
}

func (b *stallingBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	s, err := b.InProcess.Start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return stallingSession{s, cfg.ID, b}, nil
}

func (s stallingSession) Status(ctx context.Context) (api.SessionInfo, error) {
	if s.b.stall.Load() && s.id == s.b.target && s.b.stall.CompareAndSwap(true, false) {
		close(s.b.stalled)
		<-ctx.Done()
		return api.SessionInfo{}, ctx.Err()
	}
	return s.BackendSession.Status(ctx)
}

// A session that stops answering holds up the events of other sessions only until the pump's status call times
// out.
func TestHungSessionDoesNotStallEvents(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_800_000_000, 0))
	be := &stallingBackend{stalled: make(chan struct{})}
	svc := newService(t, func(c *service.Config) {
		c.Clock = clock
		c.Backend = be
	})
	ctx := ctxT(t)
	hung := bridge(t, svc, api.Spec{Name: "hung"})
	other := bridge(t, svc, api.Spec{Name: "other"})
	es, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	recv[api.Synced](t, es, nil)
	clock.Advance(time.Minute) // past the coalescing interval of the starts
	be.target = hung.ID()
	be.stall.Store(true)
	if _, err := hung.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"k": strp("1")}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-be.stalled:
	case <-ctx.Done():
		t.Fatal("the pump never asked the hung session")
	}
	if _, err := other.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"k": strp("2")}}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(5 * time.Second)
	recv(t, es, func(u api.Upsert) bool { return u.ID == other.ID() && u.Session.Meta["k"] == "2" })
}

// noEndBackend starts sessions whose status records no end time, as old kept files do.
type noEndBackend struct{ service.InProcess }

type noEndSession struct{ service.BackendSession }

func (b *noEndBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	s, err := b.InProcess.Start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return noEndSession{s}, nil
}

func (s noEndSession) Status(ctx context.Context) (api.SessionInfo, error) {
	in, err := s.BackendSession.Status(ctx)
	if in.Process != nil {
		p := *in.Process
		p.Ended = time.Time{}
		in.Process = &p
	}
	return in, err
}

// An ended session without a recorded end time expires the retention after the manager first saw it ended.
func TestAnEndedSessionWithoutAnEndTimeExpiresFromWhenItWasSeen(t *testing.T) {
	clock := sessiontest.NewClock(time.Unix(1_800_000_000, 0))
	svc := newService(t, func(c *service.Config) {
		c.Clock, c.Backend, c.EndedRetention = clock, &noEndBackend{}, time.Hour
	})
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, api.StopOptions{Kill: true}); err != nil {
		t.Fatal(err)
	}
	poll(t, s, "the end", func(in api.SessionInfo) bool { return in.Process.State != api.StateRunning })
	clock.Advance(time.Hour - time.Second)
	service.ExpireEnded(svc)
	if _, err := s.Status(ctx); err != nil {
		t.Fatalf("removed before its retention: %v", err)
	}
	clock.Advance(time.Second)
	service.ExpireEnded(svc)
	_, err = s.Status(ctx)
	wantCode(t, err, api.CodeNoSession)
}

// Discovery lists trace recordings, the optional command frames, and, once a network side is attached, network.
func TestDiscoveryListsTraceFramesAndNetwork(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	d, err := svc.Discover(ctx)
	if err != nil || !hasFeature(d, api.FeatureTrace) || hasFeature(d, api.FeatureNetwork) ||
		!slices.Contains(d.Frames, api.TypeCommand) {
		t.Fatalf("discovery %+v, %v", d, err)
	}
	svc.SetLoginIssuer(func(context.Context) (api.LoginCode, error) { return api.LoginCode{}, nil })
	if d, err := svc.Discover(ctx); err != nil || !hasFeature(d, api.FeatureNetwork) {
		t.Fatalf("discovery with a network side %+v, %v", d.Features, err)
	}
}

// TestForcedRemoveReportsTheExitBeforeGone checks that events streams learn how a running session ended when it is
// removed with force, before its gone.
func TestForcedRemoveReportsTheExitBeforeGone(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	es, err := svc.Events(ctx, api.EventFilter{Sessions: []api.ID{s.ID()}})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	recv[api.Synced](t, es, nil)
	if err := s.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	var ended *api.ProcessInfo
	for {
		f, err := es.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if u, ok := f.(api.Upsert); ok && u.Session.Process != nil && u.Session.Process.State == api.StateEnded {
			ended = u.Session.Process
		}
		if _, ok := f.(api.Gone); ok {
			break
		}
	}
	if ended == nil || ended.Exit == nil || ended.Exit.EndedBy != api.EndedByStop {
		t.Fatalf("the gone came without the exit before it: %+v", ended)
	}
}

// TestLiveRetentionStaysWithinItsCaps opens two live recording streams whose retention together would pass the
// total cap: the second keeps only the plain attach queue and reports a gap where the first loses nothing, and once
// the first ends a new stream gets its retention back. (The system principal is held only to the total; the
// per-principal key has its own test.)
func TestLiveRetentionStaysWithinItsCaps(t *testing.T) {
	svc := newService(t, func(c *service.Config) {
		c.LiveRetainTotal = 3 << 20
		c.Session.LiveRetainBytes = 2 << 20
	})
	ctx := ctxT(t)
	s := bridge(t, svc, api.Spec{Name: "b"})
	feed, err := s.Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Close(ctx)
	live := func() wisp.Attachment {
		a, err := s.Attach(ctx, api.AttachOptions{Role: api.RolePreview, Timestamps: true})
		if err != nil {
			t.Fatal(err)
		}
		recv[api.Reset](t, a, nil)
		return a
	}
	chunk := []byte(strings.Repeat("x", 64<<10))
	write := func() uint64 {
		var end uint64
		for range 24 { // 1.5 MiB: more than the plain queue, less than a full retention
			if err := feed.Send(ctx, api.Output{Data: chunk}); err != nil {
				t.Fatal(err)
			}
		}
		in := status(t, s)
		if in.Activity != nil {
			end = in.Activity.Offset
		}
		return end
	}
	// gapped reads a stream up to offset end and reports whether it saw a gap.
	gapped := func(a wisp.Attachment, end uint64) bool {
		gap := false
		recv(t, a, func(f api.Frame) bool {
			switch f := f.(type) {
			case api.Gap:
				gap = true
			case api.Output:
				return f.Offset == end
			case api.Reset:
				return f.Offset == end
			}
			return false
		})
		return gap
	}
	first, second := live(), live()
	end := write()
	if gapped(first, end) || !gapped(second, end) {
		t.Fatal("the first stream should keep everything and the second, past the cap, report a gap")
	}
	first.Close(ctx)
	second.Close(ctx)
	third := live()
	defer third.Close(ctx)
	if end := write(); gapped(third, end) {
		t.Fatal("a stream opened after the others ended did not get its retention back")
	}
}

// TestRetainShareKeyIgnoresGuesses checks that made-up tokens and other processes of the same local user do not
// open a new retention share.
func TestRetainShareKeyIgnoresGuesses(t *testing.T) {
	svc := newService(t, nil)
	local := api.Principal{Kind: api.PrincipalLocal, ID: "uid:1000 pid:10"}
	key := service.RetainKey(svc, local)
	other := local
	other.ID = "uid:1000 pid:11"
	guess := local
	guess.Tokens = []string{"wisp-tok-made-up"}
	if service.RetainKey(svc, other) != key || service.RetainKey(svc, guess) != key {
		t.Fatal("another process or a made-up token opened a new share")
	}
	if service.RetainKey(svc, api.Principal{Kind: api.PrincipalLocal, ID: "uid:1001 pid:10"}) == key {
		t.Fatal("two users share one retention share")
	}
}

// TestRetainShareKeyKeepsSessionsApart checks that the programs of two sessions, each with its own self credential,
// get shares of their own.
func TestRetainShareKeyKeepsSessionsApart(t *testing.T) {
	svc := newService(t, nil)
	a := api.Principal{Kind: api.PrincipalSelf, Tokens: []string{"self-a"}}
	b := api.Principal{Kind: api.PrincipalSelf, Tokens: []string{"self-b"}}
	if service.RetainKey(svc, a) == service.RetainKey(svc, b) {
		t.Fatal("two sessions' programs share one retention share")
	}
}

// TestShutdownReleasesStreamGuardsAndRetention leaves live recording streams unread and open across a shutdown and
// checks that the manager drops their guards and gives back their retention anyway.
func TestShutdownReleasesStreamGuardsAndRetention(t *testing.T) {
	svc := newService(t, func(c *service.Config) {
		c.LiveRetainTotal = 64 << 20
		c.Session.LiveRetainBytes = 4 << 20
	})
	ctx := ctxT(t)
	s := bridge(t, svc, api.Spec{Name: "b"})
	live := api.AttachOptions{Role: api.RolePreview, Timestamps: true}
	if _, err := local(svc).Session(s.ID()).Attach(ctx, live); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Session(s.ID()).Attach(ctx, live); err != nil {
		t.Fatal(err)
	}
	if bytes, guards := service.Retained(svc); bytes != 8<<20 || guards != 1 {
		t.Fatalf("before the shutdown: %d bytes retained, %d guards", bytes, guards)
	}
	svc.Close()
	if bytes, guards := service.Retained(svc); bytes != 0 || guards != 0 {
		t.Fatalf("after the shutdown: %d bytes retained, %d guards", bytes, guards)
	}
}
