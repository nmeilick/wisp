package record

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestCastGolden(t *testing.T) {
	var buf bytes.Buffer
	c, err := NewCast(&buf, Header{Width: 80, Height: 24, Timestamp: time.Unix(1700000000, 0),
		Env: map[string]string{"TERM": "xterm-256color"}})
	if err != nil {
		t.Fatal(err)
	}
	ms := time.Millisecond
	steps := []error{
		c.Output(0, []byte("$ echo \"hi\"\r\n")),
		c.Input(250*ms, []byte("\x1b[A\t")),
		c.Output(500*ms, []byte("bad:\xff split:\xe2\x82")), // the euro sign is split across two reads
		c.Output(600*ms, []byte("\xac!")),
		c.Resize(1500*ms, 100, 30),
		c.Marker(2*time.Second+123456*time.Microsecond, "build done"),
		c.Output(3*time.Second, []byte("\xf0\x9f")),
		c.Flush(4 * time.Second),
	}
	for i, err := range steps {
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	golden := filepath.Join("testdata", "golden.cast")
	if *update {
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("cast differs from %s:\n%s", golden, buf.Bytes())
	}
	if c.Bytes() != int64(buf.Len()) {
		t.Fatalf("Bytes() = %d, wrote %d", c.Bytes(), buf.Len())
	}
}

func TestCastRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	h := Header{Width: 120, Height: 40, Timestamp: time.Unix(1800000000, 0), IdleTimeLimit: 1500 * time.Millisecond,
		Command: "bash", Title: "t\"x", Env: map[string]string{"TERM": "xterm-256color", "SHELL": "/bin/bash"}}
	c, err := NewCast(&buf, h)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("€x\x00", maxChunk) // several lines, split mid-character
	_ = c.Output(time.Second, []byte(big))
	_ = c.Marker(2*time.Second, "m1")
	_ = c.Input(3*time.Second, []byte("ls\r"))
	_ = c.Resize(4*time.Second, 1000, 1)
	_ = c.Flush(5 * time.Second)

	r, err := NewCastReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Header()
	if got.Width != 120 || got.Height != 40 || !got.Timestamp.Equal(h.Timestamp) || got.IdleTimeLimit != h.IdleTimeLimit ||
		got.Command != "bash" || got.Title != h.Title || got.Env["SHELL"] != "/bin/bash" {
		t.Fatalf("header = %+v", got)
	}
	var out strings.Builder
	var codes []string
	for {
		ev, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if ev.Code == CodeOutput {
			out.WriteString(ev.Data)
			if ev.Time != time.Second {
				t.Fatalf("output time %v", ev.Time)
			}
			continue
		}
		codes = append(codes, ev.Code+":"+ev.Data)
		if ev.Code == CodeResize {
			if cols, rows, ok := ev.Size(); !ok || cols != 1000 || rows != 1 {
				t.Fatalf("size %d %d %v", cols, rows, ok)
			}
		}
	}
	if out.String() != big {
		t.Fatalf("output differs: %d bytes, want %d", out.Len(), len(big))
	}
	if strings.Join(codes, "|") != "m:m1|i:ls\r|r:1000x1" {
		t.Fatalf("events = %q", codes)
	}
}

func TestCastReaderTruncatedLastLine(t *testing.T) {
	in := "{\"version\":2,\"width\":80,\"height\":24}\n[0.1,\"o\",\"a\"]\n[0.2,\"o\",\"b"
	r, err := NewCastReader(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := r.Next(); err != nil || ev.Data != "a" {
		t.Fatalf("first = %+v, %v", ev, err)
	}
	if _, err := r.Next(); !errors.Is(err, ErrTruncated) {
		t.Fatalf("second err = %v, want ErrTruncated", err)
	}
}
