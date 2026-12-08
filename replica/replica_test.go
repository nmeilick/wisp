package replica

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/session/sessiontest"
)

const testTimeout = 10 * time.Second

func follow(t *testing.T, s wisp.Session, o Options) *Replica {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	r, err := Follow(ctx, s, o)
	if err != nil {
		t.Fatalf("Follow: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// wait runs a wait on the replica and fails the test unless it ends with outcome.
func wait(t *testing.T, r *Replica, c api.Condition, outcome api.Outcome) api.WaitResult {
	t.Helper()
	timeout := api.Duration(testTimeout)
	if outcome == api.OutcomeTimeout {
		timeout = api.Duration(50 * time.Millisecond)
	}
	res, err := r.Wait(context.Background(), api.Until{Any: []api.Condition{c}, Timeout: timeout})
	if err != nil {
		t.Fatalf("Wait(%+v): %v", c, err)
	}
	if res.Outcome != outcome {
		t.Fatalf("Wait(%+v) = %s; want %s", c, res.Outcome, outcome)
	}
	return res
}

func screenText(t *testing.T, r *Replica) string {
	t.Helper()
	s, err := r.Screen(api.ViewSpec{})
	if err != nil {
		t.Fatalf("Screen: %v", err)
	}
	return s.Text
}

// sameScreen fails the test unless the replica shows what the session shows. Call it once the replica has applied
// the session's latest output.
func sameScreen(t *testing.T, r *Replica, s wisp.Session) {
	t.Helper()
	want, err := s.Screen(context.Background(), api.ViewSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if got := screenText(t, r); got != want.Text {
		t.Errorf("replica shows\n%q\nsession shows\n%q", got, want.Text)
	}
}

// waitChange polls the replica's state on every change until cond holds.
func waitChange(t *testing.T, r *Replica, what string, cond func(Info) bool) Info {
	t.Helper()
	deadline := time.After(testTimeout)
	for {
		ch := r.Changed()
		in, err := r.Info()
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if cond(in) {
			return in
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("timed out waiting for %s (info %+v)", what, in)
		}
	}
}

func waitDone(t *testing.T, r *Replica) {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(testTimeout):
		t.Fatal("the replica did not stop following")
	}
}

func TestFollowMirrorsSession(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	p.Write("hello\r\n")
	sessiontest.WaitFor(t, testTimeout, "the session to show hello", func() bool {
		s, err := p.Session.Screen(context.Background(), api.ViewSpec{})
		return err == nil && strings.Contains(s.Text, "hello")
	})

	r := follow(t, p.Session, Options{Label: "mirror"})
	if got := screenText(t, r); !strings.Contains(got, "hello") {
		t.Fatalf("first picture %q lacks the output before Follow", got)
	}
	in, err := r.Info()
	if err != nil {
		t.Fatal(err)
	}
	if in.Session.ID != p.Session.ID() || in.Offset != 7 {
		t.Errorf("info has session %s at offset %d; want %s at 7", in.Session.ID, in.Offset, p.Session.ID())
	}
	clients, err := p.Session.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var role api.AttachRole
	for _, c := range clients {
		if c.Label == "mirror" {
			role = c.Role
		}
	}
	if role != api.RolePreview {
		t.Errorf("replica attached as %q; want preview", role)
	}

	p.Write("\x1b[1mworld\x1b[m\r\n")
	wait(t, r, api.Condition{Text: "world"}, api.OutcomeMet)
	sameScreen(t, r, p.Session)

	if err := p.Session.Resize(context.Background(), 60, 10); err != nil {
		t.Fatal(err)
	}
	waitChange(t, r, "the resize", func(in Info) bool { return in.Terminal.Cols == 60 && in.Terminal.Rows == 10 })

	p.SetTTY(api.TTY{Canonical: true, Echo: false})
	wait(t, r, api.Condition{HiddenInput: true}, api.OutcomeMet)
}

func TestResyncRebuildsPicture(t *testing.T) {
	src := newSource(t)
	src.write("before\r\n")
	r := follow(t, src.session(), Options{})
	seq := r.Seq()

	src.writeUnseen("dropped\r\n") // the overflowing queue never delivers it
	src.resync()
	wait(t, r, api.Condition{Text: "dropped"}, api.OutcomeMet)
	in := waitChange(t, r, "the resync", func(in Info) bool { return in.Resyncs == 1 })
	if in.Offset != src.offset() || in.Seq <= seq {
		t.Errorf("after the resync: offset %d seq %d; want offset %d and seq above %d", in.Offset, in.Seq,
			src.offset(), seq)
	}
	if got, want := screenText(t, r), src.text(); got != want {
		t.Errorf("replica shows %q; source shows %q", got, want)
	}

	src.write("after\r\n")
	wait(t, r, api.Condition{Text: "after"}, api.OutcomeMet)
	if got, want := screenText(t, r), src.text(); got != want {
		t.Errorf("replica shows %q; source shows %q", got, want)
	}
}

// cutSession wraps a session so a test can cut its attach streams off as a failed connection would.
type cutSession struct {
	wisp.Session
	mu    sync.Mutex
	opens []api.AttachOptions
	atts  []*cutAttachment
}

func (c *cutSession) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	a, err := c.Session.Attach(ctx, o)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opens = append(c.opens, o)
	if err != nil {
		return nil, err
	}
	cutCtx, cut := context.WithCancel(context.Background())
	ca := &cutAttachment{Attachment: a, cutCtx: cutCtx, cut: cut}
	c.atts = append(c.atts, ca)
	return ca, nil
}

// cutLatest cuts the newest stream off.
func (c *cutSession) cutLatest() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.atts[len(c.atts)-1].cut()
}

func (c *cutSession) attaches() ([]api.AttachOptions, []*cutAttachment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]api.AttachOptions(nil), c.opens...), append([]*cutAttachment(nil), c.atts...)
}

