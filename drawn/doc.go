// Package drawn shows sessions on the host's own terminal by drawing them: the drawn attach, boxes over a session,
// the launcher, and (in subpackages) sweeps across terminal sizes and the start file.
//
// A drawn view never passes a program's output through. It follows each session it shows with a replica (package
// replica), stacks the sessions' pictures, the extensions' bands and layers (package ext), the boxes, and its own
// menu and bar in a compositor (package compose), and writes only what changed. The person's keys are decoded into
// the key names extensions use ("Enter", "Ctrl-C", "S-Tab") and passed to the session in front as its writer. The
// view draws on the terminal's normal screen where it can, so rows that leave the session's screen land in the
// terminal's own scrollback, and passes on the bell, notifications, and clipboard writes the programs send. After the
// keys move to another session or an extension's layer, keys are dropped until the terminal confirmed the move with a
// cursor report (the focus gate).
//
// Hosts can register trusted Go extensions with Extension.Native alongside Lua scripts. Each receives only
// view operations and the events it subscribes to. The host owns any further access to session data or services.
//
// The detach key opens the menu, a card above the bar with its keys in columns (d detach, r/w read-only or take
// control, p pager, / copy mode, which searches and copies the history, y copy the screen, R record, m mark, b bar,
// s send the key, ? help card, o/a/c boxes and layers, ! the next session that needs the person, l a list of all
// sessions by urgency, Tab the overview of all sessions as tiles, C the session's command records, and with MenuFull
// L the launcher). !, l, and the overview switch in place: Attach shows the other session next on the same screen.
// Space, or a character that is no menu key, starts a fuzzy search over the menu's actions, the extensions'
// palette actions, the group's members, and the other sessions. Where the card does not fit, the menu is a strip on
// the bottom row.
//
// In a group's view the menu's | - t z place the running members side by side, stacked, as tiles, or show the one
// with the keyboard alone, through the built-in layout extension (lua.LayoutSource); members placed so have frames,
// the one with the keyboard in the accent, and a click on another member gives it the keyboard. g shows or hides the
// built-in side rail (lua.RailSource), which lists the members.
//
// The bar (BarAuto by default) shows while it has something to say: the session's environment and host from its
// "env" and "host" meta keys, production marked (Options.ProdEnv), read-only, any recording, hidden input, another
// client typing, notes, and the other sessions that need the person. Keys that move into a production session are
// held for a moment by the focus gate, and boxes over one wait to be opened unless they ask for the keyboard at once.
//
// What the view draws itself follows a compose.Theme: the view starts from the environment's idea of the terminal,
// asks the terminal (compose.CapsQuery) without waiting, takes the replies out of the input, and upgrades the theme
// and the screen as they come. Options.Theme, Glyphs, and Motion set the look.
//
// Boxes are sessions started with api.Spec.Over over the session in front. A box that takes the keyboard opens when
// the person pauses typing (grab pause) or at once (grab now); keys are held back from both sessions until the
// terminal confirmed with a cursor report that the box is on the screen, and until they paused for half a second
// after that, so typing meant for one session never lands in the other. The view then attaches to the box as a
// viewer, which marks it shown, and takes its writer role, which marks it held. The detach key sets an open box
// aside, and opens a waiting one.
//
// Views run on any wisp.Service: in-process, the manager, or a remote server through package client.
package drawn
