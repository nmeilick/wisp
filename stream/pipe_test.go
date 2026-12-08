package stream

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/nmeilick/wisp/api"
)

func TestPipeRoundTrip(t *testing.T) {
	ctx := testCtx(t)
	a, b := net.Pipe()
	ca, cb := NewPipe(a, PipeOptions{}), NewPipe(b, PipeOptions{})
	defer ca.Close()
	defer cb.Close()
	msgs := []Message{
		{Data: []byte(`{"type":"ping","id":1}`)},
		{Data: []byte{api.KindOutput, 'x'}, Binary: true},
		{Data: []byte{}},
		{Data: bytes.Repeat([]byte{0xab}, 70000), Binary: true},
	}
	go func() {
		for _, m := range msgs {
			if err := ca.WriteFrame(ctx, m); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
		ca.Close()
	}()
	for i, w := range msgs {
		m, err := cb.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if m.Binary != w.Binary || !bytes.Equal(m.Data, w.Data) {
			t.Fatalf("message %d: got binary=%v len %d, want binary=%v len %d", i, m.Binary, len(m.Data), w.Binary, len(w.Data))
		}
	}
	if _, err := cb.ReadFrame(ctx); err != io.EOF {
		t.Fatalf("after the last message: %v, want io.EOF", err)
	}
}

func TestPipeLimits(t *testing.T) {
	ctx := testCtx(t)
	var out bytes.Buffer
	w := NewPipe(rwc{Writer: &out}, PipeOptions{MaxFrameBytes: 8})
	if err := w.WriteFrame(ctx, Message{Data: make([]byte, 9)}); !errors.Is(err, &api.Error{Code: api.CodeTooLarge}) {
		t.Fatalf("oversize write: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("an oversize write wrote %d bytes", out.Len())
	}

	read := func(in []byte) error {
		_, err := NewPipe(rwc{Reader: bytes.NewReader(in)}, PipeOptions{MaxFrameBytes: 8}).ReadFrame(ctx)
		return err
	}
	cases := []struct {
		name string
		in   []byte
		want func(error) bool
	}{
		{"clean eof", nil, func(err error) bool { return err == io.EOF }},
		{"oversize", []byte{9 << 1}, func(err error) bool { return errors.Is(err, &api.Error{Code: api.CodeTooLarge}) }},
		{"truncated header", []byte{0x80}, func(err error) bool { return err == io.ErrUnexpectedEOF }},
		{"truncated payload", []byte{4 << 1, 'a'}, func(err error) bool { return err == io.ErrUnexpectedEOF }},
		{"bad varint", bytes.Repeat([]byte{0xff}, 11), func(err error) bool {
			return err != nil && err != io.EOF && err != io.ErrUnexpectedEOF
		}},
	}
	for _, c := range cases {
		if err := read(c.in); !c.want(err) {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
}

func FuzzPipeRead(f *testing.F) {
	f.Add([]byte{4, 'a', 'b', 5, 0x01, 'x', 'y'})
	f.Add([]byte{0x80, 0x80, 0x01})
	f.Add(bytes.Repeat([]byte{0xff}, 12))
	const max = 64
	f.Fuzz(func(t *testing.T, in []byte) {
		ctx := testCtx(t)
		c := NewPipe(rwc{Reader: bytes.NewReader(in)}, PipeOptions{MaxFrameBytes: max})
		for {
			m, err := c.ReadFrame(ctx)
			if err != nil {
				return
			}
			if len(m.Data) > max {
				t.Fatalf("read %d bytes past the limit of %d", len(m.Data), max)
			}
			var buf bytes.Buffer
			if err := NewPipe(rwc{Writer: &buf}, PipeOptions{MaxFrameBytes: max}).WriteFrame(ctx, m); err != nil {
				t.Fatalf("re-encoding: %v", err)
			}
			back, err := NewPipe(rwc{Reader: &buf}, PipeOptions{MaxFrameBytes: max}).ReadFrame(ctx)
			if err != nil || back.Binary != m.Binary || !bytes.Equal(back.Data, m.Data) {
				t.Fatalf("round trip changed the message: %v", err)
			}
		}
	})
}