type cutAttachment struct {
	wisp.Attachment
	cutCtx context.Context
	cut    context.CancelFunc
	mu     sync.Mutex
	resets int
}

func (a *cutAttachment) Recv(ctx context.Context) (api.Frame, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(a.cutCtx, cancel)()
	f, err := a.Attachment.Recv(ctx)
	if a.cutCtx.Err() != nil {
		return nil, errCut // also frames that arrived after the cut belong to the lost connection
	}
	if _, ok := f.(api.Reset); ok {
		a.mu.Lock()
		a.resets++
		a.mu.Unlock()
	}
	return f, err
}

func (a *cutAttachment) resetCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.resets
}

func TestReconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resize bool // the session is resized while the replica is disconnected
	}{
		{"resumes at the raw offset past a stripped clipboard write", false},
		{"replays a resize made while away", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
			cs := &cutSession{Session: p.Session}
			r := follow(t, cs, Options{MinBackoff: 100 * time.Millisecond})
			line := "one \x1b]52;c;aGk=\x07\r\n" // the session strips the clipboard write from attach streams
			p.Write(line)
			wait(t, r, api.Condition{Text: "one"}, api.OutcomeMet)
			offset := r.Offset()
			if offset != uint64(len(line)) {
				t.Errorf("offset %d after the first line; want the raw %d", offset, len(line))
			}

			cs.cutLatest()
			if tc.resize {
				if err := p.Session.Resize(context.Background(), 50, 6); err != nil {
					t.Fatal(err)
				}
			}
			p.Write("two\r\n") // most likely while the replica pauses before attaching again
			wait(t, r, api.Condition{Text: "two"}, api.OutcomeMet)
			st, err := p.Session.Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			waitChange(t, r, "the reconnect at the session's offset and size", func(in Info) bool {
				return in.Reconnects == 1 && in.Offset == st.Activity.Offset &&
					in.Terminal.Cols == st.Terminal.Cols && in.Terminal.Rows == st.Terminal.Rows
			})
			sameScreen(t, r, p.Session)

			opens, atts := cs.attaches()
			switch {
			case len(opens) != 2:
				t.Fatalf("%d attaches; want 2", len(opens))
			case opens[1].From == nil || *opens[1].From != offset:
				t.Errorf("second attach resumes at %v; want %d", derefOr(opens[1].From), offset)
			case atts[1].resetCount() != 0:
				t.Errorf("resumed stream sent %d resets; want none", atts[1].resetCount())
			}
		})
	}
}

