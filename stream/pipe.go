package stream

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"github.com/nmeilick/wisp/api"
)

// PipeOptions configure [NewPipe].
type PipeOptions struct {
	// MaxFrameBytes is the largest message in either direction; zero means api.DefaultLimits().MaxFrameBytes.
	MaxFrameBytes int64
}

// NewPipe returns a Conn that frames messages on a plain byte pipe: each message is a uvarint header holding the
// payload length shifted left by one, with the low bit set for binary messages, followed by the payload.
//
// The pipe has no deadlines of its own: when a call's context is canceled, the pipe is closed. NewPipe owns rwc and
// closes it in Close.
func NewPipe(rwc io.ReadWriteCloser, o PipeOptions) Conn {
	max := o.MaxFrameBytes
	if max <= 0 {
		max = api.DefaultLimits().MaxFrameBytes
	}
	return &pipe{rwc: rwc, r: bufio.NewReaderSize(rwc, 32<<10), max: max}
}

type pipe struct {
	rwc io.ReadWriteCloser
	r   *bufio.Reader
	max int64

	readErr error // sticky: a pipe that failed mid-message has lost its framing

	wmu sync.Mutex

	closeOnce sync.Once
	closeErr  error
}

// maxHeader is the longest valid header: a uvarint of 64 bits.
const maxHeader = binary.MaxVarintLen64

func (p *pipe) ReadFrame(ctx context.Context) (Message, error) {
	if p.readErr != nil {
		return Message{}, p.readErr
	}
	defer p.closeOnCancel(ctx)()
	m, err := p.read()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		p.readErr = err
	}
	return m, err
}

func (p *pipe) read() (Message, error) {
	h, err := binary.ReadUvarint(p.r)
	switch {
	case err == io.EOF:
		return Message{}, io.EOF
	case errors.Is(err, io.ErrUnexpectedEOF):
		return Message{}, io.ErrUnexpectedEOF
	case err != nil:
		return Message{}, fmt.Errorf("stream: bad frame header: %w", err)
	}
	n := h >> 1
	if n > uint64(p.max) {
		return Message{}, tooLarge(int64(min(n, 1<<62)), p.max)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(p.r, data); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return Message{}, err
	}
	return Message{Data: data, Binary: h&1 == 1}, nil
}

func (p *pipe) WriteFrame(ctx context.Context, m Message) error {
	if int64(len(m.Data)) > p.max {
		return tooLarge(int64(len(m.Data)), p.max)
	}
	h := uint64(len(m.Data)) << 1
	if m.Binary {
		h |= 1
	}
	var hdr [maxHeader]byte
	n := binary.PutUvarint(hdr[:], h)
	// Watch ctx before waiting for the lock, so a writer stuck ahead cannot make this call ignore its context.
	defer p.closeOnCancel(ctx)()
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	bufs := net.Buffers{hdr[:n], m.Data}
	if _, err := bufs.WriteTo(p.rwc); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

// closeOnCancel closes the pipe if ctx is canceled before the returned function runs.
func (p *pipe) closeOnCancel(ctx context.Context) func() {
	if ctx.Done() == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	return func() { stop() }
}

func (p *pipe) Close() error {
	p.closeOnce.Do(func() { p.closeErr = p.rwc.Close() })
	return p.closeErr
}

// Pair returns two connected in-memory Conns: what one end writes, the other reads, in order. Each direction
// buffers up to buffer messages before writes block. Closing one end makes the other end read io.EOF once it has
// read what was already written. Pair is useful for in-process transports and for tests.
func Pair(buffer int) (Conn, Conn) {
	ab := make(chan Message, buffer)
	ba := make(chan Message, buffer)
	a := &pairEnd{in: ba, out: ab, closed: make(chan struct{})}
	b := &pairEnd{in: ab, out: ba, closed: make(chan struct{})}
	a.peer, b.peer = b, a
	return a, b
}

type pairEnd struct {
	in     <-chan Message
	out    chan<- Message
	closed chan struct{}
	once   sync.Once
	peer   *pairEnd
}

func (p *pairEnd) ReadFrame(ctx context.Context) (Message, error) {
	select {
	case m := <-p.in:
		return m, nil
	default:
	}
	select {
	case m := <-p.in:
		return m, nil
	case <-p.closed:
		return Message{}, ErrClosed
	case <-p.peer.closed:
		select {
		case m := <-p.in:
			return m, nil
		default:
			return Message{}, io.EOF
		}
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

func (p *pairEnd) WriteFrame(ctx context.Context, m Message) error {
	m.Data = append([]byte(nil), m.Data...)
	select {
	case <-p.closed:
		return ErrClosed
	case <-p.peer.closed:
		return io.ErrClosedPipe
	default:
	}
	select {
	case p.out <- m:
		return nil
	case <-p.closed:
		return ErrClosed
	case <-p.peer.closed:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pairEnd) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}
