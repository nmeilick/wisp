package testproc

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// list asks ps. For the user's own processes, the comm column holds the full executable path regardless of argv[0].
// Start times have a resolution of one second.
func list() []Proc {
	cmd := exec.Command("ps", "-axww", "-o", "pid=,lstart=,comm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var procs []Proc
	for line := range strings.Lines(string(out)) {
		// pid, then the start as five fields ("Tue Dec  8 06:21:37 2026"), then the path, which may hold spaces.
		rest := strings.TrimSpace(line)
		var fields []string
		for range 6 {
			f, r, ok := strings.Cut(rest, " ")
			if !ok {
				break
			}
			fields = append(fields, f)
			rest = strings.TrimLeft(r, " ")
		}
		if len(fields) != 6 || rest == "" {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		var start int64
		if t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(fields[1:], " "), time.Local); err == nil {
			start = t.Unix()
		}
		procs = append(procs, Proc{PID: pid, Exe: rest, Start: start})
	}
	return procs
}
