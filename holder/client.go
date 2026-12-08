package holder

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// The manager's side of the holder protocol.

// ErrFenced reports that a manager with a higher epoch took the holder over: the manager that sees it lost the
// realm and should exit.
var ErrFenced = errors.New("holder: fenced by a newer manager")

// ErrDetached reports a control connection that the manager detached on purpose.
var ErrDetached = errors.New("holder: detached")

// RejectError is a holder's refusal of a hello or stream open.
type RejectError struct {
	Reason  string
	Message string
	// Epoch is the holder's highest accepted epoch.
	Epoch uint64
}

func (e *RejectError) Error() string {
	return fmt.Sprintf("holder: refused (%s): %s", e.Reason, e.Message)
}

// connectTimeout bounds reading a holder's info.
const connectTimeout = 10 * time.Second

// Pending is a connection to a holder that has described itself but is not adopted yet. A manager connects to every
// holder first, picks an epoch above every Info.Epoch, and then adopts each.
type Pending struct {
	rv   Rendezvous
	id   api.ID
	c    stream.Conn
	info proto.Info
}

// Connect dials a holder and reads its info. A socket without a holder fails with ErrStale.
func (r Rendezvous) Connect(ctx context.Context, id api.ID) (*Pending, error) {
	nc, err := r.Dial(ctx, id)
	if err != nil {
		return nil, err
	}
	c := stream.NewPipe(nc, stream.PipeOptions{MaxFrameBytes: proto.MaxFrameBytes})
	rctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	f, err := recvFrame(rctx, c)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("holder %s: reading its info: %w", id, err)
	}
	info, ok := f.(proto.Info)
	if !ok {
		c.Close()
		return nil, fmt.Errorf("holder %s: expected info, got %s", id, f.FrameType())
	}
	if info.ID != id {
		c.Close()
		return nil, fmt.Errorf("holder %s: endpoint answers as %s", id, info.ID)
	}
	return &Pending{rv: r, id: id, c: c, info: info}, nil
}

// ConnectAll connects to every holder of the realm. Endpoints without a holder are returned as stale, for the lock
// holder to remove; holders that fail otherwise are skipped and reported in errs.
func (r Rendezvous) ConnectAll(ctx context.Context) (pending []*Pending, stale []api.ID, errs []error) {
	ids, err := r.List()
	if err != nil {
		return nil, nil, []error{err}
	}
	// Connect to several holders at a time, so a realm with many sessions is not waited for one by one; the
	// results keep the listing's order.
	ps, es := make([]*Pending, len(ids)), make([]error, len(ids))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(len(ids), connectParallel) {
		wg.Go(func() {
			for i := range work {
				ps[i], es[i] = r.Connect(ctx, ids[i])
			}
		})
	}
	for i := range ids {
		work <- i
	}
	close(work)
	wg.Wait()
	for i, id := range ids {
		switch err := es[i]; {
		case errors.Is(err, ErrStale):
			stale = append(stale, id)
		case err != nil:
			errs = append(errs, err)
		default:
			pending = append(pending, ps[i])
		}
	}
	return pending, stale, errs
}

// connectParallel bounds the holders ConnectAll connects to at a time.
const connectParallel = 16

// Info returns the holder's description.
func (p *Pending) Info() proto.Info { return p.info }

// Close drops the connection without adopting the holder.
func (p *Pending) Close() error { return p.c.Close() }

// Handlers receive what a holder sends on its control connection. Each runs on the connection's reader goroutine
// and is acknowledged when it returns: output and gaps by offset, events by number, the exit by its start time. So
// a manager that crashes inside a handler gets the same frames again from its successor (at-least-once delivery).
// Nil handlers ignore their frames, which are still acknowledged.
type Handlers struct {
	// Output receives raw program output starting at offset off. Offsets are contiguous across Output and Gap.
	Output func(off uint64, data []byte)
	// Gap reports output in [from, to) that fell out of the holder's ring before it was delivered.
	Gap func(from, to uint64)
	// Event receives one journal entry.
	Event func(e proto.Event)
	// Missed reports journal entries that fell out before delivery; refresh the session object instead.
	Missed func(count uint64)
	// Exit reports the end of the program, after all its output.
	Exit func(e proto.Exit)
	// Closed reports the end of the control connection: ErrFenced, ErrDetached, or the transport error when the
	// holder went away. It is not called for the reconnect inside Upgrade.
	Closed func(err error)
}

