package api

import (
	"encoding/json/jsontext"
	"time"
)

// Frame is one message on a stream. Text frames are JSON objects tagged by "type"; binary frames ([Output], [Input],
// [Redraw]) carry terminal bytes after a kind byte. Frames are values; switch on their concrete type.
type Frame interface {
	// FrameType is the frame's "type" tag, also used for binary frames in feature lists.
	FrameType() string
}

// Frame type tags.
const (
	TypeOpen     = "open"
	TypeReady    = "ready"
	TypeEnd      = "end"
	TypeReset    = "reset"
	TypeResize   = "resize"
	TypeWriter   = "writer"
	TypeMode     = "mode"
	TypeMark     = "mark"
	TypeExit     = "exit"
	TypeError    = "error"
	TypePing     = "ping"
	TypePong     = "pong"
	TypeAcquire  = "acquire"
	TypeRelease  = "release"
	TypeRedraw   = "redraw"
	TypeClose    = "close"
	TypeState    = "state"
	TypeStop     = "stop"
	TypeUpsert   = "upsert"
	TypeGone     = "gone"
	TypeHappened = "happened"
	TypeSynced   = "synced"
	TypeResync   = "resync"
	TypePush     = "push"
	TypeCall     = "call"
	TypeReply    = "reply"
	TypeEmit     = "emit"
	TypeGroup    = "group"
	TypeDropped  = "dropped"
	TypeOutput   = "output"
	TypeInput    = "input"
	TypeCommand  = "command"
	TypeRespawn  = "respawn"
	TypeTyped    = "typed"
	TypeGap      = "gap"
)

// Open is the first frame on a raw byte pipe (an SSH channel, a gateway connection), naming the stream to open and
// its options; over HTTP the URL and query carry the same. Exactly the options member for Stream may be set.
type Open struct {
	Stream StreamKind `json:"stream"`
	// Session is a session reference, for attach, feed, and lease streams.
	Session string `json:"session,omitzero"`
	// Group names the group, for topics streams.
	Group  string         `json:"group,omitzero"`
	Attach *AttachOptions `json:"attach,omitzero"`
	Feed   *FeedOptions   `json:"feed,omitzero"`
	Lease  *LeaseOptions  `json:"lease,omitzero"`
	Events *EventFilter   `json:"events,omitzero"`
	Topics *TopicOptions  `json:"topics,omitzero"`
	// Frames lists optional frame types the client understands; the server sends optional frames only to clients
	// that list them.
	Frames []string `json:"frames,omitzero"`
}

// Ready is the server's first frame on a stream that opened. On streams of one session it carries the full session
// object.
type Ready struct {
	// Client is this stream's client ID, as the clients list and writer frames show it.
	Client  ID           `json:"client"`
	Role    AttachRole   `json:"role,omitzero"`
	Session *SessionInfo `json:"session,omitzero"`
	Group   string       `json:"group,omitzero"`
	// Extensions, for a display of a group's topics that asked for them (TopicOptions.Extensions), are the
	// extensions the group declares, with their sources: the code a display runs.
	Extensions []Extension `json:"extensions,omitzero"`
	// Heartbeat is the ping interval an end-on-close stream must keep.
	Heartbeat Duration `json:"heartbeat_ms,omitzero"`
}

// EndReason says why a stream ended.
type EndReason string

// End reasons.
const (
	EndClosed    EndReason = "closed"    // the client sent close
	EndExited    EndReason = "exited"    // the session's program ended (after its exit frame)
	EndRemoved   EndReason = "removed"   // the session or group was removed
	EndDetached  EndReason = "detached"  // another client detached this one
	EndTooSlow   EndReason = "too_slow"  // the client read too slowly
	EndHeartbeat EndReason = "heartbeat" // the client missed its heartbeats
	EndShutdown  EndReason = "shutdown"  // the server shuts down
	EndRevoked   EndReason = "revoked"   // the token the stream used was removed or expired
	EndError     EndReason = "error"     // the stream could not open or continue; Error says why
)

// End is the last frame of every stream, in both directions' sense: after it the server sends nothing and closes.
type End struct {
	Reason EndReason `json:"reason"`
	Error  *Error    `json:"error,omitzero"`
}

