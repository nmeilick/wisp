package service

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// Defaults of topics streams.
const (
	// DefaultCallTimeout is the timeout of calls that give none.
	DefaultCallTimeout = 10 * time.Second
	// topicQueue bounds the droppable messages queued for one topics client; more are dropped and counted.
	topicQueue = 256
)

// topics is a group's topics: who is connected, the keyboard, retained pushes, and calls waiting for replies.
type topics struct {
	s     *Service
	group string

	mu       sync.Mutex
	members  map[*topicStream]struct{}
	keyboard *topicStream
	retained map[string]jsontext.Value
	// retainedBytes is the size of the retained pushes, topics included, bounded by maxRetainedBytes.
	retainedBytes int64
	// extensions are the group's declared extensions: the only names whose state topics the keyboard display may
	// push. policy is the group's policy as group frames report it.
	extensions map[string]bool
	sources    []api.Extension // the declared extensions, for the displays' ready frames
	policy     api.GroupPolicy
	calls      map[uint64]*pendingCall
	nextCall   uint64
}

// pendingCall is a call delivered under the server's number, waiting for the first reply from one of its targets.
type pendingCall struct {
	from    *topicStream
	id      uint64 // the caller's own id
	targets map[*topicStream]bool
	timer   stream.Timer
}

// Bounds of a group's retained pushes; a push past them fails with limit.
const (
	maxRetainedTopics = 256
	maxRetainedBytes  = 4 << 20
)

// setSpec takes the group's declared extensions and policy, and tells every client when the policy changed.
func (t *topics) setSpec(spec api.GroupSpec) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.extensions = map[string]bool{}
	t.sources = slices.Clone(spec.Extensions)
	for _, x := range spec.Extensions {
		t.extensions[x.Name] = true
	}
	for topic := range t.retained {
		if name, ok := strings.CutPrefix(topic, api.StateTopicPrefix); ok && !t.extensions[name] {
			_ = t.retainLocked(topic, nil) // the state of an extension the group no longer declares
		}
	}
	if t.policy != spec.Policy {
		t.policy = spec.Policy
		t.broadcastStateLocked()
	}
}

// retainLocked keeps data as the retained push of topic, or drops the topic for nil data, within the bounds.
func (t *topics) retainLocked(topic string, data jsontext.Value) error {
	old, had := t.retained[topic]
	size := t.retainedBytes
	if had {
		size -= int64(len(topic) + len(old))
	}
	if data == nil {
		delete(t.retained, topic)
		t.retainedBytes = size
		return nil
	}
	size += int64(len(topic) + len(data))
	switch {
	case !had && len(t.retained) >= maxRetainedTopics:
		return api.Errorf(api.CodeLimit, "a group retains at most %d topics", maxRetainedTopics)
	case size > maxRetainedBytes:
		return api.Errorf(api.CodeLimit, "a group retains at most %d bytes of pushes", maxRetainedBytes)
	}
	t.retained[topic] = data
	t.retainedBytes = size
	return nil
}

func newTopics(s *Service, group string) *topics {
	return &topics{s: s, group: group, members: map[*topicStream]struct{}{}, retained: map[string]jsontext.Value{},
		calls: map[uint64]*pendingCall{}}
}

func (t *topics) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.members)
}

func (t *topics) retainedTopics() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(t.retained))
}

func (t *topics) state() api.GroupState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stateLocked()
}

func (t *topics) stateLocked() api.GroupState {
	var st api.GroupState
	for m := range t.members {
		switch m.role {
		case api.TopicDisplay:
			st.Displays++
		case api.TopicController:
			st.Controllers++
		}
	}
	if t.keyboard != nil {
		st.Keyboard = t.keyboard.id
	}
	p := t.policy
	st.Policy = &p
	return st
}

func (t *topics) broadcastStateLocked() {
	st := t.stateLocked()
	for m := range t.members {
		m.q.push(st, false)
	}
}

// join adds a client in the role o asks for.
func (t *topics) join(p api.Principal, o api.TopicOptions) (*topicStream, error) {
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		return nil, err
	}
	m := &topicStream{t: t, id: id, role: o.Role, q: newFrameQueue(topicQueue),
		ready: api.Ready{Client: id, Group: t.group}}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.members[m] = struct{}{}
	if o.Role == api.TopicDisplay {
		if o.Extensions {
			m.ready.Extensions = slices.Clone(t.sources)
		}
		if o.Keyboard && (t.keyboard == nil || o.Force) {
			t.moveKeyboardLocked(m)
		}
	}
	// The group frame comes first, so a display's handlers of the retained pushes know whether it has the keyboard.
	t.broadcastStateLocked()
	if o.Role == api.TopicDisplay {
		for _, topic := range slices.Sorted(maps.Keys(t.retained)) {
			m.q.push(api.Push{Topic: topic, Data: t.retained[topic]}, false)
		}
	}
	return m, nil
}

