package holder

import (
	"context"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// Session returns the held session as a wisp.Session: calls travel on the control connection, and Attach, Feed, and
// Lease open a stream connection each. A manager wraps it with its registry, authorization, and events.
func (c *Conn) Session() wisp.Session { return &remote{c: c} }

type remote struct{ c *Conn }

var _ wisp.Session = (*remote)(nil)

func (r *remote) ID() api.ID { return r.c.id }

func callAs[T any](ctx context.Context, c *Conn, method string, args any) (T, error) {
	var res T
	err := c.Call(ctx, method, args, &res)
	return res, err
}

func (r *remote) Status(ctx context.Context) (api.SessionInfo, error) {
	return callAs[api.SessionInfo](ctx, r.c, proto.MethodStatus, nil)
}

func (r *remote) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	return callAs[api.SessionInfo](ctx, r.c, proto.MethodPatch, p)
}

func (r *remote) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	return callAs[api.Screen](ctx, r.c, proto.MethodScreen, v)
}

func (r *remote) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	return callAs[api.WaitResult](ctx, r.c, proto.MethodWait, u)
}

func (r *remote) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	if !proto.Has(r.c.Info().Features, proto.FeatureInputLabel) {
		b.Label = ""
	}
	return callAs[api.InputResult](ctx, r.c, proto.MethodInput, b)
}

func (r *remote) Resize(ctx context.Context, cols, rows int) error {
	return r.c.Call(ctx, proto.MethodResize, proto.Size{Cols: cols, Rows: rows}, nil)
}

func (r *remote) Stop(ctx context.Context, o api.StopOptions) error {
	return r.c.Call(ctx, proto.MethodStop, proto.StopArgs{StopOptions: o}, nil)
}

// StopWith is Stop with the end cause the exit reports (replace, shutdown).
func (r *remote) StopWith(ctx context.Context, o api.StopOptions, reason api.EndedBy) error {
	return r.c.Call(ctx, proto.MethodStop, proto.StopArgs{StopOptions: o, EndedBy: reason}, nil)
}

func (r *remote) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	return callAs[api.SessionInfo](ctx, r.c, proto.MethodRespawn, o)
}

func (r *remote) Remove(ctx context.Context, o api.RemoveOptions) error {
	return r.c.Call(ctx, proto.MethodRemove, o, nil)
}

func (r *remote) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	return callAs[api.SessionInfo](ctx, r.c, proto.MethodAck, a)
}

func (r *remote) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	return callAs[[]api.Command](ctx, r.c, proto.MethodCommands, q)
}

func (r *remote) Alerts(ctx context.Context) ([]api.Alert, error) {
	return callAs[[]api.Alert](ctx, r.c, proto.MethodAlerts, nil)
}

func (r *remote) PutAlert(ctx context.Context, a api.Alert) error {
	return r.c.Call(ctx, proto.MethodPutAlert, a, nil)
}

func (r *remote) DeleteAlert(ctx context.Context, name string) error {
	return r.c.Call(ctx, proto.MethodDeleteAlert, proto.Name{Name: name}, nil)
}

func (r *remote) Recording(ctx context.Context) (api.Recording, error) {
	return callAs[api.Recording](ctx, r.c, proto.MethodRecording, nil)
}

func (r *remote) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	return callAs[api.Recording](ctx, r.c, proto.MethodStartRecording, spec)
}

func (r *remote) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	return r.c.Call(ctx, proto.MethodMarkRecording, m, nil)
}

func (r *remote) RotateRecording(ctx context.Context) (api.Recording, error) {
	return callAs[api.Recording](ctx, r.c, proto.MethodRotateRecording, nil)
}

func (r *remote) StopRecording(ctx context.Context) (api.Recording, error) {
	return callAs[api.Recording](ctx, r.c, proto.MethodStopRecording, nil)
}

func (r *remote) Clients(ctx context.Context) ([]api.ClientInfo, error) {
	return callAs[[]api.ClientInfo](ctx, r.c, proto.MethodClients, nil)
}

func (r *remote) Detach(ctx context.Context, client api.ID) error {
	return r.c.Call(ctx, proto.MethodDetach, proto.Client{Client: client}, nil)
}

func (r *remote) clientOptions() stream.ClientOptions {
	return stream.ClientOptions{Logger: r.c.log}
}

func (r *remote) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	sc, err := r.c.Stream(ctx)
	if err != nil {
		return nil, unavailable(r.c.id, err)
	}
	sc, o = CompatAttach(r.c, sc, o)
	return stream.DialAttachment(ctx, sc, &api.Open{Stream: api.StreamAttach, Session: string(r.c.id), Attach: &o},
		r.clientOptions())
}

func (r *remote) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	sc, err := r.c.Stream(ctx)
	if err != nil {
		return nil, unavailable(r.c.id, err)
	}
	return stream.DialFeed(ctx, sc, &api.Open{Stream: api.StreamFeed, Session: string(r.c.id), Feed: &o},
		r.clientOptions())
}

func (r *remote) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	sc, err := r.c.Stream(ctx)
	if err != nil {
		return nil, unavailable(r.c.id, err)
	}
	return stream.DialLease(ctx, sc, &api.Open{Stream: api.StreamLease, Session: string(r.c.id), Lease: &o},
		r.clientOptions())
}

func unavailable(id api.ID, err error) error {
	if e, ok := err.(*api.Error); ok {
		return e
	}
	return api.Errorf(api.CodeUnavailable, "the holder of %s is not reachable: %v", id, err)
}

// KeepLock hands the holder its session's lock (see Conn.KeepLock).
func (r *remote) KeepLock(ctx context.Context, l *access.Lock) error { return r.c.KeepLock(ctx, l) }

// Revoke ends one client's stream with end reason revoked (see Conn.Revoke).
func (r *remote) Revoke(ctx context.Context, client api.ID) error { return r.c.Revoke(ctx, client) }
