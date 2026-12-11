package drawn

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/internal/reopen"
	"github.com/nmeilick/wisp/replica"
)

// pane is a session the view shows: a replica for its picture, and, once the session is shown to the person, a
// viewer attach that takes the writer role while the pane has the keys.
type pane struct {
	id     api.ID
	member string
	sess   wisp.Session
	rep    *replica.Replica
	log    *slog.Logger

	mu      sync.Mutex // guards att, writer, exited, taken, colors, and effects against the frame reader
	att     wisp.Attachment
	writer  bool
	exited  bool     // the attach ended with the program; the view attaches again once it runs
	taken   bool     // another client took the writer role from this view
	effects []effect // what the program sent for the terminal itself, since the last frame
	// colors are the colors of the view's terminal the session was last told, given again on a new attach.
	colors *api.Colors

	canvas *compose.Canvas
	seq    uint64
	cursor api.Cursor // the cursor of the last picture put on the canvas; it can change without a seq
	mirror bool       // placed with rows = "last:N": a picture of its last rows that takes no clicks and keeps its size
	info   replica.Info
	layer  *compose.Layer
	ctx    context.Context // the pane's life
	cancel context.CancelFunc
	giveUp time.Duration // how long attaching again goes on (Options.ReconnectFor)
}

// note is something a pane's or the events stream's goroutine tells the view.
type note struct {
	pane  *pane
	frame api.Frame
}

// openPane starts following a session, with history rows of its scrollback; its changes wake the view.
func openPane(ctx context.Context, sess wisp.Session, member string, history int, log *slog.Logger,
	giveUp time.Duration, wake func()) (*pane, error) {
	rep, err := replica.Follow(ctx, sess, replica.Options{Label: "drawn", Logger: log, History: history})
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithCancel(context.Background())
	p := &pane{id: sess.ID(), member: member, sess: sess, rep: rep, log: log, layer: &compose.Layer{},
		ctx: pctx, cancel: cancel, canvas: compose.NewCanvas(0, 0), giveUp: giveUp}
	go func() {
		for {
			ch := rep.Changed()
			wake()
			select {
			case <-ch:
			case <-pctx.Done():
				return
			}
		}
	}()
	return p, nil
}

// lastOutputWait bounds how long a view that ends with its session waits for the session's last output.
const lastOutputWait = 500 * time.Millisecond

// waitEnded waits at most d until the replica took the session's end, and with it all the output before it.
func (p *pane) waitEnded(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		ch := p.rep.Changed()
		if in, err := p.rep.Info(); err != nil || in.Ended || in.Gone {
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			return
		}
	}
}

// refresh takes the replica's picture when it changed; it reports whether it did.
func (p *pane) refresh() bool {
	in, err := p.rep.Info()
	if err != nil {
		return false
	}
	moved := in.Cursor != p.cursor
	changed := in.Seq != p.seq || moved || in.Ended != p.info.Ended || in.Gone != p.info.Gone
	p.info = in
	if in.Seq == p.seq && !moved && p.canvas != nil && !changedSize(p.canvas, in) {
		return changed
	}
	scr, err := p.rep.Screen(api.ViewSpec{Format: api.FormatGrid})
	if err != nil {
		return changed
	}
	c, err := compose.FromScreen(&scr)
	if err != nil {
		return changed
	}
	p.canvas, p.seq, p.cursor = c, in.Seq, in.Cursor
	p.layer.Source = c
	return true
}

func changedSize(c *compose.Canvas, in replica.Info) bool {
	cols, rows := c.Size()
	return cols != in.Terminal.Cols || rows != in.Terminal.Rows
}

// size returns the session's terminal size as the replica sees it.
func (p *pane) size() (int, int) { return p.info.Terminal.Cols, p.info.Terminal.Rows }

