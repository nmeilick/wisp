package wisptest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// Bounds of a group's retained pushes, as on the server; a push past them fails with limit.
const (
	maxRetainedTopics = 256
	maxRetainedBytes  = 4 << 20
)

// group is a group's declaration and its topics hub.
type group struct {
	name     string
	created  time.Time
	declared bool
	spec     api.GroupSpec

	retained map[string]jsontext.Value
	// retainedBytes is the size of the retained pushes, topics included, bounded by maxRetainedBytes.
	retainedBytes int
	members       map[*memStream]api.TopicOptions
	keyboard      *memStream
	calls         map[uint64]pendingCall
	nextCall      uint64
}

// pendingCall maps a call the server renumbered back to its caller.
type pendingCall struct {
	from *memStream
	id   uint64
	to   map[*memStream]bool // the clients that may answer
}

func (s *Service) groupLocked(name string, create bool) *group {
	g := s.groups[name]
	if g == nil && create {
		g = &group{name: name, created: s.now(), retained: map[string]jsontext.Value{},
			members: map[*memStream]api.TopicOptions{}, calls: map[uint64]pendingCall{}}
		s.groups[name] = g
	}
	return g
}

// liveGroupLocked returns the group when it exists: declared, or with sessions.
func (s *Service) liveGroupLocked(name string) *group {
	g := s.groups[name]
	if g == nil {
		return nil
	}
	if g.declared {
		return g
	}
	for _, x := range s.sessions {
		if x.info.Group == name {
			return g
		}
	}
	return nil
}

// groupInfoLocked builds the group object with the sessions visible reports.
func (s *Service) groupInfoLocked(g *group, visible func(*Session) bool) api.GroupInfo {
	info := api.GroupInfo{Name: g.name, Created: g.created, Declared: g.declared,
		Locked: s.store.Locked(access.Group(g.name)), Members: slices.Clone(g.spec.Members), Policy: g.spec.Policy,
		Sessions: []api.GroupSession{}, State: g.state()}
	for _, e := range g.spec.Extensions {
		sum := sha256.Sum256([]byte(e.Source))
		info.Extensions = append(info.Extensions, api.ExtensionInfo{Name: e.Name, SHA256: hex.EncodeToString(sum[:])})
	}
	for _, x := range s.ordered() {
		if x.info.Group == g.name && visible(x) {
			info.Sessions = append(info.Sessions, api.GroupSession{ID: x.info.ID, Member: x.info.Member,
				Number: x.info.Number, State: x.info.Process.State})
		}
	}
	for t := range g.retained {
		info.Topics = append(info.Topics, t)
	}
	sort.Strings(info.Topics)
	return info
}

func (g *group) state() api.GroupState {
	var st api.GroupState
	for _, o := range g.members {
		switch o.Role {
		case api.TopicDisplay:
			st.Displays++
		case api.TopicController:
			st.Controllers++
		}
	}
	if g.keyboard != nil {
		st.Keyboard = g.keyboard.id
	}
	p := g.spec.Policy
	st.Policy = &p
	return st
}

// visibleTo returns a filter of the sessions the view may see. It authorizes with the service locked, as events
// streams do.
func (v *view) visibleTo(ctx context.Context) func(*Session) bool {
	return func(x *Session) bool { return v.authorize(ctx, api.ActionStatus, x.target()) == nil }
}

func (v *view) Groups(ctx context.Context) ([]api.GroupInfo, error) {
	s := v.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []api.GroupInfo{}
	names := make([]string, 0, len(s.groups))
	for n := range s.groups {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if g := s.liveGroupLocked(n); g != nil && v.authorize(ctx, api.ActionStatus, api.Target{Group: n}) == nil {
			out = append(out, s.groupInfoLocked(g, v.visibleTo(ctx)))
		}
	}
	return out, nil
}

func (v *view) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	if err := v.authorize(ctx, api.ActionStatus, api.Target{Group: name}); err != nil {
		return api.GroupInfo{}, err
	}
	s := v.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.liveGroupLocked(name)
	if g == nil {
		return api.GroupInfo{}, api.Errorf(api.CodeNoGroup, "no group %q", name)
	}
	return s.groupInfoLocked(g, v.visibleTo(ctx)), nil
}

func (v *view) PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error) {
	g, _, err := v.PutGroupCreated(ctx, name, spec)
	return g, err
}

