package api

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"time"
)

// Binary frame kinds: the first byte of every binary frame. KindTimestamped and KindOffset are flags. With
// KindTimestamped, an 8-byte big-endian count of microseconds since the Unix epoch follows the kind byte. With
// KindOffset (output frames only), an 8-byte big-endian output offset follows, after the timestamp when both are
// set. The payload comes last. A kind byte whose kind without the flags is unknown is passed on whole as
// [UnknownBinary].
const (
	KindOutput      byte = 0x01
	KindInput       byte = 0x02
	KindRedraw      byte = 0x03
	KindOffset      byte = 0x40
	KindTimestamped byte = 0x80
)

// kindFlags are the flag bits of a kind byte.
const kindFlags = KindTimestamped | KindOffset

// Direction says which way a frame travels, which decides the set of frame types and how strictly they decode.
type Direction int

// Directions.
const (
	// ToServer frames are requests: they decode strictly, and an unknown type or member fails with bad_request.
	ToServer Direction = iota + 1
	// ToClient frames only gain fields and types over time: unknown members are ignored and unknown types decode as
	// [Unknown].
	ToClient
)

// EncodeFrame encodes a frame: text frames as JSON objects with "type" first, binary frames with their kind byte and,
// when Time is set, the timestamp. It reports whether the frame is binary.
func EncodeFrame(f Frame) (data []byte, isBinary bool, err error) {
	switch f := f.(type) {
	case Output:
		return encodeBinary(KindOutput, f.Time, f.Offset, f.Data), true, nil
	case Input:
		return encodeBinary(KindInput, f.Time, 0, f.Data), true, nil
	case Redraw:
		return encodeBinary(KindRedraw, f.Time, 0, f.Data), true, nil
	case UnknownBinary:
		return append([]byte{f.Kind}, f.Data...), true, nil
	case Unknown:
		return nil, false, fmt.Errorf("cannot encode an unknown frame of type %q", f.Type)
	case nil:
		return nil, false, fmt.Errorf("cannot encode a nil frame")
	}
	if reflect.ValueOf(f).Kind() == reflect.Pointer {
		return nil, false, fmt.Errorf("cannot encode a pointer to a %s frame: pass the frame value", f.FrameType())
	}
	body, err := json.Marshal(f, json.Deterministic(true))
	if err != nil {
		return nil, false, fmt.Errorf("encoding a %s frame: %w", f.FrameType(), err)
	}
	tag, err := json.Marshal(f.FrameType())
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, 0, len(body)+len(tag)+9)
	out = append(out, `{"type":`...)
	out = append(out, tag...)
	if len(body) > 2 {
		out = append(out, ',')
		out = append(out, body[1:]...)
	} else {
		out = append(out, '}')
	}
	return out, false, nil
}

func encodeBinary(kind byte, ts time.Time, offset uint64, payload []byte) []byte {
	n := 1 + len(payload)
	if !ts.IsZero() {
		n += 8
	}
	if offset != 0 {
		n += 8
	}
	out := make([]byte, 1, n)
	out[0] = kind
	if !ts.IsZero() {
		out[0] |= KindTimestamped
		out = binary.BigEndian.AppendUint64(out, uint64(ts.UnixMicro()))
	}
	if offset != 0 {
		out[0] |= KindOffset
		out = binary.BigEndian.AppendUint64(out, offset)
	}
	return append(out, payload...)
}

// DecodeBinary decodes a binary frame. The payload aliases data. An unknown kind gives [UnknownBinary], which a
// client ignores and a server rejects.
func DecodeBinary(data []byte) (Frame, error) {
	if len(data) == 0 {
		return nil, Errorf(CodeBadRequest, "empty binary frame")
	}
	kind := data[0]
	switch base := kind &^ kindFlags; {
	case base != KindOutput && base != KindInput && base != KindRedraw:
		return UnknownBinary{Kind: kind, Data: data[1:]}, nil
	case kind&KindOffset != 0 && base != KindOutput:
		return nil, Errorf(CodeBadRequest, "only output frames carry an offset")
	}
	payload := data[1:]
	var ts time.Time
	if kind&KindTimestamped != 0 {
		if len(payload) < 8 {
			return nil, Errorf(CodeBadRequest, "binary frame too short for its timestamp")
		}
		ts = time.UnixMicro(int64(binary.BigEndian.Uint64(payload[:8]))).UTC()
		payload = payload[8:]
	}
	var offset uint64
	if kind&KindOffset != 0 {
		if len(payload) < 8 {
			return nil, Errorf(CodeBadRequest, "binary frame too short for its offset")
		}
		offset = binary.BigEndian.Uint64(payload[:8])
		payload = payload[8:]
	}
	switch kind &^ kindFlags {
	case KindOutput:
		return Output{Data: payload, Time: ts, Offset: offset}, nil
	case KindInput:
		return Input{Data: payload, Time: ts}, nil
	default:
		return Redraw{Data: payload, Time: ts}, nil
	}
}

