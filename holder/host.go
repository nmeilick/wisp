package holder

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/pty"
	"github.com/nmeilick/wisp/session"
)

// Host is the session a holder runs. The holder serves every wisp.Session method to its manager and closes the
// host when it ends.
type Host interface {
	wisp.Session
	Close() error
}

// Event is something that happened to the hosted session, for the holder's journal.
type Event struct {
	// Sections lists the sections of the session object that changed; empty for a discrete event.
	Sections []api.Section
	// Seq is the session's seq after the change.
	Seq uint64
	// Happened is a discrete event (bell, notification, alert hit, finished command).
	Happened *api.Happened
	// Removed reports that the session was removed.
	Removed bool
}

// HostParams is what a Factory needs to create or restore a host.
type HostParams struct {
	Params
	// Ring is the holder's raw output ring; the host appends every output byte to it and resumes attach streams
	// from it.
	Ring *Ring
	// Sink receives the host's events. It does not block and must not call back into the host.
	Sink func(Event)
	// Admit asks the manager before a stream opens, for limits across sessions; see session.Config.Admit. Nil
	// admits every stream.
	Admit  func(kind api.StreamKind, role api.AttachRole) (release func(), err error)
	Logger *slog.Logger
	// Files are the files the host handed over across exec (Frozen.Files), for Restore. Restore owns them once it
	// succeeds; after a failure the holder keeps them for its way back.
	Files []*os.File
}

// Factory creates the host of a new holder.
type Factory interface {
	New(ctx context.Context, p HostParams) (Host, error)
}

// Restorer is implemented by factories whose hosts survive a self-upgrade.
type Restorer interface {
	// Check decodes a copy of a host's state the way Restore would, without a program: the canary run of a new
	// binary before any live holder switches to it.
	Check(ctx context.Context, p HostParams, state []byte) error
	// Restore rebuilds a host after exec from its state and the program handed over. It tries the host's restore
	// chain (an engine snapshot, a redraw the old engine encoded, a replay of p.Ring) and returns the step that
	// worked. A nil state asks for the last resort: a fresh terminal on the adopted program.
	//
	// A Restore that fails must leave the program as it found it: the PTY master open and the program not
	// collected, so the holder can return to its previous binary or try again without state. Failing before
	// pty.Adopt is the simplest way to keep that promise.
	Restore(ctx context.Context, p HostParams, state []byte, h pty.Handoff) (Host, string, error)
}

// Freezer is implemented by hosts that a holder can carry across a self-upgrade.
type Freezer interface {
	// Snapshot encodes the host's state without disturbing it, for the canary.
	Snapshot(ctx context.Context) ([]byte, error)
	// Freeze stops all activity of the host, so that no PTY read or write is in flight and none starts, and
	// returns its final state and the PTY hand-over. Thaw undoes Freeze when the exec fails.
	Freeze(ctx context.Context) (Frozen, error)
}

// Frozen is the state of a frozen host. Handoff.Master is -1 when there is no program to hand over (a bridge, or a
// program that ended).
type Frozen struct {
	State   []byte
	Handoff pty.Handoff
	// Files are open files the host hands to the next image (a running file recording's); they stay the host's.
	Files []*os.File
	Thaw  func()
}

// SessionFactory creates hosts from the session package: the in-process wisp.Session, with the holder's ring as
// its raw output ring, its events forwarded to the holder's journal, and its stream admissions asked of the
// manager. Its hosts survive self-upgrades.
type SessionFactory struct{}

var _ Restorer = SessionFactory{}

