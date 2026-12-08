// Package wisptest provides an in-memory wisp.Service for unit tests of host programs (docs/embedding.md E15).
//
// A [Service] holds scripted sessions instead of programs: nothing runs, and tests decide what each session shows.
// Start a session through the wisp.Service interface as host code would, then drive it through its [Session]
// script handle (from [Service.Script]):
//
//	svc := wisptest.New(wisptest.Options{})
//	s, _ := svc.Start(ctx, api.Spec{Name: "build", Program: api.Program{Argv: []string{"make"}}})
//	sc := svc.Script(s.ID())
//	sc.Print("$ make\r\nok\r\n")  // output to attach streams, text on the screen
//	sc.Exit(0)                    // the program ends; attach streams get exit and end frames
//	sc.Inputs()                   // every input batch the code under test sent
//
// The fake keeps the contracts of docs/api.md that host code depends on: requests are validated against the limits,
// references resolve by ID, number, and name, errors are *api.Error values with the documented codes, waits evaluate
// text, regex, gone, changed, idle, settled, ended, prompt, alt_screen, hidden_input, foreground, and command_ended
// conditions against the scripted state, and every stream kind (attach, feed, lease, events, topics) works in
// memory with the frames of the wire API. From the output it follows the terminal modes behind mode frames and the
// shell's OSC 133 marks behind Shell.State, PromptSeq, and the prompt guard (api.Require.Prompt); attach streams with
// AttachOptions.Input get typed input under the same recording rules as on the server (package record), and every
// attach stream's output passes the same filter as on the server (package vtfilter: clipboard operations by the
// session's policy, FilterQueries, FilterStrict). Input a group display marks as its own (Batch.Display,
// AttachOptions.Display) follows the group's GroupPolicy.Type, and a create-only PutGroup (IfExists keep) leaves
// sessions alone. It is safe for concurrent use.
//
// Scoping: [Service.As] returns a view for a principal, and every operation of a view is authorized with its
// api.Action first. Without an Authorizer in Options the fake decides as the server's default does: the tokens and
// roles of package access over its token store, so locked sessions and groups, the watch, suggest, operate, and own
// roles, assistant tokens, and the assistants' pause behave as on the server, and streams whose credential stops
// counting (a token removed or expired, a session locked, a pause) end with reason revoked. [Service.Principals]
// lists the principals views were made for, so tests can check what a transport passed on. The self endpoint (GET
// and PATCH /v1/self) works for views of a self principal that presents a token from [Service.SelfToken].
//
// Package wisptest's conformance test runs one scenario table against the fake and a real in-process manager, so
// drift from the server's rules in the scenarios it covers fails the test. Not modeled: the unseen time of boxes,
// topic call timeouts, the bounded topic and attach queues with their dropped frames and resyncs, command records
// from the shell's marks, and a history of events: an events stream resumes (EventFilter.Since) only from the latest
// cursor, and any other cursor gets a resync and a fresh snapshot.
package wisptest

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

// Options configure a [Service].
type Options struct {
	// Limits are reported in discovery and enforced on requests; zero means api.DefaultLimits.
	Limits api.Limits
	// Features are reported in discovery; nil lists every feature the fake supports.
	Features []string
	// Authorizer decides every operation of views made with As; nil means the tokens and roles of package access
	// over Tokens, as on the server. A custom authorizer gets locked sessions (feature locks) only together with
	// Tokens, which it then promises to enforce. For events streams and group objects it runs while the service holds
	// its lock, so it must not call back into the Service.
	Authorizer wisp.Authorizer
	// Tokens is the token store of locked sessions and groups; nil keeps one in memory. Change tokens through the
	// service (TokenKeeper, Locker), so open streams are rechecked.
	Tokens *access.Store
	// WeakTokens lets the store made for a nil Tokens accept human-chosen token secrets (access.Options).
	WeakTokens bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// RecordDir is the recording directory, as session.RecordConfig.Dir on the server: a recording path a client
	// chooses inside it needs no record.file action. The fake writes no files.
	RecordDir string
	// AllowOutsideDir lets recording paths lie outside RecordDir, for principals with the record.file action, as
	// session.RecordConfig.AllowOutsideDir does on the server; without it such paths fail with forbidden.
	AllowOutsideDir bool
}

