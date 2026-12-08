package lua

import _ "embed"

// The built-in extensions' sources, compiled into the package.
var (
	//go:embed builtin/box.lua
	boxSource string
	//go:embed builtin/launcher.lua
	launcherSource string
	//go:embed builtin/assist.lua
	assistSource string
	//go:embed builtin/layout.lua
	layoutSource string
	//go:embed builtin/rail.lua
	railSource string
)

// LayoutSource returns the source of the built-in layout extension of a group's view: its actions place the running
// members side by side ("layout_vertical"), stacked ("layout_horizontal"), as tiles ("layout_tiles"), or show the one
// with the keyboard alone ("layout_zoom"), each pane framed. Run it scoped to the group with Config.NoTopics.
func LayoutSource() string { return layoutSource }

// RailSource returns the source of the built-in side rail of a group's view: its action "rail_toggle" shows or hides
// a band at the left that lists the members with their state, 18 columns wide, or 3 columns of icons in a window
// narrower than 100 columns; a click on a member gives it the keyboard. Run it like LayoutSource.
func RailSource() string { return railSource }

// BoxSource returns the source of the built-in box extension, which draws box frames for groups whose extensions
// draw none. Run it as an extension with a UI; the view asks it to paint through Runtime.DrawBoxFrame.
func BoxSource() string { return boxSource }

// LauncherSource returns the source of the built-in launcher, which lists every session and group, previews them,
// and acts on them. It needs Config.Launcher.
func LauncherSource() string { return launcherSource }

// AssistSource returns the source of the built-in assistant extension: it shows an assistant's open suggestion for
// the session in front with keys to accept (F9) or dismiss (F10) it, binds F12 to pause and resume the session's
// assistants, and shows a badge while they are paused. Drawn views of a single session run it; a group's view runs it
// only when the group lists it among its extensions, since acting in a group needs the group's keyboard. An optional
// second module named assistant_keys returns other keys, false for none: return {accept = "F9", pause = false}.
func AssistSource() string { return assistSource }
