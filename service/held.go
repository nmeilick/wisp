package service

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/term"
)

// held is a session in a holder process. Calls go to the holder over its control connection; the manager keeps the
// latest session object and the newest raw output, so a session whose holder died ends as lost and keeps its last
// screen.
type held struct {
	b      *Holders
	id     api.ID
	cfg    session.Config // the manager's hooks and the settings the session started with
	sinkFn func(session.Event)

	mu      sync.Mutex
	conn    *holder.Conn
	sess    wisp.Session
	last    api.SessionInfo
	tail    []byte
	tailEnd uint64 // raw output offset after the tail's last byte
	lost    bool
	lostT   *term.Terminal
	closing bool // detached, closed, or removed on purpose
	// exe is the binary the holder runs, as it reported or as it was spawned or upgraded to; empty when unknown
	// (an older holder). Guarded by the backend's mu.
	exe    string
	lock   *access.Lock
	locked bool       // KeepLock was called: lock is what the holder must keep, even nil
	keepMu sync.Mutex // serializes handing the holder its lock, so an older lock never arrives after a newer one
}

func (b *Holders) newHeld(id api.ID, cfg session.Config) *held {
	return &held{b: b, id: id, cfg: cfg, sinkFn: cfg.Sink}
}

func (h *held) setConn(c *holder.Conn) {
	h.mu.Lock()
	h.conn, h.sess = c, c.Session()
	h.mu.Unlock()
}

func (h *held) currentConn() *holder.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lost {
		return nil
	}
	return h.conn
}

func (h *held) sink(e session.Event) {
	if h.sinkFn != nil {
		h.sinkFn(e)
	}
}

// output keeps the newest raw output; the holder resends from the acknowledged offset, so bytes may repeat.
func (h *held) output(off uint64, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	end := off + uint64(len(data))
	if end <= h.tailEnd {
		return
	}
	if off > h.tailEnd {
		h.tail = h.tail[:0] // a hole: what came before no longer leads up to this output
	} else {
		data = data[h.tailEnd-off:]
	}
	h.tail = append(h.tail, data...)
	h.tailEnd = end
	// Compacting only at twice the limit keeps the copy off the path of every output frame.
	if limit := h.b.cfg.TailBytes; len(h.tail) > 2*limit {
		h.tail = append(h.tail[:0], h.tail[len(h.tail)-limit:]...)
	}
}

func (h *held) gap(from, to uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if to > h.tailEnd {
		h.tail, h.tailEnd = h.tail[:0], to
	}
}

func (h *held) event(e proto.Event) {
	if e.Removed {
		return
	}
	h.sink(session.Event{ID: h.id, Sections: e.Sections, Seq: e.Seq, Happened: e.Happened})
}

// closed handles the end of the control connection.
func (h *held) closed(err error) {
	switch {
	case errors.Is(err, holder.ErrFenced):
		h.b.log.Error("another manager took over a holder; this manager lost the realm", "session", h.id)
		h.b.mu.Lock()
		fenced := h.b.fenced
		h.b.mu.Unlock()
		if fenced != nil {
			go fenced()
		}
		return
	case errors.Is(err, holder.ErrDetached):
		return
	}
	h.mu.Lock()
	closing := h.closing
	h.mu.Unlock()
	if !closing {
		go h.recover(err)
	}
}

// recover reconnects to a holder whose connection dropped. A holder whose endpoint has no process behind it is
// gone, and its session ends as lost; a holder that answers with a newer manager's epoch means this manager lost the
// realm. Any other failure (a slow or briefly unreachable holder) is retried until the manager lets the session go:
// a live holder's endpoint is never removed.
func (h *held) recover(cause error) {
	wait := 20 * time.Millisecond
	for {
		h.mu.Lock()
		closing, resume := h.closing, h.tailEnd
		h.mu.Unlock()
		if closing {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), adoptTimeout)
		conn, err := h.reconnect(ctx, resume)
		cancel()
		if err == nil {
			h.mu.Lock()
			closing := h.closing
			if !closing {
				h.conn, h.sess = conn, conn.Session()
			}
			h.mu.Unlock()
			if closing {
				_ = conn.Detach(context.Background())
				return
			}
			h.b.log.Info("reconnected to a holder", "session", h.id, "after", cause)
			h.rekeep(conn)
			h.raisePolicy(conn)
			h.sink(session.Event{ID: h.id, Sections: api.Sections()})
			return
		}
		rej, refused := errors.AsType[*holder.RejectError](err)
		switch {
		case errors.Is(err, holder.ErrStale):
			h.markLost(cause)
			_ = h.b.rv.RemoveStale(h.id)
			return
		case errors.Is(err, os.ErrNotExist):
			h.markLost(cause)
			return
		case refused && (rej.Reason == proto.RejectStale || rej.Epoch > h.b.currentEpoch()):
			h.closed(holder.ErrFenced)
			return
		}
		h.b.log.Warn("reconnecting to a holder failed; retrying", "session", h.id, "err", err)
		time.Sleep(wait)
		wait = min(2*wait, 5*time.Second)
	}
}