// Service is the in-memory wisp.Service. The zero value is not usable; call [New].
type Service struct {
	o        Options
	limits   api.Limits
	instance api.ID
	now      func() time.Time
	started  time.Time

	store  *access.Store
	auth   wisp.Authorizer
	aware  bool // the authorizer enforces the store's locks (feature locks)
	paused pausedSet

	expiryMu sync.Mutex
	expiry   *time.Timer // fires at the next token expiry

	mu         sync.Mutex
	guards     map[*memStream]struct{} // streams of principals that rechecks may revoke
	sessions   map[api.ID]*Session
	groups     map[string]*group
	events     map[*memStream]*eventSub
	cursor     uint64
	principals []api.Principal
	shutdowns  []api.ShutdownRequest
	selfTokens map[string]api.ID
}

var (
	_ wisp.Service       = (*Service)(nil)
	_ wisp.Scoper        = (*Service)(nil)
	_ wisp.Shutdowner    = (*Service)(nil)
	_ wisp.Creator       = (*Service)(nil)
	_ wisp.Selfer        = (*view)(nil)
	_ wisp.Creator       = (*view)(nil)
	_ wisp.TokenKeeper   = (*handle)(nil)
	_ wisp.PolicyReducer = (*Service)(nil)
	_ wisp.PolicyReducer = (*view)(nil)
)

// New returns an empty service.
func New(o Options) *Service {
	s := &Service{
		o:          o,
		limits:     o.Limits,
		now:        o.Now,
		sessions:   map[api.ID]*Session{},
		groups:     map[string]*group{},
		events:     map[*memStream]*eventSub{},
		selfTokens: map[string]api.ID{},
		guards:     map[*memStream]struct{}{},
	}
	if s.limits.MaxCols == 0 {
		s.limits = api.DefaultLimits()
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.instance = mustID(api.KindInstance)
	s.started = s.now()
	s.store = o.Tokens
	if s.store == nil {
		st, err := access.Open(access.Options{Now: s.now, WeakTokens: o.WeakTokens})
		if err != nil {
			panic(err) // a store without a file cannot fail to open
		}
		s.store = st
	}
	s.auth, s.aware = o.Authorizer, o.Authorizer == nil || o.Tokens != nil
	if s.auth == nil {
		s.auth = access.NewAuthorizer(s.store, nil)
	}
	return s
}

// TokenStore returns the token store of locked sessions and groups. Change tokens through the service (TokenKeeper,
// Locker), so open streams are rechecked; a change made directly to the store reaches open streams only at the next
// recheck.
func (s *Service) TokenStore() *access.Store { return s.store }

func mustID(k api.IDKind) api.ID {
	id, err := api.NewID(k, nil)
	if err != nil {
		panic(err) // crypto/rand does not fail on supported systems
	}
	return id
}

// As returns a view of the service that acts for p.
func (s *Service) As(p api.Principal) wisp.Service {
	s.mu.Lock()
	s.principals = append(s.principals, p)
	s.mu.Unlock()
	return &view{svc: s, p: p}
}

// Principals returns the principals As was called with, oldest first.
func (s *Service) Principals() []api.Principal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]api.Principal(nil), s.principals...)
}

// Shutdowns returns the shutdown requests received, oldest first. The fake records them and changes nothing else.
func (s *Service) Shutdowns() []api.ShutdownRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]api.ShutdownRequest(nil), s.shutdowns...)
}

// SelfToken returns a new self credential for the session, which a self principal presents to reach it.
func (s *Service) SelfToken(id api.ID) string {
	tok, err := api.NewToken(nil)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.selfTokens[tok] = id
	s.mu.Unlock()
	return tok
}

// Script returns the script handle of a session, or nil when there is no session with the ID.
func (s *Service) Script(id api.ID) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// Scripts returns the script handles of every session, ordered by number.
func (s *Service) Scripts() []*Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ordered()
}

func (s *Service) ordered() []*Session {
	out := make([]*Session, 0, len(s.sessions))
	for _, x := range s.sessions {
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].info.Number < out[j].info.Number })
	return out
}

func (s *Service) system() *view { return &view{svc: s, p: wisp.System()} }

// The unscoped service acts as the system principal.

// Discover reports the fake server: product wisp, the limits, and the features of Options.
func (s *Service) Discover(ctx context.Context) (api.Discovery, error) {
	return s.system().Discover(ctx)
}

// Start starts a scripted session; nothing runs, and the session shows what its script sets.
func (s *Service) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	return s.system().Start(ctx, spec)
}

// Session returns the handle of the session with the ID.
func (s *Service) Session(id api.ID) wisp.Session { return s.system().Session(id) }

// Resolve turns a reference into a session ID.
func (s *Service) Resolve(ctx context.Context, ref string) (api.ID, error) {
	return s.system().Resolve(ctx, ref)
}

