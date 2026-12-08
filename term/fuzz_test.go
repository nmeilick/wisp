package term

import (
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// FuzzWrite writes arbitrary output into a terminal, then takes a view and starts a wait from arbitrary JSON. One
// terminal serves every input, reset in between, because engines are costly to create.
func FuzzWrite(f *testing.F) {
	f.Add([]byte("a\x1b[31mb\r\n\x1b]133;A\x07$ \x1b]133;B\x07ls\r\n\x1b]133;C\x07out\x1b]133;D;0\x07\x1b[?1049h\x1b[2J"),
		[]byte(`{"format":"grid","scrollback":true,"unwrap":true,"since":2}`), []byte(`{"text":"out","any":[{"idle":"1s"},{"prompt":true}]}`), uint8(20), uint8(5))
	f.Add([]byte("\x1b[?2026h\x1b[1;1H\x1b[0J\x1b]8;;http://x\x07l\x1b]8;;\x07\x1b[?2026l\x1b[3J\x1bc"),
		[]byte(`{"format":"vt","region":{"row":1,"col":2,"rows":3,"cols":4}}`), []byte(`{"screen_regex":"l+","icase":true}`), uint8(7), uint8(3))
	now := time.Unix(1_800_000_000, 0)
	tm, err := New(Options{Cols: 20, Rows: 5, ScrollbackLines: 50, Now: func() time.Time { return now }})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { tm.Close() })
	l := api.DefaultLimits()
	f.Fuzz(func(t *testing.T, out, view, until []byte, cols, rows uint8) {
		if err := tm.Reset(); err != nil {
			t.Fatal(err)
		}
		if err := tm.Resize(1+int(cols)%120, 1+int(rows)%40); err != nil {
			t.Fatal(err)
		}
		var u api.Until
		var w *Waiter
		if api.Decode(until, &u) == nil && u.Validate(l) == nil {
			if w, err = tm.Wait(u); err != nil {
				w = nil
			}
		}
		if err := tm.Write(out); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
		_ = tm.Tick()
		if w != nil {
			w.Check()
		}
		var v api.ViewSpec
		if api.Decode(view, &v) == nil && v.Validate(l) == nil {
			_, _ = tm.Screen(v)
		}
		_ = tm.Info()
		_ = tm.Commands(5, 0)
	})
}

// FuzzRestore restores terminals from damaged snapshots.
func FuzzRestore(f *testing.F) {
	tm, err := New(Options{Cols: 10, Rows: 3, ScrollbackLines: 10})
	if err != nil {
		f.Fatal(err)
	}
	_ = tm.Write([]byte("hi\r\n\x1b]133;A\x07$ \x1b]133;B\x07x\r\n\x1b]133;C\x07\x1b]133;D;0\x07"))
	snap, err := tm.Snapshot()
	tm.Close()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(snap)
	f.Fuzz(func(t *testing.T, data []byte) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			r, err := Restore(data, Options{})
			if err != nil {
				return
			}
			defer r.Close()
			_, _ = r.Screen(api.ViewSpec{Format: api.FormatGrid, Scrollback: true})
			_ = r.Write([]byte("more\r\n"))
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("restoring hangs")
		}
	})
}
