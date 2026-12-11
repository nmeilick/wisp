package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn"
)

// attachFlags shape an attach, for attach itself and for run -a and respawn -a.
// historyRows returns the history an attach writes before its screen: the flag when it was given, else the config.
func (f *attachFlags) historyRows(cmd *cobra.Command, cfg *fileConfig) int {
	if cmd != nil {
		if flag := cmd.Flags().Lookup("history"); flag != nil && flag.Changed {
			return f.history
		}
	}
	return cfg.Attach.History
}

type attachFlags struct {
	readOnly      bool
	preview       bool
	force         bool
	noResize      bool
	noDetach      bool
	quiet         bool
	filterQueries bool
	key           string
	label         string
	onSlow        string
	history       int
	raw           bool
	drawn         bool
	menu          string
	bar           string
	stop          bool
	scripts       []string
	doubleTap     string
	pass          string
	altScreen     bool
	title         bool
	bgNotify      bool
	noKeys        bool

	// sizeFromTerminal is set by run -a when the session took this terminal's size, so the attach keeps following it.
	sizeFromTerminal bool
}

// define adds the flags; short forms only on attach itself, where they cannot collide with run's or respawn's.
func (f *attachFlags) define(fs *pflag.FlagSet, short bool) {
	s := func(x string) string {
		if short {
			return x
		}
		return ""
	}
	fs.BoolVarP(&f.readOnly, "read-only", s("r"), false, "only watch: keys other than the detach key are ignored")
	fs.BoolVar(&f.preview, "preview", false, "watch without counting as a viewer (for idle limits)")
	if short {
		fs.BoolVarP(&f.force, "force", "f", false, "take the writer role from the current writer")
	} else {
		fs.BoolVar(&f.force, "take", false, "with -a: take the writer role from the current writer")
	}
	fs.StringVarP(&f.key, "key", s("k"), "", "the detach key: ^X, <C-x>, Ctrl-X, or one character (default ^Q)")
	fs.StringVar(&f.label, "label", "", "what this writer calls itself (default: the terminal's name)")
	fs.BoolVar(&f.noResize, "no-resize", false, "never resize the session to this terminal")
	fs.BoolVar(&f.noDetach, "no-detach", false, "the detach key goes to the program while this attach writes")
	fs.IntVar(&f.history, "history", 0, "first write the last N rows of history")
	fs.BoolVar(&f.filterQueries, "filter-queries", false, "remove terminal queries from the output")
	fs.StringVar(&f.onSlow, "on-slow", "", "when this terminal reads too slowly: resync (default), end, or retain")
	fs.BoolVarP(&f.quiet, "quiet", s("q"), false, "print no detach message")
	fs.BoolVar(&f.raw, "raw", false, "pass the program's output through instead of drawing it ([attach] raw)")
	fs.BoolVar(&f.drawn, "drawn", false, "draw the session even when the config file sets raw = true")
	fs.StringVar(&f.menu, "menu", "", "drawn: off makes the detach key detach instead of opening the menu (session, full)")
	fs.StringVar(&f.bar, "bar", "", "drawn: the status bar: auto (default: shown while it has something to say), always, or off")
	fs.BoolVar(&f.stop, "stop", false, "drawn: stop the session when this view ends without its end")
	fs.StringArrayVar(&f.scripts, "script", nil, "drawn: run the Lua extension FILE (FILE,MODULE.lua,... for modules)")
	if !short {
		// run and respawn take the drawn view's settings from the config file; their own flags (run --title) differ.
		return
	}
	fs.StringVar(&f.doubleTap, "double-tap", "", "drawn: the detach key pressed again in the menu: send (default), detach, or close")
	fs.StringVar(&f.pass, "pass", "", "drawn: what of the output reaches this terminal: bell, notifications, clipboard, links, or none")
	fs.BoolVar(&f.altScreen, "alt-screen", false, "drawn: always draw on the alternate screen, leaving the scrollback alone")
	fs.BoolVar(&f.title, "title", false, "drawn: set the window title to the session while attached")
	fs.BoolVar(&f.bgNotify, "background-notify", false,
		"drawn: send a desktop notification when another session comes to need you")
	fs.BoolVar(&f.noKeys, "no-keys", false, "drawn, with -r: take no key but the detach key")
}

