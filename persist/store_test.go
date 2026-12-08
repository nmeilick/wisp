package persist_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/persist"
)

// screenOnly is a session that cannot be attached to, so the store falls back to its styled screen.
type screenOnly struct {
	wisp.Session
	text string
}

func (screenOnly) Attach(context.Context, api.AttachOptions) (wisp.Attachment, error) {
	return nil, api.Errorf(api.CodeViewerLimit, "full")
}

func (s screenOnly) Screen(context.Context, api.ViewSpec) (api.Screen, error) {
	return api.Screen{Format: api.FormatVT, Text: s.text, Cols: 40, Rows: 5, Cursor: api.Cursor{Row: 1, Col: 1}}, nil
}

func (screenOnly) Commands(context.Context, api.CommandsQuery) ([]api.Command, error) {
	return nil, nil
}
func (screenOnly) Alerts(context.Context) ([]api.Alert, error) { return nil, nil }

func endedInfo(t *testing.T, number int, ended time.Time) api.SessionInfo {
	t.Helper()
	id := must[api.ID](t)(api.NewID(api.KindSession, nil))
	return api.SessionInfo{ID: id, Number: number, Process: &api.ProcessInfo{State: api.StateEnded, Ended: ended}}
}

func ids(list []persist.Restored) []api.ID {
	var out []api.ID
	for _, r := range list {
		out = append(out, r.Info.ID)
	}
	return out
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func TestScreenFallbackRestores(t *testing.T) {
	ctx := ctxT(t)
	dir := t.TempDir()
	st := persist.New(persist.Options{Dir: dir})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	in := endedInfo(t, 1, time.Now())
	if err := st.Ended(ctx, screenOnly{text: "\x1b[31mred\x1b[0m\nsecond"}, in); err != nil {
		t.Fatal(err)
	}
	got := must[[]persist.Restored](t)(persist.New(persist.Options{Dir: dir}).Restore(ctx, ""))
	if len(got) != 1 {
		t.Fatalf("restored %d sessions", len(got))
	}
	scr := must[api.Screen](t)(got[0].Session.Screen(ctx, api.ViewSpec{}))
	if strings.TrimRight(scr.Text, "\n") != "red\nsecond" || scr.Cols != 40 || scr.Rows != 5 {
		t.Errorf("restored screen = %+v", scr)
	}
}

func TestPruning(t *testing.T) {
	ctx := ctxT(t)
	dir := t.TempDir()
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	st := persist.New(persist.Options{Dir: dir, MaxSessions: 2, MaxAge: 48 * time.Hour, Now: clock})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	var all []api.SessionInfo
	for i := range 3 {
		in := endedInfo(t, i+1, now.Add(time.Duration(i-3)*time.Hour))
		all = append(all, in)
		if err := st.Ended(ctx, screenOnly{text: "x"}, in); err != nil {
			t.Fatal(err)
		}
	}
	if f := files(t, dir); len(f) != 2 || slices.Contains(f, string(all[0].ID)+".ended") {
		t.Fatalf("after three saves with room for two: %v", f)
	}

	// A day later the second session is older than two days, and goes at the next start.
	now = now.Add(46*time.Hour + 30*time.Minute)
	got := must[[]persist.Restored](t)(persist.New(persist.Options{Dir: dir, MaxAge: 48 * time.Hour, Now: clock}).
		Restore(ctx, ""))
	if g := ids(got); !slices.Equal(g, []api.ID{all[2].ID}) {
		t.Fatalf("restored %v, want only %s", g, all[2].ID)
	}

	// A byte bound that fits one file keeps the newest.
	size := must[os.FileInfo](t)(os.Stat(filepath.Join(dir, string(all[2].ID)+".ended"))).Size()
	st = persist.New(persist.Options{Dir: dir, MaxBytes: size + size/2, Now: clock})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	in := endedInfo(t, 4, now)
	if err := st.Ended(ctx, screenOnly{text: "x"}, in); err != nil {
		t.Fatal(err)
	}
	if f := files(t, dir); !slices.Equal(f, []string{string(in.ID) + ".ended"}) {
		t.Fatalf("with room for one file: %v", f)
	}
}

// A kept session without an end time gets one at its first restore, when it was saved or else then, and keeps it at
// the next restore, so the manager's retention does not start over.
func TestRestoreRecordsAMissingEndTime(t *testing.T) {
	ctx := ctxT(t)
	dir := t.TempDir()
	t0 := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }
	st := persist.New(persist.Options{Dir: dir, Now: clock})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	saved := endedInfo(t, 1, time.Time{})
	if err := st.Ended(ctx, screenOnly{text: "x"}, saved); err != nil {
		t.Fatal(err)
	}
	now = time.Time{} // an old file, without a save time either
	unsaved := endedInfo(t, 2, time.Time{})
	if err := st.Ended(ctx, screenOnly{text: "y"}, unsaved); err != nil {
		t.Fatal(err)
	}
	restore := func(at time.Time) map[api.ID]time.Time {
		t.Helper()
		now = at
		out := map[api.ID]time.Time{}
		for _, r := range must[[]persist.Restored](t)(persist.New(persist.Options{Dir: dir, Now: clock}).Restore(ctx, "")) {
			in := must[api.SessionInfo](t)(r.Session.Status(ctx))
			if !in.Process.Ended.Equal(r.Info.Process.Ended) {
				t.Errorf("%s: the session says it ended %v, the restore %v", r.Info.ID, in.Process.Ended,
					r.Info.Process.Ended)
			}
			out[r.Info.ID] = r.Info.Process.Ended
		}
		return out
	}
	t1 := t0.Add(time.Hour)
	for _, at := range []time.Time{t1, t1.Add(5 * time.Hour)} {
		got := restore(at)
		if !got[saved.ID].Equal(t0) || !got[unsaved.ID].Equal(t1) {
			t.Fatalf("restored at %v: ended %v and %v, want %v and %v", at, got[saved.ID], got[unsaved.ID], t0, t1)
		}
	}
}

