package drawn

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// maxMotionFrame bounds what one picture of a movement may write.
const maxMotionFrame = 3000

// motionFrame renders v at now, checks the picture's bytes, and returns it as a golden section.
func motionFrame(t *testing.T, v *view, head string, now time.Time) string {
	t.Helper()
	out, scr := renderLines(t, v, now)
	if len(out) > maxMotionFrame {
		t.Fatalf("%s: %d bytes", head, len(out))
	}
	return section(head, scr)
}

// The toast slides in at the top right, stays, and shrinks into the bar's attention counter, each step on the clock
// the test passes in; after its end nothing is due.
func TestToastGoldens(t *testing.T) {
	v := lineView(t, 80, 10, Options{Session: "api", Bar: BarAlways})
	build := api.SessionInfo{ID: "s-b", Number: 2, Name: "build", Attention: &api.AttentionInfo{Bells: 1}}
	v.others = []other{{info: build}}
	v.others[0].state.Needs, v.others[0].state.Word = true, "bell"
	t0 := time.Unix(1000, 0)
	_, _ = renderLines(t, v, t0) // the attention counter shows before the toast
	v.showToast(build, "bell")
	var all strings.Builder
	for _, f := range []struct {
		head string
		at   time.Duration
	}{
		{"slide in, start", 0}, {"slide in, middle", toastIn / 2}, {"shown", toastIn},
		{"shrink, start", toastIn + toastHold}, {"shrink, middle", toastIn + toastHold + toastOut/2},
	} {
		all.WriteString(motionFrame(t, v, f.head, t0.Add(f.at)))
		if v.lineNext.IsZero() {
			t.Fatalf("%s: no next step is due", f.head)
		}
	}
	all.WriteString(motionFrame(t, v, "gone", t0.Add(toastIn+toastHold+toastOut)))
	if v.toast != nil || !v.lineNext.IsZero() || !v.toastLayer.Hidden {
		t.Fatalf("after the toast: %+v, next %v", v.toast, v.lineNext)
	}
	golden(t, "toast", all.String())

	// With motion off it shows whole at once and goes without shrinking.
	off := lineView(t, 80, 10, Options{Session: "api", Bar: BarAlways, Motion: "off"})
	off.showToast(build, "bell")
	if _, scr := renderLines(t, off, t0); !strings.Contains(scr, "#2 build · bell") {
		t.Fatalf("the toast without motion:\n%s", scr)
	}
	if renderLines(t, off, t0.Add(toastIn+toastHold)); off.toast != nil {
		t.Fatal("the toast without motion stayed")
	}
}

// underlined returns the bar's text and a line marking its underlined cells.
func underlined(v *view) string {
	c := v.barLayer.Source.(*compose.Canvas)
	cols, _ := c.Size()
	var text, marks strings.Builder
	for x := range cols {
		cell := c.At(x, 0)
		if cell.Width == compose.Tail {
			continue
		}
		text.WriteString(map[bool]string{true: cell.Text, false: " "}[cell.Text != ""])
		marks.WriteString(map[bool]string{true: "^", false: " "}[cell.Style.Underline != ""])
	}
	return strings.TrimRight(text.String(), " ") + "\n" + strings.TrimRight(marks.String(), " ") + "\n"
}

// The underline of a group's member tabs glides from the member switched away from to the one in front.
func TestTabGlideGoldens(t *testing.T) {
	v := lineView(t, 80, 10, Options{Group: "ops", Bar: BarAlways})
	delete(v.members, "")
	runningInfo := func(id string, n int, m string) api.SessionInfo {
		return api.SessionInfo{ID: api.ID(id), Number: n, Member: m, Process: &api.ProcessInfo{State: api.StateRunning}}
	}
	v.members["logs"], v.members["shell"], v.members["web"] = runningInfo("s-l", 1, "logs"), runningInfo("s-s", 2, "shell"),
		runningInfo("s-w", 3, "web")
	v.front = "logs"
	t0 := time.Unix(1000, 0)
	var all strings.Builder
	renderLines(t, v, t0)
	all.WriteString(section("logs in front", underlined(v)))
	v.glideFrom(v.front)
	v.front = "web"
	for i, at := range []time.Duration{0, glideFor / 2, glideFor} {
		all.WriteString(motionFrame(t, v, fmt.Sprintf("glide %d", i), t0.Add(time.Second+at)))
		all.WriteString(underlined(v))
	}
	if !v.lineNext.IsZero() {
		t.Fatalf("the glide is still due at %v", v.lineNext)
	}
	golden(t, "glide", all.String())
}

// A box unfolds out of the note on the bar that announced it, and is whole once its movement ends.
func TestBoxUnfoldsFromItsNote(t *testing.T) {
	v := lineView(t, 80, 20, Options{Session: "api", Bar: BarAlways})
	p := &pane{layer: &compose.Layer{}, canvas: compose.NewCanvas(30, 5)}
	p.info.Terminal.Cols, p.info.Terminal.Rows = 30, 5
	x := &clientBox{id: "s-box", title: "deploy?", grab: api.GrabNow, pane: p}
	v.boxes.add(x)
	t0 := time.Unix(1000, 0)
	v.area = compose.Rect{Cols: 80, Rows: 19}
	renderLines(t, v, t0) // the note shows on the bar
	note := v.noteAt
	if note.Empty() || note.Y != 19 {
		t.Fatalf("the note showed at %+v", note)
	}
	v.boxes.tick(t0)
	if v.boxes.open != x || x.phase != phaseOpening {
		t.Fatalf("the box did not open: phase %v", x.phase)
	}
	whole := compose.Rect{X: (80 - 32) / 2, Y: (19 - 7) / 2, Cols: 32, Rows: 7}
	var rects []compose.Rect
	for _, at := range []time.Duration{0, unfoldFor / 2, unfoldFor} {
		v.drawBoxes(t0.Add(at))
		rects = append(rects, p.layer.Rect)
	}
	if rects[0].Y <= whole.Y+whole.Rows/2 || rects[0].Rows > 3 {
		t.Fatalf("the first step %+v does not start near the note %+v", rects[0], note)
	}
	if !(rects[1].Y < rects[0].Y && rects[1].Y > whole.Y) {
		t.Fatalf("the middle step %+v is not between %+v and %+v", rects[1], rects[0], whole)
	}
	if rects[2] != whole || !v.unfoldNext.IsZero() {
		t.Fatalf("the last step %+v, want %+v; next %v", rects[2], whole, v.unfoldNext)
	}
}
