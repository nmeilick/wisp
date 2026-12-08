package record

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestTraceRoundTrip(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 123456789, time.UTC)
	at := func(d time.Duration) time.Time { return start.Add(d) }
	yes, code, exit := true, 0, 3
	frames := []TraceEvent{
		{0, api.Reset{Cols: 80, Rows: 24, AltScreen: true}},
		{0, api.Redraw{Data: []byte("\x1b[H\x1b[2Jprompt$ "), Time: at(0)}},
		{1, api.Output{Data: []byte("plain €"), Time: at(1)}},
		{2, api.Output{Data: []byte("raw \xff\xe2"), Time: at(2)}},
		{time.Millisecond, api.Input{Data: []byte("ls\r"), Time: at(time.Millisecond)}},
		{time.Second, api.Mode{HiddenInput: &yes, TTY: &api.TTY{Echo: false, Canonical: true}, Modes: api.Modes{Mouse: "any"}}},
		{time.Second + 1, Secret{Time: at(time.Second + 1)}},
		{2 * time.Second, api.Resized{Cols: 100, Rows: 30}},
		{3 * time.Second, api.Marked{Label: "here", Offset: 42, At: at(3 * time.Second), Source: api.MarkProgram}},
		{4 * time.Second, api.CommandMark{Phase: api.CommandStart, N: 7, Line: "make", Offset: 50, At: at(4 * time.Second)}},
		{5 * time.Second, api.CommandMark{Phase: api.CommandEnd, N: 7, Exit: &exit, Offset: 99, At: at(5 * time.Second)}},
		{5 * time.Second, api.CommandMark{Phase: api.CommandEnd, N: 8, Exit: &code, Offset: 99, At: at(5 * time.Second)}},
	}
	var buf bytes.Buffer
	tw, err := NewTrace(&buf, TraceHeader{Cols: 80, Rows: 24, Started: start, Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if err := tw.Frame(f.At, f.Frame); err != nil {
			t.Fatal(err)
		}
	}
	stop := Stopped{Reason: api.RecordEnded, Exit: &api.Exit{Signal: "SIGKILL", EndedBy: api.EndedBy("signal")}}
	if err := tw.Stop(6*time.Second, stop.Reason, stop.Exit); err != nil {
		t.Fatal(err)
	}
	frames = append(frames, TraceEvent{6 * time.Second, stop})

	tr, err := NewTraceReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if h := tr.Header(); h.Cols != 80 || h.Rows != 24 || !h.Started.Equal(start) || h.Name != "build" {
		t.Fatalf("header = %+v", h)
	}
	for i, want := range frames {
		got, err := tr.Next()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("event %d:\n got %#v\nwant %#v", i, got, want)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("after the last event: %v", err)
	}
}

func TestTraceSkipsUnknownEvents(t *testing.T) {
	in := `{"t":0,"ev":"start","version":2,"cols":10,"rows":5,"future":1}
{"t":0.5,"ev":"hologram","x":1}
{"t":1.000000001,"ev":"o","data":"x","extra":true}
`
	tr, err := NewTraceReader(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := tr.Next()
	if err != nil || ev.At != time.Second+1 || string(ev.Frame.(api.Output).Data) != "x" {
		t.Fatalf("event = %+v, %v", ev, err)
	}
}

func mustOutput(s string) api.Output { return api.Output{Data: []byte(s)} }

func markAt(label string) api.Marked { return api.Marked{Label: label} }