// attach opens the viewer attach that shows the person the session; its frames go to notes. It does nothing when
// the attach is open.
func (p *pane) attach(ctx context.Context, label string, notes chan<- note) error {
	p.mu.Lock()
	if p.att != nil {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	att, err := p.sess.Attach(ctx, api.AttachOptions{Role: api.RoleViewer, Label: label})
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.att = att
	p.mu.Unlock()
	go func() {
		var scan effectScanner
		back := reopen.Backoff{GiveUp: p.giveUp}
		keep := func(e effect) {
			p.mu.Lock()
			if len(p.effects) < maxEffects {
				p.effects = append(p.effects, e)
			}
			p.mu.Unlock()
		}
		for {
			f, err := att.Recv(p.ctx)
			end, isEnd := f.(api.End)
			if err != nil && p.ctx.Err() == nil && reopen.Worth(nil, err) || isEnd && reopen.Worth(&end, nil) {
				// The manager went away: attach again, and take the writer role back if the view held it.
				var lost error
				if att, lost = p.reattach(label, att, &back); att != nil {
					continue
				}
				if lost != nil {
					select {
					case notes <- note{pane: p, frame: paneLost{lost}}:
					case <-p.ctx.Done():
					}
				}
				return
			}
			if err != nil {
				return
			}
			back.Reset() // the stream works: the next loss starts with a short pause again
			if o, ok := f.(api.Output); ok {
				p.mu.Lock()
				had := len(p.effects)
				p.mu.Unlock()
				scan.feed(o.Data, keep)
				p.mu.Lock()
				got := len(p.effects) > had
				p.mu.Unlock()
				if got {
					select {
					case notes <- note{pane: p}:
					default:
					}
				}
				continue
			}
			if w, ok := f.(api.Writer); ok {
				p.mu.Lock()
				switch w.Change {
				case api.WriterAcquired:
					p.writer, p.taken = true, false
				case api.WriterTaken:
					p.writer, p.taken = false, true
				case api.WriterReleased:
					p.writer = false
				}
				p.mu.Unlock()
			}
			if isEnd && end.Reason == api.EndExited {
				// The attach ended with the program; a program started again needs a new one. Other ends (another
				// client detached this view, the token was revoked) keep the attach, so the view never comes back
				// on its own.
				p.mu.Lock()
				current := p.att == att
				if current {
					p.att, p.writer, p.exited = nil, false, true
				}
				p.mu.Unlock()
				if current {
					_ = att.Close(context.WithoutCancel(p.ctx))
				}
			}
			switch f.(type) {
			case api.Writer, api.End, api.Exited:
				select {
				case notes <- note{pane: p, frame: f}:
				default:
				}
			}
		}
	}()
	return nil
}

// reattach opens the pane's viewer attach again after old ended worth reopening, with growing pauses, until it opens
// or the pane closes; it returns nil then. A view that held the writer role asks for it again.
func (p *pane) reattach(label string, old wisp.Attachment, back *reopen.Backoff) (wisp.Attachment, error) {
	_ = old.Close(context.WithoutCancel(p.ctx))
	p.mu.Lock()
	wasWriter := p.writer
	p.writer = false
	p.mu.Unlock()
	for {
		if err := back.Wait(p.ctx); err != nil {
			if p.ctx.Err() != nil {
				return nil, nil
			}
			return nil, err
		}
		att, err := p.sess.Attach(p.ctx, api.AttachOptions{Role: api.RoleViewer, Label: label})
		if err != nil {
			if p.ctx.Err() != nil {
				return nil, nil
			}
			if !reopen.Retryable(err) {
				return nil, err
			}
			continue
		}
		p.mu.Lock()
		if p.att != old {
			// The pane closed meanwhile.
			p.mu.Unlock()
			_ = att.Close(context.WithoutCancel(p.ctx))
			return nil, nil
		}
		p.att = att
		p.mu.Unlock()
		if wasWriter {
			p.mu.Lock()
			colors := p.colors
			p.mu.Unlock()
			if _, err := att.Acquire(p.ctx, api.AcquireOptions{Label: label, Colors: colors}); err == nil {
				p.mu.Lock()
				p.writer, p.taken = true, false
				p.mu.Unlock()
			} else {
				p.log.Debug("taking the writer role again failed", "err", err)
			}
		}
		return att, nil
	}
}

// paneLost tells the view that a pane's attach could not be opened again: the view cannot go on.
type paneLost struct{ err error }

// FrameType names the note; paneLost never travels on a stream.
func (paneLost) FrameType() string { return "pane_lost" }

// acquire takes the writer role, resizing the session to cols by rows when they are positive, and tells the session
// the colors of the view's terminal when they are known (nil: not known, or the server does not take them).
func (p *pane) acquire(ctx context.Context, label string, force bool, cols, rows int, colors *api.Colors) error {
	p.mu.Lock()
	att, writer := p.att, p.writer
	p.mu.Unlock()
	if att == nil {
		return errors.New("drawn: the pane has no attach")
	}
	if writer {
		return nil
	}
	o := api.AcquireOptions{Force: force, Label: label, Colors: colors}
	if cols > 0 && rows > 0 {
		o.Cols, o.Rows = cols, rows
	}
	_, err := att.Acquire(ctx, o)
	if err == nil {
		p.mu.Lock()
		p.writer, p.taken = true, false
		if colors != nil {
			p.colors = colors
		}
		p.mu.Unlock()
	}
	return err
}

// tellColors tells the session, while the view is its writer, the colors of the view's terminal, which the view
// learned after it took the role: an acquire by the writer changes nothing else.
func (p *pane) tellColors(ctx context.Context, label string, colors *api.Colors) {
	p.mu.Lock()
	att, writer, told := p.att, p.writer, p.colors
	p.mu.Unlock()
	if att == nil || !writer || colors == nil || told != nil && *told == *colors {
		return
	}
	if _, err := att.Acquire(ctx, api.AcquireOptions{Label: label, Colors: colors}); err != nil {
		p.log.Debug("telling the session the terminal's colors failed", "err", err)
		return
	}
	p.mu.Lock()
	p.colors = colors
	p.mu.Unlock()
}

// release gives the writer role back.
func (p *pane) release(ctx context.Context) {
	p.mu.Lock()
	att, writer := p.att, p.writer
	p.writer = false
	p.mu.Unlock()
	if att != nil && writer {
		if err := att.Release(ctx); err != nil {
			p.log.Debug("releasing the writer role failed", "err", err)
		}
	}
}

// isWriter reports whether the view holds the writer role.
func (p *pane) isWriter() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writer
}

