# wisp architecture

Status: implemented (2026-12-08). wisp is built as this document describes; where the implementation settled a question
the first draft left open, the text says what was chosen. This document records the architecture and the reasons behind
each choice.

## 1. What wisp is

wisp runs programs in emulated terminals and lets people and programs view them, wait on them, type into them, record
them, and stream them.

wisp is a library first. It is a set of clean, separately importable Go packages that a host program embeds in its own
single binary to run terminals, read their state directly, and stream them over its own transports. The `wisp` command is a
thin wrapper over the same packages.

Hard requirements:

- Pure Go: no cgo and no libc dependency. Linux, macOS, and Windows (ConPTY), on x64 and ARM.
- No long-running process grows without bound; memory comes back after peaks; budgets per session and overall.
- Upgrading wisp, or the program embedding it, never ends sessions.
- Sessions survive a crash of the managing process, not only planned upgrades.
- A failure in one session's engine affects only that session.
- A broad feature set, leaning towards flexible general mechanisms over special cases.

## 2. Decisions in one page

- **Engine.** The terminal engine is Ghostty's libghostty-vt, built to WebAssembly without SIMD and translated to pure Go by
  wasm2go (`-unsafe`). It is the package `github.com/nmeilick/wisp/vt`, which imports only the standard library;
  `vt.Version` names the upstream release it translates. Engine memory lives off the Go heap.
- **One holder process per session.** The same binary, started again, owns the PTY, the program, and the engine. It
  survives the manager. Measured cost: 3.9 MiB per session at default settings.
- **A nearly stateless manager.** It discovers and adopts holders, merges events, authorizes, enforces budgets, and serves
  the only public API. A crash and a planned restart take the same adoption path.
- **Holders upgrade themselves.** On Linux and macOS a running holder replaces its own code in place when asked after a
  wisp update, guarded by a canary and a way back. On Windows, holders keep their code until their session is
  restarted.
- **One Go interface for every backend.** In-process terminals, holder-backed sessions, and remote servers all satisfy the
  same `wisp.Service` / `wisp.Session` interfaces. Authorization is a scoped view, `svc.As(principal)`.
- **Streams.** One stream per byte pipe, one frame vocabulary, terminal bytes as binary frames. Slow clients get coalesced
  state, never an unbounded queue.
- **Clean slate.** Nothing is written to disk unless persistence is turned on.

## 3. The terminal engine (`vt`)

### 3.1 How it is built

For each upstream release, `make vt-update V=X.Y.Z`:

1. downloads the upstream tag `vt-X.Y.Z`;
2. builds `ghostty-vt.wasm` with Zig twice: `-Dcpu=generic` (no SIMD, the input for wasm2go) and the default SIMD build
   (the conformance oracle);
3. rewrites the no-SIMD module so it imports its memory instead of defining it (`vt/tools/wasmimportmem`: removes the
   memory section and export, adds an `env.memory` import with the same limits, and prints the minimum page count);
4. runs a pinned wasm2go with `-unsafe` on the rewritten module, which makes wasm2go take the memory from the host
   (section 3.3), so the generated Go is never edited;
5. copies upstream's C headers into `vt/upstream/include/`;
6. checks that recursion in the engine is bounded (`vt/internal/callgraph`);
7. regenerates `zz_types.go` (enum values, struct offsets, cell bit layout) from the engine's own `ghostty_type_json`;
8. runs the conformance tests.

Zig and wasm2go are needed only for this command. Everyday builds need only Go.

### 3.2 Layout and change tracking

```
vt/                          package github.com/nmeilick/wisp/vt, standard library only
  terminal.go, render.go,    hand-written Go API, one file per upstream C header,
  formatter.go, snapshot.go, so a changed header points at exactly one Go file
  key.go, mouse.go, ...
  effects.go                 callbacks as optional Go interfaces
  version.go                 upstream version and commit
  zz_types.go                generated from ghostty_type_json
  internal/engine/           wasm2go output (never hand-edited) plus host.go (minimum pages, memory access, adds
                             callbacks to the function table)
  internal/offmem/           the off-heap memory provider (mmap on Linux and macOS, VirtualAlloc on Windows)
  internal/abi/              memory, allocation, and string helpers; instance rebuild
  internal/gentypes/         generates zz_types.go and zz_version.go
  internal/callgraph/        checks that recursion in the engine is bounded
  internal/update/           the update command behind make vt-update; scripts/update.sh and tools/ support it
  upstream/                  VERSION, the no-SIMD ghostty-vt.wasm and its sha256, include/ghostty/vt/*.h
  third_party/               licenses of the translated code
  conformance/               runs the SIMD build in wazero as an oracle against the translated engine, with
                             recorded inputs and fuzzing
```

