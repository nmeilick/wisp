package lua

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// fakeService is a minimal in-memory wisp.Service: one group, its sessions, an events stream, and a topics
// stream. Methods the tests do not use are left to the embedded nil interface.
type fakeService struct {
	wisp.Service
	mu       sync.Mutex
	group    api.GroupInfo
	sessions map[api.ID]*fakeSession
	order    []api.ID
	live     chan api.Frame
	topics   *fakeTopics
	started  []api.Spec
}

func newFakeService(group string, members ...string) *fakeService {
	f := &fakeService{
		group:    api.GroupInfo{Name: group},
		sessions: map[api.ID]*fakeSession{},
		live:     make(chan api.Frame, 16),
		topics:   newFakeTopics(),
	}
	for i, m := range members {
		f.add(fmt.Sprintf("s%d", i+1), group, m, i+1)
	}
	return f
}

func (f *fakeService) add(id, group, member string, number int) *fakeSession {
	s := &fakeSession{id: api.ID(id), screen: "screen of " + member}
	s.info = api.SessionInfo{
		ID: api.ID(id), Number: number, Group: group, Member: member,
		Process: &api.ProcessInfo{State: api.StateRunning, Argv: []string{"sh"}, Dir: "/srv",
			Foreground: &api.Foreground{Pgid: 9, Name: "vim"}},
		Terminal: &api.TerminalInfo{Cols: 80, Rows: 24, Title: "notes.txt", Dir: &api.WorkDir{Path: "/srv/secret"}},
		Activity: &api.ActivityInfo{},
		Shell:    &api.ShellInfo{State: api.ShellPrompt, PromptSeq: 7, LastLine: "$ secret"},
	}
	f.sessions[s.id] = s
	f.order = append(f.order, s.id)
	return s
}

func (f *fakeService) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	if name != f.group.Name {
		return api.GroupInfo{}, api.Errorf(api.CodeNoGroup, "no group %q", name)
	}
	return f.group, nil
}

func (f *fakeService) Events(ctx context.Context, filter api.EventFilter) (wisp.EventStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var snap []api.Frame
	for _, id := range f.order {
		snap = append(snap, api.Upsert{ID: id, Session: f.sessions[id].info})
	}
	snap = append(snap, api.Synced{})
	return &fakeEvents{snap: snap, live: f.live}, nil
}

func (f *fakeService) Session(id api.ID) wisp.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		return s
	}
	return &fakeSession{id: id, missing: true}
}

func (f *fakeService) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, spec)
	return &fakeSession{id: "new"}, nil
}

func (f *fakeService) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	return f.topics, nil
}

type fakeEvents struct {
	snap []api.Frame
	live chan api.Frame
}

func (e *fakeEvents) Recv(ctx context.Context) (api.Frame, error) {
	if len(e.snap) > 0 {
		f := e.snap[0]
		e.snap = e.snap[1:]
		return f, nil
	}
	select {
	case f, ok := <-e.live:
		if !ok {
			return nil, io.EOF
		}
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *fakeEvents) Close(ctx context.Context) error { return nil }

type fakeSession struct {
	wisp.Session
	id      api.ID
	info    api.SessionInfo
	missing bool

	mu          sync.Mutex
	screen      string
	screenDelay time.Duration
	inputs      []api.Batch
	patches     []api.SessionPatch
	stopped     bool
}

func (s *fakeSession) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patches = append(s.patches, p)
	return s.info, nil
}

func (s *fakeSession) ID() api.ID { return s.id }

func (s *fakeSession) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	if s.missing {
		return api.Screen{}, api.Errorf(api.CodeNoSession, "no session")
	}
	if s.screenDelay > 0 {
		select {
		case <-time.After(s.screenDelay):
		case <-ctx.Done():
			return api.Screen{}, ctx.Err()
		}
	}
	return api.Screen{Text: s.screen, Cols: 80, Rows: 24}, nil
}

// Wait meets at once and reports the screen, a command record, and an alert hit, as a server holding them would.
func (s *fakeSession) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	met := 0
	return api.WaitResult{Outcome: api.OutcomeMet, Met: &met, Seq: 9, Screen: &api.Screen{Text: s.screen},
		Command: &api.Command{N: 1, Line: "make", Head: "output"}, Hits: []api.AlertHit{{N: 1, Line: "secret"}}}, nil
}

func (s *fakeSession) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputs = append(s.inputs, b)
	return api.InputResult{InputSeq: uint64(len(s.inputs))}, nil
}

func (s *fakeSession) Stop(ctx context.Context, o api.StopOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return nil
}

