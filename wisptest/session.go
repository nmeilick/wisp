package wisptest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// Session is the script handle of one fake session: tests set what it shows and read what it received. Its methods
// are safe for concurrent use with the service.
type Session struct {
	svc *Service

	info      api.SessionInfo
	screen    string
	output    []byte
	inputs    []api.Batch
	typed     []byte
	alerts    []api.Alert
	commands  []api.Command
	recording api.Recording
	leased    bool
	human     time.Time // the latest input that counts as a person's
	clients   map[*memStream]bool
	writer    *memStream
	feed      *memStream
	changed   chan struct{} // closed and replaced on every change
	removed   bool
	resizes   []resizeAt // every size change at its output offset, replayed to resumed attach streams
	respawned *uint64    // the output offset of the latest respawn; resumes from before it start with a reset

	follow      follower
	mode        api.Mode // the modes of the latest mode frame
	promptInput uint64   // the input_seq when the shell's latest prompt appeared, for the prompt guard
}

// resizeAt is a size change after the output before offset.
type resizeAt struct {
	offset uint64
	frame  api.Resized
}

func newSession(s *Service, spec api.Spec, name string) *Session {
	now := s.now()
	cols, rows := spec.Cols, spec.Rows
	if cols == 0 {
		cols = api.DefaultCols
	}
	if rows == 0 {
		rows = api.DefaultRows
	}
	transport := spec.Transport
	if transport == "" {
		transport = api.TransportPTY
	}
	state := api.StateRunning
	if spec.Lease || transport == api.TransportBridge {
		state = api.StatePending
	}
	x := &Session{
		svc:     s,
		leased:  spec.Lease,
		clients: map[*memStream]bool{},
		changed: make(chan struct{}),
		alerts:  slices.Clone(spec.Alerts),
	}
	x.info = api.SessionInfo{
		ID: mustID(api.KindSession), Number: s.nextNumberLocked(), Name: name, Group: spec.Group, Member: spec.Member,
		Meta: cloneMap(spec.Meta), Created: now,
		Process: &api.ProcessInfo{State: state, Transport: transport, Argv: slices.Clone(spec.Program.Argv),
			Dir: spec.Program.Dir, Started: now},
		Terminal:  &api.TerminalInfo{Cols: cols, Rows: rows},
		Activity:  &api.ActivityInfo{Seq: 1, StartSeq: 1},
		Attention: &api.AttentionInfo{},
		Recording: &api.RecordingInfo{},
		Shell:     &api.ShellInfo{State: api.ShellUnknown},
		Policy: &api.PolicyInfo{ReadOnly: spec.ReadOnly, SelfMeta: slices.Clone(spec.Policy.SelfMeta),
			Limits: spec.Limits, Clipboard: spec.Policy.Clipboard == api.ClipboardAllow, Assistant: spec.Policy.Assistant},
		Clients: &api.ClientsInfo{},
		Over:    &api.OverInfo{},
	}
	if spec.Record != nil {
		x.startRecordingLocked(*spec.Record)
	}
	x.syncAlertsLocked()
	return x
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (x *Session) running() bool {
	st := x.info.Process.State
	return st == api.StateRunning || st == api.StatePending
}

func (x *Session) target() api.Target { return api.Target{Session: x.info.ID, Group: x.info.Group} }

// snapshot copies the session object so callers never share its sections.
func (x *Session) snapshot() api.SessionInfo {
	in := x.info
	out := in
	out.Meta = cloneMap(in.Meta)
	p := *in.Process
	p.Argv = slices.Clone(p.Argv)
	out.Process = &p
	t := *in.Terminal
	out.Terminal = &t
	a := *in.Activity
	out.Activity = &a
	at := *in.Attention
	at.Alerts = slices.Clone(at.Alerts)
	out.Attention = &at
	r := *in.Recording
	out.Recording = &r
	sh := *in.Shell
	out.Shell = &sh
	po := *in.Policy
	out.Policy = &po
	c := *in.Clients
	out.Clients = &c
	o := *in.Over
	if o.Under != nil {
		u := *o.Under
		o.Under = &u
	}
	o.Boxes = slices.Clone(o.Boxes)
	out.Over = &o
	if sg := at.Assistant.Suggestion; sg != nil {
		c := *sg
		at.Assistant.Suggestion = &c
	}
	out.Locked = x.svc.locked(x.target())
	return out
}

// changedLocked records a change: the seq grows, waits re-check, and events streams get an upsert.
func (x *Session) changedLocked() {
	now := x.svc.now()
	x.info.Activity.Seq++
	x.info.Activity.LastChange = now
	close(x.changed)
	x.changed = make(chan struct{})
	x.notePausedLocked()
	x.noteModeLocked()
	x.svc.publishLocked(x)
}

func (x *Session) textChangedLocked() {
	x.info.Activity.LastText = x.svc.now()
	x.info.Shell.LastLine = lastLine(x.screen)
	x.changedLocked()
}

func lastLine(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (x *Session) attachments() []*memStream {
	var out []*memStream
	for c := range x.clients {
		if c.kind == api.StreamAttach {
			out = append(out, c)
		}
	}
	return out
}

// ID returns the session's ID.
func (x *Session) ID() api.ID { return x.info.ID }

// Info returns the current session object.
func (x *Session) Info() api.SessionInfo {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	return x.snapshot()
}

// SetScreen replaces the screen text that Screen, waits, and the redraw of new attach streams show. Lines are
// separated by "\n".
func (x *Session) SetScreen(text string) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	x.screen = text
	x.textChangedLocked()
}

// Screen returns the current screen text.
func (x *Session) Screen() string {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	return x.screen
}

// Emit sends raw output to every attach stream and grows the output offset, without changing the screen text.
func (x *Session) Emit(data []byte) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	x.emitLocked(data)
	x.changedLocked()
}