// List returns the sessions the filter matches, ordered by number.
func (s *Service) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	return s.system().List(ctx, f)
}

// Events opens an in-memory events stream.
func (s *Service) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	return s.system().Events(ctx, f)
}

// Groups lists the groups.
func (s *Service) Groups(ctx context.Context) ([]api.GroupInfo, error) { return s.system().Groups(ctx) }

// Group returns one group.
func (s *Service) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	return s.system().Group(ctx, name)
}

// PutGroup declares a group and starts its listed members as scripted sessions.
func (s *Service) PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error) {
	return s.system().PutGroup(ctx, name, spec)
}

// DeleteGroup removes a group and its sessions.
func (s *Service) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	return s.system().DeleteGroup(ctx, name, o)
}

// Topics opens an in-memory topics stream of a group.
func (s *Service) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	return s.system().Topics(ctx, group, o)
}

// Daemon returns diagnostics with the session and stream counts.
func (s *Service) Daemon(ctx context.Context) (api.DaemonInfo, error) { return s.system().Daemon(ctx) }

// StartCreated is Start, and reports false when IfExistsKeep returned a running session.
func (s *Service) StartCreated(ctx context.Context, spec api.Spec) (wisp.Session, bool, error) {
	return s.system().StartCreated(ctx, spec)
}

// PutGroupCreated is PutGroup, and reports whether the group did not exist before.
func (s *Service) PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error) {
	return s.system().PutGroupCreated(ctx, name, spec)
}

// Shutdown records the request (see Shutdowns).
func (s *Service) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	return s.system().Shutdown(ctx, r)
}

// view is the service acting for one principal.
type view struct {
	svc *Service
	p   api.Principal
}

func (v *view) Discover(ctx context.Context) (api.Discovery, error) {
	features := v.svc.o.Features
	if features == nil {
		features = []string{api.FeatureBridge, api.FeatureEvents, api.FeatureGroups, api.FeatureRecording,
			api.FeatureSelf, api.FeatureAssistant, api.FeatureOver}
		if v.svc.aware {
			features = append(features, api.FeatureLocks)
		}
	}
	return api.Discovery{Product: "wisp", Version: "wisptest", API: api.APIVersion, Instance: v.svc.instance,
		Listener: api.ListenerHost, Features: features, Limits: v.svc.limits}, nil
}

func (v *view) Daemon(ctx context.Context) (api.DaemonInfo, error) {
	if err := v.authorize(ctx, api.ActionDaemonRead, api.Target{}); err != nil {
		return api.DaemonInfo{}, err
	}
	s := v.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	info := api.DaemonInfo{Started: s.started, Version: "wisptest", Instance: s.instance, Epoch: 1}
	for _, x := range s.sessions {
		switch x.info.Process.State {
		case api.StatePending:
			info.Sessions.Pending++
		case api.StateRunning:
			info.Sessions.Running++
		case api.StateEnded:
			info.Sessions.Ended++
		case api.StateLost:
			info.Sessions.Lost++
		}
		for c := range x.clients {
			switch c.kind {
			case api.StreamAttach:
				info.Streams.Attach++
			case api.StreamFeed:
				info.Streams.Feed++
			case api.StreamLease:
				info.Streams.Lease++
			}
		}
	}
	info.Streams.Events = len(s.events)
	return info, nil
}

func (v *view) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	if err := v.authorize(ctx, api.ActionDaemonAdmin, api.Target{}); err != nil {
		return err
	}
	v.svc.mu.Lock()
	v.svc.shutdowns = append(v.svc.shutdowns, r)
	v.svc.mu.Unlock()
	return nil
}

func (v *view) Session(id api.ID) wisp.Session { return &handle{v: v, id: id} }

func (v *view) Resolve(ctx context.Context, ref string) (api.ID, error) {
	r, err := api.ParseRef(ref)
	if err != nil {
		return "", api.Invalid("ref", "%v", err)
	}
	s := v.svc
	s.mu.Lock()
	var found *Session
	switch r.Kind {
	case api.RefID:
		found = s.sessions[r.ID]
	case api.RefNumber:
		for _, x := range s.sessions {
			if x.info.Number == r.Number {
				found = x
			}
		}
	case api.RefName:
		found = s.byName(r.Name)
	}
	var t api.Target
	if found != nil {
		t = found.target()
	}
	s.mu.Unlock()
	if found == nil {
		if err := v.authorize(ctx, api.ActionStatus, api.Target{Group: r.Group}); err != nil {
			return "", err
		}
		return "", api.Errorf(api.CodeNoSession, "no session %q", ref)
	}
	if err := v.authorize(ctx, api.ActionStatus, t); err != nil {
		if _, ok := v.stub(found); !ok {
			return "", err
		}
	}
	return t.Session, nil
}

