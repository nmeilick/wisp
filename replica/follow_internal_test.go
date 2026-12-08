package replica

import (
	"context"
	"errors"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// An error answer while the picture waits for a redraw gives the stream up, so the replica attaches again instead
// of showing a frozen picture; on a healthy picture an error frame changes nothing.
func TestRefusedRedrawGivesStreamUp(t *testing.T) {
	refused := api.ErrorFrame{Error: api.Errorf(api.CodeLimit, "busy")}
	if err := (&follower{}).apply(context.Background(), refused); err != nil {
		t.Fatalf("error frame on a healthy picture: %v", err)
	}
	err := (&follower{broken: true}).apply(context.Background(), refused)
	if err == nil || errors.As(err, new(localError)) {
		t.Fatalf("error frame while waiting for a redraw: %v, want a stream error", err)
	}
}