// DecodeText decodes a text frame travelling in the given direction.
func DecodeText(data []byte, dir Direction) (Frame, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := DecodeLenient(data, &head); err != nil {
		return nil, err
	}
	if head.Type == "" {
		return nil, Invalid("type", "a text frame needs a type")
	}
	strict := dir == ToServer
	if strict {
		switch head.Type {
		case TypeOpen:
			return decodeAs[Open](data, true)
		case TypeResize:
			return decodeAs[Resize](data, true)
		case TypeAcquire:
			return decodeAs[Acquire](data, true)
		case TypeRelease:
			return decodeAs[Release](data, true)
		case TypeMark:
			return decodeAs[Mark](data, true)
		case TypeRedraw:
			return decodeAs[RedrawRequest](data, true)
		case TypePing:
			return decodeAs[Ping](data, true)
		case TypeClose:
			return decodeAs[Close](data, true)
		case TypeState:
			return decodeAs[FeedState](data, true)
		case TypeExit:
			return decodeAs[Exited](data, true)
		case TypePush:
			return decodeAs[Push](data, true)
		case TypeCall:
			return decodeAs[Call](data, true)
		case TypeReply:
			return decodeAs[Reply](data, true)
		case TypeEmit:
			return decodeAs[Emit](data, true)
		}
		return nil, Invalid("type", "unknown frame type %q", head.Type)
	}
	switch head.Type {
	case TypeReady:
		return decodeAs[Ready](data, false)
	case TypeEnd:
		return decodeAs[End](data, false)
	case TypeReset:
		return decodeAs[Reset](data, false)
	case TypeResize:
		return decodeAs[Resized](data, false)
	case TypeWriter:
		return decodeAs[Writer](data, false)
	case TypeMode:
		return decodeAs[Mode](data, false)
	case TypeMark:
		return decodeAs[Marked](data, false)
	case TypeExit:
		return decodeAs[Exited](data, false)
	case TypeRespawn:
		return decodeAs[Respawned](data, false)
	case TypeError:
		return decodeAs[ErrorFrame](data, false)
	case TypePong:
		return decodeAs[Pong](data, false)
	case TypePing:
		return decodeAs[Ping](data, false)
	case TypeStop:
		return decodeAs[Stop](data, false)
	case TypeUpsert:
		return decodeAs[Upsert](data, false)
	case TypeGone:
		return decodeAs[Gone](data, false)
	case TypeHappened:
		return decodeAs[Happened](data, false)
	case TypeSynced:
		return decodeAs[Synced](data, false)
	case TypeResync:
		return decodeAs[Resync](data, false)
	case TypePush:
		return decodeAs[Push](data, false)
	case TypeCall:
		return decodeAs[Call](data, false)
	case TypeReply:
		return decodeAs[Reply](data, false)
	case TypeEmit:
		return decodeAs[Emit](data, false)
	case TypeGroup:
		return decodeAs[GroupState](data, false)
	case TypeDropped:
		return decodeAs[Dropped](data, false)
	case TypeCommand:
		return decodeAs[CommandMark](data, false)
	case TypeTyped:
		return decodeAs[TypedLine](data, false)
	case TypeGap:
		return decodeAs[Gap](data, false)
	}
	return Unknown{Type: head.Type, Raw: jsontext.Value(append([]byte(nil), data...))}, nil
}

func decodeAs[T Frame](data []byte, strict bool) (Frame, error) {
	var w struct {
		Type string `json:"type"`
		V    T      `json:",embed"`
	}
	var err error
	if strict {
		err = Decode(data, &w)
	} else {
		err = DecodeLenient(data, &w)
	}
	if err != nil {
		return nil, err
	}
	return w.V, nil
}

