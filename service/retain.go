package service

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
)

// DefaultLiveRetainTotal is Config.LiveRetainTotal when neither it nor MemoryBudget is set.
const DefaultLiveRetainTotal = 256 << 20

// retainPool shares out the bytes live recording streams may keep queued for slow readers: all of them together
// at most total, one principal's at most share. A stream reserves its retention when it opens and gives it back
// when it ends, so the bytes a slow reader can pin never grow past the caps; what a stream did not get it does
// not keep, and its reader gets a gap instead.
type retainPool struct {
	mu    sync.Mutex
	total int64
	share int64
	floor int64 // the plain attach queue, which every stream has and which is not counted
	used  int64
	by    map[string]int64
	live  map[*bool]func() // the give-backs of reservations not given back yet, by their done flag
}

func newRetainPool(cfg Config) *retainPool {
	total := cfg.LiveRetainTotal
	if total <= 0 {
		total = DefaultLiveRetainTotal
		if cfg.MemoryBudget > 0 {
			total = cfg.MemoryBudget / 4
		}
	}
	share := cfg.LiveRetainShare
	if share <= 0 {
		share = total / 4
	}
	floor := int64(cfg.Session.QueueBytes)
	if floor <= 0 {
		floor = session.DefaultQueueBytes
	}
	return &retainPool{total: total, share: min(share, total), floor: floor, by: map[string]int64{},
		live: map[*bool]func(){}}
}

// reserve reserves the retention of a stream the principal with the key opens: what it asked for (zero: the
// session default, perStream or session.DefaultLiveRetain), lowered to what the caps leave; the host's own system
// principal is held only to the total. It returns the bytes the stream may keep and the function that gives them
// back. A stream that asks for no more than the plain attach queue, or gets no more, keeps that much uncounted:
// every attach stream may queue it.
func (r *retainPool) reserve(key string, system bool, want int64, perStream int) (int64, func()) {
	limit := int64(perStream)
	if limit <= 0 {
		limit = session.DefaultLiveRetain
	}
	if want <= 0 || want > limit {
		want = limit
	}
	if want <= r.floor {
		return want, func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	got := min(want, r.total-r.used)
	if !system {
		got = min(got, r.share-r.by[key])
	}
	if got <= r.floor {
		return r.floor, func() {}
	}
	r.used += got
	r.by[key] += got
	done := new(bool)
	giveBack := func() { // r.mu is held
		if *done {
			return
		}
		*done = true
		delete(r.live, done)
		r.used -= got
		if r.by[key] -= got; r.by[key] <= 0 {
			delete(r.by, key)
		}
	}
	r.live[done] = giveBack
	return got, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		giveBack()
	}
}

// releaseAll gives back every reservation, for a manager that shuts down: streams whose end it never learns of
// (a client cut off by the shutdown) must not keep theirs.
func (r *retainPool) releaseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, giveBack := range r.live {
		giveBack()
	}
}

// retained returns the bytes reserved now.
func (r *retainPool) retained() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.used
}

// retainKey tells principals apart for their retention shares: by kind and identity, without the process of a
// local peer (every process of a user shares the user's share), and by the presented tokens this server knows, so
// adding made-up tokens to a request does not open a new share. Tokens a host's own authorizer checks are not known
// here, so their principals share by kind and identity (for a token listener, the client's address).
func (s *Service) retainKey(p api.Principal) string {
	id, _, _ := strings.Cut(p.ID, " pid:")
	h := sha256.New()
	h.Write([]byte(string(p.Kind) + "\x00" + id))
	var known []string
	for _, t := range p.Tokens {
		// A self credential names its session, so each session's program has a share of its own.
		if p.Kind == api.PrincipalSelf || s.acc.store != nil && s.acc.store.Known(t) {
			known = append(known, t)
		}
	}
	slices.Sort(known)
	for _, t := range slices.Compact(known) {
		h.Write([]byte("\x00" + t))
	}
	return hex.EncodeToString(h.Sum(nil))
}
