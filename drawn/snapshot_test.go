package drawn

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestSnapshotDrawsTheViewOnceWithoutWriting(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "build", Cols: 30, Rows: 8})
	b.print("hello from the program\r\n")
	scr, err := Snapshot(ctxT(t), f.svc, Options{Session: "build"}, 50, 12, api.ViewSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scr.Text, "hello from the program") || scr.Cols != 50 || scr.Rows != 12 {
		t.Fatalf("snapshot %dx%d:\n%s", scr.Cols, scr.Rows, scr.Text)
	}
	in, err := b.sess.Status(ctxT(t))
	if err != nil || in.Terminal.Cols != 30 || in.Clients.Writer != nil {
		t.Fatalf("the snapshot changed the session: %+v %v", in.Terminal, err)
	}
}

func TestSnapshotOfAnEndedSessionReturns(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "done", Cols: 30, Rows: 8})
	b.print("last words\r\n")
	b.exit(0)
	ctx, cancel := context.WithTimeout(ctxT(t), 10*time.Second)
	defer cancel()
	scr, err := Snapshot(ctx, f.svc, Options{Session: "done"}, 40, 10, api.ViewSpec{})
	if ctx.Err() != nil {
		t.Fatal("Snapshot hung on a session that ended")
	}
	if err == nil {
		t.Fatalf("a snapshot of a view that ended by itself returned a picture:\n%s", scr.Text)
	}
}
