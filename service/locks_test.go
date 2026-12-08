package service_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/stream"
)

func newSecret(t *testing.T) string {
	t.Helper()
	s, err := api.NewToken(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func lockOf(tokens ...api.TokenSpec) *api.LockSpec { return &api.LockSpec{Tokens: tokens} }

func tok(label string, role api.Role, secret string) api.TokenSpec {
	return api.TokenSpec{Label: label, Role: role, Secret: secret}
}

func local(svc *service.Service, tokens ...string) wisp.Service {
	return svc.As(api.Principal{Kind: api.PrincipalLocal, ID: "peer", Tokens: tokens})
}

func remote(svc *service.Service, tokens ...string) wisp.Service {
	return svc.As(api.Principal{Kind: api.PrincipalRemote, ID: "client", Tokens: tokens})
}

func wantNeed(t *testing.T, err error, need api.Role) {
	t.Helper()
	if e := api.AsError(err); e == nil || e.Code != api.CodeForbidden || e.Need != need {
		t.Fatalf("got error %v, want forbidden with need %s", err, need)
	}
}

// wantRevoked reads until the stream's end and checks its reason.
func wantRevoked(t *testing.T, st interface {
	Recv(context.Context) (api.Frame, error)
}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		f, err := st.Recv(ctx)
		if err != nil {
			t.Fatalf("waiting for the end: %v", err)
		}
		if e, ok := f.(api.End); ok {
			if e.Reason != api.EndRevoked {
				t.Fatalf("the stream ended with %+v, want revoked", e)
			}
			return
		}
	}
}

func TestLockedSessionNeedsTokens(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own, watch, op := newSecret(t), newSecret(t), newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Name: "safe", Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("w", api.RoleWatch, watch))})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()

	// The server's own user without a token learns only that the session exists and is locked.
	if in := status(t, s); !in.Locked || in.Process != nil || in.Name != "safe" {
		t.Fatalf("keyless status %+v", in)
	}
	if list, err := local(svc).List(ctx, api.Filter{}); err != nil || len(list) != 1 || !list[0].Locked || list[0].Process != nil {
		t.Fatalf("keyless list %+v, %v", list, err)
	}
	_, err = s.Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	// A remote client without a token does not even learn that.
	if list, err := remote(svc).List(ctx, api.Filter{}); err != nil || len(list) != 0 {
		t.Fatalf("remote list %+v, %v", list, err)
	}
	_, err = remote(svc).Resolve(ctx, "safe")
	wantCode(t, err, api.CodeUnauthorized)

	// A watch token views but never types, not even through an attach stream.
	w := remote(svc, watch).Session(id)
	if in := status(t, w); !in.Locked || in.Process == nil {
		t.Fatalf("watcher's status %+v", in)
	}
	if _, err := w.Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatal(err)
	}
	_, err = w.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	wantNeed(t, err, api.RoleOperate)
	_, err = w.Attach(ctx, api.AttachOptions{Role: api.RoleWriter})
	wantNeed(t, err, api.RoleOperate)
	att, err := w.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = att.Acquire(ctx, api.AcquireOptions{})
	wantNeed(t, err, api.RoleOperate)
	wantNeed(t, att.Send(ctx, api.Acquire{ID: 1}), api.RoleOperate)
	wantNeed(t, att.Send(ctx, api.Input{Data: []byte("x")}), api.RoleOperate)
	_, err = w.(wisp.TokenKeeper).Tokens(ctx)
	wantNeed(t, err, api.RoleOwn)

	// The owner manages tokens, and no answer carries a secret.
	tk := local(svc, own).Session(id).(wisp.TokenKeeper)
	if _, err := tk.AddToken(ctx, tok("op", api.RoleOperate, op)); err != nil {
		t.Fatal(err)
	}
	infos, err := tk.Tokens(ctx)
	if err != nil || len(infos) != 3 {
		t.Fatalf("tokens %+v, %v", infos, err)
	}
	data, _ := json.Marshal(infos)
	for _, secret := range []string{own, watch, op} {
		if strings.Contains(string(data), secret) {
			t.Fatal("a token list carries a secret")
		}
	}
	if _, err := remote(svc, op).Session(id).Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}}); err != nil {
		t.Fatalf("operate token typing: %v", err)
	}
	// Removing the watch token ends the stream it opened.
	if err := tk.DeleteToken(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	wantRevoked(t, att)
	_, err = w.Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	wantCode(t, tk.DeleteToken(ctx, "o"), api.CodeLastOwner)

	// Unlocked, the session is open again.
	if in, err := local(svc, own).Session(id).(wisp.Locker).Unlock(ctx); err != nil || in.Locked {
		t.Fatalf("unlock: %+v, %v", in, err)
	}
	if _, err := s.Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatal(err)
	}
	if svc.TokenStore().Locked(access.Session(id)) {
		t.Fatal("the store still has the lock")
	}
}

