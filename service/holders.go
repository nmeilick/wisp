package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/session"
)

// DefaultTailBytes is how much of each session's newest raw output the manager keeps, to show the last screen of a
// session whose holder died.
const DefaultTailBytes = 64 << 10

// HolderConfig configures the holder backend.
type HolderConfig struct {
	// Executable is the binary holders run (docs/embedding.md E16); empty means this program. A self-upgrade moves
	// it to the upgraded binary, so later sessions start with it too.
	Executable string
	// Env is the holders' own environment, without wisp's credentials (session.ScrubEnv); nil means
	// holder.SanitizeEnv(os.Environ()). Programs get theirs from the session settings.
	Env []string
	// Stderr receives the holders' logs; nil discards them.
	Stderr *os.File
	// RingBytes sizes each holder's raw output ring; zero means the holder's default.
	RingBytes int
	// Orphan is how long the holder of an ended session waits for a manager; zero means the holder's default. A
	// holder whose realm directory is gone stops its running program after the same time without a manager.
	Orphan time.Duration
	// NoDiskState forbids holders to pass their state through a file during a self-upgrade (E9); the state then
	// travels only through the manager's memory.
	NoDiskState bool
	// VerifyBinary checks a new binary before any holder switches to it (E9); nil accepts every binary.
	VerifyBinary func(ctx context.Context, path string) error
	// TailBytes is how much raw output per session the manager keeps for lost sessions; zero means
	// DefaultTailBytes.
	TailBytes int
}

// Holders is the backend that runs every session in a holder process of its own, which survives the manager. It
// needs a realm: New adopts the realm's running holders through it before serving.
type Holders struct {
	cfg HolderConfig

	mu       sync.Mutex
	rv       holder.Rendezvous
	ready    bool
	epoch    uint64
	key      []byte // derives self credentials, so they survive the manager
	exe      string
	pin      *pinnedExe     // what new holders run when set (HolderConfig.Executable empty), else exe
	spawning map[string]int // pinned paths holder starts in progress run from
	// pinMu orders making a new pin against pruning, so a prune never removes a pinned binary that is about to
	// become the pin.
	pinMu     sync.Mutex
	runDir    string // the realm's runtime directory, where macOS keeps pinned binaries
	version   string
	log       *slog.Logger
	fenced    func()
	admitOpen func(kind api.StreamKind, role api.AttachRole) func()
	sessions  map[api.ID]*held
	// afterAdopt, set by tests, runs right after a holder is adopted, before its session is read.
	afterAdopt func(h *held)
	relays     atomic.Int64 // streams handed to a relay
}

var (
	_ Backend  = (*Holders)(nil)
	_ Adopter  = (*Holders)(nil)
	_ Upgrader = (*Holders)(nil)
)

// NewHolders returns the holder backend.
func NewHolders(cfg HolderConfig) *Holders {
	if cfg.TailBytes <= 0 {
		cfg.TailBytes = DefaultTailBytes
	}
	return &Holders{cfg: cfg, exe: cfg.Executable, sessions: map[api.ID]*held{},
		log: slog.New(slog.DiscardHandler)}
}

// realmState is what the manager keeps in the runtime directory between its lives: the instance its holders belong
// to and the key of the self credentials. It holds no session state.
type realmState struct {
	Instance api.ID `json:"instance"`
	Key      string `json:"key"`
}

func loadRealmState(dir string) (realmState, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "manager.state"))
	if err != nil {
		return realmState{}, false
	}
	var st realmState
	if json.Unmarshal(b, &st) != nil || !st.Instance.Valid(api.KindInstance) {
		return realmState{}, false
	}
	if k, err := hex.DecodeString(st.Key); err != nil || len(k) != 32 {
		return realmState{}, false
	}
	return st, true
}

func saveRealmState(dir string, st realmState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "manager.state.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "manager.state"))
}

// holderRendezvous returns where the holders of the realm with the completed dirs listen.
func holderRendezvous(dirs RealmDirs) holder.Rendezvous {
	if runtime.GOOS == "windows" {
		return holder.Rendezvous{Dir: dirs.Dir}
	}
	return holder.Rendezvous{Dir: filepath.Join(dirs.RuntimeDir, "h")}
}