func (x *Session) emitLocked(data []byte) {
	x.followLocked(data)
	x.output = append(x.output, data...)
	x.info.Activity.Offset = uint64(len(x.output))
	x.info.Activity.LastOutput = x.svc.now()
	for _, c := range x.attachments() {
		c.pushOutput(data, x.svc.now(), uint64(len(x.output)))
		c.feedLive(api.Output{Data: slices.Clone(data)})
	}
	x.noteModeLocked()
}

// Print emits text as output and appends it to the screen text, with "\r\n" read as a line break.
func (x *Session) Print(text string) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	x.emitLocked([]byte(text))
	x.screen += strings.ReplaceAll(text, "\r\n", "\n")
	x.textChangedLocked()
}

// Inputs returns every input batch the session received, oldest first.
func (x *Session) Inputs() []api.Batch {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	return slices.Clone(x.inputs)
}

// Typed returns the bytes writers typed on attach streams.
func (x *Session) Typed() []byte {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	return slices.Clone(x.typed)
}

// Update changes the session object with fn, for state the other script methods do not cover (title, shell state,
// alternate screen, foreground). The change counts like any other: waits re-check and events streams get an upsert.
func (x *Session) Update(fn func(info *api.SessionInfo)) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	fn(&x.info)
	x.changedLocked()
}

// AddCommand appends a command record; Commands returns it and command_ended conditions see it.
func (x *Session) AddCommand(c api.Command) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	if c.N == 0 {
		c.N = uint64(len(x.commands) + 1)
	}
	if x.info.Attention.Assistant.Paused {
		// Assistants never see the records of commands that ended while they were paused.
		c.Paused = true
		x.info.Attention.Assistant.Unseen++
	}
	x.commands = append(x.commands, c)
	x.info.Shell.Commands = c.N
	x.info.Shell.LastExit = c.Exit
	x.changedLocked()
	x.svc.happenLocked(x, api.Happened{Kind: api.EventCommand, Command: &c})
}

