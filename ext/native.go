// Package ext lets a host draw native extensions in a Wisp terminal. The host supplies trusted Go code
// when attaching a view. Only the host can register it. The view provides no session input or screen reader.
package ext

import (
	"context"

	"github.com/nmeilick/wisp/api"
)

// Native creates a fresh extension for one view. The factory and all callbacks run serially on the view's
// event loop and must return promptly. Run slow work separately, stop it when ctx ends, and call View.Redraw
// to let Update pick up the result. A factory that returns an error must clean up its own resources.
type Native func(ctx context.Context, view View) (Callbacks, error)

// State describes the session in front without exposing its contents. Member is empty for a single session.
// Cursor is relative to the session. HiddenInput is meaningful only when HiddenInputKnown is true.
type State struct {
	Session                       api.ID
	Member                        string
	Cursor                        api.Cursor
	AltScreen                     bool
	Writer                        bool
	HiddenInput, HiddenInputKnown bool
}

// PaletteAction names a command in the view's command palette.
type PaletteAction struct {
	ID, Label string
}

// Callbacks handles one view. Each callback is optional.
type Callbacks struct {
	// Update runs before painting, initially and after a redraw request or a change to State, focus or layout.
	Update func(State)
	// Draw paints a band or layer. Use the canvas only during this call. Make layout changes outside Draw.
	Draw func(id int, c Canvas)
	// DrawBoxFrame paints a box frame. Return false to use the built-in frame.
	DrawBoxFrame func(c Canvas, box BoxInfo) bool
	// Bindings consumes the listed function keys and Ctrl or Alt chords at window level (for example "F7").
	// Ordinary typing and unbound keys go straight to the session.
	Bindings map[string]func()
	// Key receives named keys only while this extension's layer has the keyboard.
	Key func(key string, layer int)
	// Paste receives bracketed paste only while this extension's layer has the keyboard.
	Paste func(text string, layer int)
	// Click receives a click on a positive span ID, with 1-based coordinates within the surface.
	Click func(id, span, row, col int)
	// LayerClosed runs when the person dismisses a modal layer with the view's close key.
	LayerClosed func(id int)
	// Palette lists commands for RunAction. The view also runs named actions for its built-in layouts.
	Palette   []PaletteAction
	RunAction func(id, arg string) bool
	// Close runs once after context cancellation, before the view returns.
	Close func()
}