// Adopt connects to every holder of the realm, takes them over with an epoch above any they accepted, and removes
// endpoints without a holder (the manager holds the realm lock).
func (b *Holders) Adopt(ctx context.Context, r AdoptRequest) (AdoptResult, error) {
	dirs := r.Realm.Dirs()
	rv := holderRendezvous(dirs)
	if err := rv.Prepare(); err != nil {
		return AdoptResult{}, err
	}
	log := r.Config.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	pending, stale, errs := rv.ConnectAll(ctx)
	for _, err := range errs {
		log.Warn("a holder could not be reached", "err", err)
	}
	for _, id := range stale {
		if err := rv.RemoveStale(id); err != nil {
			log.Warn("removing a stale holder endpoint failed", "session", id, "err", err)
		}
	}
	// The first connections only find the highest epoch: a holder drops a connection that sends no hello within
	// its first-frame timeout, so each holder is connected again right before it is adopted.
	var epoch uint64
	ids := make([]api.ID, 0, len(pending))
	for _, p := range pending {
		epoch = max(epoch, p.Info().Epoch)
		ids = append(ids, p.Info().ID)
		p.Close()
	}
	st, ok := loadRealmState(dirs.RuntimeDir)
	if !ok && len(pending) > 0 {
		log.Warn("the manager state is missing; sessions whose holders do not report their self credential get new ones")
	}
	if !ok || len(pending) == 0 {
		inst, err := api.NewID(api.KindInstance, nil)
		if err != nil {
			return AdoptResult{}, err
		}
		key := st.Key
		if !ok {
			k := make([]byte, 32)
			if _, err := rand.Read(k); err != nil {
				return AdoptResult{}, err
			}
			key = hex.EncodeToString(k)
		}
		st = realmState{Instance: inst, Key: key}
		if err := saveRealmState(dirs.RuntimeDir, st); err != nil {
			return AdoptResult{}, fmt.Errorf("saving the manager state: %w", err)
		}
	}
	key, _ := hex.DecodeString(st.Key)

	b.mu.Lock()
	b.rv, b.ready, b.epoch, b.key, b.log, b.fenced, b.admitOpen = rv, true, epoch+1, key, log, r.Fenced, r.AdmitOpen
	if b.exe == "" {
		if exe, err := os.Executable(); err == nil {
			b.exe = exe
		}
	}
	b.runDir = dirs.RuntimeDir
	if b.pin == nil && b.cfg.Executable == "" {
		// New holders must still start when this program's file is deleted or replaced while it runs, as an
		// update or a test's cleanup does.
		if p, err := pinBinary("", dirs.RuntimeDir); err == nil && p != nil {
			b.setPinLocked(p)
		} else if err != nil {
			log.Warn("holders start from the program's path, which must stay in place", "err", err)
		}
	}
	b.version = r.Version
	b.mu.Unlock()

	res := AdoptResult{Instance: st.Instance, Epoch: epoch}
	prune := len(errs) == 0
	// Adopt several holders at a time, so a slow or upgrading holder (each may take adoptTimeout or busyWait)
	// does not hold up the rest, and a realm with many sessions is served soon after a crash. The results keep the
	// listing's order.
	type adopted struct {
		h   *held
		in  api.SessionInfo
		err error
	}
	results := make([]adopted, len(ids))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(len(ids), adoptParallel) {
		wg.Go(func() {
			for i := range work {
				// One more try, unless the holder is gone: a holder must not stay unadopted for a passing fault.
				for attempt := 0; attempt < 2; attempt++ {
					results[i].h, results[i].in, results[i].err = b.adoptOne(ctx, ids[i], r.Config)
					if err := results[i].err; err == nil || errors.Is(err, holder.ErrStale) ||
						errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
						break
					}
				}
			}
		})
	}
	for i := range ids {
		work <- i
	}
	close(work)
	wg.Wait()
	for i, id := range ids {
		h, in, err := results[i].h, results[i].in, results[i].err
		if err != nil {
			log.Warn("adopting a holder failed; its session stays with the holder", "session", id, "err", err)
			prune = false // it may run from a pinned binary
			continue
		}
		b.mu.Lock()
		b.sessions[h.id] = h
		b.mu.Unlock()
		ad := Adopted{Session: h, Info: in}
		c := h.currentConn()
		if c != nil {
			ad.Lock = c.Lock()
		}
		if in.Policy != nil && len(in.Policy.SelfMeta) > 0 {
			ad.Self, ad.SelfMeta = b.SelfCredential(in.ID), slices.Clone(in.Policy.SelfMeta)
			if c != nil && c.Self() != "" {
				ad.Self = c.Self() // what the program has, even when the realm key changed
			}
		}
		res.Sessions = append(res.Sessions, ad)
	}
	if prune {
		b.prunePins()
	}
	return res, nil
}

