package holder

import (
	"bytes"
	"context"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// Lock returns the session's lock the holder kept, as of the latest welcome: what a restarted manager re-learns on
// adoption. Nil means the holder keeps no lock (an open session, or one whose lock the manager never handed over).
// A lock that does not decode comes back without tokens and with revision zero, so the session stays locked: only
// a newer copy (the token file's, or another group member's) gives its tokens back.
func (c *Conn) Lock() *access.Lock {
	c.mu.Lock()
	w := c.welcome.Lock
	c.mu.Unlock()
	l, err := lockFromWire(w)
	if err == nil {
		return l
	}
	c.log.Error("the holder's lock does not decode; the session stays locked without tokens", "err", err)
	obj := access.Object{Kind: access.ObjectKind(w.Kind), Name: w.Name}
	if obj.Name == "" || obj.Kind != access.ObjectSession && obj.Kind != access.ObjectGroup {
		obj = access.Session(c.id)
	}
	return &access.Lock{Object: obj, Tokens: []access.Token{}}
}

// Self returns the session's self credential the holder reported in the latest welcome; empty when it has none.
func (c *Conn) Self() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.welcome.Self
}

// KeepLock hands the holder the tokens that decide access to its session (its own lock or its group's); nil means
// the session is open. The holder checks stream tokens against it and returns it to the next manager.
func (c *Conn) KeepLock(ctx context.Context, l *access.Lock) error {
	if err := c.Call(ctx, proto.MethodKeepLock, proto.LockArgs{Lock: lockToWire(l)}, nil); err != nil {
		return err
	}
	c.mu.Lock()
	c.welcome.Lock = lockToWire(l)
	c.mu.Unlock()
	return nil
}

// Revoke ends one client's stream with end reason revoked; an end-on-close attach stream ends without stopping the
// session.
func (c *Conn) Revoke(ctx context.Context, client api.ID) error {
	return c.Call(ctx, proto.MethodRevoke, proto.Client{Client: client}, nil)
}

// SetBoxed tells the holder's session whether a box is shown over it or starting over it. A holder without
// proto.FeatureBoxes is not told; the manager checks the guard for it.
func (c *Conn) SetBoxed(ctx context.Context, boxed bool) error {
	if !proto.Has(c.Info().Features, proto.FeatureBoxes) {
		return nil
	}
	return c.Call(ctx, proto.MethodBoxes, proto.BoxesArgs{Boxed: boxed}, nil)
}

// CompatAttach adapts an attach stream to an older holder, whose strict decoding would refuse members it does not
// know: without proto.FeatureBoxes it leaves require_no_boxes out of the options, and out of every acquire frame sent
// on sc (the manager checks the guard itself before); without proto.FeatureColors it leaves the colors out of both.
// For other holders it returns sc and o unchanged.
func CompatAttach(c *Conn, sc stream.Conn, o api.AttachOptions) (stream.Conn, api.AttachOptions) {
	feats := c.Info().Features
	cc := compatConn{Conn: sc, boxes: proto.Has(feats, proto.FeatureBoxes), colors: proto.Has(feats, proto.FeatureColors)}
	if cc.boxes && cc.colors {
		return sc, o
	}
	if !cc.boxes {
		o.RequireNoBoxes = false
	}
	if !cc.colors {
		o.Colors = nil
	}
	return cc, o
}

// compatConn leaves the members an older holder does not know out of the acquire frames written to it.
type compatConn struct {
	stream.Conn
	boxes, colors bool // the holder knows require_no_boxes, colors
}

func (n compatConn) WriteFrame(ctx context.Context, m stream.Message) error {
	if !m.Binary && (!n.boxes && bytes.Contains(m.Data, []byte("require_no_boxes")) ||
		!n.colors && bytes.Contains(m.Data, []byte(`"colors"`))) {
		if f, err := stream.Decode(m, api.ToServer); err == nil {
			if a, ok := f.(api.Acquire); ok {
				if !n.boxes {
					a.RequireNoBoxes = false
				}
				if !n.colors {
					a.Colors = nil
				}
				if m2, err := stream.Encode(a); err == nil {
					m = m2
				}
			}
		}
	}
	return n.Conn.WriteFrame(ctx, m)
}

// Memory reports the holder's memory: its resident set, the Go runtime's share, and the terminal engine's.
func (c *Conn) Memory(ctx context.Context) (proto.Memory, error) {
	var m proto.Memory
	err := c.Call(ctx, proto.MethodMemory, nil, &m)
	return m, err
}

// Compact returns the terminal engine's memory to the system by rebuilding it from its snapshot; a scrollback above
// zero first lowers the history to that many bytes and keeps it there. It returns the memory afterwards.
func (c *Conn) Compact(ctx context.Context, scrollback int64) (proto.Memory, error) {
	var m proto.Memory
	err := c.Call(ctx, proto.MethodCompact, proto.CompactArgs{Scrollback: scrollback}, &m)
	return m, err
}

// RaiseRecordPolicy hands the holder a manager's recording floor (proto.MethodRecordPolicy) and returns the policy
// the holder keeps. Holders from before this call fail with no_route.
func (c *Conn) RaiseRecordPolicy(ctx context.Context, floor api.RecordPolicy) (api.RecordPolicy, error) {
	var res proto.RecordPolicyArgs
	err := c.Call(ctx, proto.MethodRecordPolicy, proto.RecordPolicyArgs{Floor: floor}, &res)
	return res.Floor, err
}

// Credential describes the principal a stream serves, for the holder's own checks: Role, when set, is the highest
// role the manager granted (empty: no limit); Tokens are the secrets the principal presented, which the holder
// checks against the lock it keeps; System marks the manager's own trusted code, which a lock does not stop.
type Credential struct {
	Role   api.Role
	Tokens []string
	System bool
}

type credentialKey struct{}

// WithCredential returns a context whose streams (Session().Attach, Feed, Lease, and Conn.Stream) carry cred to the
// holder.
func WithCredential(ctx context.Context, cred Credential) context.Context {
	return context.WithValue(ctx, credentialKey{}, cred)
}

func credentialOf(ctx context.Context) Credential {
	cred, _ := ctx.Value(credentialKey{}).(Credential)
	return cred
}
