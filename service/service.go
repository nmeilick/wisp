package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/access"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/stream"
)

// Defaults for Config fields left at zero.
const (
	DefaultEventRing     = 4096
	DefaultEventInterval = 100 * time.Millisecond
)

// Config configures a [Service]. Every field is optional.
type Config struct {
	// Realm names the realm the manager owns. With a zero Dir the manager runs without a realm: it takes no lock,
	// writes no files, cannot serve other processes, and must use a backend that needs no realm (the in-process one).
	Realm RealmDirs
	// Serve makes the manager listen on the realm's endpoint (RealmDirs.Endpoint) and serve the wire API there to
	// processes of the same user, as an ambient listener. Run serves it; [Ensure] relies on it.
	Serve bool

	// Backend runs the sessions; nil means the in-process backend.
	Backend Backend
	// Authorizer decides every call of a scoped view; nil means the tokens and roles of package access over Tokens,
	// which offers locked sessions (feature locks). A host authorizer gets the feature only together with Tokens,
	// which it then promises to enforce (for example by wrapping an access.Authorizer); see also [SameUser].
	Authorizer wisp.Authorizer
	// Tokens is the token store of locked sessions and groups and of the daemon token. Nil opens one in the realm's
	// state directory (access.FileName), or keeps it in memory without a realm.
	Tokens *access.Store
	// WeakTokens lets the store opened for a nil Tokens accept human-chosen token secrets (access.Options).
	WeakTokens bool
	// TokenEndpoint makes the manager also serve the realm's token-only endpoint (RealmDirs.TokenEndpoint), where a
	// peer's identity counts for nothing and every request needs a token: give it to sandboxed programs instead of
	// the realm's endpoint. It needs a realm.
	TokenEndpoint bool
	// Persister keeps ended sessions (feature persist); nil keeps nothing.
	Persister Persister
	// EndedRetention is how long a session stays after its program ended; then the manager removes it as a remove
	// request would. Zero means DefaultEndedRetention; a negative value keeps ended sessions until they are removed.
	EndedRetention time.Duration

	Logger *slog.Logger
	// Clock is the time source of the manager and its sessions; nil means the system clock.
	Clock session.Clock
	// Limits bound requests; the zero value means api.DefaultLimits.
	Limits api.Limits
	// Version is the server release discovery and diagnostics report; empty means "dev".
	Version string

	// MaxSessions limits the sessions whose program runs or waits to run (session_limit); zero means no limit.
	MaxSessions int
	// MaxBridges limits running bridge sessions (bridge_limit); zero means no limit.
	MaxBridges int
	// MaxViewers limits attach streams across all sessions (viewer_limit); zero means no limit.
	MaxViewers int
	// MaxSessionViewers limits each session's attach streams (viewer_limit); zero means no limit.
	MaxSessionViewers int
	// MemoryBudget limits the memory of the manager and its sessions in bytes: once it is used up, a start first
	// asks the backend to compact its sessions' engines and fails with limit if that does not free enough. Zero
	// means no budget. Holders count with the resident set each reports. It is checked only when a session starts
	// and never stops a running one; Session.MemoryCap and api.SessionLimits.Memory bound each session's engine.
	MemoryBudget int64
	// LiveRetainTotal caps the bytes all live recording streams together keep queued for slow readers (each up to
	// Session.LiveRetainBytes); zero means a quarter of MemoryBudget when one is set, else DefaultLiveRetainTotal.
	// A stream opened when the cap is used up keeps only the plain attach queue, and drops to a gap past it.
	LiveRetainTotal int64
	// LiveRetainShare caps what one principal's live recording streams keep together; zero means a quarter of
	// LiveRetainTotal. The host's own system principal is held only to LiveRetainTotal.
	LiveRetainShare int64

	// RecordQuota refuses new recordings into Session.Record.Dir (code limit) while the regular files under it hold
	// this many bytes or more, each counting at least 4 KiB; zero means no quota. The manager keeps a running count
	// (walked when it starts and every few minutes, plus every recording segment that closes there), so the check
	// never holds up a session. Recordings that run on are bounded by Session.Record.MaxBytes, not by the quota.
	RecordQuota int64

	// Session holds the defaults of every session: Env, Record, Clipboard, Scrollback, the timeouts, and the ring and
	// queue sizes. Spec, ID, Number, Created, Logger, Clock, Limits, MaxAttach, Admit, and Sink are set by the manager.
	Session session.Config
	// NoSelf turns the self endpoint off (feature self): Policy.SelfMeta then fails with unsupported.
	NoSelf bool
	// NoCleanStart keeps the files earlier runs kept when Persister is nil, for a host that could not tell whether
	// persistence is on (an unreadable config); otherwise a manager of a realm without a Persister deletes them.
	NoCleanStart bool

	// EventRing is the number of events the events stream keeps for readers that fall behind; zero means
	// DefaultEventRing.
	EventRing int
	// EventInterval is the shortest time between two upserts of one session; zero means DefaultEventInterval.
	EventInterval time.Duration
}