func TestLockLaterEndsStreamsAndBreakLock(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	s, err := local(svc).Start(ctx, api.Spec{Name: "later", Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	// An end-on-close attach whose access is revoked ends without stopping the session.
	att, err := s.Attach(ctx, api.AttachOptions{EndOnClose: true})
	if err != nil {
		t.Fatal(err)
	}
	own := newSecret(t)
	if in, err := s.(wisp.Locker).Lock(ctx, *lockOf(tok("o", api.RoleOwn, own))); err != nil || !in.Locked {
		t.Fatalf("lock: %+v, %v", in, err)
	}
	wantRevoked(t, att)
	_ = att.Close(ctx)
	ownS := local(svc, own).Session(s.ID())
	if _, err := ownS.Input(ctx, api.Batch{Steps: []api.Step{{Text: "alive\r"}}}); err != nil {
		t.Fatalf("revoking an end-on-close attach stopped the session: %v", err)
	}
	res, err := ownS.Wait(ctx, api.Until{Any: []api.Condition{{Regex: `GOT:alive`}}, Timeout: api.Duration(10 * time.Second)})
	if err != nil || res.Outcome != api.OutcomeMet {
		t.Fatalf("revoking an end-on-close attach stopped the session: %+v, %v", res, err)
	}
	_, err = s.Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	_, err = local(svc, own).Session(s.ID()).(wisp.Locker).Lock(ctx, *lockOf(tok("o", api.RoleOwn, own)))
	wantCode(t, err, api.CodeLocked)

	// The owner keeps watching through events; a break-lock removes the session without its token.
	es, err := local(svc, own).Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	recv[api.Synced](t, es, nil)
	wantCode(t, remote(svc, own).Session(s.ID()).Remove(ctx, api.RemoveOptions{BreakLock: true}), api.CodeForbidden)
	if err := local(svc).Session(s.ID()).Remove(ctx, api.RemoveOptions{BreakLock: true}); err != nil {
		t.Fatal(err)
	}
	if g := recv[api.Gone](t, es, nil); g.ID != s.ID() || g.Reason != api.GoneBroken {
		t.Fatalf("gone %+v", g)
	}
	if svc.TokenStore().Locked(access.Session(s.ID())) {
		t.Fatal("the broken lock stayed in the store")
	}
}

// fakeClock runs timers only when Advance moves the time past them.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c      *fakeClock
	at     time.Time
	f      func()
	active bool
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) stream.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f, active: true}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.at, t.active = t.c.now.Add(d), true
	return was
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *fakeTimer
		for _, t := range c.timers {
			if t.active && !t.at.After(c.now) {
				due = t
				break
			}
		}
		if due != nil {
			due.active = false
		}
		c.mu.Unlock()
		if due == nil {
			return
		}
		due.f()
	}
}

func TestTokenExpiryEndsStreams(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	svc := newService(t, func(c *service.Config) { c.Clock = clock })
	ctx := ctxT(t)
	own, guest := newSecret(t), newSecret(t)
	gi, err := svc.PutGroup(ctx, "pair", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, own),
		api.TokenSpec{Label: "guest", Role: api.RoleWatch, Secret: guest, TTL: api.Duration(time.Hour)})})
	if err != nil || !gi.Locked {
		t.Fatalf("put group: %+v, %v", gi, err)
	}
	m := bridge(t, svc, api.Spec{Group: "pair", Member: "b"})
	g := remote(svc, guest).Session(m.ID())
	att, err := g.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(59 * time.Minute)
	if _, err := g.Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatalf("before expiry: %v", err)
	}
	clock.Advance(time.Minute)
	wantRevoked(t, att)
	_, err = g.Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	// A locked group cannot be declared again without its own token, and an open one cannot be locked later.
	_, err = local(svc).PutGroup(ctx, "pair", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, newSecret(t)))})
	wantCode(t, err, api.CodeUnauthorized)
	if _, err := svc.PutGroup(ctx, "open", api.GroupSpec{}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.PutGroup(ctx, "open", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, own))})
	wantCode(t, err, api.CodeExists)
}

