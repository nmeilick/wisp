// Package ws carries wisp streams over WebSockets (RFC 6455) with the subprotocol "wisp.v1": text frames as text
// messages, binary frames as binary messages, one frame per message (fragmented messages are reassembled).
//
// Accept and Dial return a stream.Conn. Control frames (ping, pong, close) are answered while a read is in progress,
// which [stream.Serve] and [stream.Client] always keep. The application heartbeats of end-on-close streams are wisp
// ping frames, not WebSocket pings, because only they pass through relays and raw pipes alike.
package ws

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// Subprotocol is the WebSocket subprotocol of wisp streams.
const Subprotocol = "wisp.v1"

// authPrefix marks the subprotocol entry that carries a browser's credential: "auth.<credential>".
const authPrefix = "auth."

// AcceptOptions configure [Accept].
type AcceptOptions struct {
	// MaxFrameBytes is the largest message in either direction; zero means api.DefaultLimits().MaxFrameBytes.
	MaxFrameBytes int64
	// OriginPatterns lists the origins allowed besides the request's own host (see websocket.AcceptOptions).
	OriginPatterns []string
	// InsecureSkipVerify accepts any origin. Only for listeners that authenticate every request by other means.
	InsecureSkipVerify bool
}

// Offered reports whether the request offers the wisp subprotocol.
func Offered(r *http.Request) bool {
	for _, p := range protocols(r) {
		if p == Subprotocol {
			return true
		}
	}
	return false
}

// Credential returns the credential a browser sent as the subprotocol entry "auth.<credential>", which is how
// browsers, unable to set headers, authorize a stream before the upgrade. The server never echoes it back.
func Credential(r *http.Request) (string, bool) {
	for _, p := range protocols(r) {
		if c, ok := strings.CutPrefix(p, authPrefix); ok && c != "" {
			return c, true
		}
	}
	return "", false
}

func protocols(r *http.Request) []string {
	var out []string
	for _, h := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(h, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// Accept upgrades the request to a WebSocket stream. The caller has authorized the request and opened the stream's
// backend, or is about to; a stream that cannot open fails as a plain HTTP error before Accept.
//
// A request that does not offer the wisp subprotocol fails with a bad_request *api.Error and nothing written, so the
// caller answers with its usual error body. Handshake failures (not a WebSocket request, a forbidden origin) are
// answered by Accept itself and return an error.
func Accept(w http.ResponseWriter, r *http.Request, o AcceptOptions) (stream.Conn, error) {
	if !Offered(r) {
		return nil, api.Invalid("Sec-WebSocket-Protocol", "streams need the WebSocket subprotocol %s", Subprotocol)
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{Subprotocol},
		OriginPatterns:     o.OriginPatterns,
		InsecureSkipVerify: o.InsecureSkipVerify,
	})
	if err != nil {
		return nil, err
	}
	return newConn(c, o.MaxFrameBytes), nil
}

// DialOptions configure [Dial].
type DialOptions struct {
	// HTTPClient makes the handshake request; nil means http.DefaultClient. Unix sockets and named pipes plug in
	// through its Transport.
	HTTPClient *http.Client
	// Header is added to the handshake request, such as Authorization.
	Header http.Header
	// Credential, when set, travels as the subprotocol entry "auth.<credential>", as browsers send it. It must
	// consist of HTTP token characters.
	Credential string
	// MaxFrameBytes is the largest message in either direction; zero means api.DefaultLimits().MaxFrameBytes.
	MaxFrameBytes int64
}

// Dial opens a WebSocket stream at url (ws:// or wss://, or http:// and https://). A server that refuses the stream
// with an HTTP error body fails with that *api.Error. The returned response is the handshake's.
func Dial(ctx context.Context, url string, o DialOptions) (stream.Conn, *http.Response, error) {
	protos := []string{Subprotocol}
	if o.Credential != "" {
		if !isToken(o.Credential) {
			return nil, nil, api.Invalid("credential", "a credential sent as a subprotocol must consist of token characters")
		}
		protos = append(protos, authPrefix+o.Credential)
	}
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient:   o.HTTPClient,
		HTTPHeader:   o.Header,
		Subprotocols: protos,
	})
	if err != nil {
		if e := errorBody(resp); e != nil {
			return nil, resp, e
		}
		return nil, resp, err
	}
	if c.Subprotocol() != Subprotocol {
		_ = c.CloseNow()
		return nil, resp, fmt.Errorf("ws: the server did not agree to the %s subprotocol", Subprotocol)
	}
	return newConn(c, o.MaxFrameBytes), resp, nil
}

// errorBody reads the wisp error body of a refused handshake, or returns nil.
func errorBody(resp *http.Response) *api.Error {
	if resp == nil || resp.Body == nil || resp.StatusCode < 400 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil
	}
	var body api.ErrorBody
	if json.Unmarshal(data, &body) != nil || body.Error == nil || body.Error.Code == "" {
		return nil
	}
	if body.Error.Class == "" {
		body.Error.Class = body.Error.Code.Class()
	}
	return body.Error
}

// isToken reports whether s consists of RFC 7230 token characters.
func isToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return s != ""
}

type conn struct {
	c   *websocket.Conn
	max int64
}

func newConn(c *websocket.Conn, max int64) *conn {
	if max <= 0 {
		max = api.DefaultLimits().MaxFrameBytes
	}
	c.SetReadLimit(max)
	return &conn{c: c, max: max}
}

func (c *conn) ReadFrame(ctx context.Context) (stream.Message, error) {
	typ, data, err := c.c.Read(ctx)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return stream.Message{}, ctx.Err()
		case errors.Is(err, websocket.ErrMessageTooBig):
			return stream.Message{}, api.Errorf(api.CodeTooLarge, "a frame is over the limit of %d bytes", c.max)
		}
		switch websocket.CloseStatus(err) {
		case websocket.StatusNormalClosure, websocket.StatusGoingAway:
			return stream.Message{}, io.EOF
		}
		return stream.Message{}, err
	}
	return stream.Message{Data: data, Binary: typ == websocket.MessageBinary}, nil
}

func (c *conn) WriteFrame(ctx context.Context, m stream.Message) error {
	if int64(len(m.Data)) > c.max {
		return api.Errorf(api.CodeTooLarge, "a frame of %d bytes is over the limit of %d bytes", len(m.Data), c.max)
	}
	typ := websocket.MessageText
	if m.Binary {
		typ = websocket.MessageBinary
	}
	if err := c.c.Write(ctx, typ, m.Data); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

// Close closes with the normal status and a close handshake, which waits briefly for the peer's close frame.
func (c *conn) Close() error {
	err := c.c.Close(websocket.StatusNormalClosure, "")
	if errors.Is(err, net.ErrClosed) || websocket.CloseStatus(err) != -1 {
		return nil
	}
	return err
}
