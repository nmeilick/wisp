package lua

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/reopen"
)

const defaultCallTimeout = 10 * time.Second

// topicLink is the extension's display stream on its group's topics: retained pushes and calls from controllers
// come in, emits and calls to controllers go out.
type topicLink struct {
	stream      wisp.TopicStream
	client      api.ID
	keyboard    bool // owned by the runtime's goroutine
	controllers int
	pushes      map[string]jsontext.Value
	stateCh     chan []byte
	stateLost   bool // a state push was refused or not sent: push again when the keyboard returns

	sendMu sync.Mutex
	mu     sync.Mutex
	next   uint64
	calls  map[uint64]chan api.Reply
}

// connectTopics opens (or takes over) the group's topics stream as a display and follows it in the background.
func (x *Runtime) connectTopics(ctx context.Context) {
	if x.cfg.Group == "" || x.cfg.NoTopics {
		return
	}
	s := x.cfg.Topics
	if s == nil {
		if x.cfg.Service == nil {
			return
		}
		if err := x.authorize(ctx, api.ActionTopic, api.Target{Group: x.cfg.Group}); err != nil {
			x.log.Warn("extension may not use the group's topics", "error", err)
			return
		}
		var err error
		s, err = x.cfg.Service.Topics(ctx, x.cfg.Group, api.TopicOptions{
			Role: api.TopicDisplay, Label: "extension " + x.cfg.Name, Keyboard: x.cfg.Keyboard,
		})
		if err != nil {
			x.logFailure("opening the topics stream", err)
			return
		}
	}
	x.topics = &topicLink{
		stream:  s,
		client:  s.Ready().Client,
		pushes:  map[string]jsontext.Value{},
		calls:   map[uint64]chan api.Reply{},
		stateCh: make(chan []byte, 1),
	}
	x.awaitState(ctx)
	go x.followTopics(ctx, x.topics)
	go x.sendState(ctx, x.topics)
}

// stateOnTopics reports whether wisp.state lives on the group's topics: without a host store, for an extension the
// group declares (the server accepts state pushes only for those).
func (x *Runtime) stateOnTopics() bool {
	return x.cfg.State == nil && x.topics != nil && slices.Contains(x.members.declared, x.cfg.Name)
}

// stateTopic is the topic that keeps this extension's wisp.state as a retained push.
func (x *Runtime) stateTopic() string { return api.StateTopicPrefix + x.cfg.Name }

// awaitState reads the topics stream until the retained push of the extension's state arrives, when the group has
// one, so wisp.state is filled before the main module runs. Frames before it are handled as usual.
func (x *Runtime) awaitState(ctx context.Context) {
	if !x.stateOnTopics() || !slices.Contains(x.members.retained, x.stateTopic()) {
		return
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		f, err := x.topics.stream.Recv(wait)
		if err != nil {
			x.log.Warn("reading the extension's state", "error", err)
			return
		}
		if p, ok := f.(api.Push); ok && p.Topic == x.stateTopic() {
			x.setState(p.Data)
			return
		}
		x.topicFrame(f)
	}
}

// sendState pushes the newest state while this display holds the keyboard; a newer state replaces one not sent yet.
func (x *Runtime) sendState(ctx context.Context, l *topicLink) {
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-l.stateCh:
			if err := l.send(ctx, api.Push{Topic: x.stateTopic(), Data: data}); err != nil && ctx.Err() == nil {
				x.log.Warn("saving the extension's state", "error", err)
			}
		}
	}
}