// moveKeyboardLocked gives the keyboard to m (or frees it); calls waiting on the previous holder fail with not_shown.
func (t *topics) moveKeyboardLocked(m *topicStream) {
	old := t.keyboard
	t.keyboard = m
	if old == nil || old == m {
		return
	}
	for n, c := range t.calls {
		if c.targets[old] || c.from == old {
			t.failCallLocked(n, c, api.CodeNotShown, "the keyboard moved")
		}
	}
}

func (t *topics) failCallLocked(n uint64, c *pendingCall, code api.Code, msg string) {
	delete(t.calls, n)
	if c.timer != nil {
		c.timer.Stop()
	}
	c.from.q.push(api.Reply{ReplyTo: c.id, Error: api.Errorf(code, "%s", msg)}, false)
}

// leave removes a client.
func (t *topics) leave(m *topicStream) {
	t.mu.Lock()
	if _, ok := t.members[m]; !ok {
		t.mu.Unlock()
		return
	}
	delete(t.members, m)
	if t.keyboard == m {
		t.moveKeyboardLocked(nil)
	}
	controllers := t.stateLocked().Controllers
	for n, c := range t.calls {
		switch {
		case c.from == m:
			delete(t.calls, n)
			if c.timer != nil {
				c.timer.Stop()
			}
		case c.targets[m]:
			delete(c.targets, m)
			if len(c.targets) == 0 || (m.role == api.TopicController && controllers == 0) {
				t.failCallLocked(n, c, api.CodeNotShown, "nobody is left to answer the call")
			}
		}
	}
	t.broadcastStateLocked()
	t.mu.Unlock()
	t.s.mu.Lock()
	if g := t.s.groups[t.group]; g != nil && g.topics == t {
		t.s.gcGroupLocked(g)
	}
	t.s.mu.Unlock()
}

// end ends every client's stream, when the group is removed or the server stops.
func (t *topics) end(reason api.EndReason) {
	t.mu.Lock()
	members := slices.Collect(maps.Keys(t.members))
	for n, c := range t.calls {
		delete(t.calls, n)
		if c.timer != nil {
			c.timer.Stop()
		}
	}
	clear(t.members)
	t.keyboard = nil
	t.mu.Unlock()
	for _, m := range members {
		m.q.pushEnd(api.End{Reason: reason})
	}
}

// frame routes a client frame that passed validation.
func (t *topics) frame(m *topicStream, f api.Frame) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.members[m]; !ok {
		return nil
	}
	switch f := f.(type) {
	case api.Push:
		ext, state := strings.CutPrefix(f.Topic, api.StateTopicPrefix)
		if state && !t.extensions[ext] {
			return api.Errorf(api.CodeForbidden, "%q is not an extension the group declares", ext)
		}
		if m.role != api.TopicController && !(state && t.keyboard == m) {
			return api.Errorf(api.CodeForbidden, "only controllers push, and the keyboard display its extensions' state")
		}
		data := f.Data
		if f.Data.Kind() == 'n' && m.role == api.TopicController {
			data = nil // a topic a controller clears is not replayed
		}
		if err := t.retainLocked(f.Topic, data); err != nil {
			return err
		}
		for c := range t.members {
			if c.role == api.TopicDisplay && c != m {
				c.q.push(f, true)
			}
		}
	case api.Emit:
		if t.keyboard != m {
			return api.Errorf(api.CodeForbidden, "only the display holding the keyboard emits")
		}
		for c := range t.members {
			if c.role != api.TopicDisplay {
				c.q.push(f, true)
			}
		}
	case api.Call:
		return t.callLocked(m, f)
	case api.Reply:
		c, ok := t.calls[f.ReplyTo]
		if !ok || !c.targets[m] {
			return nil // answered already, timed out, or not this client's call
		}
		t.nextCallDone(f.ReplyTo, c)
		f.ReplyTo = c.id
		c.from.q.push(f, false)
	}
	return nil
}

func (t *topics) nextCallDone(n uint64, c *pendingCall) {
	delete(t.calls, n)
	if c.timer != nil {
		c.timer.Stop()
	}
}

