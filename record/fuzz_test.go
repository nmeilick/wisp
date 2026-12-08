package record

import (
	"bytes"
	"context"
	"io"
	"testing"
)

func FuzzCastReader(f *testing.F) {
	f.Add([]byte(playCast))
	f.Add([]byte("{\"version\":2,\"width\":1,\"height\":1}\n[1e308,\"o\",\"x\"]\n[0,\"r\",\"0x9\"]\n[-1,1,2]"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := NewCastReader(bytes.NewReader(data))
		if err != nil {
			return
		}
		for range 10000 {
			ev, err := r.Next()
			if err != nil {
				return
			}
			if ev.Time < 0 {
				t.Fatalf("negative time %v", ev.Time)
			}
			ev.Size()
		}
	})
}

func FuzzTraceReader(f *testing.F) {
	var buf bytes.Buffer
	tw, _ := NewTrace(&buf, TraceHeader{Cols: 80, Rows: 24})
	_ = tw.Frame(1, mustOutput("x\xff"))
	_ = tw.Frame(2, markAt("m"))
	_ = tw.Stop(3, "ended", nil)
	f.Add(buf.Bytes())
	f.Add([]byte("{\"t\":0,\"ev\":\"start\",\"version\":1,\"cols\":1,\"rows\":1}\n{\"t\":1e400,\"ev\":\"o\"}\n{\"t\":\"x\",\"ev\":\"mode\"}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := NewTraceReader(bytes.NewReader(data))
		if err != nil {
			return
		}
		for range 10000 {
			ev, err := r.Next()
			if err != nil {
				return
			}
			if ev.At < 0 || ev.Frame == nil {
				t.Fatalf("event %+v", ev)
			}
		}
	})
}

func FuzzPlay(f *testing.F) {
	f.Add([]byte(playCast))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = Play(context.Background(), bytes.NewReader(data), io.Discard, PlayOptions{Clock: newFakeClock(), StartAtMark: "m"})
	})
}