func (v *view) PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (info api.GroupInfo, created bool, err error) {
	info, err = v.putGroup(ctx, name, spec, &created)
	return info, created, err
}

func (v *view) putGroup(ctx context.Context, name string, spec api.GroupSpec, created *bool) (api.GroupInfo, error) {
	s := v.svc
	if err := api.CheckName(name); err != nil {
		return api.GroupInfo{}, api.Invalid("name", "group name %v", err)
	}
	if err := spec.Validate(s.limits); err != nil {
		return api.GroupInfo{}, err
	}
	if spec.Lock != nil && !s.aware {
		return api.GroupInfo{}, errNoLocks()
	}
	t := api.Target{Group: name}
	if err := v.authorize(ctx, api.ActionControl, t); err != nil {
		return api.GroupInfo{}, err
	}
	// Create-only: a declared group is answered as it is; for another, sessions stay whether listed or not, and only
	// listed members without any session start. The field is not kept.
	keep := spec.IfExists == api.IfExistsKeep
	spec.IfExists = ""
	s.mu.Lock()
	if g := s.groups[name]; keep && g != nil && g.declared {
		defer s.mu.Unlock()
		return s.groupInfoLocked(g, v.visibleTo(ctx)), nil
	}
	existed := s.liveGroupLocked(name) != nil
	var old *api.GroupSpec
	if g := s.groups[name]; g != nil && (g.declared || g.spec.Policy != (api.GroupPolicy{})) {
		o := g.spec
		old = &o
	}
	removes := false
	for _, x := range s.sessions {
		if !keep && x.info.Group == name &&
			!slices.ContainsFunc(spec.Members, func(m api.MemberSpec) bool { return m.Member == x.info.Member }) {
			removes = true
		}
	}
	s.mu.Unlock()
	if defines(old, spec) {
		if err := v.authorize(ctx, api.ActionGroupDefine, t); err != nil {
			return api.GroupInfo{}, err
		}
	}
	if removes {
		if err := v.authorize(ctx, api.ActionRemove, t); err != nil {
			return api.GroupInfo{}, err
		}
	}
	if spec.Lock != nil {
		switch obj := access.Group(name); {
		case s.store.Locked(obj):
			if err := v.authorize(ctx, api.ActionTokens, t); err != nil {
				return api.GroupInfo{}, err
			}
		case existed:
			return api.GroupInfo{}, api.Errorf(api.CodeExists,
				"group %q exists open; groups are locked only when they are created", name)
		default:
			if err := s.store.Lock(obj, *spec.Lock); err != nil {
				return api.GroupInfo{}, err
			}
			s.lockChanged()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	*created = s.liveGroupLocked(name) == nil
	g := s.groupLocked(name, true)
	g.declared = true
	g.setSpecLocked(spec)
	listed := map[string]bool{}
	for _, m := range spec.Members {
		listed[m.Member] = true
		if m.Later {
			continue
		}
		if x := s.byName(api.MemberName(name, m.Member)); x != nil && x.running() {
			continue
		}
		if keep && slices.ContainsFunc(s.ordered(), func(x *Session) bool {
			return x.info.Group == name && x.info.Member == m.Member
		}) {
			continue
		}
		if _, err := s.startLocked(api.Spec{Group: name, Member: m.Member, Program: m.Program, Cols: m.Cols,
			Rows: m.Rows}); err != nil {
			return api.GroupInfo{}, err
		}
	}
	for _, x := range s.ordered() {
		if !keep && x.info.Group == name && !listed[x.info.Member] {
			x.endLocked(nil, api.EndedByStop)
			x.removeLocked()
		}
	}
	return s.groupInfoLocked(g, v.visibleTo(ctx)), nil
}

// setSpecLocked takes the group's declaration: the state of extensions it no longer declares is dropped, and every
// client hears of a changed policy.
func (g *group) setSpecLocked(spec api.GroupSpec) {
	old := g.spec.Policy
	g.spec = spec
	for topic := range g.retained {
		if name, ok := strings.CutPrefix(topic, api.StateTopicPrefix); ok && !g.declares(name) {
			_ = g.retain(topic, nil)
		}
	}
	if old != spec.Policy {
		g.broadcastState()
	}
}

// declares reports whether the group declares the extension.
func (g *group) declares(ext string) bool {
	return slices.ContainsFunc(g.spec.Extensions, func(x api.Extension) bool { return x.Name == ext })
}

// policyRank orders a policy value; a higher rank allows more. Empty values take the defaults, which allow most,
// except the clipboard, whose default strips.
func policyRank(field, value string) int {
	order := map[string][]string{
		"start":     {"none", "listed"},
		"read":      {"none", "screen"},
		"type":      {"none", "prompt", "keys", "free"},
		"manage":    {"none", "remove"},
		"clipboard": {"strip", "allow"},
	}[field]
	if value == "" {
		if field == "clipboard" {
			return 0
		}
		return len(order) - 1
	}
	return slices.Index(order, value)
}

// raises reports whether the new policy allows more than the old one anywhere.
func raises(old, new api.GroupPolicy) bool {
	pairs := [][3]string{
		{"start", old.Start, new.Start}, {"read", old.Read, new.Read}, {"type", old.Type, new.Type},
		{"manage", old.Manage, new.Manage}, {"clipboard", string(old.Clipboard), string(new.Clipboard)},
	}
	for _, p := range pairs {
		if policyRank(p[0], p[2]) > policyRank(p[0], p[1]) {
			return true
		}
	}
	return false
}

// defines reports whether the new spec changes what the group runs or shows, which needs group.define: a listed
// member with a program it did not have, changed extensions, or a raised policy.
func defines(old *api.GroupSpec, spec api.GroupSpec) bool {
	if old == nil {
		return len(spec.Members) > 0 || len(spec.Extensions) > 0
	}
	for _, m := range spec.Members {
		i := slices.IndexFunc(old.Members, func(o api.MemberSpec) bool { return o.Member == m.Member })
		if i < 0 || !sameProgram(old.Members[i].Program, m.Program) {
			return true
		}
	}
	if !slices.Equal(old.Extensions, spec.Extensions) {
		return true
	}
	return raises(old.Policy, spec.Policy)
}

// ReduceGroup lowers a group's policy without its full declaration (wisp.PolicyReducer).
func (s *Service) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	return s.system().ReduceGroup(ctx, name, p)
}

// ReduceGroup lowers a group's policy (wisp.PolicyReducer): set fields replace the group's values when they allow
// no more; one that would allow more refuses the whole call with refused. Displays get a group frame with the new
// policy.
func (v *view) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	s := v.svc
	if err := (api.GroupSpec{Policy: p}).Validate(s.limits); err != nil {
		return api.GroupInfo{}, err
	}
	if err := v.authorize(ctx, api.ActionControl, api.Target{Group: name}); err != nil {
		return api.GroupInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.liveGroupLocked(name)
	if g == nil {
		return api.GroupInfo{}, api.Errorf(api.CodeNoGroup, "no group %q", name)
	}
	next := g.spec.Policy
	set := func(field string, dst *string, value string) bool {
		if value == "" {
			return true
		}
		if policyRank(field, value) > policyRank(field, *dst) {
			return false
		}
		*dst = value
		return true
	}
	clip := string(next.Clipboard)
	ok := set("start", &next.Start, p.Start) && set("read", &next.Read, p.Read) && set("type", &next.Type, p.Type) &&
		set("manage", &next.Manage, p.Manage) && set("clipboard", &clip, string(p.Clipboard))
	if !ok {
		return api.GroupInfo{}, api.Errorf(api.CodeRefused, "a group's policy can only be lowered here")
	}
	next.Clipboard = api.Clipboard(clip)
	spec := g.spec
	spec.Policy = next
	g.setSpecLocked(spec)
	return s.groupInfoLocked(g, v.visibleTo(ctx)), nil
}

func (v *view) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	if err := v.authorize(ctx, api.ActionRemove, api.Target{Group: name}); err != nil {
		return err
	}
	s := v.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.liveGroupLocked(name)
	if g == nil {
		return api.Errorf(api.CodeNoGroup, "no group %q", name)
	}
	var members []*Session
	for _, x := range s.ordered() {
		if x.info.Group == name {
			if x.running() && !o.Force {
				return api.Errorf(api.CodeRunning, "member %s still runs; delete with force", x.info.Member)
			}
			members = append(members, x)
		}
	}
	for _, x := range members {
		x.endLocked(nil, api.EndedByStop)
		x.removeLocked()
	}
	for m := range g.members {
		m.finishLocked(api.EndRemoved, false)
	}
	delete(s.groups, name)
	_ = s.store.Unlock(access.Group(name))
	return nil
}

