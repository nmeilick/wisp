package lua

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/reopen"
)

// memberCache is the extension's view of its sessions, kept current by an events stream, so wisp.members and
// wisp.status answer at once, also while drawing.
type memberCache struct {
	x      *Runtime
	byID   map[api.ID]*member
	listed []api.MemberSpec
	// retained are the group's topics with retained pushes when the extension started.
	retained []string
	// declared are the group's declared extensions; only those keep their state on the group's topics.
	declared []string
	policy   api.GroupPolicy
	synced   bool
	resync   map[api.ID]bool
	// before holds, during a resync, whether each member the snapshot shows was known and ended before it, so the
	// synced frame fires the events of what changed while the stream was away.
	before  map[api.ID]memberWas
	visible bool // the authorizer lets the extension see its sessions
}

type member struct {
	info     api.SessionInfo
	idle     bool
	lastText time.Time
	idleT    Timer
}

func newMemberCache(x *Runtime) *memberCache {
	return &memberCache{x: x, byID: map[api.ID]*member{}}
}

// name is the member's name within the extension: its member name in a group, else its session name or ID.
func (m *member) name() string {
	switch {
	case m.info.Member != "":
		return m.info.Member
	case m.info.Name != "":
		return m.info.Name
	}
	return string(m.info.ID)
}

// connect reads the group (listed members and policy) and the snapshot of its sessions, then follows changes in the
// background.
func (c *memberCache) connect(ctx context.Context) {
	x := c.x
	if x.cfg.Service == nil || (x.cfg.Group == "" && x.cfg.Session == "") {
		return
	}
	target := api.Target{Group: x.cfg.Group, Session: x.cfg.Session}
	if err := x.authorize(ctx, api.ActionStatus, target); err != nil {
		x.log.Warn("extension may not see its sessions", "error", err)
		return
	}
	c.visible = true
	filter := api.EventFilter{Group: x.cfg.Group}
	if x.cfg.Session != "" {
		filter = api.EventFilter{Sessions: []api.ID{x.cfg.Session}}
	} else if g, err := x.cfg.Service.Group(ctx, x.cfg.Group); err == nil {
		c.listed = g.Members
		c.retained = g.Topics
		for _, e := range g.Extensions {
			c.declared = append(c.declared, e.Name)
		}
		c.policy = g.Policy
	} else if !errors.Is(err, api.CodeNoGroup) {
		x.log.Warn("reading the group", "error", err)
	}
	if err := x.authorize(ctx, api.ActionRead, target); err != nil {
		filter.Sections = []api.Section{api.SectionProcess, api.SectionTerminal, api.SectionClients}
	}
	// The stream opens again after the manager went away; a resync then replaces what the cache knew.
	es, err := reopen.OpenEvents(ctx, x.cfg.Service, filter, reopen.Options{GiveUp: x.cfg.ReconnectFor})
	if err != nil {
		x.logFailure("opening the events stream", err)
		return
	}
	snap, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for !c.synced {
		f, err := es.Recv(snap)
		if err != nil {
			x.logFailure("reading the sessions", err)
			_ = es.Close(context.WithoutCancel(ctx))
			return
		}
		c.apply(f)
	}
	go c.follow(ctx, es)
}

func (c *memberCache) follow(ctx context.Context, es wisp.EventStream) {
	defer func() { _ = es.Close(context.WithoutCancel(ctx)) }()
	for {
		f, err := es.Recv(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				c.x.logFailure("events stream ended", err)
			}
			return
		}
		if !c.x.post(func() { c.apply(f) }) {
			return
		}
	}
}

// memberWas is what the cache knew of a member before a resync.
type memberWas struct{ known, ended bool }

