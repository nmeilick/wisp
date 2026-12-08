package holder

import (
	"context"
	"slices"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// Locks in the holder follow package access: a locked session's streams need one of the lock's tokens, and every
// stream is held to the role its principal has. The holder keeps its session's lock so a restarted manager learns
// it back from the welcome. These checks guard streams against escalation and connections that skip the manager's
// authorization; a process of the same user can still take a holder over (docs/architecture.md section 8).

// LockParam converts a session's lock for Params.Lock: its token hashes, never secrets.
func LockParam(l *access.Lock) *proto.Lock { return lockToWire(l) }

// lockToWire converts a lock for the protocol.
func lockToWire(l *access.Lock) *proto.Lock {
	if l == nil {
		return nil
	}
	w := &proto.Lock{Kind: string(l.Object.Kind), Name: l.Object.Name, Tokens: []proto.LockToken{},
		SuggestMeta: slices.Clone(l.SuggestMeta), Revision: l.Revision}
	for _, t := range l.Tokens {
		w.Tokens = append(w.Tokens, proto.LockToken{Label: t.Label, Role: t.Role, SHA256: t.Hash.String(),
			Created: t.Created, Expires: t.Expires})
	}
	return w
}

// lockFromWire converts a lock from the protocol.
func lockFromWire(w *proto.Lock) (*access.Lock, error) {
	if w == nil {
		return nil, nil
	}
	l := &access.Lock{Object: access.Object{Kind: access.ObjectKind(w.Kind), Name: w.Name},
		SuggestMeta: slices.Clone(w.SuggestMeta), Revision: w.Revision}
	for _, t := range w.Tokens {
		h, err := access.ParseHash(t.SHA256)
		if err != nil {
			return nil, api.Invalid("lock.tokens.sha256", "%v", err)
		}
		if t.Role.Rank() == 0 {
			return nil, api.Invalid("lock.tokens.role", "unknown role %q", t.Role)
		}
		l.Tokens = append(l.Tokens, access.Token{Label: t.Label, Role: t.Role, Hash: h, Created: t.Created,
			Expires: t.Expires})
	}
	return l, nil
}

// lockRole returns the best role the presented secrets hold in l, and false when none is a valid token.
func lockRole(l *access.Lock, secrets []string, now time.Time) (api.Role, bool) {
	var best api.Role
	found := false
	for _, s := range secrets {
		h := access.HashSecret(s)
		for _, t := range l.Tokens {
			if !t.Expires.IsZero() && !now.Before(t.Expires) {
				continue
			}
			if h.Equal(t.Hash) && (!found || t.Role.Includes(best)) {
				best, found = t.Role, true
			}
		}
	}
	return best, found
}

// streamRole decides the role a stream may use, from the principal the manager described and the session's lock.
// An empty role means no limit (trusted or ambient on an open session). A lock without tokens admits only the
// manager's own code, as the manager's token store does.
func (h *Holder) streamRole(so proto.StreamOpen) (api.Role, error) {
	h.mu.Lock()
	l := h.lock
	h.mu.Unlock()
	if so.System || l == nil {
		return so.Role, nil
	}
	got, ok := lockRole(l, so.Tokens, time.Now())
	if !ok {
		return "", api.Errorf(api.CodeUnauthorized, "no valid token for this session")
	}
	if so.Role != "" && !so.Role.Includes(got) {
		got = so.Role
	}
	return got, nil
}

// needRole refuses a stream whose role is below need. An empty role has no limit.
func needRole(have, need api.Role) error {
	if have == "" || have.Includes(need) {
		return nil
	}
	e := api.Errorf(api.CodeForbidden, "this needs role %s", need)
	e.Need = need
	return e
}

// keepLock stores the session's lock.
func (h *Holder) keepLock(w *proto.Lock) error {
	l, err := lockFromWire(w)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.lock = l
	h.mu.Unlock()
	return nil
}

// cappedAttach holds an attach stream that opened below operate to what its role allows: acquiring the writer role,
// typing, resizing, and marks need operate. The role is decided again for each such frame, so a token raised in the
// meantime counts. stream.Serve answers a Send that fails with an api.Error by an error frame and keeps the stream.
type cappedAttach struct {
	wisp.Attachment
	h  *Holder
	so proto.StreamOpen
}

func (c cappedAttach) Send(ctx context.Context, f api.Frame) error {
	switch f.(type) {
	case api.Acquire, api.Input, api.Resize, api.Mark:
		role, err := c.h.currentRole(c.so)
		if err != nil {
			return err
		}
		if err := needRole(role, api.RoleOperate); err != nil {
			return err
		}
	}
	return c.Attachment.Send(ctx, f)
}

// currentRole is a stream's role now. On a locked session the lock decides alone: the manager authorizes every
// frame it relays with the principal's current tokens, so the role it gave at the open may be out of date.
func (h *Holder) currentRole(so proto.StreamOpen) (api.Role, error) {
	h.mu.Lock()
	l := h.lock
	h.mu.Unlock()
	if so.System || l == nil {
		return so.Role, nil
	}
	role, ok := lockRole(l, so.Tokens, time.Now())
	if !ok {
		return "", api.Errorf(api.CodeUnauthorized, "no valid token for this session")
	}
	return role, nil
}

// capAttach wraps an attach stream whose role at the open cannot write.
func (h *Holder) capAttach(a wisp.Attachment, role api.Role, so proto.StreamOpen) wisp.Attachment {
	if needRole(role, api.RoleOperate) == nil {
		return a
	}
	return cappedAttach{Attachment: a, h: h, so: so}
}
