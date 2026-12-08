package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestPersistSetting checks that [daemon] persist reaches the server a command starts on demand: with it, the server
// offers feature persist and keeps an ended session in the state directory; the next server without it starts clean.
func TestPersistSetting(t *testing.T) {
	e := cliEnv(t)
	cfg := filepath.Join(e.Dir, "wisp.toml")
	setPersist := func(on bool) {
		v := "false"
		if on {
			v = "true"
		}
		if err := os.WriteFile(cfg, []byte("[daemon]\npersist = "+v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.Setenv("WISP_CONFIG", cfg)
	setPersist(true)
	prog := []string{"sh", "-c", "echo kept"}
	if runtime.GOOS == "windows" {
		prog = []string{"cmd.exe", "/q", "/c", "echo kept"}
	}
	id := strings.TrimSpace(mustRun(t, e, append([]string{"run", "-n", "s1", "--"}, prog...)...).Stdout)
	mustRun(t, e, "wait", "s1", "-e", "-t", "20s")
	if r := mustRun(t, e, "daemon", "status"); !offersPersist(r.Stdout) {
		t.Fatalf("the server started with persist = true does not offer persist: %v", r)
	}
	mustRun(t, e, "daemon", "stop")
	kept := filepath.Join(e.StateDir, "wisp", "ended", id+".ended")
	if runtime.GOOS == "windows" {
		kept = filepath.Join(e.CacheDir, "wisp", "state", "ended", id+".ended")
	}
	// The server saves while it winds down, after it stopped answering.
	if !e.Poll(func() bool { _, err := os.Stat(kept); return err == nil }, 10*time.Second) {
		t.Fatalf("the ended session was not kept in %s", kept)
	}

	setPersist(false)
	if r := mustRun(t, e, "daemon", "start"); offersPersist(r.Stdout) {
		t.Fatalf("the server started with persist = false offers persist: %v", r)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("the server without persist kept the file of an earlier run: %v", err)
	}
}

// offersPersist reports whether the features line of daemon status or start lists persist.
func offersPersist(out string) bool {
	for line := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(line, "features:"); ok {
			for f := range strings.SplitSeq(strings.TrimSpace(rest), ",") {
				if f == "persist" {
					return true
				}
			}
		}
	}
	return false
}
