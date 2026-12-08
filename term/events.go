package term

import (
	"time"

	"github.com/nmeilick/wisp/api"
)

// Sink receives a terminal's events. Terminal calls it synchronously on the goroutine that called Write, Resize,
// Reset, or a setter, after the engine call returned and the change was settled, so a sink may read the terminal
// (Screen, Info, Commands, ...) but must not call Write, Resize, Reset, Snapshot, Compact, Rebuild, Input, the setters,
// or Close from inside Event.
type Sink interface {
	Event(e Event)
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(Event)

// Event calls f.
func (f SinkFunc) Event(e Event) { f(e) }

// Event is one of the event types below. Offset fields are output offsets (raw bytes since the session started), so
// a consumer can place the event in order with the output it forwards: the event happened after the output up to
// Offset and before the output after it.
type Event interface{ isEvent() }

// Changed reports that sections of the session object changed. It comes at most once per call into the terminal,
// after every other event of that call.
type Changed struct {
	Sections []api.Section
	Seq      uint64
}

// Bell reports BEL.
type Bell struct {
	Offset uint64
	At     time.Time
}

// TitleChanged reports a new title (OSC 0 or 2), cleaned of control characters.
type TitleChanged struct {
	Title  string
	Offset uint64
}

// DirChanged reports a new working directory (OSC 7).
type DirChanged struct {
	Dir    api.WorkDir
	Offset uint64
}

// Notified reports a desktop notification (OSC 9 or 777).
type Notified struct {
	Notification api.Notification
	Offset       uint64
}

// Progress reports a progress report (OSC 9;4). Percent is 0 to 100, or -1 when the program gave none.
type Progress struct {
	State   string // "remove", "set", "error", "indeterminate", "pause"
	Percent int
	Offset  uint64
}

// Clipboard reports a clipboard write (OSC 52). It is delivered only when the clipboard policy is
// api.ClipboardAllow; otherwise the write is dropped and the program is told it was denied.
type Clipboard struct {
	// Location is "c" (the standard clipboard), "s" (selection), or "p" (primary).
	Location string
	// Data is the text to place; empty means clear the clipboard.
	Data   []byte
	Offset uint64
}

// ModeChanged reports new terminal modes, alternate screen, hidden input, or tty flags. It carries the complete
// state, as an attach stream's mode frame does.
type ModeChanged struct {
	Mode   api.Mode
	Offset uint64
}

// Marked reports a mark the program placed with the mark escape sequence (see the package documentation).
type Marked struct {
	Mark api.Marked
}

// CommandBoundary reports a shell command boundary from OSC 133, in order with the output.
type CommandBoundary struct {
	Mark api.CommandMark
}

// CommandEnded reports a finished command record.
type CommandEnded struct {
	Command api.Command
}

// AlertHit reports a recorded alert hit.
type AlertHit struct {
	Hit api.AlertHit
}

func (Changed) isEvent()         {}
func (Bell) isEvent()            {}
func (TitleChanged) isEvent()    {}
func (DirChanged) isEvent()      {}
func (Notified) isEvent()        {}
func (Progress) isEvent()        {}
func (Clipboard) isEvent()       {}
func (ModeChanged) isEvent()     {}
func (Marked) isEvent()          {}
func (CommandBoundary) isEvent() {}
func (CommandEnded) isEvent()    {}
func (AlertHit) isEvent()        {}

// sectionSet collects changed sections in a call.
type sectionSet uint16

func sectionBit(s api.Section) sectionSet {
	for i, k := range api.Sections() {
		if k == s {
			return 1 << i
		}
	}
	return 0
}

func (s *sectionSet) add(secs ...api.Section) {
	for _, k := range secs {
		*s |= sectionBit(k)
	}
}

func (s sectionSet) list() []api.Section {
	var out []api.Section
	for i, k := range api.Sections() {
		if s&(1<<i) != 0 {
			out = append(out, k)
		}
	}
	return out
}
