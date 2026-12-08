package testproc

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// startTicks returns a process's start time in clock ticks after boot (field 22 of /proc/<pid>/stat, readable even
// for non-dumpable processes), or 0.
func startTicks(dir string) int64 {
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return 0
	}
	// The command name in parentheses may hold spaces; the fields after it are plain.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0
	}
	fields := strings.Fields(string(stat[i+1:]))
	if len(fields) < 20 {
		return 0
	}
	n, _ := strconv.ParseInt(fields[19], 10, 64)
	return n
}

// list reads the processes from /proc. A non-dumpable process (holders make themselves non-dumpable) hides its exe
// link even from its own user, so its first argument stands in when it is an absolute path.
func list() []Proc {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", e.Name())
		exe, err := os.Readlink(filepath.Join(dir, "exe"))
		if err == nil {
			exe = strings.TrimSuffix(exe, " (deleted)")
		} else {
			cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
			if err != nil {
				continue // exited
			}
			arg0, _, _ := bytes.Cut(cmdline, []byte{0})
			if !filepath.IsAbs(string(arg0)) {
				continue
			}
			exe = string(arg0)
		}
		out = append(out, Proc{PID: pid, Exe: exe, Start: startTicks(dir)})
	}
	return out
}