// Service is the manager. It implements wisp.Service for trusted code (as wisp.System()); [Service.As] returns the
// view of a principal, which authorizes every call. Create it with [New], then call [Service.Run].
type Service struct {
	compactMu sync.Mutex
	compacted time.Time // when a start last compacted the sessions
	cfg       Config
	log       *slog.Logger
	clock     session.Clock
	limits    api.Limits
	auth      wisp.Authorizer
	backend   Backend
	realm     *Realm
	instance  api.ID
	epoch     uint64
	started   time.Time
	sys       *view
	hub       *hub
	adm       *admission
	acc       *accessState
	retain    *retainPool
	paused    pausedSet
	quota     *recordQuota

	mu       sync.Mutex
	entries  map[api.ID]*entry
	numbers  map[int]api.ID  // numbers in use; reservations of starts in progress map to ""
	reserved map[string]bool // names of starts in progress
	groups   map[string]*group
	boxes    boxes
	events   int // open events streams
	stopping bool

	listener net.Listener
	server   *http.Server
	handler  *httpapi.Handler
	tok      *served // the token-only endpoint, with Config.TokenEndpoint

	quit     chan struct{} // closed by Close and Shutdown
	quitOnce sync.Once
	done     chan struct{} // closed once everything is released
	ran      chan struct{} // closed when Run starts
	runOnce  sync.Once
	stopAll  bool // Shutdown asked to stop every session
}

// entry is one registered session. The fields after sess are guarded by Service.mu.
type entry struct {
	id        api.ID
	number    int
	created   time.Time
	transport api.Transport
	group     string
	member    string
	sess      BackendSession

	name      string
	meta      map[string]string
	state     api.State
	ended     time.Time
	seq       uint64   // the activity seq of the newest status seen
	self      string   // the self credential, empty without one
	selfMeta  []string // the meta keys the self credential may set
	leased    bool     // the session lives only while a lease holds it
	persisted bool

	// endSeen is when the manager first saw the session ended without a recorded end time (old kept files).
	endSeen time.Time
}

func (e *entry) running() bool { return e.state == api.StateRunning || e.state == api.StatePending }

var (
	_ wisp.Service    = (*Service)(nil)
	_ wisp.Scoper     = (*Service)(nil)
	_ wisp.Creator    = (*Service)(nil)
	_ wisp.Shutdowner = (*Service)(nil)

	_ wisp.SessionUpgrader = (*Service)(nil)
)

