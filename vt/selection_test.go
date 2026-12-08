package vt

import "testing"

func scr(x uint16, y uint32) Point { return Point{Space: SpaceScreen, X: x, Y: y} }

func TestSelectWordLineAll(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 4})
	term.WriteString("hello brave world\r\n  second line  ")
	sel, ok, err := term.SelectWord(Point{Space: SpaceActive, X: 8}, nil)
	if err != nil || !ok || sel.Start != scr(6, 0) || sel.End != scr(10, 0) {
		t.Fatalf("word %+v %v %v", sel, ok, err)
	}
	sel, ok, err = term.SelectLine(Point{Space: SpaceActive, X: 4, Y: 1}, LineOptions{})
	if err != nil || !ok || sel.Start != scr(2, 1) || sel.End != scr(12, 1) {
		t.Fatalf("line %+v %v %v", sel, ok, err)
	}
	sel, ok, err = term.SelectAll()
	if err != nil || !ok || sel.Start != scr(0, 0) || sel.End.Y != 1 {
		t.Fatalf("all %+v %v %v", sel, ok, err)
	}
	if _, ok, _ := term.SelectWord(Point{Space: SpaceActive, X: 15, Y: 2}, nil); ok {
		t.Fatal("word on an empty row")
	}
}

func TestSelectionAdjustOrderContains(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 4})
	term.WriteString("hello brave world\r\nsecond line")
	sel := Selection{Start: scr(6, 0), End: scr(10, 0)}
	adj, err := term.AdjustSelection(sel, AdjustRight)
	if err != nil || adj.Start != sel.Start || adj.End != scr(11, 0) {
		t.Fatalf("adjust %+v %v", adj, err)
	}
	back := Selection{Start: scr(3, 1), End: scr(2, 0)}
	if o, err := term.SelectionOrder(back); err != nil || o != OrderReverse {
		t.Fatalf("order %v %v", o, err)
	}
	fwd, err := term.OrderedSelection(back, OrderForward)
	if err != nil || fwd.Start != back.End || fwd.End != back.Start {
		t.Fatalf("ordered %+v %v", fwd, err)
	}
	for _, c := range []struct {
		p    Point
		want bool
	}{{scr(15, 0), true}, {scr(1, 0), false}, {scr(3, 1), true}, {scr(4, 1), false}} {
		if got, err := term.SelectionContains(back, c.p); err != nil || got != c.want {
			t.Fatalf("contains %+v = %v %v", c.p, got, err)
		}
	}
	active := Selection{Start: Point{Space: SpaceActive, X: 3, Y: 1}, End: Point{Space: SpaceActive, X: 2}}
	if eq, err := term.SelectionEqual(back, active); err != nil || !eq {
		t.Fatalf("equal %v %v", eq, err)
	}
}

func TestGestureDoubleClickSelectsWord(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 4})
	term.WriteString("hello brave world")
	g, err := term.NewGesture()
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	at := Point{Space: SpaceViewport, X: 7}
	click := func(ns uint64) (Selection, bool) {
		sel, ok, err := g.Event(GestureInput{Type: GesturePress, At: &at, TimeNs: ns, X: 70, Y: 5, HasPosition: true,
			RepeatDistance: 10, RepeatIntervalNs: 500_000_000})
		if err != nil {
			t.Fatal(err)
		}
		g.Event(GestureInput{Type: GestureRelease, At: &at})
		return sel, ok
	}
	click(1_000_000)
	sel, ok := click(2_000_000)
	if !ok || sel.Start != scr(6, 0) || sel.End != scr(10, 0) {
		t.Fatalf("double click %+v %v", sel, ok)
	}
	if st := g.State(); st.Clicks != 2 || st.Behavior != GestureBehaviorWord {
		t.Fatalf("state %+v", st)
	}
}
