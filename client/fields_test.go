package client_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/testfill"
	"github.com/nmeilick/wisp/wisptest"
)

// recorder is a service that keeps the requests it gets, by name, and answers them with a real session of the
// fake service underneath (with harmless options), so streams still open.
type recorder struct {
	wisp.Service
	id api.ID
	// bridge is a bridge session underneath, which feeds open on.
	bridge api.ID
	mu     sync.Mutex
	got    map[string]any
}

func (r *recorder) keep(name string, v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got[name] = v
}

func (r *recorder) Resolve(context.Context, string) (api.ID, error) { return r.id, nil }
func (r *recorder) Session(api.ID) wisp.Session {
	return &recSession{Session: r.Service.Session(r.id), r: r}
}
func (r *recorder) Start(ctx context.Context, s api.Spec) (wisp.Session, error) {
	r.keep("Spec", s)
	return r.Session(r.id), nil
}
func (r *recorder) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	r.keep("Filter", f)
	return nil, nil
}
func (r *recorder) PutGroup(ctx context.Context, name string, s api.GroupSpec) (api.GroupInfo, error) {
	r.keep("GroupSpec", s)
	return api.GroupInfo{Name: name}, nil
}
func (r *recorder) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	r.keep("EventFilter", f)
	return r.Service.Events(ctx, api.EventFilter{})
}

func (r *recorder) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	r.keep("DeleteGroup", o)
	return nil
}
func (r *recorder) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	r.keep("TopicOptions", o)
	return nil, api.Errorf(api.CodeNoGroup, "recorded")
}
func (r *recorder) Shutdown(ctx context.Context, q api.ShutdownRequest) error {
	r.keep("ShutdownRequest", q)
	return nil
}
func (r *recorder) DaemonTokens(context.Context) ([]api.TokenInfo, error) { return nil, nil }
func (r *recorder) AddDaemonToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	r.keep("AddDaemonToken", t)
	return api.TokenInfo{}, nil
}
func (r *recorder) DeleteDaemonToken(context.Context, string) error { return nil }
func (r *recorder) Self(context.Context) (api.SessionInfo, error)   { return api.SessionInfo{}, nil }
func (r *recorder) PatchSelf(ctx context.Context, p api.SelfPatch) (api.SessionInfo, error) {
	r.keep("SelfPatch", p)
	return api.SessionInfo{}, nil
}

type recSession struct {
	wisp.Session
	r *recorder
}

func (s *recSession) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	s.r.keep("SessionPatch", p)
	return s.Session.Status(ctx)
}
func (s *recSession) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	s.r.keep("ViewSpec", v)
	return api.Screen{}, nil
}
func (s *recSession) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	s.r.keep("Until", u)
	return api.WaitResult{}, nil
}
func (s *recSession) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	s.r.keep("Batch", b)
	return api.InputResult{}, nil
}
func (s *recSession) Stop(ctx context.Context, o api.StopOptions) error {
	s.r.keep("StopOptions", o)
	return nil
}
func (s *recSession) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	s.r.keep("RespawnOptions", o)
	return s.Session.Status(ctx)
}
func (s *recSession) Remove(ctx context.Context, o api.RemoveOptions) error {
	s.r.keep("RemoveOptions", o)
	return nil
}
func (s *recSession) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	s.r.keep("Ack", a)
	return s.Session.Status(ctx)
}
func (s *recSession) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	s.r.keep("CommandsQuery", q)
	return nil, nil
}
func (s *recSession) PutAlert(ctx context.Context, a api.Alert) error {
	s.r.keep("Alert", a)
	return nil
}
func (s *recSession) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	s.r.keep("RecordingSpec", spec)
	return api.Recording{}, nil
}
func (s *recSession) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	s.r.keep("MarkRequest", m)
	return nil
}
func (s *recSession) Tokens(context.Context) ([]api.TokenInfo, error) { return nil, nil }
func (s *recSession) AddToken(ctx context.Context, t api.TokenSpec) (api.TokenInfo, error) {
	s.r.keep("AddToken", t)
	return api.TokenInfo{}, nil
}
func (s *recSession) DeleteToken(context.Context, string) error { return nil }
func (s *recSession) Lock(ctx context.Context, l api.LockSpec) (api.SessionInfo, error) {
	s.r.keep("LockSpec", l)
	return s.Session.Status(ctx)
}
func (s *recSession) Unlock(ctx context.Context) (api.SessionInfo, error) {
	return s.Session.Status(ctx)
}
func (s *recSession) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	s.r.keep("AttachOptions", o)
	a, err := s.Session.Attach(ctx, api.AttachOptions{})
	if err != nil {
		return nil, err
	}
	return &recAttachment{Attachment: a, r: s.r}, nil
}
func (s *recSession) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	s.r.keep("FeedOptions", o)
	return s.r.Service.Session(s.r.bridge).Feed(ctx, api.FeedOptions{})
}
func (s *recSession) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	s.r.keep("LeaseOptions", o)
	return s.Session.Lease(ctx, api.LeaseOptions{})
}

// recAttachment keeps the acquire frames the server side of a stream gets.
type recAttachment struct {
	wisp.Attachment
	r *recorder
}

func (a *recAttachment) Send(ctx context.Context, f api.Frame) error {
	if acq, ok := f.(api.Acquire); ok {
		a.r.keep("Acquire", acq)
		f = api.Acquire{ID: acq.ID}
	}
	return a.Attachment.Send(ctx, f)
}