Each upstream release is one commit. `git log -p -- vt/upstream/include` shows exactly how the C API changed. Behaviour changes need no porting; they arrive in the regenerated engine. Because the wisp-side code only follows
tagged releases, there is no per-upstream-commit tracking.

### 3.3 Memory

WebAssembly memory only grows. Two rules keep that bounded:

- **Off-heap memory.** wasm2go grows engine memory by copying it into a larger Go slice, which peaks at two to four times
  the real size and returns memory slowly through the garbage collector. Because the rewritten module imports its memory,
  wasm2go generates `New(env)` with a host-supplied `Memory`, and vt supplies one that lives outside the Go heap:
  - Linux and macOS reserve address space with `mmap(PROT_NONE, MAP_PRIVATE|MAP_ANON|MAP_NORESERVE)` and enable pages
    with `mprotect` as memory grows, so only memory in use counts against the commit limit, even under strict overcommit.
  - Windows reserves with `VirtualAlloc(MEM_RESERVE)` and commits on growth.
  - Closing an instance unmaps its memory at once, without the garbage collector.
  - The reservation size is the hard cap on that engine's memory. Growth beyond it returns -1, as WebAssembly specifies;
    the engine keeps working and reports allocation failure cleanly (verified with a 16 MiB cap and 64 MiB of input).
  - The default cap must fit under `RLIMIT_AS`, where set; a reservation that does not fit fails cleanly at creation.
  - Never close an engine while a call into it is running (for example from inside one of its callbacks): the running
    function still holds the old memory and would fault, which Go treats as fatal. The `abi` layer refuses or defers
    such a close.
  - Verified on Linux, macOS, and Windows: output byte-identical to the plain-heap build, throughput within noise, and
    a filled 65 MiB engine returning its memory immediately on close.
- **Compaction by rebuild.** A live engine cannot shrink. When its content has shrunk (scrollback cleared or its limit
  lowered), the holder rebuilds the engine from a snapshot: about 1.7 ms for a small terminal, about 174 ms with 64 MiB of
  scrollback. Rebuilding an unchanged terminal gains nothing, so compaction runs only after content shrinks.

Measured on a Ryzen AI MAX+ 395 (details in the engine research):

| Setup | Memory |
| --- | --- |
| Holder with engine, default 10 KB scrollback, off-heap | 3.9 MiB PSS per session; 782 MiB for 200 |
| Same, 10 MB scrollback filled | 15.6 MiB off-heap vs 35.2 MiB on the Go heap |
| One holder, 64 MiB scrollback filled | 74 MiB RSS off-heap vs 280 MiB on the Go heap |

### 3.4 Known engine properties

- Throughput is 131 to 531 MB/s depending on content, against 235 to 1466 MB/s for native Ghostty. A call into the engine
  costs about 3 ns; creating an engine instance about 70 µs.
- Engine traps are bounds-checked Go panics (also with `-unsafe`). The engine's own stack sits below all data in its
  memory, so a stack overflow inside the engine fails a bounds check instead of corrupting data.
- A Go stack overflow is fatal and cannot be recovered. wasm2go turns engine calls into Go calls, so recursion in the
  engine is recursion on the Go stack. Instead of a call-depth counter in the translated code, `make vt-update` runs
  `vt/internal/callgraph`, which proves for each engine version that every call cycle passes through a function that
  takes a frame on the engine's own 128 KiB stack. Overflowing that stack is a recoverable trap, so recursion is bounded
  (under about 10 MB of Go stack for 1.0.2), and the update fails if a future version breaks the rule
  ([vt/README.md](../vt/README.md), "Call depth").
- Ghostty's snapshot format "is versioned separately from the library and isn't covered by the ABI promise", so a newer
  engine may not decode an older snapshot (section 5.4).
- The default C API scrollback limit is 10,000 bytes, applied in whole pages. The 32-bit engine keeps fewer history rows
  for the same byte limit than native Ghostty; wisp sets scrollback in lines where exact depth matters.

## 4. Process model

### 4.1 Pieces

- **Holder** (one per session). The host's own binary, started again; the host calls one wisp entry point early in its
  `main`. It owns:
  - the PTY master (ConPTY and a job object on Windows) and the program, which is its child;
  - the engine, conditions and waits, shell marks and command records, alerts, recordings in progress;
  - a fixed-size ring of raw output, labelled by raw byte offset, and the output the manager has not yet acknowledged;
  - the session record: ids, name, group label, meta, per-session counters, and lock data (token hashes and roles), plus a
    bounded copy of daemon-wide records with a generation number.

  Inside the holder are two layers with a narrow interface between them. The PTY layer is small and frozen, and runs the
  hidden-input guard ("write only while echo is off" or "only while the foreground process group is G") right before each
  write, because a check anywhere else would race. The engine layer can be discarded: after an engine panic the holder
  rebuilds it from the raw output ring without touching the program. Keeping the layers apart also keeps a later split into
  two processes a refactor rather than a redesign.