// SelfCredential derives a session's self credential from the realm's key, so the manager that adopts the session
// knows it without the holder telling.
func (b *Holders) SelfCredential(id api.ID) string {
	b.mu.Lock()
	key := b.key
	b.mu.Unlock()
	if len(key) == 0 {
		return "" // not adopted yet: the manager makes a random credential instead
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte("self:" + id))
	tok, err := api.NewToken(bytes.NewReader(m.Sum(nil)))
	if err != nil {
		panic(err) // a 32-byte reader always suffices
	}
	return tok
}

func (b *Holders) adoptOptions(h *held, cfg session.Config, resume *uint64) holder.AdoptOptions {
	b.mu.Lock()
	epoch, version, admitOpen := b.epoch, b.version, b.admitOpen
	b.mu.Unlock()
	return holder.AdoptOptions{
		Epoch: epoch, Output: true, Resume: resume, Version: version, Logger: cfg.Logger, Limits: cfg.Limits,
		Admit: cfg.Admit, AdmitOpen: admitOpen,
		Handlers: holder.Handlers{
			Output: h.output,
			Gap:    h.gap,
			Event:  h.event,
			Missed: func(uint64) { h.sink(session.Event{ID: h.id, Sections: api.Sections()}) },
			Exit:   func(proto.Exit) { h.sink(session.Event{ID: h.id, Sections: []api.Section{api.SectionProcess}}) },
			Closed: h.closed,
		},
	}
}

// Start spawns a holder for an open session and adopts it.
func (b *Holders) Start(ctx context.Context, cfg session.Config) (BackendSession, error) {
	return b.StartLocked(ctx, cfg, nil)
}

// StartLocked spawns a holder for the session, locked with lock from its start (nil: open), and adopts it.
func (b *Holders) StartLocked(ctx context.Context, cfg session.Config, lock *access.Lock) (BackendSession, error) {
	b.mu.Lock()
	ready, rv := b.ready, b.rv
	b.mu.Unlock()
	if !ready {
		return nil, errors.New("service: the holder backend needs a realm")
	}
	// The pin stays counted until the holder is registered with the path it runs from, so neither a release nor a
	// prune can take it away meanwhile.
	exe, unuse := b.usePin()
	defer unuse()
	p := holder.Params{
		ID: cfg.ID, Number: cfg.Number, Created: cfg.Created, Spec: cfg.Spec, Dir: rv.Dir,
		Settings: settingsOf(cfg), RingBytes: b.cfg.RingBytes, Orphan: api.Duration(b.cfg.Orphan),
		NoDiskState: b.cfg.NoDiskState, Lock: holder.LockParam(lock),
	}
	if len(cfg.Spec.Policy.SelfMeta) > 0 {
		// The same credential the manager put into the program's environment (selfMinter).
		p.Self = b.SelfCredential(cfg.ID)
	}
	var env []string
	if b.cfg.Env != nil {
		env = session.ScrubEnv(b.cfg.Env, cfg.Env.Prefix)
	}
	sp, err := holder.Spawn(ctx, holder.SpawnConfig{Params: p, Executable: exe, Env: env,
		Stderr: b.cfg.Stderr, Logger: cfg.Logger})
	if err != nil {
		return nil, err
	}
	// A start that fails after the spawn must not leave a session behind that the client was told never started.
	abandon := func(err error) (BackendSession, error) {
		if proc, perr := os.FindProcess(sp.PID); perr == nil {
			_ = proc.Kill()
		}
		_ = rv.RemoveStale(cfg.ID)
		return nil, err
	}
	pend, err := rv.Connect(ctx, cfg.ID)
	if err != nil {
		return abandon(err)
	}
	h := b.newHeld(cfg.ID, cfg)
	h.exe = exe
	conn, err := pend.Adopt(ctx, b.adoptOptions(h, cfg, nil))
	if err != nil {
		pend.Close()
		return abandon(err)
	}
	h.setConn(conn)
	b.mu.Lock()
	b.sessions[h.id] = h
	b.mu.Unlock()
	return h, nil
}

