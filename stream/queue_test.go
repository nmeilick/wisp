package stream

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func popAll(t *testing.T, q *Queue[api.Frame]) []string {
	t.Helper()
	var out []string
	for {
		f, resync, ok, err := q.TryPop()
		if err != nil {
			out = append(out, "err:"+err.Error())
			return out
		}
		if !ok {
			return out
		}
		if resync {
			out = append(out, "RESYNC")
			continue
		}
		out = append(out, f.FrameType())
	}
}

func attachQueue(policy Overflow) *Queue[api.Frame] {
	return NewQueue(QueueOptions[api.Frame]{MaxBytes: 100, Size: FrameSize, Droppable: AttachDroppable, Overflow: policy})
}

func out(n int) api.Frame { return api.Output{Data: make([]byte, n-1)} }

func TestQueueResync(t *testing.T) {
	q := attachQueue(OverflowResync)
	q.Push(out(40))
	q.Push(api.Mode{})
	q.Push(out(40))
	q.Push(out(40)) // overflows: both outputs and this one go, the mode stays
	q.Push(out(10)) // dropped while the marker is pending
	q.Push(api.Marked{Label: "m"})
	if got, want := popAll(t, q), []string{"mode", "RESYNC", "mark"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if q.Dropped() != 4 {
		t.Fatalf("dropped %d, want 4", q.Dropped())
	}
	// After the marker was taken, output flows again.
	q.Push(out(10))
	if got := popAll(t, q); !slices.Equal(got, []string{"output"}) {
		t.Fatalf("after resync: %v", got)
	}
}

func TestQueueEnd(t *testing.T) {
	q := attachQueue(OverflowEnd)
	q.Push(out(60))
	if err := q.Push(out(60)); !errors.Is(err, ErrOverflow) {
		t.Fatalf("overflowing push: %v", err)
	}
	if _, _, _, err := q.TryPop(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("pop after overflow: %v", err)
	}
}

func TestQueueControlNeverDropped(t *testing.T) {
	q := attachQueue(OverflowResync)
	for range 3 {
		if err := q.Push(api.Resized{}); err != nil { // 64 bytes each: over the budget, under twice of it
			t.Fatalf("control push: %v", err)
		}
		if _, _, ok, _ := q.TryPop(); !ok {
			t.Fatal("control frame missing")
		}
	}
	q.Push(api.Resized{})
	q.Push(api.Resized{})
	q.Push(api.Resized{}) // 192 bytes of control frames: still under twice the budget
	if err := q.Push(api.Resized{}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("control flood: %v", err)
	}
}

func TestQueueCloseDrains(t *testing.T) {
	ctx := testCtx(t)
	q := attachQueue(OverflowResync)
	q.Push(out(5))
	q.Close()
	if err := q.Push(out(5)); !errors.Is(err, ErrClosed) {
		t.Fatalf("push after close: %v", err)
	}
	if _, _, err := q.Pop(ctx); err != nil {
		t.Fatalf("draining pop: %v", err)
	}
	if _, _, err := q.Pop(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("pop after drain: %v", err)
	}
}

func TestCoalescerRate(t *testing.T) {
	clock := newFakeClock()
	c := NewCoalescer[string, api.Section](100*time.Millisecond, clock)
	t0 := clock.Now()
	c.Mark("a", "terminal")
	c.Mark("a", "activity", "terminal")
	got := c.Take(t0)
	if len(got) != 1 || got[0].Key != "a" || !slices.Equal(got[0].Sections, []api.Section{"terminal", "activity"}) {
		t.Fatalf("first take: %+v", got)
	}
	c.Mark("a", "shell")
	c.Mark("b", "process")
	got = c.Take(t0.Add(50 * time.Millisecond))
	if len(got) != 1 || got[0].Key != "b" {
		t.Fatalf("a is rate limited, b is new: %+v", got)
	}
	if at, ok := c.Next(); !ok || !at.Equal(t0.Add(100*time.Millisecond)) {
		t.Fatalf("next due %v %v", at, ok)
	}
	got = c.Take(t0.Add(100 * time.Millisecond))
	if len(got) != 1 || got[0].Key != "a" || !slices.Equal(got[0].Sections, []api.Section{"shell"}) {
		t.Fatalf("a after its interval: %+v", got)
	}

	// Wait blocks until the interval passes on the injected clock.
	ctx := testCtx(t)
	c.Mark("a", "attention")
	res := make(chan []Change[string, api.Section], 1)
	go func() {
		ch, _ := c.Wait(ctx)
		res <- ch
	}()
	for {
		select {
		case ch := <-res:
			if len(ch) != 1 || ch[0].Key != "a" {
				t.Fatalf("Wait: %+v", ch)
			}
			return
		case <-ctx.Done():
			t.Fatal("Wait did not return")
		default:
			clock.Advance(10 * time.Millisecond)
		}
	}
}

func TestRingMissed(t *testing.T) {
	r := NewRing[int](3)
	for i := 1; i <= 5; i++ {
		r.Append(i)
	}
	events, last, missed := r.Read(0, 0)
	if !slices.Equal(events, []int{3, 4, 5}) || last != 5 || missed != 2 {
		t.Fatalf("read from 0: %v last %d missed %d", events, last, missed)
	}
	events, last, missed = r.Read(3, 1)
	if !slices.Equal(events, []int{4}) || last != 4 || missed != 0 {
		t.Fatalf("read from 3: %v last %d missed %d", events, last, missed)
	}
	changed := r.Changed()
	if events, last, _ = r.Read(5, 0); events != nil || last != 5 {
		t.Fatalf("read at the end: %v %d", events, last)
	}
	r.Append(6)
	select {
	case <-changed:
	default:
		t.Fatal("Append did not signal readers")
	}
}

func TestQueueReleasesPoppedItems(t *testing.T) {
	q := attachQueue(OverflowResync)
	q.Push(out(2))
	for range 10000 {
		q.Push(out(2))
		q.TryPop()
	}
	if len(q.items) > 256 {
		t.Fatalf("a queue holding one item keeps %d slots", len(q.items))
	}
}