// Reset starts a fresh picture of the terminal: the client discards its state, sizes itself to Cols x Rows, and
// applies the Redraw bytes that follow in binary redraw frames. Output frames after the redraw continue at Offset.
type Reset struct {
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	AltScreen bool   `json:"alt_screen,omitzero"`
	Offset    uint64 `json:"offset"`
	Seq       uint64 `json:"seq"`
	// Redraw is the total byte count of the redraw frames that follow.
	Redraw int `json:"redraw"`
	// History is the number of scrollback rows the redraw starts with.
	History int `json:"history,omitzero"`
	// Resync reports a reset sent because the client fell behind and queued output was dropped.
	Resync bool `json:"resync,omitzero"`
}

// Resized reports a size change (server to client, type "resize").
type Resized struct {
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
	Seq  uint64 `json:"seq"`
}

// WriterChange says how the writer role changed.
type WriterChange string

// Writer changes.
const (
	WriterAcquired WriterChange = "acquired" // this client became the writer
	WriterReleased WriterChange = "released" // this client stopped being the writer
	WriterTaken    WriterChange = "taken"    // another client took the role from this one
	WriterChanged  WriterChange = "changed"  // the writer changed between other clients
)

// Writer reports a change of the writer role. It also answers acquire and release frames, carrying their ID.
type Writer struct {
	Change WriterChange `json:"change"`
	// Writer is the current writer after the change; nil when there is none.
	Writer *ClientRef `json:"writer,omitzero"`
	ID     uint64     `json:"id,omitzero"`
}

// Mode reports the terminal modes and line discipline after a change, inline with the output, so clients can follow
// secret prompts and full-screen programs without an events stream. Every mode frame carries the complete current
// state.
type Mode struct {
	AltScreen bool `json:"alt_screen,omitzero"`
	// HiddenInput reports a terminal reading without echo; nil when the platform cannot tell.
	HiddenInput *bool `json:"hidden_input,omitzero"`
	// TTY holds the line discipline flags; nil when the platform cannot tell.
	TTY   *TTY  `json:"tty,omitzero"`
	Modes Modes `json:"modes"`
}

// MarkSource says who placed a mark.
type MarkSource string

// Mark sources; the zero value is a client.
const (
	MarkClient  MarkSource = "client"  // a client's mark frame or a mark request
	MarkProgram MarkSource = "program" // the program, with the mark escape sequence (docs/api.md section 7.4)
)

// Marked reports a mark placed into the output timeline (server to client, type "mark").
type Marked struct {
	Label  string     `json:"label"`
	Offset uint64     `json:"offset"`
	At     time.Time  `json:"at"`
	Source MarkSource `json:"source,omitzero"`
}

// CommandPhase is a shell command boundary from OSC 133 marks.
type CommandPhase string

// Command phases.
const (
	CommandPrompt CommandPhase = "prompt" // the shell shows its primary prompt (OSC 133 A/B)
	CommandStart  CommandPhase = "start"  // a command starts running (OSC 133 C)
	CommandEnd    CommandPhase = "end"    // a command ended (OSC 133 D); N names its record
)

// CommandMark reports a shell command boundary in order with the output (type "command"). It is an optional frame:
// sent on attach streams with Timestamps, and to other clients that list "command" in their frames.
type CommandMark struct {
	Phase CommandPhase `json:"phase"`
	// N is the command record's number (start and end).
	N uint64 `json:"n,omitzero"`
	// Line is the command line (start).
	Line string `json:"line,omitzero"`
	// Exit is the exit code the shell reported (end).
	Exit   *int      `json:"exit,omitzero"`
	Offset uint64    `json:"offset"`
	At     time.Time `json:"at"`
}

// Exited reports a program's end (server to client), or a bridge program's end (bridge client to server).
type Exited struct {
	Exit
}

// Respawned reports that the session's program started again (Respawn), on attach streams opened with
// AttachOptions.Respawn. The terminal keeps its contents; output continues at Offset.
type Respawned struct {
	Seq    uint64 `json:"seq"`
	Offset uint64 `json:"offset"`
	// Session is the complete session object after the start.
	Session *SessionInfo `json:"session,omitzero"`
}

// ErrorFrame reports a failed client frame without ending the stream. ID correlates it with the client frame.
type ErrorFrame struct {
	ID    uint64 `json:"id,omitzero"`
	Error *Error `json:"error"`
}

