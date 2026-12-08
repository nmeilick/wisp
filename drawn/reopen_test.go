package drawn

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// dropper is a service whose streams the test ends as a manager replaced by another ends them: with reason
// shutdown. Streams opened afterwards work.
type dropper struct {
	wisp.Service
	mu      sync.Mutex
	streams []interface{ drop() }
	since   []string // the Since of every events stream opened
	fail    error    // what opening a stream fails with, when set
	failAtt error    // what opening an attach fails with, when set
	failFor map[api.ID]error
	failed  map[api.ID]int // attaches refused by failFor, per session
	// hide keeps these sessions out of events streams, as a manager that lost them would.
	hide map[api.ID]bool
}

func (d *dropper) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	d.mu.Lock()
	fail := d.fail
	d.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	s, err := d.Service.Events(ctx, f)
	if err != nil {
		return nil, err
	}
	e := &dropEvents{EventStream: s, d: d}
	d.mu.Lock()
	d.since = append(d.since, f.Since)
	d.streams = append(d.streams, e)
	d.mu.Unlock()
	return e, nil
}

func (d *dropper) Session(id api.ID) wisp.Session {
	return &dropSession{Session: d.Service.Session(id), d: d}
}

// dropAll ends every stream open now.
func (d *dropper) dropAll() {
	d.mu.Lock()
	all := d.streams
	d.streams = nil
	d.mu.Unlock()
	for _, s := range all {
		s.drop()
	}
}

type dropEvents struct {
	wisp.EventStream
	d       *dropper
	mu      sync.Mutex
	dropped bool
	cursor  string // the last cursor it delivered
}

func (e *dropEvents) drop() {
	e.mu.Lock()
	e.dropped = true
	e.mu.Unlock()
	_ = e.EventStream.Close(context.Background())
}

func (e *dropEvents) Recv(ctx context.Context) (api.Frame, error) {
	f, err := e.EventStream.Recv(ctx)
	for {
		var id api.ID
		switch v := f.(type) {
		case api.Upsert:
			id = v.ID
		case api.Happened:
			id = v.ID
		}
		e.d.mu.Lock()
		hidden := id != "" && e.d.hide[id]
		e.d.mu.Unlock()
		if !hidden || err != nil {
			break
		}
		f, err = e.EventStream.Recv(ctx)
	}
	e.mu.Lock()
	dropped := e.dropped
	e.mu.Unlock()
	if _, ok := f.(api.End); ok && dropped {
		return api.End{Reason: api.EndShutdown}, nil
	}
	cursor := ""
	switch v := f.(type) {
	case api.Upsert:
		cursor = v.Cursor
	case api.Gone:
		cursor = v.Cursor
	case api.Happened:
		cursor = v.Cursor
	case api.Synced:
		cursor = v.Cursor
	}
	if cursor != "" {
		e.mu.Lock()
		e.cursor = cursor
		e.mu.Unlock()
	}
	return f, err
}

type dropSession struct {
	wisp.Session
	d *dropper
}

func (s *dropSession) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	s.d.mu.Lock()
	fail := cmp.Or(s.d.fail, s.d.failAtt)
	if err := s.d.failFor[s.ID()]; err != nil {
		fail = err
		if s.d.failed == nil {
			s.d.failed = map[api.ID]int{}
		}
		s.d.failed[s.ID()]++
	}
	s.d.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	a, err := s.Session.Attach(ctx, o)
	if err != nil {
		return nil, err
	}
	w := &dropAttach{Attachment: a}
	s.d.mu.Lock()
	s.d.streams = append(s.d.streams, w)
	s.d.mu.Unlock()
	return w, nil
}

type dropAttach struct {
	wisp.Attachment
	mu      sync.Mutex
	dropped bool
}

func (a *dropAttach) drop() {
	a.mu.Lock()
	a.dropped = true
	a.mu.Unlock()
	_ = a.Attachment.Close(context.Background())
}

func (a *dropAttach) Recv(ctx context.Context) (api.Frame, error) {
	f, err := a.Attachment.Recv(ctx)
	a.mu.Lock()
	dropped := a.dropped
	a.mu.Unlock()
	if _, ok := f.(api.End); ok && dropped {
		return api.End{Reason: api.EndShutdown}, nil
	}
	return f, err
}

func TestAViewSurvivesTheManagerGoingAway(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	d := &dropper{Service: f.svc}
	m := newMemTerm(t, 30, 8)
	done := attach(t, d, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	m.typeKeys("x")
	b.waitTyped("x")
	// The view's and the assistant extension's events streams resume after the last cursor each delivered.
	d.mu.Lock()
	opened := len(d.since)
	last := map[string]bool{}
	for _, s := range d.streams {
		if e, ok := s.(*dropEvents); ok {
			e.mu.Lock()
			last[e.cursor] = true
			e.mu.Unlock()
		}
	}
	d.mu.Unlock()
	d.dropAll()
	waitFor(t, "the events streams opened again", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.since) >= opened+len(last)
	})
	d.mu.Lock()
	for _, since := range d.since[opened:] {
		if !last[since] {
			t.Errorf("an events stream resumed after %q, not after a last cursor of %v", since, last)
		}
	}
	d.mu.Unlock()
	waitFor(t, "the writer role taken again", func() bool {
		in, err := b.sess.Status(ctxT(t))
		return err == nil && in.Clients != nil && in.Clients.Writer != nil
	})
	m.typeKeys("y")
	b.waitTyped("xy")
	m.typeKeys("\x11")
	if r := waitResult(t, done); r.How != HowDetached {
		t.Fatalf("result %+v", r)
	}
}