- **Manager.** Discovers holders through rendezvous sockets, adopts them, merges their events into one stream, authorizes
  every request, enforces the overall memory budget, and serves the public API. It holds no state that matters: everything
  it needs comes back from the holders.

- **Host.** Embeds the manager (and optionally other packages) as a library. For fast direct reads of a watched session it
  can run a replica engine fed from the ordinary attach stream (section 6.4).

### 4.2 Why this layout

| Layout | Verdict |
| --- | --- |
| Engines in the manager only | Fails crash survival: a manager crash loses every session. |
| Tiny PTY holders, engines in the manager | Same memory per session, but a manager crash loses scrollback older than the raw tail, one fatal error loses every engine, and the manager becomes the process that grows. |
| PTY anchor plus a separate engine worker per session | About 40 to 60 percent more memory per session (roughly +300 to +460 MiB at 200 sessions) and two frozen protocols. Kept as an option for Windows or extra isolation. |
| Each session process serving the public API itself | Clients would face every API version a session started with; authorization and security fixes would be frozen into old processes. |
| **One engine holder per session, stateless manager** | **Chosen.** Crash survival, per-session memory that the OS reclaims on exit, failure isolation, one public API. |

## 5. Crashes, adoption, and upgrades

### 5.1 Adoption

A crash and a planned restart take the same path, so everyday restarts keep the crash path tested.

1. The new manager takes a realm lock that the kernel releases when its holder dies (`flock` on Unix, `LockFileEx` on
   Windows).
2. It lists the rendezvous endpoints: sockets in a 0700 per-user directory whose owner it checks (no abstract sockets), or
   on Windows named pipes with a private DACL, `FILE_FLAG_FIRST_PIPE_INSTANCE`, and `PIPE_REJECT_REMOTE_CLIENTS`.
3. Both sides check the peer's user before any frame (`SO_PEERCRED`, `LOCAL_PEERCRED`, or the pipe client's token SID).
4. The manager connects with an epoch one higher than any it has seen; holders reject frames from older epochs.
5. The highest generation of daemon-wide records wins; counters take the maximum.

A graceful detach is an explicit frame, never inferred from a closed connection, because WebSockets and Windows named pipes
have no half-close. Holders keep running after an unexpected disconnect (keep-on-crash is on by default) and wait for a new
manager: without limit while the program runs, and for an orphan time limit (`holder.DefaultOrphan`, 10 minutes) once it
has ended.

Rules from the chaos test (section 10):

- The realm lock carries the safety; epochs only fence out stale managers. The open file that holds the lock must stay
  referenced for the manager's whole life, because Go's finalizer closes an unreferenced `*os.File` and silently releases
  a `flock`. A test guards this.
- A holder that accepts a newer manager sends the old one an explicit `fenced` frame, so the old manager learns it lost
  the realm and exits.
- A holder binds its socket under a temporary name, listens, then renames it into place, so a manager never sees a
  socket that refuses connections. Only the lock holder deletes stale sockets.
- Output between holder and manager is delivered at least once: the manager acknowledges after it has passed output on,
  so a kill in between makes the holder resend. Clients resume by output offset, which removes duplicates end to end.
- Holders never block the program. When the raw output ring overflows, the holder reports an explicit gap with its byte
  range; output is never lost silently.
- A holder whose program has ended keeps the exit status until a manager acknowledges it or the orphan limit passes, and
  reports it again on every new connection.

What survives a manager crash: the program, the PTY, the full screen and scrollback, unacknowledged output, per-session
counters, and lock data. What is lost: client connections (they reconnect and resume), requests in flight, and groups that
had no running member.

### 5.2 Planned upgrades in an embedded binary

The library never starts its own successor. The host restarts on its own schedule; the new process adopts like after a
crash, after a clean detach frame if the old one had the chance. The standalone server uses the same path: `wisp daemon
upgrade` stops the server without stopping its sessions and starts a new one from the installed binary, which adopts them.
It does not re-exec in place, so the server's process ID and network listeners change.

### 5.3 Holder self-upgrade (Linux and macOS)

After an update, each running holder can replace its own code in place. This happens only on request: `wisp sessions
upgrade` on the command line, `POST /v1/daemon/upgrade` on the wire, or `Service.UpgradeHolders` in a host, which also
names the binary. Holders upgrade one after another, and the first that fails or falls back stops the run, so a bad binary
reaches at most one session. Each upgrade runs these steps:

