package holder

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"runtime/debug"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// serveCall runs one call and sends its reply. It is canceled by a cancel frame or the end of the connection.
func (cc *ctlConn) serveCall(c proto.Call) {
	ctx, cancel := context.WithCancel(cc.ctx)
	cc.callMu.Lock()
	if cc.stale.Load() {
		cc.callMu.Unlock()
		cancel()
		return
	}
	cc.calls[c.ID] = cancel
	cc.callMu.Unlock()
	defer func() {
		cc.callMu.Lock()
		delete(cc.calls, c.ID)
		cc.callMu.Unlock()
		cancel()
	}()
	res, err := cc.dispatch(ctx, c)
	r := proto.Reply{ID: c.ID}
	if err != nil {
		if ctx.Err() != nil && cc.ctx.Err() != nil {
			return // the connection is gone; nobody reads the reply
		}
		r.Error = api.AsError(err)
	} else if res != nil {
		data, err := api.Encode(res)
		if err != nil {
			r.Error = api.Errorf(api.CodeInternal, "encoding the result: %v", err)
		} else {
			r.Result = jsontext.Value(data)
		}
	}
	if err := cc.send(r); err != nil {
		cc.h.log.Debug("sending a reply failed", "method", c.Method, "err", err)
	}
}

// dispatch maps a call to the host's method. A panic in the host fails the call, not the holder.
func (cc *ctlConn) dispatch(ctx context.Context, c proto.Call) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			cc.h.log.Error("a call panicked", "method", c.Method, "panic", r, "stack", string(debug.Stack()))
			res, err = nil, api.Errorf(api.CodeInternal, "%s failed: %v", c.Method, r)
		}
	}()
	h := cc.h
	h.mu.Lock()
	s, frozen := h.host, h.frozen
	h.mu.Unlock()
	if s == nil {
		return nil, api.Errorf(api.CodeUnavailable, "the session is being restored")
	}
	if frozen {
		switch {
		case c.Method == proto.MethodKeepLock:
			// The lock is the holder's, not the session's; the handoff carries it to the new image.
		case c.Method == proto.MethodRevoke:
			// Every stream ends at the exec; one that fails revokes once the session thaws.
			return call(c.Args, func(a proto.Client) (any, error) { return nil, h.revokeLater(ctx, a.Client) })
		case !readOnly(c.Method):
			return nil, api.Errorf(api.CodeUnavailable, "the holder is upgrading; retry shortly")
		}
	}
	switch c.Method {
	case proto.MethodStatus:
		return s.Status(ctx)
	case proto.MethodPatch:
		return call(c.Args, func(a api.SessionPatch) (any, error) { return s.Patch(ctx, a) })
	case proto.MethodScreen:
		return call(c.Args, func(a api.ViewSpec) (any, error) { return s.Screen(ctx, a) })
	case proto.MethodWait:
		return call(c.Args, func(a api.Until) (any, error) { return s.Wait(ctx, a) })
	case proto.MethodInput:
		return call(c.Args, func(a api.Batch) (any, error) { return s.Input(ctx, a) })
	case proto.MethodResize:
		return call(c.Args, func(a proto.Size) (any, error) { return nil, s.Resize(ctx, a.Cols, a.Rows) })
	case proto.MethodStop:
		return call(c.Args, func(a proto.StopArgs) (any, error) {
			type stopWith interface {
				StopWith(context.Context, api.StopOptions, api.EndedBy) error
			}
			if sw, ok := s.(stopWith); ok && a.EndedBy != "" {
				return nil, sw.StopWith(ctx, a.StopOptions, a.EndedBy)
			}
			return nil, s.Stop(ctx, a.StopOptions)
		})
	case proto.MethodRespawn:
		return call(c.Args, func(a api.RespawnOptions) (any, error) { return s.Respawn(ctx, a) })
	case proto.MethodRemove:
		return call(c.Args, func(a api.RemoveOptions) (any, error) { return nil, s.Remove(ctx, a) })
	case proto.MethodAck:
		return call(c.Args, func(a api.Ack) (any, error) { return s.Ack(ctx, a) })
	case proto.MethodCommands:
		return call(c.Args, func(a api.CommandsQuery) (any, error) { return s.Commands(ctx, a) })
	case proto.MethodAlerts:
		return s.Alerts(ctx)
	case proto.MethodPutAlert:
		return call(c.Args, func(a api.Alert) (any, error) { return nil, s.PutAlert(ctx, a) })
	case proto.MethodDeleteAlert:
		return call(c.Args, func(a proto.Name) (any, error) { return nil, s.DeleteAlert(ctx, a.Name) })
	case proto.MethodRecording:
		return s.Recording(ctx)
	case proto.MethodStartRecording:
		return call(c.Args, func(a api.RecordingSpec) (any, error) { return s.StartRecording(ctx, a) })
	case proto.MethodMarkRecording:
		return call(c.Args, func(a api.MarkRequest) (any, error) { return nil, s.MarkRecording(ctx, a) })
	case proto.MethodRotateRecording:
		return s.RotateRecording(ctx)
	case proto.MethodStopRecording:
		return s.StopRecording(ctx)
	case proto.MethodClients:
		return s.Clients(ctx)
	case proto.MethodDetach:
		return call(c.Args, func(a proto.Client) (any, error) { return nil, s.Detach(ctx, a.Client) })
	case proto.MethodKeepLock:
		return call(c.Args, func(a proto.LockArgs) (any, error) { return nil, h.keepLock(a.Lock) })
	case proto.MethodRevoke:
		return call(c.Args, func(a proto.Client) (any, error) { return nil, revoke(ctx, s, a.Client) })
	case proto.MethodBoxes:
		return call(c.Args, func(a proto.BoxesArgs) (any, error) {
			type boxer interface {
				SetBoxed(context.Context, bool) error
			}
			if b, ok := s.(boxer); ok {
				return nil, b.SetBoxed(ctx, a.Boxed)
			}
			return nil, api.Errorf(api.CodeUnsupported, "the session does not know boxes")
		})
	case proto.MethodMemory:
		return h.memory(ctx)
	case proto.MethodCompact:
		return call(c.Args, func(a proto.CompactArgs) (any, error) {
			type compacter interface {
				Compact(context.Context, int64) error
			}
			if cp, ok := s.(compacter); ok {
				if err := cp.Compact(ctx, a.Scrollback); err != nil {
					return nil, err
				}
			}
			debug.FreeOSMemory()
			return h.memory(ctx)
		})
	case proto.MethodRecordPolicy:
		return call(c.Args, func(a proto.RecordPolicyArgs) (any, error) { return h.raiseRecordPolicy(ctx, s, a.Floor) })
	case proto.MethodUpgrade:
		return call(c.Args, func(a proto.UpgradeArgs) (any, error) { return nil, h.upgrade(ctx, cc, a.Path) })
	}
	return nil, api.Errorf(api.CodeNoRoute, "unknown call %q", c.Method)
}

