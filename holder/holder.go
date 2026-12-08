package holder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/stream"
)

// Config configures a holder.
type Config struct {
	Params
	// Factory creates the hosted session; nil means SessionFactory.
	Factory Factory
	// Version is the host's software version, reported to managers and kept across self-upgrades.
	Version string
	Logger  *slog.Logger
	// Ready, when set, is called once: after the endpoint is published and the session started (err nil), or with
	// the error that stopped the start.
	Ready func(info proto.Info, err error)
	// Terminate, when set and closed, stops the program with end cause shutdown (a SIGTERM to the holder). The
	// holder then hands the exit over as usual.
	Terminate <-chan struct{}

	// signals is the signal handling Main set up, carried across self-upgrades.
	signals *signals
}

// Timeouts of the protocol.
const (
	// firstFrameTimeout bounds the wait for a new connection's hello or stream open.
	firstFrameTimeout = 10 * time.Second
	// writeTimeout bounds each write to a manager; a manager that accepts nothing for this long is dropped.
	writeTimeout = time.Minute
	// fenceTimeout bounds telling a replaced manager that it was fenced.
	fenceTimeout = 10 * time.Second
	// removeLinger is how long a removed session's holder waits for the manager to acknowledge the removal.
	removeLinger = 2 * time.Second
	// journalSize is how many events the journal keeps for a manager that is away.
	journalSize = 4096
)

// Holder runs one session for a manager. Create it with Run.
type Holder struct {
	cfg  Config
	log  *slog.Logger
	rv   Rendezvous
	ln   Listener
	ring *Ring
	host Host

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	epoch     uint64
	ctl       *ctlConn
	streams   map[*streamConn]struct{}
	outAcked  uint64
	jr        journal
	evAcked   uint64
	exit      *proto.Exit
	exitAcked bool
	ended     bool
	removed   bool
	lastSeen  time.Time
	upgrading bool
	// frozen is set from the host's freeze to the exec: calls that would change the session are refused, because
	// the new image would not see their effect.
	frozen    bool
	restoring bool
	// stopPending records a SIGTERM that arrived while the session was being restored or upgraded.
	stopPending bool
	// revokes are revocations that arrived while the session was frozen.
	revokes []api.ID
	// upgraded is the outcome of the self-upgrade that started this image, reported in the next welcome.
	upgraded *proto.UpgradeResult
	wake     chan struct{}
	admits   map[uint64]admission
	admitSeq uint64
	// lock is the session's lock the manager handed over (MethodKeepLock); nil while open.
	lock *access.Lock

	//lint:ignore U1000 the self-upgrade state is empty on Windows
	upgradeState
	watchOnce sync.Once

	statusKick chan struct{}
	removedCh  chan struct{}
	removeOnce sync.Once
	wg         sync.WaitGroup
}

// Run starts the holder's session and serves managers until the session is removed, the orphan limit passes
// after the program ended with no manager connected, or ctx is canceled (which stops the program at once). A
// running program is stopped when the rendezvous directory is gone and no manager connected for the orphan limit.
func Run(ctx context.Context, cfg Config) error {
	h, err := newHolder(ctx, cfg)
	if err != nil {
		if cfg.Ready != nil {
			cfg.Ready(proto.Info{}, err)
		}
		return err
	}
	ln, err := h.rv.Listen(cfg.ID)
	if err != nil {
		h.cancel()
		if cfg.Ready != nil {
			cfg.Ready(proto.Info{}, err)
		}
		return err
	}
	h.ln = ln
	h.ring = NewRing(cfg.RingBytes, 0)
	host, err := h.factory().New(ctx, h.hostParams())
	if err != nil {
		ln.Close()
		h.rv.Unpublish(cfg.ID)
		h.cancel()
		if cfg.Ready != nil {
			cfg.Ready(proto.Info{}, err)
		}
		return err
	}
	h.host = host
	if cfg.Ready != nil {
		cfg.Ready(h.info(), nil)
	}
	return h.serve()
}

