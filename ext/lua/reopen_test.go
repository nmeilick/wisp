package lua

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// topicDropper is a service whose topics streams the test ends as a manager replaced by another ends them: with
// reason shutdown. Streams opened afterwards work.
type topicDropper struct {
	wisp.Service
	mu     sync.Mutex
	open   []*dropTopics
	opened int
	tries  int   // every Topics call
	fail   error // what opening fails with, when set
}

func (d *topicDropper) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	d.mu.Lock()
	d.tries++
	fail := d.fail
	d.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	s, err := d.Service.Topics(ctx, group, o)
	if err != nil {
		return nil, err
	}
	t := &dropTopics{TopicStream: s}
	d.mu.Lock()
	d.open = append(d.open, t)
	d.opened++
	d.mu.Unlock()
	return t, nil
}

func (d *topicDropper) dropAll() {
	d.mu.Lock()
	all := d.open
	d.open = nil
	d.mu.Unlock()
	for _, t := range all {
		t.mu.Lock()
		t.dropped = true
		t.mu.Unlock()
		_ = t.TopicStream.Close(context.Background())
	}
}

type dropTopics struct {
	wisp.TopicStream
	mu      sync.Mutex
	dropped bool
	closes  int
}

func (t *dropTopics) Close(ctx context.Context) error {
	t.mu.Lock()
	t.closes++
	t.mu.Unlock()
	return t.TopicStream.Close(ctx)
}

func (t *dropTopics) Recv(ctx context.Context) (api.Frame, error) {
	f, err := t.TopicStream.Recv(ctx)
	t.mu.Lock()
	dropped := t.dropped
	t.mu.Unlock()
	if _, ok := f.(api.End); ok && dropped {
		return api.End{Reason: api.EndShutdown}, nil
	}
	return f, err
}

func TestTheKeyboardComesBackAfterTheManagerWentAway(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	if _, err := svc.PutGroup(context.Background(), "g", api.GroupSpec{}); err != nil {
		t.Fatal(err)
	}
	d := &topicDropper{Service: svc}
	cfg := script(`
		kb, changes = false, 0
		wisp.on("keyboard", function(on) kb = on; changes = changes + 1 end)
	`)
	cfg.Service, cfg.Group, cfg.Keyboard = d, "g", true
	x, _ := start(t, cfg)
	wait := func(what, src, want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for eval(t, x, src)[0] != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s never happened", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wait("the keyboard", "return tostring(kb)", "true")
	d.dropAll()
	wait("the keyboard lost and back", "return tostring(kb and changes >= 3)", "true")
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opened != 2 {
		t.Fatalf("the topics stream opened %d times", d.opened)
	}
}

// eventDropper is a service whose events streams the test ends with reason shutdown; while held, opening a new one
// waits, as while no manager listens.
type eventDropper struct {
	wisp.Service
	mu     sync.Mutex
	open   []*dropEvents
	held   chan struct{}
	opened int
}

func (d *eventDropper) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	d.mu.Lock()
	held := d.held
	d.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s, err := d.Service.Events(ctx, f)
	if err != nil {
		return nil, err
	}
	e := &dropEvents{EventStream: s}
	d.mu.Lock()
	d.open = append(d.open, e)
	d.opened++
	d.mu.Unlock()
	return e, nil
}

// drop ends every events stream and holds new ones until release.
func (d *eventDropper) drop() (release func()) {
	d.mu.Lock()
	all := d.open
	d.open = nil
	held := make(chan struct{})
	d.held = held
	d.mu.Unlock()
	for _, e := range all {
		e.mu.Lock()
		e.dropped = true
		e.mu.Unlock()
		_ = e.EventStream.Close(context.Background())
	}
	return func() {
		d.mu.Lock()
		d.held = nil
		d.mu.Unlock()
		close(held)
	}
}

type dropEvents struct {
	wisp.EventStream
	mu      sync.Mutex
	dropped bool
}

func (e *dropEvents) Recv(ctx context.Context) (api.Frame, error) {
	f, err := e.EventStream.Recv(ctx)
	e.mu.Lock()
	dropped := e.dropped
	e.mu.Unlock()
	if _, ok := f.(api.End); ok && dropped {
		return api.End{Reason: api.EndShutdown}, nil
	}
	return f, err
}

func TestMembersThatChangedWhileTheManagerWasAwayAreReported(t *testing.T) {
	ctx := context.Background()
	svc := wisptest.New(wisptest.Options{})
	if _, err := svc.Start(ctx, api.Spec{Group: "g", Member: "a", Program: api.Program{Argv: []string{"sh"}}}); err != nil {
		t.Fatal(err)
	}
	d := &eventDropper{Service: svc}
	cfg := script(`
		seen = {}
		wisp.on("added", function(_, name) table.insert(seen, "added " .. name) end)
		wisp.on("ended", function(_, name) table.insert(seen, "ended " .. name) end)
	`)
	cfg.Service, cfg.Group = d, "g"
	x, _ := start(t, cfg)
	eval(t, x, `return 1`) // the runtime connected before its main module ran
	release := d.drop()
	b, err := svc.Start(ctx, api.Spec{Group: "g", Member: "b", Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		t.Fatal(err)
	}
	svc.Script(b.ID()).Exit(0)
	release()
	deadline := time.Now().Add(10 * time.Second)
	for eval(t, x, `return table.concat(seen, ",")`)[0] != "added b,ended b" {
		if time.Now().After(deadline) {
			t.Fatalf("seen %q", eval(t, x, `return table.concat(seen, ",")`)[0])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAShutDownServerStopsTheTopicsStreamQuietly(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	if _, err := svc.PutGroup(context.Background(), "g", api.GroupSpec{}); err != nil {
		t.Fatal(err)
	}
	d := &topicDropper{Service: svc}
	var log bytes.Buffer
	cfg := script(`kb = false; wisp.on("keyboard", function(on) kb = on end)`)
	cfg.Service, cfg.Group, cfg.Keyboard = d, "g", true
	cfg.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))
	x, _ := start(t, cfg)
	deadline := time.Now().Add(10 * time.Second)
	for eval(t, x, "return tostring(kb)")[0] != "true" {
		if time.Now().After(deadline) {
			t.Fatal("no keyboard")
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.mu.Lock()
	first := d.open[0]
	d.fail = api.Errorf(api.CodeClosed, "the server was shut down")
	d.mu.Unlock()
	d.dropAll()
	// After one attempt the follower stops: it closes the old stream before the attempt and on its way out.
	for {
		first.mu.Lock()
		closes := first.closes
		first.mu.Unlock()
		if closes >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the follower did not stop; the stream was closed %d times", closes)
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.mu.Lock()
	tries := d.tries
	d.mu.Unlock()
	if tries != 2 || log.Len() > 0 {
		t.Fatalf("%d attempts to open topics; logged %q", tries, log.String())
	}
}
