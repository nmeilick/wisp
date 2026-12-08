package vt

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"
)

// The engine is built for wasm32-freestanding, where upstream leaves Kitty
// graphics out (it needs a clock); the calls must then fail cleanly.
func TestKittyUnsupportedFailsCleanly(t *testing.T) {
	term := newTerm(t, Options{})
	if bi, _ := term.BuildInfo(); bi.KittyGraphics {
		t.Skip("engine has Kitty graphics")
	}
	term.WriteString("\x1b_Gf=32,s=1,v=1,a=T,i=7;AQIDBA==\x1b\\")
	if _, _, err := term.KittyImage(7); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("image: %v", err)
	}
	if _, err := term.KittyPlacements(0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("placements: %v", err)
	}
	if term.KittyGeneration() != 0 || term.Err() != nil {
		t.Fatalf("generation %d err %v", term.KittyGeneration(), term.Err())
	}
}

func TestKittyImageAndPlacement(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 5, CellWidth: 10, CellHeight: 20})
	if bi, _ := term.BuildInfo(); !bi.KittyGraphics {
		t.Skip("engine built without Kitty graphics")
	}
	if term.KittyGeneration() != 0 {
		t.Fatal("generation before any image")
	}
	px := []byte{1, 2, 3, 255, 4, 5, 6, 255}
	term.WriteString("\x1b_Gf=32,s=2,v=1,a=T,i=7;" + base64.StdEncoding.EncodeToString(px) + "\x1b\\")
	img, ok, err := term.KittyImage(7)
	if err != nil || !ok {
		t.Fatalf("image %v %v", ok, err)
	}
	if img.ID != 7 || img.Width != 2 || img.Height != 1 || img.Format != KittyImageFormatRGBA || !img.Loaded || img.Size != 8 || img.Generation == 0 {
		t.Fatalf("image %+v", img)
	}
	got, err := term.KittyPixels(7)
	if err != nil || !bytes.Equal(got, px) {
		t.Fatalf("pixels %v %v", got, err)
	}
	if _, ok, _ := term.KittyImage(8); ok {
		t.Fatal("missing image found")
	}
	pls, err := term.KittyPlacements(0)
	if err != nil || len(pls) != 1 {
		t.Fatalf("placements %+v %v", pls, err)
	}
	pl := pls[0]
	if pl.ImageID != 7 || pl.Virtual || !pl.Render.Visible || pl.Render.PixelWidth != 2 || pl.Render.GridCols != 1 || !pl.HasRect || pl.Rect.Start != scr(0, 0) {
		t.Fatalf("placement %+v", pl)
	}
	if pls, _ := term.KittyPlacements(LayerBelowText); len(pls) != 0 {
		t.Fatalf("layer filter kept %+v", pls)
	}
	if term.KittyGeneration() == 0 {
		t.Fatal("generation unchanged")
	}
	if _, playing, err := term.KittyAnimationTick(0); err != nil || playing {
		t.Fatalf("tick %v %v", playing, err)
	}
}
