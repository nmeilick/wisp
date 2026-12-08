package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// Kitty graphics: images a program sent with the Kitty graphics protocol and
// where they are placed, read from the active screen's image storage. To
// draw images, prefer the render state's image list; these calls inspect
// the storage. Everything returned is a copy.

// KittyImage describes a stored image. Stored images are always decoded:
// Format is never KittyImageFormatPNG and Compression is always
// KittyImageCompressionNone.
type KittyImage struct {
	ID, Number    uint32
	Width, Height uint32
	Format        KittyImageFormat
	Compression   KittyImageCompression
	// Generation changes whenever the pixels may have changed (a new
	// transmission or animation frame); it is never 0 for a stored image.
	Generation uint64
	// Size is the length of the pixel data in bytes.
	Size int
	// Loaded reports whether the pixels have arrived; a restored snapshot
	// delivers them later.
	Loaded bool
}

// KittyPlacement is one placement of an image.
type KittyPlacement struct {
	ImageID, PlacementID uint32
	Virtual              bool // shown through Unicode placeholder cells
	XOffset, YOffset     uint32
	// SourceX, SourceY, SourceWidth, and SourceHeight are the requested
	// source rectangle; zero width or height means the full image.
	SourceX, SourceY, SourceWidth, SourceHeight uint32
	Columns, Rows                               uint32
	Z                                           int32
	// Render is the resolved geometry, when the image is stored.
	Render KittyRenderInfo
	// Rect is the grid area the placement covers, in screen points; HasRect
	// is false for virtual placements.
	Rect    Selection
	HasRect bool
}

// KittyRenderInfo is the resolved geometry of a placement.
type KittyRenderInfo struct {
	PixelWidth, PixelHeight uint32
	GridCols, GridRows      uint32
	// ViewportCol and ViewportRow are the top-left cell relative to the
	// viewport, valid when Visible; the row is negative when the top
	// scrolled above the viewport.
	ViewportCol, ViewportRow int32
	Visible                  bool
	// SourceX, SourceY, SourceWidth, and SourceHeight are the part of the
	// image to draw, clamped to the image.
	SourceX, SourceY, SourceWidth, SourceHeight uint32
}

// kittyStorage returns the active screen's GhosttyKittyGraphics handle.
func (t *Terminal) kittyStorage(m *engine.Module) (int32, error) {
	p, err := t.in.Alloc(4)
	if err != nil {
		return 0, err
	}
	if err := check("ghostty_terminal_get", m.Xghostty_terminal_get(t.h, terminalDataKittyGraphics, p)); err != nil {
		return 0, err
	}
	return int32(t.in.U32(p)), nil
}

// KittyGeneration returns a value that changes whenever a program sends,
// replaces, places, or deletes an image; 0 means the storage was never
// changed.
func (t *Terminal) KittyGeneration() uint64 {
	var v uint64
	_ = t.in.Do(func(m *engine.Module) error {
		g, err := t.kittyStorage(m)
		if err != nil {
			return err
		}
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if m.Xghostty_kitty_graphics_get(g, kittyGraphicsDataGeneration, p) == resultSuccess {
			v = t.in.U64(p)
		}
		return nil
	})
	return v
}

func (t *Terminal) readKittyImage(m *engine.Module, img int32) (KittyImage, error) {
	ki := KittyImage{}
	p, err := t.in.Alloc(8)
	if err != nil {
		return ki, err
	}
	get := func(key int32) bool {
		t.in.PutU64(p, 0)
		return m.Xghostty_kitty_graphics_image_get(img, key, p) == resultSuccess
	}
	if get(kittyGraphicsImageDataID) {
		ki.ID = t.in.U32(p)
	}
	if get(kittyGraphicsImageDataNumber) {
		ki.Number = t.in.U32(p)
	}
	if get(kittyGraphicsImageDataWidth) {
		ki.Width = t.in.U32(p)
	}
	if get(kittyGraphicsImageDataHeight) {
		ki.Height = t.in.U32(p)
	}
	if get(kittyGraphicsImageDataFormat) {
		ki.Format = KittyImageFormat(t.in.I32(p))
	}
	if get(kittyGraphicsImageDataCompression) {
		ki.Compression = KittyImageCompression(t.in.I32(p))
	}
	if get(kittyGraphicsImageDataGeneration) {
		ki.Generation = t.in.U64(p)
	}
	if get(kittyGraphicsImageDataExpectedLen) {
		ki.Size = int(t.in.U32(p))
	}
	ki.Loaded = get(kittyGraphicsImageDataPixels)
	return ki, nil
}

// KittyImage returns the image with the given ID; ok is false if there is
// none.
func (t *Terminal) KittyImage(id uint32) (KittyImage, bool, error) {
	var ki KittyImage
	ok := false
	err := t.in.Do(func(m *engine.Module) error {
		g, err := t.kittyStorage(m)
		if err != nil {
			return err
		}
		img := m.Xghostty_kitty_graphics_image(g, int32(id))
		if img == 0 {
			return nil
		}
		ki, err = t.readKittyImage(m, img)
		ok = err == nil
		return err
	})
	return ki, ok, err
}

// KittyPixels returns a copy of an image's decoded pixels in its Format (for
// an animation, the current frame). It fails with ErrNoValue if the image
// does not exist or its pixels have not arrived.
func (t *Terminal) KittyPixels(id uint32) ([]byte, error) {
	var px []byte
	err := t.in.Do(func(m *engine.Module) error {
		g, err := t.kittyStorage(m)
		if err != nil {
			return err
		}
		img := m.Xghostty_kitty_graphics_image(g, int32(id))
		if img == 0 {
			return ErrNoValue
		}
		p, err := t.in.Alloc(szString)
		if err != nil {
			return err
		}
		if err := check("ghostty_kitty_graphics_image_get", m.Xghostty_kitty_graphics_image_get(img, kittyGraphicsImageDataPixels, p)); err != nil {
			return err
		}
		px = t.in.GhosttyBytes(p)
		return nil
	})
	return px, err
}

