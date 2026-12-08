package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/record"
)

// handle is a session as a view sees it: every call is authorized, then passed to the backend's session. Calls on a
// session that is not registered fail with no_session.
type handle struct {
	v  *view
	id api.ID
}

var (
	_ wisp.Session     = (*handle)(nil)
	_ wisp.TokenKeeper = (*handle)(nil)
)

func (h *handle) ID() api.ID { return h.id }

// entry authorizes the action on the session and returns its registry entry.
func (h *handle) entry(ctx context.Context, a api.Action) (*entry, error) {
	e := h.v.s.lookup(h.id)
	if e == nil && h.v.hidesMissing() {
		return nil, h.v.missing(noSession(h.id))
	}
	t := api.Target{Session: h.id}
	if e != nil {
		t.Group = e.group
	}
	if err := h.v.authorize(ctx, a, t); err != nil {
		return nil, err
	}
	if e == nil {
		return nil, noSession(h.id)
	}
	return e, nil
}

// also authorizes a further action on an entry already found.
func (h *handle) also(ctx context.Context, e *entry, a api.Action, t api.Target) error {
	t.Session, t.Group = e.id, e.group
	return h.v.authorize(ctx, a, t)
}

// noted updates the registry's copy from a session object a call returned.
func (h *handle) noted(e *entry) func(api.SessionInfo, error) (api.SessionInfo, error) {
	return func(in api.SessionInfo, err error) (api.SessionInfo, error) {
		if err == nil {
			s := h.v.s
			s.mu.Lock()
			if s.entries[e.id] == e {
				s.updateLocked(e, in)
			}
			s.mu.Unlock()
			in = s.withLock(in)
		}
		return in, err
	}
}

func (h *handle) Status(ctx context.Context) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionStatus)
	if err != nil {
		if e := h.v.s.lookup(h.id); e != nil && errors.Is(err, api.CodeUnauthorized) {
			if stub, ok := h.v.stub(e); ok {
				return stub, nil
			}
		}
		return api.SessionInfo{}, err
	}
	return h.v.s.refresh(ctx, e)
}

