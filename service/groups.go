package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
)

// group is a label on sessions plus topics. It exists while it is declared (PUT) or has sessions; the struct also
// stays while topics clients are connected, so their retained pushes survive a moment without members.
type group struct {
	name     string
	created  time.Time
	declared bool
	spec     api.GroupSpec
	updating bool // a PUT or DELETE is reconciling the group's sessions
	deleting bool // a DELETE is removing the group; starts into it are refused
	deleted  bool // a DELETE removed the group; a start that saw it before does not register into it
	topics   *topics
}

// joinGroupLocked records that a session joined the group, creating the group's record if needed.
func (s *Service) joinGroupLocked(name string, at time.Time) *group {
	g := s.groups[name]
	if g == nil {
		g = &group{name: name, created: at, topics: newTopics(s, name)}
		s.groups[name] = g
	}
	return g
}

func (s *Service) hasSessionsLocked(name string) bool {
	for _, e := range s.entries {
		if e.group == name {
			return true
		}
	}
	return false
}

// liveLocked returns the group if it exists: declared or with sessions.
func (s *Service) liveLocked(name string) *group {
	g := s.groups[name]
	if g == nil || !(g.declared || g.updating || s.hasSessionsLocked(name)) {
		return nil
	}
	return g
}

// gcGroupLocked drops a group's record once nothing keeps it.
func (s *Service) gcGroupLocked(g *group) {
	if g.declared || g.updating || s.hasSessionsLocked(g.name) || g.topics.count() > 0 {
		return
	}
	if s.groups[g.name] == g {
		delete(s.groups, g.name)
		s.dropGroupLock(g.name)
	}
}

func noGroup(name string) error { return api.Errorf(api.CodeNoGroup, "no group %q", name) }

// groupInfoLocked builds the group object with the sessions the view may see.
func (v *view) groupInfoLocked(ctx context.Context, g *group) api.GroupInfo {
	s := v.s
	gi := api.GroupInfo{
		Name: g.name, Created: g.created, Declared: g.declared, Members: slices.Clone(g.spec.Members),
		Policy: g.spec.Policy, Sessions: []api.GroupSession{}, Topics: g.topics.retainedTopics(),
		State: g.topics.state(), Locked: s.acc.store.Locked(access.Group(g.name)),
	}
	for _, x := range g.spec.Extensions {
		sum := sha256.Sum256([]byte(x.Source))
		gi.Extensions = append(gi.Extensions, api.ExtensionInfo{Name: x.Name, SHA256: hex.EncodeToString(sum[:])})
	}
	for _, e := range s.orderedLocked() {
		if e.group != g.name || !v.visible(ctx, e) {
			continue
		}
		gi.Sessions = append(gi.Sessions, api.GroupSession{ID: e.id, Member: e.member, Number: e.number, State: e.state})
	}
	return gi
}

func (v *view) Groups(ctx context.Context) ([]api.GroupInfo, error) {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []api.GroupInfo{}
	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		g := s.liveLocked(name)
		if g == nil || v.authorize(ctx, api.ActionStatus, api.Target{Group: name}) != nil {
			continue
		}
		out = append(out, v.groupInfoLocked(ctx, g))
	}
	return out, nil
}

func (v *view) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	if v.groupMissing(name) {
		return api.GroupInfo{}, v.missing(noGroup(name))
	}
	if err := v.authorize(ctx, api.ActionStatus, api.Target{Group: name}); err != nil {
		return api.GroupInfo{}, err
	}
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.liveLocked(name)
	if g == nil {
		return api.GroupInfo{}, v.missing(noGroup(name))
	}
	return v.groupInfoLocked(ctx, g), nil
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

func (v *view) PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error) {
	gi, _, err := v.PutGroupCreated(ctx, name, spec)
	return gi, err
}

// PutGroupCreated is PutGroup, and reports whether the group did not exist before (wisp.Creator).
func (v *view) PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error) {
	gi, created, err := v.putGroup(ctx, name, spec)
	if err != nil {
		return api.GroupInfo{}, false, err
	}
	return gi, created, nil
}