// New creates the manager: it takes the realm lock (failing with *ErrRealmLocked when another manager still holds it
// after about a second) and, with Config.Serve, listens on the realm's endpoint. Sessions can start at once; events flow, and the endpoint
// serves, once Run runs.
func New(cfg Config) (*Service, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = stream.SystemClock()
	}
	if cfg.Limits == (api.Limits{}) {
		cfg.Limits = api.DefaultLimits()
	}
	if cfg.Backend == nil {
		cfg.Backend = NewInProcess()
	}
	if err := cfg.Session.Record.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("service: the recording policy: %w", err)
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.EventRing <= 0 {
		cfg.EventRing = DefaultEventRing
	}
	if cfg.EventInterval <= 0 {
		cfg.EventInterval = DefaultEventInterval
	}
	instance, err := api.NewID(api.KindInstance, nil)
	if err != nil {
		return nil, err
	}
	s := &Service{
		cfg: cfg, log: cfg.Logger, clock: cfg.Clock, limits: cfg.Limits, auth: cfg.Authorizer, backend: cfg.Backend,
		instance: instance, epoch: 1, started: cfg.Clock.Now(),
		entries: map[api.ID]*entry{}, numbers: map[int]api.ID{}, reserved: map[string]bool{},
		groups: map[string]*group{},
		quit:   make(chan struct{}), done: make(chan struct{}), ran: make(chan struct{}),
		retain: newRetainPool(cfg),
	}
	s.sys = &view{s: s, p: wisp.System()}
	s.adm = &admission{max: cfg.MaxViewers}
	if cfg.Realm.Dir != "" {
		if s.realm, err = openRealmWaiting(cfg.Realm); err != nil {
			return nil, err
		}
	} else if cfg.Serve || cfg.TokenEndpoint {
		return nil, errors.New("service: serving needs a realm")
	}
	if err := s.initAccess(); err != nil {
		if s.realm != nil {
			s.realm.Close()
		}
		return nil, err
	}
	// The hub's cursors name the instance and epoch, which adoption decides; its sink exists before either, and it
	// adds segments to the quota.
	s.quota = newRecordQuota(cfg.Session.Record.Dir, cfg.RecordQuota, s.log)
	s.hub = newHub(s, cfg.EventRing, cfg.EventInterval)
	if a, ok := cfg.Backend.(Adopter); ok && s.realm != nil {
		if err := s.adopt(a); err != nil {
			s.realm.Close()
			return nil, err
		}
	}
	if cfg.Persister != nil {
		s.restore() // before retainLocks, so a restored session keeps a lock set after it ended
	} else if s.realm != nil && !cfg.NoCleanStart {
		s.startClean()
	}
	s.mu.Lock()
	yielded := s.uniqueNamesLocked()
	s.mu.Unlock()
	// One deadline for all, so hung holders hold up the start only so long.
	kctx, cancel := context.WithTimeout(context.Background(), 2*pumpStatusTimeout)
	s.keepYielded(kctx, yielded)
	cancel()
	s.retainLocks()
	if s.quota != nil {
		go s.quota.run(s.quit) // counts after adoption; segments adopted holders reported meanwhile are in the walk
	}
	if cfg.Serve || cfg.TokenEndpoint {
		if err := s.listen(); err != nil {
			s.realm.Close()
			return nil, err
		}
	}
	return s, nil
}

// Realm returns the realm the manager holds, or nil when it runs without one.
func (s *Service) Realm() *Realm { return s.realm }

// As returns the view of the service that acts for p: every call is checked with the Authorizer, and sessions p may
// not see are absent. As(wisp.System()) allows everything.
func (s *Service) As(p api.Principal) wisp.Service { return &view{s: s, p: p} }