func (v *view) Topics(ctx context.Context, name string, o api.TopicOptions) (wisp.TopicStream, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if o.Role == "" {
		o.Role = api.TopicObserver
	}
	t := api.Target{Group: name}
	a := api.ActionTopic
	switch {
	case o.Role == api.TopicController:
		a = api.ActionControl
	case o.Keyboard:
		// The keyboard display acts for the group, which a suggest-only principal must not; it shows the group
		// without the keyboard instead.
		if v.authorize(ctx, api.ActionControl, t) == nil {
			a = api.ActionControl
		} else {
			o.Keyboard, o.Force = false, false
		}
	}
	checks := []check{{a, t}}
	if o.Keyboard {
		checks = append(checks, check{api.ActionTopic, t})
	}
	for _, c := range checks {
		if err := v.authorize(ctx, c.a, c.t); err != nil {
			return nil, err
		}
	}
	s := v.svc
	s.mu.Lock()
	g := s.liveGroupLocked(name)
	if g == nil {
		s.mu.Unlock()
		return nil, api.Errorf(api.CodeNoGroup, "no group %q", name)
	}
	m := s.newStream(api.StreamTopics, v.p)
	m.info.Label = o.Label
	m.ready.Group = name
	s.guardLocked(m, v, checks...)
	g.members[m] = o
	if o.Role == api.TopicDisplay && o.Keyboard && (g.keyboard == nil || o.Force) {
		g.moveKeyboard(m)
	}
	m.handle = func(f api.Frame) error {
		if err := api.ValidateFrame(api.StreamTopics, f, s.limits); err != nil {
			m.q.push(api.ErrorFrame{Error: api.AsError(err)})
			return nil
		}
		if err := g.frame(m, f); err != nil {
			var id uint64
			if c, ok := f.(api.Call); ok {
				id = c.ID
			}
			m.q.push(api.ErrorFrame{ID: id, Error: api.AsError(err)})
		}
		return nil
	}
	m.topics = true
	m.onEnd = func() {
		delete(g.members, m)
		if g.keyboard == m {
			g.moveKeyboard(nil)
		}
		controllers := g.state().Controllers
		for id, c := range g.calls {
			switch {
			case c.from == m:
				delete(g.calls, id)
			case c.to[m]:
				delete(c.to, m)
				if len(c.to) == 0 || (o.Role == api.TopicController && controllers == 0) {
					g.failCall(id, c, api.CodeNotShown, "nobody is left to answer the call")
				}
			}
		}
		g.broadcastState()
	}
	// The group frame comes first, so a display's handlers of the retained pushes know whether it has the keyboard.
	g.broadcastState()
	if o.Role == api.TopicDisplay {
		topics := make([]string, 0, len(g.retained))
		for t := range g.retained {
			topics = append(topics, t)
		}
		sort.Strings(topics)
		for _, t := range topics {
			m.q.push(api.Push{Topic: t, Data: g.retained[t]})
		}
	}
	s.mu.Unlock()
	s.recheck(m)
	return m, nil
}

