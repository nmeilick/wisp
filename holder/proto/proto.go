// Package proto defines the private protocol between a holder and its manager.
//
// The protocol runs on stream.NewPipe framing over a holder's rendezvous endpoint (a unix socket or a named pipe).
// Text frames are JSON objects tagged by their "type" member; binary frames start with a kind byte. Frames are
// add-only: a receiver ignores members and frame types it does not know, and a new frame type is sent only to a
// peer whose hello or info lists the feature that introduced it. Protocol versions change only for incompatible
// changes, which the hello negotiates.
//
// Every connection starts the same way. Both sides check that the peer runs as the same user. The holder sends
// Info. The manager then sends one of:
//
//   - Hello, which makes the connection the holder's control connection. The holder answers Welcome, or Reject
//     with a reason (stale epoch, busy, wrong protocol). A hello with a higher epoch than the current control
//     connection's replaces it; the replaced manager receives Fenced.
//   - StreamOpen, which makes the connection carry one public stream (attach, feed, lease). The api.Open frame
//     and every later frame are the public stream frames, so a manager relays them without decoding.
//
// On the control connection the holder sends output (binary KindOutput, at least once, resumable by offset),
// Gap reports when output fell out of its ring before delivery, Event entries of its journal, Exit when the
// program ended, Reply frames for calls, and the state of a self-upgrade. The manager sends Ack, Call, Cancel,
// ExitAck, Detach, and the stored state back after an upgrade.
package proto

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// Protocol versions this package speaks. A holder speaks [MinVersion, Version]; a manager picks the highest version
// both sides speak.
const (
	Version    = 1
	MinVersion = 1
)

// Features a side may list. Unknown features are ignored.
const (
	// FeatureStateStore: the manager keeps a holder's state in memory across a self-upgrade (Hello).
	FeatureStateStore = "state_store"
	// FeatureUpgrade: the holder can replace its code in place (Info).
	FeatureUpgrade = "upgrade"
	// FeatureAdmit: the manager decides whether streams may open, for limits across sessions (Hello). The holder
	// then sends Admit before each stream opens and Release when it ends.
	FeatureAdmit = "admit"
	// FeatureInputLabel: the holder takes api.Batch.Label (Info); the manager leaves the label out for a holder
	// without it, whose strict decoding would refuse the batch.
	FeatureInputLabel = "input_label"
	// FeatureBoxes: the holder takes MethodBoxes and require_no_boxes on attach opens and acquire frames (Info); for
	// a holder without it the manager leaves the guard out and checks it itself.
	FeatureBoxes = "boxes"
	// FeatureColors: the holder takes colors on attach opens and acquire frames (api.AcquireOptions.Colors, Info);
	// for a holder without it the manager leaves them out.
	FeatureColors = "colors"
)

// MaxFrameBytes is the largest frame on a holder connection. State and output travel in chunks below it.
const MaxFrameBytes = 1 << 20

// ChunkBytes is the largest payload of one output or state chunk.
const ChunkBytes = 64 << 10

// MaxStateBytes is the largest state transfer: the engine's default memory cap and the largest output ring leave
// room to spare. A receiver refuses a larger one.
const MaxStateBytes = 3 << 30

// Text frame types.
const (
	TypeInfo        = "info"
	TypeHello       = "hello"
	TypeWelcome     = "welcome"
	TypeReject      = "reject"
	TypeFenced      = "fenced"
	TypeDetach      = "detach"
	TypeAck         = "ack"
	TypeGap         = "gap"
	TypeEvent       = "event"
	TypeMissed      = "missed"
	TypeExit        = "exit"
	TypeExitAck     = "exit_ack"
	TypeCall        = "call"
	TypeCancel      = "cancel"
	TypeReply       = "reply"
	TypeStateEnd    = "state_end"
	TypeStateStored = "state_stored"
	TypeNeedState   = "need_state"
	TypeNoState     = "no_state"
	TypeStream      = "stream"
	TypeAdmit       = "admit"
	TypeAdmitted    = "admitted"
	TypeRelease     = "release"
)

// Binary frame kinds.
const (
	// KindOutput carries raw program output: the offset of its first byte as 8 bytes big endian, then the bytes.
	KindOutput byte = 1
	// KindState carries one chunk of a holder's upgrade state, in order, ended by StateEnd.
	KindState byte = 2
)