// AdoptOptions configure Pending.Adopt.
type AdoptOptions struct {
	// Epoch must be above every epoch the holder accepted (Info.Epoch), or equal to it for a manager that
	// reconnects.
	Epoch uint64
	// Output asks for the holder's raw output, from its acknowledged offset or from Resume.
	Output bool
	Resume *uint64
	// Window is how much unacknowledged output the holder may send; zero means proto.DefaultWindow.
	Window int64
	// NoStateStore declines keeping holder state across self-upgrades. Holders then pass it through a memfd or an
	// unlinked file, or refuse to upgrade when Params.NoDiskState is set.
	NoStateStore bool
	// Version is the manager's version, for the holder's logs.
	Version  string
	Handlers Handlers
	Logger   *slog.Logger
	// Limits apply to streams opened through the session; zero means api.DefaultLimits.
	Limits api.Limits
	// Admit, when set, decides whether a stream of the holder's session may open, for limits across sessions
	// (see session.Config.Admit). It returns a release function, called when the stream ends or the connection to
	// the holder ends, or an *api.Error of class limit. It runs on the connection's reader and must not block. A
	// holder that reconnects reports the streams that are already open; AdmitOpen counts them, or, when it is nil,
	// Admit is called for them too and its error is ignored.
	Admit func(kind api.StreamKind, role api.AttachRole) (release func(), err error)
	// AdmitOpen counts a stream that is already open, even beyond the limits Admit enforces, so streams that open
	// later are refused until enough of them ended. It must not block.
	AdmitOpen func(kind api.StreamKind, role api.AttachRole) (release func())
}

// Adopt makes the connection the holder's control connection.
func (p *Pending) Adopt(ctx context.Context, o AdoptOptions) (*Conn, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	c := &Conn{rv: p.rv, id: p.id, opts: o, log: o.Logger.With("session", string(p.id)), info: p.info,
		done: make(chan struct{})}
	l, w, err := c.handshake(ctx, p.c, p.info, o.Resume)
	if err != nil {
		p.c.Close()
		return nil, err
	}
	c.welcome = w
	c.link = l
	go l.readLoop()
	return c, nil
}

// Conn is a manager's control connection to one holder. It survives the holder's self-upgrade (see Upgrade).
type Conn struct {
	rv   Rendezvous
	id   api.ID
	opts AdoptOptions
	log  *slog.Logger

	mu        sync.Mutex
	link      *link
	info      proto.Info
	welcome   proto.Welcome
	state     []byte
	upgrading bool
	closed    bool
	err       error
	done      chan struct{}

	nextID atomic.Uint64
}

// ID returns the session's ID.
func (c *Conn) ID() api.ID { return c.id }

// Info returns the holder's description as of the latest connection.
func (c *Conn) Info() proto.Info {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// Welcome returns the holder's welcome on the latest connection.
func (c *Conn) Welcome() proto.Welcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.welcome
}

// Epoch returns the connection's epoch.
func (c *Conn) Epoch() uint64 { return c.opts.Epoch }