// survivingBackend hands a new manager a session with a known ID, as holders would after a manager restart.
type survivingBackend struct {
	service.InProcess
	id   api.ID
	keep []*session.Session
}

func (b *survivingBackend) Adopt(ctx context.Context, r service.AdoptRequest) (service.AdoptResult, error) {
	cfg := r.Config
	cfg.Spec = api.Spec{Group: "kept", Member: "m", Transport: api.TransportBridge}
	cfg.ID, cfg.Number = b.id, 1
	s, err := session.New(ctx, cfg)
	if err != nil {
		return service.AdoptResult{}, err
	}
	in, err := s.Status(ctx)
	if err != nil {
		return service.AdoptResult{}, err
	}
	b.keep = append(b.keep, s)
	return service.AdoptResult{Sessions: []service.Adopted{{Session: s, Info: in}}}, nil
}

func TestLocksSurviveManagerRestart(t *testing.T) {
	dir := t.TempDir()
	own, watch := newSecret(t), newSecret(t)
	ctx := ctxT(t)

	first, err := service.New(service.Config{Realm: service.RealmDirs{Dir: dir}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutGroup(ctx, "kept", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, own),
		tok("w", api.RoleWatch, watch))}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutGroup(ctx, "gone", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, own))}); err != nil {
		t.Fatal(err)
	}
	m := bridge(t, first, api.Spec{Group: "kept", Member: "m"})
	bridge(t, first, api.Spec{Group: "gone", Member: "m"})
	first.Close()

	be := &survivingBackend{id: m.ID()}
	second := newService(t, func(c *service.Config) {
		c.Realm = service.RealmDirs{Dir: dir}
		c.Backend = be
	})
	if !second.TokenStore().Locked(access.Group("kept")) || second.TokenStore().Locked(access.Group("gone")) {
		t.Fatal("the restarted manager kept the wrong locks")
	}
	if in := status(t, local(second).Session(m.ID())); !in.Locked || in.Process != nil {
		t.Fatalf("keyless status after the restart %+v", in)
	}
	if _, err := remote(second, watch).Session(m.ID()).Screen(ctx, api.ViewSpec{}); err != nil {
		t.Fatalf("watch token after the restart: %v", err)
	}
}

