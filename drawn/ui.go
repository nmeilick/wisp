package drawn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// extension is one Lua extension running in the view.
type extension struct {
	name    string
	rt      *lua.Runtime
	builtin bool // the built-in box frame script, which draws frames for extensions that draw none
	frames  bool // the extension draws box frames itself
	local   bool // a built-in of the view (the layout, the rail), which binds no window keys
}

// surface is a band or layer an extension opened.
type surface struct {
	ext    *extension
	id     int
	band   bool
	bspec  lua.BandSpec
	lspec  lua.LayerSpec
	rect   compose.Rect // where the layout put it
	canvas *compose.Canvas
	spans  []spanRect
	layer  *compose.Layer
	dirty  bool
	order  int
}

// extUI is the lua.UI of one extension: the view as that extension sees it. Its methods run on the extension's
// goroutine and take the view's lock only briefly.
type extUI struct {
	v *view
	x *extension
}

var errBoxKeys = errors.New("a box has the keys")

func (u *extUI) Window() (int, int) {
	u.v.mu.Lock()
	defer u.v.mu.Unlock()
	return u.v.winCols, u.v.winRows
}

func (u *extUI) Area() lua.Rect {
	u.v.mu.Lock()
	defer u.v.mu.Unlock()
	a := u.v.areaShared
	return lua.Rect{Col: a.X + 1, Row: a.Y + 1, Cols: a.Cols, Rows: a.Rows}
}

func (u *extUI) Width(text string) int { return compose.TextWidth(text) }

func (u *extUI) Icon(name string) string {
	u.v.mu.Lock()
	defer u.v.mu.Unlock()
	return u.v.themeShared.Icon(name)
}

func (u *extUI) Place(member string, p lua.Placement) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.boxKeys {
		return errBoxKeys
	}
	if v.o.launcher != nil {
		// The launcher places any session by its ID, as a preview.
		if !api.ID(member).Valid(api.KindSession) {
			return fmt.Errorf("no session %q", member)
		}
		// It shows one session at a time: a placement replaces the one before, even one the script lost track of,
		// as when the time budget stopped a callback after its place and before it noted what it placed.
		for m := range v.places {
			if m != member {
				delete(v.places, m)
				delete(v.memberIDs, m)
			}
		}
		v.memberIDs[member] = api.ID(member)
	}
	if _, ok := v.memberIDs[member]; !ok {
		return fmt.Errorf("no member %q", member)
	}
	v.places[member] = p
	v.layoutDirty = true
	v.placing = true
	v.wakeLocked()
	return nil
}

func (u *extUI) Unplace(member string) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.boxKeys {
		return errBoxKeys
	}
	delete(v.places, member)
	if v.o.launcher != nil {
		delete(v.memberIDs, member)
	}
	v.layoutDirty = true
	v.placing = true
	v.wakeLocked()
	return nil
}

func (u *extUI) Focus(member string, layer int) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.boxKeys {
		return errBoxKeys
	}
	if layer != 0 {
		s := v.surfaceLocked(u.x, layer)
		if s == nil || s.band {
			return fmt.Errorf("no layer %d", layer)
		}
		v.focusLayer = s
	} else {
		if _, ok := v.memberIDs[member]; !ok {
			return fmt.Errorf("no member %q", member)
		}
		if v.places[member].LastRows > 0 {
			return fmt.Errorf("member %q shows only its last rows", member)
		}
		v.focusLayer = nil
		v.wantFront = member
	}
	v.wakeLocked()
	return nil
}

func (u *extUI) Focused() (string, string, int) {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case v.boxKeys:
		return "box", "", 0
	case v.focusLayer != nil && v.focusLayer.ext == u.x:
		return "layer", "", v.focusLayer.id
	case v.focusLayer != nil:
		return "layer", "", 0
	}
	return "member", v.frontShared, 0
}