func (g *group) broadcastState() {
	st := g.state()
	for m := range g.members {
		m.q.push(st)
	}
}

// moveKeyboard gives the keyboard to m, or frees it; calls waiting on the previous holder fail with not_shown.
func (g *group) moveKeyboard(m *memStream) {
	old := g.keyboard
	g.keyboard = m
	if old == nil || old == m {
		return
	}
	for id, c := range g.calls {
		if c.to[old] || c.from == old {
			g.failCall(id, c, api.CodeNotShown, "the keyboard moved")
		}
	}
}

func (g *group) failCall(id uint64, c pendingCall, code api.Code, msg string) {
	delete(g.calls, id)
	c.from.q.push(api.Reply{ReplyTo: c.id, Error: api.Errorf(code, "%s", msg)})
}

// retain keeps data as the retained push of topic, or drops the topic for nil data, within the bounds.
func (g *group) retain(topic string, data jsontext.Value) error {
	old, had := g.retained[topic]
	size := g.retainedBytes
	if had {
		size -= len(topic) + len(old)
	}
	if data == nil {
		delete(g.retained, topic)
		g.retainedBytes = size
		return nil
	}
	size += len(topic) + len(data)
	switch {
	case !had && len(g.retained) >= maxRetainedTopics:
		return api.Errorf(api.CodeLimit, "a group retains at most %d topics", maxRetainedTopics)
	case size > maxRetainedBytes:
		return api.Errorf(api.CodeLimit, "a group retains at most %d bytes of pushes", maxRetainedBytes)
	}
	g.retained[topic] = data
	g.retainedBytes = size
	return nil
}