func TestTokenEndpointIgnoresAmbientIdentity(t *testing.T) {
	dirs := service.RealmDirs{Dir: shortDir(t)}
	svc := newService(t, func(c *service.Config) {
		c.Realm = dirs
		c.TokenEndpoint = true
	})
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Name: "open"})
	daemon := newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("d", api.RoleOwn, daemon)); err != nil {
		t.Fatal(err)
	}
	ep := svc.Realm().Dirs().TokenEndpoint()
	dial := func(tokens ...string) *client.Client {
		c, err := client.Dial(ctx, client.Target{Unix: ep.Unix, Pipe: ep.Pipe, Tokens: tokens})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	keyless := dial()
	if d, err := keyless.Discover(ctx); err != nil || d.Listener != api.ListenerToken || !hasFeature(d, api.FeatureLocks) {
		t.Fatalf("discovery %+v, %v", d, err)
	}
	if list, err := keyless.List(ctx, api.Filter{}); err != nil || len(list) != 0 {
		t.Fatalf("keyless list %+v, %v", list, err)
	}
	_, err := keyless.Start(ctx, api.Spec{Transport: api.TransportBridge})
	wantCode(t, err, api.CodeUnauthorized)
	wantCode(t, keyless.Shutdown(ctx, api.ShutdownRequest{}), api.CodeUnauthorized)
	withDaemon := dial(daemon)
	if list, err := withDaemon.List(ctx, api.Filter{}); err != nil || len(list) != 1 {
		t.Fatalf("list with the daemon token: %+v, %v", list, err)
	}
	// Even the daemon token cannot shut the server down or manage daemon tokens from there.
	wantCode(t, withDaemon.Shutdown(ctx, api.ShutdownRequest{}), api.CodeForbidden)
	_, err = withDaemon.DaemonTokens(ctx)
	wantCode(t, err, api.CodeForbidden)
	// Locking and unlocking over the wire.
	s, err := withDaemon.Start(ctx, api.Spec{Name: "wire", Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	own := newSecret(t)
	if in, err := s.(wisp.Locker).Lock(ctx, *lockOf(tok("o", api.RoleOwn, own))); err != nil || !in.Locked {
		t.Fatalf("lock over the wire: %+v, %v", in, err)
	}
	_, err = s.Screen(ctx, api.ViewSpec{})
	wantCode(t, err, api.CodeUnauthorized)
	if in, err := dial(own).Session(s.ID()).(wisp.Locker).Unlock(ctx); err != nil || in.Locked {
		t.Fatalf("unlock over the wire: %+v, %v", in, err)
	}
	if err := svc.DeleteDaemonToken(ctx, "d"); err != nil {
		t.Fatal(err)
	}
	if list, err := withDaemon.List(ctx, api.Filter{}); err != nil || len(list) != 0 {
		t.Fatalf("list after the daemon token was removed: %+v, %v", list, err)
	}
}

func hasFeature(d api.Discovery, f string) bool {
	for _, x := range d.Features {
		if x == f {
			return true
		}
	}
	return false
}

func TestEventsShowStubsAndHideForeignGones(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	sys, err := svc.Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	cursor := recv[api.Synced](t, sys, nil).Cursor
	sys.Close(ctx)

	own := newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Name: "stubbed", Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own))})
	if err != nil {
		t.Fatal(err)
	}
	// A keyless events stream on the local socket shows the locked session as List does: a stub.
	es, err := local(svc).Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close(ctx)
	if u := recv[api.Upsert](t, es, nil); u.ID != s.ID() || !u.Session.Locked || u.Session.Process != nil ||
		u.Session.Name != "stubbed" {
		t.Fatalf("keyless upsert %+v", u)
	}
	if err := local(svc, own).Session(s.ID()).Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}

	// Resumed from a cursor before the session existed, a client without its token never learns its ID; the
	// owner does. Both hold the daemon token, so a later open session marks the end of the replay.
	daemon := newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("d", api.RoleOwn, daemon)); err != nil {
		t.Fatal(err)
	}
	// An open session that comes and goes is no business of a client that holds only another lock's token.
	victim := bridge(t, svc, api.Spec{Name: "victim"})
	if err := victim.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	groupTok := newSecret(t)
	if _, err := svc.PutGroup(ctx, "g", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, groupTok))}); err != nil {
		t.Fatal(err)
	}
	member := bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	marker := bridge(t, svc, api.Spec{Name: "marker"})
	resume := func(p wisp.Service, marker api.ID) []api.ID {
		st, err := p.Events(ctx, api.EventFilter{Since: cursor})
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close(ctx)
		var gone []api.ID
		for {
			f, err := st.Recv(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch f := f.(type) {
			case api.Gone:
				gone = append(gone, f.ID)
			case api.Upsert:
				if f.ID == marker {
					return gone
				}
				if f.ID == s.ID() {
					t.Fatalf("a resumed stream shows a removed locked session: %+v", f)
				}
			}
		}
	}
	if gone := resume(remote(svc, daemon), marker.ID()); len(gone) != 1 || gone[0] != victim.ID() {
		t.Fatalf("a daemon token holder without the lock's token learned: %v", gone)
	}
	if gone := resume(remote(svc, groupTok), member.ID()); len(gone) != 0 {
		t.Fatalf("a client with only another lock's token learned removed sessions: %v", gone)
	}
	if gone := resume(remote(svc, daemon, own), marker.ID()); len(gone) != 2 || !slices.Contains(gone, s.ID()) {
		t.Fatalf("the owner's resumed stream: %v", gone)
	}
}