// Run does the manager's background work (merging events, serving the realm's endpoint) until ctx ends, Close or
// Shutdown is called; then it releases everything: streams end with shutdown, in-process sessions end, and the realm
// lock is released. It returns nil after a clean stop.
func (s *Service) Run(ctx context.Context) error {
	first := false
	s.runOnce.Do(func() { first = true; close(s.ran) })
	if !first {
		select {
		case <-s.quit:
			<-s.done
			return nil // closed before Run started
		default:
			return errors.New("service: Run was called twice")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	pumped := make(chan struct{})
	wg.Go(func() { defer close(pumped); s.hub.pump(ctx) })
	wg.Go(func() { s.expireLoop(ctx) })
	serveErr := make(chan error, 2)
	if s.server != nil {
		wg.Go(func() {
			if err := s.server.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- err
			}
		})
	}
	if s.tok != nil {
		wg.Go(func() {
			if err := s.tok.server.Serve(s.tok.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- err
			}
		})
	}
	var err error
	select {
	case <-ctx.Done():
	case <-s.quit:
	case err = <-serveErr:
	}
	s.release(cancel, func() { <-pumped })
	cancel()
	wg.Wait()
	return err
}

// Close ends the manager like the end of Run's context. It returns once everything is released; calling it again
// does nothing.
func (s *Service) Close() error {
	s.quitOnce.Do(func() { close(s.quit) })
	select {
	case <-s.ran:
		<-s.done
	default:
		s.runOnce.Do(func() { close(s.ran) })
		s.release(func() {}, func() {})
	}
	return nil
}

// release stops serving, ends streams and sessions, hands unsaved ended sessions to the persister, and releases the
// realm. It runs once; cancel ends Run's context and pumped waits until the event pump has returned.
func (s *Service) release(cancel, pumped func()) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		<-s.done
		return
	}
	s.stopping = true
	entries := slices.Collect(maps.Values(s.entries))
	groups := slices.Collect(maps.Values(s.groups))
	stopAll := s.stopAll
	s.mu.Unlock()

	s.stopServing()
	s.stopAccess()
	s.hub.close()
	for _, g := range groups {
		g.topics.end(api.EndShutdown)
	}
	cancel()
	ctx := context.Background()
	if stopAll {
		var wg sync.WaitGroup
		for _, e := range entries {
			wg.Go(func() { _ = e.sess.StopWith(ctx, api.StopOptions{}, api.EndedByShutdown) })
		}
		wg.Wait()
	}
	pumped()
	if s.cfg.Persister != nil {
		s.saveUnkept(entries)
	}
	for _, e := range entries {
		_ = e.sess.Close()
	}
	if err := s.backend.Close(ctx, stopAll); err != nil {
		s.log.Warn("closing the backend failed", "err", err)
	}
	s.releaseGuards()
	if s.realm != nil {
		_ = s.realm.Close()
	}
	close(s.done)
}

// Shutdown ends the manager (POST /v1/daemon/shutdown). With IfIdle it refuses with busy while any session runs or
// any stream is open; with Stop it ends every session first. It returns once the shutdown has started.
func (s *Service) Shutdown(ctx context.Context, r api.ShutdownRequest) error {
	return s.sys.Shutdown(ctx, r)
}

// UpgradeSessions moves every running holder to the binary new holders start from (wisp.SessionUpgrader); see
// UpgradeHolders.
func (s *Service) UpgradeSessions(ctx context.Context) ([]api.SessionUpgrade, error) {
	return s.sys.UpgradeSessions(ctx)
}

func (s *Service) shutdown(r api.ShutdownRequest) error {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil
	}
	if r.IfIdle {
		busy := s.events > 0
		for _, e := range s.entries {
			busy = busy || e.running()
		}
		for _, g := range s.groups {
			busy = busy || g.topics.count() > 0
		}
		a := s.adm.counts()
		busy = busy || a.Attach+a.Feed+a.Lease > 0
		if busy {
			s.mu.Unlock()
			return api.Errorf(api.CodeBusy, "sessions run or streams are open")
		}
	}
	s.stopAll = r.Stop
	s.mu.Unlock()
	s.quitOnce.Do(func() { close(s.quit) })
	return nil
}

// errStopping is the error of calls that would start something while the manager shuts down. This Service never
// serves again, so its in-process callers get closed; the HTTP API tells remote clients stopping instead.
func errStopping() error { return api.Errorf(api.CodeClosed, "the server was shut down") }

func noSession(ref any) error { return api.Errorf(api.CodeNoSession, "no session %v", ref) }

// lookup returns the registered session with the ID, or nil.
func (s *Service) lookup(id api.ID) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id]
}

// ordered returns the registered sessions by number.
func (s *Service) ordered() []*entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.orderedLocked()
}

func (s *Service) orderedLocked() []*entry {
	out := slices.Collect(maps.Values(s.entries))
	slices.SortFunc(out, func(a, b *entry) int { return a.number - b.number })
	return out
}

// update refreshes the registry's copy of a session's facts from its status. It reports whether the program has
// just been seen to end.
func (s *Service) updateLocked(e *entry, in api.SessionInfo) (ended bool) {
	if in.Activity != nil {
		// A status read before a newer one must not undo it: the seq grows with every change of state.
		if in.Activity.Seq < e.seq {
			return false
		}
		e.seq = in.Activity.Seq
	}
	e.name = in.Name
	e.meta = maps.Clone(in.Meta)
	s.notePaused(e, in)
	if in.Process != nil {
		ended = e.running() && !(in.Process.State == api.StateRunning || in.Process.State == api.StatePending)
		if ended {
			s.sessionEndedLocked(e.id)
		}
		e.state = in.Process.State
		e.ended = in.Process.Ended
		if e.running() {
			e.persisted = false
		}
		if e.running() || !e.ended.IsZero() {
			e.endSeen = time.Time{}
		} else if e.endSeen.IsZero() {
			e.endSeen = s.clock.Now()
		}
	}
	return ended
}