// Done is closed when the connection ended for good; Err says why.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil while it is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// handshake says hello on c and serves state requests until the welcome. resume is the hello's resume offset.
func (c *Conn) handshake(ctx context.Context, sc stream.Conn, info proto.Info, resume *uint64) (*link, proto.Welcome, error) {
	ver := min(proto.Version, info.ProtoMax)
	if ver < max(proto.MinVersion, info.ProtoMin) {
		return nil, proto.Welcome{}, &RejectError{Reason: proto.RejectProtocol,
			Message: fmt.Sprintf("holder speaks [%d, %d], manager [%d, %d]", info.ProtoMin, info.ProtoMax,
				proto.MinVersion, proto.Version)}
	}
	hl := proto.Hello{Proto: ver, Epoch: c.opts.Epoch, Output: c.opts.Output, Resume: resume,
		Window: c.opts.Window, Version: c.opts.Version}
	if !c.opts.NoStateStore {
		hl.Features = append(hl.Features, proto.FeatureStateStore)
	}
	if c.opts.Admit != nil {
		hl.Features = append(hl.Features, proto.FeatureAdmit)
	}
	if err := sendFrame(ctx, sc, hl); err != nil {
		return nil, proto.Welcome{}, err
	}
	for {
		f, err := recvFrame(ctx, sc)
		if err != nil {
			return nil, proto.Welcome{}, err
		}
		switch f := f.(type) {
		case proto.Welcome:
			c.mu.Lock()
			c.info = info
			c.mu.Unlock()
			return &link{conn: c, c: sc, calls: map[uint64]chan proto.Reply{}, closed: make(chan struct{}),
				admitted: map[uint64]func(){}, released: map[uint64]bool{}}, f, nil
		case proto.Reject:
			return nil, proto.Welcome{}, &RejectError{Reason: f.Reason, Message: f.Message, Epoch: f.Epoch}
		case proto.NeedState:
			c.mu.Lock()
			state := c.state
			c.mu.Unlock()
			if err := sendState(ctx, sc, state); err != nil {
				return nil, proto.Welcome{}, err
			}
		}
	}
}

// sendState answers a state request: the kept state in chunks, or NoState.
func sendState(ctx context.Context, sc stream.Conn, state []byte) error {
	if state == nil {
		return sendFrame(ctx, sc, proto.NoState{})
	}
	for off := 0; off < len(state); off += proto.ChunkBytes {
		if err := sendFrame(ctx, sc, proto.StateChunk{Data: state[off:min(len(state), off+proto.ChunkBytes)]}); err != nil {
			return err
		}
	}
	return sendFrame(ctx, sc, proto.StateEnd{Size: int64(len(state)), Sum: stateSum(state)})
}

func (c *Conn) current() (*link, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, c.endErr()
	}
	return c.link, nil
}

func (c *Conn) endErr() error {
	return api.Errorf(api.CodeUnavailable, "the holder of %s is not connected: %v", c.id, c.err)
}

// linkDown handles the end of a link.
func (c *Conn) linkDown(l *link, err error) {
	c.mu.Lock()
	if c.link != l || c.upgrading || c.closed {
		c.mu.Unlock()
		return
	}
	c.finishLocked(err)
	h := c.opts.Handlers.Closed
	c.mu.Unlock()
	if h != nil {
		h(err)
	}
}

func (c *Conn) finishLocked(err error) {
	if c.closed {
		return
	}
	c.closed = true
	c.err = err
	close(c.done)
}

// Detach ends the control connection on purpose: the holder keeps running and waits for a new manager.
func (c *Conn) Detach(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return nil
	}
	err = sendFrame(ctx, l.c, proto.Detach{})
	c.mu.Lock()
	c.finishLocked(ErrDetached)
	c.mu.Unlock()
	l.c.Close()
	return err
}

// Close drops the control connection without a detach, as a crash would.
func (c *Conn) Close() error {
	c.mu.Lock()
	l := c.link
	c.finishLocked(errConnClosed)
	c.mu.Unlock()
	if l != nil {
		l.c.Close()
	}
	return nil
}

var errConnClosed = errors.New("holder: connection closed")

// Call sends a call and decodes its result into res (which may be nil). Canceling ctx cancels the call in the
// holder.
func (c *Conn) Call(ctx context.Context, method string, args, res any) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	return l.call(ctx, method, args, res)
}