// byName returns the running session with the name, else the most recently ended one.
func (s *Service) byName(name string) *Session {
	var best *Session
	for _, x := range s.ordered() {
		if x.info.Name != name {
			continue
		}
		if x.running() {
			return x
		}
		if best == nil || x.info.Process.Ended.After(best.info.Process.Ended) {
			best = x
		}
	}
	return best
}

func (v *view) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	if err := f.Validate(v.svc.limits); err != nil {
		return nil, err
	}
	s := v.svc
	s.mu.Lock()
	all := s.ordered()
	s.mu.Unlock()
	out := []api.SessionInfo{}
	for _, x := range all {
		s.mu.Lock()
		t, in, removed := x.target(), x.snapshot(), x.removed
		s.mu.Unlock()
		if removed {
			continue
		}
		if v.authorize(ctx, api.ActionStatus, t) != nil {
			if stub, ok := v.stub(x); ok && matchFilter(stub, f.Match, f.Group, nil) && len(f.Meta) == 0 && f.State == "" {
				out = append(out, stub)
			}
			continue
		}
		if matchFilter(in, f.Match, f.Group, f.Meta) && (f.State == "" || in.Process.State == f.State) {
			out = append(out, in)
		}
	}
	return out, nil
}

func matchFilter(info api.SessionInfo, match, group string, meta map[string]string) bool {
	if match != "" {
		if info.Name == "" {
			return false
		}
		if ok, _ := path.Match(match, info.Name); !ok {
			return false
		}
	}
	if group != "" && info.Group != group {
		return false
	}
	for k, want := range meta {
		if got, ok := info.Meta[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func (v *view) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	sess, _, err := v.StartCreated(ctx, spec)
	return sess, err
}

func (v *view) StartCreated(ctx context.Context, spec api.Spec) (wisp.Session, bool, error) {
	s := v.svc
	if err := spec.Validate(s.limits); err != nil {
		return nil, false, err
	}
	if err := v.authorizeStart(ctx, spec); err != nil {
		return nil, false, err
	}
	if spec.Lock != nil {
		if !s.aware {
			return nil, false, errNoLocks()
		}
		if spec.Group != "" {
			return nil, false, api.Invalid("lock", "a group member uses its group's lock; lock the group instead")
		}
	}
	var under api.ID
	if spec.Over != nil {
		var err error
		if under, err = v.boxUnder(ctx, spec.Over); err != nil {
			return nil, false, err
		}
	}
	if err := v.authorizeReplace(ctx, spec); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if spec.Over != nil {
		if err := s.checkBoxLocked(under); err != nil {
			return nil, false, err
		}
	}
	before := len(s.sessions)
	x, err := s.startLocked(spec)
	if err != nil {
		return nil, false, err
	}
	created := len(s.sessions) > before || spec.IfExists == api.IfExistsReplace
	if !created && spec.Over == nil && !s.keptAccepts(x, spec) {
		return nil, false, api.Errorf(api.CodeExists, "a running session has the name but not the spec's lock")
	}
	if created && spec.Over != nil {
		s.registerBoxLocked(x, s.sessions[under], *spec.Over)
	}
	return &handle{v: v, id: x.info.ID}, created, nil
}

// authorizeStart checks what starting the spec needs: spawn for the program, or control of the group when the spec
// runs a listed member's own program, and for a recording into a chosen file outside the recording directory, a
// service that allows such paths and the record.file action.
func (v *view) authorizeStart(ctx context.Context, spec api.Spec) error {
	t := api.Target{Group: spec.Group}
	if listed, policy := v.svc.listedMember(spec); listed {
		if policy.Start == "none" && v.p.Kind != api.PrincipalSystem {
			return api.Errorf(api.CodeRefused, "the group's policy forbids starting members")
		}
		if err := v.authorize(ctx, api.ActionControl, t); err != nil {
			return err
		}
	} else if err := v.authorize(ctx, api.ActionSpawn, t); err != nil {
		return err
	}
	if spec.Record != nil && v.svc.outside(spec.Record.Path) {
		if err := v.svc.outsideAllowed(v.p); err != nil {
			return err
		}
		t.Path = spec.Record.Path
		if err := v.authorize(ctx, api.ActionRecordFile, t); err != nil {
			return err
		}
	}
	return nil
}

// outside reports whether a recording path a client chose lies outside the recording directory.
func (s *Service) outside(path string) bool { return path != "" && !record.Inside(s.o.RecordDir, path) }

// outsideAllowed refuses a recording path outside the recording directory unless Options.AllowOutsideDir is set and
// the principal is the host, a host-identified user, or a same-user local peer, as the server does.
func (s *Service) outsideAllowed(p api.Principal) error {
	if !s.o.AllowOutsideDir {
		return api.Errorf(api.CodeForbidden, "this server writes recordings only inside its recording directory")
	}
	if p.Kind != api.PrincipalSystem && p.Kind != api.PrincipalLocal && p.Kind != api.PrincipalHost {
		return api.Errorf(api.CodeForbidden, "network and token clients record only inside the server's recording directory")
	}
	return nil
}

// authorizeReplace checks that a start with IfExistsReplace may stop and remove the running session it replaces.
func (v *view) authorizeReplace(ctx context.Context, spec api.Spec) error {
	if spec.IfExists != api.IfExistsReplace {
		return nil
	}
	name := spec.Name
	if spec.Group != "" {
		name = api.MemberName(spec.Group, spec.Member)
	}
	if name == "" {
		return nil
	}
	s := v.svc
	s.mu.Lock()
	old := s.byName(name)
	var t api.Target
	running := old != nil && old.running()
	if running {
		t = old.target()
	}
	s.mu.Unlock()
	if !running {
		return nil
	}
	if err := v.authorize(ctx, api.ActionStop, t); err != nil {
		return err
	}
	return v.authorize(ctx, api.ActionRemove, t)
}

// listedMember reports whether the spec runs a member its declared group lists, with the listed program.
func (s *Service) listedMember(spec api.Spec) (bool, api.GroupPolicy) {
	if spec.Group == "" {
		return false, api.GroupPolicy{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[spec.Group]
	if g == nil || !g.declared {
		return false, api.GroupPolicy{}
	}
	for _, m := range g.spec.Members {
		if m.Member == spec.Member && sameProgram(m.Program, spec.Program) {
			return true, g.spec.Policy
		}
	}
	return false, api.GroupPolicy{}
}

func sameProgram(a, b api.Program) bool {
	return slices.Equal(a.Argv, b.Argv) && slices.Equal(a.Env, b.Env) && a.InheritEnv == b.InheritEnv && a.Dir == b.Dir
}

func (s *Service) startLocked(spec api.Spec) (*Session, error) {
	name := spec.Name
	if spec.Group != "" {
		name = api.MemberName(spec.Group, spec.Member)
	}
	var replace *Session
	if name != "" {
		if old := s.byName(name); old != nil && old.running() {
			switch spec.IfExists {
			case api.IfExistsKeep:
				return old, nil
			case api.IfExistsReplace:
				replace = old
			case api.IfExistsSuffix:
				for i := 2; ; i++ {
					n := fmt.Sprintf("%s-%d", name, i)
					if o := s.byName(n); o == nil || !o.running() {
						name = n
						break
					}
				}
			default:
				return nil, api.Errorf(api.CodeExists, "a running session is named %q", name)
			}
		}
	}
	x := newSession(s, spec, name)
	if spec.Lock != nil {
		// The lock exists before anything can reach the session.
		if err := s.store.Lock(access.Session(x.info.ID), *spec.Lock); err != nil {
			return nil, err
		}
		s.scheduleExpiry()
	}
	if replace != nil {
		replace.endLocked(nil, api.EndedByReplace)
		replace.removeLocked()
	}
	s.sessions[x.info.ID] = x
	if spec.Group != "" {
		s.groupLocked(spec.Group, true)
	}
	s.publishLocked(x)
	s.yieldNameLocked(name, x)
	return x, nil
}

// yieldNameLocked takes the name from the ended sessions other than keep that hold it, as the server does: a session
// that takes the name of an ended one leaves that one unnamed.
func (s *Service) yieldNameLocked(name string, keep *Session) {
	if name == "" {
		return
	}
	for _, x := range s.ordered() {
		if x != keep && x.info.Name == name && !x.running() {
			x.info.Name = ""
			x.changedLocked()
		}
	}
}

func (s *Service) nextNumberLocked() int {
	used := map[int]bool{}
	for _, x := range s.sessions {
		used[x.info.Number] = true
	}
	n := 1
	for used[n] {
		n++
	}
	return n
}