func sessionConfig(p HostParams) session.Config {
	s := p.Settings
	cfg := session.Config{
		Spec:            p.Spec,
		ID:              p.ID,
		Number:          p.Number,
		Created:         p.Created,
		Logger:          p.Logger,
		Limits:          s.Limits,
		MaxAttach:       s.MaxAttach,
		Clipboard:       s.Clipboard,
		Scrollback:      s.Scrollback,
		Colors:          s.Colors,
		MemoryCap:       s.MemoryCap,
		Env:             s.Env.config(),
		Record:          s.Record.config(),
		Ring:            p.Ring,
		QueueBytes:      s.QueueBytes,
		LiveRetainBytes: s.LiveRetainBytes,
		StopGrace:       s.StopGrace.Std(),
		StallTimeout:    s.StallTimeout.Std(),
		LeaseWait:       s.LeaseWait.Std(),
		SampleInterval:  s.SampleInterval.Std(),
		Admit:           p.Admit,
	}
	if p.Sink != nil {
		sink := p.Sink
		cfg.Sink = func(e session.Event) {
			sink(Event{Sections: e.Sections, Seq: e.Seq, Happened: e.Happened, Removed: e.Removed})
		}
	}
	return cfg
}

// New starts a session.
func (SessionFactory) New(ctx context.Context, p HostParams) (Host, error) {
	s, err := session.New(ctx, sessionConfig(p))
	if err != nil {
		return nil, err
	}
	return sessionHost{s}, nil
}

// Check decodes a session's state for the canary.
func (SessionFactory) Check(_ context.Context, p HostParams, state []byte) error {
	var ring session.Ring
	if p.Ring != nil {
		ring = p.Ring
	}
	_, err := session.Check(state, ring)
	return err
}

// Restore rebuilds a session after exec.
func (SessionFactory) Restore(ctx context.Context, p HostParams, state []byte, h pty.Handoff) (Host, string, error) {
	s, method, err := session.Restore(ctx, sessionConfig(p), state, h, p.Files)
	if err != nil {
		return nil, "", err
	}
	return sessionHost{s}, method, nil
}

// sessionHost adapts a session to the holder's Freezer.
type sessionHost struct{ *session.Session }

func (h sessionHost) Freeze(ctx context.Context) (Frozen, error) {
	f, err := h.Session.Freeze(ctx)
	if err != nil {
		return Frozen{}, err
	}
	return Frozen{State: f.State, Handoff: f.Handoff, Files: f.Files, Thaw: f.Thaw}, nil
}

// Settings configure the session a holder hosts: the parts of session.Config that a manager chooses. They travel to
// the holder process as JSON.
type Settings struct {
	Limits     api.Limits    `json:"limits,omitzero"`
	MaxAttach  int           `json:"max_attach,omitzero"`
	Clipboard  api.Clipboard `json:"clipboard,omitzero"`
	Scrollback int64         `json:"scrollback,omitzero"`
	// Colors mirrors session.Config.Colors.
	Colors api.Colors `json:"colors,omitzero"`
	// MemoryCap mirrors session.Config.MemoryCap.
	MemoryCap  int64          `json:"memory_cap,omitzero"`
	Env        EnvSettings    `json:"env,omitzero"`
	Record     RecordSettings `json:"record,omitzero"`
	QueueBytes int            `json:"queue_bytes,omitzero"`
	// LiveRetainBytes mirrors session.Config.LiveRetainBytes.
	LiveRetainBytes int `json:"live_retain_bytes,omitzero"`

	StopGrace      api.Duration `json:"stop_grace_ms,omitzero"`
	StallTimeout   api.Duration `json:"stall_timeout_ms,omitzero"`
	LeaseWait      api.Duration `json:"lease_wait_ms,omitzero"`
	SampleInterval api.Duration `json:"sample_interval_ms,omitzero"`
}

// EnvSettings mirror session.EnvConfig. A holder runs with a sanitized environment, so a manager that wants
// programs to inherit its own environment passes it in Inherited.
type EnvSettings struct {
	Prefix       string   `json:"prefix,omitzero"`
	NoSessionVar bool     `json:"no_session_var,omitzero"`
	Base         []string `json:"base,omitzero"`
	Inherited    []string `json:"inherited,omitzero"`
	Strip        []string `json:"strip,omitzero"`
	Term         string   `json:"term,omitzero"`
}