func TestUnreadableFilesAreSkipped(t *testing.T) {
	ctx := ctxT(t)
	dir := t.TempDir()
	st := persist.New(persist.Options{Dir: dir})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	good := endedInfo(t, 1, time.Now())
	if err := st.Ended(ctx, screenOnly{text: "kept"}, good); err != nil {
		t.Fatal(err)
	}
	data := must[[]byte](t)(os.ReadFile(filepath.Join(dir, string(good.ID)+".ended")))
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := func() string { return string(endedInfo(t, 0, time.Time{}).ID) }
	write(id()+".ended", []byte("garbage"))
	write(id()+".ended", append([]byte("WSPE\x09"), data[5:]...))              // a future version
	write(id()+".ended", data)                                                 // another session's file
	write(id()+".ended", append(slices.Clone(data[:len(data)-8]), 0, 0, 0, 0)) // cut short
	write(".tmp-123", []byte("interrupted"))

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	got := must[[]persist.Restored](t)(persist.New(persist.Options{Dir: dir, Logger: log}).Restore(ctx, ""))
	if g := ids(got); !slices.Equal(g, []api.ID{good.ID}) {
		t.Fatalf("restored %v, want only %s", g, good.ID)
	}
	if n := strings.Count(logs.String(), "skipping a saved session"); n != 4 {
		t.Errorf("logged %d skipped files, want 4:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "another format version") {
		t.Errorf("the future version is not named in the log:\n%s", logs.String())
	}
	if f := files(t, dir); len(f) != 5 || slices.Contains(f, ".tmp-123") {
		t.Errorf("files after the restore: %v", f)
	}
}

func TestFilesArePrivate(t *testing.T) {
	ctx := ctxT(t)
	dir := filepath.Join(t.TempDir(), "kept")
	st := persist.New(persist.Options{Dir: dir})
	must[[]persist.Restored](t)(st.Restore(ctx, ""))
	in := endedInfo(t, 1, time.Now())
	if err := st.Ended(ctx, screenOnly{text: "secret"}, in); err != nil {
		t.Fatal(err)
	}
	checkPrivate(t, dir, filepath.Join(dir, string(in.ID)+".ended"))
}