// wasTaken reports whether another client took the writer role.
func (p *pane) wasTaken() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taken
}

// send writes typed bytes as the writer; it does nothing without the role.
func (p *pane) send(ctx context.Context, b []byte) {
	p.mu.Lock()
	att, writer := p.att, p.writer
	p.mu.Unlock()
	if att == nil || !writer || len(b) == 0 {
		return
	}
	if err := att.Send(ctx, api.Input{Data: b}); err != nil {
		p.log.Debug("sending input failed", "err", err)
	}
}

// resize changes the session's size as its writer.
func (p *pane) resize(ctx context.Context, cols, rows int) {
	p.mu.Lock()
	att, writer := p.att, p.writer
	p.mu.Unlock()
	if att == nil || !writer || cols <= 0 || rows <= 0 {
		return
	}
	if err := att.Send(ctx, api.Resize{Cols: cols, Rows: rows}); err != nil {
		p.log.Debug("resizing failed", "err", err)
	}
}

// takeEffects returns what the program sent for the terminal since the last call.
func (p *pane) takeEffects() []effect {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.effects
	p.effects = nil
	return e
}

// takeExited reports, once, that the pane's attach ended with its program and none opened since.
func (p *pane) takeExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.exited && p.att == nil
	p.exited = false
	return was
}

// close ends the pane's streams.
func (p *pane) close(ctx context.Context) {
	p.cancel()
	p.mu.Lock()
	att := p.att
	p.att = nil
	p.mu.Unlock()
	if att != nil {
		_ = att.Close(ctx)
	}
	_ = p.rep.Close()
}
