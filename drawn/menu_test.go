package drawn

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/compose"
)

// stripText returns the menu strip's text from column x0 up to x1.
func stripText(c *compose.Canvas, x0, x1 int) string {
	var b strings.Builder
	for x := x0; x < x1; x++ {
		if t := c.At(x, 0).Text; t != "" {
			b.WriteString(t)
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func TestMenuStripLaysOutEveryItemWithItsClickArea(t *testing.T) {
	for _, cols := range []int{160, 40} {
		v := &view{cols: cols, rows: 10, menu: menuStrip, menuLayer: &compose.Layer{}, cardLayer: &compose.Layer{}}
		v.drawStrip()
		c := v.menuLayer.Source.(*compose.Canvas)
		items := map[string]string{}
		for _, it := range v.menuItems() {
			items[it.key] = it.label
		}
		if len(v.menuHits) == 0 {
			t.Fatalf("%d columns: no items", cols)
		}
		if cols == 160 && len(v.menuHits) != len(items) {
			t.Fatalf("%d columns: %d of %d items in %q", cols, len(v.menuHits), len(items), stripText(c, 0, cols))
		}
		for i, h := range v.menuHits {
			if got := stripText(c, h.x0, h.x1); got != items[h.key] {
				t.Fatalf("%d columns: the click area of %s holds %q", cols, h.key, got)
			}
			if i > 0 && h.x0 != v.menuHits[i-1].x1+2 {
				t.Fatalf("%d columns: %s starts at %d, %d after the item before", cols, h.key, h.x0,
					h.x0-v.menuHits[i-1].x1)
			}
		}
		if strings.Contains(stripText(c, 0, cols), "…") {
			t.Fatalf("%d columns: a cut label in %q", cols, stripText(c, 0, cols))
		}
	}
}
