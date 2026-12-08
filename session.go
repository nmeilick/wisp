package wisp

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Session is one session of a Service. A Session value is a handle: it stays valid after the session ends and
// after it is removed (calls then fail with no_session), and it is safe for concurrent use.
type Session interface {
	// ID returns the session's ID.
	ID() api.ID

	// Status returns the full session object.
	Status(ctx context.Context) (api.SessionInfo, error)

	// Patch applies a JSON merge patch (rename, meta, attention) and returns the updated session object.
	Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error)

	// Screen renders the terminal as the view asks. Ended sessions keep their final screen until removed.
	Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error)

	// Wait blocks until a condition holds, the timeout passes, the program ends without any condition able to hold,
	// or the session is removed; each of these is a result. It returns an error only when the wait cannot start
	// (invalid conditions, no session) or ctx is canceled, which cancels the wait.
	Wait(ctx context.Context, u api.Until) (api.WaitResult, error)

	// Input runs one atomic batch and returns once its last byte was written, with its input_seq. It answers once:
	// to see the effect, call Wait with AfterInput set to the returned input_seq. Canceling ctx stops the batch
	// between steps and returns the context's error; a caller that must know what was written reads input_seq from
	// Status. A failure the server reports after some steps (stalled, ended, a guard checked before each write) is
	// an *api.Error whose Done counts the steps written.
	Input(ctx context.Context, b api.Batch) (api.InputResult, error)

	// Resize sets the terminal size. Resizing to the current size changes nothing.
	Resize(ctx context.Context, cols, rows int) error

	// Stop ends the program (see api.StopOptions) and returns once it has ended. Stopping an ended session does
	// nothing.
	Stop(ctx context.Context, o api.StopOptions) error

	// Respawn starts the program of an ended session again in the same session, optionally with a new program
	// (which needs the spawn action). It fails with running while the program runs.
	Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error)

	// Remove forgets the session. A running session needs Force, which stops it first.
	Remove(ctx context.Context, o api.RemoveOptions) error

	// Ack acknowledges attention counters (see api.Ack).
	Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error)

	// Commands returns command records, oldest first.
	Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error)

	// Alerts returns the session's alerts.
	Alerts(ctx context.Context) ([]api.Alert, error)

	// PutAlert adds an alert or replaces the one with the same name.
	PutAlert(ctx context.Context, a api.Alert) error

	// DeleteAlert removes an alert; a missing one fails with no_alert.
	DeleteAlert(ctx context.Context, name string) error

	// Recording returns the recording state, including completed segments.
	Recording(ctx context.Context) (api.Recording, error)

	// StartRecording starts a file recording; one already running fails with busy. It is the only way to start a
	// recording on an existing session.
	StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error)

	// MarkRecording places a labelled mark into the running recording at the current output position.
	MarkRecording(ctx context.Context, m api.MarkRequest) error

	// RotateRecording seals the current file and continues in a new one; the answer carries the sealed segment.
	RotateRecording(ctx context.Context) (api.Recording, error)

	// StopRecording ends the recording; the answer carries the reason and the final segment list.
	StopRecording(ctx context.Context) (api.Recording, error)

	// Clients lists the session's connected streams.
	Clients(ctx context.Context) ([]api.ClientInfo, error)

	// Detach ends another client's stream (end reason detached).
	Detach(ctx context.Context, client api.ID) error

	// Attach opens an attach stream. It returns after the ready frame; the first frame Recv returns is a reset, or
	// output when AttachOptions.From resumed the stream.
	Attach(ctx context.Context, o api.AttachOptions) (Attachment, error)

	// Feed opens the feed stream of a bridge session; only one feed is connected at a time.
	Feed(ctx context.Context, o api.FeedOptions) (Feed, error)

	// Lease opens a lease stream, which keeps a leased session alive until it ends.
	Lease(ctx context.Context, o api.LeaseOptions) (Lease, error)
}