// TestClientCarriesEveryField sends requests with every field set through a real client over a real socket, and
// checks that the server side gets every field. It covers fields added later: a field a path drops fails here.
func TestClientCarriesEveryField(t *testing.T) {
	ctx := testCtx(t)
	inner := wisptest.New(wisptest.Options{})
	base := must(inner.Start(ctx, api.Spec{Name: "base", Program: api.Program{Argv: []string{"sh"}}}))
	bridge := must(inner.Start(ctx, api.Spec{Name: "bridge", Transport: api.TransportBridge}))
	rec := &recorder{Service: inner, id: base.ID(), bridge: bridge.ID(), got: map[string]any{}}
	c := serve(t, rec)
	s := c.Session(base.ID())

	type request struct {
		key string
		v   any
	}
	var sent []request
	send := func(name string, v any, call func() error) {
		t.Helper()
		// An input reference is a seq or "latest", not both; colors are RGB.
		colors := api.Colors{Fg: api.RGB(1, 2, 3), Bg: api.RGB(4, 5, 6)}
		if skipped := testfill.Fill(v, api.InputRef{Seq: 7}, colors); len(skipped) > 0 {
			t.Fatalf("%s: cannot fill %v", name, skipped)
		}
		if err := call(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sent = append(sent, request{name, v})
	}
	var (
		spec  api.Spec
		flt   api.Filter
		group api.GroupSpec
		evf   api.EventFilter
		patch api.SessionPatch
		view  api.ViewSpec
		until api.Until
		batch api.Batch
		stop  api.StopOptions
		resp  api.RespawnOptions
		rm    api.RemoveOptions
		ack   api.Ack
		cq    api.CommandsQuery
		alert api.Alert
		rspec api.RecordingSpec
		mark  api.MarkRequest
		att   api.AttachOptions
		feed  api.FeedOptions
		lease api.LeaseOptions
		acq   api.AcquireOptions
		delg  api.RemoveOptions
		topo  api.TopicOptions
		shut  api.ShutdownRequest
		dtok  api.TokenSpec
		self  api.SelfPatch
		tok   api.TokenSpec
		lock  api.LockSpec
	)
	send("Spec", &spec, func() error { _, err := c.Start(ctx, spec); return err })
	send("Filter", &flt, func() error { _, err := c.List(ctx, flt); return err })
	send("GroupSpec", &group, func() error { _, err := c.PutGroup(ctx, "g", group); return err })
	send("EventFilter", &evf, func() error {
		e, err := c.Events(ctx, evf)
		if err == nil {
			e.Close(ctx)
		}
		return err
	})
	send("DeleteGroup", &delg, func() error { return c.DeleteGroup(ctx, "g", delg) })
	send("TopicOptions", &topo, func() error {
		if _, err := c.Topics(ctx, "g", topo); !errors.Is(err, api.CodeNoGroup) {
			return fmt.Errorf("topics: %v", err)
		}
		return nil
	})
	send("ShutdownRequest", &shut, func() error { return c.Shutdown(ctx, shut) })
	send("AddDaemonToken", &dtok, func() error { _, err := c.AddDaemonToken(ctx, dtok); return err })
	send("SelfPatch", &self, func() error { _, err := c.PatchSelf(ctx, self); return err })
	send("AddToken", &tok, func() error { _, err := s.(wisp.TokenKeeper).AddToken(ctx, tok); return err })
	send("LockSpec", &lock, func() error { _, err := s.(wisp.Locker).Lock(ctx, lock); return err })
	send("SessionPatch", &patch, func() error { _, err := s.Patch(ctx, patch); return err })
	send("ViewSpec", &view, func() error { _, err := s.Screen(ctx, view); return err })
	send("Until", &until, func() error { _, err := s.Wait(ctx, until); return err })
	send("Batch", &batch, func() error { _, err := s.Input(ctx, batch); return err })
	send("StopOptions", &stop, func() error { return s.Stop(ctx, stop) })
	send("RespawnOptions", &resp, func() error { _, err := s.Respawn(ctx, resp); return err })
	send("RemoveOptions", &rm, func() error { return s.Remove(ctx, rm) })
	send("Ack", &ack, func() error { _, err := s.Ack(ctx, ack); return err })
	send("CommandsQuery", &cq, func() error { _, err := s.Commands(ctx, cq); return err })
	send("Alert", &alert, func() error { return s.PutAlert(ctx, alert) })
	send("RecordingSpec", &rspec, func() error { _, err := s.StartRecording(ctx, rspec); return err })
	send("MarkRequest", &mark, func() error { return s.MarkRecording(ctx, mark) })
	var a wisp.Attachment
	send("AttachOptions", &att, func() (err error) { a, err = s.Attach(ctx, att); return err })
	defer a.Close(ctx)
	send("AcquireOptions", &acq, func() error { _, err := a.Acquire(ctx, acq); return err })

	// A lease's end stops the program, so it comes last.
	send("FeedOptions", &feed, func() error {
		f, err := s.Feed(ctx, feed)
		if err == nil {
			f.Close(ctx)
		}
		return err
	})
	send("LeaseOptions", &lease, func() error {
		l, err := s.Lease(ctx, lease)
		if err == nil {
			l.Close(ctx)
		}
		return err
	})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, q := range sent {
		want := reflect.ValueOf(q.v).Elem().Interface()
		if q.key == "AcquireOptions" {
			got, ok := rec.got["Acquire"].(api.Acquire)
			if !ok {
				t.Errorf("the server got no acquire frame")
			} else if m := testfill.Missing(want, got); len(m) > 0 {
				t.Errorf("the acquire frame drops %v", m)
			}
			continue
		}
		got, ok := rec.got[q.key]
		if !ok {
			t.Errorf("the server got no %s", q.key)
			continue
		}
		for _, d := range testfill.Diff(want, got) {
			t.Errorf("%s: %s", q.key, d)
		}
	}
}