1. A canary holder started from the new binary decodes copies of every session's state before any live holder switches.
2. The holder hands a snapshot and its raw output ring to the manager (into a memfd, or an unlinked file on macOS,
   when the manager keeps none), keeps its descriptors open, and calls `execve` on the new binary. The process id, the PTY, and the program as its child stay the same.
3. The new code restores the engine through the fallback chain in section 5.4.
4. The holder keeps a descriptor to the old executable (an `O_PATH` descriptor on Linux; a copy of the binary on macOS,
   which has neither `O_PATH` nor `fexecve`); if restoring fails, it execs back to the old binary.

Verified on Linux, macOS, and under a systemd user scope: process id, PTY, child, listener, and open control connection
survive every exec; 21 upgrades during an output flood lost no output; the screen was byte-identical; deliberately broken
versions fell back automatically. An upgrade takes about 10 ms on Linux and 29 ms on the macOS VM. Rules for the real
code:

- Clear close-on-exec under `syscall.ForkLock` (Go's `syscall.Exec` does not take it), and set it again right after the
  new image starts; remove the handoff variable from the environment.
- Keep every inherited `*os.File` referenced; Go's finalizer would close it.
- Read the PTY through a `poll` loop with a wake pipe, so no read is in flight at exec; stop polling on `POLLHUP`.
- Restore the raw ring with its total byte count and wrap position.
- Install engine callbacks again after a restore; they are not part of the snapshot.
- macOS: set the window size on the PTY slave (the master refuses `TIOCSWINSZ`); get the slave name with a raw
  `TIOCPTYGNAME` call; keep state in an unlinked file (no memfd); clean up fallback copies after the next successful
  upgrade. The first exec of a new binary costs 300 to 600 ms there, likely the system's scan of unsigned files.
- A new binary that crashes during Go runtime start-up, before wisp's code runs, still kills its session; the canary in
  step 1 exists for that.
- A running file recording travels like the PTY: its open file crosses the exec, the recorder's state (segment, byte
  counts, rotation and limit deadlines) goes with the session's state, and the new image writes on in the same file,
  with event times still counted from the start of the file.
- The holder ignores SIGTERM, SIGHUP, and SIGINT across `execve`, and the new image asks for them in its first package
  inits. Go's runtime installs its own SIGTERM handler before any package init runs, so a SIGTERM in the remaining
  window of under a millisecond still ends the holder; blocking the signal does not help, since the runtime unblocks it.
  A SIGTERM during the rest of an upgrade stops the program once the upgrade ends, in either image, except one in the
  last moment before an `execve`, which os/signal may not have delivered yet: the session then lives on.
- When the manager keeps the state (the default, so no session state reaches a disk), a manager that dies during the
  upgrade takes the screen and scrollback with it: the session comes back blank, its lost output reported as a gap.

On Windows, holders keep their code and engine until their session is restarted, which still meets "upgrades never end
sessions". The Windows experiment showed that a ConPTY can move to another process, but only through undocumented
internals: the pseudo-console handle points at a private structure, and a successor works only if it receives copies of
the console's signal pipe and the job handle and rebuilds that structure on the process heap. Because a Windows update
could change that structure, this stays a possible later option behind a Windows build check, not the default.

### 5.4 Restoring an engine across versions

In order, until one works:

1. Ghostty snapshot, if the new engine's decoder accepts the version.
2. Re-encode through the old engine's formatter (VT output with all extras), which is possible while the old code still
   runs.
3. Replay the raw output ring, then nudge with a resize so full-screen programs redraw.

A wisp-owned cell grid compares the screen before and after; a difference is reported, never a reason to refuse.

### 5.5 Service managers

- systemd kills a unit's whole cgroup on stop. Moving holders into transient scopes through D-Bus `StartTransientUnit`,
  which would also allow a per-session `MemoryMax`, is not implemented yet (section 11). Until it is, a systemd unit that
  runs a manager needs `KillMode=process`, so stopping or restarting the unit leaves its holders running.
- Holders start in a new session (`setsid`) on Linux and macOS, so signals to the starting process's group or terminal
  do not reach them; under launchd the job also sets `AbandonProcessGroup`.
