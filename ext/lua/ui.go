package lua

import "github.com/nmeilick/wisp/ext"

// UI is the drawn view for a Lua extension. The runtime calls its methods on the script's goroutine.
// The view may ask the runtime to draw or deliver input from any goroutine.
type UI interface {
	ext.View
	// PassKey sends a key to the focused member, never to a box.
	PassKey(key string) error
	// CustomBoxFrames tells the view whether the extension draws box frames itself.
	CustomBoxFrames(on bool)
}

// These names keep the Lua embedding API source compatible with the shared drawing types.
type (
	Canvas    = ext.Canvas
	Rect      = ext.Rect
	Extent    = ext.Extent
	Placement = ext.Placement
	BandSpec  = ext.BandSpec
	LayerSpec = ext.LayerSpec
	BoxInfo   = ext.BoxInfo
)