func (a *app) attachCommand() *cobra.Command {
	var f attachFlags
	var group, endWith string
	var keepEnded bool
	cmd := &cobra.Command{
		Use:   "attach [<session> | -] | --group NAME [MEMBER]",
		Short: "connect this terminal to a session or group live",
		Long: `Shows the session in this terminal and keeps it live. By default the view is drawn: wisp paints the session
from its own copy of the screen, with the menu (the detach key, Ctrl-q unless -k, ` + a.prefix + `KEY, or key in [attach]
says otherwise: d detaches, ? helps, Space searches actions and sessions), an optional bar, boxes that 'run --over' starts over the session, and Lua
extensions (--script, and a group's own). The view is the session's writer and fits it to this terminal; -r only
watches, -f takes the writer role from another client. --raw passes the program's output through as written instead,
and its detach key detaches at once.

--group NAME shows a group with its extensions, MEMBER (or the lowest number) in front; --end-with SESSION ends the
view when that session ends, with its exit code. --stay-on-ended keeps the view on a member that ended, with its last
screen, until it is started again or removed, instead of moving on or ending when no member runs. Without a session
or group, attach opens the launcher, as a bare 'wisp' does. '-' attaches to the session you detached from last on
this server. -r in a terminal opens the launcher's viewer of the session; --no-keys makes it take no key but the
detach key, for a caller that lets someone only watch.

The drawn view draws on the normal screen, so rows that leave the session's screen go into this terminal's
scrollback, and on the alternate screen while the program is on its own, while a box has the keys, or always with
--alt-screen. --history N first writes the last N older rows. --pass says what of the output reaches this terminal
(bell, notifications, clipboard, links; default all), --title sets the window title, --double-tap says what the
detach key does when pressed again in the menu, --no-detach keeps it from detaching while this attach writes, and
--menu full adds the launcher (L) to the menu, beside the session list (l) and the jump to the session that needs
you (!) that every menu has. In the menu, / searches
and copies the history, Tab shows every session as tiles, and in a group's view | - t z split the members and g
shows a side rail; [attach] bar_position puts the bar at the bottom, the top, or in a corner pill. While attached, the
bell rings once when another session comes to need you ('bell = false' in [attach] keeps it quiet), and
--background-notify also sends a desktop notification that names it and why.

Outside a terminal, attach -r writes the session's output as it comes until the session ends; a writer needs a
terminal.

exit codes (the exception to the codes other commands use): 0 detached; N the program exited with N (128+n when a
signal ended it); 1 an error, or with --raw the writer role is taken (a drawn view shows the session read-only
then); 2 bad arguments, or a writer outside a terminal; 4 the session was removed or lost.`,
		Example: `  wisp attach 2
  wisp attach build -r
  wisp attach build --raw -k ^A
  wisp attach --group dev db1 --bar auto
  wisp attach agent --script bar.lua`,
		Args: rangeArgs(0, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			term := a.terminal()
			if f.history < 0 || f.history > drawn.MaxHistory {
				return usage("--history %d: expected 0 to %d", f.history, drawn.MaxHistory)
			}
			if f.noKeys && !f.readOnly {
				return usage("--no-keys goes with -r")
			}
			if (group != "" || len(args) == 0) && f.raw {
				return usage("--raw goes with a session: a group and the launcher are always drawn")
			}
			if group != "" {
				if term == nil {
					return noTerminal("attach --group")
				}
				if len(args) > 1 {
					return usage("--group takes at most one MEMBER")
				}
				cfg, err := a.config(cmd)
				if err != nil {
					return err
				}
				o, err := a.drawnOptions(cmd, &f, cfg)
				if err != nil {
					return err
				}
				o.Group, o.EndWith, o.KeepEnded = group, endWith, keepEnded
				if len(args) == 1 {
					o.Front = args[0]
				}
				return a.drawnAttach(ctx, cmd, o, term)
			}
			if endWith != "" {
				return usage("--end-with goes with --group")
			}
			if keepEnded {
				return usage("--stay-on-ended goes with --group")
			}
			if len(args) == 0 {
				if term == nil {
					return a.forward(cmd, []string{"list"}, nil)
				}
				return a.launch(ctx, cmd, &f, term)
			}
			if len(args) > 1 {
				return usage("unexpected argument %q", args[1])
			}
			ref := args[0]
			if ref == "-" {
				last, err := a.lastDetached(ctx)
				if err != nil {
					return err
				}
				ref = last
			}
			s, err := a.session(ctx, ref)
			if err != nil {
				return err
			}
			return a.attachTo(ctx, cmd, s, &f, term)
		},
	}
	f.define(cmd.Flags(), true)
	cmd.Flags().StringVar(&group, "group", "", "show group NAME in a drawn view")
	cmd.Flags().StringVar(&endWith, "end-with", "", "with --group: end when SESSION ends, with its exit code")
	cmd.Flags().BoolVar(&keepEnded, "stay-on-ended", false, "with --group: stay on members that ended until they start again or are removed")
	cmd.Flags().BoolVar(&f.quiet, "quiet-detach", false, "print nothing on detach (as -q)")
	return cmd
}