- Windows: holders start with `CREATE_BREAKAWAY_FROM_JOB` (refused if the host's job forbids breakaway, which wisp reports),
  and each program's job uses `KILL_ON_JOB_CLOSE`, so the program tree ends with its holder. Verified: processes started
  over SSH run in sshd's job, which allows breakaway; a holder started without it died with the SSH session, a holder
  started with it survived and was adopted by a manager from a new session. The holder also joins a
  `KILL_ON_JOB_CLOSE` job of its own (allowing breakaway) before it creates its pseudo console, so the console host
  (`conhost.exe`), which a killed holder would otherwise leave running, ends with it too.

## 6. Packages and the Go API

### 6.1 Rules for every package

- No globals, no `init()` side effects, no `os.Exit`, no flag parsing, no signal handling outside `cmd/wisp`. Three
  exceptions: `service` registers the manager and holder roles with `internal/entry` from an `init()`, because the root
  package's `wisp.Main` cannot import `service`; `holder/internal/execsig` catches termination signals from an `init()` in
  a holder image that a self-upgrade started, so none is lost before the holder takes over; and `drawn` keeps the reader of a terminal it cannot interrupt (one without read deadlines) between calls, so
  a later view on the same terminal takes it over instead of losing keys to a second read.
- Everything injected: `*slog.Logger`, directories, clock, limits, and settings as plain Go structs.
- Lifecycle through `context.Context`; servers have `Run(ctx)` or `Serve(ctx, listener)`.
- The host provides the network: wisp offers listeners and `http.Handler`s to mount behind the host's own authentication.
- Optional parts (web UI, Lua, fonts and PNG, replica) cost nothing unless imported.
- Few dependencies, all pure Go.

### 6.2 Packages

| Package | Role | Depends on |
| --- | --- | --- |
| `vt` | engine | standard library |
| `api` | shared request, response, frame, error, role, and section types | standard library |
| `wisp` (root) | interfaces `Service`, `Session`, `Attachment`, `EventStream` | `api` |
| `term` | one engine per session: screen formatting, conditions, marks, immutable frames | `vt`, `api` |
| `pty` | PTY and ConPTY, process spawning and trees | none |
| `session` | in-process `wisp.Session` (no crash survival) | `term`, `pty`, `record`, `stream`, `vtfilter`, `wisp` |
| `holder` | holder entry point, internal protocol, spawning, discovery, adoption | `session`, `pty`, `stream`, `access`, `wisp` |
| `service` | the manager: registry, groups, events, authorization, budgets; `UserTarget` finds the user's own wisp service | `holder`, `session`, `term`, `stream`, `httpapi`, `persist`, `record`, `client`, `wisp`; `remote` through `internal/endpoint` |
| `httpapi` | public REST and WebSocket `http.Handler` over any `wisp.Service` | `stream`, `wisp` |
| `client` | remote `wisp.Service` over unix sockets, named pipes, and HTTPS | `wisp` |
| `stream` | frames to and from byte pipes; `stream/ws` adapts WebSockets | `wisp` |
| `vtfilter` | filters terminal output: queries, clipboard writes, and other control strings | none |
| `replica` | host-side mirror engine for fast reads (optional) | `term`, `wisp` |
| `access` | token store and the standalone server's authorizer (section 8) | `api`, `wisp` |
| `netserve`, `servenet` | the API and web UI on TCP with TLS and authentication; a standalone manager on those listeners | `httpapi`, `access`; `servenet` also `service`, `webui` |
| `persist` | optional persistence of ended sessions | `api`, `term`, `vt` |
| `record`, `render`, `compose`, `ext/lua`, `drawn`, `webui` | optional features: recordings, PNG and fonts, the layer compositor, Lua extensions, drawn views, the browser dashboard | as needed |
| `wisptest` | an in-memory `wisp.Service` for host unit tests | `wisp`, `access`, `record`, `vtfilter` |
| `remote` | named remote servers for the CLI and `service.UserTarget` | `client` |
| `cli`, `cmd/wisp` | the command-line interface as a package, and its `main` | everything |

### 6.3 Core interfaces (sketch)

The sketch shows the shape; the real interfaces in the root package (`service.go`, `session.go`, `attach.go`) also cover
discovery, groups, topics, diagnostics, patch, respawn, remove, alerts, commands, recordings, feeds, and leases, and
`optional.go` lists the optional interfaces a service may implement (shutdown, holder upgrades, the self endpoint, tokens,
locks, browser logins).

```go
type Service interface {
	Start(ctx context.Context, spec api.Spec) (Session, error)
	Session(id api.ID) Session
	Resolve(ctx context.Context, ref string) (api.ID, error)
	List(ctx context.Context, f api.Filter) ([]api.SessionInfo, error)
	Events(ctx context.Context, f api.EventFilter) (EventStream, error)
}

type Session interface {
	ID() api.ID
	Status(ctx context.Context) (api.SessionInfo, error)
	Screen(ctx context.Context, v api.ViewSpec) (api.Screen, error)
	Wait(ctx context.Context, u api.Until) (api.WaitResult, error)
	Input(ctx context.Context, b api.Batch) (api.InputResult, error)
	Resize(ctx context.Context, cols, rows int) error
	Stop(ctx context.Context, o api.StopOptions) error
	Attach(ctx context.Context, o api.AttachOptions) (Attachment, error)
}
```

The in-process `session`, the holder-backed session inside `service`, and `client` all satisfy these, so host code and the
CLI work the same locally and remotely. A timeout is a wait result; the context only cancels. A session's lifetime is never
tied to the context that started it.

### 6.4 Direct access

- In-process sessions answer screen reads and waits inside the host's process without a round trip, through the same
  `wisp.Session` methods. The zero-copy fast path to the engine that the first draft planned (`session.Direct`) was not
  built; a host that needs cell-level reads uses a replica.
- For holder-backed sessions, `replica.Follow(ctx, session, opts)` runs a second engine in the host, seeded from the attach
  stream's reset frame and redraw bytes (never from engine snapshots, whose format may differ between versions), and fed by
  live output. It attaches as a preview, so it never keeps an idle session alive, discards the replies its engine produces,
  and after a dropped stream resumes at the raw output offset of the last output frame it applied. Waits, guards, and
  conditions stay authoritative in the holder.
- A frame that sends only changed rows (from the render state's dirty flags) is deferred until a host draws cells natively
  from out-of-process sessions.

### 6.5 Authorization

`svc.As(principal)` returns a scoped `wisp.Service`; the unscoped service exists only as an explicit `As(wisp.System())` for
trusted code. Every operation underneath calls `Authorizer.Authorize(ctx, principal, action, target)` with a closed set of
actions. Starting a program the session was not set up to run, changing what a group runs or shows, and writing a file at
a client-chosen path are separate actions (`spawn`, `record.file`, ...) that no role grants. The standalone authorizer
implements tokens and roles (section 8); an embedding host supplies its own.

## 7. Wire API and streams

### 7.1 Who talks to whom

- Clients talk only to the manager. Its public API is REST (JSON over HTTP/1.1) plus WebSockets for streams, on a local
  socket or named pipe, and optionally on TCP with TLS.
- Holders speak a private protocol with the manager only: a hello with versions, features, and distinct "busy" and "wrong
  protocol" answers; add-only frames that each side may ignore when unknown; access fields the receiver must understand; a
  call set that mirrors the `wisp.Session` methods (status, screen, wait, input, resize, stop, respawn, patch, alerts,
  commands, recordings, clients) plus a few of its own (upgrade, memory, compact, keep_lock, revoke). Attach and feed
  frames reuse the public frame vocabulary, so the manager passes terminal bytes through without decoding them. The goal is that a manager at version
  N+5 always talks to a holder at version N.
- The private protocol (package `holder/proto`) uses the public framing: JSON text frames tagged by `type` and binary
  frames with a kind byte, over `stream`'s pipe framing on the rendezvous socket or pipe. The hello negotiates a protocol
  version; new frame types go only to a peer whose hello lists the feature that introduced them. The public frames have a
  golden corpus (`api/testdata/frames.golden`); the private frames are guarded by fuzz tests of the decoder, and a golden
  corpus for them is still to come (section 11).
- Streams are relayed, not re-encoded. When a wire client opens an attach, feed, or lease stream on a holder-backed
  session, the manager opens the stream on the holder and hands the client's connection straight to it, so frames reach the
  client as the holder encoded them. The manager still applies its own rules to relayed streams: the slow-client limit,
  ending them at shutdown, and ending them with `revoked` when a token goes away. Go callers inside the manager's process
  get a decoding client over the same holder connection instead. Streams on boxes (`api.Spec.Over`) are relayed too; the
  relay shows the manager each writer change, so it can mark the box held.

### 7.2 Resources

v5's resources with one way per thing: `GET /v1` (discovery), `/v1/daemon`, `/v1/sessions` and `/v1/sessions/{ref}` (GET,
PATCH as JSON merge patch, DELETE), actions `input`, `wait`, `resize`, `stop`, `respawn`, `ack`, reads `screen` and
`commands`, `alerts/{name}`, `recording` (PUT is the only way to start one), `clients`, groups, and the streams `attach`,
`feed`, `lease`, `recording/live`, and `/v1/events`.

`input` answers once with its `input_seq`; a client that wants to wait calls `wait` with `after_input`. No request answers
twice. Session references resolve ids (`_s` plus base32), short numbers, and names through one resolver; ids are strings
everywhere. Errors are `{"error":{"class","code","message","field"?,"guard"?,"need"?}}`, one HTTP status per class.

### 7.3 The session object

Grouped into sections, so change events can name what changed. Fields are facts that change only when something happens;
idle time is derived by clients from timestamps.

| Section | Contents |
| --- | --- |
| top level | id, number, name, group, member, locked, meta, created |
| process | state, transport, pid, argv, start directory, start and end times, exit, foreground process, tty flags |
| terminal | size, title, working directory, alternate screen, hidden input, modes, history |
| activity | seq, input seq, resize seq, last output, last change, last input, output offset (total output bytes, also the attach resume point) |
| attention | flag, bells, notifications, alert hits |
| recording | active recording, segments |
| shell | state, prompt seq, command count, last exit, last line |
| policy | read-only, self endpoint, idle and lifetime limits |
| clients | writer, viewers, leases, feeds |

### 7.4 Streams

- One stream per byte pipe; no wisp-owned multiplexer. Over HTTP, the URL is the opening request; over a host's raw pipe
  (SSH channel, gateway, unix socket), the first frame is `open{...}`. The server answers `ready{session}` or
  `end{reason,error}`.
- Text frames are JSON tagged by `type`; binary frames start with a kind byte (output, input, redraw, and timestamped
  variants). No base64.
- Attach: output, `reset` with redraw bytes, `resize`, `writer`, `mode`, `mark`, `command`, `exit`, `respawn`, `error`,
  `pong`, `end`; from the client: input, `resize`, `acquire`, `release`, `mark`, `redraw`, `ping`, `close`. Every output
  frame carries the raw output offset where its bytes end (kind bit `0x40`), and a client resumes exactly after the last
  frame it applied, even when the stream filtered queries or clipboard writes out of it.
- Events: `upsert{cursor,id,sections}`, `gone`, `happened{kind}`, `synced`, `resync`. The events cursor is opaque (manager
  epoch plus seq); after a manager crash the client gets `resync` and a fresh snapshot. Per-session seqs and output offsets
  live in the holder, so waits and attach resumes keep working across a manager crash.
- Leases end on an explicit release or on missed application-level heartbeats, never on a closed connection alone.
- Closing: the client sends `close` and reads until `end`.

### 7.5 Backpressure

- State is coalesced, not queued: changed sections are sent at most ten times a second.
- Discrete events go into a bounded ring; a client that falls behind gets `resync` with a count of what it missed.
- Attach keeps about 1 MiB per client; on overflow the queued output is dropped and the client gets `reset`.
- Bridge input is pushed back by not reading; a PTY write that stalls for 5 s returns `stalled`.
- Live recordings end on overflow by default; an opt-in mode inserts a `reset` instead of leaving a silent gap.
- Concurrency is counted per request and per principal; a stream costs one slot.

### 7.6 Versioning

`/v1` is the major version. Responses and frames only gain fields; requests are strict (`encoding/json/v2` with
`RejectUnknownMembers`), and every new request field is listed in `features`. New frame types go only to clients that ask
for them. The Go types are the source of truth; JSON Schema, OpenAPI, and TypeScript types are generated from them when the
web UI needs them.

## 8. Security

- Sessions are open or locked. Tokens grant the roles watch, suggest, operate, and own on locked sessions, and a daemon
  token grants everything.
  They came in a later phase than the first sessions; the authorization hook was in place from the start.
- Both the manager and the holder enforce locks: the holder checks tokens against the hashes in its session record, so
  connecting straight to a holder socket gives nothing without a token. Package `access` holds the token store (SHA-256
  hashes only, in memory and in a 0600 file in the realm's state directory, so locks survive a manager restart) and
  the standalone authorizer; holders receive their session's lock through `service.LockKeeper` and hand it back on
  adoption (`service.Adopted.Lock`). Every lock carries a revision that grows with each change, so on adoption the
  newest copy wins (the file's, or the newest of a group's members), and a copy that cannot be read keeps its
  session locked without tokens instead of opening it.
- Package `servenet` serves a manager on `netserve` listeners with these tokens (`wisp daemon run --listen`), and opens
  the loopback listener of `wisp web` on the first login code the local socket hands out (`POST /v1/daemon/login`).
- Sandboxed programs get the realm's token-only endpoint (`token.sock`, or a named pipe on Windows), where a peer's
  identity counts for nothing; network listeners and browser logins are token listeners too.
- Locks protect against everything that reaches wisp only through its API: sandboxed agents, remote clients, browser
  pages. A process of the same user outside a sandbox has the same operating-system rights as wisp: it can debug the
  program inside a session, read token files, replace the binary, or kill processes. No design of wisp's can stop that; only
  a sandbox or a different user can. The docs say so plainly, and sandboxes never get the runtime directory.
- Network access is optional and off by default (package `netserve`). TLS 1.3 with the post-quantum `X25519MLKEM768` key
  exchange preferred is on unless the address is loopback, with a configured certificate or a generated self-signed one
  whose pin clients check. Every network listener is a token listener; basic auth against a password file is an option.
  For browsers, `httpapi` checks the Host header against the allowed names (against DNS rebinding) and the Origin header
  against the request's own origin and an allow list, instead of `net/http.CrossOriginProtection`.
- The browser login of `wisp web` sets no cookie. A single-use code from a 0600 file is exchanged for a login credential
  that the page keeps in the tab's session storage and sends like a token, so another user's server on another port of
  the same host never receives it ([api.md](api.md) section 3.1).
- Always on: `PR_SET_DUMPABLE 0` and `RLIMIT_CORE 0` for wisp's processes, PTY slaves mode 0600, `CLOEXEC` everywhere, no
  tokens in argv or URLs.

## 9. Feature scope

How the design sorted the features it set out to cover.

| Verdict | Features |
| --- | --- |
| Keep | run, list, status, stop, remove, resize; screen views; wait with one condition language; input batches with guards; attach with roles and resync; recordings with marks; bridge sessions; OSC 133 command records and sampling, and guessed records without marks; the assistant pause, assistant input that yields to people, and suggestions on sessions; idle and lifetime limits; completion, help for assistants, version |
| Merge | rename, update, meta, attention into one PATCH; respawn and `like` into respawn with optional argv; HTML, styles, and grid snapshots into one structured cell grid; alerts into named persistent conditions; the live recording stream into a timestamped attach stream; leases into an end-on-close option of any stream; groups into a label plus generic topics on the manager |
| Later phase (deferred in the first draft, now implemented) | tokens and locked sessions; network access and TLS; the web UI; Lua extensions, the drawn attach, bars and menus, the launcher; boxes (`--over`); PNG, play, sweep; the start file (as a declarative open file plus extensions); trace recordings and rotation; persistence of ended sessions (final screens kept as redraw bytes rather than engine snapshots, so files stay readable across engine versions) |
| Drop | requests that answer twice (`until` on run and input; the CLI keeps it as a convenience); client UI state in the daemon (`last_detached`); the global seq; `proxy`; the `ephemeral` flag |

## 10. Phases

All phases are done, and so is the hardening: fuzzing of every decoder, race runs, and long soak runs (`test/soak`).

0. **Spikes (done 2026-12-08).**
   - Off-heap memory: works on Linux, macOS, and Windows through an imported memory, with no patch to wasm2go output
     or Ghostty (section 3.3).
   - Windows holder: survives a manager kill and is adopted without losing output; a ConPTY can move only through
     undocumented internals (section 5.3).
   - Unix self-upgrade: works on Linux and macOS, about 10 ms on Linux, with automatic fallback (section 5.3).
   - Chaos test: 100 manager kills across 60 sessions in 10 minutes; no program died, no output was lost silently
     or duplicated, and two managers never controlled the same holder. It found the lock-release bug and four protocol
     rules (section 5.1). Long soak runs with the engine inside holders later showed that memory stays flat.
1. **First useful wisp** (Linux and macOS, done): `vt`, `term`, `pty`, `session`, `holder`, `service`, the private holder
   protocol, the public API on the local socket; CLI `run`, `list`, `view`, `wait`, `do`, `key`, `attach`, `stop`,
   `remove`, `resize`, `record`; command records and sampling. Acceptance tests for waits, input, marks, sampling, and
   names.
2. Windows ConPTY holders, the manager's event stream, bridge sessions (done).
3. Locked sessions and tokens; holder self-upgrade (done; it runs on request rather than on by default, section 5.3).
4. Network access with TLS; the web UI; the replica package (done).
5. Extensions (Lua), the drawn attach, boxes, PNG and play, the assistant hooks, persistence, sweep, and the start file
   (all done).

## 11. Open questions

- Answered: the private holder protocol uses the public JSON-plus-binary frames, not TLV (section 7.1).
- Answered: the raw output ring holds 1 MiB by default (`holder.DefaultRingBytes`, at most 1 GiB), and the holder of an
  ended session waits 10 minutes for a manager (`holder.DefaultOrphan`); both are settings.
- Answered: the pure-Go Lua is golua, which enforces per-callback time and memory budgets, with a watchdog for callbacks
  stuck where the budget cannot reach.
- A golden corpus of private holder frames from every release, so compatibility across versions is checked rather than
  only designed (section 7.1).
- Transient systemd scopes for holders through D-Bus (section 5.5).
- Kitty graphics, which upstream turns off for the WebAssembly target ([vt/README.md](../vt/README.md)).
- A frame that sends only changed rows, for hosts that draw cells natively (section 6.4).
- Whether to propose upstream build options that make the memory rewrite unnecessary: a Ghostty build option for an
  imported memory, or a wasm2go flag that treats a defined memory as host-supplied. Neither is required.
