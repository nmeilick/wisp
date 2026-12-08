package service

import (
	"context"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
)

// pausedSet holds the sessions whose assistants a person paused, with their groups. It has its own lock, so
// authorizing never needs Service.mu.
type pausedSet struct {
	mu  sync.Mutex
	ids map[api.ID]string // paused session: its group
}

// set records whether the session's assistants are paused and reports whether they just became paused.
func (p *pausedSet) set(id api.ID, group string, on bool) (started bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, was := p.ids[id]
	if !on {
		delete(p.ids, id)
		return false
	}
	if p.ids == nil {
		p.ids = map[api.ID]string{}
	}
	p.ids[id] = group
	return !was
}

func (p *pausedSet) has(id api.ID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.ids[id]
	return ok
}

// group reports whether a session of the group is paused.
func (p *pausedSet) group(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.ids {
		if g == name {
			return true
		}
	}
	return false
}

// notePaused follows a session's pause from its status; when it starts, streams that assistants opened end. It may
// run under Service.mu.
func (s *Service) notePaused(e *entry, in api.SessionInfo) {
	if in.Attention == nil {
		return
	}
	if s.paused.set(e.id, e.group, in.Attention.Assistant.Paused) {
		go s.recheckStreams()
	}
}

// checkPaused refuses assistants everything on a session whose assistants a person paused, and on the topics and
// object of its group, which carry what its displays show. An assistant is a principal whose input would not count
// as a person's: one holding a watch or suggest token, or a token marked as an assistant's. The actions that need
// operate or more are left to the authorizer, and those a marked token holds are refused there or by the pause of its
// input.
func (v *view) checkPaused(ctx context.Context, a api.Action, t api.Target) error {
	switch {
	case t.Session != "" && v.s.paused.has(t.Session):
	case t.Session == "" && t.Group != "" && v.s.paused.group(t.Group):
	default:
		return nil
	}
	if need, ok := a.Role(); !ok || need.Includes(api.RoleOperate) {
		return nil
	}
	if !v.assistant(ctx, t) {
		return nil
	}
	if t.Session == "" {
		return api.Errorf(api.CodePaused, "a person paused the assistants of a session in group %q", t.Group)
	}
	return api.Errorf(api.CodePaused, "a person paused this session's assistants")
}

// assistant reports whether the principal's input would not count as a person's.
func (v *view) assistant(ctx context.Context, t api.Target) bool {
	return v.p.Kind != api.PrincipalSystem && v.s.auth.Authorize(ctx, v.p, api.ActionPersonInput, t) != nil
}

// unpaused drops, for assistants, the records of commands that ended while the assistants were paused.
func (h *handle) unpaused(ctx context.Context, e *entry, cmds []api.Command) []api.Command {
	hidden := false
	for _, c := range cmds {
		hidden = hidden || c.Paused
	}
	if !hidden || !h.v.assistant(ctx, api.Target{Session: e.id, Group: e.group}) {
		return cmds
	}
	out := cmds[:0]
	for _, c := range cmds {
		if !c.Paused {
			out = append(out, c)
		}
	}
	return out
}

// boxWaits is the assistant input that waits for the boxes over a session to go. It is guarded by boxes.mu.
type boxWaits struct {
	wake    chan struct{}  // closed when a box goes or a reservation is given back; nil while nobody waits
	waiting map[api.ID]int // session underneath: assistant batches waiting
}

func (w *boxWaits) wakeLocked() {
	if w.wake != nil {
		close(w.wake)
		w.wake = nil
	}
}

// overlayWaits adds the assistant input waiting for boxes to the attention section.
func (b *boxes) overlayWaits(id api.ID, in *api.SessionInfo) {
	b.mu.Lock()
	n := b.assist.waiting[id]
	b.mu.Unlock()
	if n > 0 && in.Attention != nil {
		at := *in.Attention
		at.Assistant.Waiting += n
		at.Assistant.Yield = api.AssistWaitBox
		in.Attention = &at
	}
}

// awaitNoBoxes holds assistant input while a box is shown over the session or starting over it, at most the
// session's assistant policy's wait, and fails with guard "assistant" after that.
func (b *boxSession) awaitNoBoxes(ctx context.Context) error {
	bx := &b.s.boxes
	if !bx.busy(b.id) {
		return nil
	}
	in, err := b.BackendSession.Status(ctx)
	if err != nil {
		return err
	}
	var wait time.Duration
	if in.Policy != nil {
		wait = in.Policy.Assistant.Wait.Std()
	}
	deadline := b.s.clock.Now().Add(wait)
	counted := false
	defer func() {
		if counted {
			bx.mu.Lock()
			if bx.assist.waiting[b.id]--; bx.assist.waiting[b.id] <= 0 {
				delete(bx.assist.waiting, b.id)
			}
			bx.mu.Unlock()
			b.s.hub.co.Mark(b.id, api.SectionAttention)
		}
	}()
	for {
		bx.mu.Lock()
		bx.init()
		if len(bx.over[b.id]) == 0 && bx.starting[b.id] == 0 {
			bx.mu.Unlock()
			return nil
		}
		left := deadline.Sub(b.s.clock.Now())
		if left <= 0 {
			bx.mu.Unlock()
			e := api.Errorf(api.CodeGuard, "assistant input waits for people: a box is shown over session %s", b.id)
			e.Guard = "assistant"
			return e
		}
		started := !counted
		if started {
			if bx.assist.waiting == nil {
				bx.assist.waiting = map[api.ID]int{}
			}
			bx.assist.waiting[b.id]++
			counted = true
		}
		if bx.assist.wake == nil {
			bx.assist.wake = make(chan struct{})
		}
		wake := bx.assist.wake
		bx.mu.Unlock()
		if started {
			b.s.hub.co.Mark(b.id, api.SectionAttention)
		}
		ch := make(chan struct{})
		t := b.s.clock.AfterFunc(left, func() { close(ch) })
		select {
		case <-wake:
		case <-ch:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		t.Stop()
	}
}