func (x *Runtime) followTopics(ctx context.Context, l *topicLink) {
	defer func() {
		_ = l.current().Close(context.WithoutCancel(ctx))
		l.failCalls()
	}()
	back := reopen.Backoff{GiveUp: x.cfg.ReconnectFor}
	for {
		s := l.current()
		f, err := s.Recv(ctx)
		end, isEnd := f.(api.End)
		if x.cfg.Topics == nil && ctx.Err() == nil &&
			(err != nil && reopen.Worth(nil, err) || isEnd && reopen.Worth(&end, nil)) {
			// The manager went away: open the stream again. The keyboard is off meanwhile; the group's state
			// frame on the new stream says who holds it, and the retained pushes come again.
			x.post(func() { x.setKeyboard(false) })
			l.failCalls()
			if !x.reopenTopics(ctx, l, s, &back) {
				return
			}
			continue
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				x.log.Warn("topics stream ended", "error", err)
			}
			x.post(func() { x.setKeyboard(false) })
			return
		}
		back.Reset() // the stream works: the next loss starts with a short pause again
		if r, ok := f.(api.Reply); ok {
			l.mu.Lock()
			ch := l.calls[r.ReplyTo]
			delete(l.calls, r.ReplyTo)
			l.mu.Unlock()
			if ch != nil {
				ch <- r
			}
			continue
		}
		if !x.post(func() { x.topicFrame(f) }) {
			return
		}
	}
}

// topicFrame handles one frame from the topics stream on the runtime's goroutine.
func (x *Runtime) topicFrame(f api.Frame) {
	l := x.topics
	switch f := f.(type) {
	case api.Push:
		if f.Topic == x.stateTopic() {
			if x.stateOnTopics() && !l.keyboard {
				x.setState(f.Data)
			}
			return
		}
		l.pushes[f.Topic] = f.Data
		x.fire("push", f.Topic, func() []rt.Value {
			v, _ := x.fromJSON(f.Data)
			return []rt.Value{v, rt.StringValue(f.Topic)}
		})
	case api.Call:
		x.answerCall(f)
	case api.GroupState:
		x.setKeyboard(f.Keyboard != "" && f.Keyboard == l.client)
		if f.Policy != nil && *f.Policy != x.members.policy {
			x.members.policy = *f.Policy
			x.fire("allow", "", func() []rt.Value { return []rt.Value{x.allowTable()} })
		}
		if f.Controllers != l.controllers {
			l.controllers = f.Controllers
			n := int64(f.Controllers)
			x.fire("controller", "", func() []rt.Value { return []rt.Value{rt.IntValue(n)} })
		}
	case api.Dropped:
		x.log.Warn("topic messages dropped", "count", f.Count)
	case api.ErrorFrame:
		// The server refused a frame; the only ones a runtime sends unasked are state pushes, refused when the
		// keyboard moved, which this view may hear of before or after the refusal. Pushing the state again when the
		// keyboard returns delivers it, unless another display wrote a newer one first.
		x.log.Warn("the group refused a topics frame", "error", f.Error)
		l.stateLost = true
	}
}

func (x *Runtime) setKeyboard(on bool) {
	if x.topics == nil || x.topics.keyboard == on {
		return
	}
	x.topics.keyboard = on
	if on && x.stateOnTopics() {
		if x.topics.stateLost {
			x.stateRaw = ""
			x.topics.stateLost = false
		}
		x.saveState()
	}
	if !on {
		select {
		case <-x.topics.stateCh:
			x.log.Warn("a state update was not delivered before the keyboard moved; it is pushed again with the keyboard")
			x.topics.stateLost = true
		default:
		}
	}
	x.fire("keyboard", "", func() []rt.Value { return []rt.Value{rt.BoolValue(on)} })
}

