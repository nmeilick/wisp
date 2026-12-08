//go:build linux || darwin

package holder_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
)

// copyExe copies the test binary into a directory whose name sets the version it reports (see testVersion).
func copyExe(t *testing.T, version string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), version)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Holders upgraded to this copy run from dir; spawn checks that none outlives the test.
	dst := filepath.Join(dir, filepath.Base(self))
	in, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return dst
}

func upgrade(t *testing.T, m *manager, path string) (proto.UpgradeResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return m.conn.Upgrade(ctx, path)
}

// quiet pauses the program and waits until its screen stops changing.
func quiet(t *testing.T, m *manager) string {
	t.Helper()
	m.say("pause")
	prev := ""
	eventually(t, 10*time.Second, "a quiet screen", func() bool {
		time.Sleep(50 * time.Millisecond)
		cur := m.screen()
		same := cur == prev && cur != ""
		prev = cur
		return same
	})
	return prev
}

// A holder upgrades from v1 to v2 in place: same holder process, same program, same screen, and output
// continuous across the exec, with the state passed through the manager.
func TestUpgradeKeepsProcessProgramAndScreen(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, true, "HOLDER_TEST_INTERVAL_MS=2"), NoDiskState: true})
	col := &collector{}
	m := mustAdopt(t, s, 0, col)
	eventually(t, 10*time.Second, "output", func() bool { return col.end() > 5000 })
	pid := m.status().Process.PID

	res, err := upgrade(t, m, copyExe(t, "v2")) // while output flows
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if res.From != "v1" || res.To != "v2" || res.Method != "snapshot" || res.Fallback {
		t.Fatalf("result %+v", res)
	}
	t.Logf("upgrade took %v", res.Duration)
	if i := m.conn.Info(); i.Version != "v2" || i.PID != s.pid {
		t.Fatalf("after the upgrade: version %q pid %d, want v2 and %d", i.Version, i.PID, s.pid)
	}
	if got := m.status().Process.PID; got != pid {
		t.Fatalf("program pid %d after the upgrade, want %d", got, pid)
	}
	end := info(t, s).Output.End
	eventually(t, 10*time.Second, "output after the upgrade", func() bool { return col.end() > end+5000 })

	screen := quiet(t, m)
	if _, err := upgrade(t, m, copyExe(t, "v2")); err != nil {
		t.Fatalf("second upgrade: %v", err)
	}
	if got := m.screen(); got != screen {
		t.Fatalf("screen changed across the upgrade:\nbefore:\n%s\nafter:\n%s", screen, got)
	}
	m.say("resume")
	end = info(t, s).Output.End
	eventually(t, 10*time.Second, "output after the second upgrade", func() bool { return col.end() > end+2000 })
	if g, _ := col.gapList(); len(g) != 0 {
		t.Fatalf("gaps across upgrades: %v", g)
	}
	if n := col.check(t); n >= 0 && n < 1000 {
		t.Fatalf("only %d lines checked", n)
	}
}

// A binary that fails its canary is refused before any switch; one that passes the canary but fails to restore
// returns to the previous binary on its own, keeping the session.
func TestUpgradeFallsBackToThePreviousBinary(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, true, "HOLDER_TEST_INTERVAL_MS=20")})
	m := mustAdopt(t, s, 0, nil)
	eventually(t, 10*time.Second, "output", func() bool { return strings.Contains(m.screen(), "L000") })
	screen := quiet(t, m)

	if _, err := upgrade(t, m, copyExe(t, "breakall")); err == nil || !strings.Contains(err.Error(), "check") {
		t.Fatalf("upgrade to a binary failing its canary: %v", err)
	}
	if v := info(t, s).Version; v != "v1" {
		t.Fatalf("version %q after a refused upgrade", v)
	}

	res, err := upgrade(t, m, copyExe(t, "breaklive"))
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !res.Fallback || res.To != "v1" || !strings.Contains(res.Error, "breaklive") {
		t.Fatalf("result %+v, want a fallback to v1", res)
	}
	if i := m.conn.Info(); i.Version != "v1" || i.PID != s.pid {
		t.Fatalf("after the fallback: version %q pid %d", i.Version, i.PID)
	}
	if got := m.screen(); got != screen {
		t.Fatalf("screen changed across the fallback:\nbefore:\n%s\nafter:\n%s", screen, got)
	}
	m.say("say alive")
	eventually(t, 10*time.Second, "input after the fallback", func() bool { return strings.Contains(m.screen(), "S alive") })
}

// Without a manager state store, a holder with NoDiskState refuses to upgrade; one without it passes its state
// through a memfd (Linux) or an unlinked file (macOS).
func TestUpgradeWithoutStateStore(t *testing.T) {
	noStore := func(o *holder.AdoptOptions) { o.NoStateStore = true }
	strict := spawn(t, holder.Params{Spec: genSpec(t, true), NoDiskState: true})
	m := mustAdopt(t, strict, 0, nil, noStore)
	_, err := upgrade(t, m, copyExe(t, "v2"))
	if !errors.Is(err, api.ClassUnsupported) {
		t.Fatalf("upgrade with NoDiskState and no store: %v, want unsupported", err)
	}
	m.status()

	loose := spawn(t, holder.Params{Spec: genSpec(t, true)})
	m2 := mustAdopt(t, loose, 0, nil, noStore)
	res, err := upgrade(t, m2, copyExe(t, "v2"))
	if err != nil || res.To != "v2" || res.Fallback {
		t.Fatalf("upgrade through a state file: %+v %v", res, err)
	}
}