func (h *handle) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionStatus)
	if err != nil {
		return api.SessionInfo{}, err
	}
	if err := p.Validate(h.v.s.limits); err != nil {
		return api.SessionInfo{}, err
	}
	if p.Name.Set {
		if err := h.also(ctx, e, api.ActionRename, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	keys := make([]string, 0, len(p.Meta))
	for k := range p.Meta {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := h.also(ctx, e, api.ActionMeta, api.Target{Key: k}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	if p.Attention.Set {
		if err := h.also(ctx, e, api.ActionAck, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	if p.Paused.Set {
		// Pausing is a person's: a token marked as an assistant's cannot resume itself.
		for _, a := range []api.Action{api.ActionAck, api.ActionPersonInput} {
			if err := h.also(ctx, e, a, api.Target{}); err != nil {
				return api.SessionInfo{}, err
			}
		}
	}
	if p.Suggestion.Set {
		if err := h.also(ctx, e, api.ActionSuggest, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	if !p.Name.Set || p.Name.Value == "" {
		return h.noted(e)(e.sess.Patch(ctx, p))
	}
	release, err := h.v.s.claimName(ctx, e, p.Name.Value)
	if err != nil {
		return api.SessionInfo{}, err
	}
	defer release()
	in, err := h.noted(e)(e.sess.Patch(ctx, p))
	if err == nil {
		s := h.v.s
		s.mu.Lock()
		yielded := s.yieldNameLocked(p.Name.Value, e)
		s.mu.Unlock()
		s.keepYielded(ctx, yielded)
	}
	return in, err
}

// claimName reserves a name for e while a rename or respawn makes e run under it, so no other session can take it
// meanwhile. It fails with exists when another running session, or a start in progress, has the name.
func (s *Service) claimName(ctx context.Context, e *entry, name string) (release func(), err error) {
	if name == "" {
		return func() {}, nil
	}
	s.refreshNamed(ctx, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reserved[name] {
		return nil, api.Errorf(api.CodeExists, "a session named %q is starting", name)
	}
	if o := s.runningNamedLocked(name); o != nil && o != e {
		return nil, api.Errorf(api.CodeExists, "a running session is named %q", name)
	}
	s.reserved[name] = true
	return func() {
		s.mu.Lock()
		delete(s.reserved, name)
		s.mu.Unlock()
	}, nil
}

func (h *handle) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	e, err := h.entry(ctx, api.ActionRead)
	if err != nil {
		return api.Screen{}, err
	}
	return e.sess.Screen(ctx, v)
}

func (h *handle) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	e, err := h.entry(ctx, api.ActionRead)
	if err != nil {
		return api.WaitResult{}, err
	}
	res, err := e.sess.Wait(ctx, u)
	if err != nil {
		return res, err
	}
	// A wait can outlast the credential it started with (a lock, a removed or expired token); its result shows
	// content only to a principal that may still read it.
	if err := h.also(ctx, e, api.ActionRead, api.Target{}); err != nil {
		return api.WaitResult{}, err
	}
	if res.Command != nil && len(h.unpaused(ctx, e, []api.Command{*res.Command})) == 0 {
		res.Command = nil
	}
	return res, nil
}

func (h *handle) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	e, err := h.entry(ctx, api.ActionInput)
	if err != nil {
		return api.InputResult{}, err
	}
	// A token marked as an assistant's types as an assistant whatever the batch says.
	if !b.Assistant && h.also(ctx, e, api.ActionPersonInput, api.Target{}) != nil {
		b.Assistant = true
	}
	if b.Display {
		if b, err = h.v.s.displayInput(ctx, e, b); err != nil {
			return api.InputResult{}, err
		}
	}
	if b.Label == "" {
		b.Label = principalLabel(h.v.p)
	}
	return e.sess.Input(ctx, b)
}

// principalLabel names a principal for the command records its input starts: its kind and ID, without control
// characters and cut to a label's size.
func principalLabel(p api.Principal) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, api.Principal{Kind: p.Kind, ID: p.ID}.String())
	for len(s) > api.MaxLabelBytes {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	return s
}

func (h *handle) Resize(ctx context.Context, cols, rows int) error {
	e, err := h.entry(ctx, api.ActionResize)
	if err != nil {
		return err
	}
	return e.sess.Resize(ctx, cols, rows)
}

func (h *handle) Stop(ctx context.Context, o api.StopOptions) error {
	e, err := h.entry(ctx, api.ActionStop)
	if err != nil {
		return err
	}
	under := h.v.s.boxes.underOf(e.id)
	if err := e.sess.Stop(ctx, o); err != nil {
		return err
	}
	if under != "" {
		// The registry learns of the end now rather than from the session's event, so the box has left the session
		// underneath, which is told before Stop returns: a writer that requires no boxes may take the role at once.
		if in, err := e.sess.Status(ctx); err == nil {
			h.noted(e)(in, nil)
		}
		h.v.s.syncGate(ctx, under)
	}
	return nil
}

func (h *handle) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionRespawn)
	if err != nil {
		return api.SessionInfo{}, err
	}
	if o.Changes() {
		if err := h.also(ctx, e, api.ActionSpawn, api.Target{}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(o.Meta)) {
		if err := h.also(ctx, e, api.ActionMeta, api.Target{Key: k}); err != nil {
			return api.SessionInfo{}, err
		}
	}
	s := h.v.s
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return api.SessionInfo{}, errStopping()
	}
	if err := s.checkCountsLocked(e.transport); err != nil {
		s.mu.Unlock()
		return api.SessionInfo{}, err
	}
	self, name := e.self, e.name
	if e.group != "" {
		// A member that gave its name up still runs as GROUP/MEMBER, so it takes the name back, or fails while
		// another session of the member runs.
		name = api.MemberName(e.group, e.member)
	}
	s.mu.Unlock()
	release, err := s.claimName(ctx, e, name)
	if err != nil {
		return api.SessionInfo{}, err
	}
	defer release()
	if self != "" && o.Program.Env != nil {
		o.Program.Env = append(slices.Clone(o.Program.Env), s.selfVar()+"="+self)
	}
	b, _ := e.sess.(*boxSession)
	unhidden := b != nil && e.group != "" && b.yielded.Swap(false)
	in, err := h.noted(e)(e.sess.Respawn(ctx, o))
	if err != nil && unhidden {
		b.yielded.Store(true)
		s.hub.co.Mark(e.id, api.SectionTop) // a status read meanwhile may have shown the name
	}
	if err == nil {
		s.respawned(e)
		s.mu.Lock()
		yielded := s.yieldNameLocked(name, e)
		s.mu.Unlock()
		s.keepYielded(ctx, yielded)
	}
	return in, err
}

func (h *handle) Remove(ctx context.Context, o api.RemoveOptions) error {
	if o.BreakLock {
		return h.breakLock(ctx)
	}
	e, err := h.entry(ctx, api.ActionRemove)
	if err != nil {
		return err
	}
	if err := h.v.s.endForRemoval(ctx, e, o.Force); err != nil {
		return err
	}
	if err := e.sess.Remove(ctx, o); err != nil {
		return err
	}
	h.v.s.forgetNow(ctx, e, api.GoneRemoved)
	return nil
}

func (h *handle) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	e, err := h.entry(ctx, api.ActionAck)
	if err != nil {
		return api.SessionInfo{}, err
	}
	return h.noted(e)(e.sess.Ack(ctx, a))
}

func (h *handle) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	e, err := h.entry(ctx, api.ActionRead)
	if err != nil {
		return nil, err
	}
	cmds, err := e.sess.Commands(ctx, q)
	return h.unpaused(ctx, e, cmds), err
}