// settingsOf turns the session configuration into the settings a holder takes.
func settingsOf(cfg session.Config) holder.Settings {
	env := holder.EnvSettings{Prefix: cfg.Env.Prefix, NoSessionVar: cfg.Env.NoSessionVar, Base: cfg.Env.Base,
		Strip: cfg.Env.Strip, Term: cfg.Env.Term}
	if cfg.Spec.Program.InheritEnv {
		// A holder runs with a sanitized environment, so the environment to inherit travels with the params.
		inherited := cfg.Env.Inherited
		if inherited == nil {
			inherited = os.Environ()
		}
		env.Inherited = session.ScrubEnv(inherited, cfg.Env.Prefix)
	}
	return holder.Settings{
		Limits: cfg.Limits, MaxAttach: cfg.MaxAttach, Clipboard: cfg.Clipboard, Scrollback: cfg.Scrollback, MemoryCap: cfg.MemoryCap, Env: env,
		Colors: cfg.Colors,
		Record: holder.RecordSettings{Dir: cfg.Record.Dir, Base: cfg.Record.Base, MaxBytes: cfg.Record.MaxBytes,
			RotateEvery: api.Duration(cfg.Record.RotateEvery), InsideDir: !cfg.Record.AllowOutsideDir,
			Policy: cfg.Record.Policy},
		QueueBytes: cfg.QueueBytes, LiveRetainBytes: cfg.LiveRetainBytes, StopGrace: api.Duration(cfg.StopGrace), StallTimeout: api.Duration(cfg.StallTimeout),
		LeaseWait: api.Duration(cfg.LeaseWait), SampleInterval: api.Duration(cfg.SampleInterval),
	}
}

// Close detaches from every holder; their sessions keep running for the next manager. Stopping, when asked, has
// already happened through the sessions.
func (b *Holders) Close(ctx context.Context, stop bool) error {
	b.mu.Lock()
	hs := make([]*held, 0, len(b.sessions))
	for _, h := range b.sessions {
		hs = append(hs, h)
	}
	b.setPinLocked(nil)
	b.mu.Unlock()
	for _, h := range hs {
		_ = h.Close()
	}
	return nil
}

// memoryTimeout bounds asking the holders for their memory.
const memoryTimeout = 2 * time.Second

// Memory returns the memory the holders use: the resident sets they report.
func (b *Holders) Memory() int64 {
	var n int64
	for _, m := range b.MemoryDetail() {
		n += m.Resident
	}
	return n
}

// MemoryDetail returns the memory each holder that answered reports, ordered by session.
func (b *Holders) MemoryDetail() []api.ProcessMemory {
	ctx, cancel := context.WithTimeout(context.Background(), memoryTimeout)
	defer cancel()
	var mu sync.Mutex
	var out []api.ProcessMemory
	b.each(func(c *holder.Conn) {
		if m, err := c.Memory(ctx); err == nil {
			mu.Lock()
			out = append(out, api.ProcessMemory{Session: c.ID(), PID: m.PID, Resident: m.Resident, GoHeap: m.GoHeap,
				GoTotal: m.GoTotal, Engine: m.Engine, FDs: m.FDs})
			mu.Unlock()
		}
	})
	slices.SortFunc(out, func(x, y api.ProcessMemory) int { return compareIDs(x.Session, y.Session) })
	return out
}

// Compact asks every holder to return its terminal engine's memory to the system, and returns the memory the
// holders use afterwards.
func (b *Holders) Compact(ctx context.Context) int64 {
	var n atomic.Int64
	b.each(func(c *holder.Conn) {
		if m, err := c.Compact(ctx, 0); err == nil {
			n.Add(m.Resident)
		} else if m, err := c.Memory(ctx); err == nil {
			n.Add(m.Resident)
		}
	})
	return n.Load()
}

// each calls f for every connected holder, concurrently, and returns once all calls returned.
func (b *Holders) each(f func(c *holder.Conn)) {
	b.mu.Lock()
	var conns []*holder.Conn
	for _, h := range b.sessions {
		if c := h.currentConn(); c != nil {
			conns = append(conns, c)
		}
	}
	b.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(func() { f(c) })
	}
	wg.Wait()
}

// UpgradeOutcome is how one holder's self-upgrade ended.
type UpgradeOutcome struct {
	ID api.ID
	// From and To are the versions before and after; Method is the restore step that worked.
	From, To, Method string
	// Fallback reports that the new code failed to restore and the holder returned to its previous binary.
	Fallback bool
	// Error says why the upgrade did not happen or failed.
	Error    string
	Duration time.Duration
}

// Upgrader is implemented by backends whose sessions can move to a new binary without ending.
type Upgrader interface {
	Upgrade(ctx context.Context, path string) ([]UpgradeOutcome, error)
}

