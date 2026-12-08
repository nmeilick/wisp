package service

import (
	"sync"

	"github.com/nmeilick/wisp/api"
)

// admission counts the streams of every session, for the server-wide viewer limit and the diagnostics. It has its
// own lock because sessions call it from their callers' goroutines while the registry lock may be held.
type admission struct {
	max int

	mu                  sync.Mutex
	attach, feed, lease int
}

// admit is the session.Config.Admit hook of every session.
func (a *admission) admit(kind api.StreamKind, role api.AttachRole) (func(), error) {
	return a.count(kind, role, false)
}

// admitOpen counts a stream that is open already (a holder's, reported to a new manager), even beyond the limit.
func (a *admission) admitOpen(kind api.StreamKind, role api.AttachRole) func() {
	release, _ := a.count(kind, role, true)
	return release
}

func (a *admission) count(kind api.StreamKind, _ api.AttachRole, force bool) (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var n *int
	switch kind {
	case api.StreamAttach:
		if !force && a.max > 0 && a.attach >= a.max {
			return nil, api.Errorf(api.CodeViewerLimit, "the server has its maximum of %d attach streams", a.max)
		}
		n = &a.attach
	case api.StreamFeed:
		n = &a.feed
	case api.StreamLease:
		n = &a.lease
	default:
		return func() {}, nil
	}
	*n++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			*n--
			a.mu.Unlock()
		})
	}, nil
}

func (a *admission) counts() api.StreamCounts {
	a.mu.Lock()
	defer a.mu.Unlock()
	return api.StreamCounts{Attach: a.attach, Feed: a.feed, Lease: a.lease}
}