// apply takes one events frame into the cache and fires the extension's member events.
func (c *memberCache) apply(f api.Frame) {
	switch f := f.(type) {
	case api.Upsert:
		m, known := c.byID[f.ID]
		if !known {
			m = &member{}
			c.byID[f.ID] = m
		}
		wasEnded := m.info.Process != nil && m.info.Process.State != api.StateRunning && m.info.Process.State != api.StatePending
		if c.resync != nil {
			if _, ok := c.before[f.ID]; !ok && !c.resync[f.ID] {
				c.before[f.ID] = memberWas{known: known, ended: wasEnded}
			}
			c.resync[f.ID] = true
		}
		boxesBefore := boxIDs(m.info)
		merge(&m.info, f.Session)
		ended := m.info.Process != nil && m.info.Process.State != api.StateRunning && m.info.Process.State != api.StatePending
		textChanged := m.info.Activity != nil && !m.info.Activity.LastText.Equal(m.lastText)
		if m.info.Activity != nil {
			m.lastText = m.info.Activity.LastText
		}
		if !c.synced {
			return
		}
		switch {
		case !known:
			c.fire("added", m)
			if ended {
				c.fire("ended", m)
			}
		case ended && !wasEnded:
			c.fire("ended", m)
		default:
			c.fire("status", m)
		}
		if known && !slices.Equal(boxesBefore, boxIDs(m.info)) {
			c.fire("box", m)
		}
		if textChanged && !ended {
			if m.idle {
				m.idle = false
				c.fire("active", m)
			}
			c.armIdle(f.ID, m)
		}
	case api.Gone:
		if m, ok := c.byID[f.ID]; ok {
			c.remove(f.ID, m)
		}
	case api.Resync:
		c.synced = false
		c.resync = map[api.ID]bool{}
		if c.before == nil {
			// A second resync before the synced frame keeps what the cache knew before the first.
			c.before = map[api.ID]memberWas{}
		}
	case api.Synced:
		if c.resync != nil {
			for id, m := range c.byID {
				if !c.resync[id] {
					c.remove(id, m)
				}
			}
			// What started, ended, or changed while the stream was away.
			for id, was := range c.before {
				m := c.byID[id]
				if m == nil {
					continue
				}
				ended := m.info.Process != nil && m.info.Process.State != api.StateRunning &&
					m.info.Process.State != api.StatePending
				switch {
				case !was.known:
					c.fire("added", m)
					if ended {
						c.fire("ended", m)
					}
				case ended && !was.ended:
					c.fire("ended", m)
				default:
					c.fire("status", m)
				}
			}
			c.resync, c.before = nil, nil
		}
		c.synced = true
	}
}

func (c *memberCache) remove(id api.ID, m *member) {
	delete(c.byID, id)
	if m.idleT != nil {
		m.idleT.Stop()
	}
	c.fire("removed", m)
}

// armIdle fires idle once the member's screen text has not changed for IdleAfter.
func (c *memberCache) armIdle(id api.ID, m *member) {
	if m.idleT != nil {
		m.idleT.Stop()
	}
	at := m.lastText
	m.idleT = c.x.clock.AfterFunc(c.x.cfg.IdleAfter, func() {
		c.x.post(func() {
			if cur, ok := c.byID[id]; ok && cur == m && m.lastText.Equal(at) && !m.idle {
				m.idle = true
				c.fire("idle", m)
			}
		})
	})
}

func (c *memberCache) fire(event string, m *member) {
	x := c.x
	if len(x.handlers[event]) == 0 {
		return
	}
	st := c.status(m)
	x.fire(event, "", func() []rt.Value { return []rt.Value{st(), rt.StringValue(m.name())} })
}

// boxIDs returns the boxes over a session, as its over section lists them.
func boxIDs(in api.SessionInfo) []api.ID {
	if in.Over == nil {
		return nil
	}
	return in.Over.Boxes
}

// merge copies an event's top-level members and the sections it carries into the cached session.
func merge(dst *api.SessionInfo, src api.SessionInfo) {
	dst.ID, dst.Number, dst.Name, dst.Group, dst.Member = src.ID, src.Number, src.Name, src.Group, src.Member
	dst.Locked, dst.Meta, dst.Created = src.Locked, src.Meta, src.Created
	if src.Process != nil {
		dst.Process = src.Process
	}
	if src.Terminal != nil {
		dst.Terminal = src.Terminal
	}
	if src.Activity != nil {
		dst.Activity = src.Activity
	}
	if src.Attention != nil {
		dst.Attention = src.Attention
	}
	if src.Recording != nil {
		dst.Recording = src.Recording
	}
	if src.Shell != nil {
		dst.Shell = src.Shell
	}
	if src.Policy != nil {
		dst.Policy = src.Policy
	}
	if src.Clients != nil {
		dst.Clients = src.Clients
	}
	if src.Over != nil {
		dst.Over = src.Over
	}
}

