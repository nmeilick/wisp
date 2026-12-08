package persist

import (
	"context"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// FuzzDecode reads damaged saved-session files as Restore does, and renders the picture of those that decode.
func FuzzDecode(f *testing.F) {
	r := &record{meta: meta{Saved: time.Unix(1, 0).UTC(), Cols: 10, Rows: 3, Seq: 7, Offset: 9, History: 1,
		Info: api.SessionInfo{ID: "_saaaaaaaaaaaaaaab", Number: 2,
			Process: &api.ProcessInfo{State: api.StateEnded, Argv: []string{"sh"}}},
		Commands: []api.Command{{Line: "ls"}}, Alerts: []api.Alert{{Name: "a", When: api.Condition{Text: "x"}}}},
		Redraw: []byte("hi\r\n\x1b[31mred")}
	data, err := encode(r)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := decode(data)
		if err != nil {
			return
		}
		s, err := newSession(data, r, api.DefaultLimits())
		if err != nil {
			return
		}
		if _, err := s.Status(context.Background()); err != nil {
			t.Fatalf("status of a decoded session: %v", err)
		}
		_, _ = s.Screen(context.Background(), api.ViewSpec{Scrollback: true})
	})
}