// KittyPlacements returns the placements in the given layers; zero means all
// layers.
func (t *Terminal) KittyPlacements(layers ImageLayers) ([]KittyPlacement, error) {
	var out []KittyPlacement
	err := t.in.Do(func(m *engine.Module) error {
		g, err := t.kittyStorage(m)
		if err != nil {
			return err
		}
		slot, err := t.in.Alloc(8 + szKittyGraphicsPlacementRenderInfo + szSelection)
		if err != nil {
			return err
		}
		val, info, rect := slot+4, slot+8, slot+8+szKittyGraphicsPlacementRenderInfo
		if err := check("ghostty_kitty_graphics_placement_iterator_new", m.Xghostty_kitty_graphics_placement_iterator_new(0, slot)); err != nil {
			return err
		}
		it := int32(t.in.U32(slot))
		defer m.Xghostty_kitty_graphics_placement_iterator_free(it)
		if err := check("ghostty_kitty_graphics_get", m.Xghostty_kitty_graphics_get(g, kittyGraphicsDataPlacementIterator, slot)); err != nil {
			return err
		}
		if layers != 0 {
			t.in.PutU32(val, uint32(layers))
			if err := check("ghostty_kitty_graphics_placement_iterator_set", m.Xghostty_kitty_graphics_placement_iterator_set(it, kittyGraphicsPlacementIteratorOptionLayer, val)); err != nil {
				return err
			}
		}
		for m.Xghostty_kitty_graphics_placement_next(it)&1 != 0 {
			get := func(key int32) uint32 {
				t.in.PutU32(val, 0)
				m.Xghostty_kitty_graphics_placement_get(it, key, val)
				return t.in.U32(val)
			}
			pl := KittyPlacement{
				ImageID:      get(kittyGraphicsPlacementDataImageID),
				PlacementID:  get(kittyGraphicsPlacementDataPlacementID),
				Virtual:      get(kittyGraphicsPlacementDataIsVirtual)&0xff != 0,
				XOffset:      get(kittyGraphicsPlacementDataXOffset),
				YOffset:      get(kittyGraphicsPlacementDataYOffset),
				SourceX:      get(kittyGraphicsPlacementDataSourceX),
				SourceY:      get(kittyGraphicsPlacementDataSourceY),
				SourceWidth:  get(kittyGraphicsPlacementDataSourceWidth),
				SourceHeight: get(kittyGraphicsPlacementDataSourceHeight),
				Columns:      get(kittyGraphicsPlacementDataColumns),
				Rows:         get(kittyGraphicsPlacementDataRows),
				Z:            int32(get(kittyGraphicsPlacementDataZ)),
			}
			if img := m.Xghostty_kitty_graphics_image(g, int32(pl.ImageID)); img != 0 {
				clear(t.in.View(info, szKittyGraphicsPlacementRenderInfo))
				t.in.PutU32(info+offKittyGraphicsPlacementRenderInfoSize, szKittyGraphicsPlacementRenderInfo)
				if m.Xghostty_kitty_graphics_placement_render_info(it, img, t.h, info) == resultSuccess {
					pl.Render = KittyRenderInfo{
						PixelWidth:   t.in.U32(info + offKittyGraphicsPlacementRenderInfoPixelWidth),
						PixelHeight:  t.in.U32(info + offKittyGraphicsPlacementRenderInfoPixelHeight),
						GridCols:     t.in.U32(info + offKittyGraphicsPlacementRenderInfoGridCols),
						GridRows:     t.in.U32(info + offKittyGraphicsPlacementRenderInfoGridRows),
						ViewportCol:  t.in.I32(info + offKittyGraphicsPlacementRenderInfoViewportCol),
						ViewportRow:  t.in.I32(info + offKittyGraphicsPlacementRenderInfoViewportRow),
						Visible:      t.in.Bool(info + offKittyGraphicsPlacementRenderInfoViewportVisible),
						SourceX:      t.in.U32(info + offKittyGraphicsPlacementRenderInfoSourceX),
						SourceY:      t.in.U32(info + offKittyGraphicsPlacementRenderInfoSourceY),
						SourceWidth:  t.in.U32(info + offKittyGraphicsPlacementRenderInfoSourceWidth),
						SourceHeight: t.in.U32(info + offKittyGraphicsPlacementRenderInfoSourceHeight),
					}
				}
				if m.Xghostty_kitty_graphics_placement_rect(it, img, t.h, rect) == resultSuccess {
					if sel, err := t.readSelection(m, rect); err == nil {
						pl.Rect, pl.HasRect = sel, true
					}
				}
			}
			out = append(out, pl)
		}
		return nil
	})
	return out, err
}

// KittyAnimationTick advances playing animations to the frames due at nowMs,
// on a monotonic millisecond clock of the caller's choosing that must stay
// the same for the terminal's lifetime. It returns when the next frame is
// due; playing is false when no animation plays. Call it once per drawn
// frame.
func (t *Terminal) KittyAnimationTick(nowMs uint64) (nextMs uint64, playing bool, err error) {
	err = t.in.Do(func(m *engine.Module) error {
		g, err := t.kittyStorage(m)
		if err != nil {
			return err
		}
		p, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		r := m.Xghostty_kitty_graphics_animation_tick(g, int64(nowMs), p)
		if r == resultNoValue {
			return nil
		}
		if err := check("ghostty_kitty_graphics_animation_tick", r); err != nil {
			return err
		}
		nextMs, playing = t.in.U64(p), true
		return nil
	})
	return nextMs, playing, err
}
