package netserve

import (
	"net/netip"
	"sync"
	"time"
)

// Backoff after failed passwords and tokens, per client (an IPv4 address or an IPv6 /64). The first few failures are
// free, then each one doubles the wait, up to a cap. There is no lockout and no global slowdown: an attacker slows
// down only its own address, and the clients that share it (behind the same NAT, or every local process on a
// loopback listener). Failures age out; a success does not clear them, so a client holding one valid credential
// cannot buy more guesses at others.
const (
	freeFailures = 5
	firstDelay   = time.Second
	maxDelay     = time.Minute
	failMemory   = 15 * time.Minute // a client without failures for this long starts over
	maxClients   = 4096             // tracked clients; the oldest are forgotten beyond this
)

type failure struct {
	count int
	until time.Time // no credential is checked before this
	last  time.Time
}

type backoff struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[netip.Addr]*failure
}

// wait returns how long the client must wait before its credentials are checked again, or zero.
func (b *backoff) wait(a netip.Addr) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.m[clientKey(a)]
	if f == nil {
		return 0
	}
	if d := f.until.Sub(b.now()); d > 0 {
		return d
	}
	return 0
}

// fail records a failed authentication.
func (b *backoff) fail(a netip.Addr) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	key := clientKey(a)
	if b.m == nil {
		b.m = map[netip.Addr]*failure{}
	}
	f := b.m[key]
	if f == nil || now.Sub(f.last) > failMemory {
		if len(b.m) >= maxClients {
			b.prune(now)
		}
		f = &failure{}
		b.m[key] = f
	}
	f.count++
	f.last = now
	if n := f.count - freeFailures; n > 0 {
		d := maxDelay
		if n < 8 {
			d = min(firstDelay<<(n-1), maxDelay)
		}
		f.until = now.Add(d)
	}
}

// prune forgets stale clients, and when none are stale, the one that failed longest ago.
func (b *backoff) prune(now time.Time) {
	var oldest netip.Addr
	var at time.Time
	for k, f := range b.m {
		if now.Sub(f.last) > failMemory {
			delete(b.m, k)
			continue
		}
		if at.IsZero() || f.last.Before(at) {
			oldest, at = k, f.last
		}
	}
	if len(b.m) >= maxClients {
		delete(b.m, oldest)
	}
}