// reconnect connects to the holder again at the manager's own epoch.
func (h *held) reconnect(ctx context.Context, resume uint64) (*holder.Conn, error) {
	p, err := h.b.rv.Connect(ctx, h.id)
	if err != nil {
		return nil, err
	}
	conn, err := p.Adopt(ctx, h.b.adoptOptions(h, h.cfg, &resume))
	if err == nil {
		return conn, nil
	}
	p.Close()
	if isBusy(err) {
		return h.b.adoptBusy(context.Background(), h, &resume)
	}
	return nil, err
}

// markLost ends a session whose holder died without reporting its end: it keeps its last session object, with
// state lost, and its last screen.
func (h *held) markLost(cause error) {
	h.mu.Lock()
	if h.lost || h.closing {
		h.mu.Unlock()
		return
	}
	h.lost = true
	in := h.last
	in.ID = h.id
	pi := api.ProcessInfo{}
	if in.Process != nil {
		pi = *in.Process
	}
	if pi.State == "" || pi.State == api.StateRunning || pi.State == api.StatePending {
		pi.State = api.StateLost
		pi.Ended = h.cfg.Clock.Now()
		pi.Exit = &api.Exit{EndedBy: api.EndedByLost}
	}
	in.Process = &pi
	if in.Activity != nil {
		a := *in.Activity
		a.Seq++
		in.Activity = &a
	}
	h.last = in
	h.mu.Unlock()
	h.b.log.Warn("a holder died; its session ends as lost", "session", h.id, "err", cause)
	h.sink(session.Event{ID: h.id, Sections: []api.Section{api.SectionProcess, api.SectionActivity}})
}

// remote returns the holder's session, or the error of a lost one.
func (h *held) remote() (wisp.Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lost {
		return nil, api.Errorf(api.CodeEnded, "the holder of session %s died; the session is lost", h.id)
	}
	return h.sess, nil
}

func (h *held) ID() api.ID { return h.id }

func (h *held) Status(ctx context.Context) (api.SessionInfo, error) {
	r, err := h.remote()
	if err != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.last, nil
	}
	in, err := r.Status(ctx)
	if err == nil {
		h.mu.Lock()
		if !h.lost {
			h.last = in
		}
		h.mu.Unlock()
	}
	return in, err
}

func (h *held) Patch(ctx context.Context, p api.SessionPatch) (api.SessionInfo, error) {
	r, err := h.remote()
	if err != nil {
		return api.SessionInfo{}, err
	}
	return r.Patch(ctx, p)
}

