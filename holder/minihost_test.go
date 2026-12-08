package holder_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/pty"
	"github.com/nmeilick/wisp/term"
)

// testFactory hosts real sessions, or the mini host when the spec's meta asks for it. The mini host carries a
// program and its terminal across exec, as the self-upgrade tests need.
type testFactory struct{}

func (testFactory) New(ctx context.Context, p holder.HostParams) (holder.Host, error) {
	if p.Spec.Meta["holder-test"] == "rec" {
		h, err := holder.SessionFactory{}.New(ctx, p)
		if err != nil {
			return nil, err
		}
		return &recHost{Host: h, file: p.Spec.Meta["holder-rec"]}, nil
	}
	if p.Spec.Meta["holder-test"] != "mini" {
		return holder.SessionFactory{}.New(ctx, p)
	}
	proc, err := pty.Start(ctx, pty.Spec{Argv: p.Spec.Program.Argv, Env: p.Spec.Program.Env,
		Size: pty.Size{Cols: uint16(p.Spec.Cols), Rows: uint16(p.Spec.Rows)}})
	if err != nil {
		return nil, api.Invalid("program.argv", "%v", err)
	}
	t, err := term.New(term.Options{Cols: p.Spec.Cols, Rows: p.Spec.Rows})
	if err != nil {
		proc.Kill()
		return nil, err
	}
	return startMini(p, proc, t, time.Now()), nil
}

func (testFactory) Check(ctx context.Context, p holder.HostParams, state []byte) error {
	if testVersion() == "breakall" {
		return errors.New("deliberately broken build")
	}
	if p.Spec.Meta["holder-test"] != "mini" {
		return holder.SessionFactory{}.Check(ctx, p, state)
	}
	var ms miniState
	if err := api.DecodeLenient(state, &ms); err != nil {
		return err
	}
	t, err := term.Restore(ms.Snap, term.Options{})
	if err != nil {
		return err
	}
	return t.Close()
}

func (testFactory) Restore(ctx context.Context, p holder.HostParams, state []byte, h pty.Handoff) (holder.Host, string, error) {
	if state != nil && testVersion() == "breaklive" {
		return nil, "", errors.New("deliberately broken build")
	}
	if p.Spec.Meta["holder-test"] != "mini" {
		return holder.SessionFactory{}.Restore(ctx, p, state, h)
	}
	var ms miniState
	if state != nil {
		if err := api.DecodeLenient(state, &ms); err != nil {
			return nil, "", err
		}
	}
	proc, err := pty.Adopt(h)
	if err != nil {
		return nil, "", err
	}
	method := "snapshot"
	t, err := term.Restore(ms.Snap, term.Options{})
	if err != nil {
		sz, _ := proc.Size()
		method = "replay"
		if t, err = term.New(term.Options{Cols: int(sz.Cols), Rows: int(sz.Rows)}); err != nil {
			return nil, "", err
		}
		raw, _ := p.Ring.Since(p.Ring.Oldest())
		t.Write(raw)
	}
	return startMini(p, proc, t, ms.Started), method, nil
}

type miniState struct {
	Snap    []byte    `json:"snap"`
	Started time.Time `json:"started"`
}

// mini is a small host over a PTY and a terminal.
type mini struct {
	unsupported
	p       holder.HostParams
	proc    *pty.Process
	started time.Time

	mu     sync.Mutex
	t      *term.Terminal
	exit   *api.Exit
	ended  time.Time
	inRead atomic.Bool
}

func startMini(p holder.HostParams, proc *pty.Process, t *term.Terminal, started time.Time) *mini {
	m := &mini{p: p, proc: proc, t: t, started: started}
	go m.read()
	m.event()
	return m
}

func (m *mini) event() {
	if m.p.Sink != nil {
		m.p.Sink(holder.Event{Sections: []api.Section{api.SectionProcess}})
	}
}

