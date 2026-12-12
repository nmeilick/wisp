package drawn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/ext"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// DefaultDetachKey is the detach key when Options.DetachKey is empty.
const DefaultDetachKey = "Ctrl-q"

// DoubleTapWindow is how soon a second press of the detach key must follow the first to count as a double press
// (Options.TapToSend).
const DoubleTapWindow = 400 * time.Millisecond

// inputTimeout bounds the requests the view makes on the person's behalf, such as a mouse report sent as input.
const inputTimeout = 10 * time.Second

// Options configure a drawn view.
type Options struct {
	// Session is a reference to the session to show. Give it or Group.
	Session string
	// Group shows a group: its extensions draw around its members, and the member Front (by default the one with
	// the lowest number) is in front with the keyboard.
	Group string
	Front string
	// EndWith, with Group, ends the view when this session (a reference) ends, with its exit.
	EndWith string
	// KeepEnded, with Group, keeps the view open while ended members remain. By default a member that ends gives
	// the keyboard to the running member with the lowest number, and the view ends when none runs. With KeepEnded
	// the member stays in front with its last screen, and the bar says how it ended, until the person moves to
	// another member, an extension starts it again, or it is removed; the view ends once the last member is
	// removed. Extensions see the end in the member's state, so they can offer to close or start it again.
	KeepEnded bool

	// DetachKey is the key that opens the menu, or detaches with NoMenu, as people write it: "Ctrl-q", "^Q",
	// "<C-q>", "F12", or one character. Empty means DefaultDetachKey. While boxes are over the session, it sets the
	// open box aside or opens a waiting one first.
	DetachKey string
	// NoMenu makes the detach key detach (after closing an extension's modal layer) instead of opening the menu.
	NoMenu bool
	// Menu is what the menu offers: MenuSession (the default) or MenuFull, which adds the launcher and a jump to the
	// session that needs the person.
	Menu MenuMode
	// DoubleTap is what the detach key does when pressed again while the menu is open: DoubleTapSend (the default)
	// types it into the session, DoubleTapDetach detaches, and DoubleTapClose closes the menu.
	DoubleTap DoubleTap
	// TapToSend, with NoMenu, sends the detach key to the program when it is pressed twice within DoubleTapWindow.
	// A single press still detaches, once the window has passed without a second press; another key pressed in
	// the window detaches at once and is not sent.
	TapToSend bool
	// NoDetach keeps the detach key from detaching while the view writes; the menu's d says so instead.
	NoDetach bool
	// KeepBoxOnEsc sends Esc to the program of the open box instead of setting the box aside, for programs that need
	// Esc (vim, fzf). The detach key and the menu still set the box aside.
	KeepBoxOnEsc bool
	// NoBar leaves out the view's bar at the bottom of the window; Bar says when it shows (BarAuto by default).
	NoBar bool
	Bar   BarMode
	// BarPosition is where the bar shows: BarBottom (the default), BarTop, or BarPill, a small pill at the bottom
	// right that takes no row and grows to say what the bar would when there is news.
	BarPosition BarPosition
	// Theme is the look of what the view draws itself: "auto" (the default: dark or light after the terminal's
	// background), "dark", "light", or "mono" (bold, underline, and inverse only, as with NO_COLOR).
	Theme string
	// Glyphs is which characters the view draws with: "unicode" (the default), "ascii", or "nerd" (Nerd Font icons,
	// which the person must have installed). "ascii" also shows the sessions' box drawing and block elements as
	// ASCII look-alikes and places the cursor anew after their other characters that are not plain ASCII
	// (compose.Caps.AmbiguousWide), for a terminal that draws ambiguous characters two cells wide.
	Glyphs string
	// Colors overrides the color tier the view takes the terminal to show, for what it draws and for the sessions'
	// own colors: "truecolor", "256", "16", or "mono"; empty means what the environment and the terminal say.
	Colors string
	// Motion controls built-in movements and native extension animations. "auto" (the default) follows
	// terminal speed. "off" shows the final state immediately.
	Motion string
	// ProdEnv lists the values of a session's "env" meta key that mark it as production: the bar always shows it
	// with a colored edge and badge, keys are held for a moment after they move into it, and boxes over it wait to be
	// opened instead of taking the keyboard. Nil means "prod" and "production".
	ProdEnv []string
	// Getenv reads the environment variables that tell what the terminal shows (TERM, COLORTERM, NO_COLOR, TMUX);
	// nil means os.Getenv.
	Getenv func(string) string
	// AltScreen always draws on the terminal's alternate screen. By default the view draws on the normal screen, so
	// rows that leave the session's screen go into the terminal's own scrollback, and switches to the alternate
	// screen while the program is on its own, while a box takes the keys, while the session is larger than the
	// window, and while extensions place several sessions.
	AltScreen bool
	// History first writes the session's last History older rows (at most MaxHistory) into the terminal's
	// scrollback, above the session.
	History int
	// Withhold is what of the sessions' output never reaches the terminal: of the bell, notifications, clipboard
	// writes (which the session's clipboard policy lets through to attaches), and links. The view never passes a
	// clipboard read or a window title a program set.
	Withhold Pass
	// BellOthers rings the terminal's bell once when a session the view does not show in front comes to need the
	// person: a bell, a notification, or an alert hit nobody acknowledged, an end nobody saw, or a box that waits
	// over it. BackgroundNotify also sends a desktop notification (OSC 777) that names the session and why. Withhold
	// keeps either back.
	BellOthers       bool
	BackgroundNotify bool
	// Title sets the terminal's window title to the session while the view runs, and puts the old one back.
	Title bool
	// Pager shows a session's history with the terminal handed over, for the menu's p; nil leaves p out.
	Pager func(ctx context.Context, id api.ID) error
	// Quiet leaves out the line the view writes after it ends ("wisp: detached from #3 build").
	Quiet bool
	// Stop stops the sessions the view shows when it ends without their end: on detach, on a closed terminal, or
	// when ctx ends.
	Stop bool

	// ReadOnly only watches: the view never takes the writer role.
	ReadOnly bool
	// Force takes the writer role from another client instead of showing the session read-only.
	Force bool
	// Label is the writer label the view shows to other clients; empty means "drawn".
	Label string
	// NoResize leaves the session's size alone instead of fitting it to the window.
	NoResize bool

	// AssistantKeys are the keys of the built-in assistant extension in a single session's view.
	AssistantKeys AssistantKeys

	// Extensions run in the view and draw around the sessions, such as a group's bars and menus. A group's view also
	// runs the extensions the group declares (api.GroupSpec.Extensions), except those named here. Lua extensions run scoped
	// to the group or single session. Native extensions run as part of the host application.
	Extensions []Extension
	// Authorizer decides Lua extensions' calls; nil allows them everything the service allows.
	Authorizer wisp.Authorizer
	Principal  api.Principal
	// State keeps Lua extensions' wisp.state across views; nil keeps it for this view only.
	State func(extension string) lua.StateStore
	// OnExtensionDisabled, when set, is called once for each Lua extension the view disables for breaking its budgets
	// (err matches lua.ErrDisabled, and lua.ErrTimeBudget or lua.ErrMemoryBudget for the cause). It runs on a
	// goroutine of its own, and Attach waits for it before it returns, so it must not wait for Attach. Either way
	// the view shows a notice that names the extension.
	OnExtensionDisabled func(extension string, err error)

	// ReconnectFor is how long the view and its extensions try to open their streams again after the server went
	// away (a manager being replaced), before the view ends with HowUnreachable; zero means two minutes. An
	// in-process server that was shut down ends the view at once.
	ReconnectFor time.Duration

	// Logger receives the view's and its extensions' diagnostics; nil discards them. It must not write to the
	// view's terminal, where a line would land over the picture.
	Logger *slog.Logger

	// launcher, set by Launch, runs the built-in launcher in the view instead of a session.
	launcher *launcherHost
	// refuseBusy fails the attach when another client writes, instead of showing the session read-only.
	refuseBusy bool
	// onAlt says the terminal shows the alternate screen already, the launcher's: the view draws on it from the
	// start and stays on it when it ends, so the normal screen does not flash between the two.
	onAlt bool
	// contAlt says the view before this one, which the person switched away from in place, left the terminal on
	// the alternate screen: the view draws on it from the start, and leaves it as if it had gone there itself.
	contAlt bool
	// titleKept says the window title was pushed already, by the view before this one.
	titleKept bool
	// switched says the person switched to this view's session in place: its keys wait at the focus gate.
	switched bool
	// zoomFrom is the overview's tile the person chose this view's session from: its frame grows over the area.
	zoomFrom *compose.Rect
}