func newHolder(ctx context.Context, cfg Config) (*Holder, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if err := checkID(cfg.ID); err != nil {
		return nil, err
	}
	if cfg.Created.IsZero() {
		cfg.Created = time.Now()
	}
	h := &Holder{
		cfg:        cfg,
		log:        cfg.Logger.With("session", string(cfg.ID)),
		rv:         Rendezvous{Dir: cfg.Dir},
		streams:    map[*streamConn]struct{}{},
		admits:     map[uint64]admission{},
		jr:         journal{max: journalSize, base: 1},
		lastSeen:   time.Now(),
		wake:       make(chan struct{}),
		statusKick: make(chan struct{}, 1),
		removedCh:  make(chan struct{}),
	}
	if cfg.Lock != nil {
		l, err := lockFromWire(cfg.Lock)
		if err != nil {
			return nil, fmt.Errorf("holder: lock: %w", err)
		}
		h.lock = l
	}
	h.ctx, h.cancel = context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-ctx.Done():
			h.cancel()
		case <-h.ctx.Done():
		}
	}()
	return h, nil
}

func (h *Holder) factory() Factory {
	if h.cfg.Factory != nil {
		return h.cfg.Factory
	}
	return SessionFactory{}
}

func (h *Holder) hostParams() HostParams {
	return HostParams{Params: h.cfg.Params, Ring: h.ring, Sink: h.sink, Admit: h.admit, Logger: h.log}
}

// serve accepts connections and runs the holder's life cycle until it ends.
func (h *Holder) serve() error {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.acceptLoop()
	}()
	if h.host != nil {
		h.startWatch()
	}
	err := h.lifecycle()
	h.shutdown()
	return err
}

func (h *Holder) acceptLoop() {
	for {
		c, err := h.ln.Accept()
		if err != nil {
			if h.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				h.log.Error("accepting connections failed", "err", err)
				h.cancel()
			}
			return
		}
		go h.handle(c)
	}
}

// lifecycle waits for the end of the holder.
func (h *Holder) lifecycle() error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	terminate := h.cfg.Terminate
	realmGone := false
	for {
		select {
		case <-h.ctx.Done():
			return h.ctx.Err()
		case <-terminate:
			terminate = nil
			h.log.Info("terminating: stopping the program")
			go h.stopForShutdown()
		case <-h.removedCh:
			h.lingerForRemoval()
			return nil
		case <-tick.C:
			h.mu.Lock()
			alone := h.ctl == nil && !h.upgrading && time.Since(h.lastSeen) > h.cfg.orphan()
			orphaned := alone && h.ended
			running := !h.ended
			h.mu.Unlock()
			if orphaned {
				h.log.Info("no manager came for the ended session; exiting", "orphan", h.cfg.orphan())
				return nil
			}
			if alone && running && !realmGone && h.rv.Gone() {
				// The realm was deleted (a test's temporary realm, an uninstalled host): no manager can ever find
				// this holder again. Its program is stopped, and the holder exits once it ended.
				realmGone = true
				h.log.Info("the realm is gone and no manager came; stopping the program", "dir", h.rv.Dir)
				go h.stopForShutdown()
			}
		}
	}
}

// stopForShutdown stops the program with end cause shutdown. A holder still restoring after an upgrade stops it
// once the session is back, and one in the middle of an upgrade (its session may be frozen) once the upgrade ends:
// in this image when it fails, in the new one through the handoff.
func (h *Holder) stopForShutdown() {
	h.mu.Lock()
	host := h.host
	if host == nil || h.upgrading {
		h.stopPending = true
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(h.ctx, time.Minute)
	defer cancel()
	type stopWith interface {
		StopWith(context.Context, api.StopOptions, api.EndedBy) error
	}
	var err error
	if s, ok := host.(stopWith); ok {
		err = s.StopWith(ctx, api.StopOptions{}, api.EndedByShutdown)
	} else {
		err = host.Stop(ctx, api.StopOptions{})
	}
	if err != nil {
		h.log.Warn("stopping the program failed", "err", err)
	}
}

// lingerForRemoval gives the manager a moment to receive the removal from the journal and the replies of its calls
// (the remove call among them).
func (h *Holder) lingerForRemoval() {
	deadline := time.Now().Add(removeLinger)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		cc := h.ctl
		done := cc == nil || h.evAcked >= h.jr.last() && cc.inFlight() == 0
		w := h.wake
		h.mu.Unlock()
		if done {
			return
		}
		select {
		case <-w:
		case <-time.After(10 * time.Millisecond): // replies of calls in flight do not wake senders
		}
	}
}