// Screen renders the terminal; a lost session renders its last screen from the output the manager kept.
func (h *held) Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error) {
	r, err := h.remote()
	if err == nil {
		return r.Screen(ctx, v)
	}
	if err := v.Validate(h.cfg.Limits); err != nil {
		return api.Screen{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lostT == nil {
		cols, rows := api.DefaultCols, api.DefaultRows
		if h.last.Terminal != nil {
			cols, rows = h.last.Terminal.Cols, h.last.Terminal.Rows
		}
		t, err := term.New(term.Options{Cols: cols, Rows: rows, Limits: h.cfg.Limits})
		if err != nil {
			return api.Screen{}, err
		}
		tail := h.tail
		if limit := h.b.cfg.TailBytes; len(tail) > limit {
			tail = tail[len(tail)-limit:]
		}
		_ = t.Write(tail)
		h.lostT = t
	}
	return h.lostT.Screen(v)
}

func (h *held) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	r, err := h.remote()
	if err == nil {
		return r.Wait(ctx, u)
	}
	if err := u.Validate(h.cfg.Limits); err != nil {
		return api.WaitResult{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	res := api.WaitResult{Outcome: api.OutcomeEnded}
	if h.last.Activity != nil {
		res.Seq, res.InputSeq = h.last.Activity.Seq, h.last.Activity.InputSeq
	}
	return res, nil
}

func (h *held) Input(ctx context.Context, b api.Batch) (api.InputResult, error) {
	r, err := h.remote()
	if err != nil {
		return api.InputResult{}, err
	}
	return r.Input(ctx, b)
}

func (h *held) Resize(ctx context.Context, cols, rows int) error {
	r, err := h.remote()
	if err != nil {
		return err
	}
	return r.Resize(ctx, cols, rows)
}

func (h *held) Stop(ctx context.Context, o api.StopOptions) error {
	return h.StopWith(ctx, o, api.EndedByStop)
}

// StopWith stops the program with an end cause; stopping a lost session does nothing.
func (h *held) StopWith(ctx context.Context, o api.StopOptions, reason api.EndedBy) error {
	r, err := h.remote()
	if err != nil {
		return nil
	}
	s, ok := r.(interface {
		StopWith(context.Context, api.StopOptions, api.EndedBy) error
	})
	if !ok {
		return r.Stop(ctx, o)
	}
	return s.StopWith(ctx, o, reason)
}

func (h *held) Respawn(ctx context.Context, o api.RespawnOptions) (api.SessionInfo, error) {
	r, err := h.remote()
	if err != nil {
		return api.SessionInfo{}, err
	}
	return r.Respawn(ctx, o)
}

// Remove removes the session: the holder ends. A lost session is only forgotten.
func (h *held) Remove(ctx context.Context, o api.RemoveOptions) error {
	r, err := h.remote()
	if err == nil {
		h.mu.Lock()
		h.closing = true
		h.mu.Unlock()
		if err := r.Remove(ctx, o); err != nil {
			h.mu.Lock()
			h.closing = false
			c := h.conn
			h.mu.Unlock()
			if c != nil && isDone(c.Done()) {
				// The holder went away during the removal; find out whether it is gone.
				go h.recover(err)
			}
			return err
		}
	}
	h.release()
	h.b.forget(h)
	return nil
}

func (h *held) release() {
	h.mu.Lock()
	h.closing = true
	t := h.lostT
	h.lostT = nil
	h.mu.Unlock()
	if t != nil {
		_ = t.Close()
	}
}

func (h *held) Ack(ctx context.Context, a api.Ack) (api.SessionInfo, error) {
	r, err := h.remote()
	if err != nil {
		return api.SessionInfo{}, err
	}
	return r.Ack(ctx, a)
}

func (h *held) Commands(ctx context.Context, q api.CommandsQuery) ([]api.Command, error) {
	r, err := h.remote()
	if err != nil {
		return nil, err
	}
	return r.Commands(ctx, q)
}

func (h *held) Alerts(ctx context.Context) ([]api.Alert, error) {
	r, err := h.remote()
	if err != nil {
		return nil, err
	}
	return r.Alerts(ctx)
}

func (h *held) PutAlert(ctx context.Context, a api.Alert) error {
	r, err := h.remote()
	if err != nil {
		return err
	}
	return r.PutAlert(ctx, a)
}

func (h *held) DeleteAlert(ctx context.Context, name string) error {
	r, err := h.remote()
	if err != nil {
		return err
	}
	return r.DeleteAlert(ctx, name)
}

func (h *held) Recording(ctx context.Context) (api.Recording, error) {
	r, err := h.remote()
	if err != nil {
		return api.Recording{}, err
	}
	return r.Recording(ctx)
}

func (h *held) StartRecording(ctx context.Context, spec api.RecordingSpec) (api.Recording, error) {
	r, err := h.remote()
	if err != nil {
		return api.Recording{}, err
	}
	return r.StartRecording(ctx, spec)
}

func (h *held) MarkRecording(ctx context.Context, m api.MarkRequest) error {
	r, err := h.remote()
	if err != nil {
		return err
	}
	return r.MarkRecording(ctx, m)
}

func (h *held) RotateRecording(ctx context.Context) (api.Recording, error) {
	r, err := h.remote()
	if err != nil {
		return api.Recording{}, err
	}
	return r.RotateRecording(ctx)
}

func (h *held) StopRecording(ctx context.Context) (api.Recording, error) {
	r, err := h.remote()
	if err != nil {
		return api.Recording{}, err
	}
	return r.StopRecording(ctx)
}

func (h *held) Clients(ctx context.Context) ([]api.ClientInfo, error) {
	r, err := h.remote()
	if err != nil {
		return []api.ClientInfo{}, nil
	}
	return r.Clients(ctx)
}

func (h *held) Detach(ctx context.Context, client api.ID) error {
	r, err := h.remote()
	if err != nil {
		return api.Errorf(api.CodeNoClient, "no client %s", client)
	}
	return r.Detach(ctx, client)
}

// relayConn returns the holder connection to open a stream on for a relay (stream.RelayWanted), or nil when the
// stream is for a Go caller.
func (h *held) relayConn(ctx context.Context) *holder.Conn {
	if !stream.RelayWanted(ctx) {
		return nil
	}
	return h.currentConn()
}

// Attach opens an attach stream on the holder; the holder asks the manager to admit it. A wire server's stream is
// opened for a relay, so frames pass through as the holder encodes them.
func (h *held) Attach(ctx context.Context, o api.AttachOptions) (wisp.Attachment, error) {
	r, err := h.remote()
	if err != nil {
		return nil, err
	}
	if c := h.relayConn(ctx); c != nil {
		return openRawCompat(ctx, c, o, h.id, h.cfg.Logger, &h.b.relays)
	}
	return r.Attach(ctx, o)
}

func (h *held) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	r, err := h.remote()
	if err != nil {
		return nil, err
	}
	if c := h.relayConn(ctx); c != nil {
		return openRaw(ctx, c, api.Open{Stream: api.StreamFeed, Session: string(h.id), Feed: &o}, h.cfg.Logger,
			&h.b.relays)
	}
	return r.Feed(ctx, o)
}

func (h *held) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	r, err := h.remote()
	if err != nil {
		return nil, err
	}
	if c := h.relayConn(ctx); c != nil {
		return openRaw(ctx, c, api.Open{Stream: api.StreamLease, Session: string(h.id), Lease: &o}, h.cfg.Logger,
			&h.b.relays)
	}
	return r.Lease(ctx, o)
}

// KeepLock hands the holder the lock that decides access to the session, so it checks stream tokens itself and
// returns the lock to the next manager (LockKeeper). A lost session keeps nothing.
func (h *held) KeepLock(ctx context.Context, l *access.Lock) error {
	h.keepMu.Lock()
	defer h.keepMu.Unlock()
	h.mu.Lock()
	h.lock, h.locked = l, true
	h.mu.Unlock()
	c := h.currentConn()
	if c == nil {
		return nil
	}
	return c.KeepLock(ctx, l)
}

// rekeep hands a holder the lock again after a reconnect, so a change it missed while the connection was down does
// not come back from it after a manager restart.
func (h *held) rekeep(c *holder.Conn) {
	h.keepMu.Lock()
	defer h.keepMu.Unlock()
	h.mu.Lock()
	l, ok := h.lock, h.locked
	h.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), adoptTimeout)
	defer cancel()
	if err := c.KeepLock(ctx, l); err != nil {
		h.b.log.Error("handing a reconnected holder its lock failed", "session", h.id, "err", err)
	}
}

// Revoke ends one client's stream with reason revoked (Revoker).
func (h *held) Revoke(ctx context.Context, client api.ID) error {
	c := h.currentConn()
	if c == nil {
		return api.Errorf(api.CodeNoClient, "no client %s", client)
	}
	return c.Revoke(ctx, client)
}

// SetBoxed tells the holder's session whether a box is over it (boxGate).
func (h *held) SetBoxed(ctx context.Context, boxed bool) error {
	c := h.currentConn()
	if c == nil {
		return api.Errorf(api.CodeUnavailable, "the holder is not connected")
	}
	return c.SetBoxed(ctx, boxed)
}

// Close detaches from the holder, which keeps the session running for the next manager.
func (h *held) Close() error {
	h.mu.Lock()
	h.closing = true
	c := h.conn
	lost := h.lost
	h.mu.Unlock()
	h.release()
	if c != nil && !lost {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Detach(ctx)
	}
	return nil
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
