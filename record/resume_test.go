package record_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

// A suspended cast recording resumes in a new recorder on the same open file: the file reads as one continuous
// recording, a character split across the hand-over stays whole, and times keep counting from the start.
func TestSuspendAndResumeContinuesTheCast(t *testing.T) {
	dir := t.TempDir()
	r1 := record.New(record.Config{Dir: dir})
	if _, err := r1.Start(api.RecordingSpec{}, record.StartOptions{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	r1.Feed(api.Output{Data: []byte("before \xc3")})
	st, f := r1.Suspend()
	if f == nil || st.Active == nil {
		t.Fatal("nothing suspended")
	}
	r2 := record.New(record.Config{Dir: dir})
	if err := r2.Resume(st, f); err != nil {
		t.Fatalf("resume: %v", err)
	}
	r2.Feed(api.Output{Data: []byte("\xa9 after"), Time: time.Now().Add(time.Second)})
	if _, err := r2.Stop(api.RecordRequest); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(filepath.Join(dir, "record-1.cast"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	cr, err := record.NewCastReader(in)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var last time.Duration
	for {
		ev, err := cr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading the cast: %v", err)
		}
		text += ev.Data
		last = ev.Time
	}
	if text != "before é after" || last < time.Second {
		t.Fatalf("recording %q ending at %v", text, last)
	}
}

// A trace recording that cannot go on after a hand-over, because its state was lost or its file is not where the
// state says, ends in its file with a stop line, and its segment is reported.
func TestLostRecordingEndsInItsFile(t *testing.T) {
	for _, lost := range []string{"state", "position"} {
		t.Run(lost, func(t *testing.T) {
			dir := t.TempDir()
			r1 := record.New(record.Config{Dir: dir})
			if _, err := r1.Start(api.RecordingSpec{Format: api.RecordTrace}, record.StartOptions{Cols: 80, Rows: 24}); err != nil {
				t.Fatal(err)
			}
			r1.Feed(api.Output{Data: []byte("hello")})
			st, f := r1.Suspend()
			var segs []api.Segment
			r2 := record.New(record.Config{Dir: dir, OnSegment: func(s api.Segment) { segs = append(segs, s) }})
			if lost == "state" {
				r2.Abandon(f)
			} else {
				st.Active.Bytes++
				if err := r2.Resume(st, f); err == nil {
					t.Fatal("resume at the wrong position succeeded")
				}
			}
			path := filepath.Join(dir, "record-1.trace")
			if len(segs) != 1 || segs[0].Path != path || segs[0].Reason != api.RecordFailed {
				t.Fatalf("segments %+v", segs)
			}
			in, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			tr, err := record.NewTraceReader(in)
			if err != nil {
				t.Fatal(err)
			}
			var last record.TraceEvent
			for {
				ev, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("reading the trace: %v", err)
				}
				last = ev
			}
			if stop, ok := last.Frame.(record.Stopped); !ok || stop.Reason != api.RecordFailed {
				t.Fatalf("the trace ends with %+v", last)
			}
		})
	}
}
