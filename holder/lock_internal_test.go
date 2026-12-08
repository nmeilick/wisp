package holder

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// A kept lock that does not decode never brings a session up open: the manager learns a lock without tokens, and
// the holder admits nobody but the manager's own code on a lock without tokens.
func TestDamagedLockFailsClosed(t *testing.T) {
	c := &Conn{id: "ses_x", log: slog.New(slog.DiscardHandler), welcome: proto.Welcome{Lock: &proto.Lock{
		Kind: "group", Name: "g", Revision: 7, Tokens: []proto.LockToken{{Role: api.RoleOwn, SHA256: "not a hash"}}}}}
	l := c.Lock()
	if l == nil || l.Object != access.Group("g") || len(l.Tokens) != 0 || l.Revision != 0 {
		t.Fatalf("damaged lock came back as %+v", l)
	}
	h := &Holder{lock: l}
	_, err := h.streamRole(proto.StreamOpen{Tokens: []string{"wtk_any"}})
	if !errors.Is(err, api.CodeUnauthorized) {
		t.Fatalf("stream on a lock without tokens: %v", err)
	}
	if _, err := h.streamRole(proto.StreamOpen{System: true}); err != nil {
		t.Fatalf("the manager's own stream: %v", err)
	}
}
