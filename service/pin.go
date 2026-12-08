package service

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// pinPrefix starts the names of pinned holder binaries in the realm's runtime directory (macOS keeps them as files).
const pinPrefix = "holder-binary-"

// pinnedExe is a holder binary pinned against the deletion or replacement of its file. It is released once it is
// no longer the backend's pin and no spawn still uses it, so a spawn never runs a path that was just released.
type pinnedExe struct {
	path    string // what a spawn runs
	release func()
	users   int  // spawns that took the path and have not finished
	dropped bool // no longer the backend's pin
}

// usePin returns what a new holder runs, and the function to call once the spawn has run it.
func (b *Holders) usePin() (exe string, done func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.pin
	if p == nil {
		return b.exe, func() {}
	}
	p.users++
	if b.spawning == nil {
		b.spawning = map[string]int{}
	}
	b.spawning[p.path]++
	return p.path, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.spawning[p.path]--; b.spawning[p.path] <= 0 {
			delete(b.spawning, p.path)
		}
		p.users--
		if p.dropped && p.users == 0 {
			p.release()
		}
	}
}

// setPinLocked makes p the pin new holders run (nil: the plain path) and releases the old pin once unused. b.mu is
// held.
func (b *Holders) setPinLocked(p *pinnedExe) {
	old := b.pin
	b.pin = p
	if old != nil && old != p {
		old.dropped = true
		if old.users == 0 {
			old.release()
		}
	}
}

// prunePins removes the pinned binaries in the runtime directory that neither new holders nor any running holder
// use, after a manager took the realm or an upgrade moved holders on. A holder whose binary is not known (one from
// before holders reported it) may run from any of them, and then none is removed.
func (b *Holders) prunePins() {
	b.pinMu.Lock()
	defer b.pinMu.Unlock()
	b.mu.Lock()
	dir := b.runDir
	keep := map[string]bool{}
	if b.pin != nil {
		keep[b.pin.path] = true
	}
	for path := range b.spawning {
		keep[path] = true // a holder starting from it has not reported yet
	}
	for _, h := range b.sessions {
		if h.exe == "" {
			b.mu.Unlock()
			return
		}
		keep[h.exe] = true
	}
	b.mu.Unlock()
	prunePinFiles(dir, keep)
}

// prunePinFiles removes the pinned binaries (and leftover temporary copies) in dir whose paths keep lacks.
func prunePinFiles(dir string, keep map[string]bool) {
	if dir == "" {
		return
	}
	// A holder may report its binary by another path to the same file (a symbolic link in the directory's path).
	var kept []os.FileInfo
	for path := range keep {
		if fi, err := os.Stat(path); err == nil {
			kept = append(kept, fi)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if !strings.HasPrefix(e.Name(), pinPrefix) && e.Name() != "holder-binary" || keep[path] {
			continue
		}
		if fi, err := os.Stat(path); err == nil && slices.ContainsFunc(kept, func(k os.FileInfo) bool {
			return os.SameFile(fi, k)
		}) {
			continue
		}
		os.Remove(path)
	}
}