// AssistantKeys are the keys of the built-in assistant extension: Accept pastes an assistant's open suggestion,
// Dismiss withdraws it, and Pause pauses and resumes the session's assistants. Each is a function key ("F9") or a Ctrl
// chord ("Ctrl-G", "^G"); empty means the default (F9, F10, F12), and "off" binds no key, so the program gets it. A
// key that is the detach key is not bound.
type AssistantKeys struct {
	Accept, Dismiss, Pause string
}

// CheckAssistantKey reports why spec cannot be one of the AssistantKeys, or nil.
func CheckAssistantKey(spec string) error {
	_, err := assistantKey(spec)
	return err
}

// assistantKey returns the key name of spec, empty for "off".
func assistantKey(spec string) (string, error) {
	if strings.EqualFold(spec, "off") {
		return "", nil
	}
	name, ok := parseKeySpec(spec)
	if !ok || !strings.HasPrefix(name, "Ctrl-") && !(len(name) > 1 && name[0] == 'F') {
		return "", fmt.Errorf("%q is not a function key, a Ctrl chord, or off", spec)
	}
	return name, nil
}

// module returns the assistant_keys module the built-in assistant extension reads its keys from.
func (k AssistantKeys) module(detach string) (lua.Module, error) {
	var b strings.Builder
	b.WriteString("return {")
	for i, f := range []struct{ name, spec, def string }{
		{"accept", k.Accept, "F9"}, {"dismiss", k.Dismiss, "F10"}, {"pause", k.Pause, "F12"},
	} {
		if i > 0 {
			b.WriteString(", ")
		}
		spec := f.spec
		if spec == "" {
			spec = f.def
		}
		key, err := assistantKey(spec)
		if err != nil {
			return lua.Module{}, fmt.Errorf("drawn: the assistant's %s key: %w", f.name, err)
		}
		if key == detach {
			key = ""
		}
		if key == "" {
			fmt.Fprintf(&b, "%s = false", f.name)
			continue
		}
		// Key names are ASCII; %q of Go writes them as a valid Lua string.
		fmt.Fprintf(&b, "%s = %q", f.name, key)
	}
	b.WriteString("}")
	return lua.Module{Name: "assistant_keys", Source: b.String()}, nil
}