type fakeTopics struct {
	in   chan api.Frame
	sent chan api.Frame
}

func newFakeTopics() *fakeTopics {
	return &fakeTopics{in: make(chan api.Frame, 16), sent: make(chan api.Frame, 16)}
}

func (t *fakeTopics) Ready() api.Ready { return api.Ready{Client: "me"} }

func (t *fakeTopics) Recv(ctx context.Context) (api.Frame, error) {
	select {
	case f := <-t.in:
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *fakeTopics) Send(ctx context.Context, f api.Frame) error {
	t.sent <- f
	return nil
}

func (t *fakeTopics) Close(ctx context.Context) error { return nil }

// allowAll grants everything; deny refuses the listed actions with forbidden.
func allowAll() wisp.Authorizer {
	return wisp.AuthorizerFunc(func(context.Context, api.Principal, api.Action, api.Target) error { return nil })
}

func deny(actions ...api.Action) wisp.Authorizer {
	return wisp.AuthorizerFunc(func(_ context.Context, _ api.Principal, a api.Action, _ api.Target) error {
		for _, d := range actions {
			if a == d {
				return api.Errorf(api.CodeForbidden, "%s is not allowed", a)
			}
		}
		return nil
	})
}

// fakeClock fires timers only when advanced.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

// Advance moves the clock and runs the timers that came due, in order.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	keep := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped:
		case !t.at.After(c.now):
			due = append(due, t)
		default:
			keep = append(keep, t)
		}
	}
	c.timers = keep
	c.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

// fakeCanvas records text by row.
type fakeCanvas struct {
	cols, rows int
	lines      []([]rune)
	spans      map[int]string
}

func newFakeCanvas(cols, rows int) *fakeCanvas {
	c := &fakeCanvas{cols: cols, rows: rows, spans: map[int]string{}}
	for range rows {
		c.lines = append(c.lines, []rune(strings.Repeat(" ", cols)))
	}
	return c
}

func (c *fakeCanvas) Size() (int, int)      { return c.cols, c.rows }
func (c *fakeCanvas) Width(text string) int { return textWidth(text) }

func (c *fakeCanvas) Text(row, col int, text, tone string, span int) int {
	for _, r := range text {
		if row >= 1 && row <= c.rows && col >= 1 && col <= c.cols {
			c.lines[row-1][col-1] = r
		}
		col++
	}
	if span != 0 {
		c.spans[span] = text
	}
	return col
}

func (c *fakeCanvas) Fill(row, col, rows, cols int, tone string, ch rune) {
	for r := row; r < row+rows; r++ {
		for k := col; k < col+cols; k++ {
			c.Text(r, k, string(ch), tone, 0)
		}
	}
}

func (c *fakeCanvas) Box(row, col, rows, cols int, tone, kind string) {
	c.Fill(row, col, 1, cols, tone, '─')
	c.Fill(row+rows-1, col, 1, cols, tone, '─')
	c.Fill(row, col, rows, 1, tone, '│')
	c.Fill(row, col+cols-1, rows, 1, tone, '│')
	c.Text(row, col, "╭", tone, 0)
	c.Text(row, col+cols-1, "╮", tone, 0)
	c.Text(row+rows-1, col, "╰", tone, 0)
	c.Text(row+rows-1, col+cols-1, "╯", tone, 0)
}

func (c *fakeCanvas) String() string {
	out := make([]string, len(c.lines))
	for i, l := range c.lines {
		out[i] = strings.TrimRight(string(l), " ")
	}
	return strings.Join(out, "\n")
}

// start runs an extension until the test ends and returns once its main module ran. The run's result arrives on
// the returned channel.
func start(t *testing.T, cfg Config) (*Runtime, <-chan error) {
	t.Helper()
	if cfg.Name == "" {
		cfg.Name = "test"
	}
	if cfg.Authorizer == nil {
		cfg.Authorizer = allowAll()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(testWriter{t}, nil))
	}
	x, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		done <- x.Run(ctx)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	// A job runs only after the main module, so this returns once it ran (or Run already ended).
	_ = x.do(ctx, func() {})
	return x, done
}

// script is a one-module extension config.
func script(src string) Config {
	return Config{Modules: []Module{{Name: "main", Source: src}}}
}