// Ping asks for a pong with the same ID. It is an ordering barrier (the pong comes after everything the server sent
// before it) and the heartbeat of end-on-close streams.
type Ping struct {
	ID uint64 `json:"id,omitzero"`
}

// Pong answers a ping.
type Pong struct {
	ID uint64 `json:"id,omitzero"`
}

// Resize asks to resize the terminal (writer to server, type "resize"); Resized is the server's report.
type Resize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// Acquire asks for the writer role; the server answers with a writer frame or an error frame with the same ID.
type Acquire struct {
	ID    uint64 `json:"id,omitzero"`
	Force bool   `json:"force,omitzero"`
	Label string `json:"label,omitzero"`
	Cols  int    `json:"cols,omitzero"`
	Rows  int    `json:"rows,omitzero"`
	// RequireNoBoxes refuses the role while a box is over the session (AcquireOptions.RequireNoBoxes).
	RequireNoBoxes bool `json:"require_no_boxes,omitzero"`
	// Colors are the default colors of the client's terminal (AcquireOptions.Colors).
	Colors *Colors `json:"colors,omitzero"`
}

// Release gives up the writer role; the terminal returns to the size it had before this writer resized it.
type Release struct {
	ID uint64 `json:"id,omitzero"`
}

// Mark places a labelled mark into the output timeline (client to server); it reaches recordings and other clients
// as a marked frame, never ahead of output that came before it.
type Mark struct {
	ID    uint64 `json:"id,omitzero"`
	Label string `json:"label"`
}

// RedrawRequest asks for a fresh reset (type "redraw").
type RedrawRequest struct{}

// Close asks the server to end the stream; the client keeps reading until the end frame.
type Close struct{}

// FeedState reports a bridge program's terminal state (bridge client to server). Nil members are unchanged.
type FeedState struct {
	TTY        *TTY        `json:"tty,omitzero"`
	Foreground *Foreground `json:"foreground,omitzero"`
	Title      *string     `json:"title,omitzero"`
	Dir        *WorkDir    `json:"dir,omitzero"`
}

// Stop asks a bridge client to end its program (server to bridge). Force follows a first stop that was ignored.
type Stop struct {
	Reason EndedBy `json:"reason,omitzero"`
	Force  bool    `json:"force,omitzero"`
}

// Upsert reports a session that appeared or changed, or matched the filter for the first time. Session carries the
// top-level members and the named sections; each named section replaces the client's copy.
type Upsert struct {
	Cursor   string      `json:"cursor"`
	ID       ID          `json:"id"`
	Sections []Section   `json:"sections"`
	Session  SessionInfo `json:"session"`
}

// GoneReason says why a session left an events stream.
type GoneReason string

// Gone reasons.
const (
	GoneRemoved   GoneReason = "removed"     // the session was removed
	GoneUnmatched GoneReason = "unmatched"   // it no longer matches the filter (renamed, meta changed)
	GoneHidden    GoneReason = "hidden"      // the principal may no longer see it (locked, token removed)
	GoneBroken    GoneReason = "lock_broken" // the server's own user removed the locked session without its token
)

// Gone reports a session that left the stream.
type Gone struct {
	Cursor string     `json:"cursor"`
	ID     ID         `json:"id"`
	Reason GoneReason `json:"reason"`
}

// EventKind names a discrete event.
type EventKind string

// Event kinds.
const (
	EventBell         EventKind = "bell"
	EventNotification EventKind = "notification" // Happened.Notification
	EventAlert        EventKind = "alert"        // Happened.Hit
	EventCommand      EventKind = "command"      // Happened.Command: a command ended
	EventRecording    EventKind = "recording"    // Happened.Segment: a recording segment ended
)

// Valid reports whether k is a known event kind.
func (k EventKind) Valid() bool {
	switch k {
	case EventBell, EventNotification, EventAlert, EventCommand, EventRecording:
		return true
	}
	return false
}

// Happened reports a discrete event. Discrete events go through a bounded ring; a client that falls a full ring
// behind gets a resync.
type Happened struct {
	Cursor       string        `json:"cursor"`
	ID           ID            `json:"id"`
	Kind         EventKind     `json:"kind"`
	At           time.Time     `json:"at"`
	Notification *Notification `json:"notification,omitzero"`
	Hit          *AlertHit     `json:"hit,omitzero"`
	Command      *Command      `json:"command,omitzero"`
	Segment      *Segment      `json:"segment,omitzero"`
}