// MaxHistory bounds Options.History.
const MaxHistory = 100000

// MenuMode is what the view's menu offers.
type MenuMode string

// Menu modes.
const (
	MenuSession MenuMode = "session" // the session's actions
	MenuFull    MenuMode = "full"    // and the launcher, and a jump to the session that needs the person
)

// DoubleTap is what the detach key does while the menu is open.
type DoubleTap string

// What a second press does.
const (
	DoubleTapSend   DoubleTap = "send"
	DoubleTapDetach DoubleTap = "detach"
	DoubleTapClose  DoubleTap = "close"
)

// BarMode says when the view's bar shows.
type BarMode string

// Bar modes.
const (
	BarAlways BarMode = "always" // the bar takes the bottom row; a note that does not fit is cut
	// BarAuto shows the bar while it has something to say: always for a group, a production session, a recording,
	// hidden input, another client typing, or a note; a lone plain session shows a short note at the bottom right
	// for a moment after the view starts instead, taking no row.
	BarAuto BarMode = "auto"
	BarOff  BarMode = "off"
)

// BarPosition is where the view's bar shows.
type BarPosition string

// Bar positions.
const (
	BarBottom BarPosition = "bottom"
	BarTop    BarPosition = "top"
	BarPill   BarPosition = "pill"
)

// Pass is a set of what a session's output may pass to the terminal.
type Pass uint8

// What passes.
const (
	PassBell Pass = 1 << iota
	PassNotifications
	PassClipboard
	PassLinks
)

// Extension registers one extension for a drawn view. Supply either Lua Modules or a Native factory.
// Native runs trusted Go code compiled into the host, outside the Lua sandbox and authorizer.
type Extension struct {
	Name    string
	Modules []lua.Module
	Native  ext.Native

	// local marks a built-in extension of the view (the layout and the rail): it stays off the group's topics.
	local bool
}

// How says how a view ended.
type How string

// How a view ends.
const (
	HowDetached How = "detached" // the person detached, or the terminal closed
	HowExited   How = "exited"   // the session's program ended (with a group: the last running member's)
	HowEnded    How = "ended"    // the EndWith session ended
	HowRemoved  How = "removed"  // the session was removed
	HowLost     How = "lost"     // the session was lost: its holder died without reporting an end
	HowCanceled How = "canceled" // ctx ended
	// HowUnreachable: the server was shut down for good (an in-process server), or stayed unreachable for
	// Options.ReconnectFor; Result.Err says which.
	HowUnreachable How = "unreachable"
	// HowSwitch: the person asked for the launcher (Target empty) or for the session Target, which needs them
	// (MenuFull).
	HowSwitch How = "switch"
)

// Result says how a view ended.
type Result struct {
	How How
	// Session is the session whose end ended the view, or the one in front when it was detached.
	Session api.ID
	// Number is that session's number, Name its name.
	Number int
	Name   string
	// Exit is how its program ended, for HowExited and HowEnded.
	Exit *api.Exit
	// Err says why, for HowUnreachable: api.CodeClosed for an in-process server that was shut down, else why the
	// streams could not be opened again (the server stayed unreachable for Options.ReconnectFor, or refused).
	Err error
	// Code is the exit code a command should end with: 0 when detached or switching, the program's code when it
	// exited (128 plus the signal's number when a signal ended it), 4 when lost, 1 otherwise.
	Code int
	// Target is the session to switch to, for HowSwitch.
	Target api.ID

	inPlace  bool          // Attach shows Target next itself, on the screen the view draws on
	onAlt    bool          // the view that ended in place left the terminal on the alternate screen
	zoomFrom *compose.Rect // the overview's tile Target was chosen from
}