// Terminal state an attach leaves behind is reset on exit: modes a program may have turned on (mouse reports,
// bracketed paste, focus events, application keys, the kitty keyboard protocol, modifyOtherKeys, a hidden cursor),
// then the normal screen if it was on the alternate one. The server sends no mode frame at the start of an attach, so
// the reset cannot depend on what this attach saw. The kitty reset pops the whole stack (a program may have pushed
// several levels) and then zeroes the flags of the main level, as the drawn view does.
const terminalReset = "\x1b[0m\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l\x1b[?2004l\x1b[?1l\x1b>" +
	"\x1b[<99u\x1b[=0;1u\x1b[>4;0m\x1b[?25h"

// attachTo attaches this terminal to a session: drawn by default in a terminal, plain with --raw or outside one.
func (a *app) attachTo(ctx context.Context, cmd *cobra.Command, s wisp.Session, f *attachFlags, term Terminal) error {
	cfg, err := a.config(cmd)
	if err != nil {
		return err
	}
	if f.raw && f.drawn {
		return usage("give --raw or --drawn, not both")
	}
	if term != nil && useDrawn(f, cfg) {
		if f.filterQueries || f.onSlow != "" {
			return usage("--filter-queries and --on-slow go with --raw")
		}
		if f.noKeys && !f.readOnly {
			return usage("--no-keys goes with -r")
		}
		if f.readOnly && !f.preview && f.history != 0 {
			return usage("--history goes with a writer, or with -r outside a terminal")
		}
		o, err := a.drawnOptions(cmd, f, cfg)
		if err != nil {
			return err
		}
		if f.readOnly && !f.preview {
			// Read-only in a terminal is the launcher's viewer of the one session.
			info, err := s.Status(ctx)
			if err != nil {
				return err
			}
			return a.launchWith(ctx, cmd, o, term, launchExtra{only: info.Number, noKeys: f.noKeys})
		}
		o.Session = string(s.ID())
		return a.drawnAttach(ctx, cmd, o, term)
	}
	if f.stop || len(f.scripts) > 0 || f.menu != "" || f.bar != "" || f.doubleTap != "" || f.pass != "" ||
		f.altScreen || f.title || f.bgNotify || f.noKeys {
		return usage("--stop, --script, --menu, --bar, --double-tap, --pass, --alt-screen, --title, " +
			"--background-notify, and --no-keys go with a drawn attach in a terminal")
	}
	return a.plainAttach(ctx, cmd, s, f, term, cfg)
}

// plainAttach passes the session's output through to this terminal as written.
func (a *app) plainAttach(ctx context.Context, cmd *cobra.Command, s wisp.Session, f *attachFlags, term Terminal,
	cfg *fileConfig) error {
	if self := a.env("SESSION"); self != "" && self == string(s.ID()) {
		return usage("a session cannot be attached from its own terminal")
	}
	keySpec := setting(f.key, f.key != "", a.env("KEY"), cfg.Attach.Key)
	escape := byte(0x11)
	if keySpec != "" {
		k, err := parseEscapeKey(keySpec)
		if err != nil {
			return usage("%v", err)
		}
		escape = k
	}
	o := api.AttachOptions{
		Force: f.force, History: f.historyRows(cmd, cfg),
		FilterQueries: f.filterQueries || cfg.Attach.FilterQueries,
	}
	switch slow := setting(f.onSlow, f.onSlow != "", "", cfg.Attach.OnSlow); slow {
	case "":
	case "resync", "end", "retain":
		o.OnSlow = api.OnSlow(slow)
	case "disconnect":
		o.OnSlow = api.OnSlowEnd
	default:
		return usage("--on-slow %q: expected resync, end, or retain", slow)
	}
	switch {
	case f.preview:
		o.Role = api.RolePreview
	case f.readOnly:
		o.Role = api.RoleViewer
	default:
		o.Role = api.RoleWriter
	}
	if f.force && o.Role != api.RoleWriter {
		return usage("-f goes with a writer attach, not with -r or --preview")
	}
	if term == nil {
		if o.Role == api.RoleWriter {
			return usage("a writer attach needs a terminal; use -r to stream the output, or 'view' and 'wait'")
		}
		o.FilterQueries = true
		return a.streamOutput(ctx, s, o)
	}
	if o.Role == api.RoleWriter {
		o.Label = f.label
		if o.Label == "" {
			o.Label = term.Name()
		}
		if !f.noResize {
			if c, r, err := term.Size(); err == nil && c > 0 && r > 0 {
				o.Cols, o.Rows = min(c, api.MaxCols), min(r, api.MaxRows)
			}
		}
	}
	att, err := s.Attach(ctx, o)
	if err != nil {
		if errors.Is(err, api.CodeBusy) {
			return fail("another client writes to this session; -f takes over")
		}
		return err
	}
	ses := &attachSession{a: a, ctx: ctx, s: s, att: att, term: term, escape: escape, flags: f}
	ses.writer.Store(o.Role == api.RoleWriter)
	return ses.run()
}