// eval runs Lua in a callback of the running extension and returns its results as Go strings via tostring.
func eval(t *testing.T, x *Runtime, src string) []string {
	t.Helper()
	var out []string
	var runErr error
	done := make(chan struct{})
	err := x.do(context.Background(), func() {
		clo, err := x.r.CompileAndLoadLuaChunk("eval", []byte(src), rt.TableValue(x.r.GlobalEnv()))
		if err != nil {
			runErr = err
			close(done)
			return
		}
		x.invoke("eval", rt.FunctionValue(clo), nil, false, func(vals []rt.Value, err error) {
			runErr = err
			for _, v := range vals {
				s, _ := v.ToString()
				if v.IsNil() {
					s = "nil"
				}
				out = append(out, s)
			}
			close(done)
		})
	})
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("eval did not finish")
	}
	if runErr != nil {
		t.Fatalf("eval %q: %v", src, runErr)
	}
	return out
}

type memStore struct {
	mu   sync.Mutex
	data []byte
}

func (m *memStore) Load(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data, nil
}

func (m *memStore) Save(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = append([]byte(nil), data...)
	return nil
}

func (m *memStore) get() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data
}

// fakeUI records what the extension opens and closes. The runtime calls it on its own goroutine only.
type fakeUI struct {
	lastLayer int
	layers    []int
	closed    map[int]bool
	placed    map[string]Placement
	focus     string
	redraws   atomic.Int32
}

func newFakeUI() *fakeUI { return &fakeUI{closed: map[int]bool{}, placed: map[string]Placement{}} }

func (u *fakeUI) Window() (int, int)      { return 80, 24 }
func (u *fakeUI) Area() Rect              { return Rect{Col: 1, Row: 1, Cols: 80, Rows: 23} }
func (u *fakeUI) Width(text string) int   { return textWidth(text) }
func (u *fakeUI) Icon(name string) string { return map[string]string{"ok": "+"}[name] }
func (u *fakeUI) Place(member string, p Placement) error {
	u.placed[member] = p
	return nil
}
func (u *fakeUI) Unplace(member string) error {
	delete(u.placed, member)
	return nil
}
func (u *fakeUI) Focus(member string, layer int) error {
	u.focus = member
	return nil
}
func (u *fakeUI) Focused() (string, string, int) { return "member", u.focus, 0 }
func (u *fakeUI) PassKey(string) error           { return nil }
func (u *fakeUI) OpenBand(int, BandSpec) error   { return nil }
func (u *fakeUI) OpenLayer(id int, _ LayerSpec) error {
	u.lastLayer = id
	u.layers = append(u.layers, id)
	return nil
}
func (u *fakeUI) MoveLayer(int, LayerSpec) error { return nil }
func (u *fakeUI) Close(id int) error {
	u.closed[id] = true
	return nil
}
func (u *fakeUI) CustomBoxFrames(bool) {}
func (u *fakeUI) Redraw()              { u.redraws.Add(1) }

// testWriter sends log lines to the test's log.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func (f *fakeService) List(ctx context.Context, filter api.Filter) ([]api.SessionInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []api.SessionInfo
	for _, id := range f.order {
		out = append(out, f.sessions[id].info)
	}
	return out, nil
}

func (f *fakeService) Groups(ctx context.Context) ([]api.GroupInfo, error) {
	return []api.GroupInfo{f.group}, nil
}

// fakeLauncher records what the launcher asks of its host.
type fakeLauncher struct {
	mu   sync.Mutex
	quit int
}

func (l *fakeLauncher) Info() LauncherInfo     { return LauncherInfo{DetachKey: "Ctrl-q"} }
func (l *fakeLauncher) LastDetached() []string { return nil }
func (l *fakeLauncher) Attach(context.Context, string, AttachRequest) (Outcome, error) {
	return Outcome{Kind: "detached"}, nil
}
func (l *fakeLauncher) NewShell(context.Context) (api.ID, error)   { return "s9", nil }
func (l *fakeLauncher) Copy(context.Context, api.ID) error         { return nil }
func (l *fakeLauncher) History(context.Context, api.ID) error      { return nil }
func (l *fakeLauncher) Play(context.Context, string) (int, error)  { return 0, nil }
func (l *fakeLauncher) Entries() ([]StartEntry, error)             { return nil, nil }
func (l *fakeLauncher) Pick(PickRequest) error                     { return nil }
func (l *fakeLauncher) Start(context.Context, string) (int, error) { return 0, nil }
func (l *fakeLauncher) Quit(code int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.quit = code
}

func (f *fakeService) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p.Type != "" {
		f.group.Policy.Type = p.Type
	}
	return f.group, nil
}

// blockingUI is a fakeUI whose Place blocks until release is closed.
type blockingUI struct {
	*fakeUI
	release chan struct{}
}

func (u *blockingUI) Place(member string, p Placement) error {
	<-u.release
	return nil
}
