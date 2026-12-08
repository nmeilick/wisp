package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// scriptedSession answers Status and an attach whose frames are scripted; it keeps the options of the attach.
type scriptedSession struct {
	wisp.Session
	frames []api.Frame
	opts   api.AttachOptions
}

func (s *scriptedSession) Status(context.Context) (api.SessionInfo, error) {
	return api.SessionInfo{Name: "r"}, nil
}

func (s *scriptedSession) Attach(_ context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	s.opts = o
	return &scriptedAttach{frames: s.frames}, nil
}

type scriptedAttach struct {
	wisp.Attachment
	frames []api.Frame
}

func (a *scriptedAttach) Recv(context.Context) (api.Frame, error) {
	if len(a.frames) == 0 {
		return nil, io.EOF
	}
	f := a.frames[0]
	a.frames = a.frames[1:]
	return f, nil
}

func (a *scriptedAttach) Close(context.Context) error { return nil }

func TestRecordLiveRetainsAndMarksAGap(t *testing.T) {
	s := &scriptedSession{frames: []api.Frame{
		api.Reset{Cols: 80, Rows: 24}, api.Output{Data: []byte("before")},
		api.Gap{From: 6, To: 1000, Output: true}, api.Reset{Cols: 80, Rows: 24, Resync: true},
		api.Redraw{Data: []byte("after")}, api.End{Reason: api.EndExited},
	}}
	var out bytes.Buffer
	if err := liveRecord(context.Background(), s, &out, "cast", api.AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	if s.opts.OnSlow != api.OnSlowRetain {
		t.Fatalf("the live stream asked for on_slow %q", s.opts.OnSlow)
	}
	if c := out.String(); !strings.Contains(c, gapLabel) || !strings.Contains(c, "after") {
		t.Fatalf("the cast does not mark the gap: %s", c)
	}
	var cfg fileConfig
	if err := cfg.parse([]byte("[attach]\non_slow = \"retain\"\n")); err != nil {
		t.Fatalf("the config refuses retain: %v", err)
	}
}