// shutdown ends every connection, the endpoint, and the host.
func (h *Holder) shutdown() {
	h.cancel()
	h.ln.Close()
	if err := h.rv.Unpublish(h.cfg.ID); err != nil {
		h.log.Warn("removing the rendezvous endpoint failed", "err", err)
	}
	h.mu.Lock()
	ctl := h.ctl
	var streams []*streamConn
	for s := range h.streams {
		streams = append(streams, s)
	}
	h.mu.Unlock()
	if ctl != nil {
		ctl.close()
	}
	for _, s := range streams {
		s.c.Close()
	}
	if h.host != nil {
		h.host.Close()
	}
	h.wg.Wait()
}

// sink receives the host's events on the host's own goroutine; it never blocks.
func (h *Holder) sink(e Event) {
	h.mu.Lock()
	h.jr.append(proto.Event{Sections: e.Sections, Seq: e.Seq, Happened: e.Happened, Removed: e.Removed})
	if e.Removed {
		h.removed = true
	}
	h.notifyLocked()
	h.mu.Unlock()
	if e.Removed {
		h.removeOnce.Do(func() { close(h.removedCh) })
		return
	}
	for _, s := range e.Sections {
		if s == api.SectionProcess {
			h.kickStatus()
			break
		}
	}
}

// startWatch starts following the program's state once a host exists.
func (h *Holder) startWatch() {
	h.watchOnce.Do(func() {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.watchStatus()
		}()
		h.kickStatus()
	})
}

func (h *Holder) kickStatus() {
	select {
	case h.statusKick <- struct{}{}:
	default:
	}
}

// watchStatus follows the program's state, to hand over its exit.
func (h *Holder) watchStatus() {
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.statusKick:
		}
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		st, err := h.host.Status(ctx)
		cancel()
		if err != nil || st.Process == nil {
			continue
		}
		h.mu.Lock()
		switch st.Process.State {
		case api.StateEnded, api.StateLost:
			h.ended = true
			if st.Process.Exit != nil && (h.exit == nil || !h.exit.Started.Equal(st.Process.Started)) {
				var off uint64
				if st.Activity != nil {
					off = st.Activity.Offset
				}
				h.exit = &proto.Exit{Exit: *st.Process.Exit, Output: max(off, h.ring.End()), Started: st.Process.Started}
				h.exitAcked = false
				h.notifyLocked()
			}
		default:
			h.ended = false
		}
		h.mu.Unlock()
	}
}

// notifyLocked wakes every sender. The caller holds h.mu.
func (h *Holder) notifyLocked() {
	close(h.wake)
	h.wake = make(chan struct{})
}

// info describes the holder for a new connection.
func (h *Holder) info() proto.Info {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.infoLocked()
}

func (h *Holder) infoLocked() proto.Info {
	exe, _ := os.Executable()
	inf := proto.Info{
		Exe:       exe,
		ProtoMin:  proto.MinVersion,
		ProtoMax:  proto.Version,
		Version:   h.cfg.Version,
		ID:        h.cfg.ID,
		Number:    h.cfg.Number,
		Created:   h.cfg.Created,
		PID:       os.Getpid(),
		Epoch:     h.epoch,
		Attached:  h.ctl != nil,
		Events:    proto.EventsInfo{Last: h.jr.last(), Acked: h.evAcked},
		Ended:     h.exit != nil && !h.exitAcked,
		Restoring: h.restoring,
		Features:  []string{proto.FeatureInputLabel, proto.FeatureBoxes, proto.FeatureColors},
	}
	if upgradeSupported {
		inf.Features = append(inf.Features, proto.FeatureUpgrade)
	}
	if h.ring != nil {
		inf.Output = proto.OutputInfo{Oldest: h.ring.Oldest(), End: h.ring.End(), Acked: h.outAcked}
	}
	return inf
}

// handle runs one accepted connection: info, then a hello or a stream open.
func (h *Holder) handle(nc net.Conn) {
	c := stream.NewPipe(nc, stream.PipeOptions{MaxFrameBytes: proto.MaxFrameBytes})
	if err := h.send(c, h.info()); err != nil {
		c.Close()
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, firstFrameTimeout)
	m, err := c.ReadFrame(ctx)
	cancel()
	if err != nil {
		c.Close()
		return
	}
	f, err := proto.Decode(m)
	if err != nil {
		h.reject(c, proto.RejectBadRequest, err.Error())
		return
	}
	switch f := f.(type) {
	case proto.Hello:
		h.hello(c, f)
	case proto.StreamOpen:
		h.openStream(c, f)
	default:
		h.reject(c, proto.RejectBadRequest, "the first frame must be hello or stream, not "+f.FrameType())
	}
}