func (m *mini) read() {
	buf := make([]byte, 32<<10)
	for {
		m.inRead.Store(true)
		n, err := m.proc.Read(buf)
		m.inRead.Store(false)
		if n > 0 {
			m.mu.Lock()
			m.t.Write(buf[:n])
			m.p.Ring.Append(buf[:n])
			m.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	st, _ := m.proc.Wait()
	code := st.Code
	m.mu.Lock()
	m.exit = &api.Exit{Code: &code}
	m.ended = time.Now()
	m.mu.Unlock()
	m.event()
}

func (m *mini) ID() api.ID { return m.p.ID }

func (m *mini) Status(context.Context) (api.SessionInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cols, rows := m.t.Size()
	pi := &api.ProcessInfo{State: api.StateRunning, Transport: api.TransportPTY, PID: m.proc.Pid(),
		Argv: m.p.Spec.Program.Argv, Started: m.started}
	if m.exit != nil {
		pi.State, pi.Exit, pi.Ended = api.StateEnded, m.exit, m.ended
	}
	return api.SessionInfo{ID: m.p.ID, Process: pi, Terminal: &api.TerminalInfo{Cols: cols, Rows: rows},
		Activity: &api.ActivityInfo{Offset: m.p.Ring.End()}}, nil
}

func (m *mini) Screen(_ context.Context, v api.ViewSpec) (api.Screen, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.t.Screen(v)
}

func (m *mini) Input(_ context.Context, b api.Batch) (api.InputResult, error) {
	var sb strings.Builder
	for _, s := range b.Steps {
		sb.WriteString(s.Text)
	}
	_, err := m.proc.Write([]byte(sb.String()))
	return api.InputResult{}, err
}

func (m *mini) Resize(_ context.Context, cols, rows int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.t.Resize(cols, rows)
	return m.proc.Resize(pty.Size{Cols: uint16(cols), Rows: uint16(rows)})
}

func (m *mini) Stop(ctx context.Context, _ api.StopOptions) error {
	_, err := m.proc.Stop(ctx, time.Second)
	return err
}

func (m *mini) Remove(context.Context, api.RemoveOptions) error {
	m.proc.Kill()
	if m.p.Sink != nil {
		m.p.Sink(holder.Event{Removed: true})
	}
	return nil
}

func (m *mini) Close() error {
	m.proc.Kill()
	return m.proc.Close()
}

func (m *mini) Snapshot(context.Context) ([]byte, error) {
	m.mu.Lock()
	snap, err := m.t.Snapshot()
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return api.Encode(miniState{Snap: snap, Started: m.started})
}

// Freeze pauses the PTY and waits until the reader went back into Read, so the last chunk it read is in the
// terminal and the ring before the snapshot.
func (m *mini) Freeze(ctx context.Context) (holder.Frozen, error) {
	m.proc.Pause()
	for !m.inRead.Load() {
		if ctx.Err() != nil {
			m.proc.Resume()
			return holder.Frozen{}, ctx.Err()
		}
		time.Sleep(time.Millisecond)
	}
	state, err := m.Snapshot(ctx)
	if err == nil {
		var h pty.Handoff
		if h, err = m.proc.Handoff(); err == nil {
			return holder.Frozen{State: state, Handoff: h, Thaw: m.proc.Resume}, nil
		}
	}
	m.proc.Resume()
	return holder.Frozen{}, err
}

// unsupported answers the methods the mini host leaves out.
type unsupported struct{}

var errNo = api.Errorf(api.CodeUnsupported, "not in the test host")

func (unsupported) Patch(context.Context, api.SessionPatch) (api.SessionInfo, error) {
	return api.SessionInfo{}, errNo
}
func (unsupported) Wait(context.Context, api.Until) (api.WaitResult, error) {
	return api.WaitResult{}, errNo
}
func (unsupported) Respawn(context.Context, api.RespawnOptions) (api.SessionInfo, error) {
	return api.SessionInfo{}, errNo
}
func (unsupported) Ack(context.Context, api.Ack) (api.SessionInfo, error) {
	return api.SessionInfo{}, errNo
}
func (unsupported) Commands(context.Context, api.CommandsQuery) ([]api.Command, error) {
	return nil, errNo
}
func (unsupported) Alerts(context.Context) ([]api.Alert, error)          { return nil, errNo }
func (unsupported) PutAlert(context.Context, api.Alert) error            { return errNo }
func (unsupported) DeleteAlert(context.Context, string) error            { return errNo }
func (unsupported) Recording(context.Context) (api.Recording, error)     { return api.Recording{}, errNo }
func (unsupported) MarkRecording(context.Context, api.MarkRequest) error { return errNo }
func (unsupported) StartRecording(context.Context, api.RecordingSpec) (api.Recording, error) {
	return api.Recording{}, errNo
}
func (unsupported) RotateRecording(context.Context) (api.Recording, error) {
	return api.Recording{}, errNo
}
func (unsupported) StopRecording(context.Context) (api.Recording, error) {
	return api.Recording{}, errNo
}
func (unsupported) Clients(context.Context) ([]api.ClientInfo, error) { return nil, errNo }
func (unsupported) Detach(context.Context, api.ID) error              { return errNo }
func (unsupported) Attach(context.Context, api.AttachOptions) (wisp.Attachment, error) {
	return nil, errNo
}
func (unsupported) Feed(context.Context, api.FeedOptions) (wisp.Feed, error)    { return nil, errNo }
func (unsupported) Lease(context.Context, api.LeaseOptions) (wisp.Lease, error) { return nil, errNo }
