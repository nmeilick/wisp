package holder

import (
	"context"
	"fmt"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// streamConn is a connection carrying one public stream of the session.
type streamConn struct {
	c     stream.Conn
	epoch uint64
}

// openStream serves an attach, feed, or lease stream on c. The stream's frames are the public ones, so the manager
// relays them to its client without decoding.
func (h *Holder) openStream(c stream.Conn, so proto.StreamOpen) {
	if so.Proto < proto.MinVersion || so.Proto > proto.Version {
		h.reject(c, proto.RejectProtocol, fmt.Sprintf("protocol %d is not in [%d, %d]", so.Proto, proto.MinVersion,
			proto.Version))
		return
	}
	h.mu.Lock()
	switch {
	case so.Epoch < h.epoch:
		h.mu.Unlock()
		h.reject(c, proto.RejectStale, fmt.Sprintf("epoch %d is older than %d", so.Epoch, h.epoch))
		return
	case so.Epoch > h.epoch:
		h.mu.Unlock()
		h.reject(c, proto.RejectStale, fmt.Sprintf("epoch %d has not said hello", so.Epoch))
		return
	case h.host == nil || h.upgrading:
		h.mu.Unlock()
		h.reject(c, proto.RejectBusy, "the session is being upgraded")
		return
	}
	sc := &streamConn{c: c, epoch: so.Epoch}
	h.streams[sc] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.streams, sc)
		h.mu.Unlock()
		c.Close()
	}()
	if err := h.send(c, proto.StreamOpen{Proto: so.Proto, Epoch: so.Epoch}); err != nil {
		return
	}

	limits := h.cfg.Settings.Limits
	if limits == (api.Limits{}) {
		limits = api.DefaultLimits()
	}
	ctx, cancel := context.WithTimeout(h.ctx, firstFrameTimeout)
	open, err := stream.ReadOpen(ctx, c, limits)
	cancel()
	if err != nil {
		stream.Refuse(h.ctx, c, err)
		return
	}
	if open.Session != "" && open.Session != string(h.cfg.ID) {
		stream.Refuse(h.ctx, c, api.Errorf(api.CodeNoSession, "this holder runs session %s", h.cfg.ID))
		return
	}
	role, err := h.streamRole(so)
	if err != nil {
		stream.Refuse(h.ctx, c, err)
		return
	}
	var b stream.Backend
	switch open.Stream {
	case api.StreamAttach:
		var o api.AttachOptions
		if open.Attach != nil {
			o = *open.Attach
		}
		need := api.RoleWatch
		if o.Role == api.RoleWriter || o.EndOnClose {
			// An end-on-close attach can stop the session, which needs operate as a stop does.
			need = api.RoleOperate
		}
		if err = needRole(role, need); err == nil {
			var a wisp.Attachment
			if a, err = h.host.Attach(h.ctx, o); err == nil {
				b = h.capAttach(a, role, so)
			}
		}
	case api.StreamFeed:
		var o api.FeedOptions
		if open.Feed != nil {
			o = *open.Feed
		}
		if err = needRole(role, api.RoleOperate); err == nil {
			b, err = h.host.Feed(h.ctx, o)
		}
	case api.StreamLease:
		var o api.LeaseOptions
		if open.Lease != nil {
			o = *open.Lease
		}
		if err = needRole(role, api.RoleOperate); err == nil {
			b, err = h.host.Lease(h.ctx, o)
		}
	default:
		err = api.Errorf(api.CodeNoRoute, "a holder serves no %s streams", open.Stream)
	}
	if err != nil {
		stream.Refuse(h.ctx, c, err)
		return
	}
	if err := stream.Serve(h.ctx, c, open.Stream, b, stream.ServeOptions{Limits: limits, Logger: h.log}); err != nil {
		h.log.Debug("stream ended", "stream", open.Stream, "err", err)
	}
}