// keepingBackend starts in-process sessions that record the locks handed to them, like holders keep theirs; while
// gate is set, a KeepLock waits for it to close.
type keepingBackend struct {
	service.InProcess
	mu   sync.Mutex
	last *access.Lock
	gate chan struct{}
	held chan struct{} // a KeepLock waits at the gate
}

type keepingSession struct {
	service.BackendSession
	b *keepingBackend
}

func (b *keepingBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	s, err := b.InProcess.Start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return keepingSession{s, b}, nil
}

func (k keepingSession) KeepLock(ctx context.Context, l *access.Lock) error {
	k.b.mu.Lock()
	gate := k.b.gate
	k.b.gate = nil
	k.b.mu.Unlock()
	if gate != nil {
		close(k.b.held)
		<-gate
	}
	k.b.mu.Lock()
	k.b.last = l
	k.b.mu.Unlock()
	return nil
}

// TestLockPushesKeepOrder holds one token change's push to the backend while a second change happens, and checks
// that the backend ends up with the newer lock.
func TestLockPushesKeepOrder(t *testing.T) {
	be := &keepingBackend{}
	svc := newService(t, func(c *service.Config) { c.Backend = be })
	ctx := ctxT(t)
	own := newSecret(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, own))})
	if err != nil {
		t.Fatal(err)
	}
	tk := local(svc, own).Session(s.ID()).(wisp.TokenKeeper)
	gate := make(chan struct{})
	be.mu.Lock()
	be.gate, be.held = gate, make(chan struct{})
	be.mu.Unlock()
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	a, b := newSecret(t), newSecret(t)
	done := make(chan error, 2)
	go func() { _, err := tk.AddToken(ctx, tok("a", api.RoleWatch, a)); done <- err }()
	select {
	case <-be.held:
	case <-ctx.Done():
		t.Fatal("the first token's push never reached the backend")
	}
	go func() { _, err := tk.AddToken(ctx, tok("b", api.RoleWatch, b)); done <- err }()
	for len(svc.TokenStore().Tokens(access.Session(s.ID()))) < 3 {
		if ctx.Err() != nil {
			t.Fatal("the second token never arrived")
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if be.last == nil || len(be.last.Tokens) != 3 {
		t.Fatalf("the backend kept %+v, want the lock with all three tokens", be.last)
	}
}

func TestStartOverALockedSessionNeedsItsToken(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own, watch := newSecret(t), newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Name: "safe", Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("w", api.RoleWatch, watch))})
	if err != nil {
		t.Fatal(err)
	}
	daemon := newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("d", api.RoleOwn, daemon)); err != nil {
		t.Fatal(err)
	}
	if _, err := remote(svc, daemon).Start(ctx, api.Spec{Name: "open", Program: shellProgram(t)}); err != nil {
		t.Fatalf("the daemon token starts sessions: %v", err)
	}
	spec := api.Spec{Name: "safe", Program: shellProgram(t), IfExists: api.IfExistsReplace}
	// The daemon token may start sessions, but a locked session's own token decides over it.
	for _, as := range []wisp.Service{local(svc), remote(svc), remote(svc, watch), remote(svc, daemon)} {
		if _, err := as.Start(ctx, spec); code(err) != api.CodeUnauthorized && code(err) != api.CodeForbidden {
			t.Fatalf("replace without the lock's token: %v", err)
		}
	}
	keep := spec
	keep.IfExists = api.IfExistsKeep
	if got, err := remote(svc, daemon).Start(ctx, keep); err == nil {
		t.Fatalf("keep without the lock's token handed out the locked session %s", got.ID())
	}
	if in := status(t, local(svc, own).Session(s.ID())); in.Process == nil || in.Process.State != api.StateRunning {
		t.Fatalf("the locked session after the refused starts: %+v", in)
	}
	if _, err := local(svc, own).Start(ctx, spec); err != nil {
		t.Fatalf("replace with the own token: %v", err)
	}
}

// copiesBackend hands a new manager group members whose holders kept differing copies of the group's lock.
type copiesBackend struct {
	service.InProcess
	locks []*access.Lock
	ids   []api.ID
}

