package holder

import (
	"context"
	"os"
	"runtime/metrics"

	"github.com/nmeilick/wisp/holder/proto"
)

// memory reports the holder's memory: the process's resident set, the Go runtime's share, and the engine's.
func (h *Holder) memory(ctx context.Context) (proto.Memory, error) {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(s)
	val := func(i int) int64 {
		if s[i].Value.Kind() == metrics.KindUint64 {
			return int64(s[i].Value.Uint64())
		}
		return 0
	}
	m := proto.Memory{PID: os.Getpid(), Resident: residentBytes(), GoHeap: val(0), GoTotal: val(1) - val(2),
		FDs: openFDs()}
	type reporter interface {
		Memory(context.Context) (int64, error)
	}
	h.mu.Lock()
	host := h.host
	h.mu.Unlock()
	if r, ok := host.(reporter); ok {
		n, err := r.Memory(ctx)
		if err != nil {
			return proto.Memory{}, err
		}
		m.Engine = n
	}
	return m, nil
}

// openFDs counts the process's open file descriptors where /proc lists them (Linux), else 0.
func openFDs() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil || len(ents) == 0 {
		return 0
	}
	return len(ents) - 1 // the descriptor ReadDir itself opened
}