func (h *handle) Alerts(ctx context.Context) ([]api.Alert, error) {
	e, err := h.entry(ctx, api.ActionRead)
	if err != nil {
		return nil, err
	}
	return e.sess.Alerts(ctx)
}

func (h *handle) PutAlert(ctx context.Context, a api.Alert) error {
	e, err := h.entry(ctx, api.ActionAlert)
	if err != nil {
		return err
	}
	return e.sess.PutAlert(ctx, a)
}

func (h *handle) DeleteAlert(ctx context.Context, name string) error {
	e, err := h.entry(ctx, api.ActionAlert)
	if err != nil {
		return err
	}
	return e.sess.DeleteAlert(ctx, name)
}

func (h *handle) Recording(ctx context.Context) (api.Recording, error) {
	e, err := h.entry(ctx, api.ActionRead)
	if err != nil {
		return api.Recording{}, err
	}
	return e.sess.Recording(ctx)
}

func (h *handle) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	e, err := h.entry(ctx, api.ActionRecord)
	if err != nil {
		return api.Recording{}, err
	}
	if spec.Path != "" && !record.Inside(h.v.s.cfg.Session.Record.Dir, spec.Path) {
		if err := h.v.outsideAllowed(); err != nil {
			return api.Recording{}, err
		}
		if err := h.also(ctx, e, api.ActionRecordFile, api.Target{Path: spec.Path}); err != nil {
			return api.Recording{}, err
		}
	}
	if len(spec.Until) > 0 || spec.Max > 0 {
		if err := h.policyStop(ctx, e); err != nil {
			return api.Recording{}, err
		}
	}
	if err := h.v.s.quota.check(ctx, spec.Path); err != nil {
		return api.Recording{}, err
	}
	return e.sess.StartRecording(ctx, spec)
}

func (h *handle) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	e, err := h.entry(ctx, api.ActionRecord)
	if err != nil {
		return err
	}
	return e.sess.MarkRecording(ctx, m)
}