// Reject reasons.
const (
	// RejectStale: the hello's epoch is lower than one the holder has accepted.
	RejectStale = "stale"
	// RejectBusy: a control connection with the same epoch is still open.
	RejectBusy = "busy"
	// RejectProtocol: the holder does not speak the requested protocol version.
	RejectProtocol = "protocol"
	// RejectBadRequest: the first frame was not a hello or stream open, or was malformed.
	RejectBadRequest = "bad_request"
)

// Frame is a decoded text frame.
type Frame interface{ FrameType() string }

// Info is the holder's first frame on every connection.
type Info struct {
	Type string `json:"type"`
	// ProtoMin and ProtoMax are the protocol versions the holder speaks.
	ProtoMin int `json:"proto_min"`
	ProtoMax int `json:"proto_max"`
	// Version is the holder's software version, as its host reports it.
	Version  string   `json:"version,omitzero"`
	Features []string `json:"features,omitzero"`

	ID      api.ID    `json:"id"`
	Number  int       `json:"number,omitzero"`
	Created time.Time `json:"created,omitzero"`
	// PID is the holder's process id.
	PID int `json:"pid"`
	// Exe is the path the holder's binary was started from (os.Executable); empty from holders before it. A manager
	// keeps a pinned holder binary while a holder runs from it.
	Exe string `json:"exe,omitzero"`
	// Epoch is the highest manager epoch the holder accepted; a new manager picks a higher one.
	Epoch uint64 `json:"epoch"`
	// Attached reports that a control connection is open.
	Attached bool `json:"attached,omitzero"`

	// Output describes the raw output ring: offsets of the oldest byte held, the end, and the end the manager
	// acknowledged.
	Output OutputInfo `json:"output"`
	// Events describes the journal: the number of the newest entry and the one the manager acknowledged.
	Events EventsInfo `json:"events"`
	// Ended reports that the program has ended and its exit waits for an acknowledgement.
	Ended bool `json:"ended,omitzero"`
	// Restoring reports a holder that just replaced its code and waits for its state.
	Restoring bool `json:"restoring,omitzero"`
}

// OutputInfo describes a holder's output ring.
type OutputInfo struct {
	Oldest uint64 `json:"oldest"`
	End    uint64 `json:"end"`
	Acked  uint64 `json:"acked"`
}

// EventsInfo describes a holder's event journal.
type EventsInfo struct {
	Last  uint64 `json:"last"`
	Acked uint64 `json:"acked"`
}

// Hello asks to make the connection the control connection.
type Hello struct {
	Type     string   `json:"type"`
	Proto    int      `json:"proto"`
	Epoch    uint64   `json:"epoch"`
	Features []string `json:"features,omitzero"`
	// Output asks for raw output on this connection.
	Output bool `json:"output,omitzero"`
	// Resume, when set, is the output offset to resume from instead of the holder's acknowledged offset.
	Resume *uint64 `json:"resume,omitzero"`
	// Window is how many output bytes may be sent before an acknowledgement; zero means DefaultWindow.
	Window int64 `json:"window,omitzero"`
	// Version is the manager's software version, for logs.
	Version string `json:"version,omitzero"`
}

// DefaultWindow is the unacknowledged output a holder sends when the hello names no window.
const DefaultWindow = 512 << 10

// Welcome accepts a hello.
type Welcome struct {
	Type  string `json:"type"`
	Epoch uint64 `json:"epoch"`
	// Output is the offset output resumes from, when the hello asked for output.
	Output uint64 `json:"output"`
	// Events is the number of the last journal entry the manager acknowledged; entries after it follow.
	Events uint64 `json:"events"`
	// Upgrade reports the outcome of a self-upgrade that just completed.
	Upgrade *UpgradeResult `json:"upgrade,omitzero"`
	// Lock is the session's lock the holder keeps (MethodKeepLock); nil for an open session.
	Lock *Lock `json:"lock,omitzero"`
	// Self is the session's self credential the holder was started with; empty when it has none.
	Self string `json:"self,omitzero"`
}

// UpgradeResult reports how a self-upgrade ended.
type UpgradeResult struct {
	// From and To are the software versions before and after.
	From string `json:"from,omitzero"`
	To   string `json:"to,omitzero"`
	// Method names the restore step that worked: snapshot, redraw, replay, or empty.
	Method string `json:"method"`
	// Fallback reports that the new code failed to restore and the holder returned to its previous binary.
	Fallback bool `json:"fallback,omitzero"`
	// Error describes why the new code failed, when Fallback is set.
	Error string `json:"error,omitzero"`
	// Duration is the time from the upgrade request to the restored session.
	Duration api.Duration `json:"duration_ms,omitzero"`
}