// Stream opens a connection that carries one public stream of the session, for the principal WithCredential put
// into ctx. The caller sends the api.Open frame next (stream.Dial does) or writes it and relays the connection with
// stream.Relay.
func (c *Conn) Stream(ctx context.Context) (stream.Conn, error) {
	p, err := c.rv.Connect(ctx, c.id)
	if err != nil {
		return nil, err
	}
	ver := min(proto.Version, p.info.ProtoMax)
	cred := credentialOf(ctx)
	so := proto.StreamOpen{Proto: ver, Epoch: c.opts.Epoch, Role: cred.Role, Tokens: cred.Tokens, System: cred.System}
	if err := sendFrame(ctx, p.c, so); err != nil {
		p.c.Close()
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	f, err := recvFrame(rctx, p.c)
	if err != nil {
		p.c.Close()
		return nil, err
	}
	switch f := f.(type) {
	case proto.StreamOpen:
		return p.c, nil
	case proto.Reject:
		p.c.Close()
		return nil, &RejectError{Reason: f.Reason, Message: f.Message, Epoch: f.Epoch}
	}
	p.c.Close()
	return nil, fmt.Errorf("holder %s: unexpected %s", c.id, f.FrameType())
}

// upgradeReconnect bounds how long Upgrade waits for the new image.
const upgradeReconnect = time.Minute

// upgradeExecWait bounds how long a canceled Upgrade that already holds the state waits for the holder's exec.
const upgradeExecWait = 30 * time.Second

// Upgrade asks the holder to replace its code with the binary at path (Linux and macOS), which the manager chose and
// verified. The holder starts the binary as a canary on a copy of its state, hands its state to this manager,
// execs, and restores; Upgrade then reconnects and returns the outcome. When the new code fails to restore, the
// holder returns to its previous binary by itself and the result reports Fallback. An error means the upgrade did
// not happen and the old code keeps serving, or the holder was lost.
func (c *Conn) Upgrade(ctx context.Context, path string) (proto.UpgradeResult, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return proto.UpgradeResult{}, c.endErr()
	}
	if c.upgrading {
		c.mu.Unlock()
		return proto.UpgradeResult{}, api.Errorf(api.CodeBusy, "an upgrade of %s is running", c.id)
	}
	c.upgrading = true
	c.state = nil
	l := c.link
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.upgrading = false
		c.state = nil
		closed := c.link != nil && isClosed(c.link.closed)
		c.mu.Unlock()
		if closed {
			c.linkDown(c.link, c.link.err)
		}
	}()

	err := l.call(ctx, proto.MethodUpgrade, proto.UpgradeArgs{Path: path}, nil)
	if err == nil {
		return proto.UpgradeResult{}, errors.New("holder: upgrade answered without exec")
	}
	c.mu.Lock()
	stored := c.state != nil
	c.mu.Unlock()
	if isClosed(l.closed) && errors.Is(l.err, ErrFenced) {
		return proto.UpgradeResult{}, c.lost(ErrFenced)
	}
	if !isClosed(l.closed) {
		// An error reply means the upgrade did not happen and the old code serves on. Only a caller that gave up
		// after the state reached it waits for the exec.
		if !stored || ctx.Err() == nil {
			return proto.UpgradeResult{}, err
		}
		select {
		case <-l.closed:
		case <-time.After(upgradeExecWait):
			return proto.UpgradeResult{}, err
		}
	}
	// The holder execed (or died), or is about to with its state in our hands: reconnect to the new image and give
	// it its state. Once the state is here, the caller's context no longer stops this, or the state would be lost.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), upgradeReconnect)
	defer cancel()
	for {
		res, err := c.reconnect(rctx)
		if err == nil {
			return res, nil
		}
		var rej *RejectError
		if errors.Is(err, errConnClosed) || errors.As(err, &rej) && rej.Reason != proto.RejectBusy ||
			errors.Is(err, ErrStale) || errors.Is(err, os.ErrNotExist) || rctx.Err() != nil {
			return proto.UpgradeResult{}, fmt.Errorf("holder %s: lost during the upgrade: %w", c.id, c.lost(err))
		}
		select {
		case <-rctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lost ends the connection for good with err and reports it to the Closed handler, unless it already ended.
func (c *Conn) lost(err error) error {
	c.mu.Lock()
	if c.closed {
		err = c.err
		c.mu.Unlock()
		return err
	}
	c.finishLocked(err)
	h := c.opts.Handlers.Closed
	c.mu.Unlock()
	if h != nil {
		h(err)
	}
	return err
}

func (c *Conn) reconnect(ctx context.Context) (proto.UpgradeResult, error) {
	if c.isClosed() {
		return proto.UpgradeResult{}, errConnClosed
	}
	p, err := c.rv.Connect(ctx, c.id)
	if err != nil {
		return proto.UpgradeResult{}, err
	}
	hctx, cancel := context.WithTimeout(ctx, restoreWait+10*time.Second)
	defer cancel()
	// No resume offset: the holder resumes from what it knows was acknowledged.
	l, w, err := c.handshake(hctx, p.c, p.info, nil)
	if err != nil {
		p.c.Close()
		return proto.UpgradeResult{}, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		p.c.Close()
		return proto.UpgradeResult{}, errConnClosed
	}
	c.link = l
	c.welcome = w
	c.mu.Unlock()
	go l.readLoop()
	if w.Upgrade == nil {
		return proto.UpgradeResult{}, nil
	}
	return *w.Upgrade, nil
}

func (c *Conn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// link is one transport connection of a Conn.
type link struct {
	conn *Conn
	c    stream.Conn

	mu     sync.Mutex
	calls  map[uint64]chan proto.Reply
	closed chan struct{}
	err    error

	state bytes.Buffer
	// admitted holds the release functions of the streams the manager admitted on this link; the reader owns it.
	admitted map[uint64]func()
	released map[uint64]bool // ended streams: a late open report of one must not count it
}

func (l *link) call(ctx context.Context, method string, args, res any) error {
	var raw jsontext.Value
	if args != nil {
		b, err := api.Encode(args)
		if err != nil {
			return err
		}
		raw = b
	}
	id := l.conn.nextID.Add(1)
	ch := make(chan proto.Reply, 1)
	l.mu.Lock()
	if isClosed(l.closed) {
		l.mu.Unlock()
		return l.conn.endErr()
	}
	l.calls[id] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.calls, id)
		l.mu.Unlock()
	}()
	if err := sendFrame(context.WithoutCancel(ctx), l.c, proto.Call{ID: id, Method: method, Args: raw}); err != nil {
		return api.Errorf(api.CodeUnavailable, "the holder of %s is not reachable: %v", l.conn.id, err)
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return r.Error
		}
		if res != nil && len(r.Result) > 0 {
			return api.DecodeLenient(r.Result, res)
		}
		return nil
	case <-ctx.Done():
		sendFrame(context.Background(), l.c, proto.Cancel{ID: id})
		return ctx.Err()
	case <-l.closed:
		// The reply may have arrived together with the end of the connection (a remove, an upgrade).
		select {
		case r := <-ch:
			if r.Error != nil {
				return r.Error
			}
			if res != nil && len(r.Result) > 0 {
				return api.DecodeLenient(r.Result, res)
			}
			return nil
		default:
		}
		return api.Errorf(api.CodeUnavailable, "the holder of %s went away during %s", l.conn.id, method)
	}
}

