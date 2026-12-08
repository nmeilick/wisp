package wisp

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// EventStream is an events stream: api.Upsert for each matching session, api.Synced, then api.Upsert, api.Gone, and
// api.Happened as things change. State changes are coalesced (at most ten upserts a second per session); discrete
// events go through a bounded ring, and a client that falls behind gets api.Resync followed by a fresh snapshot and
// api.Synced. Every frame with a cursor can resume a new stream through api.EventFilter.Since.
type EventStream interface {
	// Recv returns the next frame; the last is api.End, after which Recv returns io.EOF. Canceling ctx returns ctx's
	// error and ends the stream.
	Recv(ctx context.Context) (api.Frame, error)

	// Close ends the stream cleanly: it sends close, discards frames until the end frame, and releases the stream's
	// slot.
	Close(ctx context.Context) error
}