func (v *view) putGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error) {
	s := v.s
	if err := api.CheckName(name); err != nil {
		return api.GroupInfo{}, false, api.Invalid("name", "group name %v", err)
	}
	if err := spec.Validate(s.limits); err != nil {
		return api.GroupInfo{}, false, err
	}
	switch {
	case spec.Lock != nil && !s.acc.aware:
		return api.GroupInfo{}, false, errNoLocks()
	}
	t := api.Target{Group: name}
	// A refusal for a name that is free must read like one for a locked group (see missing); only a success shows
	// that the name was free.
	wasMissing := v.groupMissing(name)
	refusal := func(err error) error {
		if wasMissing {
			return v.missing(noGroup(name))
		}
		return err
	}
	if err := v.authorize(ctx, api.ActionControl, t); err != nil {
		return api.GroupInfo{}, false, refusal(err)
	}

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return api.GroupInfo{}, false, errStopping()
	}
	created := s.liveLocked(name) == nil
	g := s.groups[name]
	if g != nil && g.updating {
		s.mu.Unlock()
		return api.GroupInfo{}, false, api.Errorf(api.CodeBusy, "group %q is being updated", name)
	}
	var old *api.GroupSpec
	if g != nil && g.declared {
		o := g.spec
		old = &o
	}
	// An undeclared group may carry reductions; raising them back needs group.define as for a declared one.
	defOld := old
	if old == nil && g != nil && g.spec.Policy != (api.GroupPolicy{}) {
		defOld = &api.GroupSpec{Policy: g.spec.Policy}
	}
	keep := spec.IfExists == api.IfExistsKeep
	spec.IfExists = ""
	if keep && old != nil {
		defer s.mu.Unlock()
		return v.groupInfoLocked(ctx, g), false, nil
	}
	if g == nil {
		g = s.joinGroupLocked(name, s.clock.Now())
	}
	removes := false
	for _, e := range s.entries {
		if !keep && e.group == name && !slices.ContainsFunc(spec.Members, func(m api.MemberSpec) bool { return m.Member == e.member }) {
			removes = true
		}
	}
	g.updating = true
	s.mu.Unlock()

	finish := func() {
		s.mu.Lock()
		g.updating = false
		s.gcGroupLocked(g)
		s.mu.Unlock()
	}
	if defines(defOld, spec) {
		if err := v.authorize(ctx, api.ActionGroupDefine, t); err != nil {
			finish()
			return api.GroupInfo{}, false, refusal(err)
		}
	}
	if removes {
		if err := v.authorize(ctx, api.ActionRemove, t); err != nil {
			finish()
			return api.GroupInfo{}, false, refusal(err)
		}
	}
	if err := v.putGroupLock(ctx, name, spec, created); err != nil {
		finish()
		return api.GroupInfo{}, false, err
	}
	s.mu.Lock()
	g.declared = true
	g.spec = spec
	g.topics.setSpec(spec)
	s.mu.Unlock()

	err := s.reconcile(ctx, g, old, spec, keep)
	finish()
	if err != nil {
		return api.GroupInfo{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return v.groupInfoLocked(ctx, g), created, nil
}

// ReduceGroup lowers a group's policy without its full declaration (wisp.PolicyReducer): set fields replace the
// group's values when they allow no more; one that would allow more refuses the whole call.
func (v *view) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	s := v.s
	if err := (api.GroupSpec{Policy: p}).Validate(s.limits); err != nil {
		return api.GroupInfo{}, err
	}
	if v.groupMissing(name) {
		return api.GroupInfo{}, v.missing(noGroup(name))
	}
	if err := v.authorize(ctx, api.ActionControl, api.Target{Group: name}); err != nil {
		return api.GroupInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.liveLocked(name)
	switch {
	case g == nil:
		return api.GroupInfo{}, v.missing(noGroup(name))
	case g.updating:
		return api.GroupInfo{}, api.Errorf(api.CodeBusy, "group %q is being updated", name)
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
	g.spec.Policy = next
	g.topics.setSpec(g.spec)
	return v.groupInfoLocked(ctx, g), nil
}

// reconcile makes the group's sessions match its spec: unlisted members are stopped and removed; listed members
// whose program changed start again with the new one; listed members that do not run start unless Later. With
// keep it only starts listed members that have no session at all.
func (s *Service) reconcile(ctx context.Context, g *group, old *api.GroupSpec, spec api.GroupSpec, keep bool) error {
	s.mu.Lock()
	var members []*entry
	for _, e := range s.orderedLocked() {
		if e.group == g.name {
			members = append(members, e)
		}
	}
	s.mu.Unlock()
	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, e := range members {
		if !keep && !slices.ContainsFunc(spec.Members, func(m api.MemberSpec) bool { return m.Member == e.member }) {
			note(s.removeEntry(ctx, e, true))
		}
	}
	for _, m := range spec.Members {
		var cur *entry // the running session of the member, else its newest ended one
		for _, e := range members {
			if e.member != m.Member {
				continue
			}
			s.mu.Lock()
			better := cur == nil || e.running() || (!cur.running() && e.ended.After(cur.ended))
			s.mu.Unlock()
			if better {
				cur = e
			}
		}
		changed := false
		if old != nil {
			i := slices.IndexFunc(old.Members, func(o api.MemberSpec) bool { return o.Member == m.Member })
			changed = i >= 0 && !sameProgram(old.Members[i].Program, m.Program)
		}
		if keep && cur != nil {
			continue
		}
		note(s.reconcileMember(ctx, g.name, m, cur, changed))
	}
	return firstErr
}

func (s *Service) reconcileMember(ctx context.Context, group string, m api.MemberSpec, cur *entry, changed bool) error {
	if cur != nil {
		s.mu.Lock()
		running := cur.running()
		s.mu.Unlock()
		if running && !changed {
			return nil
		}
		if running {
			if err := cur.sess.Stop(ctx, api.StopOptions{}); err != nil {
				return err
			}
		} else if m.Later && !changed {
			return nil
		}
		prog := m.Program
		if prog.Env == nil {
			prog.Env = []string{}
		}
		if prog.Dir == "" {
			prog.Dir = "."
		}
		_, err := s.sys.Session(cur.id).Respawn(ctx, api.RespawnOptions{Program: prog})
		return err
	}
	if m.Later {
		return nil
	}
	_, _, err := s.startSession(ctx, s.sys, api.Spec{Group: group, Member: m.Member, Program: m.Program, Cols: m.Cols,
		Rows: m.Rows, IfExists: api.IfExistsFail})
	return err
}

// removeEntry removes a session; with force it stops the session first, else a running one fails with running.
func (s *Service) removeEntry(ctx context.Context, e *entry, force bool) error {
	if err := s.endForRemoval(ctx, e, force); err != nil {
		return err
	}
	if err := e.sess.Remove(ctx, api.RemoveOptions{Force: force}); err != nil && !isNoSession(err) {
		return err
	}
	s.forgetNow(ctx, e, api.GoneRemoved)
	return nil
}

func (v *view) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	if v.groupMissing(name) {
		return v.missing(noGroup(name))
	}
	if err := v.authorize(ctx, api.ActionRemove, api.Target{Group: name}); err != nil {
		return err
	}
	s := v.s
	s.mu.Lock()
	g := s.liveLocked(name)
	if g == nil {
		s.mu.Unlock()
		return v.missing(noGroup(name))
	}
	if g.updating {
		s.mu.Unlock()
		return api.Errorf(api.CodeBusy, "group %q is being updated", name)
	}
	var members []*entry
	for _, e := range s.orderedLocked() {
		if e.group == name {
			if e.running() && !o.Force {
				s.mu.Unlock()
				return api.Errorf(api.CodeRunning, "member %q of group %q still runs", e.member, name)
			}
			members = append(members, e)
		}
	}
	g.updating, g.deleting = true, true
	s.mu.Unlock()
	var firstErr error
	for _, e := range members {
		if err := s.removeEntry(ctx, e, o.Force); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.mu.Lock()
	g.updating, g.deleting = false, false
	deleted := firstErr == nil && !s.hasSessionsLocked(name)
	if deleted {
		g.declared, g.deleted = false, true
		g.spec = api.GroupSpec{}
		if s.groups[name] == g {
			delete(s.groups, name)
		}
		s.dropGroupLock(name)
	}
	s.mu.Unlock()
	if deleted {
		g.topics.end(api.EndRemoved)
	}
	return firstErr
}

func (v *view) Topics(ctx context.Context, name string, o api.TopicOptions) (wisp.TopicStream, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if o.Role == "" {
		o.Role = api.TopicObserver
	}
	a := api.ActionTopic
	switch {
	case o.Role == api.TopicController:
		a = api.ActionControl
	case o.Keyboard:
		// The keyboard display acts for the group (emits, calls controllers, writes extension state), which a
		// suggest-only principal must not; it shows the group without the keyboard instead.
		if v.authorize(ctx, api.ActionControl, api.Target{Group: name}) == nil {
			a = api.ActionControl
		} else {
			o.Keyboard, o.Force = false, false
		}
	}
	if o.Extensions && (o.Role != api.TopicDisplay || v.authorize(ctx, api.ActionControl, api.Target{Group: name}) != nil) {
		// The sources are the group's code; like the keyboard, they go only to displays that may act for the group.
		o.Extensions = false
	}
	if v.groupMissing(name) {
		return nil, v.missing(noGroup(name))
	}
	checks := []check{{a, api.Target{Group: name}}}
	if o.Keyboard {
		// A display stays subject to what the topic action allows, such as an assistants' pause, with the keyboard too.
		checks = append(checks, check{api.ActionTopic, api.Target{Group: name}})
	}
	for _, c := range checks {
		if err := v.authorize(ctx, c.a, c.t); err != nil {
			return nil, err
		}
	}
	s := v.s
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errStopping()
	}
	g := s.liveLocked(name)
	if g == nil {
		s.mu.Unlock()
		return nil, v.missing(noGroup(name))
	}
	m, err := g.topics.join(v.p, o)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.guarded(v, m, m.Ready, nil, api.Target{Group: name}, checks...), nil
}

// displayType returns the Type policy of the session's group, or "" outside a group.
func (s *Service) displayType(e *entry) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.groups[e.group]; e.group != "" && g != nil {
		return g.spec.Policy.Type
	}
	return ""
}

