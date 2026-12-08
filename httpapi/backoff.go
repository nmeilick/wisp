package httpapi

import (
	"net/http"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi/local"
	"github.com/nmeilick/wisp/httpapi/wire"
	"github.com/nmeilick/wisp/stream/ws"
)

// Backoff of failed tokens on token listeners: after backoffFree failures a client waits backoffBase, doubling with
// each further failure up to backoffMax, before it may present tokens again. Failures are forgotten backoffForget
// after the last one. A success does not reset the count, so a client that holds one valid token cannot alternate
// it with guesses.
const (
	backoffFree   = 3
	backoffBase   = time.Second
	backoffMax    = time.Minute
	backoffForget = 10 * time.Minute
	backoffKeys   = 4096
)

// backoff counts the failed tokens of each client of a token listener.
type backoff struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[string]*backoffEntry
}

type backoffEntry struct {
	fails int
	last  time.Time
	until time.Time
}

// wait returns how long the client must still wait before presenting tokens, or zero.
func (b *backoff) wait(key string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.m[key]
	if e == nil {
		return 0
	}
	now := b.now()
	if now.Sub(e.last) >= backoffForget {
		delete(b.m, key)
		return 0
	}
	return max(e.until.Sub(now), 0)
}

// attempt checks whether the client must still wait and, when it need not, counts the attempt if it is a guess, in
// one step. It returns the time left to wait, or zero to proceed.
func (b *backoff) attempt(key string, guess bool) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if e := b.m[key]; e != nil && now.Sub(e.last) < backoffForget && e.until.After(now) {
		return e.until.Sub(now)
	}
	if guess {
		b.failLocked(key, now)
	}
	return 0
}

// fail counts a failed token of the client.
func (b *backoff) fail(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failLocked(key, b.now())
}

func (b *backoff) failLocked(key string, now time.Time) {
	if b.m == nil {
		b.m = map[string]*backoffEntry{}
	}
	e := b.m[key]
	if e == nil || now.Sub(e.last) >= backoffForget {
		if len(b.m) >= backoffKeys {
			b.pruneLocked(now)
		}
		e = &backoffEntry{}
		b.m[key] = e
	}
	e.fails++
	e.last = now
	if e.fails >= backoffFree {
		d := backoffBase << min(e.fails-backoffFree, 6)
		e.until = now.Add(min(d, backoffMax))
	}
}

func (b *backoff) pruneLocked(now time.Time) {
	for k, e := range b.m {
		if now.Sub(e.last) >= backoffForget {
			delete(b.m, k)
		}
	}
}

// guessesTokens reports whether the handler counts failed tokens of this request: on token listeners whose principal
// it builds itself (a network layer with its own hook keeps its own backoff), for requests that present a credential.
func (h *Handler) guessesTokens(r *http.Request) bool {
	if h.o.Listener != api.ListenerToken || h.o.Principal != nil {
		return false
	}
	if r.Header.Get("Authorization") != "" || len(r.Header.Values(wire.HeaderToken)) > 0 {
		return true
	}
	_, ok := ws.Credential(r)
	return ok
}

// guessKey identifies the client a failed token counts against: the peer's user on a local token socket, where a
// sandboxed program could otherwise start new processes to escape it, else the client's address.
func guessKey(r *http.Request) string {
	if p, ok := local.PeerFrom(r.Context()); ok {
		return local.Peer{UID: p.UID, SID: p.SID}.String()
	}
	return remoteHost(r)
}

// checkBackoff refuses a request with tokens from a client that must still wait.
func (h *Handler) checkBackoff(r *http.Request) error {
	if !h.guessesTokens(r) {
		return nil
	}
	if d := h.guesses.wait(guessKey(r)); d > 0 {
		return backoffError(d)
	}
	return nil
}

func backoffError(d time.Duration) error {
	return api.Errorf(api.CodeLimit, "too many wrong tokens from this client; retry in %s", d.Round(time.Second))
}