func (e EnvSettings) config() session.EnvConfig {
	return session.EnvConfig{Prefix: e.Prefix, NoSessionVar: e.NoSessionVar, Base: e.Base, Inherited: e.Inherited,
		Strip: e.Strip, Term: e.Term}
}

// RecordSettings mirror session.RecordConfig.
type RecordSettings struct {
	Dir         string       `json:"dir,omitzero"`
	Base        string       `json:"base,omitzero"`
	MaxBytes    int64        `json:"max_bytes,omitzero"`
	RotateEvery api.Duration `json:"rotate_every_ms,omitzero"`
	// Quota is read from earlier builds' upgrade state and ignored: the manager keeps the recording directory's quota.
	Quota int64 `json:"quota,omitzero"`
	// InsideDir is the inverse of session.RecordConfig.AllowOutsideDir. It keeps the wire form of earlier builds, so a
	// holder that upgrades from one (whose absent field allowed outside paths) keeps what it was started with.
	InsideDir bool             `json:"inside_dir,omitzero"`
	Policy    api.RecordPolicy `json:"policy,omitzero"`
	// SealKey is the seal key of builds before Policy, read from their upgrade state.
	SealKey string `json:"seal_key,omitzero"`
}

func (r RecordSettings) config() session.RecordConfig {
	return session.RecordConfig{Dir: r.Dir, Base: r.Base, MaxBytes: r.MaxBytes, RotateEvery: r.RotateEvery.Std(),
		AllowOutsideDir: !r.InsideDir, Policy: r.policy()}
}

// policy returns the recording policy, with the seal key of an older build's settings.
func (r RecordSettings) policy() api.RecordPolicy {
	p := r.Policy
	if p.SealKey == "" {
		p.SealKey = r.SealKey
	}
	return p
}

// Params describe a holder's session and settings: what a manager passes to Spawn and what a holder carries across
// a self-upgrade.
type Params struct {
	ID      api.ID    `json:"id"`
	Number  int       `json:"number,omitzero"`
	Created time.Time `json:"created,omitzero"`
	Spec    api.Spec  `json:"spec"`
	// Dir is the rendezvous directory (see Rendezvous).
	Dir      string   `json:"dir"`
	Settings Settings `json:"settings,omitzero"`
	// RingBytes is the size of the raw output ring; zero means DefaultRingBytes.
	RingBytes int `json:"ring_bytes,omitzero"`
	// Orphan is how long an ended session's holder waits for a manager before it exits; zero means DefaultOrphan.
	// Running sessions wait for a manager without limit while the rendezvous directory exists; once it is gone and
	// no manager connected for this long, the program is stopped and the holder exits.
	Orphan api.Duration `json:"orphan_ms,omitzero"`
	// NoDiskState forbids passing session state through a file during a self-upgrade, even an unlinked one; the
	// state then travels only through the manager, and a holder whose manager keeps no state does not upgrade.
	NoDiskState bool `json:"no_disk_state,omitzero"`
	// Lock is the session's lock (token hashes only) from its start, so it is locked from its first byte; nil
	// means open. LockParam converts a lock for it; the manager updates it later with Conn.KeepLock.
	Lock *proto.Lock `json:"lock,omitzero"`
	// Self is the session's self credential (Policy.SelfMeta), which the holder reports in its welcome so that a
	// manager that cannot derive it any more (its realm key was lost) still knows the credential the program has.
	Self string `json:"self,omitzero"`
}

// DefaultOrphan is how long an ended session's holder waits for a manager when Params.Orphan is zero.
const DefaultOrphan = 10 * time.Minute

func (p Params) orphan() time.Duration {
	if p.Orphan <= 0 {
		return DefaultOrphan
	}
	return p.Orphan.Std()
}