// frame routes a client frame of a topics stream that passed validation; the service is locked. Errors reach the
// client as error frames.
func (g *group) frame(m *memStream, f api.Frame) error {
	role := g.members[m].Role
	switch f := f.(type) {
	case api.Push:
		ext, state := strings.CutPrefix(f.Topic, api.StateTopicPrefix)
		if state && !g.declares(ext) {
			return api.Errorf(api.CodeForbidden, "%q is not an extension the group declares", ext)
		}
		if role != api.TopicController && !(state && g.keyboard == m) {
			return api.Errorf(api.CodeForbidden, "only controllers push, and the keyboard display its extensions' state")
		}
		data := f.Data
		if f.Data.Kind() == 'n' && role == api.TopicController {
			data = nil // a topic a controller clears is not replayed
		}
		if err := g.retain(f.Topic, data); err != nil {
			return err
		}
		g.send(func(o api.TopicOptions, c *memStream) bool { return o.Role == api.TopicDisplay && c != m }, f)
	case api.Emit:
		if g.keyboard != m {
			return api.Errorf(api.CodeForbidden, "only the display holding the keyboard emits")
		}
		g.send(func(o api.TopicOptions, _ *memStream) bool { return o.Role != api.TopicDisplay }, f)
	case api.Call:
		to := map[*memStream]bool{}
		switch {
		case role == api.TopicController:
			if g.keyboard != nil {
				to[g.keyboard] = true
			}
		case g.keyboard == m:
			for c, o := range g.members {
				if o.Role == api.TopicController {
					to[c] = true
				}
			}
		default:
			return api.Errorf(api.CodeForbidden, "only controllers and the display holding the keyboard call")
		}
		if len(to) == 0 {
			m.q.push(api.Reply{ReplyTo: f.ID, Error: api.Errorf(api.CodeNotShown, "nobody can answer the call")})
			return nil
		}
		g.nextCall++
		g.calls[g.nextCall] = pendingCall{from: m, id: f.ID, to: to}
		f.ID = g.nextCall
		g.send(func(_ api.TopicOptions, c *memStream) bool { return to[c] }, f)
	case api.Reply:
		c, ok := g.calls[f.ReplyTo]
		if !ok || !c.to[m] {
			return nil // answered already, or not this client's call
		}
		delete(g.calls, f.ReplyTo)
		f.ReplyTo = c.id
		c.from.q.push(f)
	}
	return nil
}

func (g *group) send(to func(api.TopicOptions, *memStream) bool, f api.Frame) {
	for c, o := range g.members {
		if to(o, c) {
			c.q.push(f)
		}
	}
}

// selfSession finds the session of a self principal's credential.
func (v *view) selfSession() (*Session, error) {
	if v.p.Kind != api.PrincipalSelf {
		return nil, api.Errorf(api.CodeForbidden, "only a self credential reaches the self endpoint")
	}
	for _, t := range v.p.Tokens {
		if id, ok := v.svc.selfTokens[t]; ok {
			if x := v.svc.sessions[id]; x != nil {
				return x, nil
			}
		}
	}
	return nil, api.Errorf(api.CodeUnauthorized, "no session for this self credential")
}

// Self returns the session of the view's self credential.
func (v *view) Self(ctx context.Context) (api.SessionInfo, error) {
	v.svc.mu.Lock()
	defer v.svc.mu.Unlock()
	x, err := v.selfSession()
	if err != nil {
		return api.SessionInfo{}, err
	}
	return x.snapshot(), nil
}

// PatchSelf sets the allowed meta keys and the attention flag of the view's self session.
func (v *view) PatchSelf(ctx context.Context, p api.SelfPatch) (api.SessionInfo, error) {
	v.svc.mu.Lock()
	defer v.svc.mu.Unlock()
	x, err := v.selfSession()
	if err != nil {
		return api.SessionInfo{}, err
	}
	if err := p.Validate(x.info.Policy.SelfMeta, v.svc.limits); err != nil {
		return api.SessionInfo{}, err
	}
	if err := x.patchLocked(api.Opt[string]{}, p.Meta, p.Attention); err != nil {
		return api.SessionInfo{}, err
	}
	return x.snapshot(), nil
}