func (h *Holder) send(c stream.Conn, f proto.Frame) error {
	m, err := proto.Encode(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(h.ctx, writeTimeout)
	defer cancel()
	return c.WriteFrame(ctx, m)
}

func (h *Holder) reject(c stream.Conn, reason, msg string) {
	h.mu.Lock()
	epoch := h.epoch
	h.mu.Unlock()
	h.send(c, proto.Reject{Reason: reason, Message: msg, Epoch: epoch})
	c.Close()
}

// hello makes c the control connection if its epoch allows.
func (h *Holder) hello(c stream.Conn, hl proto.Hello) {
	if hl.Proto < proto.MinVersion || hl.Proto > proto.Version {
		h.reject(c, proto.RejectProtocol, fmt.Sprintf("protocol %d is not in [%d, %d]", hl.Proto, proto.MinVersion,
			proto.Version))
		return
	}
	h.mu.Lock()
	switch {
	case hl.Epoch < h.epoch:
		h.mu.Unlock()
		h.reject(c, proto.RejectStale, fmt.Sprintf("epoch %d is older than %d", hl.Epoch, h.epoch))
		return
	case hl.Epoch == h.epoch && h.ctl != nil:
		h.mu.Unlock()
		h.reject(c, proto.RejectBusy, fmt.Sprintf("a manager with epoch %d is connected", hl.Epoch))
		return
	case h.upgrading:
		// The epoch must not change between the state hand-over and the exec.
		h.mu.Unlock()
		h.reject(c, proto.RejectBusy, "the holder is upgrading; retry shortly")
		return
	}
	old := h.ctl
	if old != nil {
		old.retire()
	}
	h.epoch = hl.Epoch
	var fenced []*streamConn
	for s := range h.streams {
		if s.epoch < hl.Epoch {
			fenced = append(fenced, s)
		}
	}
	cc := newCtlConn(h, c, hl)
	h.ctl = cc
	h.lastSeen = time.Now()
	restoring := h.restoring
	h.mu.Unlock()

	if old != nil {
		h.log.Info("a newer manager took over", "epoch", hl.Epoch, "old", old.epoch)
		go old.fence(hl.Epoch)
	}
	for _, s := range fenced {
		s.c.Close()
	}
	if restoring {
		if err := h.restoreFrom(cc); err != nil {
			h.log.Error("restoring after the upgrade failed", "err", err)
			cc.close()
			return
		}
	}

	h.mu.Lock()
	if h.ctl != cc {
		h.mu.Unlock()
		cc.close()
		return
	}
	if hl.Output {
		cc.cursor = h.outAcked
		if hl.Resume != nil {
			cc.cursor = min(*hl.Resume, h.ring.End())
			// The manager has everything before its resume point; counting it as acknowledged keeps the window
			// open.
			h.outAcked = max(h.outAcked, cc.cursor)
		}
	}
	cc.sent = cc.cursor
	cc.evCursor = h.evAcked
	w := proto.Welcome{Epoch: hl.Epoch, Output: cc.cursor, Events: h.evAcked, Upgrade: h.upgraded,
		Lock: lockToWire(h.lock), Self: h.cfg.Params.Self}
	h.upgraded = nil
	h.mu.Unlock()
	if err := h.send(c, w); err != nil {
		cc.close()
		return
	}
	h.log.Info("manager attached", "epoch", hl.Epoch, "version", hl.Version, "output", cc.cursor)
	cc.welcomed.Store(true)
	h.reportAdmissions(cc)
	go cc.sendLoop()
	cc.readLoop()
}

// ack records acknowledgements of the active control connection.
func (h *Holder) ack(cc *ctlConn, a proto.Ack) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctl != cc {
		return
	}
	if a.Output > h.outAcked && a.Output <= cc.sent {
		h.outAcked = a.Output
	}
	if a.Events > h.evAcked && a.Events <= h.jr.last() {
		h.evAcked = a.Events
	}
	h.notifyLocked()
}

