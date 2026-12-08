package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi/wire"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/stream/ws"
)

// streamRoutes registers the WebSocket streams of docs/api.md section 7.
func (h *Handler) streamRoutes() {
	for _, prefix := range sessionPrefixes {
		h.mux.HandleFunc("GET "+prefix+"/attach", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
			var o api.AttachOptions
			err := wire.DecodeQuery(q, &o)
			return api.Open{Stream: api.StreamAttach, Session: sessionRef(r), Attach: &o}, err
		}))
		h.mux.HandleFunc("GET "+prefix+"/recording/live", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
			var o api.AttachOptions
			if err := wire.DecodeQuery(q, &o); err != nil {
				return api.Open{}, err
			}
			if !q.Has("role") {
				o.Role = api.RolePreview
			}
			if !q.Has("timestamps") {
				o.Timestamps = true
			}
			if !q.Has("on_slow") {
				o.OnSlow = api.OnSlowRetain
			}
			return api.Open{Stream: api.StreamAttach, Session: sessionRef(r), Attach: &o}, nil
		}))
		h.mux.HandleFunc("GET "+prefix+"/feed", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
			var o api.FeedOptions
			err := wire.DecodeQuery(q, &o, wire.FramesParam)
			return api.Open{Stream: api.StreamFeed, Session: sessionRef(r), Feed: &o}, err
		}))
		h.mux.HandleFunc("GET "+prefix+"/lease", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
			var o api.LeaseOptions
			err := wire.DecodeQuery(q, &o, wire.FramesParam)
			return api.Open{Stream: api.StreamLease, Session: sessionRef(r), Lease: &o}, err
		}))
	}
	h.mux.HandleFunc("GET /v1/events", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
		var f api.EventFilter
		err := wire.DecodeQuery(q, &f, wire.FramesParam)
		return api.Open{Stream: api.StreamEvents, Events: &f}, err
	}))
	h.mux.HandleFunc("GET /v1/groups/{g}/topics", h.wsStream(func(r *http.Request, q url.Values) (api.Open, error) {
		var o api.TopicOptions
		err := wire.DecodeQuery(q, &o, wire.FramesParam)
		return api.Open{Stream: api.StreamTopics, Group: r.PathValue("g"), Topics: &o}, err
	}))
}

// wsStream returns the handler of one WebSocket stream: it checks the request, opens the backend while a refusal
// can still be a plain HTTP error, upgrades, and serves the stream until its end frame.
func (h *Handler) wsStream(parse func(r *http.Request, q url.Values) (api.Open, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			h.fail(w, r, api.Invalid("Upgrade", "streams need a WebSocket upgrade"))
			return
		}
		if !ws.Offered(r) {
			h.fail(w, r, api.Invalid("Sec-WebSocket-Protocol", "streams need the WebSocket subprotocol %s", ws.Subprotocol))
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			h.fail(w, r, api.Invalid("", "malformed query: %v", err))
			return
		}
		open, err := parse(r, q)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		open.Frames = q[wire.FramesParam]
		c, release, err := h.begin(w, r, false, &h.streams)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer release()
		untrack, err := h.track()
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer untrack()
		b, ready, err := h.openStream(stream.WithRelay(r.Context()), c.svc, open)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		// The Origin header was checked in ServeHTTP, against the same rules the WebSocket library would apply.
		conn, err := ws.Accept(w, r, ws.AcceptOptions{MaxFrameBytes: h.limits.MaxFrameBytes, InsecureSkipVerify: true})
		if err != nil {
			h.log.Warn("stream upgrade failed", "path", r.URL.Path, "err", err)
			closeBackend(b)
			return
		}
		h.serve(conn, open.Stream, b, ready)
	}
}

// ServePipe serves one stream on a host's own byte pipe (an SSH channel, a gateway connection) for principal p: it
// reads the open frame, opens the stream through the scoped service, and serves it until its end frame. A stream
// that cannot open is answered with end{reason:"error"}. ServePipe closes c; canceling ctx ends the stream with
// end{shutdown}, as Shutdown does.
func (h *Handler) ServePipe(ctx context.Context, c stream.Conn, p api.Principal) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(h.ctx, cancel)
	defer stop()
	open, err := stream.ReadOpen(ctx, c, h.limits)
	if err != nil {
		return stream.Refuse(ctx, c, err)
	}
	svc := h.scope(p)
	if svc == nil {
		return stream.Refuse(ctx, c, api.Errorf(api.CodeInternal, "the server cannot authorize this stream"))
	}
	release, err := h.streams.acquire(limitKey(p, p.ID))
	if err != nil {
		return stream.Refuse(ctx, c, err)
	}
	defer release()
	untrack, err := h.track()
	if err != nil {
		return stream.Refuse(ctx, c, err)
	}
	defer untrack()
	b, ready, err := h.openStream(stream.WithRelay(ctx), svc, open)
	if err != nil {
		return stream.Refuse(ctx, c, err)
	}
	return h.serveOrRelay(ctx, c, open.Stream, b, ready)
}