// answerCall runs the extension's call handler for the topic and sends its answer: the first return value as data,
// or nil, code, message as a failure.
func (x *Runtime) answerCall(call api.Call) {
	l := x.topics
	reply := func(r api.Reply) {
		r.ReplyTo = call.ID
		go func() { _ = l.send(context.WithoutCancel(x.ctx), r) }()
	}
	var h *handler
	for _, c := range x.handlers["call"] {
		if c.topic == "" || c.topic == call.Topic {
			h = c
			break
		}
	}
	switch {
	case h == nil:
		reply(api.Reply{Error: api.Errorf(api.CodeFailed, "no handler for topic %q", call.Topic)})
		return
	case !l.keyboard:
		reply(api.Reply{Error: api.Errorf(api.CodeRefused, "this view does not hold the group's keyboard")})
		return
	}
	x.invokeLazy("call "+call.Topic, h.fn, func() []rt.Value {
		v, _ := x.fromJSON(call.Data)
		return []rt.Value{v, rt.StringValue(call.Topic)}
	}, false, func(out []rt.Value, err error) {
		if err != nil {
			reply(api.Reply{Error: api.Errorf(api.CodeFailed, "%v", err)})
			return
		}
		if len(out) > 0 && !out[0].IsNil() {
			data, err := x.toJSON(out[0])
			if err != nil {
				reply(api.Reply{Error: api.Errorf(api.CodeFailed, "the handler's answer: %v", err)})
				return
			}
			reply(api.Reply{Data: data})
			return
		}
		code := api.CodeFailed
		msg := "the handler gave no answer"
		if len(out) > 1 {
			if s, ok := out[1].TryString(); ok && (s == string(api.CodeRefused) || s == string(api.CodeFailed)) {
				code = api.Code(s)
			}
		}
		if len(out) > 2 {
			if s, ok := out[2].TryString(); ok {
				msg = s
			}
		}
		reply(api.Reply{Error: api.Errorf(code, "%s", msg)})
	})
}

func (l *topicLink) send(ctx context.Context, f api.Frame) error {
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	return l.stream.Send(ctx, f)
}

// current returns the topics stream in use.
func (l *topicLink) current() wisp.TopicStream {
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	return l.stream
}

// failCalls ends the calls waiting for a reply, which a stream that ended will never bring.
func (l *topicLink) failCalls() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, ch := range l.calls {
		close(ch)
		delete(l.calls, id)
	}
}

// reopenTopics opens the group's topics stream again after old ended worth reopening, with growing pauses, until it
// opens, ctx ends, or an attempt fails for a reason not worth retrying; it reports whether it opened.
func (x *Runtime) reopenTopics(ctx context.Context, l *topicLink, old wisp.TopicStream, back *reopen.Backoff) bool {
	_ = old.Close(context.WithoutCancel(ctx))
	for {
		if err := back.Wait(ctx); err != nil {
			if ctx.Err() == nil {
				x.logFailure("opening the topics stream again", err)
			}
			return false
		}
		s, err := x.cfg.Service.Topics(ctx, x.cfg.Group, api.TopicOptions{
			Role: api.TopicDisplay, Label: "extension " + x.cfg.Name, Keyboard: x.cfg.Keyboard,
		})
		if err != nil {
			if ctx.Err() == nil && !reopen.Retryable(err) {
				x.logFailure("opening the topics stream again", err)
				return false
			}
			continue
		}
		client := s.Ready().Client
		l.sendMu.Lock()
		l.stream = s
		l.sendMu.Unlock()
		x.post(func() { l.client = client })
		return true
	}
}

// luaPushed is wisp.pushed([topic]): the latest retained push of a topic, or all of them by topic.
func (x *Runtime) luaPushed(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if x.topics == nil {
		if c.NArgs() > 0 && !c.Arg(0).IsNil() {
			return c.PushingNext1(x.r, rt.NilValue), nil
		}
		return c.PushingNext1(x.r, rt.TableValue(x.r.NewTable())), nil
	}
	if c.NArgs() > 0 && !c.Arg(0).IsNil() {
		topic, err := stringArg(c, 0)
		if err != nil {
			return nil, err
		}
		v, err := x.fromJSON(x.topics.pushes[topic])
		if err != nil {
			return nil, err
		}
		return c.PushingNext1(x.r, v), nil
	}
	all := x.r.NewTable()
	for topic, data := range x.topics.pushes {
		v, err := x.fromJSON(data)
		if err != nil {
			return nil, err
		}
		setField(x.r, all, topic, v)
	}
	return c.PushingNext1(x.r, rt.TableValue(all)), nil
}