// Bell counts a bell and reports it to events streams.
func (x *Session) Bell() {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	x.info.Attention.Bells++
	x.changedLocked()
	x.svc.happenLocked(x, api.Happened{Kind: api.EventBell})
}

// Exit ends the program with an exit code: attach streams get an exit frame and end with reason exited, apart from
// streams opened with AttachOptions.Respawn, which stay open for a respawn frame.
func (x *Session) Exit(code int) {
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	x.endLocked(&code, "")
}

func (x *Session) endLocked(code *int, by api.EndedBy) {
	if !x.running() {
		return
	}
	now := x.svc.now()
	exit := api.Exit{Code: code, EndedBy: by, AltScreen: x.info.Terminal.AltScreen}
	x.info.Process.State = api.StateEnded
	x.info.Process.Ended = now
	x.info.Process.Exit = &exit
	if x.recording.Active {
		x.stopRecordingLocked(api.RecordEnded)
	}
	for c := range x.clients {
		if c.kind == api.StreamAttach {
			c.q.push(api.Exited{Exit: exit})
			if c.respawn {
				continue
			}
		}
		c.finishLocked(api.EndExited, false)
	}
	x.boxGoneLocked()
	x.changedLocked()
}

func (x *Session) removeLocked() { x.removeWithLocked(api.GoneRemoved) }

// removeWithLocked removes the session; events streams that showed it get a gone with the reason.
func (x *Session) removeWithLocked(reason api.GoneReason) {
	x.boxGoneLocked()
	x.removed = true
	for c := range x.clients {
		c.finishLocked(api.EndRemoved, false)
	}
	delete(x.svc.sessions, x.info.ID)
	close(x.changed)
	x.changed = make(chan struct{})
	x.notePausedLocked()
	_ = x.svc.store.Unlock(access.Session(x.info.ID))
	x.svc.goneLocked(x, reason)
}

func (x *Session) syncAlertsLocked() {
	names := make([]string, 0, len(x.alerts))
	for _, a := range x.alerts {
		names = append(names, a.Name)
	}
	x.info.Attention.Alerts = names
}

func (x *Session) startRecordingLocked(spec api.RecordingSpec) api.Recording {
	format := spec.Format
	if format == "" {
		format = api.RecordCast
	}
	now := x.svc.now()
	x.recording = api.Recording{Active: true, Path: spec.Path, Format: format, Input: spec.Input, Started: now,
		Segments: x.recording.Segments}
	x.info.Recording = &api.RecordingInfo{Active: true, Path: spec.Path, Format: format, Started: now,
		Segments: len(x.recording.Segments)}
	return x.recording
}

func (x *Session) stopRecordingLocked(reason api.RecordReason) api.Recording {
	seg := api.Segment{Path: x.recording.Path, Bytes: x.recording.Bytes, Started: x.recording.Started,
		Ended: x.svc.now(), Reason: reason}
	x.recording.Segments = append(x.recording.Segments, seg)
	x.recording.Active = false
	x.recording.Reason = reason
	x.info.Recording = &api.RecordingInfo{Segments: len(x.recording.Segments)}
	x.svc.happenLocked(x, api.Happened{Kind: api.EventRecording, Segment: &seg})
	return x.recording
}

// handle is a wisp.Session of a view.
type handle struct {
	v  *view
	id api.ID
}

var _ wisp.Session = (*handle)(nil)

func (h *handle) ID() api.ID { return h.id }

// get authorizes the action on the session and returns it, or fails with no_session. As on the server, the
// authorization comes first, so a principal without access never learns whether a session exists.
func (h *handle) get(ctx context.Context, a api.Action) (*Session, error) {
	s := h.v.svc
	s.mu.Lock()
	x := s.sessions[h.id]
	t := api.Target{Session: h.id}
	if x != nil {
		t = x.target()
	}
	s.mu.Unlock()
	if err := h.v.authorize(ctx, a, t); err != nil {
		return nil, err
	}
	if x == nil {
		return nil, noSession(h.id)
	}
	return x, nil
}