// Attach shows a session or a group on the host's terminal until the person detaches or the session ends. The view
// draws everything itself (see Options.AltScreen for which screen): the sessions' pictures (from replicas of them), the
// extensions' bands and layers, boxes over the session in front, the menu, and the bar. It takes the writer role of
// the session in front (unless ReadOnly) and passes the person's keys to it, fits it to the window, and gives the
// terminal back as it found it. See Console for how it reads t, and what of that reading outlives the call.
func Attach(ctx context.Context, svc wisp.Service, t Terminal, o Options) (Result, error) {
	if (o.Session == "") == (o.Group == "") && o.launcher == nil {
		return Result{}, errors.New("drawn: give a session or a group")
	}
	if o.EndWith != "" && o.Group == "" {
		return Result{}, errors.New("drawn: end-with goes with a group")
	}
	if o.History < 0 || o.History > MaxHistory {
		return Result{}, fmt.Errorf("drawn: history is 0 to %d rows", MaxHistory)
	}
	switch o.Menu {
	case "", MenuSession, MenuFull:
	default:
		return Result{}, fmt.Errorf("drawn: unknown menu %q", o.Menu)
	}
	switch o.DoubleTap {
	case "", DoubleTapSend, DoubleTapDetach, DoubleTapClose:
	default:
		return Result{}, fmt.Errorf("drawn: unknown double tap %q", o.DoubleTap)
	}
	switch o.Bar {
	case "", BarAlways, BarAuto, BarOff:
	default:
		return Result{}, fmt.Errorf("drawn: unknown bar mode %q", o.Bar)
	}
	switch o.BarPosition {
	case "", BarBottom, BarTop, BarPill:
	default:
		return Result{}, fmt.Errorf("drawn: unknown bar position %q", o.BarPosition)
	}
	for _, e := range o.Extensions {
		if e.Native == nil {
			continue
		}
		if err := api.CheckName(e.Name); err != nil {
			return Result{}, fmt.Errorf("drawn: native extension name: %w", err)
		}
		if len(e.Modules) != 0 {
			return Result{}, fmt.Errorf("drawn: extension %q has both Native and Modules", e.Name)
		}
	}
	if err := checkLook(o); err != nil {
		return Result{}, err
	}
	con, own := consoleFor(t)
	if own {
		defer con.pause()
	}
	for {
		var res Result
		v, err := newView(ctx, svc, con, o)
		if err == nil {
			res, err = v.run()
		}
		if err != nil && (v == nil || !v.entered) && (o.contAlt || o.titleKept) {
			// The session switched to could not be shown: give back the screen and title the views before it took.
			var out []byte
			if o.contAlt {
				out = append(out, resetKeys+leaveAlt+resetRest...)
			}
			if o.titleKept {
				out = append(out, titlePop...)
			}
			_, _ = con.Write(out)
		}
		if err != nil || !res.inPlace {
			return res, err
		}
		// The person switched to another session from the menu: it shows in a view like this one, on the same
		// screen, with no line between them and the window title kept. What the person asked of the first session
		// (stop it with the view, take its writer role) does not carry over to the one they switched to.
		o.Session, o.Group, o.Front, o.EndWith = string(res.Target), "", "", ""
		o.Stop, o.Force = false, false
		o.contAlt, o.titleKept, o.switched, o.zoomFrom = res.onAlt, o.Title, true, res.zoomFrom
	}
}

// checkLook checks the options of the view's look.
func checkLook(o Options) error {
	if _, err := compose.ParseThemeMode(o.Theme); err != nil {
		return fmt.Errorf("drawn: %w", err)
	}
	if _, err := compose.ParseGlyphs(o.Glyphs); err != nil {
		return fmt.Errorf("drawn: %w", err)
	}
	switch o.Motion {
	case "", "auto", "off":
	default:
		return fmt.Errorf("drawn: motion %q is not auto or off", o.Motion)
	}
	if o.Colors != "" {
		if _, err := compose.ParseColors(o.Colors); err != nil {
			return fmt.Errorf("drawn: %w", err)
		}
	}
	return nil
}

// exitCode is the code a command ends with for a program's end.
func exitCode(e *api.Exit) int {
	switch {
	case e == nil:
		return 0
	case e.Code != nil:
		return *e.Code
	case e.Signal != "":
		return 128 + signalNumber(e.Signal)
	}
	return 1
}

// signalNumber returns the number of a signal by name, as Linux numbers it; 0 for one it does not know.
func signalNumber(name string) int {
	for i, n := range []string{"", "SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE",
		"SIGKILL", "SIGUSR1", "SIGSEGV", "SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM"} {
		if n == name && i > 0 {
			return i
		}
	}
	return 0
}