// Synced ends the snapshot of matching sessions that opens every events stream and follows every resync.
type Synced struct {
	Cursor string `json:"cursor"`
}

// Resync tells the client to drop its table: a fresh snapshot of upserts and a synced frame follow. Missed counts the
// events the client lost, when known.
type Resync struct {
	Missed uint64 `json:"missed,omitzero"`
}

// Push publishes retained state under a topic: the server keeps the newest data per topic and replays it to every
// display that starts showing the group. Controllers push; displays receive.
type Push struct {
	Topic string         `json:"topic"`
	Data  jsontext.Value `json:"data"`
}

// Call asks for exactly one reply. A controller's call goes to the display holding the keyboard; a keyboard
// display's call goes to every controller, and the first reply wins. The server rewrites ID to its own number on
// delivery and maps the reply back.
type Call struct {
	Topic   string         `json:"topic"`
	ID      uint64         `json:"id"`
	Timeout Duration       `json:"timeout_ms,omitzero"`
	Data    jsontext.Value `json:"data,omitzero"`
}

// Reply answers a call: Data on success, Error on failure (codes not_shown, timeout, refused, failed, limit).
type Reply struct {
	ReplyTo uint64         `json:"reply_to"`
	Data    jsontext.Value `json:"data,omitzero"`
	Error   *Error         `json:"error,omitzero"`
}

// Emit sends an event from the keyboard display to every controller and observer. It is not retained.
type Emit struct {
	Topic string         `json:"topic"`
	Data  jsontext.Value `json:"data,omitzero"`
}

// GroupState reports who is connected to a group's topics, whenever it changes (type "group").
type GroupState struct {
	Displays    int `json:"displays"`
	Controllers int `json:"controllers"`
	// Keyboard is the client ID of the display holding the keyboard.
	Keyboard ID `json:"keyboard,omitzero"`
	// Policy is the group's current policy, so displays enforce a lowered policy at once.
	Policy *GroupPolicy `json:"policy,omitzero"`
}

// Dropped reports topic messages dropped because the receiver read too slowly.
type Dropped struct {
	Count uint64 `json:"count"`
}

// Output carries terminal output (binary). On attach streams it flows server to client; on feed streams a bridge
// client sends its program's output to the server. Time is set only on timestamped streams.
//
// Offset, on attach streams, is the session's output offset (raw bytes from the program since the session started)
// at which this frame's bytes end: every byte before it has been delivered in this or earlier frames, or removed
// by the stream's filtering, and none after it. A client that resumes passes the Offset of the last output frame it
// applied (or the reset's offset when none followed) as AttachOptions.From. Zero means not given (feed streams,
// older recordings).
type Output struct {
	Data   []byte
	Time   time.Time
	Offset uint64
}

// Input carries typed bytes (binary): a writer's keystrokes to the server, input for a bridge's program from the
// server, or, with AttachOptions.Input, what was typed, to a recording client.
type Input struct {
	Data []byte
	Time time.Time
}

// TypedLine is a typed line a live recording stream marked (server to client, type "typed", an optional frame for
// streams with AttachOptions.Input): a suspected secret with the prompt it answered, whose text is in Data in the mark
// mode, encrypted in Sealed in the seal mode, and left out (Dropped) in the drop mode; or a line the program printed
// nothing for (Mark "unechoed"). Time is set on timestamped streams.
type TypedLine struct {
	Mark    string    `json:"mark"`
	Prompt  string    `json:"prompt,omitzero"`
	Data    []byte    `json:"data,omitzero"`
	Sealed  []byte    `json:"sealed,omitzero"`
	Dropped bool      `json:"dropped,omitzero"`
	Time    time.Time `json:"time,omitzero"`
}

// Gap reports frames an attach stream could not deliver (server to client, type "gap", an optional frame sent with
// timestamps and to clients that list it). From is the output offset the client had reached, To the offset where
// the stream goes on. With Output set the output in between is lost and a reset at To follows (a reader that fell
// past its retention, or a resume the server could no longer replay); otherwise the output was replayed and only
// other frames from that stretch may be missing: typed input, which a resumed stream never replays, or marks,
// commands, and mode changes older than the server remembers. At is when the server noticed the gap.
type Gap struct {
	From   uint64    `json:"from"`
	To     uint64    `json:"to"`
	Output bool      `json:"output,omitzero"`
	At     time.Time `json:"at,omitzero"`
}