// displayWriter refuses a group display the writer role, and its keys, when the group's policy lets displays type
// no keys.
func (s *Service) displayWriter(e *entry) error {
	switch s.displayType(e) {
	case "none":
		return api.Errorf(api.CodeRefused, "the group's policy forbids its displays to type")
	case "prompt":
		return api.Errorf(api.CodeRefused, "the group's policy lets its displays paste one line at a shell prompt, not type keys")
	}
	return nil
}

// displayInput applies the group's Type policy to a batch a group display typed, as the extension runtime does:
// "none" refuses it, "prompt" accepts one pasted line at the shell's primary prompt, and "keys" only while the
// terminal echoes.
func (s *Service) displayInput(ctx context.Context, e *entry, b api.Batch) (api.Batch, error) {
	no := false
	switch s.displayType(e) {
	case "none":
		return b, api.Errorf(api.CodeRefused, "the group's policy forbids its displays to type")
	case "prompt":
		in, err := e.sess.Status(ctx)
		if err != nil {
			return b, err
		}
		sh := in.Shell
		if len(b.Steps) != 1 || b.Steps[0].Paste == "" || strings.ContainsAny(b.Steps[0].Paste, "\r\n") || sh == nil ||
			sh.State != api.ShellPrompt {
			return b, api.Errorf(api.CodeRefused, "the group's policy lets its displays paste one line at a shell prompt")
		}
		b.Require.Prompt, b.Require.HiddenInput = sh.PromptSeq, &no
	case "keys":
		b.Require.HiddenInput = &no
	}
	return b, nil
}
