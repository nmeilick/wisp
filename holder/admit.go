package holder

import (
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// admitTimeout bounds the wait for a manager's admission answer; a manager that does not answer in time lets the
// stream open, so a slow manager never locks clients out.
const admitTimeout = 5 * time.Second

// admission is a stream the manager admitted (or that opened while no manager could be asked).
type admission struct {
	kind   api.StreamKind
	role   api.AttachRole
	asking bool // the manager is being asked: it learns about the stream from that, not from reportAdmissions
}

// admit asks the manager whether a stream may open. It is the session's Admit hook. Without a manager that
// decides admissions, every stream opens; the next manager learns about it when it connects.
func (h *Holder) admit(kind api.StreamKind, role api.AttachRole) (func(), error) {
	h.mu.Lock()
	h.admitSeq++
	id := h.admitSeq
	cc := h.ctl
	// Deciding to ask under h.mu keeps the stream out of a reportAdmissions that runs meanwhile, so the manager
	// never hears of it both as new and as open.
	ask := cc != nil && cc.admitting() && cc.welcomed.Load()
	h.admits[id] = admission{kind: kind, role: role, asking: ask}
	h.mu.Unlock()
	release := func() {
		h.mu.Lock()
		delete(h.admits, id)
		cc := h.ctl
		h.mu.Unlock()
		if cc != nil && cc.admitting() {
			cc.send(proto.Release{ID: id})
		}
	}
	if !ask {
		// A manager that is still being welcomed learns about it from reportAdmissions.
		return release, nil
	}
	// However the question ends, a manager that connects later must hear of the open stream; one that connected
	// while it was asked has skipped it in reportAdmissions and is told now.
	defer func() {
		h.mu.Lock()
		a, open := h.admits[id]
		if open {
			a.asking = false
			h.admits[id] = a
		}
		cur := h.ctl
		h.mu.Unlock()
		if open && cur != nil && cur != cc && cur.admitting() && cur.welcomed.Load() {
			_ = cur.send(proto.Admit{ID: id, Kind: kind, Role: role, Existing: true})
		}
	}()
	ch := make(chan proto.Admitted, 1)
	cc.admitMu.Lock()
	cc.admitWait[id] = ch
	cc.admitMu.Unlock()
	defer func() {
		cc.admitMu.Lock()
		delete(cc.admitWait, id)
		cc.admitMu.Unlock()
	}()
	if err := cc.send(proto.Admit{ID: id, Kind: kind, Role: role}); err != nil {
		return release, nil
	}
	t := time.NewTimer(admitTimeout)
	defer t.Stop()
	select {
	case a := <-ch:
		if a.Error != nil {
			h.mu.Lock()
			delete(h.admits, id)
			h.mu.Unlock()
			return nil, a.Error
		}
	case <-t.C:
		h.log.Warn("the manager did not answer an admission in time; admitting", "stream", kind)
	case <-cc.ctx.Done():
	}
	return release, nil
}

// admitting reports whether the manager on cc decides admissions.
func (cc *ctlConn) admitting() bool { return proto.Has(cc.features, proto.FeatureAdmit) }

// admitted delivers a manager's admission answer.
func (cc *ctlConn) admitted(a proto.Admitted) {
	cc.admitMu.Lock()
	ch := cc.admitWait[a.ID]
	cc.admitMu.Unlock()
	if ch != nil {
		select {
		case ch <- a:
		default:
		}
	}
}

// reportAdmissions tells a new manager about the streams that are open, so its counts include them.
func (h *Holder) reportAdmissions(cc *ctlConn) {
	if !cc.admitting() {
		return
	}
	h.mu.Lock()
	var list []proto.Admit
	for id, a := range h.admits {
		if !a.asking {
			list = append(list, proto.Admit{ID: id, Kind: a.kind, Role: a.role, Existing: true})
		}
	}
	h.mu.Unlock()
	for _, a := range list {
		if cc.send(a) != nil {
			return
		}
	}
}