// FrameType returns TypeGap.
func (Gap) FrameType() string { return TypeGap }

// Typed line marks (TypedLine.Mark).
const (
	MarkSecret   = "secret"
	MarkUnechoed = "unechoed"
)

// FrameType returns TypeTyped.
func (TypedLine) FrameType() string { return TypeTyped }

// Redraw carries the bytes that follow a reset (binary).
type Redraw struct {
	Data []byte
	Time time.Time
}

// Unknown is a text frame of a type this client does not know; DecodeText returns it in the client direction so new
// frame types never break old clients.
type Unknown struct {
	Type string
	Raw  jsontext.Value
}

// UnknownBinary is a binary frame of a kind this client does not know.
type UnknownBinary struct {
	Kind byte
	Data []byte
}

// FrameType returns TypeOpen.
func (Open) FrameType() string { return TypeOpen }

// FrameType returns TypeReady.
func (Ready) FrameType() string { return TypeReady }

// FrameType returns TypeEnd.
func (End) FrameType() string { return TypeEnd }

// FrameType returns TypeReset.
func (Reset) FrameType() string { return TypeReset }

// FrameType returns TypeResize.
func (Resized) FrameType() string { return TypeResize }

// FrameType returns TypeWriter.
func (Writer) FrameType() string { return TypeWriter }

// FrameType returns TypeMode.
func (Mode) FrameType() string { return TypeMode }

// FrameType returns TypeMark.
func (Marked) FrameType() string { return TypeMark }

// FrameType returns TypeExit.
func (Exited) FrameType() string { return TypeExit }

// FrameType returns TypeRespawn.
func (Respawned) FrameType() string { return TypeRespawn }

// FrameType returns TypeError.
func (ErrorFrame) FrameType() string { return TypeError }

// FrameType returns TypePing.
func (Ping) FrameType() string { return TypePing }

// FrameType returns TypePong.
func (Pong) FrameType() string { return TypePong }

// FrameType returns TypeResize.
func (Resize) FrameType() string { return TypeResize }

// FrameType returns TypeAcquire.
func (Acquire) FrameType() string { return TypeAcquire }

// FrameType returns TypeRelease.
func (Release) FrameType() string { return TypeRelease }

// FrameType returns TypeMark.
func (Mark) FrameType() string { return TypeMark }

// FrameType returns TypeRedraw.
func (RedrawRequest) FrameType() string { return TypeRedraw }

// FrameType returns TypeClose.
func (Close) FrameType() string { return TypeClose }

// FrameType returns TypeState.
func (FeedState) FrameType() string { return TypeState }

// FrameType returns TypeStop.
func (Stop) FrameType() string { return TypeStop }

// FrameType returns TypeUpsert.
func (Upsert) FrameType() string { return TypeUpsert }

// FrameType returns TypeGone.
func (Gone) FrameType() string { return TypeGone }

// FrameType returns TypeHappened.
func (Happened) FrameType() string { return TypeHappened }

// FrameType returns TypeSynced.
func (Synced) FrameType() string { return TypeSynced }

// FrameType returns TypeResync.
func (Resync) FrameType() string { return TypeResync }

// FrameType returns TypePush.
func (Push) FrameType() string { return TypePush }

// FrameType returns TypeCall.
func (Call) FrameType() string { return TypeCall }

// FrameType returns TypeReply.
func (Reply) FrameType() string { return TypeReply }

// FrameType returns TypeEmit.
func (Emit) FrameType() string { return TypeEmit }

// FrameType returns TypeGroup.
func (GroupState) FrameType() string { return TypeGroup }

// FrameType returns TypeCommand.
func (CommandMark) FrameType() string { return TypeCommand }

// FrameType returns TypeDropped.
func (Dropped) FrameType() string { return TypeDropped }

// FrameType returns TypeOutput.
func (Output) FrameType() string { return TypeOutput }

// FrameType returns TypeInput.
func (Input) FrameType() string { return TypeInput }

// FrameType returns TypeRedraw.
func (Redraw) FrameType() string { return TypeRedraw }

// FrameType returns the frame's own type tag.
func (f Unknown) FrameType() string { return f.Type }

// FrameType returns "": an unknown binary frame has no tag.
func (UnknownBinary) FrameType() string { return "" }
