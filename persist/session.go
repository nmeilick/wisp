package persist

import (
	"context"
	"encoding/json/v2"
	"io"
	"slices"
	"sync"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
	"github.com/nmeilick/wisp/vt"
)

// session is an ended session restored from its file. It keeps the compressed file in memory and rebuilds a terminal
// from the redraw for each read of the picture, so a restored session costs little more than its file.
//
// It reads like any ended session: status, screens, waits (which end at once with outcome ended unless the final
// picture satisfies them), command records, alerts, and attach streams that deliver the final picture and end. Calls
// that would change it fail: input, resize, recordings, and writer streams with ended, as on any ended session; patch,
// alert changes, and respawn with unsupported, since nothing of the program is left to restart.
type session struct {
	id     api.ID
	data   []byte // the file, compressed
	info   []byte // the session object as JSON, so status needs no decompression
	limits api.Limits

	mu     sync.Mutex
	number int
	start  uint64 // the start seq that ends the replayed picture at the saved seq; 0 until known
}

var _ Session = (*session)(nil)

func newSession(data []byte, r *record, limits api.Limits) (*session, error) {
	info, err := json.Marshal(&r.Info)
	if err != nil {
		return nil, err
	}
	return &session{id: r.Info.ID, data: data, info: info, limits: limits, number: r.Info.Number}, nil
}

// load decodes the file again; it decoded once when it was read, so a failure here means memory was damaged.
func (s *session) load() (*record, error) {
	r, err := decode(s.data)
	if err != nil {
		return nil, api.Errorf(api.CodeDamaged, "the saved session %s: %v", s.id, err)
	}
	s.mu.Lock()
	r.Info.Number = s.number
	s.mu.Unlock()
	return r, nil
}

// terminal recreates the final picture on a fresh terminal. Replaying the redraw counts changes of its own, so the
// terminal starts that many seqs early and ends at the seq the session had: a view or wait since a seq the session
// reported sees no change the session did not have.
func (s *session) terminal(r *record) (*term.Terminal, error) {
	s.mu.Lock()
	start := s.start
	s.mu.Unlock()
	if start == 0 {
		t, err := s.replay(r, 1)
		if err != nil {
			return nil, err
		}
		start = 1
		if n := t.Seq() - 1; r.Seq > n {
			start = r.Seq - n
		}
		t.Close()
		s.mu.Lock()
		s.start = start
		s.mu.Unlock()
	}
	return s.replay(r, start)
}

func (s *session) replay(r *record, start uint64) (*term.Terminal, error) {
	t, err := term.New(term.Options{
		Cols: r.Cols, Rows: r.Rows, ScrollbackBytes: vt.Unlimited, Limits: s.limits,
		StartSeq: start, StartOffset: r.Offset,
	})
	if err != nil {
		return nil, err
	}
	if err := t.Write(r.Redraw); err != nil {
		t.Close()
		return nil, err
	}
	if r.Info.Terminal != nil {
		t.SetHiddenInput(r.Info.Terminal.HiddenInput)
	}
	t.SetEnded()
	return t, nil
}

func (s *session) errReadOnly() error {
	return api.Errorf(api.CodeUnsupported, "session %s was restored from disk after its program ended and cannot change",
		s.id)
}

func (s *session) errEnded() error {
	return api.Errorf(api.CodeEnded, "session %s has ended", s.id)
}

// ID returns the session's ID.
func (s *session) ID() api.ID { return s.id }

// Renumber changes the number the session reports.
func (s *session) Renumber(number int) {
	s.mu.Lock()
	s.number = number
	s.mu.Unlock()
}

// Status returns the final session object.
func (s *session) Status(context.Context) (api.SessionInfo, error) {
	var in api.SessionInfo
	if err := json.Unmarshal(s.info, &in); err != nil {
		return in, api.Errorf(api.CodeDamaged, "the saved session %s: %v", s.id, err)
	}
	s.mu.Lock()
	in.Number = s.number
	s.mu.Unlock()
	return in, nil
}

// Patch fails with unsupported.
func (s *session) Patch(context.Context, api.SessionPatch) (api.SessionInfo, error) {
	return api.SessionInfo{}, s.errReadOnly()
}

// Screen renders the final picture.
func (s *session) Screen(_ context.Context, v api.ViewSpec) (api.Screen, error) {
	if err := v.Validate(s.limits); err != nil {
		return api.Screen{}, err
	}
	r, err := s.load()
	if err != nil {
		return api.Screen{}, err
	}
	t, err := s.terminal(r)
	if err != nil {
		return api.Screen{}, err
	}
	defer t.Close()
	return t.Screen(v)
}

// Wait checks the condition once against the final picture.
func (s *session) Wait(_ context.Context, u api.Until) (api.WaitResult, error) {
	if err := u.Validate(s.limits); err != nil {
		return api.WaitResult{}, err
	}
	r, err := s.load()
	if err != nil {
		return api.WaitResult{}, err
	}
	t, err := s.terminal(r)
	if err != nil {
		return api.WaitResult{}, err
	}
	defer t.Close()
	w, err := t.Wait(u)
	if err != nil {
		return api.WaitResult{}, err
	}
	res, _ := w.Check() // an ended terminal always decides
	return res, nil
}

// Input fails with ended.
func (s *session) Input(context.Context, api.Batch) (api.InputResult, error) {
	return api.InputResult{}, s.errEnded()
}

// Resize fails with ended.
func (s *session) Resize(context.Context, int, int) error { return s.errEnded() }

// Stop does nothing, as for any ended session.
func (s *session) Stop(context.Context, api.StopOptions) error { return nil }