// Reject refuses a hello or stream open; the holder closes the connection after it.
type Reject struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitzero"`
	// Epoch is the holder's highest accepted epoch.
	Epoch uint64 `json:"epoch,omitzero"`
}

// Fenced tells a manager that a manager with a higher epoch took over; the holder closes the connection after it.
type Fenced struct {
	Type  string `json:"type"`
	Epoch uint64 `json:"epoch"`
}

// Detach ends the control connection on purpose. The holder keeps running and waits for a new manager.
type Detach struct {
	Type string `json:"type"`
}

// Ack acknowledges output up to an offset and journal entries up to a number. Zero members acknowledge nothing new.
type Ack struct {
	Type   string `json:"type"`
	Output uint64 `json:"output,omitzero"`
	Events uint64 `json:"events,omitzero"`
}

// Gap reports output in [From, To) that fell out of the ring before it was delivered. The manager acknowledges it
// like output.
type Gap struct {
	Type string `json:"type"`
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// Event is one entry of the holder's journal: sections of the session object that changed, a discrete event, or
// the session's removal. Entries are numbered from 1; the manager acknowledges them by number.
type Event struct {
	Type     string        `json:"type"`
	N        uint64        `json:"n"`
	Sections []api.Section `json:"sections,omitzero"`
	// Seq is the session's seq after the change.
	Seq      uint64        `json:"seq,omitzero"`
	Happened *api.Happened `json:"happened,omitzero"`
	Removed  bool          `json:"removed,omitzero"`
}

// Missed reports journal entries that fell out of the journal before delivery; the manager refreshes the session
// object instead.
type Missed struct {
	Type  string `json:"type"`
	Count uint64 `json:"count"`
	// Through is the number of the last missed entry.
	Through uint64 `json:"through"`
}

// Exit reports that the program ended, after every output byte before Output was sent. The holder repeats it on
// every new control connection until the manager acknowledges it.
type Exit struct {
	Type string   `json:"type"`
	Exit api.Exit `json:"exit"`
	// Output is the output offset at the end.
	Output uint64 `json:"output"`
	// Started identifies the program run that ended (a respawned session ends again).
	Started time.Time `json:"started,omitzero"`
}

// ExitAck acknowledges the exit with the given start time.
type ExitAck struct {
	Type    string    `json:"type"`
	Started time.Time `json:"started,omitzero"`
}

// Call is a request: a wisp.Session method or a holder method, with its arguments.
type Call struct {
	Type   string         `json:"type"`
	ID     uint64         `json:"id"`
	Method string         `json:"method"`
	Args   jsontext.Value `json:"args,omitzero"`
}

// Cancel cancels a call in flight; its reply may still arrive.
type Cancel struct {
	Type string `json:"type"`
	ID   uint64 `json:"id"`
}

// Reply answers a call with a result or an error.
type Reply struct {
	Type   string         `json:"type"`
	ID     uint64         `json:"id"`
	Result jsontext.Value `json:"result,omitzero"`
	Error  *api.Error     `json:"error,omitzero"`
}

// StateEnd ends a state transfer: the KindState chunks before it hold Size bytes whose SHA-256 is Sum.
type StateEnd struct {
	Type string `json:"type"`
	Size int64  `json:"size"`
	Sum  string `json:"sum"`
}

// StateStored confirms that the manager keeps the state it received. Sum repeats the StateEnd's, so a holder can
// tell the confirmation of its current transfer from a late one of an earlier transfer; managers before this field
// leave it out.
type StateStored struct {
	Type string `json:"type"`
	Size int64  `json:"size"`
	Sum  string `json:"sum,omitzero"`
}

// NeedState asks the manager for the state it keeps for this holder; it answers with KindState chunks and
// StateEnd, or NoState.
type NeedState struct {
	Type string `json:"type"`
}

// NoState says the manager keeps no state for this holder.
type NoState struct {
	Type string `json:"type"`
}

// StreamOpen makes a connection carry one public stream. The api.Open frame follows. The holder answers with a
// StreamOpen of its own, or Reject.
//
// Role and Tokens describe the principal the stream serves. Role, when set, is the highest role the manager granted
// it at the open; the holder refuses opens that need more (a writer, an end-on-close attach). For a locked session
// the holder also checks Tokens, the secrets the principal presented, against the lock it keeps, unless System marks
// the manager's own trusted code, and judges an attach's later acquire, input, resize, and mark frames by the
// tokens' role in its current lock, so a raised token counts; the manager authorizes every frame it relays itself.
type StreamOpen struct {
	Type   string   `json:"type"`
	Proto  int      `json:"proto"`
	Epoch  uint64   `json:"epoch"`
	Role   api.Role `json:"role,omitzero"`
	Tokens []string `json:"tokens,omitzero"`
	System bool     `json:"system,omitzero"`
}

// Admit asks the manager whether a stream may open (FeatureAdmit). Existing reports a stream that opened before
// this connection: the manager counts it and answers nothing.
type Admit struct {
	Type     string         `json:"type"`
	ID       uint64         `json:"id"`
	Kind     api.StreamKind `json:"kind"`
	Role     api.AttachRole `json:"role,omitzero"`
	Existing bool           `json:"existing,omitzero"`
}

// Admitted answers an Admit: the stream may open, or Error says why not (class limit).
type Admitted struct {
	Type  string     `json:"type"`
	ID    uint64     `json:"id"`
	Error *api.Error `json:"error,omitzero"`
}

// Release reports that an admitted stream ended.
type Release struct {
	Type string `json:"type"`
	ID   uint64 `json:"id"`
}

// FrameType implementations.
func (Info) FrameType() string        { return TypeInfo }
func (Hello) FrameType() string       { return TypeHello }
func (Welcome) FrameType() string     { return TypeWelcome }
func (Reject) FrameType() string      { return TypeReject }
func (Fenced) FrameType() string      { return TypeFenced }
func (Detach) FrameType() string      { return TypeDetach }
func (Ack) FrameType() string         { return TypeAck }
func (Gap) FrameType() string         { return TypeGap }
func (Event) FrameType() string       { return TypeEvent }
func (Missed) FrameType() string      { return TypeMissed }
func (Exit) FrameType() string        { return TypeExit }
func (ExitAck) FrameType() string     { return TypeExitAck }
func (Call) FrameType() string        { return TypeCall }
func (Cancel) FrameType() string      { return TypeCancel }
func (Reply) FrameType() string       { return TypeReply }
func (StateEnd) FrameType() string    { return TypeStateEnd }
func (StateStored) FrameType() string { return TypeStateStored }
func (NeedState) FrameType() string   { return TypeNeedState }
func (NoState) FrameType() string     { return TypeNoState }
func (StreamOpen) FrameType() string  { return TypeStream }
func (Admit) FrameType() string       { return TypeAdmit }
func (Admitted) FrameType() string    { return TypeAdmitted }
func (Release) FrameType() string     { return TypeRelease }

// Unknown is a text frame of a type this package does not know; receivers ignore it.
type Unknown struct{ Name string }

// FrameType returns the unknown type's name.
func (u Unknown) FrameType() string { return u.Name }

// Output is a decoded KindOutput frame.
type Output struct {
	Offset uint64
	Data   []byte
}

// FrameType returns "output".
func (Output) FrameType() string { return "output" }

// StateChunk is a decoded KindState frame.
type StateChunk struct{ Data []byte }

// FrameType returns "state".
func (StateChunk) FrameType() string { return "state" }

// Encode encodes a frame as a message. Text frames get their type member set.
func Encode(f Frame) (stream.Message, error) {
	switch v := f.(type) {
	case Output:
		b := make([]byte, 9, 9+len(v.Data))
		b[0] = KindOutput
		binary.BigEndian.PutUint64(b[1:], v.Offset)
		return stream.Message{Data: append(b, v.Data...), Binary: true}, nil
	case StateChunk:
		b := make([]byte, 1, 1+len(v.Data))
		b[0] = KindState
		return stream.Message{Data: append(b, v.Data...), Binary: true}, nil
	case Unknown:
		return stream.Message{}, fmt.Errorf("proto: cannot encode unknown frame %q", v.Name)
	}
	data, err := api.Encode(withType(f))
	if err != nil {
		return stream.Message{}, err
	}
	return stream.Message{Data: data}, nil
}

// withType returns f with its Type member set to its frame type.
func withType(f Frame) Frame {
	switch v := f.(type) {
	case Info:
		v.Type = TypeInfo
		return v
	case Hello:
		v.Type = TypeHello
		return v
	case Welcome:
		v.Type = TypeWelcome
		return v
	case Reject:
		v.Type = TypeReject
		return v
	case Fenced:
		v.Type = TypeFenced
		return v
	case Detach:
		v.Type = TypeDetach
		return v
	case Ack:
		v.Type = TypeAck
		return v
	case Gap:
		v.Type = TypeGap
		return v
	case Event:
		v.Type = TypeEvent
		return v
	case Missed:
		v.Type = TypeMissed
		return v
	case Exit:
		v.Type = TypeExit
		return v
	case ExitAck:
		v.Type = TypeExitAck
		return v
	case Call:
		v.Type = TypeCall
		return v
	case Cancel:
		v.Type = TypeCancel
		return v
	case Reply:
		v.Type = TypeReply
		return v
	case StateEnd:
		v.Type = TypeStateEnd
		return v
	case StateStored:
		v.Type = TypeStateStored
		return v
	case NeedState:
		v.Type = TypeNeedState
		return v
	case NoState:
		v.Type = TypeNoState
		return v
	case StreamOpen:
		v.Type = TypeStream
		return v
	case Admit:
		v.Type = TypeAdmit
		return v
	case Admitted:
		v.Type = TypeAdmitted
		return v
	case Release:
		v.Type = TypeRelease
		return v
	}
	return f
}

// ErrBadFrame reports a frame that cannot be decoded.
var ErrBadFrame = errors.New("proto: bad frame")

// Decode decodes a message. Unknown binary kinds and text types decode to Unknown, which receivers ignore.
func Decode(m stream.Message) (Frame, error) {
	if m.Binary {
		if len(m.Data) == 0 {
			return nil, fmt.Errorf("%w: empty binary frame", ErrBadFrame)
		}
		switch m.Data[0] {
		case KindOutput:
			if len(m.Data) < 9 {
				return nil, fmt.Errorf("%w: short output frame", ErrBadFrame)
			}
			return Output{Offset: binary.BigEndian.Uint64(m.Data[1:9]), Data: m.Data[9:]}, nil
		case KindState:
			return StateChunk{Data: m.Data[1:]}, nil
		}
		return Unknown{Name: fmt.Sprintf("binary:%d", m.Data[0])}, nil
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := api.DecodeLenient(m.Data, &head); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadFrame, err)
	}
	var f Frame
	switch head.Type {
	case TypeInfo:
		f = decodeAs[Info](m.Data)
	case TypeHello:
		f = decodeAs[Hello](m.Data)
	case TypeWelcome:
		f = decodeAs[Welcome](m.Data)
	case TypeReject:
		f = decodeAs[Reject](m.Data)
	case TypeFenced:
		f = decodeAs[Fenced](m.Data)
	case TypeDetach:
		f = decodeAs[Detach](m.Data)
	case TypeAck:
		f = decodeAs[Ack](m.Data)
	case TypeGap:
		f = decodeAs[Gap](m.Data)
	case TypeEvent:
		f = decodeAs[Event](m.Data)
	case TypeMissed:
		f = decodeAs[Missed](m.Data)
	case TypeExit:
		f = decodeAs[Exit](m.Data)
	case TypeExitAck:
		f = decodeAs[ExitAck](m.Data)
	case TypeCall:
		f = decodeAs[Call](m.Data)
	case TypeCancel:
		f = decodeAs[Cancel](m.Data)
	case TypeReply:
		f = decodeAs[Reply](m.Data)
	case TypeStateEnd:
		f = decodeAs[StateEnd](m.Data)
	case TypeStateStored:
		f = decodeAs[StateStored](m.Data)
	case TypeNeedState:
		f = decodeAs[NeedState](m.Data)
	case TypeNoState:
		f = decodeAs[NoState](m.Data)
	case TypeStream:
		f = decodeAs[StreamOpen](m.Data)
	case TypeAdmit:
		f = decodeAs[Admit](m.Data)
	case TypeAdmitted:
		f = decodeAs[Admitted](m.Data)
	case TypeRelease:
		f = decodeAs[Release](m.Data)
	default:
		return Unknown{Name: head.Type}, nil
	}
	if e, ok := f.(decodeErr); ok {
		return nil, fmt.Errorf("%w: %s: %v", ErrBadFrame, head.Type, e.err)
	}
	return f, nil
}

type decodeErr struct{ err error }

func (decodeErr) FrameType() string { return "" }

func decodeAs[T Frame](data []byte) Frame {
	var v T
	if err := api.DecodeLenient(data, &v); err != nil {
		return decodeErr{err}
	}
	return v
}

// Has reports whether list contains feature.
func Has(list []string, feature string) bool {
	for _, f := range list {
		if f == feature {
			return true
		}
	}
	return false
}