func (u *extUI) PassKey(key string) error {
	v := u.v
	v.mu.Lock()
	if v.boxKeys {
		v.mu.Unlock()
		return errBoxKeys
	}
	id, ok := v.memberIDs[v.frontShared]
	v.mu.Unlock()
	if !ok {
		return errors.New("no member has the keyboard")
	}
	name, err := apiKeyName(key)
	if err != nil {
		return err
	}
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		defer cancel()
		// The extension types on the person's behalf, so the group's Type policy applies; the person's own keys go
		// through the pane's attach unmarked.
		b := api.Batch{Steps: []api.Step{{Keys: []string{name}}}, Display: v.o.Group != ""}
		if _, err := v.svc.Session(id).Input(ctx, b); err != nil {
			v.log.Debug("passing a key failed", "err", err)
		}
	}()
	return nil
}

func (u *extUI) OpenBand(id int, b lua.BandSpec) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	v.order++
	v.surfaces = append(v.surfaces, &surface{ext: u.x, id: id, band: true, bspec: b, dirty: true, order: v.order,
		layer: &compose.Layer{Own: true}})
	v.layoutDirty = true
	v.wakeLocked()
	return nil
}

func (u *extUI) OpenLayer(id int, l lua.LayerSpec) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.boxKeys && l.Modal {
		return errBoxKeys
	}
	v.order++
	s := &surface{ext: u.x, id: id, lspec: l, dirty: true, order: v.order, layer: &compose.Layer{Own: true}}
	v.surfaces = append(v.surfaces, s)
	if l.Modal {
		v.focusLayer = s
	}
	v.layoutDirty = true
	v.wakeLocked()
	return nil
}

func (u *extUI) MoveLayer(id int, l lua.LayerSpec) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.surfaceLocked(u.x, id)
	if s == nil || s.band {
		return fmt.Errorf("no layer %d", id)
	}
	s.lspec, s.dirty = l, true
	v.layoutDirty = true
	v.wakeLocked()
	return nil
}

func (u *extUI) Close(id int) error {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	for i, s := range v.surfaces {
		if s.ext == u.x && s.id == id {
			v.surfaces = append(v.surfaces[:i], v.surfaces[i+1:]...)
			if v.focusLayer == s {
				v.focusLayer = v.topModalLocked()
			}
			v.closed = append(v.closed, s)
			v.layoutDirty = true
			v.wakeLocked()
			return nil
		}
	}
	return nil
}

func (u *extUI) CustomBoxFrames(on bool) {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if !u.x.builtin {
		u.x.frames = on
	}
	v.wakeLocked()
}

func (u *extUI) Redraw() {
	v := u.v
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.placing {
		// The callback that placed members ended: framed panes take their sizes now, once.
		v.placing, v.replaceDue = false, time.Time{}
	}
	for _, s := range v.surfaces {
		if s.ext == u.x {
			s.dirty = true
		}
	}
	v.wakeLocked()
}

func (v *view) surfaceLocked(x *extension, id int) *surface {
	for _, s := range v.surfaces {
		if s.ext == x && s.id == id {
			return s
		}
	}
	return nil
}

// topModalLocked returns the modal layer on top, or nil.
func (v *view) topModalLocked() *surface {
	var top *surface
	for _, s := range v.surfaces {
		if !s.band && s.lspec.Modal && (top == nil || s.lspec.Z > top.lspec.Z ||
			s.lspec.Z == top.lspec.Z && s.order > top.order) {
			top = s
		}
	}
	return top
}

// apiKeyName turns a key name as extensions write it ("Ctrl-C", "PgUp", "S-Tab", "Esc", "<C-c>", "C-c") into the
// name an input batch takes.
func apiKeyName(key string) (string, error) {
	k := strings.TrimSuffix(strings.TrimPrefix(key, "<"), ">")
	if strings.HasPrefix(strings.ToLower(k), "ctrl-") && len(k) > 5 {
		k = "C-" + strings.ToLower(k[5:])
	}
	switch strings.ToLower(k) {
	case "pgup":
		k = "pageup"
	case "pgdn":
		k = "pagedown"
	case "esc":
		k = "escape"
	case "s-tab":
		k = "S-tab"
	}
	if _, err := api.ParseKey(k); err != nil {
		return "", err
	}
	return k, nil
}

// allowAll authorizes every call of an extension. The view's service is already scoped to the person's principal,
// so an extension reaches what the person reaches unless the host passes its own authorizer.
type allowAll struct{}

func (allowAll) Authorize(context.Context, api.Principal, api.Action, api.Target) error { return nil }