// StopWith does nothing.
func (s *session) StopWith(context.Context, api.StopOptions, api.EndedBy) error { return nil }

// Respawn fails with unsupported: start the program again as a new session.
func (s *session) Respawn(context.Context, api.RespawnOptions) (api.SessionInfo, error) {
	return api.SessionInfo{}, api.Errorf(api.CodeUnsupported,
		"session %s was restored from disk and cannot be respawned; start its program as a new session", s.id)
}

// Remove succeeds; the manager forgets the session and the store deletes its file.
func (s *session) Remove(context.Context, api.RemoveOptions) error { return nil }

// Ack succeeds and changes nothing: the saved attention stays as it was.
func (s *session) Ack(ctx context.Context, _ api.Ack) (api.SessionInfo, error) { return s.Status(ctx) }

// Commands returns the saved command records, oldest first.
func (s *session) Commands(_ context.Context, q api.CommandsQuery) ([]api.Command, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	r, err := s.load()
	if err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(r.Commands, func(c api.Command) bool { return c.N <= q.After })
	if q.Last > 0 && len(out) > q.Last {
		out = out[len(out)-q.Last:]
	}
	return out, nil
}

// Alerts returns the saved alerts.
func (s *session) Alerts(context.Context) ([]api.Alert, error) {
	r, err := s.load()
	if err != nil {
		return nil, err
	}
	return r.Alerts, nil
}

// PutAlert fails with unsupported.
func (s *session) PutAlert(context.Context, api.Alert) error { return s.errReadOnly() }

// DeleteAlert fails with unsupported.
func (s *session) DeleteAlert(context.Context, string) error { return s.errReadOnly() }

// Recording reports no recording.
func (s *session) Recording(context.Context) (api.Recording, error) { return api.Recording{}, nil }

// StartRecording fails with ended.
func (s *session) StartRecording(context.Context, api.RecordingSpec) (api.Recording, error) {
	return api.Recording{}, s.errEnded()
}

// MarkRecording fails with no_recording.
func (s *session) MarkRecording(context.Context, api.MarkRequest) error { return errNoRecording() }

// RotateRecording fails with no_recording.
func (s *session) RotateRecording(context.Context) (api.Recording, error) {
	return api.Recording{}, errNoRecording()
}

// StopRecording fails with no_recording.
func (s *session) StopRecording(context.Context) (api.Recording, error) {
	return api.Recording{}, errNoRecording()
}

func errNoRecording() error { return api.Errorf(api.CodeNoRecording, "no recording runs") }

// Clients returns none.
func (s *session) Clients(context.Context) ([]api.ClientInfo, error) { return nil, nil }

// Detach fails with no_client.
func (s *session) Detach(_ context.Context, client api.ID) error {
	return api.Errorf(api.CodeNoClient, "no client %s", client)
}

// Attach opens a stream that delivers the final picture and the exit, then ends.
func (s *session) Attach(_ context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	if err := o.Validate(s.limits); err != nil {
		return nil, err
	}
	role := o.Role
	switch role {
	case "":
		role = api.RoleViewer
	case api.RoleWriter:
		return nil, s.errEnded()
	}
	r, err := s.load()
	if err != nil {
		return nil, err
	}
	t, err := s.terminal(r)
	if err != nil {
		return nil, err
	}
	redraw, err := t.Redraw(o.History)
	have := int(t.Info().Terminal.History)
	t.Close()
	if err != nil {
		return nil, err
	}
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		return nil, err
	}
	frames := []api.Frame{api.Reset{
		Cols: r.Cols, Rows: r.Rows, AltScreen: r.AltScreen, Offset: r.Offset, Seq: r.Seq,
		Redraw: len(redraw), History: min(o.History, have),
	}}
	for len(redraw) > 0 {
		n := min(len(redraw), redrawChunk)
		frames = append(frames, api.Redraw{Data: redraw[:n:n]})
		redraw = redraw[n:]
	}
	if r.Info.Process.Exit != nil {
		frames = append(frames, api.Exited{Exit: *r.Info.Process.Exit})
	}
	frames = append(frames, api.End{Reason: api.EndExited})
	return &attachment{ready: api.Ready{Client: id, Role: role, Session: &r.Info}, frames: frames}, nil
}

// redrawChunk is the largest redraw frame, as live sessions send them.
const redrawChunk = 64 << 10

// Feed fails with ended.
func (s *session) Feed(context.Context, api.FeedOptions) (wisp.Feed, error) { return nil, s.errEnded() }

// Lease fails with ended.
func (s *session) Lease(context.Context, api.LeaseOptions) (wisp.Lease, error) {
	return nil, s.errEnded()
}

// Close does nothing: a restored session holds no resources beyond memory.
func (s *session) Close() error { return nil }

// attachment replays a fixed list of frames.
type attachment struct {
	ready api.Ready

	mu     sync.Mutex
	frames []api.Frame
}

var _ wisp.Attachment = (*attachment)(nil)

func (a *attachment) Ready() api.Ready { return a.ready }

func (a *attachment) Recv(ctx context.Context) (api.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.frames) == 0 {
		return nil, io.EOF
	}
	f := a.frames[0]
	a.frames = a.frames[1:]
	return f, nil
}

func (a *attachment) Send(context.Context, api.Frame) error {
	return api.Errorf(api.CodeEnded, "the session has ended")
}

func (a *attachment) Close(context.Context) error {
	a.mu.Lock()
	a.frames = nil
	a.mu.Unlock()
	return nil
}

func (a *attachment) Acquire(context.Context, api.AcquireOptions) (api.Writer, error) {
	return api.Writer{}, api.Errorf(api.CodeEnded, "the session has ended")
}

func (a *attachment) Release(context.Context) error { return nil }
