package service_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

// TestQuotaNeverHoldsUpSessions fills the recording directory with 100k small files and checks that sessions echo
// and recordings start without waiting for the directory to be counted, and that the quota still refuses a
// recording once those that closed meanwhile used it up. The directory is a symbolic link, as when it was moved.
func TestQuotaNeverHoldsUpSessions(t *testing.T) {
	ctx := ctxT(t)
	real := t.TempDir()
	const files = 100_000
	for i := range files {
		sub := filepath.Join(real, strconv.Itoa(i/1000))
		if i%1000 == 0 {
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(sub, strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := real
	if runtime.GOOS != "windows" {
		dir = filepath.Join(t.TempDir(), "recordings")
		if err := os.Symlink(real, dir); err != nil {
			t.Fatal(err)
		}
	}
	// Every file counts for at least 4 KiB: the directory is one byte short of its quota until a recording closes.
	svc := newService(t, func(c *service.Config) {
		c.Session.Record.Dir = dir
		c.RecordQuota = files*4096 + 1
	})
	plain, err := svc.Start(ctx, api.Spec{Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, plain, "READY")
	typeLine(t, plain, "one")
	waitText(t, plain, "GOT:one")

	// The first recording waits for the first count, which runs off every session's loop.
	recorded, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Record: &api.RecordingSpec{}})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, recorded, "READY")

	// Once counted, starting a recording takes a fraction of the time one walk of the directory takes.
	began := time.Now()
	walk := filepath.WalkDir(real, func(_ string, d fs.DirEntry, err error) error {
		if err == nil {
			_, err = d.Info()
		}
		return err
	})
	walked := time.Since(began)
	if walk != nil {
		t.Fatal(walk)
	}
	began = time.Now()
	if _, err := plain.StartRecording(ctx, api.RecordingSpec{}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took >= walked/4 {
		t.Fatalf("starting a recording took %v, walking the directory %v", took, walked)
	}
	typeLine(t, plain, "two")
	waitText(t, plain, "GOT:two")

	// The closed recordings count at once, without a new walk: the next recording is refused. Their segments reach
	// the count through the session's events, so a start may still slip in just before.
	for _, s := range []wisp.Session{plain, recorded} {
		if _, err := s.StopRecording(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for {
		_, err := recorded.StartRecording(ctx, api.RecordingSpec{})
		if err == nil {
			_, err = recorded.StopRecording(ctx)
		}
		if e := api.AsError(err); e != nil && e.Code == api.CodeLimit && strings.Contains(e.Message, "quota") {
			break
		}
		if err != nil || ctx.Err() != nil {
			t.Fatalf("a recording over the quota: %v", err)
		}
	}
}