func (b *copiesBackend) Adopt(ctx context.Context, r service.AdoptRequest) (service.AdoptResult, error) {
	var res service.AdoptResult
	for i, l := range b.locks {
		cfg := r.Config
		cfg.Spec = api.Spec{Group: "g", Member: string(rune('a' + i)), Transport: api.TransportBridge}
		cfg.ID, cfg.Number = b.ids[i], i+1
		s, err := session.New(ctx, cfg)
		if err != nil {
			return res, err
		}
		in, err := s.Status(ctx)
		if err != nil {
			return res, err
		}
		res.Sessions = append(res.Sessions, service.Adopted{Session: s, Info: in, Lock: l})
	}
	return res, nil
}

// Without the token file, the newest copy of a group's lock wins, whichever member is adopted first, so a member
// that missed a token's removal cannot bring the token back.
func TestAdoptionTakesNewestLockCopy(t *testing.T) {
	own, removed := newSecret(t), newSecret(t)
	token := func(label, secret string) access.Token {
		return access.Token{Label: label, Role: api.RoleOwn, Hash: access.HashSecret(secret)}
	}
	stale := &access.Lock{Object: access.Group("g"), Tokens: []access.Token{token("o", own), token("x", removed)}, Revision: 5}
	current := &access.Lock{Object: access.Group("g"), Tokens: []access.Token{token("o", own)}, Revision: 9}
	for _, order := range [][]*access.Lock{{stale, current}, {current, stale}} {
		be := &copiesBackend{locks: order}
		for range be.locks {
			id, err := api.NewID(api.KindSession, nil)
			if err != nil {
				t.Fatal(err)
			}
			be.ids = append(be.ids, id)
		}
		svc := newService(t, func(c *service.Config) {
			c.Realm = service.RealmDirs{Dir: shortDir(t)}
			c.Backend = be
		})
		ctx := ctxT(t)
		_, err := remote(svc, removed).Session(be.ids[0]).Screen(ctx, api.ViewSpec{})
		wantCode(t, err, api.CodeUnauthorized)
		if _, err := remote(svc, own).Session(be.ids[0]).Screen(ctx, api.ViewSpec{}); err != nil {
			t.Fatalf("the current token: %v", err)
		}
	}
}

// upgradingBackend is a keepingBackend whose sessions upgrade by losing the lock they kept, as a holder does when a
// lock change lands while it is frozen for the exec.
type upgradingBackend struct {
	keepingBackend
	ids []api.ID
}

func (b *upgradingBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	b.ids = append(b.ids, cfg.ID)
	return b.keepingBackend.Start(ctx, cfg)
}

func (b *upgradingBackend) Upgrade(ctx context.Context, path string) ([]service.UpgradeOutcome, error) {
	b.mu.Lock()
	b.last = nil
	b.mu.Unlock()
	var out []service.UpgradeOutcome
	for _, id := range b.ids {
		out = append(out, service.UpgradeOutcome{ID: id, Method: "snapshot"})
	}
	return out, nil
}

// After a self-upgrade, the manager hands every upgraded session its lock again.
func TestUpgradeHandsLockAgain(t *testing.T) {
	be := &upgradingBackend{}
	svc := newService(t, func(c *service.Config) { c.Backend = be })
	ctx := ctxT(t)
	if _, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, newSecret(t)))}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpgradeHolders(ctx, ""); err != nil {
		t.Fatal(err)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if be.last == nil || len(be.last.Tokens) != 1 {
		t.Fatalf("after the upgrade the backend keeps %+v", be.last)
	}
}