// ValidateFrame checks a frame a client sent on an open stream of the given kind, after DecodeText or DecodeBinary
// in the ToServer direction: the frame type must belong to the stream, and its members must be valid. An open frame
// is checked with Open.Validate before the stream exists and is never valid here. Role rules that depend on state
// (only the writer types, only the keyboard display emits) stay with the stream's owner.
func ValidateFrame(stream StreamKind, f Frame, l Limits) error {
	if !frameAllowed(stream, f) {
		return Invalid("type", "a %s frame does not belong on a %s stream", frameName(f), stream)
	}
	switch f := f.(type) {
	case Resize:
		return f.Validate(l)
	case Acquire:
		if (f.Cols == 0) != (f.Rows == 0) || f.Cols < 0 || f.Cols > l.MaxCols || f.Rows < 0 || f.Rows > l.MaxRows {
			return Invalid("cols", "give cols and rows together, at most %dx%d", l.MaxCols, l.MaxRows)
		}
		if err := checkColors(f.Colors, "colors"); err != nil {
			return err
		}
		return checkLabel(f.Label, "label")
	case Mark:
		return MarkRequest{Label: f.Label}.Validate()
	case Push:
		return checkTopicMessage(f.Topic, f.Data, l)
	case Emit:
		return checkTopicMessage(f.Topic, f.Data, l)
	case Call:
		if f.ID == 0 {
			return Invalid("id", "a call needs a non-zero id")
		}
		if f.Timeout > l.MaxWait {
			return Invalid("timeout_ms", "must be at most %d ms", l.MaxWait.Millis())
		}
		return checkTopicMessage(f.Topic, f.Data, l)
	case Reply:
		if f.ReplyTo == 0 {
			return Invalid("reply_to", "a reply needs the call's id")
		}
		if (f.Error == nil) == (len(f.Data) == 0) {
			return Invalid("data", "a reply carries data or an error")
		}
	}
	return nil
}

func frameName(f Frame) string {
	switch f := f.(type) {
	case Output, Input, Redraw:
		return "binary " + f.FrameType()
	case UnknownBinary:
		return fmt.Sprintf("binary 0x%02x", f.Kind)
	default:
		return f.FrameType()
	}
}

func frameAllowed(stream StreamKind, f Frame) bool {
	switch f.(type) {
	case Ping, Close:
		return stream.valid()
	}
	switch stream {
	case StreamAttach:
		switch f.(type) {
		case Input, Resize, Acquire, Release, Mark, RedrawRequest:
			return true
		}
	case StreamFeed:
		switch f.(type) {
		case Output, FeedState, Exited, Mark:
			return true
		}
	case StreamTopics:
		switch f.(type) {
		case Push, Call, Reply, Emit:
			return true
		}
	}
	return false
}

func (k StreamKind) valid() bool {
	switch k {
	case StreamAttach, StreamFeed, StreamLease, StreamEvents, StreamTopics:
		return true
	}
	return false
}

func checkTopicMessage(topic string, data jsontext.Value, l Limits) error {
	if err := CheckTopic(topic); err != nil {
		return Invalid("topic", "%v", err)
	}
	if int64(len(data)) > l.MaxTopicData {
		return Errorf(CodeTooLarge, "topic data is larger than %d bytes", l.MaxTopicData)
	}
	return nil
}

// Validate checks that the options member matches the stream and is valid.
func (o Open) Validate(l Limits) error {
	if err := checkFrameTypes(o.Frames, "frames"); err != nil {
		return err
	}
	if !o.Stream.valid() {
		return Invalid("stream", "unknown stream %q", o.Stream)
	}
	set := map[StreamKind]bool{
		StreamAttach: o.Attach != nil, StreamFeed: o.Feed != nil, StreamLease: o.Lease != nil,
		StreamEvents: o.Events != nil, StreamTopics: o.Topics != nil,
	}
	for k, on := range set {
		if on && k != o.Stream {
			return Invalid(string(k), "options for %s on a %s stream", k, o.Stream)
		}
	}
	switch o.Stream {
	case StreamAttach, StreamFeed, StreamLease:
		if _, err := ParseRef(o.Session); err != nil {
			return Invalid("session", "%v", err)
		}
		if o.Group != "" {
			return Invalid("group", "group goes with topics streams")
		}
	case StreamTopics:
		if err := CheckName(o.Group); err != nil {
			return Invalid("group", "group name %v", err)
		}
		if o.Session != "" {
			return Invalid("session", "a topics stream names a group, not a session")
		}
	case StreamEvents:
		if o.Session != "" || o.Group != "" {
			return Invalid("session", "an events stream selects sessions with its filter")
		}
	}
	var err error
	switch {
	case o.Attach != nil:
		err = o.Attach.Validate(l)
	case o.Feed != nil:
		err = o.Feed.Validate(l)
	case o.Lease != nil:
		err = o.Lease.Validate()
	case o.Events != nil:
		err = o.Events.Validate(l)
	case o.Topics != nil:
		err = o.Topics.Validate()
	}
	if err != nil {
		return prefixed(err, string(o.Stream))
	}
	return nil
}

// Validate checks a resize, which is also the body of POST .../resize.
func (r Resize) Validate(l Limits) error {
	if r.Cols < 1 || r.Cols > l.MaxCols || r.Rows < 1 || r.Rows > l.MaxRows {
		return Invalid("cols", "the size must be 1x1 to %dx%d", l.MaxCols, l.MaxRows)
	}
	return nil
}