func (h *Holder) exitAck(cc *ctlConn, a proto.ExitAck) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctl == cc && h.exit != nil && h.exit.Started.Equal(a.Started) {
		h.exitAcked = true
	}
}

// ctlConn is a manager's control connection.
type ctlConn struct {
	h        *Holder
	c        stream.Conn
	epoch    uint64
	output   bool
	window   uint64
	features []string

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once

	// Sender state, touched only by sendLoop and, under h.mu, by ack and hello.
	cursor   uint64 // next output offset to send
	sent     uint64 // output offset sent so far
	evCursor uint64
	exitSent *proto.Exit

	callMu sync.Mutex
	calls  map[uint64]context.CancelFunc
	// stale is set once a newer manager replaced this one.
	stale atomic.Bool

	admitMu   sync.Mutex
	admitWait map[uint64]chan proto.Admitted
	// welcomed is set once the welcome was sent; admissions are asked of this manager only after it.
	welcomed atomic.Bool

	// stored receives the manager's confirmation of a state transfer.
	stored chan proto.StateStored
	// stateIn receives the frames of a state transfer from the manager while restoring.
	stateIn chan proto.Frame
}

func newCtlConn(h *Holder, c stream.Conn, hl proto.Hello) *ctlConn {
	w := uint64(hl.Window)
	if hl.Window <= 0 {
		w = proto.DefaultWindow
	}
	cc := &ctlConn{h: h, c: c, epoch: hl.Epoch, output: hl.Output, window: w, features: hl.Features,
		calls: map[uint64]context.CancelFunc{}, admitWait: map[uint64]chan proto.Admitted{},
		stored:  make(chan proto.StateStored, 1),
		stateIn: make(chan proto.Frame, 16)}
	cc.ctx, cc.cancel = context.WithCancel(h.ctx)
	return cc
}

// retire marks a replaced manager: its calls in flight are canceled and new ones are refused, before it learns
// that it was fenced.
func (cc *ctlConn) retire() {
	cc.stale.Store(true)
	cc.callMu.Lock()
	for _, cancel := range cc.calls {
		cancel()
	}
	cc.callMu.Unlock()
}

// inFlight counts the calls that have not replied yet.
func (cc *ctlConn) inFlight() int {
	cc.callMu.Lock()
	defer cc.callMu.Unlock()
	return len(cc.calls)
}

func (cc *ctlConn) send(f proto.Frame) error {
	m, err := proto.Encode(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cc.ctx, writeTimeout)
	defer cancel()
	return cc.c.WriteFrame(ctx, m)
}

// close ends the connection and every call on it.
func (cc *ctlConn) close() {
	cc.once.Do(func() {
		cc.cancel()
		cc.c.Close()
		h := cc.h
		h.mu.Lock()
		if h.ctl == cc {
			h.ctl = nil
			h.lastSeen = time.Now()
		}
		h.notifyLocked()
		h.mu.Unlock()
	})
}

// fence tells a replaced manager that it lost the holder, then closes its connection.
func (cc *ctlConn) fence(epoch uint64) {
	m, err := proto.Encode(proto.Fenced{Epoch: epoch})
	if err == nil {
		// The frame may wait behind output already being written; without it the replaced manager sees only a
		// closed connection and cannot tell that it lost the holder.
		ctx, cancel := context.WithTimeout(context.Background(), fenceTimeout)
		cc.c.WriteFrame(ctx, m)
		cancel()
	}
	cc.close()
}

func (cc *ctlConn) readLoop() {
	defer cc.close()
	for {
		m, err := cc.c.ReadFrame(cc.ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && cc.ctx.Err() == nil {
				cc.h.log.Debug("control connection failed", "err", err)
			}
			return
		}
		f, err := proto.Decode(m)
		if err != nil {
			cc.h.log.Warn("bad frame from the manager", "err", err)
			return
		}
		switch f := f.(type) {
		case proto.Ack:
			cc.h.ack(cc, f)
		case proto.ExitAck:
			cc.h.exitAck(cc, f)
		case proto.Call:
			if !cc.stale.Load() {
				go cc.serveCall(f)
			}
		case proto.Cancel:
			cc.callMu.Lock()
			if cancel := cc.calls[f.ID]; cancel != nil {
				cancel()
			}
			cc.callMu.Unlock()
		case proto.Detach:
			cc.h.log.Info("manager detached", "epoch", cc.epoch)
			return
		case proto.Admitted:
			cc.admitted(f)
		case proto.StateStored:
			cc.confirm(f)
		}
	}
}