// forget removes a session from the registry and tells the events streams.
func (s *Service) forget(e *entry, reason api.GoneReason) {
	s.mu.Lock()
	if s.entries[e.id] != e {
		s.mu.Unlock()
		return
	}
	delete(s.entries, e.id)
	delete(s.numbers, e.number)
	lock := s.lockSnapshot(e)
	s.paused.set(e.id, "", false)
	s.dropSessionLock(e.id)
	s.hub.goneLocked(e.id, reason, e.group, lock)
	if g := s.groups[e.group]; g != nil {
		s.gcGroupLocked(g)
	}
	s.mu.Unlock()
	s.unpersist(e.id)
	s.sessionForgotten(e.id)
}

// forgetNow is forget for a request that removes a session: when the session is a box, the session underneath is
// told it went before the request returns (forget tells it in the background), so a writer that requires no boxes
// may take the role at once.
func (s *Service) forgetNow(ctx context.Context, e *entry, reason api.GoneReason) {
	under := s.boxes.underOf(e.id)
	s.forget(e, reason)
	if under != "" {
		s.syncGate(ctx, under)
	}
}

// Discover returns the version, features, instance, and limits.
func (s *Service) Discover(ctx context.Context) (api.Discovery, error) { return s.sys.Discover(ctx) }

// Start starts a session; see wisp.Service.
func (s *Service) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	return s.sys.Start(ctx, spec)
}

// Session returns the handle of the session with the ID.
func (s *Service) Session(id api.ID) wisp.Session { return s.sys.Session(id) }

// Resolve turns a session reference into an ID.
func (s *Service) Resolve(ctx context.Context, ref string) (api.ID, error) {
	return s.sys.Resolve(ctx, ref)
}

// List returns the sessions the filter matches, by number.
func (s *Service) List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error) {
	return s.sys.List(ctx, f)
}

// Events opens an events stream.
func (s *Service) Events(ctx context.Context, f api.EventFilter) (wisp.EventStream, error) {
	return s.sys.Events(ctx, f)
}

// Groups lists the groups.
func (s *Service) Groups(ctx context.Context) ([]api.GroupInfo, error) { return s.sys.Groups(ctx) }

// Group returns one group.
func (s *Service) Group(ctx context.Context, name string) (api.GroupInfo, error) {
	return s.sys.Group(ctx, name)
}

// PutGroup declares a group.
func (s *Service) PutGroup(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, error) {
	return s.sys.PutGroup(ctx, name, spec)
}

// ReduceGroup lowers a group's policy (wisp.PolicyReducer).
func (s *Service) ReduceGroup(ctx context.Context, name string, p api.GroupPolicy) (api.GroupInfo, error) {
	return s.sys.ReduceGroup(ctx, name, p)
}

// DeleteGroup removes a group and its sessions.
func (s *Service) DeleteGroup(ctx context.Context, name string, o api.RemoveOptions) error {
	return s.sys.DeleteGroup(ctx, name, o)
}

// Topics opens a group's topics stream.
func (s *Service) Topics(ctx context.Context, group string, o api.TopicOptions) (wisp.TopicStream, error) {
	return s.sys.Topics(ctx, group, o)
}

// Daemon returns diagnostics of the manager.
func (s *Service) Daemon(ctx context.Context) (api.DaemonInfo, error) { return s.sys.Daemon(ctx) }

