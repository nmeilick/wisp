package replica

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
)

// errCut is what Recv returns on a stream the test cut off, as a transport failure would.
var errCut = errors.New("connection reset")

// source is a scripted session: a real terminal standing in for the session's engine, which sends attach frames the
// way a session does (ready, reset with redraw frames from term.Redraw, output, exit, end).
type source struct {
	t  *testing.T
	id api.ID

	mu        sync.Mutex
	term      *term.Terminal
	raw       []byte // every output byte since offset 0, for resumed attaches
	clipboard bool   // the effective clipboard policy the ready frame reports
	gone      bool
	attachErr error // the next Attach fails with it
	atts      []*fakeAttachment
	opens     []api.AttachOptions
}

func newSource(t *testing.T) *source {
	t.Helper()
	tm, err := term.New(term.Options{Cols: 40, Rows: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close() })
	return &source{t: t, id: api.ID("_sk3m9q2x7a4b5c6d"), term: tm}
}

// session returns the source as a wisp.Session; only ID and Attach are implemented.
func (s *source) session() wisp.Session { return &fakeSession{src: s} }

type fakeSession struct {
	wisp.Session
	src *source
}

func (fs *fakeSession) ID() api.ID { return fs.src.id }

func (fs *fakeSession) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	s := fs.src
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opens = append(s.opens, o)
	if s.gone {
		return nil, api.Errorf(api.CodeNoSession, "no session %s", s.id)
	}
	if err := s.attachErr; err != nil {
		s.attachErr = nil
		return nil, err
	}
	a := &fakeAttachment{src: s, wake: make(chan struct{}, 1), cut: make(chan struct{})}
	cols, rows := s.term.Size()
	a.ready = api.Ready{Client: "client", Role: o.Role, Session: &api.SessionInfo{
		ID: s.id, Name: "demo",
		Terminal: &api.TerminalInfo{Cols: cols, Rows: rows},
		Policy:   &api.PolicyInfo{Clipboard: s.clipboard},
	}}
	if o.From != nil && *o.From <= uint64(len(s.raw)) {
		if rest := s.raw[*o.From:]; len(rest) > 0 {
			a.push(api.Output{Data: append([]byte(nil), rest...)})
		}
	} else {
		s.pushReset(a, o.History, false)
	}
	s.atts = append(s.atts, a)
	return a, nil
}

// pushReset queues a reset of the source's current picture, with its redraw split into several frames.
func (s *source) pushReset(a *fakeAttachment, history int, resync bool) {
	redraw, err := s.term.Redraw(history)
	if err != nil {
		s.t.Error(err)
	}
	cols, rows := s.term.Size()
	a.push(api.Reset{
		Cols: cols, Rows: rows, AltScreen: s.term.AltScreen(), Offset: uint64(len(s.raw)), Seq: s.term.Seq(),
		Redraw: len(redraw), Resync: resync,
	})
	for len(redraw) > 0 {
		n := min(len(redraw), 16)
		a.push(api.Redraw{Data: redraw[:n:n]})
		redraw = redraw[n:]
	}
}

// write is program output: applied to the source's terminal and sent to every attach stream.
func (s *source) write(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apply(p)
	for _, a := range s.atts {
		a.push(api.Output{Data: []byte(p)})
	}
}

// writeUnseen is program output no attach stream receives: what a slow client's queue drops, or what a
// disconnected client misses.
func (s *source) writeUnseen(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apply(p)
}

func (s *source) apply(p string) {
	if err := s.term.Write([]byte(p)); err != nil {
		s.t.Error(err)
	}
	s.raw = append(s.raw, p...)
}

// resync sends every stream a reset with resync set, as after a queue overflow.
func (s *source) resync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.atts {
		s.pushReset(a, 0, true)
	}
}

// cut drops every stream as a failed connection would.
func (s *source) cut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.atts {
		close(a.cut)
	}
	s.atts = nil
}

// end ends every stream: with an exit frame first when exit is set.
func (s *source) end(reason api.EndReason, exit *api.Exit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == api.EndRemoved {
		s.gone = true
	}
	for _, a := range s.atts {
		if exit != nil {
			a.push(api.Exited{Exit: *exit})
		}
		a.push(api.End{Reason: reason})
	}
	s.atts = nil
}

func (s *source) offset() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint64(len(s.raw))
}

func (s *source) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, err := s.term.Screen(api.ViewSpec{})
	if err != nil {
		s.t.Error(err)
	}
	return sc.Text
}

func (s *source) attachOptions() []api.AttachOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]api.AttachOptions(nil), s.opens...)
}

// fakeAttachment is one attach stream of a source.
type fakeAttachment struct {
	src   *source
	ready api.Ready

	mu   sync.Mutex
	q    []api.Frame
	wake chan struct{}
	cut  chan struct{}
	eof  bool
}

func (a *fakeAttachment) push(f api.Frame) {
	a.mu.Lock()
	a.q = append(a.q, f)
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *fakeAttachment) Ready() api.Ready { return a.ready }

func (a *fakeAttachment) Recv(ctx context.Context) (api.Frame, error) {
	for {
		a.mu.Lock()
		switch {
		case a.eof:
			a.mu.Unlock()
			return nil, errors.New("recv after end")
		case len(a.q) > 0:
			f := a.q[0]
			a.q = a.q[1:]
			if _, ok := f.(api.End); ok {
				a.eof = true
			}
			a.mu.Unlock()
			return f, nil
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-a.cut:
			return nil, errCut
		case <-a.wake:
		}
	}
}

func (a *fakeAttachment) Send(ctx context.Context, f api.Frame) error { return nil }

func (a *fakeAttachment) Close(ctx context.Context) error {
	a.src.mu.Lock()
	defer a.src.mu.Unlock()
	for i, b := range a.src.atts {
		if b == a {
			a.src.atts = append(a.src.atts[:i], a.src.atts[i+1:]...)
			break
		}
	}
	return nil
}

func (a *fakeAttachment) Acquire(ctx context.Context, o api.AcquireOptions) (api.Writer, error) {
	return api.Writer{}, api.Errorf(api.CodeForbidden, "not in this fake")
}

func (a *fakeAttachment) Release(ctx context.Context) error { return nil }