func TestAViewEndsWhenTheServerIsGoneForGood(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   error
		closed bool
	}{
		{"shut down", api.Errorf(api.CodeClosed, "the server was shut down"), true},
		{"unreachable", api.Errorf(api.CodeUnavailable, "no server listens"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			b := f.bridge(api.Spec{Name: "a"})
			d := &dropper{Service: f.svc}
			m := newMemTerm(t, 30, 8)
			done := attach(t, d, m, Options{Session: "a", NoMenu: true, NoBar: true, ReconnectFor: 300 * time.Millisecond})
			m.typeKeys("x")
			b.waitTyped("x")
			d.mu.Lock()
			d.fail = tc.fail
			d.mu.Unlock()
			d.dropAll()
			r := waitResult(t, done)
			if r.How != HowUnreachable || errors.Is(r.Err, api.CodeClosed) != tc.closed {
				t.Fatalf("result %+v", r)
			}
			want := "wisp: lost the server of #1 a: the server stayed unreachable for 300ms"
			if tc.closed {
				want = "wisp: the server of #1 a shut down"
			}
			if !strings.Contains(m.output(), want) {
				t.Fatalf("no end line %q in %q", want, m.output()[max(len(m.output())-120, 0):])
			}
		})
	}
}

func TestAViewEndsWhenItsSessionCannotBeAttachedAgain(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "a"})
	d := &dropper{Service: f.svc}
	m := newMemTerm(t, 30, 8)
	done := attach(t, d, m, Options{Session: "a", NoMenu: true, NoBar: true, Quiet: true})
	m.typeKeys("x")
	b.waitTyped("x")
	d.mu.Lock()
	d.failAtt = api.Errorf(api.CodeNoSession, "no session")
	d.mu.Unlock()
	d.dropAll()
	// Not lost for good: the session counts as removed.
	if r := waitResult(t, done); r.How != HowRemoved {
		t.Fatalf("result %+v", r)
	}
}

func TestAGroupViewOutlivesALostMember(t *testing.T) {
	f := newFixture(t)
	web := f.bridge(api.Spec{Group: "dev", Member: "web"})
	db := f.bridge(api.Spec{Group: "dev", Member: "db"})
	web.print("WEB\r\n")
	db.print("DB\r\n")
	d := &dropper{Service: f.svc}
	m := newMemTerm(t, 30, 8)
	done := attach(t, d, m, Options{Group: "dev", Front: "db", NoMenu: true, Quiet: true})
	m.waitText("DB")
	d.mu.Lock()
	d.failFor = map[api.ID]error{db.sess.ID(): api.Errorf(api.CodeNoSession, "no session")}
	d.hide = map[api.ID]bool{db.sess.ID(): true}
	d.mu.Unlock()
	d.dropAll()
	// The member that did not come back leaves the view, and the other comes to the front.
	m.waitText("WEB")
	waitFor(t, "the writer role of web", func() bool {
		in, err := web.sess.Status(ctxT(t))
		return err == nil && in.Clients != nil && in.Clients.Writer != nil
	})
	// Keys right after the front changed wait for a pause and the terminal's cursor report (the view's focus
	// gate): type now and then until one gets through.
	tries := 0
	waitFor(t, "a key reaching web", func() bool {
		if strings.Contains(web.typedNow(), "w") {
			return true
		}
		if tries%200 == 0 {
			m.typeKeys("w")
		}
		tries++
		return false
	})
	select {
	case r := <-done:
		t.Fatalf("the view ended: %+v", r)
	default:
	}
	web.exit(3)
	if r := waitResult(t, done); r.How != HowExited || r.Code != 3 {
		t.Fatalf("result %+v", r)
	}
}

func TestAViewOutlivesALostBox(t *testing.T) {
	f := newFixture(t)
	u := f.bridge(api.Spec{Name: "u", Cols: 40, Rows: 12})
	d := &dropper{Service: f.svc}
	m := newMemTerm(t, 40, 12)
	done := attach(t, d, m, Options{Session: "u", NoMenu: true, NoBar: true, Quiet: true})
	box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "u", Title: "note", Grab: api.GrabNever}, Cols: 20, Rows: 3})
	box.print("BOX")
	m.waitText("BOX")
	d.mu.Lock()
	d.failFor = map[api.ID]error{box.sess.ID(): api.Errorf(api.CodeNoSession, "no session")}
	d.mu.Unlock()
	d.dropAll()
	waitFor(t, "the box's attach refused", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.failed[box.sess.ID()] > 0
	})
	m.typeKeys("k")
	u.waitTyped("k")
	u.exit(3)
	if r := waitResult(t, done); r.How != HowExited || r.Code != 3 {
		t.Fatalf("result %+v", r)
	}
}