// confirm queues the manager's confirmation of a state transfer. The newest confirmation replaces one still queued:
// confirmations arrive in order, so the queued one belongs to an earlier transfer.
func (cc *ctlConn) confirm(f proto.StateStored) {
	for {
		select {
		case cc.stored <- f:
			return
		default:
		}
		select {
		case <-cc.stored:
		default:
		}
	}
}

// sendLoop delivers journal entries, output, gaps, and the exit to the manager.
func (cc *ctlConn) sendLoop() {
	closeConn := true
	defer func() {
		if closeConn {
			cc.close()
		}
	}()
	h := cc.h
	for {
		ringCh := h.ring.Changed()
		h.mu.Lock()
		w := h.wake
		if h.ctl != cc {
			h.mu.Unlock()
			// A replaced manager's connection is fence's to close, after the fenced frame.
			closeConn = !cc.stale.Load()
			return
		}
		frames, progress := cc.nextLocked()
		h.mu.Unlock()
		for _, f := range frames {
			if err := cc.send(f); err != nil {
				return
			}
		}
		if progress {
			continue
		}
		select {
		case <-cc.ctx.Done():
			return
		case <-w:
		case <-ringCh:
		}
	}
}

// nextLocked picks the frames to send next. The caller holds h.mu.
func (cc *ctlConn) nextLocked() ([]proto.Frame, bool) {
	h := cc.h
	if h.upgrading {
		return nil, false
	}
	var out []proto.Frame
	evs, after, missed := h.jr.read(cc.evCursor, 64)
	if missed > 0 {
		out = append(out, proto.Missed{Count: missed, Through: after})
	}
	for _, e := range evs {
		out = append(out, e)
	}
	if len(evs) > 0 || missed > 0 {
		cc.evCursor = h.jr.lastOf(evs, after)
	}
	if cc.output && cc.cursor < h.outAcked+cc.window {
		limit := int(min(uint64(proto.ChunkBytes), h.outAcked+cc.window-cc.cursor))
		data, gap := h.ring.Read(cc.cursor, limit)
		switch {
		case gap > 0:
			out = append(out, proto.Gap{From: cc.cursor, To: gap})
			cc.cursor = gap
		case len(data) > 0:
			out = append(out, proto.Output{Offset: cc.cursor, Data: data})
			cc.cursor += uint64(len(data))
		}
		cc.sent = cc.cursor
	}
	if e := h.exit; e != nil && !h.exitAcked && cc.exitSent != e && (!cc.output || cc.cursor >= e.Output) {
		out = append(out, *e)
		cc.exitSent = e
	}
	return out, len(out) > 0
}

// journal keeps the newest events, numbered from 1.
type journal struct {
	max  int
	base uint64 // number of ents[0]
	ents []proto.Event
}

func (j *journal) append(e proto.Event) {
	e.N = j.base + uint64(len(j.ents))
	j.ents = append(j.ents, e)
	if len(j.ents) > j.max {
		drop := len(j.ents) - j.max
		j.ents = append(j.ents[:0], j.ents[drop:]...)
		j.base += uint64(drop)
	}
}

// last returns the number of the newest entry, 0 before the first.
func (j *journal) last() uint64 { return j.base + uint64(len(j.ents)) - 1 }

// read returns up to limit entries after number after. missed counts entries after it that fell out; after then
// moves to the last missed number.
func (j *journal) read(after uint64, limit int) (evs []proto.Event, through uint64, missed uint64) {
	through = after
	if after+1 < j.base {
		missed = j.base - (after + 1)
		through = j.base - 1
		after = through
	}
	i := int(after + 1 - j.base)
	if i >= len(j.ents) {
		return nil, through, missed
	}
	end := min(len(j.ents), i+limit)
	return append([]proto.Event(nil), j.ents[i:end]...), through, missed
}

// lastOf returns the number to continue reading after.
func (j *journal) lastOf(evs []proto.Event, through uint64) uint64 {
	if len(evs) > 0 {
		return evs[len(evs)-1].N
	}
	return through
}