// A token-listener client cannot tell a locked group or session from a missing one, whatever tokens it has: both
// answer with the same refusal.
func TestDaemonTokenCannotProbeLockedNames(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	daemon, weak := newSecret(t), newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("d", api.RoleOwn, daemon)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddDaemonToken(ctx, tok("w", api.RoleOperate, weak)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutGroup(ctx, "locked", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, newSecret(t)))}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Start(ctx, api.Spec{Name: "safe", Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, newSecret(t)))}); err != nil {
		t.Fatal(err)
	}
	r := remote(svc, daemon)
	same := func(what string, locked, missing error) {
		t.Helper()
		l, m := api.AsError(locked), api.AsError(missing)
		if l == nil || m == nil || l.Code != api.CodeUnauthorized || l.Code != m.Code || l.Message != m.Message {
			t.Fatalf("%s: locked %v, missing %v", what, locked, missing)
		}
	}
	_, locked := r.Group(ctx, "locked")
	_, missing := r.Group(ctx, "nope")
	same("group", locked, missing)
	_, locked = r.Resolve(ctx, "safe")
	_, missing = r.Resolve(ctx, "nope")
	same("session name", locked, missing)
	// An operate daemon token is not enough to delete a group; a missing name must not answer forbidden.
	w := remote(svc, weak)
	same("delete with a weak daemon token", w.DeleteGroup(ctx, "locked", api.RemoveOptions{}),
		w.DeleteGroup(ctx, "nope", api.RemoveOptions{}))
	// Declaring a group with commands needs group.define, which no daemon token role below the ambient socket has.
	spec := api.GroupSpec{Members: []api.MemberSpec{{Member: "m", Program: shellProgram(t)}}}
	_, locked = w.PutGroup(ctx, "locked", spec)
	_, missing = w.PutGroup(ctx, "nope", spec)
	same("declare with a weak daemon token", locked, missing)
	// A token of another object only.
	other := newSecret(t)
	if _, err := svc.Start(ctx, api.Spec{Name: "other", Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, other))}); err != nil {
		t.Fatal(err)
	}
	o := remote(svc, other)
	_, locked = o.Resolve(ctx, "safe")
	_, missing = o.Resolve(ctx, "nope")
	same("session name with another lock's token", locked, missing)
	// Starting a declared member of a locked group with its exact program answers like a group that does not exist.
	prog := shellProgram(t)
	if _, err := svc.PutGroup(ctx, "crew", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, newSecret(t))),
		Members: []api.MemberSpec{{Member: "m", Program: prog}}}); err != nil {
		t.Fatal(err)
	}
	_, locked = o.Start(ctx, api.Spec{Group: "crew", Member: "m", Program: prog})
	_, missing = o.Start(ctx, api.Spec{Group: "nope", Member: "m", Program: prog})
	if l, m := api.AsError(locked), api.AsError(missing); l == nil || m == nil || l.Code != m.Code || l.Message != m.Message {
		t.Fatalf("start a listed member: locked %v, missing %v", locked, missing)
	}
}

// A keyless stream that shows a locked session as a stub learns of a rename, which the stub shows, but not of
// meta changes, which would tell it when the session is busy.
func TestStubStreamHidesMetaChanges(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own := newSecret(t)
	s, err := svc.Start(ctx, api.Spec{Name: "safe", Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, own))})
	if err != nil {
		t.Fatal(err)
	}
	keyless, err := local(svc).Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer keyless.Close(ctx)
	owner, err := local(svc, own).Events(ctx, api.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)
	recv[api.Synced](t, keyless, nil)
	recv[api.Synced](t, owner, nil)
	as := local(svc, own).Session(s.ID())
	if _, err := as.Patch(ctx, api.SessionPatch{Meta: map[string]*string{"k": strp("v")}}); err != nil {
		t.Fatal(err)
	}
	recv(t, owner, func(u api.Upsert) bool { return u.ID == s.ID() && u.Session.Meta["k"] == "v" })
	if _, err := as.Patch(ctx, api.SessionPatch{Name: api.Some("renamed")}); err != nil {
		t.Fatal(err)
	}
	u := recv(t, keyless, func(u api.Upsert) bool { return u.ID == s.ID() })
	if u.Session.Name != "renamed" || u.Session.Meta != nil {
		t.Fatalf("the stub stream's first upsert after the meta change: %+v", u.Session)
	}
}

// A token holder records into a file it names inside the recording directory without record.file, but not outside.
func TestRecordFileOnlyOutsideRecordingDir(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	svc := newService(t, func(c *service.Config) { c.Session.Record.Dir, c.Session.Record.AllowOutsideDir = dir, true })
	ctx := ctxT(t)
	own := newSecret(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, own))})
	if err != nil {
		t.Fatal(err)
	}
	as := remote(svc, own).Session(s.ID())
	_, err = as.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(elsewhere, "out.cast")})
	wantCode(t, err, api.CodeForbidden)
	if _, err := as.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "mine.cast")}); err != nil {
		t.Fatalf("a path inside the recording directory: %v", err)
	}
}

