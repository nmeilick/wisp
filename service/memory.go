package service

import (
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// processMemory returns the manager process's memory in bytes: the resident set where the system reports it cheaply
// (Linux), else the memory the Go runtime holds from the system minus what it has returned. In-process sessions'
// engines live outside the Go heap, so only the resident set counts them.
func processMemory() int64 {
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/proc/self/statm"); err == nil {
			if f := strings.Fields(string(b)); len(f) > 1 {
				if pages, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					return pages * int64(os.Getpagesize())
				}
			}
		}
	}
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	var total, released int64
	if s[0].Value.Kind() == metrics.KindUint64 {
		total = int64(s[0].Value.Uint64())
	}
	if s[1].Value.Kind() == metrics.KindUint64 {
		released = int64(s[1].Value.Uint64())
	}
	return total - released
}

// managerMemory returns the manager process's memory with the Go runtime's share.
func managerMemory() api.ProcessMemory {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	val := func(i int) int64 {
		if s[i].Value.Kind() == metrics.KindUint64 {
			return int64(s[i].Value.Uint64())
		}
		return 0
	}
	return api.ProcessMemory{PID: os.Getpid(), Resident: processMemory(), GoHeap: val(0), GoTotal: val(1) - val(2),
		FDs: openFDs()}
}

// openFDs counts the process's open file descriptors where /proc lists them (Linux), else 0.
func openFDs() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil || len(ents) == 0 {
		return 0
	}
	return len(ents) - 1 // the descriptor ReadDir itself opened
}