func (s *Service) features() []string {
	f := []string{api.FeatureBridge, api.FeatureEvents, api.FeatureGroups, api.FeatureRecording, api.FeatureTrace,
		api.FeatureOver}
	if !s.cfg.NoSelf {
		f = append(f, api.FeatureSelf)
	}
	if runtime.GOOS != "windows" {
		f = append(f, api.FeatureHidden)
	}
	if s.cfg.Persister != nil {
		f = append(f, api.FeaturePersist)
	}
	if s.acc.aware {
		f = append(f, api.FeatureLocks)
	}
	s.acc.mu.Lock()
	network := s.acc.login != nil
	s.acc.mu.Unlock()
	if network {
		f = append(f, api.FeatureNetwork) // a network side is attached (SetLoginIssuer)
	}
	return append(f, api.FeatureAssistant, api.FeatureExtensions, api.FeatureAcquireColors)
}

// optionalFrames lists the optional frame types sessions send to attach streams that ask for them.
func optionalFrames() []string { return []string{api.TypeCommand, api.TypeTyped, api.TypeGap} }

func (s *Service) daemonInfo() api.DaemonInfo {
	used, procs := s.memoryDetail()
	s.mu.Lock()
	defer s.mu.Unlock()
	d := api.DaemonInfo{
		PID: os.Getpid(), Started: s.started, Version: s.cfg.Version, Instance: s.instance, Epoch: s.epoch,
		Stopping: s.stopping,
	}
	for _, e := range s.entries {
		switch e.state {
		case api.StatePending:
			d.Sessions.Pending++
		case api.StateRunning:
			d.Sessions.Running++
		case api.StateEnded:
			d.Sessions.Ended++
		case api.StateLost:
			d.Sessions.Lost++
		}
	}
	d.Memory.Used, d.Memory.Budget, d.Memory.Processes = used, s.cfg.MemoryBudget, procs
	d.Streams = s.adm.counts()
	d.Streams.Events = s.events
	for _, g := range s.groups {
		d.Streams.Topics += g.topics.count()
	}
	return d
}

// StartCreated is Start, and reports false when IfExistsKeep returned a running session (wisp.Creator).
func (s *Service) StartCreated(ctx context.Context, spec api.Spec) (wisp.Session, bool, error) {
	return s.sys.StartCreated(ctx, spec)
}

// PutGroupCreated is PutGroup, and reports whether the group did not exist before (wisp.Creator).
func (s *Service) PutGroupCreated(ctx context.Context, name string, spec api.GroupSpec) (api.GroupInfo, bool, error) {
	return s.sys.PutGroupCreated(ctx, name, spec)
}

// memoryUsed is the memory of the manager and of sessions outside its process.
func (s *Service) memoryUsed() int64 {
	n := processMemory()
	if m, ok := s.backend.(memoryReporter); ok {
		n += m.Memory()
	}
	return n
}

// memoryDetail is memoryUsed with the share of each process: the manager's, then each holder's when the backend
// reports them one by one.
func (s *Service) memoryDetail() (int64, []api.ProcessMemory) {
	procs := []api.ProcessMemory{managerMemory()}
	used := procs[0].Resident
	if d, ok := s.backend.(memoryDetailer); ok {
		for _, m := range d.MemoryDetail() {
			procs = append(procs, m)
			used += m.Resident
		}
	} else if m, ok := s.backend.(memoryReporter); ok {
		used += m.Memory()
	}
	return used, procs
}

// UpgradeHolders moves every running holder to the binary at path, which the host chose (for example in a
// content-addressed install folder; empty: the binary new holders start from), when the backend supports it (the holder backend on Linux and macOS). See
// Holders.Upgrade.
func (s *Service) UpgradeHolders(ctx context.Context, path string) ([]UpgradeOutcome, error) {
	u, ok := s.backend.(Upgrader)
	if !ok {
		return nil, api.Errorf(api.CodeUnsupported, "the sessions of this server cannot upgrade")
	}
	out, err := u.Upgrade(ctx, path)
	// A lock change that reached a holder while it was frozen for the exec, or a handoff too large to carry the
	// lock, leaves the new image with an older lock: every session that tried to upgrade gets the current one again.
	var tried []*entry
	for _, o := range out {
		if e := s.lookup(o.ID); e != nil {
			tried = append(tried, e)
		}
	}
	s.rekeepLocks(ctx, tried)
	// A box change that reached a holder while it was frozen is told again.
	for _, e := range tried {
		s.syncGate(ctx, e.id)
	}
	return out, err
}