// names lists the members: listed members in their order, then the other sessions by number.
func (c *memberCache) names() []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range c.listed {
		out = append(out, l.Member)
		seen[l.Member] = true
	}
	rest := make([]*member, 0, len(c.byID))
	for _, m := range c.byID {
		if !seen[m.name()] {
			rest = append(rest, m)
		}
	}
	slices.SortFunc(rest, func(a, b *member) int { return cmp.Compare(a.info.Number, b.info.Number) })
	for _, m := range rest {
		out = append(out, m.name())
	}
	return out
}

// find returns the running or most recent session of a member.
func (c *memberCache) find(name string) *member {
	var best *member
	for _, m := range c.byID {
		if m.name() != name && string(m.info.ID) != name {
			continue
		}
		if best == nil || running(m) && !running(best) || running(m) == running(best) && m.info.Number > best.info.Number {
			best = m
		}
	}
	return best
}

func running(m *member) bool {
	return m.info.Process != nil && m.info.Process.State == api.StateRunning
}

func (c *memberCache) listedSpec(name string) (api.MemberSpec, bool) {
	for _, l := range c.listed {
		if l.Member == name {
			return l, true
		}
	}
	return api.MemberSpec{}, false
}

// status returns a function that builds a fresh status table for m, so the table is made inside the callback's
// budget.
func (c *memberCache) status(m *member) func() rt.Value {
	info := m.info
	idle := m.idle
	name := m.name()
	return func() rt.Value {
		x := c.x
		readNone := c.policy.Read == "none" // when the table is made, so a lowered policy applies to queued events
		if readNone && info.Attention != nil {
			att := *info.Attention
			att.Notification = nil
			info.Attention = &att
		}
		// Under read none, what the program reports about itself goes too: it is as telling as the screen.
		if readNone && info.Terminal != nil {
			term := *info.Terminal
			term.Title, term.Dir = "", nil
			info.Terminal = &term
		}
		if readNone && info.Process != nil {
			proc := *info.Process
			proc.Foreground = nil
			info.Process = &proc
		}
		if readNone && info.Shell != nil {
			sh := *info.Shell
			sh.LastLine = "" // a line of the screen
			info.Shell = &sh
		}
		v := x.encodeResult(info)
		t, ok := v.TryTable()
		if !ok {
			return rt.NilValue
		}
		r := x.r
		setField(r, t, "member", rt.StringValue(name))
		if info.Process != nil {
			setField(r, t, "state", rt.StringValue(string(info.Process.State)))
		}
		if info.Terminal != nil {
			setField(r, t, "cols", rt.IntValue(int64(info.Terminal.Cols)))
			setField(r, t, "rows", rt.IntValue(int64(info.Terminal.Rows)))
			if info.Terminal.Title != "" {
				setField(r, t, "title", rt.StringValue(info.Terminal.Title))
			}
			if info.Terminal.HiddenInput != nil {
				setField(r, t, "hidden_input", rt.BoolValue(*info.Terminal.HiddenInput))
			}
		}
		if info.Attention != nil {
			// The attention word below replaces the table, so the assistant part gets its own field.
			setField(r, t, "assistant", x.encodeResult(info.Attention.Assistant))
		}
		if word := attentionWord(info.Attention); word != "" {
			setField(r, t, "attention", rt.StringValue(word))
		}
		setField(r, t, "idle", rt.BoolValue(idle))
		return v
	}
}

// attentionWord names what needs the person's attention, or "" when nothing does.
func attentionWord(a *api.AttentionInfo) string {
	switch {
	case a == nil:
		return ""
	case a.Flag != "":
		return a.Flag
	case a.Hit > a.Seen.Hit:
		return "alert"
	case a.Notifications > a.Seen.Notifications:
		return "notification"
	case a.Bells > a.Seen.Bells:
		return "bell"
	}
	return ""
}
