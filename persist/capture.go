package persist

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// capture reads what a file keeps of an ended session. The picture comes from the redraw of an attach stream, the
// same bytes a viewer's reset carries, so it works for every kind of session and stays readable when the terminal
// engine changes between versions (an engine snapshot would not). When no stream can be opened (a lost session whose
// holder is gone, or the viewer limit), the session's styled screen with its scrollback stands in.
func capture(ctx context.Context, sess wisp.Session, in api.SessionInfo, maxHistory int) (*record, error) {
	r := &record{meta: meta{Info: in}}
	history := maxHistory
	if in.Terminal != nil {
		history = int(min(in.Terminal.History, int64(maxHistory)))
	}
	if err := captureRedraw(ctx, sess, history, r); err != nil {
		if err := captureScreen(ctx, sess, r); err != nil {
			return nil, err
		}
	}
	// Records and alerts are extras: a session that cannot list them is still worth keeping.
	r.Commands, _ = sess.Commands(ctx, api.CommandsQuery{})
	r.Alerts, _ = sess.Alerts(ctx)
	return r, nil
}

// captureRedraw collects the first reset and its redraw from a preview stream, which neither counts as a viewer nor
// writes.
func captureRedraw(ctx context.Context, sess wisp.Session, history int, r *record) error {
	a, err := sess.Attach(ctx, api.AttachOptions{Role: api.RolePreview, History: history})
	if err != nil {
		return err
	}
	defer a.Close(context.WithoutCancel(ctx))
	var reset *api.Reset
	var redraw bytes.Buffer
	for reset == nil || redraw.Len() < reset.Redraw {
		f, err := a.Recv(ctx)
		if err != nil {
			return err
		}
		switch f := f.(type) {
		case api.Reset:
			reset = &f
			redraw.Reset()
		case api.Redraw:
			if reset != nil {
				redraw.Write(f.Data)
			}
		case api.End:
			return fmt.Errorf("the stream ended before the redraw (%s)", f.Reason)
		}
	}
	if redraw.Len() != reset.Redraw {
		return errors.New("the redraw is longer than its reset announced")
	}
	r.Cols, r.Rows, r.AltScreen = reset.Cols, reset.Rows, reset.AltScreen
	r.Seq, r.Offset, r.History = reset.Seq, reset.Offset, reset.History
	r.Redraw = redraw.Bytes()
	return nil
}

// captureScreen stands in for a redraw with the styled text of the screen and its scrollback.
func captureScreen(ctx context.Context, sess wisp.Session, r *record) error {
	scr, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatVT, Scrollback: true})
	if err != nil {
		return err
	}
	lines := strings.Split(scr.Text, "\n")
	r.Cols, r.Rows, r.AltScreen, r.Seq = scr.Cols, scr.Rows, scr.AltScreen, scr.Seq
	if r.Info.Activity != nil {
		r.Offset = r.Info.Activity.Offset
	}
	r.History = max(len(lines)-scr.Rows, 0)
	var b bytes.Buffer
	b.WriteString(strings.Join(lines, "\r\n"))
	// Each line ends with a reset of its attributes; the cursor goes where the screen had it.
	fmt.Fprintf(&b, "\x1b[0m\x1b[%d;%dH", scr.Cursor.Row, scr.Cursor.Col)
	if !scr.Cursor.Visible {
		b.WriteString("\x1b[?25l")
	}
	r.Redraw = b.Bytes()
	return nil
}
