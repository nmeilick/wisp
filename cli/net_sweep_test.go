package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Login pages of earlier 'web' runs go once their codes have expired; fresh pages and directories holding anything
// else stay.
func TestSweepLoginPages(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now()
	page := func(name string, age time.Duration, files ...string) string {
		d := filepath.Join(tmp, name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(d, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(d, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	expired := page("wisp-web-1", 3*time.Minute, "wisp-login-1.html")
	fresh := page("wisp-web-2", 10*time.Second, "wisp-login-2.html")
	other := page("wisp-web-3", 3*time.Minute, "wisp-login-3.html", "notes.txt")
	sweepLoginPages(tmp, "wisp-web-", now)
	for d, want := range map[string]bool{expired: false, fresh: true, other: true} {
		if _, err := os.Stat(d); (err == nil) != want {
			t.Errorf("%s: exists %v, want %v", filepath.Base(d), err == nil, want)
		}
	}
}