// TestNetworkClientsRecordOnlyInsideTheDirectory checks that a remote client records only inside the recording
// directory even with the daemon token's record.file and a manager that allows paths outside it, which only the owner's
// own local connection may use; a symbolic link inside the directory does not lead out of it either.
func TestNetworkClientsRecordOnlyInsideTheDirectory(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	svc := newService(t, func(c *service.Config) { c.Session.Record.Dir, c.Session.Record.AllowOutsideDir = dir, true })
	ctx := ctxT(t)
	daemon := newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("d", api.RoleOwn, daemon)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	net := remote(svc, daemon)
	_, err := net.Start(ctx, api.Spec{Program: shellProgram(t), Record: &api.RecordingSpec{Path: filepath.Join(elsewhere, "a.cast")}})
	wantCode(t, err, api.CodeForbidden)
	s, err := net.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(elsewhere, "b.cast"), dir + "/../" + filepath.Base(elsewhere) + "/c.cast"} {
		_, err := s.StartRecording(ctx, api.RecordingSpec{Path: path})
		wantCode(t, err, api.CodeForbidden)
	}
	if _, err := s.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "out", "d.cast")}); err == nil {
		t.Fatal("a recording followed a symbolic link out of the recording directory")
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Fatalf("files outside the recording directory: %v", ents)
	}
	local := svc.As(api.Principal{Kind: api.PrincipalLocal, ID: "owner"}).Session(s.ID())
	if _, err := local.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(elsewhere, "e.cast")}); err != nil {
		t.Fatalf("the owner's local connection outside the directory: %v", err)
	}
}

// Without AllowOutsideDir, the manager refuses a recording path outside the recording directory even to itself, at
// start and later.
func TestRecordingStaysInsideDirByDefault(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	svc := newService(t, func(c *service.Config) { c.Session.Record.Dir = dir })
	ctx := ctxT(t)
	_, err := svc.Start(ctx, api.Spec{Program: shellProgram(t),
		Record: &api.RecordingSpec{Path: filepath.Join(elsewhere, "start.cast")}})
	wantCode(t, err, api.CodeForbidden)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(elsewhere, "out.cast")})
	wantCode(t, err, api.CodeForbidden)
	if _, err := s.StartRecording(ctx, api.RecordingSpec{Path: filepath.Join(dir, "mine.cast")}); err != nil {
		t.Fatalf("a path inside the recording directory: %v", err)
	}
}

// Under a recording policy, only owners end a recording early; operators still start one.
func TestRecordingPolicyKeepsStoppingToOwners(t *testing.T) {
	dir := t.TempDir()
	svc := newService(t, func(c *service.Config) {
		c.Session.Record.Dir = dir
		c.Session.Record.Policy = api.RecordPolicy{Secrets: api.SecretsMark}
	})
	ctx := ctxT(t)
	own, op := newSecret(t), newSecret(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Lock: lockOf(tok("o", api.RoleOwn, own), tok("p", api.RoleOperate, op))})
	if err != nil {
		t.Fatal(err)
	}
	asOp := remote(svc, op).Session(s.ID())
	_, err = asOp.StartRecording(ctx, api.RecordingSpec{Max: api.Duration(time.Second)})
	wantCode(t, err, api.CodeForbidden)
	if _, err := asOp.StartRecording(ctx, api.RecordingSpec{Secrets: api.SecretsDrop}); api.AsError(err) == nil || api.AsError(err).Code != api.CodeForbidden {
		t.Fatalf("a weaker mode: %v", err)
	}
	if _, err := asOp.StartRecording(ctx, api.RecordingSpec{}); err != nil {
		t.Fatal(err)
	}
	_, err = asOp.StopRecording(ctx)
	wantCode(t, err, api.CodeForbidden)
	if _, err := remote(svc, own).Session(s.ID()).StopRecording(ctx); err != nil {
		t.Fatalf("the owner's stop: %v", err)
	}
}