// streamOutput writes a viewer's output to stdout until the session ends: attach -r outside a terminal.
func (a *app) streamOutput(ctx context.Context, s wisp.Session, o api.AttachOptions) error {
	att, err := s.Attach(ctx, o)
	if err != nil {
		return err
	}
	defer func() { _ = att.Close(context.WithoutCancel(ctx)) }()
	var exit *api.Exit
	for {
		fr, err := att.Recv(ctx)
		if err == io.EOF {
			return endError(api.End{Reason: api.EndClosed}, exit)
		}
		if err != nil {
			return err
		}
		switch x := fr.(type) {
		case api.Output:
			_, err = a.stdout.Write(x.Data)
		case api.Redraw:
			_, err = a.stdout.Write(x.Data)
		case api.Exited:
			e := x.Exit
			exit = &e
		case api.End:
			return endError(x, exit)
		}
		if err != nil {
			return err
		}
	}
}

// attachSession is one interactive attach.
type attachSession struct {
	a      *app
	ctx    context.Context
	s      wisp.Session
	att    wisp.Attachment
	term   Terminal
	escape byte
	flags  *attachFlags
	// writer is read by the key reader while the frame loop may clear it when another client takes the role.
	writer atomic.Bool

	altScreen bool
	exit      *api.Exit
	pushed    bool // what the terminal showed went into its scrollback
}

