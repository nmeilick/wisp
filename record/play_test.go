package record

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const playCast = `{"version":2,"width":80,"height":24,"idle_time_limit":2}
[0.0,"o","a"]
[1.0,"o","b"]
[1.5,"i","typed"]
[1.5,"o","c"]
[1.5,"m","Chapter MK"]
[10.0,"o","d"]
[11.0,"r","90x30"]
[12.0,"o","e"]
`

// clockWriter remembers when, by the fake clock, each write happened.
type clockWriter struct {
	mu    sync.Mutex
	clock *fakeClock
	start time.Time
	buf   bytes.Buffer
	at    []time.Duration
}

func (w *clockWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.at = append(w.at, w.clock.Now().Sub(w.start))
	return w.buf.Write(p)
}

func (w *clockWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func play(t *testing.T, o PlayOptions) (*fakeClock, *clockWriter) {
	t.Helper()
	clk := newFakeClock()
	w := &clockWriter{clock: clk, start: clk.Now()}
	o.Clock = clk
	if err := Play(context.Background(), strings.NewReader(playCast), w, o); err != nil {
		t.Fatal(err)
	}
	return clk, w
}

func TestPlayTiming(t *testing.T) {
	ms := time.Millisecond
	cases := []struct {
		name  string
		o     PlayOptions
		waits []time.Duration
	}{
		// The 8.5 s gap is cut to the header's idle_time_limit; speed 2 halves the others.
		{"header idle limit", PlayOptions{Speed: 2}, []time.Duration{500 * ms, 250 * ms, 2000 * ms, 1000 * ms}},
		{"idle cap and speed", PlayOptions{Speed: 0.5, IdleCap: 3 * time.Second}, []time.Duration{2000 * ms, 1000 * ms, 3000 * ms, 3000 * ms}},
		{"start at a mark", PlayOptions{StartAtMark: "mk"}, []time.Duration{2000 * ms, 2000 * ms}},
		{"start at a time", PlayOptions{StartAt: 11 * time.Second}, []time.Duration{1000 * ms}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk, w := play(t, tc.o)
			if w.String() != "abcde" {
				t.Fatalf("output %q", w.String())
			}
			if !slices.Equal(clk.waits, tc.waits) {
				t.Fatalf("waits %v, want %v", clk.waits, tc.waits)
			}
		})
	}
}

func TestPlayControls(t *testing.T) {
	clk := newFakeClock()
	clk.manual = true
	w := &clockWriter{clock: clk, start: clk.Now()}
	controls := make(chan PlayControl)
	done := make(chan error, 1)
	go func() {
		done <- Play(context.Background(), strings.NewReader(playCast), w, PlayOptions{Clock: clk, Controls: controls, IdleCap: time.Second})
	}()
	// waitTimer polls until playback waits on the clock with a wait it asked for after the first n, and returns how
	// long and the number of waits. Playback leaves the timer of a wait a control cut short pending.
	waitTimer := func(n int) (time.Duration, int) {
		for {
			if d, m, ok := clk.newWait(n); ok {
				return d, m
			}
			select {
			case err := <-done:
				t.Fatalf("playback ended early: %v", err)
			case <-time.After(time.Millisecond):
			}
		}
	}
	d, n := waitTimer(0)
	if d != time.Second || w.String() != "a" {
		t.Fatalf("waits %v after %q", d, w.String())
	}
	clk.Advance(400 * time.Millisecond)
	controls <- PlayTogglePause
	controls <- PlayTogglePause // received only once the pause took hold
	if d, n = waitTimer(n); d != 600*time.Millisecond {
		t.Fatalf("after the resume playback waits %v, want what was left of the pause", d)
	}
	clk.Advance(600 * time.Millisecond)
	if d, n = waitTimer(n); d != 500*time.Millisecond || w.String() != "ab" {
		t.Fatalf("waits %v after %q", d, w.String())
	}
	controls <- PlayNextMark
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			want := []time.Duration{0, time.Second, time.Second, 2 * time.Second, 3 * time.Second}
			if w.String() != "abcde" || !slices.Equal(w.at, want) {
				t.Fatalf("wrote %q at %v, want at %v", w.String(), w.at, want)
			}
			return
		case <-time.After(time.Millisecond):
			if d, m, ok := clk.newWait(n); ok {
				n = m
				clk.Advance(d)
			}
		}
	}
}

func TestPlayErrors(t *testing.T) {
	err := Play(context.Background(), strings.NewReader(playCast), &bytes.Buffer{}, PlayOptions{StartAtMark: "nope", Clock: newFakeClock()})
	if !errors.Is(err, ErrNoMark) {
		t.Fatalf("missing mark: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Play(ctx, strings.NewReader(playCast), &bytes.Buffer{}, PlayOptions{Clock: newFakeClock()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	if err := Play(context.Background(), strings.NewReader("hello\n"), &bytes.Buffer{}, PlayOptions{}); err == nil {
		t.Fatal("played something that is no recording")
	}
}

func TestPlaySanitizesUnlessRaw(t *testing.T) {
	in := `{"version":2,"width":80,"height":24}
[0,"o","x\u001b[6ny\u001b]52;c;aGk=\u0007z"]
`
	var out bytes.Buffer
	if err := Play(context.Background(), strings.NewReader(in), &out, PlayOptions{Clock: newFakeClock()}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "xyz" {
		t.Fatalf("sanitized %q", out.String())
	}
	out.Reset()
	if err := Play(context.Background(), strings.NewReader(in), &out, PlayOptions{Clock: newFakeClock(), Raw: true}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "x\x1b[6ny\x1b]52;c;aGk=\az" {
		t.Fatalf("raw %q", out.String())
	}
}

func TestPlayTraceAndMarks(t *testing.T) {
	var buf bytes.Buffer
	tw, _ := NewTrace(&buf, TraceHeader{Cols: 80, Rows: 24})
	_ = tw.Frame(0, mustOutput("one "))
	_ = tw.Frame(time.Second, markAt("here"))
	_ = tw.Frame(2*time.Second, mustOutput("two"))
	marks, err := Marks(bytes.NewReader(buf.Bytes()))
	if err != nil || len(marks) != 1 || marks[0].Label != "here" || marks[0].At != time.Second {
		t.Fatalf("marks %+v, %v", marks, err)
	}
	var out bytes.Buffer
	if err := Play(context.Background(), &buf, &out, PlayOptions{Clock: newFakeClock()}); err != nil || out.String() != "one two" {
		t.Fatalf("trace played %q, %v", out.String(), err)
	}
}
