//go:build soakprof

// The soak test builds wisp with -tags soakprof to watch the manager's heap: a 'daemon run' process started with
// SOAK_HEAPDIR set writes a heap profile there every SOAK_HEAPEVERY (default 10m), after a garbage collection.
// Normal builds do not contain this file.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"time"
)

func init() {
	dir := os.Getenv("SOAK_HEAPDIR")
	if dir == "" || len(os.Args) < 3 || os.Args[1] != "daemon" || os.Args[2] != "run" {
		return
	}
	every, err := time.ParseDuration(os.Getenv("SOAK_HEAPEVERY"))
	if err != nil || every <= 0 {
		every = 10 * time.Minute
	}
	go func() {
		for n := 0; ; n++ {
			time.Sleep(every) // the first after one interval, so short-lived managers write none
			runtime.GC()
			name := filepath.Join(dir, fmt.Sprintf("heap-%d-%03d.pb.gz", os.Getpid(), n))
			if f, err := os.Create(name); err == nil {
				_ = pprof.WriteHeapProfile(f)
				_ = f.Close()
			}
		}
	}()
}