func (l *link) readLoop() {
	err := l.read()
	for _, release := range l.admitted {
		release()
	}
	l.admitted = nil
	l.mu.Lock()
	l.err = err
	close(l.closed)
	l.mu.Unlock()
	l.c.Close()
	l.conn.linkDown(l, err)
}

func (l *link) read() error {
	h := l.conn.opts.Handlers
	ctx := context.Background()
	var sendErr error
	for {
		f, err := recvFrame(ctx, l.c)
		if err != nil {
			if sendErr != nil && errors.Is(err, io.EOF) {
				return sendErr
			}
			return err
		}
		switch f := f.(type) {
		case proto.Output:
			if h.Output != nil {
				h.Output(f.Offset, f.Data)
			}
			err = sendFrame(ctx, l.c, proto.Ack{Output: f.Offset + uint64(len(f.Data))})
		case proto.Gap:
			if h.Gap != nil {
				h.Gap(f.From, f.To)
			}
			err = sendFrame(ctx, l.c, proto.Ack{Output: f.To})
		case proto.Event:
			if h.Event != nil {
				h.Event(f)
			}
			err = sendFrame(ctx, l.c, proto.Ack{Events: f.N})
		case proto.Missed:
			if h.Missed != nil {
				h.Missed(f.Count)
			}
			err = sendFrame(ctx, l.c, proto.Ack{Events: f.Through})
		case proto.Exit:
			if h.Exit != nil {
				h.Exit(f)
			}
			err = sendFrame(ctx, l.c, proto.ExitAck{Started: f.Started})
		case proto.Reply:
			l.mu.Lock()
			ch := l.calls[f.ID]
			l.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		case proto.StateChunk:
			err = collectState(&l.state, f.Data, proto.MaxStateBytes)
		case proto.StateEnd:
			data := append([]byte(nil), l.state.Bytes()...)
			l.state.Reset()
			if int64(len(data)) != f.Size || stateSum(data) != f.Sum {
				return fmt.Errorf("%w: transfer of %d bytes does not match", errDamaged, len(data))
			}
			l.conn.mu.Lock()
			l.conn.state = data
			l.conn.mu.Unlock()
			err = sendFrame(ctx, l.c, proto.StateStored{Size: f.Size, Sum: f.Sum})
		case proto.Admit:
			err = l.admit(ctx, f)
		case proto.Release:
			l.release(f.ID)
		case proto.Fenced:
			return ErrFenced
		}
		// A holder that ends after its last frames (a remove's reply, say) makes the answers to the frames before
		// them fail; reading on delivers those frames before the end of the connection.
		if err != nil && sendErr == nil {
			sendErr = err
		}
	}
}