// callLocked delivers a call: a controller's to the keyboard display, the keyboard display's to every controller.
func (t *topics) callLocked(m *topicStream, f api.Call) error {
	targets := map[*topicStream]bool{}
	switch {
	case m.role == api.TopicController:
		if t.keyboard != nil {
			targets[t.keyboard] = true
		}
	case t.keyboard == m:
		for c := range t.members {
			if c.role == api.TopicController {
				targets[c] = true
			}
		}
	default:
		return api.Errorf(api.CodeForbidden, "only controllers and the display holding the keyboard call")
	}
	if len(targets) == 0 {
		m.q.push(api.Reply{ReplyTo: f.ID, Error: api.Errorf(api.CodeNotShown, "nobody can answer the call")}, false)
		return nil
	}
	t.nextCall++
	n := t.nextCall
	c := &pendingCall{from: m, id: f.ID, targets: targets}
	t.calls[n] = c
	timeout := f.Timeout.Std()
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	c.timer = t.s.clock.AfterFunc(timeout, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.calls[n] == c {
			t.failCallLocked(n, c, api.CodeTimeout, "the call got no reply in time")
		}
	})
	f.ID = n
	for c := range targets {
		if !c.q.push(f, false) {
			delete(targets, c)
		}
	}
	if len(targets) == 0 {
		t.failCallLocked(n, c, api.CodeLimit, "the receiver reads too slowly")
	}
	return nil
}

// topicStream is one client of a group's topics.
type topicStream struct {
	t     *topics
	id    api.ID
	role  api.TopicRole
	ready api.Ready
	q     *frameQueue
}

var _ wisp.TopicStream = (*topicStream)(nil)

func (m *topicStream) Ready() api.Ready { return m.ready }

func (m *topicStream) Recv(ctx context.Context) (api.Frame, error) {
	f, err := m.q.pop(ctx)
	if err != nil && ctx.Err() != nil {
		m.t.leave(m)
		m.q.pushEnd(api.End{Reason: api.EndClosed})
	}
	return f, err
}

func (m *topicStream) Send(ctx context.Context, f api.Frame) error {
	if m.q.isEnded() {
		return api.Errorf(api.CodeNoRoute, "the stream has ended")
	}
	if err := api.ValidateFrame(api.StreamTopics, f, m.t.s.limits); err != nil {
		m.q.push(api.ErrorFrame{Error: api.AsError(err)}, false)
		return nil
	}
	switch f := f.(type) {
	case api.Ping:
		m.q.push(api.Pong(f), false)
		return nil
	case api.Close:
		m.t.leave(m)
		m.q.pushEnd(api.End{Reason: api.EndClosed})
		return nil
	}
	if err := m.t.frame(m, f); err != nil {
		var id uint64
		if c, ok := f.(api.Call); ok {
			id = c.ID
		}
		m.q.push(api.ErrorFrame{ID: id, Error: api.AsError(err)}, false)
	}
	return nil
}

func (m *topicStream) Close(ctx context.Context) error {
	m.t.leave(m)
	m.q.pushEnd(api.End{Reason: api.EndClosed})
	return nil
}

// frameQueue is the outbound queue of a topics client: droppable messages beyond its bound are dropped and reported
// with a dropped frame; control frames are always kept, up to a hard bound that fails calls instead.
type frameQueue struct {
	max int

	mu      sync.Mutex
	items   []api.Frame
	dropped uint64
	ended   bool // the end frame is queued
	done    bool // the end frame was returned
	wake    chan struct{}
}

func newFrameQueue(max int) *frameQueue { return &frameQueue{max: max, wake: make(chan struct{}, 1)} }

// push queues f and reports whether it was queued.
func (q *frameQueue) push(f api.Frame, droppable bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.ended:
		return false
	case droppable && len(q.items) >= q.max:
		q.dropped++
		return false
	case len(q.items) >= 4*q.max:
		return false
	}
	q.items = append(q.items, f)
	q.signal()
	return true
}

func (q *frameQueue) pushEnd(e api.End) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return
	}
	q.ended = true
	q.items = append(q.items, e)
	q.signal()
}

func (q *frameQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *frameQueue) isEnded() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.ended
}

func (q *frameQueue) pop(ctx context.Context) (api.Frame, error) {
	for {
		q.mu.Lock()
		if q.dropped > 0 {
			n := q.dropped
			q.dropped = 0
			q.mu.Unlock()
			return api.Dropped{Count: n}, nil
		}
		if len(q.items) > 0 {
			f := q.items[0]
			q.items[0] = nil
			q.items = q.items[1:]
			if _, ok := f.(api.End); ok {
				q.done = true
			}
			q.mu.Unlock()
			return f, nil
		}
		if q.done {
			q.mu.Unlock()
			return nil, io.EOF
		}
		q.mu.Unlock()
		select {
		case <-q.wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