func (h *Handler) serve(conn stream.Conn, kind api.StreamKind, b stream.Backend, ready api.Ready) {
	if err := h.serveOrRelay(h.ctx, conn, kind, b, ready); err != nil && h.ctx.Err() == nil {
		h.log.Debug("stream ended with an error", "stream", kind, "err", err)
	}
}

// serveOrRelay serves a stream, or relays it undecoded when the backend is itself a relay of another server's
// stream (stream.Upstreamer): the ready frame goes out as the backend has it, then every frame from upstream reaches
// the client unchanged.
func (h *Handler) serveOrRelay(ctx context.Context, conn stream.Conn, kind api.StreamKind, b stream.Backend,
	ready api.Ready) error {
	u, ok := b.(stream.Upstreamer)
	if !ok {
		return stream.Serve(ctx, conn, kind, b, h.serveOptions(ready))
	}
	up, check, ok := u.Upstream()
	if !ok {
		return stream.Serve(ctx, conn, kind, b, h.serveOptions(ready))
	}
	defer closeBackend(b)
	if r, ok := b.(interface{ Ready() api.Ready }); ok {
		ready = r.Ready()
	}
	wto := h.o.StreamWriteTimeout
	if wto <= 0 {
		wto = time.Minute
	}
	sctx, cancel := context.WithTimeout(ctx, wto)
	err := stream.Send(sctx, conn, ready)
	cancel()
	if err != nil {
		_ = up.Close()
		_ = conn.Close()
		return err
	}
	o := stream.RelayOptions{Kind: kind, Limits: h.limits, Check: check, WriteTimeout: h.o.StreamWriteTimeout,
		Logger: h.log}
	if st, ok := b.(stream.RelayStopper); ok {
		o.Stop = st.RelayStop
	}
	if ob, ok := b.(stream.RelayObserver); ok {
		o.Observe = ob.RelayObserve
	}
	return stream.Relay(ctx, conn, up, o)
}

func (h *Handler) serveOptions(ready api.Ready) stream.ServeOptions {
	return stream.ServeOptions{Limits: h.limits, Ready: ready, WriteTimeout: h.o.StreamWriteTimeout, Logger: h.log}
}

// openStream opens the backend of a stream through the scoped service. The ready frame it returns is for backends
// without their own (events streams). Attach streams receive open.Frames as AttachOptions.Frames when those are
// empty; no other stream has optional frames yet.
func (h *Handler) openStream(ctx context.Context, svc wisp.Service, open api.Open) (stream.Backend, api.Ready, error) {
	switch open.Stream {
	case api.StreamAttach, api.StreamFeed, api.StreamLease:
		id, err := svc.Resolve(ctx, open.Session)
		if err != nil {
			return nil, api.Ready{}, err
		}
		s := svc.Session(id)
		switch {
		case open.Attach != nil:
			o := *open.Attach
			if len(o.Frames) == 0 {
				o.Frames = open.Frames
			}
			b, err := s.Attach(ctx, o)
			return b, api.Ready{}, err
		case open.Feed != nil:
			b, err := s.Feed(ctx, *open.Feed)
			return b, api.Ready{}, err
		case open.Lease != nil:
			b, err := s.Lease(ctx, *open.Lease)
			return b, api.Ready{}, err
		}
	case api.StreamEvents:
		if open.Events != nil {
			id, err := api.NewID(api.KindClient, nil)
			if err != nil {
				return nil, api.Ready{}, err
			}
			b, err := svc.Events(ctx, *open.Events)
			return b, api.Ready{Client: id}, err
		}
	case api.StreamTopics:
		if open.Topics != nil {
			b, err := svc.Topics(ctx, open.Group, *open.Topics)
			return b, api.Ready{}, err
		}
	}
	return nil, api.Ready{}, api.Invalid("stream", "no options for a %s stream", open.Stream)
}

// closeBackend ends a stream whose client never got it.
func closeBackend(b stream.Backend) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.Close(ctx)
}