// readOnly reports calls that do not change the session, which a frozen holder still serves.
func readOnly(method string) bool {
	switch method {
	case proto.MethodStatus, proto.MethodScreen, proto.MethodWait, proto.MethodCommands, proto.MethodAlerts,
		proto.MethodRecording, proto.MethodClients, proto.MethodMemory:
		return true
	}
	return false
}

// call decodes a call's arguments strictly and runs fn with them.
func call[T any](args jsontext.Value, fn func(T) (any, error)) (any, error) {
	var a T
	if len(args) > 0 {
		if err := api.Decode(args, &a); err != nil {
			return nil, err
		}
	}
	res, err := fn(a)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// errUnsupported is the answer to requests a platform or host cannot serve.
func errUnsupported(format string, args ...any) error {
	return api.Errorf(api.CodeUnsupported, "%s", fmt.Sprintf(format, args...))
}

// revoke ends a client's stream with reason revoked, or detaches it from a host that cannot revoke.
func revoke(ctx context.Context, s Host, client api.ID) error {
	type revoker interface {
		Revoke(context.Context, api.ID) error
	}
	if r, ok := s.(revoker); ok {
		return r.Revoke(ctx, client)
	}
	return s.Detach(ctx, client)
}

// revokeLater records a revocation that arrived while the session was frozen; revokePending applies it when the
// session thaws. The exec ends every stream anyway.
func (h *Holder) revokeLater(ctx context.Context, client api.ID) error {
	h.mu.Lock()
	if !h.frozen {
		// Thawed since the call looked.
		s := h.host
		h.mu.Unlock()
		return revoke(ctx, s, client)
	}
	h.revokes = append(h.revokes, client)
	h.mu.Unlock()
	return nil
}

// raiseRecordPolicy holds the session's recording policy to an adopting manager's (api.RecordPolicy.Raise: the
// stronger floor, only the secrets modes both ceilings allow, the manager's rules where they conflict) and keeps
// the result in the holder's settings, so it survives self-upgrades. It never weakens the manager's policy.
func (h *Holder) raiseRecordPolicy(ctx context.Context, s Host, floor api.RecordPolicy) (proto.RecordPolicyArgs, error) {
	if err := floor.Validate(); err != nil {
		return proto.RecordPolicyArgs{}, err
	}
	type policySetter interface {
		SetRecordPolicy(context.Context, api.RecordPolicy) error
	}
	ps, ok := s.(policySetter)
	if !ok {
		return proto.RecordPolicyArgs{}, errUnsupported("this session cannot change its recording policy")
	}
	h.mu.Lock()
	cur, busy := h.cfg.Params.Settings.Record.policy(), h.upgrading || h.frozen
	h.mu.Unlock()
	if busy {
		// The settings go into the upgrade state; the manager asks again once the upgrade is over.
		return proto.RecordPolicyArgs{}, api.Errorf(api.CodeBusy, "the session is being upgraded")
	}
	p := cur.Raise(floor)
	if p.Equal(cur) {
		return proto.RecordPolicyArgs{Floor: p}, nil
	}
	if err := ps.SetRecordPolicy(ctx, p); err != nil {
		return proto.RecordPolicyArgs{}, err
	}
	h.mu.Lock()
	h.cfg.Params.Settings.Record.Policy, h.cfg.Params.Settings.Record.SealKey = p, ""
	h.mu.Unlock()
	h.log.Info("raised the recording policy for the adopting manager", "secrets", p.Secrets, "input", p.Input,
		"seal_key", p.SealKey != "")
	return proto.RecordPolicyArgs{Floor: p}, nil
}
