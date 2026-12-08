package drawn

import (
	"slices"
	"time"

	"github.com/nmeilick/wisp/compose"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// A group's view runs two built-in extensions besides the group's own: the layout (package ext/lua, LayoutSource),
// whose actions place the running members side by side, stacked, or as tiles, each in a frame, or show the member
// with the keyboard alone; and the side rail (RailSource), a band that lists the members. The menu's | - t z and g run
// their actions. A group that declares an extension of the same name replaces the built-in one.
//
// A pane placed with a frame shows its member's terminal inside a frame the view draws, in the accent while the
// member has the keyboard; a click on a pane that does not have the keyboard gives it the keyboard, through the focus
// gate like any move.

// replaceWait is how long framed panes keep their size after the area changed, for the layout to place them again,
// so each session is resized once.
const replaceWait = 150 * time.Millisecond

// builtinGroupExtensions returns the built-in extensions of a group's view that have, unlike exts, no extension of
// their name.
func builtinGroupExtensions(exts []Extension) []Extension {
	var out []Extension
	for _, b := range []Extension{
		{Name: "layout", Modules: []lua.Module{{Name: "layout", Source: lua.LayoutSource()}}, local: true},
		{Name: "rail", Modules: []lua.Module{{Name: "rail", Source: lua.RailSource()}}, local: true},
	} {
		if !slices.ContainsFunc(exts, func(e Extension) bool { return e.Name == b.Name }) {
			out = append(out, b)
		}
	}
	return out
}

// runExtensionAction runs the action id of the view's extension called name, for a menu key.
func (v *view) runExtensionAction(name, id string) {
	for _, x := range v.exts {
		if x.name != name {
			continue
		}
		if ok, err := x.rt.RunAction(v.ctx, id, ""); err != nil {
			v.log.Debug("an extension's action failed", "extension", name, "action", id, "err", err)
		} else if !ok {
			v.setNotice("the " + name + " extension has no " + id)
		}
		return
	}
}

// layoutAction returns the layout extension's action for a menu key; empty for another key.
func layoutAction(key string) string {
	switch key {
	case "|":
		return "layout_vertical"
	case "-":
		return "layout_horizontal"
	case "t":
		return "layout_tiles"
	case "z":
		return "layout_zoom"
	}
	return ""
}

// menuRuns reports whether a menu key runs the action id of the extension called name, so the palette lists it once.
func (v *view) menuRuns(name, id string) bool {
	if v.o.Group == "" {
		return false
	}
	switch name {
	case "layout":
		return slices.ContainsFunc([]string{"|", "-", "t", "z"}, func(k string) bool { return layoutAction(k) == id })
	case "rail":
		return id == "rail_toggle"
	}
	return false
}

// paneFrames are the frames the view draws around panes placed with one, by member.
type paneFrames struct {
	layers map[string]*compose.Layer
}

// inset returns r less a frame of one cell, or r when it is too small for one.
func inset(r compose.Rect) (compose.Rect, bool) {
	if r.Cols < 3 || r.Rows < 3 {
		return r, false
	}
	return compose.Rect{X: r.X + 1, Y: r.Y + 1, Cols: r.Cols - 2, Rows: r.Rows - 2}, true
}

// syncFrames draws the frames of the framed panes, outer rectangle by member, and takes the others off the picture.
func (v *view) syncFrames(framed map[string]compose.Rect) {
	if v.frames.layers == nil {
		v.frames.layers = map[string]*compose.Layer{}
	}
	for m, l := range v.frames.layers {
		if _, ok := framed[m]; !ok {
			v.comp.Remove(l)
			delete(v.frames.layers, m)
		}
	}
	th := v.theme
	for m, r := range framed {
		l := v.frames.layers[m]
		if l == nil {
			l = &compose.Layer{Own: true, Z: zPane - 1}
			v.frames.layers[m] = l
			v.comp.Add(l)
		}
		c := compose.NewCanvas(r.Cols, r.Rows)
		st, title := th.Style(compose.TokBorder), th.Style(compose.TokMuted)
		frame := th.Frame(false)
		if m == v.front {
			st, title = th.Style(compose.TokAccent), th.Style(compose.TokAccent)
			title.Bold = true
			frame = th.Frame(true)
		}
		c.Border(compose.Rect{Cols: r.Cols, Rows: r.Rows}, frame, st)
		if r.Cols > 6 {
			c.TextFit(2, 0, r.Cols-4, " "+m+" ", title)
		}
		l.Source, l.Rect, l.Hidden = c, r, false
	}
}

// framedPanes is how many panes show in frames.
func (v *view) framedPanes() int { return len(v.frames.layers) }

// focusClick gives the keyboard to the member whose pane or frame was clicked, when another member has it; it
// reports whether the click did that.
func (v *view) focusClick(l *compose.Layer) bool {
	if v.o.launcher != nil || v.o.Group == "" {
		return false
	}
	member := ""
	for m, fl := range v.frames.layers {
		if fl == l {
			member = m
		}
	}
	for _, p := range v.panes {
		if p.layer == l {
			member = p.member
		}
	}
	for _, p := range v.panes {
		if p.member == member && p.mirror {
			return false // a picture of its last rows, which never takes the keyboard
		}
	}
	if _, ok := v.members[member]; !ok || member == v.front {
		return false
	}
	v.switchFront(member)
	return true
}
