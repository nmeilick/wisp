package holder_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
)

// A bridge's feed runs through the holder: what the feed sends shows on the screen, and input reaches the feed.
func TestFeedRelaysThroughHolder(t *testing.T) {
	s := spawn(t, holder.Params{Spec: api.Spec{Transport: api.TransportBridge,
		Program: api.Program{Argv: []string{"remote-shell"}}}})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, err := m.conn.Session().Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatalf("feed: %v", err)
	}
	defer f.Close(ctx)
	if err := f.Send(ctx, api.Output{Data: []byte("hello from the feed")}); err != nil {
		t.Fatalf("feed output: %v", err)
	}
	eventually(t, 10*time.Second, "the feed's output on the screen", func() bool {
		return strings.Contains(m.screen(), "hello from the feed")
	})
	go m.conn.Session().Input(ctx, api.Batch{Steps: []api.Step{{Text: "typed"}}})
	for {
		fr, err := f.Recv(ctx)
		if err != nil {
			t.Fatalf("feed recv: %v", err)
		}
		if in, ok := fr.(api.Input); ok {
			if string(in.Data) != "typed" {
				t.Fatalf("feed got input %q", in.Data)
			}
			break
		}
	}
}

// A lease runs through the holder and holds the session; its end ends the session.
func TestLeaseRelaysThroughHolder(t *testing.T) {
	spec := shellSpec(t)
	spec.Lease = true
	s := spawn(t, holder.Params{Spec: spec})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	l, err := m.conn.Session().Lease(ctx, api.LeaseOptions{})
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	eventually(t, 10*time.Second, "the leased session to run", func() bool {
		return m.status().Process.State == api.StateRunning
	})
	if err := l.Close(ctx); err != nil {
		t.Fatalf("closing the lease: %v", err)
	}
	eventually(t, 10*time.Second, "the session to end with its lease", func() bool {
		p := m.status().Process
		return p.State == api.StateEnded && p.Exit != nil && p.Exit.EndedBy == api.EndedByLease
	})
}

// The manager decides admissions: a stream over its limit is refused, and its release frees the slot.
func TestManagerAdmitsStreams(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	var mu sync.Mutex
	open := 0
	admit := func(o *holder.AdoptOptions) {
		o.Admit = func(kind api.StreamKind, role api.AttachRole) (func(), error) {
			mu.Lock()
			defer mu.Unlock()
			if open >= 1 {
				return nil, api.Errorf(api.CodeViewerLimit, "one viewer at a time")
			}
			open++
			return func() {
				mu.Lock()
				open--
				mu.Unlock()
			}, nil
		}
	}
	m := mustAdopt(t, s, 0, nil, admit)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a1, err := m.conn.Session().Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("first attach: %v", err)
	}
	if _, err := m.conn.Session().Attach(ctx, api.AttachOptions{}); !errors.Is(err, api.CodeViewerLimit) {
		t.Fatalf("second attach: %v, want viewer_limit", err)
	}
	a1.Close(ctx)
	eventually(t, 10*time.Second, "the release", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return open == 0
	})
	a3, err := m.conn.Session().Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("attach after the release: %v", err)
	}
	a3.Close(ctx)
}

// A reconnecting manager counts the streams that are open already even when its limits are full, so they keep later
// streams out until they end.
func TestNewManagerCountsOpenStreams(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	a := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	att, err := a.conn.Session().Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer att.Close(ctx)
	var counted atomic.Int32
	// The same manager reconnects at its epoch after its control connection dropped, so the stream stays open.
	if err := a.conn.Detach(ctx); err != nil {
		t.Fatal(err)
	}
	limits := func(o *holder.AdoptOptions) {
		o.Admit = func(api.StreamKind, api.AttachRole) (func(), error) {
			return nil, api.Errorf(api.CodeViewerLimit, "full")
		}
		o.AdmitOpen = func(api.StreamKind, api.AttachRole) func() {
			counted.Add(1)
			return func() { counted.Add(-1) }
		}
	}
	// The holder may not have noticed the detach yet and answer busy, as a real manager's retry would see.
	eventually(t, 10*time.Second, "the reconnect", func() bool {
		_, err := adopt(t, s, a.conn.Epoch(), nil, limits)
		var rej *holder.RejectError
		if errors.As(err, &rej) && rej.Reason == proto.RejectBusy {
			return false
		}
		if err != nil {
			t.Fatalf("adopt: %v", err)
		}
		return true
	})
	eventually(t, 10*time.Second, "the open stream to be counted", func() bool { return counted.Load() == 1 })
}

