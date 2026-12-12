package drawn

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// TestLeavingRestoresTheTerminal runs the view on a terminal where a shell wrote four lines and checks where the
// cursor is once the view ended: on the normal screen below the session's last
// picture or its cursor, and after the alternate screen where the shell left it.
func TestLeavingRestoresTheTerminal(t *testing.T) {
	const shell = "one\r\ntwo\r\nthree\r\n$ wisp attach web\r\n"
	shellRows := []string{"one", "two", "three", "$ wisp attach web"}
	visit := func(m *memTerm, b *bridge) {
		m.typeKeys("a")
		m.waitScreen("the attached session", func(s string) bool { return strings.HasPrefix(s, "$") })
		m.typeKeys("\x11")
		m.waitText("1 session")
	}
	cases := []struct {
		name    string
		rows    int // the session's rows
		o       Options
		launch  bool
		ready   string // what the view shows once it runs
		before  func(b *bridge)
		during  func(m *memTerm, b *bridge)
		end     func(m *memTerm, b *bridge)
		box     bool   // a box that never takes the keys shows on the session, on the normal screen
		row     int    // the cursor's row afterwards, from 1
		top     string // the first row afterwards
		pairs   int    // 1049 switches there and back
		restore bool   // the shell's rows are on the screen again
	}{
		{name: "mostly empty session", rows: 8, before: func(b *bridge) { b.print("$ ") }, row: 2, top: "$"},
		{name: "full session", rows: 9, o: Options{NoBar: true}, ready: "line 12", before: func(b *bridge) {
			for i := 1; i <= 12; i++ {
				b.print(fmt.Sprintf("line %d\r\n", i))
			}
			b.print("$ ")
		}, row: 9, top: "line 6"}, // the line feed below the bottom row scrolls line 5 away
		{name: "session that exits", rows: 8, before: func(b *bridge) { b.print("$ ") },
			end: func(m *memTerm, b *bridge) { b.print("exit\r\n"); b.exit(0) }, row: 3, top: "$ exit"},
		{name: "program on the alternate screen", rows: 8, before: func(b *bridge) { b.print("$ ") },
			during: func(m *memTerm, b *bridge) {
				// The view draws the line first, so 1049 saves the cursor below it.
				b.print("vim\r\n")
				m.waitText("$ vim")
				b.print("\x1b[?1049hVIM")
				m.waitText("VIM")
			},
			row: 3, top: "$ vim", pairs: 1},
		{name: "box on the normal screen", rows: 8, box: true, before: func(b *bridge) { b.print("$ ") },
			row: 2, top: "$"},
		{name: "alternate screen", rows: 8, o: Options{AltScreen: true}, before: func(b *bridge) { b.print("$ ") },
			row: 5, top: "one", pairs: 1, restore: true},
		{name: "launcher", rows: 9, launch: true, ready: "1 session",
			before: func(b *bridge) { b.print("$ ") }, during: visit,
			end: func(m *memTerm, b *bridge) { m.typeKeys("q") }, row: 2, top: "$", pairs: 2},
		{name: "launcher with alternate screen", rows: 9, launch: true, o: Options{AltScreen: true}, ready: "1 session",
			before: func(b *bridge) { b.print("$ ") }, during: visit,
			end: func(m *memTerm, b *bridge) { m.typeKeys("q") }, row: 5, top: "one", pairs: 1, restore: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			b := f.bridge(api.Spec{Name: "web", Cols: 30, Rows: tc.rows})
			tc.before(b)
			m := newMemTerm(t, 30, 9)
			if err := m.vt.Write([]byte(shell)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			done := make(chan error, 1)
			t.Cleanup(func() { cancel(); <-done })
			go func() {
				var err error
				if tc.launch {
					_, err = Launch(ctx, f.svc, m, LaunchOptions{Attach: tc.o})
				} else {
					tc.o.Session, tc.o.Quiet = "web", true
					_, err = Attach(ctx, f.svc, m, tc.o)
				}
				done <- err
			}()
			if tc.ready == "" {
				tc.ready = "#1 web"
			}
			m.waitText(tc.ready)
			if tc.box {
				box := f.bridge(api.Spec{Over: &api.OverSpec{Session: "web", Title: "note", Grab: api.GrabNever},
					Cols: 10, Rows: 2})
				box.print("BOX")
				m.waitText("BOX")
			}
			if tc.during != nil {
				tc.during(m, b)
			}
			if tc.end != nil {
				tc.end(m, b)
			} else {
				m.typeKeys("\x11d")
			}
			select {
			case err := <-done:
				done <- err // for the cleanup
				if err != nil {
					t.Fatalf("the view failed: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("the view did not end; screen:\n%s", m.screen())
			}

			m.mu.Lock()
			scr, err := m.vt.Screen(api.ViewSpec{})
			m.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			rows := strings.Split(scr.Text, "\n")
			if scr.Cursor.Row != tc.row || scr.Cursor.Col != 1 || strings.TrimRight(rows[0], " ") != tc.top {
				t.Errorf("the cursor is at %d,%d below %q; want %d,1 below %q; screen:\n%s",
					scr.Cursor.Row, scr.Cursor.Col, rows[0], tc.row, tc.top, scr.Text)
			}
			if strings.Contains(scr.Text, "BOX") || strings.Contains(scr.Text, "note") {
				t.Errorf("the box stayed on the screen:\n%s", scr.Text)
			}
			if tc.restore && !strings.HasPrefix(scr.Text, strings.Join(shellRows, "\n")) {
				t.Errorf("the shell's rows are not back; screen:\n%s", scr.Text)
			}
			// The rows down to the shell's cursor, with the empty one it was on, and none of the blank rows below.
			pushed := regexp.MustCompile(regexp.QuoteMeta(strings.Join(shellRows, "\n")) + "\n\n\\S")
			if !tc.restore && !pushed.MatchString(m.scrollback()) {
				t.Errorf("the shell's rows are not in the scrollback, down to its cursor:\n%s", m.scrollback())
			}
			// 1049 only in pairs: a reset on the normal screen would restore a cursor nobody saved.
			switches := regexp.MustCompile(`\x1b\[\?1049[hl]`).FindAllString(m.output(), -1)
			want := strings.Repeat("\x1b[?1049h\x1b[?1049l", tc.pairs)
			if got := strings.Join(switches, ""); got != want {
				t.Errorf("the alternate screen switches are %q, want %q", got, want)
			}
		})
	}
}

// TestLastPictureResizesNoSession ends a view right after the window shrank, before a frame laid it out again: the
// last picture keeps the layout and sends the session no resize.
func TestLastPictureResizesNoSession(t *testing.T) {
	f := newFixture(t)
	b := f.bridge(api.Spec{Name: "web", Cols: 30, Rows: 8})
	m := newMemTerm(t, 30, 9)
	v, err := newView(ctxT(t), f.svc, NewConsole(m), Options{Session: "web", Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.run()
		done <- err
	}()
	m.waitText("#1 web")
	waitFor(t, "the writer", func() bool {
		in, err := b.sess.Status(ctxT(t))
		return err == nil && in.Clients != nil && in.Clients.Writer != nil
	})
	v.later <- func(v *view) {
		v.setSize(30, 8)
		v.end(HowDetached, "", nil)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A resize afterwards marks where the view's would have been, since the feed keeps the order.
	if err := b.sess.Resize(ctxT(t), 30, 5); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the marker resize", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.sizes) > 0 && b.sizes[len(b.sizes)-1].Rows == 5
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.sizes {
		if r.Rows == 7 {
			t.Fatalf("the session was resized to %dx%d as the view ended", r.Cols, r.Rows)
		}
	}
}