func TestSessionEnds(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	r := follow(t, p.Session, Options{})
	pending := make(chan api.WaitResult, 1)
	go func() {
		res, _ := r.Wait(context.Background(), api.Until{Any: []api.Condition{{Text: "never"}}})
		pending <- res
	}()
	p.Write("bye\r\n")
	p.Exit(3)
	in := waitChange(t, r, "the exit", func(in Info) bool { return in.Ended })
	if in.Gone || in.Exit == nil || in.Exit.Code == nil || *in.Exit.Code != 3 {
		t.Errorf("info after exit: gone %v exit %+v; want exit code 3", in.Gone, in.Exit)
	}
	if res := <-pending; res.Outcome != api.OutcomeEnded {
		t.Errorf("a pending wait ended with %s; want ended", res.Outcome)
	}
	if got := screenText(t, r); !strings.Contains(got, "bye") {
		t.Errorf("final picture %q lacks the last output", got)
	}
	wait(t, r, api.Condition{Ended: true}, api.OutcomeMet)
	select {
	case <-r.Done():
		t.Fatal("the replica stopped following when the program ended; the session may respawn it")
	default:
	}

	if err := p.Session.Remove(context.Background(), api.RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	waitDone(t, r)
	if in, _ := r.Info(); !in.Gone || r.Err() != nil {
		t.Errorf("after removal: gone %v err %v; want gone without an error", in.Gone, r.Err())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Screen(api.ViewSpec{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Screen after Close: %v; want ErrClosed", err)
	}
}

func TestSessionRemovedWhileDisconnected(t *testing.T) {
	src := newSource(t)
	src.write("text")
	r := follow(t, src.session(), Options{MinBackoff: time.Millisecond})
	src.mu.Lock()
	src.gone = true
	src.mu.Unlock()
	src.cut()
	waitDone(t, r)
	in, err := r.Info()
	if err != nil {
		t.Fatal(err)
	}
	if !in.Gone || r.Err() != nil {
		t.Errorf("gone %v err %v; want gone without an error", in.Gone, r.Err())
	}
	wait(t, r, api.Condition{Text: "never"}, api.OutcomeGone)
}

func TestDetachedStopsFollowing(t *testing.T) {
	src := newSource(t)
	r := follow(t, src.session(), Options{MinBackoff: time.Millisecond})
	src.end(api.EndDetached, nil)
	waitDone(t, r)
	if r.Err() == nil {
		t.Error("Err is nil after another client detached the replica")
	}
	if _, err := r.Wait(context.Background(), api.Until{Any: []api.Condition{{Text: "x"}}}); err == nil {
		t.Error("Wait after following stopped returned no error")
	}
	if n := len(src.attachOptions()); n != 1 {
		t.Errorf("%d attaches; a detached replica must not attach again", n)
	}
}

func TestRefusesWhatItCannotSee(t *testing.T) {
	src := newSource(t)
	if _, err := Follow(context.Background(), src.session(), Options{Role: api.RoleWriter}); !errors.Is(err, api.CodeBadRequest) {
		t.Errorf("Follow as writer: %v; want bad_request", err)
	}
	r := follow(t, src.session(), Options{})
	for _, u := range []api.Until{
		{Any: []api.Condition{{Changed: true, AfterInput: api.LatestInput()}}},
		{Any: []api.Condition{{All: []api.Condition{{Prompt: true}, {Alert: "*"}}}}},
		{Any: []api.Condition{{Foreground: "vim"}}},
		{Any: []api.Condition{{Changed: true}}, View: &api.ViewSpec{AfterInput: api.LatestInput()}},
	} {
		if _, err := r.Wait(context.Background(), u); !errors.Is(err, api.CodeUnsupported) {
			t.Errorf("Wait(%+v): %v; want unsupported", u, err)
		}
	}
	if _, err := r.Screen(api.ViewSpec{AfterInput: api.InputRef{Seq: 1}}); !errors.Is(err, api.CodeUnsupported) {
		t.Errorf("Screen after input: %v; want unsupported", err)
	}
}

func TestConcurrentReads(t *testing.T) {
	p := sessiontest.Start(t, session.Config{}, api.FeedOptions{})
	r := follow(t, p.Session, Options{})
	const lines = 200
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				switch i {
				case 0:
					if _, err := r.Screen(api.ViewSpec{Format: api.FormatGrid}); err != nil {
						t.Error(err)
						return
					}
				case 1:
					if _, err := r.Info(); err != nil {
						t.Error(err)
						return
					}
				case 2:
					_, _ = r.Mode()
					_ = r.Seq()
					select {
					case <-r.Changed():
					case <-stop:
					}
				case 3:
					since := r.Seq()
					if _, err := r.Wait(context.Background(), api.Until{
						Any: []api.Condition{{Changed: true, Since: since}}, Timeout: api.Duration(20 * time.Millisecond),
					}); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	for i := range lines {
		p.Write(fmt.Sprintf("line %d\r\n", i))
	}
	wait(t, r, api.Condition{Text: fmt.Sprintf("line %d", lines-1)}, api.OutcomeMet)
	close(stop)
	wg.Wait()
	sameScreen(t, r, p.Session)
}

func derefOr(p *uint64) any {
	if p == nil {
		return "no offset"
	}
	return *p
}
