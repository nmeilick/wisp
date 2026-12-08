package stream

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// ReadOpen reads the open frame that starts a stream on a raw pipe and validates it against l. Any failure is an
// *api.Error (a transport failure is internal); answer it with [Refuse].
func ReadOpen(ctx context.Context, c Conn, l api.Limits) (api.Open, error) {
	m, err := c.ReadFrame(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return api.Open{}, ctx.Err()
		}
		return api.Open{}, api.AsError(err)
	}
	if m.Binary {
		return api.Open{}, api.Invalid("type", "a stream starts with an open frame, not a binary frame")
	}
	f, err := api.DecodeText(m.Data, api.ToServer)
	if err != nil {
		return api.Open{}, err
	}
	o, ok := f.(api.Open)
	if !ok {
		return api.Open{}, api.Invalid("type", "a stream starts with an open frame, not %s", f.FrameType())
	}
	if err := o.Validate(limitsOr(l)); err != nil {
		return api.Open{}, err
	}
	return o, nil
}

// Refuse answers a stream that cannot open, or must end, with end{reason:"error", error} and closes c.
func Refuse(ctx context.Context, c Conn, err error) error {
	werr := Send(ctx, c, api.End{Reason: api.EndError, Error: api.AsError(err)})
	cerr := c.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// endError turns an end frame that arrived instead of ready into the error of the failed open.
func endError(e api.End) error {
	if e.Error != nil {
		return e.Error
	}
	switch e.Reason {
	case api.EndShutdown:
		return api.Errorf(api.CodeStopping, "the server is shutting down")
	case api.EndRemoved:
		return api.Errorf(api.CodeNoSession, "the session was removed")
	case api.EndRevoked:
		return api.Errorf(api.CodeUnauthorized, "the stream's credential was revoked")
	}
	return api.Errorf(api.CodeUnavailable, "the stream ended (%s) before it was ready", e.Reason)
}

func limitsOr(l api.Limits) api.Limits {
	if l.MaxFrameBytes == 0 {
		return api.DefaultLimits()
	}
	return l
}
