package lua

import (
	"context"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp/api"
)

// luaSuggest is wisp.suggest([member], suggestion): it proposes input for a member ({text = ..., note = ..., by =
// ...}), or withdraws the open proposal when suggestion is nil. A proposal never types; a person accepts it.
func (x *Runtime) luaSuggest(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := x.memberArg(c, 0)
	if err != nil {
		return nil, err
	}
	var sg api.Suggestion
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		if err := x.decodeArg(c.Arg(1), &sg); err != nil {
			return nil, err
		}
		if sg == (api.Suggestion{}) {
			return c.PushingNext(x.r, fail("bad_request", "a suggestion needs text")...), nil
		}
	}
	p := api.SessionPatch{Suggestion: api.Some(sg)}
	if err := p.Validate(api.DefaultLimits()); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	s, _, f := x.act(x.ctx, name, api.ActionSuggest, false)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		_, err := s.Patch(ctx, p)
		return doneValues(err)
	})
}

// luaPause is wisp.pause([member], paused): it pauses (true) or resumes (false) the member's assistants.
func (x *Runtime) luaPause(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := x.memberArg(c, 0)
	if err != nil {
		return nil, err
	}
	on := c.NArgs() > 1 && rt.Truth(c.Arg(1))
	s, _, f := x.act(x.ctx, name, api.ActionAck, true)
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		_, err := s.Patch(ctx, api.SessionPatch{Paused: api.Some(on)})
		return doneValues(err)
	})
}