// topicArgs checks what emit and call share: a topic, JSON data within the limit, the keyboard, and the authorizer.
func (x *Runtime) topicArgs(c *rt.GoCont) (string, jsontext.Value, []rt.Value, error) {
	topic, err := stringArg(c, 0)
	if err != nil {
		return "", nil, nil, err
	}
	if err := api.CheckTopic(topic); err != nil {
		return "", nil, nil, err
	}
	var data jsontext.Value
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		if data, err = x.toJSON(c.Arg(1)); err != nil {
			return "", nil, nil, err
		}
	}
	if int64(len(data)) > api.DefaultLimits().MaxTopicData {
		return "", nil, fail("too_large", "the data is larger than the topic limit"), nil
	}
	switch {
	case x.topics == nil:
		return "", nil, fail("unsupported", "the extension is not connected to a group's topics"), nil
	case !x.topics.keyboard:
		return "", nil, fail("refused", "this view does not hold the group's keyboard"), nil
	}
	if err := x.authorize(x.ctx, api.ActionTopic, api.Target{Group: x.cfg.Group}); err != nil {
		return "", nil, failErr(err), nil
	}
	return topic, data, nil, nil
}

// luaEmit is wisp.emit(topic, data): an event for the group's controllers and observers.
func (x *Runtime) luaEmit(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	topic, data, f, err := x.topicArgs(c)
	if err != nil {
		return nil, err
	}
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	l := x.topics
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		return doneValues(l.send(ctx, api.Emit{Topic: topic, Data: data}))
	})
}

// luaCall is wisp.call(topic, data [, timeout_ms]): it asks the group's controllers and returns the first answer.
func (x *Runtime) luaCall(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	topic, data, f, err := x.topicArgs(c)
	if err != nil {
		return nil, err
	}
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	timeout := defaultCallTimeout
	if c.NArgs() > 2 && !c.Arg(2).IsNil() {
		ms, err := c.IntArg(2)
		if err != nil {
			return nil, err
		}
		if ms < 1 || ms > 600_000 {
			return nil, errors.New("wisp.call: the timeout is 1 to 600000 ms")
		}
		timeout = time.Duration(ms) * time.Millisecond
	}
	l := x.topics
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		r, err := l.call(ctx, api.Call{Topic: topic, Data: data, Timeout: api.Duration(timeout)}, timeout)
		return func() []rt.Value {
			switch {
			case err != nil:
				return failErr(err)
			case r.Error != nil:
				return fail(string(r.Error.Code), r.Error.Message)
			}
			v, err := x.fromJSON(r.Data)
			if err != nil {
				return failErr(err)
			}
			if v.IsNil() {
				v = rt.BoolValue(true)
			}
			return ok1(v)
		}
	})
}

func (l *topicLink) call(ctx context.Context, call api.Call, timeout time.Duration) (api.Reply, error) {
	ch := make(chan api.Reply, 1)
	l.mu.Lock()
	l.next++
	call.ID = l.next
	l.calls[call.ID] = ch
	l.mu.Unlock()
	drop := func() {
		l.mu.Lock()
		delete(l.calls, call.ID)
		l.mu.Unlock()
	}
	if err := l.send(ctx, call); err != nil {
		drop()
		return api.Reply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+time.Second)
	defer cancel()
	select {
	case r, ok := <-ch:
		if !ok {
			return api.Reply{}, api.Errorf(api.CodeNotShown, "the topics stream ended")
		}
		return r, nil
	case <-ctx.Done():
		drop()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return api.Reply{}, api.Errorf(api.CodeTimeout, "no reply within %v", timeout)
		}
		return api.Reply{}, fmt.Errorf("call: %w", ctx.Err())
	}
}
