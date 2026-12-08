package stream

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/nmeilick/wisp/api"
)

// Message is one encoded frame as it travels: a JSON text frame, or a binary frame starting with its kind byte.
//
// Message also implements api.Frame, so an encoded frame can travel where frames do: [Encode] and the Conn writers
// pass it through unchanged, which lets a relay forward terminal bytes without decoding and re-encoding them.
type Message struct {
	Data   []byte
	Binary bool
}

// FrameType returns the frame's type tag: for binary messages the name of the kind ("output", "input", "redraw", or
// "" for an unknown kind), for text messages the "type" member ("" when it cannot be read).
func (m Message) FrameType() string {
	if m.Binary {
		if len(m.Data) == 0 {
			return ""
		}
		switch m.Data[0] &^ (api.KindTimestamped | api.KindOffset) {
		case api.KindOutput:
			return api.TypeOutput
		case api.KindInput:
			return api.TypeInput
		case api.KindRedraw:
			return api.TypeRedraw
		}
		return ""
	}
	return textType(m.Data)
}

// textType reads the "type" member of a text frame without decoding the rest into Go values.
func textType(data []byte) string {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &head) != nil {
		return ""
	}
	return head.Type
}

// Conn carries whole messages over one transport, preserving their boundaries and their text or binary kind.
//
// ReadFrame may be called by one goroutine at a time. WriteFrame is safe for concurrent use and writes each message
// whole; it does not keep m.Data after it returns. Close is safe for concurrent use with both and unblocks them.
// When ctx is canceled during a call, the call returns an error and the Conn may be closed: callers treat a canceled
// call as the end of the Conn.
type Conn interface {
	// ReadFrame returns the next message. It returns io.EOF when the peer closed the transport between messages, and
	// an *api.Error with code too_large for a message over the Conn's size limit. The returned data belongs to the
	// caller.
	ReadFrame(ctx context.Context) (Message, error)

	// WriteFrame writes one message. A message over the Conn's size limit fails with too_large and writes nothing.
	WriteFrame(ctx context.Context, m Message) error

	// Close closes the transport. Calls after the first return nil.
	Close() error
}

// Encode encodes a frame for a Conn. A [Message] is returned as it is.
func Encode(f api.Frame) (Message, error) {
	if m, ok := f.(Message); ok {
		return m, nil
	}
	data, binary, err := api.EncodeFrame(forWire(f))
	if err != nil {
		return Message{}, err
	}
	return Message{Data: data, Binary: binary}, nil
}

// forWire rewrites an error with code closed as stopping. Closed is final only for callers in the server's own
// process; a peer across a connection may find a successor manager that adopted the sessions.
func forWire(f api.Frame) api.Frame {
	switch v := f.(type) {
	case api.End:
		v.Error = wireError(v.Error)
		return v
	case api.ErrorFrame:
		v.Error = wireError(v.Error)
		return v
	case api.Reply:
		v.Error = wireError(v.Error)
		return v
	}
	return f
}

func wireError(e *api.Error) *api.Error {
	if e == nil || e.Code != api.CodeClosed {
		return e
	}
	c := *e
	c.Code, c.Message = api.CodeStopping, "the server is shutting down"
	return &c
}

// Decode decodes a message travelling in the given direction. Binary payloads alias m.Data.
func Decode(m Message, dir api.Direction) (api.Frame, error) {
	if m.Binary {
		return api.DecodeBinary(m.Data)
	}
	return api.DecodeText(m.Data, dir)
}

// Send encodes f and writes it to c.
func Send(ctx context.Context, c Conn, f api.Frame) error {
	m, err := Encode(f)
	if err != nil {
		return err
	}
	return c.WriteFrame(ctx, m)
}

// Recv reads the next message from c and decodes it for the given direction.
func Recv(ctx context.Context, c Conn, dir api.Direction) (api.Frame, error) {
	m, err := c.ReadFrame(ctx)
	if err != nil {
		return nil, err
	}
	return Decode(m, dir)
}

// tooLarge is the error of a message over a size limit.
func tooLarge(n, limit int64) error {
	return api.Errorf(api.CodeTooLarge, "a frame of %d bytes is over the limit of %d bytes", n, limit)
}

// ErrClosed is returned by operations on a closed [Pair] end, [Queue], or [Client].
var ErrClosed = errors.New("stream: closed")

// errProtocol wraps a peer's violation of the stream protocol.
func errProtocol(format string, args ...any) error {
	return fmt.Errorf("stream: protocol violation: "+format, args...)
}
