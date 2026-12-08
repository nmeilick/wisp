package holder

import (
	"context"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

type captureConn struct {
	stream.Conn
	sent []stream.Message
}

func (c *captureConn) WriteFrame(_ context.Context, m stream.Message) error {
	c.sent = append(c.sent, m)
	return nil
}

// TestCompatConnStripsUnknownMembers checks that an older holder, whose strict decoding refuses unknown members, gets
// acquire frames without require_no_boxes and colors and every other frame as written.
func TestCompatConnStripsUnknownMembers(t *testing.T) {
	c := &captureConn{}
	n := compatConn{Conn: c}
	colors := &api.Colors{Fg: api.RGB(1, 2, 3), Bg: api.RGB(4, 5, 6)}
	for _, f := range []api.Frame{api.Acquire{ID: 3, Force: true, RequireNoBoxes: true, Colors: colors},
		api.Mark{Label: "require_no_boxes"}} {
		m, err := stream.Encode(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.WriteFrame(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := stream.Decode(c.sent[0], api.ToServer)
	if err != nil || got != (api.Acquire{ID: 3, Force: true}) {
		t.Fatalf("acquire reached the holder as %#v (%v), raw %s", got, err, c.sent[0].Data)
	}
	if got, _ := stream.Decode(c.sent[1], api.ToServer); got != (api.Mark{Label: "require_no_boxes"}) {
		t.Fatalf("mark changed: %#v", got)
	}
}