// also authorizes a further action on a session already found.
func (h *handle) also(ctx context.Context, x *Session, a api.Action, t api.Target) error {
	h.v.svc.mu.Lock()
	xt := x.target()
	h.v.svc.mu.Unlock()
	t.Session, t.Group = xt.Session, xt.Group
	return h.v.authorize(ctx, a, t)
}

// locked authorizes the action and runs fn with the service locked, unless the session was removed meanwhile.
func (h *handle) locked(ctx context.Context, a api.Action, fn func(x *Session) error) error {
	x, err := h.get(ctx, a)
	if err != nil {
		return err
	}
	x.svc.mu.Lock()
	defer x.svc.mu.Unlock()
	if x.removed {
		return noSession(h.id)
	}
	return fn(x)
}

func (h *handle) Status(ctx context.Context) (info api.SessionInfo, err error) {
	err = h.locked(ctx, api.ActionStatus, func(x *Session) error {
		info = x.snapshot()
		return nil
	})
	if errors.Is(err, api.CodeUnauthorized) {
		s := h.v.svc
		s.mu.Lock()
		x := s.sessions[h.id]
		s.mu.Unlock()
		if x != nil {
			if stub, ok := h.v.stub(x); ok {
				return stub, nil
			}
		}
	}
	return info, err
}