// Upgrade moves every running holder to the binary at path (Linux and macOS): it checks the binary with
// VerifyBinary, then upgrades the holders one after another. Each holder first runs the new binary as a canary on a
// copy of its state and hands its state to this manager, which keeps it in memory across the exec. The first holder
// whose upgrade fails or falls back stops the run, so a bad binary reaches at most one session, which returns to
// its previous binary by itself. Later sessions start with the new binary. An empty path means the binary new
// holders start from (HolderConfig.Executable, else this program), as updated in place.
func (b *Holders) Upgrade(ctx context.Context, path string) ([]UpgradeOutcome, error) {
	if runtime.GOOS == "windows" {
		return nil, api.Errorf(api.CodeUnsupported, "holders on Windows keep their code until their session restarts")
	}
	if path == "" {
		b.mu.Lock()
		path = b.exe
		b.mu.Unlock()
		if path == "" {
			return nil, api.Errorf(api.CodeUnsupported, "no holder binary is known yet")
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil || !fi.Mode().IsRegular() {
		return nil, api.Invalid("path", "%s is not a regular file", abs)
	}
	if b.cfg.VerifyBinary != nil {
		if err := b.cfg.VerifyBinary(ctx, abs); err != nil {
			e := api.Errorf(api.CodeRefused, "the binary was refused: %v", err)
			return nil, e
		}
	}
	b.mu.Lock()
	hs := make([]*held, 0, len(b.sessions))
	for _, h := range b.sessions {
		hs = append(hs, h)
	}
	b.mu.Unlock()
	slices.SortFunc(hs, func(x, y *held) int { return compareIDs(x.id, y.id) })
	var out []UpgradeOutcome
	for _, h := range hs {
		c := h.currentConn()
		if c == nil {
			continue
		}
		res, err := c.Upgrade(ctx, abs)
		o := UpgradeOutcome{ID: h.id, From: res.From, To: res.To, Method: res.Method, Fallback: res.Fallback,
			Error: res.Error, Duration: res.Duration.Std()}
		if err != nil {
			o.Error = err.Error()
		}
		out = append(out, o)
		if err != nil || res.Fallback {
			return out, nil
		}
		b.mu.Lock()
		h.exe = abs
		b.mu.Unlock()
		h.sink(session.Event{ID: h.id, Sections: []api.Section{api.SectionProcess}})
	}
	defer b.prunePins()
	var pin *pinnedExe
	b.pinMu.Lock()
	defer b.pinMu.Unlock()
	b.mu.Lock()
	dir, pinning := b.runDir, b.cfg.Executable == "" && b.ready && b.pin != nil
	b.mu.Unlock()
	if pinning {
		// Holders started from now on run the new binary, and must still start when it is deleted later.
		if pin, err = pinBinary(abs, dir); err != nil {
			b.log.Warn("holders start from the upgraded binary's path, which must stay in place", "err", err)
		}
	}
	b.mu.Lock()
	b.exe = abs
	if pinning && b.pin != nil {
		b.setPinLocked(pin)
	} else if pin != nil {
		pin.release() // the backend closed meanwhile
	}
	b.mu.Unlock()
	return out, nil
}

func compareIDs(a, b api.ID) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (b *Holders) forget(h *held) {
	b.mu.Lock()
	if b.sessions[h.id] == h {
		delete(b.sessions, h.id)
	}
	b.mu.Unlock()
}

var _ wisp.Session = (*held)(nil)

// busyWait bounds how long the manager retries a holder that refuses its hello as busy: one that is upgrading
// refuses until its canary and exec are done.
const busyWait = 35 * time.Second

func isBusy(err error) bool {
	rej, ok := errors.AsType[*holder.RejectError](err)
	return ok && rej.Reason == proto.RejectBusy
}

// adoptBusy connects to a holder again until it stops refusing as busy.
func (b *Holders) adoptBusy(ctx context.Context, h *held, resume *uint64) (*holder.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, busyWait)
	defer cancel()
	b.mu.Lock()
	rv := b.rv
	b.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		p, err := rv.Connect(ctx, h.id)
		if err != nil {
			return nil, err
		}
		conn, err := p.Adopt(ctx, b.adoptOptions(h, h.cfg, resume))
		if err == nil {
			return conn, nil
		}
		p.Close()
		if !isBusy(err) {
			return nil, err
		}
	}
}

// adoptParallel bounds the holders a new manager adopts at a time.
const adoptParallel = 16