func (x *attachSession) run() error {
	restore, err := x.term.MakeRaw()
	if err != nil {
		_ = x.att.Close(context.WithoutCancel(x.ctx))
		return fail("setting up the terminal: %v", err)
	}
	ctx, cancel := context.WithCancel(x.ctx)
	defer cancel()
	// Frames and the receive error share one channel, so the end frame is never overtaken by the EOF after it.
	frames := make(chan received, 64)
	go func() {
		for {
			fr, err := x.att.Recv(ctx)
			select {
			case frames <- received{fr, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
			if _, end := fr.(api.End); end {
				return
			}
		}
	}()
	detach := make(chan struct{})
	keys := make(chan []byte, 16)
	go x.readKeys(ctx, keys, detach)
	resized, stopResize := x.term.Resized()
	defer stopResize()

	result := func() error {
		for {
			select {
			case it := <-frames:
				if it.err == io.EOF {
					return x.endResult(api.End{Reason: api.EndClosed})
				}
				if it.err != nil {
					return it.err
				}
				if done, err := x.frame(it.f); done {
					return err
				}
			case b := <-keys:
				if x.writer.Load() {
					if err := x.att.Send(ctx, api.Input{Data: b}); err != nil {
						return err
					}
				}
			case <-resized:
				if x.writer.Load() && !x.flags.noResize {
					if c, r, err := x.term.Size(); err == nil && c > 0 && r > 0 {
						_ = x.att.Send(ctx, api.Resize{Cols: min(c, api.MaxCols), Rows: min(r, api.MaxRows)})
					}
				}
			case <-detach:
				_ = x.att.Close(context.WithoutCancel(ctx))
				return errDetached
			case <-ctx.Done():
				_ = x.att.Close(context.WithoutCancel(x.ctx))
				return ctx.Err()
			}
		}
	}()
	reset := terminalReset
	if x.altScreen {
		reset += "\x1b[?1049l"
	}
	_, _ = io.WriteString(x.term, reset)
	restore()
	if x.writer.Load() {
		_, _ = x.s.Ack(context.WithoutCancel(x.ctx), api.Ack{})
	}
	if errors.Is(result, errDetached) {
		x.a.rememberDetached(string(x.s.ID()))
		if !x.flags.quiet {
			fmt.Fprintf(x.a.stderr, "\r\n[detached from %s]\r\n", x.s.ID())
		}
		return nil
	}
	return result
}

var errDetached = errors.New("detached")

// received is one result of a stream's Recv.
type received struct {
	f   api.Frame
	err error
}

// readKeys reads the terminal and forwards keys, watching for the detach key (see detacher).
func (x *attachSession) readKeys(ctx context.Context, keys chan<- []byte, detach chan<- struct{}) {
	d := detacher{key: x.escape}
	buf := make([]byte, 4096)
	send := func(b []byte) bool {
		if len(b) == 0 {
			return true
		}
		select {
		case keys <- b:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		n, err := x.a.readKeys(ctx, x.term, buf)
		if err != nil || ctx.Err() != nil {
			return
		}
		data := append([]byte(nil), buf[:n]...)
		if x.writer.Load() && x.flags.noDetach {
			if !send(data) {
				return
			}
			continue
		}
		fwd, hit := d.feed(data)
		if !send(fwd) {
			return
		}
		if hit {
			close(detach)
			return
		}
	}
}

// frame handles one frame from the server; done reports the end of the attach.
func (x *attachSession) frame(fr api.Frame) (done bool, err error) {
	switch f := fr.(type) {
	case api.Reset:
		x.altScreen = f.AltScreen
		if !x.pushed {
			// Line feeds from the cursor push what the terminal shows, down to the cursor's
			// row, into its scrollback before the session's screen replaces it.
			x.pushed = true
			if _, rows, serr := x.term.Size(); serr == nil && rows > 0 {
				_, err = io.WriteString(x.term, "\x1b[0m"+strings.Repeat("\n", min(rows, api.MaxRows)))
			}
		}
		if err == nil {
			_, err = io.WriteString(x.term, "\x1b[0m\x1b[H\x1b[2J")
		}
	case api.Redraw:
		_, err = x.term.Write(f.Data)
	case api.Output:
		_, err = x.term.Write(f.Data)
	case api.Mode:
		x.altScreen = f.AltScreen
	case api.Writer:
		if f.Change == api.WriterTaken && x.writer.Load() {
			x.writer.Store(false)
			label := "another client"
			if f.Writer != nil {
				label = writerName(f.Writer)
			}
			_, _ = fmt.Fprintf(x.term, "\r\n[%s took over writing; watching now]\r\n", label)
		}
	case api.Exited:
		e := f.Exit
		x.exit = &e
	case api.ErrorFrame:
		if f.Error != nil && f.Error.Code == api.CodeEnded {
			return false, nil
		}
	case api.End:
		return true, x.endResult(f)
	}
	return false, err
}

// endResult turns the end of the stream into attach's exit: the program's own code when it exited.
func (x *attachSession) endResult(e api.End) error {
	return endError(e, x.exit)
}

func endError(e api.End, exit *api.Exit) error {
	switch e.Reason {
	case api.EndExited:
		if exit == nil {
			return nil
		}
		switch {
		case exit.EndedBy == api.EndedByLost:
			return exitWith(exitEnded, "the session was lost")
		case exit.Code != nil:
			return exitWith(exitCodeOfProgram(*exit.Code), "")
		case exit.Signal != "":
			if n := signalNumber(exit.Signal); n > 0 {
				return exitWith(128+n, "")
			}
			return exitWith(exitError1, "")
		}
		return nil
	case api.EndRemoved:
		return exitWith(exitEnded, "the session was removed")
	case api.EndDetached, api.EndClosed:
		return nil
	case api.EndTooSlow:
		return fail("this terminal read too slowly and fell behind")
	case api.EndShutdown:
		return fail("the server shut down")
	}
	if e.Error != nil {
		return e.Error
	}
	return fail("the attach ended (%s)", e.Reason)
}

// exitCodeOfProgram passes a program's exit code on. On Unix only the low byte can be an exit status, so a code whose
// low byte is 0 but that is not 0 becomes 1, never success; Windows keeps full 32-bit codes.
func exitCodeOfProgram(code int) int {
	if runtime.GOOS == "windows" || code == 0 {
		return code
	}
	if code&0xff == 0 {
		return 1
	}
	return code & 0xff
}