func (h *handle) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	x, err := h.get(ctx, api.ActionStatus)
	if err != nil {
		return api.SessionInfo{}, err
	}
	if err := p.Validate(h.v.svc.limits); err != nil {
		return api.SessionInfo{}, err
	}
	if p.Name.Set {
		if err := h.also(ctx, x, api.ActionRename, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p.Meta)) {
		if err := h.also(ctx, x, api.ActionMeta, api.Target{Key: k}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	if p.Attention.Set {
		if err := h.also(ctx, x, api.ActionAck, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	if p.Paused.Set {
		// Pausing is a person's: a token marked as an assistant's cannot resume itself.
		for _, a := range []api.Action{api.ActionAck, api.ActionPersonInput} {
			if err := h.also(ctx, x, a, api.Target{}); err != nil {
				return api.SessionInfo{}, err
			}
		}
	}
	if p.Suggestion.Set {
		if err := h.also(ctx, x, api.ActionSuggest, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	var info api.SessionInfo
	err = h.locked(ctx, api.ActionStatus, func(x *Session) error {
		if err := x.patchLocked(p.Name, p.Meta, p.Attention); err != nil {
			return err
		}
		if a := &x.info.Attention.Assistant; p.Paused.Set && a.Paused != p.Paused.Value {
			a.Paused, a.PausedAt = p.Paused.Value, time.Time{}
			if a.Paused {
				a.PausedAt = x.svc.now()
			}
			x.changedLocked()
		}
		if p.Suggestion.Set {
			x.info.Attention.Assistant.Suggestion = nil
			if sg := p.Suggestion.Value; sg != (api.Suggestion{}) {
				sg.At = x.svc.now()
				x.info.Attention.Assistant.Suggestion = &sg
			}
		}
		info = x.snapshot()
		return nil
	})
	return info, err
}

func (x *Session) patchLocked(name api.Opt[string], meta map[string]*string, attention api.Opt[string]) error {
	if name.Set {
		if x.info.Group != "" {
			return api.Errorf(api.CodeRefused, "group members cannot be renamed")
		}
		if name.Value != "" {
			if o := x.svc.byName(name.Value); o != nil && o != x && o.running() {
				return api.Errorf(api.CodeExists, "a running session is named %q", name.Value)
			}
		}
		x.info.Name = name.Value
	}
	for k, v := range meta {
		if v == nil {
			delete(x.info.Meta, k)
			continue
		}
		if x.info.Meta == nil {
			x.info.Meta = map[string]string{}
		}
		x.info.Meta[k] = *v
	}
	if len(x.info.Meta) > x.svc.limits.MaxMetaKeys {
		return api.Errorf(api.CodeLimit, "at most %d meta keys", x.svc.limits.MaxMetaKeys)
	}
	if attention.Set {
		x.info.Attention.Flag = attention.Value
	}
	if name.Set {
		x.svc.yieldNameLocked(name.Value, x)
	}
	x.changedLocked()
	return nil
}

func (h *handle) Screen(ctx context.Context, v api.ViewSpec) (scr api.Screen, err error) {
	if err := v.Validate(h.v.svc.limits); err != nil {
		return api.Screen{}, err
	}
	err = h.locked(ctx, api.ActionRead, func(x *Session) error {
		scr = x.screenLocked(v)
		return nil
	})
	return scr, err
}

func (h *handle) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	if err := u.Validate(h.v.svc.limits); err != nil {
		return api.WaitResult{}, err
	}
	x, err := h.get(ctx, api.ActionRead)
	if err != nil {
		return api.WaitResult{}, err
	}
	res, err := x.wait(ctx, u)
	if err != nil {
		return res, err
	}
	// A wait can outlast the credential it started with; its result shows content only to a principal that may
	// still read it.
	if err := h.also(ctx, x, api.ActionRead, api.Target{}); err != nil {
		return api.WaitResult{}, err
	}
	if res.Command != nil && len(h.unpaused(ctx, x, []api.Command{*res.Command})) == 0 {
		res.Command = nil
	}
	return res, nil
}

// unpaused drops, for assistants, the records of commands that ended while the assistants were paused.
func (h *handle) unpaused(ctx context.Context, x *Session, cmds []api.Command) []api.Command {
	if !slices.ContainsFunc(cmds, func(c api.Command) bool { return c.Paused }) {
		return cmds
	}
	h.v.svc.mu.Lock()
	t := x.target()
	h.v.svc.mu.Unlock()
	if !h.v.assistant(ctx, t) {
		return cmds
	}
	return slices.DeleteFunc(cmds, func(c api.Command) bool { return c.Paused })
}

func (h *handle) Input(ctx context.Context, b api.Batch) (res api.InputResult, err error) {
	x, err := h.get(ctx, api.ActionInput)
	if err != nil {
		return api.InputResult{}, err
	}
	if err := b.Validate(h.v.svc.limits); err != nil {
		return api.InputResult{}, err
	}
	// A token marked as an assistant's types as an assistant whatever the batch says.
	if !b.Assistant && h.also(ctx, x, api.ActionPersonInput, api.Target{}) != nil {
		b.Assistant = true
	}
	if b.Display {
		h.v.svc.mu.Lock()
		b, err = x.displayInputLocked(b)
		h.v.svc.mu.Unlock()
		if err != nil {
			return api.InputResult{}, err
		}
	}
	if b.Require.NoBoxes {
		h.v.svc.mu.Lock()
		busy := x.boxesBusyLocked()
		h.v.svc.mu.Unlock()
		if busy {
			e := api.Errorf(api.CodeGuard, "a box is shown over session %s", h.id)
			e.Guard = "no_boxes"
			return api.InputResult{}, e
		}
	}
	if b.Assistant {
		if err := x.awaitPeople(ctx); err != nil {
			return api.InputResult{}, err
		}
	}
	err = h.locked(ctx, api.ActionInput, func(x *Session) error {
		if !x.running() {
			return api.Errorf(api.CodeEnded, "the program has ended")
		}
		if x.info.Policy.ReadOnly {
			return api.Errorf(api.CodeRefused, "the bridge is read-only")
		}
		if b.Require.Prompt != 0 {
			if err := x.promptGuardLocked(b.Require.Prompt); err != nil {
				return err
			}
		}
		if b.Require.Unattended && x.writer != nil {
			e := api.Errorf(api.CodeGuard, "a writer is attached")
			e.Guard = "unattended"
			return e
		}
		if b.Require.InputSeq != nil && *b.Require.InputSeq != x.info.Activity.InputSeq {
			e := api.Errorf(api.CodeStale, "the latest input is %d", x.info.Activity.InputSeq)
			e.Guard = "input_seq"
			return e
		}
		if b.Require.AltScreen != nil && *b.Require.AltScreen != x.info.Terminal.AltScreen {
			e := api.Errorf(api.CodeGuard, "the alternate screen does not match")
			e.Guard = "alt_screen"
			return e
		}
		if err := x.hiddenGuardLocked(b.Require.HiddenInput); err != nil {
			return err
		}
		x.inputs = append(x.inputs, b)
		x.info.Activity.InputSeq++
		x.info.Activity.LastInput = x.svc.now()
		if !b.Assistant {
			x.human = x.info.Activity.LastInput
		}
		var data []byte
		for _, st := range b.Steps {
			p := x.stepBytes(st)
			data = append(data, p...)
			x.inputLocked(p, st.Secret)
		}
		if x.feed != nil && len(data) > 0 {
			x.feed.q.push(api.Input{Data: data})
		}
		x.changedLocked()
		res = api.InputResult{InputSeq: x.info.Activity.InputSeq, Seq: x.info.Activity.Seq}
		return nil
	})
	return res, err
}

func (h *handle) Resize(ctx context.Context, cols, rows int) error {
	if err := (api.Resize{Cols: cols, Rows: rows}).Validate(h.v.svc.limits); err != nil {
		return err
	}
	return h.locked(ctx, api.ActionResize, func(x *Session) error {
		if !x.running() {
			return api.Errorf(api.CodeEnded, "the program has ended")
		}
		x.resizeLocked(cols, rows)
		return nil
	})
}

func (x *Session) resizeLocked(cols, rows int) {
	t := x.info.Terminal
	if t.Cols == cols && t.Rows == rows {
		return
	}
	t.Cols, t.Rows = cols, rows
	x.changedLocked()
	x.info.Activity.ResizeSeq = x.info.Activity.Seq
	f := api.Resized{Cols: cols, Rows: rows, Seq: x.info.Activity.Seq}
	x.resizes = append(x.resizes, resizeAt{offset: uint64(len(x.output)), frame: f})
	for c := range x.clients {
		if c.kind == api.StreamAttach || c.kind == api.StreamFeed {
			c.q.push(f)
		}
	}
}

func (h *handle) Stop(ctx context.Context, o api.StopOptions) error {
	if err := o.Validate(h.v.svc.limits); err != nil {
		return err
	}
	return h.locked(ctx, api.ActionStop, func(x *Session) error {
		if x.feed != nil {
			x.feed.q.push(api.Stop{Reason: api.EndedByStop, Force: o.Kill})
		}
		x.endLocked(nil, api.EndedByStop)
		return nil
	})
}

func (h *handle) Respawn(ctx context.Context, o api.RespawnOptions) (info api.SessionInfo, err error) {
	if err := o.Validate(h.v.svc.limits); err != nil {
		return api.SessionInfo{}, err
	}
	x, err := h.get(ctx, api.ActionRespawn)
	if err != nil {
		return api.SessionInfo{}, err
	}
	if o.Changes() {
		if err := h.also(ctx, x, api.ActionSpawn, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(o.Meta)) {
		if err := h.also(ctx, x, api.ActionMeta, api.Target{Key: k}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	err = h.locked(ctx, api.ActionRespawn, func(x *Session) error {
		if x.running() {
			return api.Errorf(api.CodeRunning, "the program still runs")
		}
		if x.info.Process.Transport == api.TransportBridge {
			return api.Errorf(api.CodeUnsupported, "a bridge cannot be respawned")
		}
		if x.info.Group != "" {
			// A member that gave its name up takes it back, as the server's does.
			name := api.MemberName(x.info.Group, x.info.Member)
			if o := x.svc.byName(name); o != nil && o != x && o.running() {
				return api.Errorf(api.CodeExists, "a running session is named %q", name)
			}
			x.info.Name = name
			x.svc.yieldNameLocked(name, x)
		}
		p := x.info.Process
		if len(o.Program.Argv) > 0 {
			p.Argv = slices.Clone(o.Program.Argv)
		}
		if o.Program.Dir != "" {
			p.Dir = o.Program.Dir
		}
		p.State, p.Exit, p.Ended, p.Started = api.StateRunning, nil, time.Time{}, x.svc.now()
		x.info.Activity.StartSeq = x.info.Activity.Seq + 1
		if err := x.patchLocked(api.Opt[string]{}, o.Meta, api.Opt[string]{}); err != nil {
			return err
		}
		info = x.snapshot()
		at := uint64(len(x.output))
		x.respawned = &at
		for _, c := range x.attachments() {
			si := info
			c.q.push(api.Respawned{Seq: x.info.Activity.Seq, Offset: at, Session: &si})
		}
		return nil
	})
	return info, err
}

func (h *handle) Remove(ctx context.Context, o api.RemoveOptions) error {
	if o.BreakLock {
		return h.breakLock(ctx)
	}
	return h.locked(ctx, api.ActionRemove, func(x *Session) error {
		if x.running() {
			if !o.Force {
				return api.Errorf(api.CodeRunning, "the program still runs; remove with force")
			}
			x.endLocked(nil, api.EndedByStop)
		}
		x.removeLocked()
		return nil
	})
}

func (h *handle) Ack(ctx context.Context, a api.Ack) (info api.SessionInfo, err error) {
	err = h.locked(ctx, api.ActionAck, func(x *Session) error {
		at := x.info.Attention
		pick := func(v, cur uint64) uint64 {
			if v == 0 || v > cur {
				return cur
			}
			return v
		}
		at.Seen = api.Seen{Seq: pick(a.Seq, x.info.Activity.Seq), Bells: pick(a.Bells, at.Bells),
			Notifications: pick(a.Notifications, at.Notifications), Hit: pick(a.Hit, at.Hit), At: x.svc.now()}
		x.changedLocked()
		info = x.snapshot()
		return nil
	})
	return info, err
}

func (h *handle) Commands(ctx context.Context, q api.CommandsQuery) (out []api.Command, err error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	x, err := h.get(ctx, api.ActionRead)
	if err != nil {
		return nil, err
	}
	err = h.locked(ctx, api.ActionRead, func(x *Session) error {
		for _, c := range x.commands {
			if c.N > q.After {
				out = append(out, c)
			}
		}
		if q.Last > 0 && len(out) > q.Last {
			out = out[len(out)-q.Last:]
		}
		out = slices.Clone(out)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return h.unpaused(ctx, x, out), nil
}

func (h *handle) Alerts(ctx context.Context) (out []api.Alert, err error) {
	err = h.locked(ctx, api.ActionRead, func(x *Session) error {
		out = slices.Clone(x.alerts)
		return nil
	})
	return out, err
}

func (h *handle) PutAlert(ctx context.Context, a api.Alert) error {
	l := h.v.svc.limits
	if err := a.Validate("", l); err != nil {
		return err
	}
	return h.locked(ctx, api.ActionAlert, func(x *Session) error {
		for i, old := range x.alerts {
			if old.Name == a.Name {
				x.alerts[i] = a
				x.changedLocked()
				return nil
			}
		}
		if len(x.alerts) >= l.MaxAlerts {
			return api.Errorf(api.CodeAlertLimit, "at most %d alerts", l.MaxAlerts)
		}
		x.alerts = append(x.alerts, a)
		x.syncAlertsLocked()
		x.changedLocked()
		return nil
	})
}

func (h *handle) DeleteAlert(ctx context.Context, name string) error {
	return h.locked(ctx, api.ActionAlert, func(x *Session) error {
		for i, a := range x.alerts {
			if a.Name == name {
				x.alerts = slices.Delete(x.alerts, i, i+1)
				x.syncAlertsLocked()
				x.changedLocked()
				return nil
			}
		}
		return api.Errorf(api.CodeNoAlert, "no alert %q", name)
	})
}

func (h *handle) Recording(ctx context.Context) (r api.Recording, err error) {
	err = h.locked(ctx, api.ActionRead, func(x *Session) error {
		r = x.recording
		r.Segments = slices.Clone(r.Segments)
		return nil
	})
	return r, err
}

func (h *handle) StartRecording(ctx context.Context, spec api.RecordingSpec) (r api.Recording, err error) {
	if err := spec.Validate(h.v.svc.limits); err != nil {
		return api.Recording{}, err
	}
	x, err := h.get(ctx, api.ActionRecord)
	if err != nil {
		return api.Recording{}, err
	}
	if h.v.svc.outside(spec.Path) {
		if err := h.v.svc.outsideAllowed(h.v.p); err != nil {
			return api.Recording{}, err
		}
		if err := h.also(ctx, x, api.ActionRecordFile, api.Target{Path: spec.Path}); err != nil {
			return api.Recording{}, err
		}
	}
	err = h.locked(ctx, api.ActionRecord, func(x *Session) error {
		if !x.running() {
			return api.Errorf(api.CodeEnded, "the program has ended")
		}
		if x.recording.Active {
			return api.Errorf(api.CodeBusy, "a recording runs")
		}
		r = x.startRecordingLocked(spec)
		x.changedLocked()
		return nil
	})
	return r, err
}

func (h *handle) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	return h.locked(ctx, api.ActionRecord, func(x *Session) error {
		if !x.recording.Active {
			return api.Errorf(api.CodeNoRecording, "no recording runs")
		}
		for _, c := range x.attachments() {
			c.q.push(api.Marked{Label: m.Label, Offset: uint64(len(x.output)), At: x.svc.now(), Source: api.MarkClient})
		}
		return nil
	})
}

func (h *handle) RotateRecording(ctx context.Context) (r api.Recording, err error) {
	err = h.locked(ctx, api.ActionRecord, func(x *Session) error {
		if !x.recording.Active {
			return api.Errorf(api.CodeNoRecording, "no recording runs")
		}
		spec := api.RecordingSpec{Format: x.recording.Format, Path: x.recording.Path, Input: x.recording.Input}
		x.stopRecordingLocked(api.RecordRotate)
		prev := x.recording.Segments[len(x.recording.Segments)-1]
		r = x.startRecordingLocked(spec)
		r.Previous = &prev
		r.Segments = slices.Clone(r.Segments)
		x.changedLocked()
		return nil
	})
	return r, err
}

func (h *handle) StopRecording(ctx context.Context) (r api.Recording, err error) {
	err = h.locked(ctx, api.ActionRecord, func(x *Session) error {
		if !x.recording.Active {
			return api.Errorf(api.CodeNoRecording, "no recording runs")
		}
		r = x.stopRecordingLocked(api.RecordRequest)
		r.Segments = slices.Clone(r.Segments)
		x.changedLocked()
		return nil
	})
	return r, err
}

func (h *handle) Clients(ctx context.Context) (out []api.ClientInfo, err error) {
	err = h.locked(ctx, api.ActionStatus, func(x *Session) error {
		for c := range x.clients {
			out = append(out, c.info)
		}
		slices.SortFunc(out, func(a, b api.ClientInfo) int { return a.Since.Compare(b.Since) })
		return nil
	})
	return out, err
}

func (h *handle) Detach(ctx context.Context, client api.ID) error {
	return h.locked(ctx, api.ActionDetach, func(x *Session) error {
		for c := range x.clients {
			if c.id == client {
				c.finishLocked(api.EndDetached, false)
				return nil
			}
		}
		return api.Errorf(api.CodeNoClient, "no client %s", client)
	})
}