// maxReleased bounds the ended streams a link remembers; a late open report arrives right after the welcome, so
// only recent ones matter.
const maxReleased = 1024

// release gives back a stream's admission when the holder reports it ended, and remembers that it ended.
func (l *link) release(id uint64) {
	if release := l.admitted[id]; release != nil {
		delete(l.admitted, id)
		release()
	}
	if len(l.released) >= maxReleased {
		clear(l.released)
	}
	l.released[id] = true
}

// admit answers a holder's admission request with the manager's Admit.
func (l *link) admit(ctx context.Context, a proto.Admit) error {
	admit := l.conn.opts.Admit
	if admit == nil {
		if a.Existing {
			return nil
		}
		return sendFrame(ctx, l.c, proto.Admitted{ID: a.ID})
	}
	if a.Existing && l.released[a.ID] {
		delete(l.released, a.ID)
		return nil
	}
	if _, ok := l.admitted[a.ID]; ok {
		// Reported both as new and as existing around the welcome: count it once.
		if a.Existing {
			return nil
		}
		return sendFrame(ctx, l.c, proto.Admitted{ID: a.ID})
	}
	var release func()
	var err error
	if a.Existing && l.conn.opts.AdmitOpen != nil {
		release = l.conn.opts.AdmitOpen(a.Kind, a.Role)
	} else {
		release, err = admit(a.Kind, a.Role)
	}
	if err == nil && release != nil {
		l.admitted[a.ID] = release
	}
	if a.Existing {
		return nil
	}
	reply := proto.Admitted{ID: a.ID}
	if err != nil {
		reply.Error = api.AsError(err)
	}
	return sendFrame(ctx, l.c, reply)
}

func sendFrame(ctx context.Context, c stream.Conn, f proto.Frame) error {
	m, err := proto.Encode(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return c.WriteFrame(ctx, m)
}

func recvFrame(ctx context.Context, c stream.Conn) (proto.Frame, error) {
	m, err := c.ReadFrame(ctx)
	if err != nil {
		return nil, err
	}
	return proto.Decode(m)
}