// The holder keeps its session's lock: streams need one of its tokens and stay within its role, a revoked stream
// ends with reason revoked, and a new manager learns the lock back.
func TestHolderKeepsLockAndChecksStreams(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const secret = "watch-secret"
	lock := &access.Lock{Object: access.Session(s.id), Tokens: []access.Token{{Label: "w", Role: api.RoleWatch,
		Hash: access.HashSecret(secret)}}}
	if err := m.conn.KeepLock(ctx, lock); err != nil {
		t.Fatalf("keep lock: %v", err)
	}
	sess := m.conn.Session()
	if _, err := sess.Attach(holder.WithCredential(ctx, holder.Credential{Tokens: []string{"wrong"}}), api.AttachOptions{}); !errors.Is(err, api.ClassUnauthorized) {
		t.Fatalf("attach with a wrong token: %v, want unauthorized", err)
	}
	watch := holder.WithCredential(ctx, holder.Credential{Tokens: []string{secret}})
	if _, err := sess.Attach(watch, api.AttachOptions{Role: api.RoleWriter}); !errors.Is(err, api.ClassForbidden) {
		t.Fatalf("writer with a watch token: %v, want forbidden", err)
	}
	if _, err := sess.Attach(watch, api.AttachOptions{EndOnClose: true}); !errors.Is(err, api.ClassForbidden) {
		t.Fatalf("end-on-close attach with a watch token: %v, want forbidden", err)
	}
	att, err := sess.Attach(watch, api.AttachOptions{})
	if err != nil {
		t.Fatalf("viewer with a watch token: %v", err)
	}
	if _, err := att.Acquire(ctx, api.AcquireOptions{}); !errors.Is(err, api.ClassForbidden) {
		t.Fatalf("acquire with a watch token: %v, want forbidden", err)
	}
	// Raising the token's role counts for the open stream.
	lock.Tokens[0].Role = api.RoleOperate
	if err := m.conn.KeepLock(ctx, lock); err != nil {
		t.Fatal(err)
	}
	if _, err := att.Acquire(ctx, api.AcquireOptions{}); err != nil {
		t.Fatalf("acquire after the token was raised to operate: %v", err)
	}

	if err := m.conn.Revoke(ctx, att.Ready().Client); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	for {
		f, err := att.Recv(ctx)
		if err != nil {
			t.Fatalf("waiting for the end: %v", err)
		}
		if e, ok := f.(api.End); ok {
			if e.Reason != api.EndRevoked {
				t.Fatalf("end %+v, want revoked", e)
			}
			break
		}
	}

	m2 := mustAdopt(t, s, 0, nil)
	got := m2.conn.Lock()
	if got == nil || len(got.Tokens) != 1 || !got.Tokens[0].Hash.Equal(access.HashSecret(secret)) {
		t.Fatalf("lock learned on adoption: %+v", got)
	}
}

// The holder reports its memory and compacts its engine on request.
func TestHolderMemoryAndCompaction(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mem, err := m.conn.Memory(ctx)
	if err != nil {
		t.Fatalf("memory: %v", err)
	}
	if mem.Resident <= 0 || mem.GoHeap <= 0 || mem.Engine <= 0 {
		t.Fatalf("memory %+v", mem)
	}
	m.say("hello")
	after, err := m.conn.Compact(ctx, 64<<10)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if after.Engine <= 0 {
		t.Fatalf("memory after compacting %+v", after)
	}
	eventually(t, 10*time.Second, "the session after compacting", func() bool { return strings.Contains(m.screen(), "you said hello") })
}

// A holder spawned with a lock is locked from its start, and the lock it reports keeps its suggest allowlist.
func TestHolderStartsLocked(t *testing.T) {
	const secret = "own-secret"
	id := newID(t)
	lock := &access.Lock{Object: access.Session(id), SuggestMeta: []string{"topic"},
		Tokens: []access.Token{{Label: "o", Role: api.RoleOwn, Hash: access.HashSecret(secret)}}}
	s := spawn(t, holder.Params{ID: id, Spec: shellSpec(t), Lock: holder.LockParam(lock)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := m.conn.Session().Attach(ctx, api.AttachOptions{}); !errors.Is(err, api.ClassUnauthorized) {
		t.Fatalf("attach without a token: %v, want unauthorized", err)
	}
	got := m.conn.Lock()
	if got == nil || len(got.SuggestMeta) != 1 || got.SuggestMeta[0] != "topic" {
		t.Fatalf("lock %+v, want the suggest allowlist", got)
	}
}