// adoptTimeout bounds adopting one holder, besides waiting for one that is upgrading.
const adoptTimeout = 15 * time.Second

// adoptOne connects to one holder, takes it over, and reads its session.
func (b *Holders) adoptOne(ctx context.Context, id api.ID, cfg session.Config) (*held, api.SessionInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, adoptTimeout)
	defer cancel()
	p, err := b.rv.Connect(ctx, id)
	if err != nil {
		return nil, api.SessionInfo{}, err
	}
	info := p.Info()
	h := b.newHeld(id, cfg)
	h.exe = info.Exe
	// Ask for the output the manager's tail holds, so a lost session can still show its last screen.
	from := info.Output.Oldest
	if info.Output.End > uint64(b.cfg.TailBytes) {
		from = max(from, info.Output.End-uint64(b.cfg.TailBytes))
	}
	h.tailEnd = from
	conn, err := p.Adopt(ctx, b.adoptOptions(h, cfg, &from))
	if err != nil {
		p.Close()
		if !isBusy(err) {
			return nil, api.SessionInfo{}, err
		}
		if conn, err = b.adoptBusy(context.WithoutCancel(ctx), h, &from); err != nil {
			return nil, api.SessionInfo{}, err
		}
	}
	h.setConn(conn)
	if b.afterAdopt != nil {
		b.afterAdopt(h)
	}
	h.raisePolicy(conn)
	in, err := h.adoptedStatus(ctx)
	if err != nil {
		// Give the holder back untouched, so no reconnect keeps it for a session this manager does not list; the
		// next attempt or the next manager adopts it.
		h.mu.Lock()
		h.closing = true
		c := h.conn
		h.mu.Unlock()
		if c != nil {
			_ = c.Detach(context.Background())
		}
		return nil, api.SessionInfo{}, err
	}
	return h, in, nil
}

// adoptedStatus reads an adopted session's object. A connection that drops right after the adoption is reconnected
// by recover, so the read is tried again on the new connection until ctx ends; a holder that died meanwhile fails it,
// as this manager never read its session.
func (h *held) adoptedStatus(ctx context.Context) (api.SessionInfo, error) {
	for {
		r, err := h.remote()
		if err != nil {
			return api.SessionInfo{}, err
		}
		in, err := r.Status(ctx)
		if err == nil {
			h.mu.Lock()
			if !h.lost {
				h.last = in
			}
			h.mu.Unlock()
			return in, nil
		}
		select {
		case <-ctx.Done():
			return api.SessionInfo{}, err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// raisePolicy brings an adopted session under this manager's recording policy when it is stricter than the one the
// session started with. Only the holder enforces a session's recording policy, so a holder that is busy (frozen for
// an upgrade, say) is asked again until it answers, the connection drops (a reconnect asks again), or the session
// goes. A holder from before the call keeps its own policy, and the log says so.
func (h *held) raisePolicy(c *holder.Conn) {
	floor := h.cfg.Record.Policy
	if !floor.Active() {
		return
	}
	try := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), policyTimeout)
		defer cancel()
		_, err := c.RaiseRecordPolicy(ctx, floor)
		return err
	}
	err := try()
	if err == nil {
		return
	}
	if errors.Is(err, api.CodeNoRoute) {
		h.b.log.Warn("a holder too old for the recording policy keeps its own", "session", h.id)
		return
	}
	go func() {
		for wait := 200 * time.Millisecond; err != nil; wait = min(2*wait, 5*time.Second) {
			if !transient(err) {
				h.b.log.Warn("an adopted session keeps the recording policy it started with", "session", h.id,
					"err", err)
				return
			}
			h.b.log.Warn("raising an adopted session's recording policy failed; retrying", "session", h.id, "err", err)
			select {
			case <-c.Done():
				return // closed, detached, or dropped; a reconnect asks again
			case <-time.After(wait):
			}
			h.mu.Lock()
			stale := h.closing || h.conn != c
			h.mu.Unlock()
			if stale {
				return
			}
			err = try()
		}
	}()
}

// transient reports errors after which asking a holder again may succeed: it is busy, unreachable for a moment,
// or slow.
func transient(err error) bool {
	return errors.Is(err, api.CodeBusy) || errors.Is(err, api.CodeUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, api.CodeTimeout)
}

// policyTimeout bounds one attempt to hand a holder the recording policy.
const policyTimeout = 10 * time.Second

func (b *Holders) currentEpoch() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.epoch
}