func (h *handle) RotateRecording(ctx context.Context) (api.Recording, error) {
	e, err := h.entry(ctx, api.ActionRecord)
	if err != nil {
		return api.Recording{}, err
	}
	return e.sess.RotateRecording(ctx)
}

func (h *handle) StopRecording(ctx context.Context) (api.Recording, error) {
	e, err := h.entry(ctx, api.ActionRecord)
	if err != nil {
		return api.Recording{}, err
	}
	if err := h.policyStop(ctx, e); err != nil {
		return api.Recording{}, err
	}
	return e.sess.StopRecording(ctx)
}

// policyStop authorizes ending a recording early when the session's recording policy (the server's when the session
// started, which its recorder reports) governs it.
func (h *handle) policyStop(ctx context.Context, e *entry) error {
	rec, err := e.sess.Recording(ctx)
	if err != nil {
		return err
	}
	if !rec.Policy {
		return nil
	}
	return h.also(ctx, e, api.ActionRecordStop, api.Target{})
}

func (h *handle) Clients(ctx context.Context) ([]api.ClientInfo, error) {
	e, err := h.entry(ctx, api.ActionStatus)
	if err != nil {
		return nil, err
	}
	return e.sess.Clients(ctx)
}

func (h *handle) Detach(ctx context.Context, client api.ID) error {
	e, err := h.entry(ctx, api.ActionDetach)
	if err != nil {
		return err
	}
	return e.sess.Detach(ctx, client)
}

func (h *handle) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	a := api.ActionRead
	if o.Role == api.RoleWriter {
		// A writer's keystrokes count as a person's, which a token marked as an assistant's never types.
		a = api.ActionPersonInput
	}
	e, err := h.entry(ctx, a)
	if err != nil {
		return nil, err
	}
	if o.EndOnClose {
		if err := h.also(ctx, e, api.ActionStop, api.Target{}); err != nil {
			return nil, err
		}
	}
	if o.Display && o.Role == api.RoleWriter {
		if err := h.v.s.displayWriter(e); err != nil {
			return nil, err
		}
	}
	unretain := func() {}
	if o.SlowPolicy() == api.OnSlowRetain {
		o.RetainBytes, unretain = h.v.s.retain.reserve(h.v.s.retainKey(h.v.p), h.v.p.Kind == api.PrincipalSystem,
			o.RetainBytes, h.v.s.cfg.Session.LiveRetainBytes)
	}
	att, err := e.sess.Attach(h.withCredential(ctx, e), o)
	if err != nil {
		unretain()
		return nil, err
	}
	var display *entry
	if o.Display {
		display = e
	}
	return h.guardAttach(e, a, att, display, unretain), nil
}

// Feed opens a bridge's feed. The feed client is the bridge's program, so it needs the input action.
func (h *handle) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	e, err := h.entry(ctx, api.ActionInput)
	if err != nil {
		return nil, err
	}
	f, err := e.sess.Feed(h.withCredential(ctx, e), o)
	return h.guardFeed(e, f, err)
}

// Lease opens a lease stream. Its end stops the session, so it needs the stop action.
func (h *handle) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	e, err := h.entry(ctx, api.ActionStop)
	if err != nil {
		return nil, err
	}
	l, err := e.sess.Lease(h.withCredential(ctx, e), o)
	return h.guardLease(e, l, err)
}

// withCredential tells a backend that checks streams itself (a holder) who the stream is for: the manager's own
// trusted code, or a principal with its tokens and the highest role the stream may use (operate when the principal
// may type, else watch), so the holder refuses a writer or an acquire below operate on its own.
func (h *handle) withCredential(ctx context.Context, e *entry) context.Context {
	if h.v.p.Kind == api.PrincipalSystem {
		return holder.WithCredential(ctx, holder.Credential{System: true})
	}
	c := holder.Credential{Tokens: h.v.p.Tokens, Role: api.RoleWatch}
	if h.v.authorize(ctx, api.ActionInput, target(e)) == nil {
		c.Role = api.RoleOperate
	}
	return holder.WithCredential(ctx, c)
}
