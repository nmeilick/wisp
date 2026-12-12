# Embedding wisp in a host program

Status: describes the implemented Go API (2026-12-08). The items E1 to E16 keep the numbers of the commitments they grew
from; each now says what a host does and which call does it. Where this guide and the code disagree, the code wins and
this guide is fixed.

This guide is for developers who build wisp into their own program, the host, so that one binary runs terminals, reads
their screens, types into them, records them, and serves them to people and tools. It assumes you know Go but have not
read wisp's code. [architecture.md](architecture.md) explains why wisp is built this way, and [api.md](api.md) describes
the wire API that package `httpapi` serves.

## A first program

The smallest useful host starts a manager inside its own process, starts a shell in a session, waits for the prompt,
types a command, waits for its answer, reads the screen, and stops the session:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

func main() {
	if wisp.Main() { // must come first; see E1
		return
	}
	ctx := context.Background()

	mgr, err := service.New(service.Config{})
	if err != nil {
		log.Fatal(err)
	}
	go mgr.Run(ctx)
	defer mgr.Close()

	s, err := mgr.Start(ctx, api.Spec{Name: "calc", Program: api.Program{Argv: []string{"sh"}}})
	// ...
	res, err := s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "$ "}}, Timeout: api.Duration(10 * time.Second)})
	if err != nil || res.Outcome != api.OutcomeMet {
		log.Fatalf("no prompt: %v %v", res.Outcome, err)
	}
	in, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "echo $((6*7))"}, {Keys: []string{"enter"}}}})
	// ...
	_, err = s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "42", AfterInput: api.InputRef{Seq: in.InputSeq}}}})
	// ...
	scr, err := s.Screen(ctx, api.ViewSpec{Tail: 5})
	// ...
	fmt.Println(scr.Text)
	err = s.Stop(ctx, api.StopOptions{})
	// ...
}
```

A few rules hold for every call. A context only cancels a call; it never limits how long a session lives. A wait whose
timeout passes returns a result with outcome `timeout`, not an error. `Input` answers once the bytes are written, so the
next `Wait` passes the returned `InputSeq` as `AfterInput` to see only what the input caused. Failures are `*api.Error`
values (E13).

Every backend implements the same interfaces from the root package: `wisp.Service` (start, list, resolve, events,
groups), `wisp.Session` (status, screen, wait, input, resize, stop, attach, recording), and the stream types
`wisp.Attachment`, `wisp.Feed`, `wisp.Lease`, and `wisp.EventStream`. Code written against them works the same on an
in-process manager, on a manager in another process reached through `service.Ensure`, on a remote server reached
through `client.Dial`, and on the `wisptest` fake.

## Where sessions run

A host picks one of three places, by how much it needs sessions to outlive its own process.

- **In-process manager without a realm** (`service.New(service.Config{})`, as above). Sessions run inside the host's
  process through package `session`. The manager takes no lock, writes no files, and cannot serve other processes.
  Sessions end when the host process ends. This suits tests, bridges, and hosts that run as one long-lived process and
  do not need sessions to survive it.
- **Manager with holder processes** (`Backend: service.NewHolders(...)` and a realm, see E1). Each session runs in a
  holder process of its own, which is the host's binary started again (about 4 MiB per session). Holders survive a crash
  or restart of the manager, and the next manager adopts them; a holder that dies takes only its own session, which
  ends as `lost` with its last screen kept. Choose this when sessions must survive the host: upgrades, crashes, or a
  host that is itself a short-lived command.
- **A single session without a manager** (`session.New(ctx, session.Config{Spec: ...})`). This returns a
  `*session.Session` that implements `wisp.Session` directly, with no registry, names, groups, events stream, or
  authorization. Locked sessions and boxes need a manager and fail here with `unsupported`.

The in-process backend can also run under a realm (`Config.Realm` set, `Backend` left nil), so other processes of the
same user can connect, while sessions still end with the manager's process.

## Scoped access

A host that lets several people or tools use sessions gives each of them a scoped view instead of the manager itself.
`mgr.As(principal)` returns a `wisp.Service` on which every call is first checked by the manager's Authorizer; sessions
the principal may not see behave as if they did not exist. Trusted code inside the host uses `mgr.As(wisp.System())`,
which is allowed everything. The system principal is never a default, so every unrestricted call is visible where it is
made. The `*service.Service` value itself also acts as the system principal.

A principal has a kind, an ID, and the tokens it presented. The host uses `api.PrincipalHost` for identities it defines
(its own users, its own agents) and puts its user name into `ID`. The other kinds come from wisp's own listeners:
`local` for a same-user peer on the realm's socket, `remote` for a token-only or network listener, and `self` for a
program using its self credential (E10).

`Config.Authorizer` takes a `wisp.Authorizer`; `wisp.AuthorizerFunc` adapts a function. Without one, the manager uses the
tokens and roles of package `access` (locked sessions, the standalone server's rules), and `service.SameUser()` trusts
exactly the system, local, and host principals. A host authorizer returns nil to allow, `unauthorized` when the principal
has no credential for the target (this must not reveal whether the target exists), and `forbidden` with `Need` set when
a valid credential's role is too low. It must be safe for concurrent use and fast, since it runs for every request and
for every session a list or events stream would show. One request can ask it more than once: a refused start of a
group's listed member asks about `control` and then `spawn`, so an audit log in the authorizer may record both.

The set of actions is closed (`api.Actions()`). `Action.Role` reports the lowest token role that grants each one; a host
can map its own permissions onto these roles or decide each action itself:

| Who may get it | Actions |
| --- | --- |
| Everyone | `discover` |
| Role watch | `status`, `read` (screens, waits, commands, viewer attach, live recording) |
| Role suggest | `topic`, `meta` (one key, in `Target.Key`), `suggest` |
| Role operate | `input`, `input.person`, `resize`, `stop`, `respawn`, `alert`, `record`, `ack`, `control` |
| Role own | `rename`, `remove`, `detach`, `tokens`, `record.stop` |
| Only principals with authority over the server | `spawn`, `record.file` (path in `Target.Path`), `group.define`, `break_lock`, `daemon.read`, `daemon.admin` |
| Only a self principal | `self` |

`spawn` covers starting a program a session or group was not set up to run, `record.file` writing a recording to a path
the client chose outside the recording directory (`session.RecordConfig.Dir`, where `AllowOutsideDir` permits such
paths; see E5), and `group.define` changing what a group runs or shows. Refuse these to everyone the host would not let
run arbitrary programs as its own user.

`input.person` decides whose input counts as a person's. Grant it to the principals that stand for people, and refuse it
to the host's own assistants (automated agents). A principal that may `input` but lacks `input.person` types as an
assistant: its batches first wait for people as the session's `Policy.Assistant` says, it cannot attach as writer or
take the writer role, and it cannot pause or resume a session's assistants. While a person has paused a session's
assistants, such principals get `paused` for everything below operate on that session and its group, and their open
streams end.

```go
func authorize(ctx context.Context, p api.Principal, a api.Action, t api.Target) error {
	switch {
	case a == api.ActionDiscover:
		return nil
	case p.Kind == api.PrincipalSelf && a == api.ActionSelf:
		return nil // the manager has already matched the credential to its session
	case p.Kind != api.PrincipalHost || a == api.ActionSelf:
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	}
	u, ok := users[p.ID]
	if !ok {
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	}
	if a == api.ActionPersonInput && u.assistant {
		return api.Errorf(api.CodeForbidden, "an assistant's input never counts as a person's")
	}
	need, ok := a.Role()
	switch {
	case !ok && u.admin:
		return nil
	case !ok:
		return api.Errorf(api.CodeForbidden, "%s needs authority over the server", a)
	case !u.role.Includes(need):
		e := api.Errorf(api.CodeForbidden, "%s needs role %s", a, need)
		e.Need = need
		return e
	}
	return nil
}

mgr, err := service.New(service.Config{Authorizer: wisp.AuthorizerFunc(authorize)})
// ...
agent := mgr.As(api.Principal{Kind: api.PrincipalHost, ID: "agent"})
```

A manager that serves its realm's socket (`Config.Serve`) also sees `local` principals, so a host authorizer decides them
too, for example by allowing them as `SameUser` does. A host that wants locked sessions as well passes `Config.Tokens`
and wraps an `access.Authorizer`, which then decides what the host's own rules leave open.

## Serving the API behind the host's own login

`httpapi.New(svc, opts)` returns an `http.Handler` that serves the wire API of [api.md](api.md) over any `wisp.Service`.
With `Listener: api.ListenerHost`, the host authenticates each request itself and turns it into a principal through the
`Principal` hook; the handler then calls the service scoped to that principal, so the Authorizer decides every
operation. The handler still checks the `Host` and `Origin` headers, request sizes, and per-principal limits on requests
in flight and open streams (`MaxRequests`, `MaxStreams`).

The API's routes start with `/v1`, and the browser dashboard of package `webui` calls them at that path on its own
origin. `webui.Mount` registers both on one mux: the API at `/v1` and below, the dashboard everywhere else. The
dashboard's static files carry no secrets; every check that protects sessions stays in the API handler.

```go
h := httpapi.New(mgr, httpapi.Options{
	Listener: api.ListenerHost,
	Principal: func(r *http.Request) (api.Principal, error) {
		name, ok := userFromSession(r) // the host's own login
		if !ok {
			return api.Principal{}, api.Errorf(api.CodeUnauthorized, "not logged in")
		}
		return api.Principal{Kind: api.PrincipalHost, ID: name}, nil
	},
	AllowedHosts: []string{"tools.example.com"},
})
mux := http.NewServeMux()
webui.Mount(mux, h, webui.Options{AllowedHosts: []string{"tools.example.com"}})
srv := httpapi.NewServer(mux, nil)
```

On host listeners `AllowedHosts` allows any host unless the host restricts it; pass the same list to `webui.Options`.
The API is HTTP/1.1 only, and its streams are WebSockets; `httpapi.NewServer` builds an `http.Server` with those rules.
A host that carries streams over its own byte pipe (an SSH channel, a gateway connection) uses `Handler.ServePipe`
instead of WebSockets. `Handler.Shutdown` ends every open stream.

Two more packages cover other ways to connect. Package `netserve` serves the API and the dashboard on TCP itself, with
TLS 1.3, token and password logins, client allow lists, and backoff against guessing. Package `client` is the other
side: `client.Dial(ctx, client.Target{URL: ..., Pin: ..., Tokens: ...})` returns a `wisp.Service` for a remote server.

## E1. Several processes, one realm

A realm is one manager with its sessions, identified by a directory the host chooses. The manager holds the realm's lock
for its whole life. A second manager for the same realm keeps trying for about a second (`Ensure` checks the lock by
taking it for a moment), then fails with `*service.ErrRealmLocked`, which names the realm directory and matches
`errors.Is(err, api.CodeRealmLocked)` (class `conflict`).

`service.Ensure` connects to the realm's running manager, or starts one and connects to it. Many short-lived host
commands therefore share one realm, each as a client of its manager. When two commands race to start a manager, one wins
the lock and the other connects to it.

```go
func main() {
	if wisp.Main(wisp.WithEnvPrefix("MYHOST_"), wisp.WithVersion(version)) {
		return
	}
	ctx := context.Background()
	dirs, err := service.DefaultRealmDirs("myhost")
	// ...
	svc, err := service.Ensure(ctx, service.EnsureConfig{
		Config: service.Config{Realm: dirs},
		Launch: service.Reexec(service.ReexecConfig{EnvPrefix: "MYHOST_"}),
	})
	// ...
	defer svc.Close()
	list, err := svc.List(ctx, api.Filter{Match: "build-*"})
	// ...
}
```

`EnsureConfig.Config.Realm` is required. `Ensure` fails when its `Dir` is empty instead of picking a realm, because the
only realm it could pick is `wisp`, the user's own: a host that forgot the realm would then share the sessions of the
user's `wisp` command. Name the realm after the host, as above.

`EnsureConfig.Launch` decides who starts a missing manager:

- `nil` starts the manager in this process from `EnsureConfig.Config` (with `Serve` turned on), and sets the returned
  `Ensured.Manager`. The manager then ends with this process, and with it every in-process session, so this suits a
  long-lived host better than a short command.
- `service.Reexec(...)` starts the host's binary again as the realm's manager, detached from the command, its terminal,
  and its job. The new process must reach `wisp.Main` first thing with the same prefix. It then runs a manager with
  default settings, with sessions in holders (or in-process with `ReexecConfig.InProcess`) and persistence only with
  `ReexecConfig.Persist`, adjusted by the host's registered `service.ManagerRole` (below).
- A host function of type `service.Launcher` starts a manager its own way. It returns once the process started; `Ensure`
  then connects until the manager answers or `EnsureConfig.Timeout` (10 seconds by default) passes, which fails with
  `unavailable`.

A launched manager can meet an older one that is still stopping, for example one a newer host just asked to shut down:
the old manager's endpoint is gone, but it still holds the lock, so the new manager exits. `Ensure` then waits until the
realm lock is free and launches again, at most five times in all. It relaunches as soon as a `Reexec` process has
exited, and gives a host launcher's process a second to take the lock first. A host launcher may therefore run more
than once in one `Ensure` call, and its manager must exit quietly on `*service.ErrRealmLocked`, as shown below.

A re-executed manager gets the host's own settings (an authorizer, `HolderConfig` options, limits, the program
environment) from a `service.ManagerRole` that the host registers before `wisp.Main`. Its `Configure` receives the
default configuration of the re-executed manager and changes it as the host would for a manager in its own process;
`Realm` and `Serve` stay as the launcher asked. Its `Setup` runs on the manager before it serves:

```go
func main() {
	service.RegisterManagerRole(service.ManagerRole{Configure: func(cfg *service.Config) error {
		cfg.Authorizer = myAuthorizer{}
		cfg.Backend = service.NewHolders(service.HolderConfig{Env: hostEnv()})
		cfg.MaxSessions = 64
		return nil
	}})
	if wisp.Main(wisp.WithEnvPrefix("MYHOST_"), wisp.WithVersion(version)) {
		return
	}
	// ...
}
```

A host that wants to start the manager its own way writes a launcher, which starts a subcommand of its own binary
that builds the manager with its full `service.Config`:

```go
func launchManager(ctx context.Context, dirs service.RealmDirs) error {
	exe, err := os.Executable()
	// ...
	cmd := exec.Command(exe, "wisp-manager")
	cmd.SysProcAttr = detached() // the host's own detaching: a new session on Unix, breakaway on Windows
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func runManager(ctx context.Context) error { // the "wisp-manager" subcommand
	dirs, err := service.DefaultRealmDirs("myhost")
	// ...
	mgr, err := service.New(managerConfig(dirs)) // Realm: dirs, Serve: true, Backend, Authorizer, ...
	if _, locked := errors.AsType[*service.ErrRealmLocked](err); locked {
		return nil // another manager serves the realm already
	}
	if err != nil {
		return err
	}
	return mgr.Run(ctx)
}
```

`service.New` takes the lock and, with `Serve`, listens on the realm's endpoint; `Run` does the background work (events,
serving) until its context ends or `Close` is called. On Windows, an elevated command refuses a manager that is not
elevated with `*service.ErrLowerManager`, unless `EnsureConfig.AllowLowerServer` is set.

The host's `main` calls `wisp.Main` before anything else, also in binaries that never start a manager themselves,
because holders and re-executed managers are the host's binary started again. `wisp.Main` returns false at once in an
ordinary process; in a process started for a wisp role it runs that role and exits. The roles live in package `service`,
so the host's binary must import it. A process started for a role whose package is missing exits with an error.

## E2. Go interface completeness

`wisp.Session` covers the whole session API: `Patch` (rename, meta, attention, the assistants' pause, suggestions),
`Remove`, `Respawn` with an optional new program (same ID and number), `Ack`, `Commands`, `Alerts`, `PutAlert`,
`DeleteAlert`, `Clients`, `Detach`, and the recording calls `Recording`, `StartRecording`, `MarkRecording`,
`RotateRecording`, and `StopRecording`. The live recording stream in Go is
`Session.Attach(ctx, api.AttachOptions{Role: api.RolePreview, Timestamps: true})`, the same stream
`WS {S}/recording/live` opens. With `Timestamps` the stream retains what a slow reader has not read yet, up to
`session.Config.LiveRetainBytes` (16 MiB by default; `service.Config.Session.LiveRetainBytes` for a manager), all in
memory. A reader that falls behind loses nothing within it; past it, the stream drops what it held and sends an
`api.Gap` with `Output` set (from the offset the reader had reached to the offset of the fresh picture that follows)
and a reset, and it never ends with `too_slow`. A reader that reconnects passes the offset of the last output frame it
applied as `AttachOptions.From`: the stream replays the output from there out of the session's output ring (1 MiB
per holder by default, `HolderConfig.RingBytes`; 256 KiB for in-process sessions, `session.Config.RingBytes`), with size changes, marks, commands, and mode changes at their places.
Typed input is never replayed, so a stream with `Input` gets an `api.Gap` without `Output` first when input was typed
since that offset; past the ring it gets a gap with `Output` and a reset. Gaps go to timestamped streams and to
clients that list `api.TypeGap` in `Frames`. With `HolderConfig.NoDiskState`, nothing on this path touches a disk.

`api.Spec.IfExists` decides what a start does when a running session already has the name: `fail` (the default, error
`exists`), `keep` (return the running session unchanged), `replace` (stop and remove it, then start), and `suffix` (pick
a free name such as `build-2`). `api.Filter` matches a name glob, a group, a state, and meta pairs.

`PutGroup` makes a group match its spec, so a repeated declaration stops and removes the sessions it does not list.
A host whose own sessions join a group by label, such as its windows, sets `api.GroupSpec.IfExists` to
`api.IfExistsKeep`: the declaration is then create-only and never stops, removes, or restarts a session. It declares a
group that is not declared yet (starting listed members that have no session), and returns a declared group unchanged.

Operations outside `wisp.Service` are optional interfaces in the root package: `Shutdowner`, `SessionUpgrader`, `Selfer`,
`TokenKeeper`, `Locker`, `DaemonTokenKeeper`, `LoginIssuer`, `Creator`, and `PolicyReducer`. `httpapi` serves each
operation when the service implements it and answers `unsupported` otherwise; `client` implements all of them (`TokenKeeper` and `Locker` on its sessions).

## E3. State changes on the attach stream

`Attachment.Ready()` returns the stream's `ready` frame, which carries the complete session object at open. After that,
`mode` frames arrive in order with the output whenever the terminal's modes change. Each one carries the full current
state, including hidden input and the tty flags (echo, canonical). A host can therefore follow password prompts from
the attach stream alone, without an events stream.

## E4. Bridges for a host

A bridge is a session whose bytes come from the host instead of a program, for example a remote shell the host already
holds a connection to. It is a spec with `Transport: api.TransportBridge`; `Program.Argv` is shown only and never run.
Bridges work through the manager, and without one through `session.New`. The spec's usual options apply: `ReadOnly` (no
input or resizes reach the feed), `IfExists`, `Scrollback`, `Meta`, and `Limits` for idle and lifetime ends.

The host connects the bytes through the session's feed stream. It sends `api.Output` for the remote output, `api.Mark`
for marks (ordered with the output), `api.FeedState` for tty hints (title, working directory, foreground, echo and
canonical flags), and `api.Exited` for the end, with an exit code or signal. It receives `api.Input`, `api.Resized`, and
`api.Stop`:

```go
br, err := mgr.Start(ctx, api.Spec{
	Name: "edge-1", Transport: api.TransportBridge,
	Program: api.Program{Argv: []string{"ssh", "edge-1"}}, // shown only
	Cols: 100, Rows: 30,
})
// ...
feed, err := br.Feed(ctx, api.FeedOptions{Grace: api.Duration(30 * time.Second)})
// ...
go func() {
	for {
		f, err := feed.Recv(ctx)
		if err != nil {
			return
		}
		switch f := f.(type) {
		case api.Input:
			conn.Write(f.Data)
		case api.Resized:
			conn.Resize(f.Cols, f.Rows)
		case api.Stop:
			conn.Hangup(f.Force)
		}
	}
}()
feed.Send(ctx, api.Output{Data: chunk})
feed.Send(ctx, api.Mark{Label: "deploy started"})
code := 0
feed.Send(ctx, api.Exited{Exit: api.Exit{Code: &code}})
```

Stopping a bridge takes two steps. The feed first gets a `Stop` frame with the reason; if the program has not ended
after the stop's grace period, it gets one with `Force` set, and after another grace period the bridge ends by itself.
A feed that sends `close` ends the bridge at once (`feed_close`). A feed that drops ends the bridge after
`FeedOptions.Grace`; during that window a new feed may connect and take over. A zero grace ends it at once.

## E5. Recording

A session records to a file through `StartRecording` (or `api.Spec.Record`, which starts before the program's first
byte), in asciicast v2 (`api.RecordCast`, the default) or wisp's trace format (`api.RecordTrace`). A path the client
chooses must lie inside the recording directory (`Config.Session.Record.Dir`), and must not exist yet, so a client can
never empty another recording there. Paths elsewhere fail with `forbidden` unless the host sets
`Config.Session.Record.AllowOutsideDir`; then a path outside the directory needs the `record.file` action and a
principal of kind `system`, `host` (the host's authorizer decides `record.file`), or `local`: remote and self
principals record only inside the directory, whatever their tokens grant. Inside the directory, files are opened through an `os.Root`, so neither `..` nor a symbolic link leads
out. Until 2026-12-08 outside paths were accepted by default and `InsideDir` turned them off; a host that relied on
them now sets `AllowOutsideDir`. The `wisp` command's managers set it, because they record wherever their own user
asks. `Config.Session.Record.MaxBytes` ends any recording that grows to that size (reason `limit`, after a mark
labelled `record.LimitMarkLabel`) while the session runs on, and `Config.RecordQuota` refuses a new recording into
the directory (code `limit`) while the files there hold that much, each counting at least 4 KiB; zero means none.
The manager keeps a running count, walked in the background at start and every three minutes and raised by every
segment that closes there, so the check is a read that holds up no session (only a recording asked for before the
first count finished waits for it). It is checked when a recording
starts, so running recordings may take the directory past it, each up to `MaxBytes`. Until 2026-12-08 the quota
was `Config.Session.Record.Quota`, checked by each session's recorder. The
`wisp` command's managers default to 1 GiB and 8 GiB. The wisptest fake has neither limit.
`MarkRecording` places a labelled mark, `RotateRecording` seals the file and continues in a new one, and
`StopRecording` returns the reason and the segment list.

```go
_, err := s.StartRecording(ctx, api.RecordingSpec{
	Format: api.RecordCast, Path: "/var/lib/myhost/rec/build.cast", Input: true, Max: api.Duration(2 * time.Hour),
})
// ...
err = s.MarkRecording(ctx, api.MarkRequest{Label: "tests start"})
```

The live recording stream (E2) carries, in order with the output: resizes, typed input (with `AttachOptions.Input`),
hidden-input changes as `mode` frames, client and program marks, and shell command boundaries from OSC 133 as `command`
frames. A program sets a mark itself by printing `ESC ] 7770 ; mark ; LABEL ST`.

Package `record` holds the encoders as Go APIs, so a host can write recordings from any stream it reads.
`record.NewCast(w, record.Header{...})` writes asciicast v2 through `Output`, `Input`, `Resize`, `Marker`, and `Flush`.
`record.NewTrace(w, record.TraceHeader{...})` writes a trace; its `Frame` method takes the frames of a live recording
stream as they come:

```go
att, err := s.Attach(ctx, api.AttachOptions{Role: api.RolePreview, Timestamps: true, Input: true})
// ...
defer att.Close(ctx)
rd := att.Ready()
start := time.Now()
tr, err := record.NewTrace(w, record.TraceHeader{
	Cols: rd.Session.Terminal.Cols, Rows: rd.Session.Terminal.Rows, Started: start, Name: rd.Session.Name,
})
// ...
for {
	f, err := att.Recv(ctx)
	if errors.Is(err, io.EOF) {
		return nil
	}
	// ...
	if err := tr.Frame(time.Since(start), f); err != nil {
		return err
	}
}
```

`record.NewCastReader`, `record.NewTraceReader`, `record.Play`, and `record.Marks` read and play recordings back.

`service.Config.Session.Record.Policy` (`api.RecordPolicy`) is the server's rule for every recording of typed input,
file recordings and live recording streams alike. Its floor (`Secrets`, `SealKey`, `Input`) sets what each recording
must do at least; its ceiling, `AllowSecrets`, lists the only secrets modes allowed. While a policy is set, ending a
recording early (stop, `until`, `max_ms`) needs `record.stop`, which only owners have. A host that keeps secrets out of
its recordings entirely sets `AllowSecrets: []api.SecretMode{api.SecretsDrop}`: specs and attaches without a mode get
`drop`, and those that ask for `mark`, `seal`, `passwords`, or their own `SecretPrompt` fail with `forbidden`.
`RecordPolicy.Validate` checks a policy before the host uses it.

## E6. Attach options

`api.AttachOptions` offers:

- `Role: api.RolePreview`, which sees the terminal without counting as a viewer for idle limits;
- `Role: api.RoleWriter` with `Force` and `Label`, which takes the writer role; the displaced writer gets a `writer`
  frame that names the taker;
- `History`, rows of scrollback in the first reset;
- `FilterQueries`, which removes terminal queries from the output, so a viewer's terminal never answers a program's
  queries;
- `FilterStrict`, the strict profile: it implies `FilterQueries`, keeps of all strings only titles and hyperlinks, and
  removes clipboard operations, keyboard protocol changes, and the modes that change what the terminal sends as input,
  so output from a program the viewer need not trust cannot reach past the picture. It keeps only hyperlinks with the
  schemes `http`, `https`, `file`, and `mailto` (a link with another scheme, such as `javascript:` or `data:`, keeps
  its text and loses the link), and lowers every number in a control sequence to at most 10000, so a repeat (REP) or
  another count cannot make the viewer's terminal do a near endless amount of work;
- `Cols` and `Rows`, for a writer, applied before the first reset;
- `From`, to resume at an output offset after a dropped stream, and `Respawn`, to keep the stream open across a
  program's end and restart.

The same rules are a public package, `vtfilter`, for the receiving side: a host that writes a session's output to a
real terminal of its own runs it through `vtfilter.New(vtfilter.Options{Strict: true})` (one `Filter` per stream, fed
each output frame's bytes in order, and `Reset` at each reset frame), whatever the server did. `Options.LinkSchemes`
sets the hyperlink schemes it keeps. Only the strict profile bounds numbers: `FilterQueries` and the clipboard filter
are for a viewer of a session it trusts with its picture, and pass sequences as the program wrote them.

`Attachment.Acquire` and `Attachment.Release` take and give up the writer role on an open stream and return the server's
answer; the answering frame also arrives through `Recv`, in order with the output.

## E7. Screen reads

`Session.Screen` returns an `api.Screen` whose fields all describe one moment: the text, `Cols` and `Rows`, `Cursor`,
`AltScreen`, `HiddenInput`, and the session's `Seq`, which a later view or wait passes as `Since` to see only newer
changes. `api.ViewSpec` selects the format (`plain`, `vt`, `html`, `grid`), `Scrollback`, `Unwrap`, `Tail`, `Region`,
`Since` or `AfterInput`, and `MaxBytes`, which keeps the end of the screen and sets `Cut`.

For a session in a holder process, every read is a round trip. `replica.Follow(ctx, s, replica.Options{})` runs a second
terminal engine inside the host, fed by an attach stream in the preview role, so reads of a watched session cost no
round trip. The replica attaches again after a dropped stream, rebuilds itself after a resync, and follows respawns.
Its reads lag the session by the stream's latency, so a wait that must be exact, such as right after typing, still runs
on the session. Its seqs are its own and are not comparable with the session's.

```go
r, err := replica.Follow(ctx, s, replica.Options{Label: "host mirror"})
// ...
defer r.Close()
for {
	scr, err := r.Screen(api.ViewSpec{Tail: 1})
	// ...
	show(scr.Text)
	select {
	case <-r.Changed():
	case <-r.Done():
		return r.Err()
	}
}
```

## E8. Names and environment

Every wisp environment variable starts with one prefix, `WISP_` by default. A host that changes it sets the same prefix
in three places: `wisp.WithEnvPrefix` in every call of `wisp.Main`, `Config.Session.Env.Prefix` of the managers it
builds, and `ReexecConfig.EnvPrefix` when it re-executes a manager. The prefix names these variables:

| Variable | Meaning |
| --- | --- |
| `PREFIX` + `SESSION` | the session's ID, in every program's environment |
| `PREFIX` + `SELF` | the session's self credential, when `Policy.SelfMeta` is set (E10) |
| `PREFIX` + `ENTRY` | marks a process started for a wisp role; removed before the role runs |

`session.EnvConfig.NoSessionVar` leaves out the session ID variable, so a host can pass its own.

The prefix and the realm are separate settings, and a host sets both. `service.Ensure` cannot see the prefix (a
launcher is an opaque function), so it never derives the realm from it and refuses an empty one (E1):

```go
const prefix = "MYHOST_"

func main() {
	if wisp.Main(wisp.WithEnvPrefix(prefix), wisp.WithVersion(version)) {
		return
	}
	dirs, err := service.DefaultRealmDirs("myhost") // the host's own realm, not "wisp"
	// ...
	cfg := service.Config{Realm: dirs}
	cfg.Session.Env.Prefix = prefix
	svc, err := service.Ensure(ctx, service.EnsureConfig{
		Config: cfg,
		Launch: service.Reexec(service.ReexecConfig{EnvPrefix: prefix}),
	})
	// ...
}
```

A host that wants to share sessions with the user's own `wisp` command, for example to list or attach to what the
user started there, connects to that service as a client instead of using it as its realm. `service.UserTarget`
returns its address the way the `wisp` command finds it, always from the plain `WISP_` variables whatever the host's
prefix: `WISP_SOCKET`, else `WISP_REMOTE` (a name from the user's remotes list or a URL, with its pin and token), else
the endpoint of `service.DefaultRealmDirs("wisp")`, a named pipe on Windows. It adds the tokens of `WISP_TOKEN` and
`WISP_TOKENS`, but not the tokens the `wisp` command keeps for sessions it locked. It only resolves the address; it
never starts a manager:

```go
t, err := service.UserTarget()
// ...
t.Logger = log
user, err := client.Dial(ctx, t) // fails when the user runs no wisp service
// ...
defer user.Close()
```

The realm directory, the runtime directory for sockets, and the state directory are `service.RealmDirs`.
`service.DefaultRealmDirs(app)` uses `$XDG_RUNTIME_DIR/app` (or a per-user directory under the temporary directory) for
the realm and runtime, and `$XDG_STATE_HOME/app` for state. On Windows all three live under `%LOCALAPPDATA%\app`, and
pipe names include the user and a hash of the realm directory.

`RealmDirs.Endpoints()` names everything a realm listens on, for sandbox rules that keep a program away from the
host's realm while it may still reach the person's own `wisp`: the manager's endpoint, the token endpoint, and
`Holders`, the start of every holder's endpoint. On Linux and macOS all of them lie inside `RuntimeDir`. On Windows,
where named pipes share one machine-wide namespace, a rule denies the full pipe names that start with `PipePrefix`
(the manager and token pipes) and with `Holders` (the holder pipes); both prefixes contain a hash of the realm's
directory, so they never match another realm's pipes. A realm's own programs reach the token endpoint only when the
host hands it to them.

Holders run with a sanitized copy of the host's environment (`HolderConfig.Env` replaces it). A program's environment is
built from layers: `EnvConfig.Base` (by default a few safe variables such as `PATH`, `HOME`, `LANG`, and `TZ`), then the
host's environment when the spec sets `Program.InheritEnv` (from `EnvConfig.Inherited`, or the process's own), then the
spec's `Program.Env`. wisp then removes its own credentials, which are variables with the prefix whose names contain `TOKEN`,
`SECRET`, `PASSWORD`, `CREDENTIAL`, or `AUTH`, and the names in `EnvConfig.Strip`. It sets `TERM` and the session ID
variable last.

## E9. No session state on disk

During a holder's self-upgrade (Linux and macOS), session state passes through memory by default: before the holder
execs the new binary, it hands its state to the manager over its connection, and the new image fetches it back. A
manager that dies while it holds the state takes the session's screen and scrollback with it; the program keeps running,
and the session comes back blank with its lost output reported as a gap.

`HolderConfig.NoDiskState` makes this the only path. A holder whose manager keeps no state then refuses to upgrade
instead of passing its state through a memfd or, on macOS, an unlinked file.

The host decides which binary holders move to. `mgr.UpgradeHolders(ctx, path)` takes a path the host chose, such as a
version folder of its install. `HolderConfig.VerifyBinary` checks that binary before any holder switches; a refusal
fails the call with `refused`. Holders then upgrade one after another, each after a canary run of the new binary on a
copy of its state, and the first one that fails or falls back stops the run, so a bad binary reaches at most one
session. Later sessions start from the new binary. On Windows the call answers `unsupported`; holders keep their code
until their session restarts.

```go
Backend: service.NewHolders(service.HolderConfig{
	Executable:   "/opt/myhost/bin/myhost-holder", // E16
	NoDiskState:  true,
	VerifyBinary: func(ctx context.Context, path string) error { return checkSignature(path) },
}),
```

```go
outcomes, err := mgr.UpgradeHolders(ctx, "/opt/myhost/versions/1.5.0/myhost-holder")
// ...
for _, o := range outcomes {
	if o.Error != "" || o.Fallback {
		log.Printf("session %s stayed on its old binary: %s", o.ID, o.Error)
	}
}
```

Besides the realm's lock file, its sockets, a small file in the runtime directory that holds no session state, and on
macOS the links to (or copies of) holder binaries (E16),
nothing reaches a disk unless the host asks for it: persistence of ended sessions (`Config.Persister`), file
recordings, and the token file of locked sessions, which is written only when locks or tokens change.

## E10. The self endpoint before locks

A session started with `Policy.SelfMeta` gives its program a self credential in `PREFIX` + `SELF`. With it, the program
can read its own session and set the listed meta keys and the attention flag (`GET` and `PATCH /v1/self`, in Go
`wisp.Selfer`); it reaches nothing else. The manager matches the credential to its session before it asks the
Authorizer about action `self`. The endpoint is served on the realm's local socket and, on host listeners, to requests
the host's `Principal` hook identifies as `api.PrincipalSelf`; token and network listeners do not serve it.
`Config.NoSelf` turns it off.

## E11. Clipboard and colors

Programs' clipboard writes (OSC 52) are removed from attach streams by default. A session's `Policy.Clipboard` set to
`allow` passes them through, and `Config.Session.Clipboard` changes the default for specs that leave it empty.

A program's color queries (OSC 10, 11, 12, and 4) are answered by the session, never by a viewer's terminal: with the
spec's `Colors`, else the colors a writer's terminal reported in its acquire (`api.AcquireOptions.Colors`, which
drawn views send), else `Config.Session.Colors`, else light text on dark (`term.DefaultColors`). Views report only the
colors the program set itself.

## E12. Limits

`service.Config` limits counts: `MaxSessions` (code `session_limit`), `MaxBridges` (`bridge_limit`), `MaxViewers` and
`MaxSessionViewers` (`viewer_limit`), and `MemoryBudget` (`limit`). `httpapi.Options` adds `MaxRequests` and
`MaxStreams` per principal. All of these fail with class `limit`. `Config.Limits` bounds requests (`api.Limits`; idle
and lifetime limits accept up to a year by default). `api.MaxCols` and `api.MaxRows` (1000 each) are the largest
terminal any server accepts.

Each live recording stream may hold up to `LiveRetainBytes` (16 MiB by default) for a reader that does not read. A
manager caps what all of them hold together, `service.Config.LiveRetainTotal` (a quarter of `MemoryBudget` when one is
set, else 256 MiB), and what one principal's hold, `LiveRetainShare` (a quarter of the total). A stream reserves its
retention when it opens and gives it back when it ends; one opened when the caps are used up keeps only the plain
1 MiB attach queue, and its reader gets a gap past it. The caps bound the retention streams reserve, not every byte
they queue: each attach stream may also queue the plain 1 MiB uncounted (bounded by `MaxSessionViewers` and
`httpapi.Options.MaxStreams`), and a stream briefly holds up to twice its retention in frames it never drops (marks,
mode changes) before it drops those too. A principal's share counts every process of the same local user, and only
the tokens this server knows; the host's own system principal is held only to the total. A holder still running a
binary from before `retain_bytes` existed ignores the lowered value and keeps the full `LiveRetainBytes` for its
streams, while the manager counts only what it granted, until `UpgradeHolders` moves it to the current binary.

`MemoryBudget` is checked only when a session starts: a start that finds the budget used up first asks the sessions to
compact their engines, then fails. It never stops a running session that grows. What bounds one session is its
engine's memory cap: `api.SessionLimits.Memory` per spec (8 MiB to 16 GiB), else `Config.Session.MemoryCap`, else
1 GiB. Past the cap the engine keeps working and drops what it cannot allocate, such as old scrollback and images.

A Go panic in one session's own goroutines (its loop, its PTY reader, its sampler) does not take down the host's
process: the session's program is killed, its exit reports `ended_by` `internal_error`, its streams end, the panic is
logged with its stack, and the other sessions keep running. A panic in a host's own callbacks that run on a session's
goroutine, such as `session.Config.Sink`, counts as the session's.

## E13. Errors and end reasons

Every failure is an `*api.Error` with a class from a closed set (`invalid`, `unauthorized`, `forbidden`, `not_found`,
`conflict`, `precondition`, `too_large`, `limit`, `unsupported`, `unavailable`, `timeout`, `internal`) and a documented
code. Codes and classes work as sentinel errors, and `api.AsError` turns any error into an `*api.Error`:

```go
switch {
case errors.Is(err, api.CodeEnded):
	// the program ended before the input was written
case errors.Is(err, api.ClassNotFound):
	// no such session, group, alert, ...
}
if e := api.AsError(err); e != nil && e.Done > 0 {
	// a batch failed after writing e.Done steps
}
```

A canceled context returns the context's error instead. A wait that ends without its condition is not an error: its
`Outcome` says `timeout`, `ended`, `failed`, or `gone`.

A program's end carries `Exit.EndedBy` from a closed set (`api.EndedBys()`): empty for a natural exit, else `stop`,
`shutdown`, `lease`, `idle`, `lifetime`, `unseen`, `under`, `feed_close`, `replace`, `lost`, or `internal_error`
(E12). A `lost` session's
holder died without reporting an end; its state is `api.StateLost`, and the manager keeps its last known screen. Streams
end with an `api.End` frame whose `Reason` says why (`closed`, `exited`, `removed`, `detached`, `too_slow`, `heartbeat`,
`shutdown`, `revoked`, `error`).

### Resuming streams after the manager is replaced

When the manager is replaced (an upgrade, or a restart after a crash, while the holders keep their sessions), every
stream a client opened on it ends with reason `shutdown`, or fails with an `unavailable` or `internal` error when the
connection drops first. Nothing reopens the raw streams of `wisp.Service` and `client.Client` by itself; the client
dials each new stream, so opening it again reaches the new manager once it listens. A host resumes each kind like
this, with growing pauses between attempts (wisp's own clients start at 100 ms and double up to 5 s) while opening
fails with a class of `internal`, `unavailable`, `limit`, or `timeout`:

- Events (`Service.Events`): keep the `Cursor` of the last upsert, gone, happened, or synced frame, and open the stream
  again with `EventFilter.Since` set to it. A synced frame alone means nothing was missed; a `resync` frame means the
  server no longer holds that cursor, and a fresh snapshot and a synced frame follow, after which every session the
  snapshot left out is gone.
- Attaches (`Session.Attach`): open again with `AttachOptions.From` set to the `Offset` of the last output frame applied
  (or of the reset when none followed). The stream replays the output and size changes from there, or starts with a
  reset when the session no longer holds them. The writer role does not carry over: acquire it again. `replica.Follow`
  does all of this for a follower.
- Topics (`Service.Topics`): open again with the same options. The new stream has a new client ID, replays the
  retained pushes after its group state frame, which says who holds the keyboard; calls that waited for a reply on the old
  stream get none.
- Feeds (`Session.Feed`): open a new feed within `FeedOptions.Grace`, which takes the bridge over; without a grace
  period the bridge ends with its feed.

A service in the host's own process that was shut down answers `closed` (`api.CodeClosed`): it never serves again,
so stop there. The HTTP API turns that into `stopping` for remote clients, which keep trying for a while because a
successor may adopt the sessions; give up after a bound of your choosing.

Drawn views and their extensions do this themselves: a view's events streams resume after their last cursor, the
session's attach reopens and takes the writer role back, and an extension's events and topics streams reopen, so a
replaced manager costs a short pause. They stop at `closed`, and after `drawn.Options.ReconnectFor` (and
`lua.Config.ReconnectFor`; two minutes by default) without a working stream. The view then ends with
`HowUnreachable`, `Result.Err` says which, and its end line says the server shut down or stayed unreachable.

## E14. Drawn views as a library

`drawn.Attach` shows a session or a group on the host's own terminal and returns when the person detaches or the session
ends. It draws everything itself from replicas of the sessions (it never passes a program's output through), takes the
writer role of the session in front unless `ReadOnly` is set, fits the session to the window, and gives the terminal
back as it found it. It works on any `wisp.Service`.

The host passes its terminal as a `drawn.Terminal`: `Read` and `Write`, `Size`, a `Resized` channel, and `Raw`, which
puts the terminal into raw mode and returns the function that restores it. wisp exports no adapter for the process's
own terminal; a host builds one over `os.Stdin` and `os.Stdout`, for example with `golang.org/x/term`.

A view reads the terminal on a goroutine of its own, and a blocked `Read` cannot always be taken back. When the terminal
has `SetReadDeadline` (an interrupted read failing with `os.ErrDeadlineExceeded`, as with an `*os.File` in non-blocking
mode), `Attach` and `Launch` interrupt their read when they return, so the host's next read gets the next key. (In one
rare case, 16 chunks of input read but not taken when the view ended, the reader cannot stop at once and the deadline
stays set until it does; reading through a `Console` avoids that.)
Otherwise one read stays outstanding until a key comes. For a terminal passed as a pointer, `Attach` and `Launch` keep
that one reader with whatever it read, and the next view on the same terminal takes it over, so no key is lost and two
reads never run at once. A host that also reads the terminal itself between views, or passes a terminal that is not a
pointer, wraps it once in `drawn.NewConsole`, passes the `Console` to every view, and reads its own input through
`Console.Read`.

```go
res, err := drawn.Attach(ctx, svc, tty, drawn.Options{
	Session:   "build",
	DetachKey: "Ctrl-q",
	Bar:       drawn.BarAuto,
	Withhold:  drawn.PassClipboard,
	Title:     true,
})
// ...
switch res.How {
case drawn.HowSwitch:
	// the person asked for the launcher (res.Target empty) or for the session res.Target
case drawn.HowLost:
	log.Printf("session #%d was lost", res.Number)
}
os.Exit(res.Code)
```

`drawn.Options` covers `Session`, or `Group` with `Front`, `EndWith`, and `KeepEnded` (a member that ends stays in front
with its last screen and its end in the bar until it is started again or removed, so an extension can offer to close
or restart it; the view ends once the last member is removed); the detach key with `NoMenu`, `Menu`
(`MenuSession` or `MenuFull`), `DoubleTap`, `TapToSend`, and `NoDetach`; `NoBar` and `Bar`; `AltScreen` (by default the view draws
on the normal screen, so rows leaving the session land in the terminal's own scrollback) and `History`; `Withhold`, the
set of bell, notifications, clipboard writes, and links that never reach the terminal; `BellOthers` and
`BackgroundNotify`; `Title`; `Pager`; `Quiet`; and `Stop`. `drawn.Result` says how the view ended (`How`), which
session ended it, and the exit code a command should end with (`Code`). `HowSwitch` reports that the person asked for
the launcher or for another session that needs them.

`drawn.Launch` uses the alternate screen for its picker. A session opened from the picker follows the same
`AltScreen` and `History` options as a direct attach. A group can place its front member across the whole area and
still use native terminal scrollback. A split, a framed pane or a mirror uses the alternate screen.

A host that keeps the menu off (`NoMenu`) can still promise that the detach key reaches the program: with `TapToSend`,
two presses within `drawn.DoubleTapWindow` (400 ms) send the key to the session, and a single press detaches once the
window has passed. Another key pressed inside the window detaches at once and is not sent.

### Native Go extensions

Pass a factory in `drawn.Extension.Native` to draw in the terminal from Go. A layer floats over the session and leaves
its size alone. A band reserves space along an edge and can resize the session. This example uses F7 to show a hint,
expand it and dismiss it. The shell keeps the keyboard throughout.

```go
import (
	"context"
	"log/slog"

	"github.com/nmeilick/wisp/drawn"
	"github.com/nmeilick/wisp/ext"
)

func hint(log *slog.Logger) drawn.Extension {
	return drawn.Extension{Name: "hint", Native: func(ctx context.Context, ui ext.View) (ext.Callbacks, error) {
		const id = 1
		size := 0
		toggle := func() {
			var err error
			switch size {
			case 0:
				err = ui.OpenLayer(id, ext.LayerSpec{
					Anchor: "top-right", Cols: ext.Extent{N: 24}, Rows: ext.Extent{N: 1},
				})
			case 1:
				err = ui.MoveLayer(id, ext.LayerSpec{
					Anchor: "bottom", Cols: ext.Extent{N: 80, Percent: true}, Rows: ext.Extent{N: 4},
				})
			case 2:
				err = ui.Close(id)
			}
			if err != nil {
				log.WarnContext(ctx, "cannot change the hint", "err", err)
				return
			}
			size = (size + 1) % 3
		}
		return ext.Callbacks{
			Bindings: map[string]func(){"F7": toggle},
			Draw: func(_ int, c ext.Canvas) {
				if size == 1 {
					c.Text(1, 1, "F7 for details", "accent", 0)
					return
				}
				w, h := c.Size()
				c.Box(1, 1, h, w, "border", "rounded")
				c.Text(2, 3, "The shell still has the keyboard. F7 closes this.", "plain", 0)
			},
		}, nil
	}}
}
```

Set `Extensions: []drawn.Extension{hint(log)}` in the options passed to `drawn.Attach`. Send logs somewhere other
than the terminal being drawn. A view can run both Go and Lua extensions. Give each entry a name and either
`Native` or `Modules`. A host entry takes precedence over a group script of the same name.

The factory runs once per view. Callbacks run one at a time on the drawing loop. Keep them short. For work in
another goroutine, publish the result through a channel or synchronized state and call `ui.Redraw()`. The view
combines pending redraw requests and calls `Update` before painting. Only `Redraw` is safe outside a callback.
Stop background work when the factory's context ends. The view then calls `Close` once.

`Update` receives the front session's identity, cursor, writer status, alternate screen and hidden input flags.
Use these to hide a hint over an editor, for example. A focused layer receives named keys and bracketed paste.
Open a modal layer for a form, or give a layer focus with `ui.Focus("", id)`. The detach key closes the top modal
layer and calls `LayerClosed`. The view waits for the terminal to show the focus change before forwarding typing again.

Only the embedding program can supply native code. The view offers no way to read screen text, type into a session
or call a service. Go callbacks run with the host's privileges, including any services the host makes available
through closures. The Lua authorizer and budgets apply only to scripts.

#### Animating a layer

The view runs animations on its own clock. Each open band or layer can play one clip, which can combine several
effects. For example, this factory opens a note at the top right. It grows and fades in together, then changes
color. Add `time` and `github.com/nmeilick/wisp/ext/anim` to the imports above.

```go
func note(log *slog.Logger) drawn.Extension {
	return drawn.Extension{Name: "note", Native: func(ctx context.Context, ui ext.View) (ext.Callbacks, error) {
		const id = 1
		spec := ext.LayerSpec{Anchor: "top-right", Cols: ext.Extent{N: 12}, Rows: ext.Extent{N: 3}}
		if err := ui.OpenLayer(id, spec); err != nil {
			return ext.Callbacks{}, err
		}
		color := "#77aaff"
		grow := anim.Tween(350*time.Millisecond, anim.Spring, func(p float64) {
			spec.Cols.N = anim.Cells(12, 34, p)
			if err := ui.MoveLayer(id, spec); err != nil {
				log.WarnContext(ctx, "cannot move note", "err", err)
			}
		})
		fade := anim.Tween(180*time.Millisecond, anim.Smooth, func(p float64) {
			if err := ui.SetOpacity(id, p); err != nil {
				log.WarnContext(ctx, "cannot fade note", "err", err)
			}
		})
		tint := anim.Tween(200*time.Millisecond, anim.Linear, func(p float64) {
			color = anim.Color(0x77aaff, 0x68e2c3, p)
		})
		clip := anim.Sequence(anim.Parallel(grow, fade), tint)
		return ext.Callbacks{Draw: func(_ int, c ext.Canvas) {
			w, h := c.Size()
			c.Box(1, 1, h, w, color, "rounded")
			c.Text(2, 3, "All checks passed", color+"+bold", 0)
		}}, ui.Animate(id, clip)
	}}
}
```

Calling `Animate` again on the same surface replaces the clip. Pass `anim.Clip{}` to stop at the current frame.
Closing the surface cancels its callbacks, even when a new one reuses its ID. Use `anim.Hold` in a sequence to
delay the next step without drawing extra frames. Clips can contain up to 256 tweens. Each sample repaints the
surface automatically. Keep the callbacks short and use elapsed progress instead of counting frames.

The view targets up to 60 frames per second with synchronized terminal output and 20 without it. It skips missed
frames. With `Options.Motion` set to `"off"` or a slow terminal, tweens receive their final values immediately.
Keep essential information visible in that final state.

The terminal shows one character per cell. Opacity uses a stable pattern of cells to reveal the layer underneath.
A partly visible layer keeps its whole mouse area. At zero opacity the layer no longer intercepts clicks. Fading
a layer preserves keyboard focus, so close a modal form when the user dismisses it. Canvas tones accept RGB values
such as `"bold+#68e2c3+bg:#131e30"`. The terminal's color settings still apply.

### Lua extensions

A group's view also runs the scripts the group declares in `api.GroupSpec.Extensions`, which the server hands its
displays. `Options.Authorizer` authorizes every call a script makes as an `api.Action` for `Options.Principal`.
Without an authorizer, scripts may do whatever the service allows.
`input.person` applies here as everywhere (see Scoped access). A group's extensions mark their input batches, and
the keys they pass to a member, as a display's (`Batch.Display`), so the server applies the group's
`GroupPolicy.Type` to them. The person's own typing in the view goes through unmarked member attaches and is never
limited by it, so a `prompt` or `none` group still lets the person type into its members.
Extensions reach their API only through the global table `wisp`; wisp keeps no compatibility with the extension APIs
of other programs.
An extension that breaks its time or memory budgets repeatedly is disabled: the view shows a notice that names it, and
`Options.OnExtensionDisabled` tells the host, with an error that matches `lua.ErrDisabled` and the budget it broke.
Hosts that run `ext/lua` runtimes themselves get the same through `lua.Config.OnDisable`.

A single session's view always runs the built-in assistant extension: F9 and F10 accept or dismiss an assistant's
suggestion, and F12 pauses and resumes the session's assistants. `Options.AssistantKeys` picks other keys, or none
(`"off"`), so the program gets them; a key that is the detach key is not bound. A group's view runs the extension only
when the host lists it, because in a group it competes with the group's own extensions for the keyboard; a second
module `assistant_keys` that returns a table such as `{accept = "F9", pause = false}` picks its keys there. It follows
the member in front as the focus moves:

```go
drawn.Options{
	Group: "deploy",
	Extensions: []drawn.Extension{{
		Name:    "assistant",
		Modules: []lua.Module{{Name: "assistant", Source: lua.AssistSource()}},
	}},
}
```

### Boxes

Boxes are sessions started with `api.Spec.Over` over another session. Keys are held back until the person's terminal
has shown the box; the backdrop is frozen by default (`OverSpec.Backdrop`); `OverSpec.Unseen` ends a box nobody saw in
time. The session object's `Over` section reports whether a client has shown the box (`Shown`) and typed into it
(`Held`). An input batch with `Require.NoBoxes` fails while a box is shown or starting over the session, and a box ends
with its session (ended by `under`). The writer role has the same guard: `AttachOptions.RequireNoBoxes` on a writer
attach and `AcquireOptions.RequireNoBoxes` on taking the role in place refuse with code `guard` and guard
`no_boxes` while a box is shown or starting. The session checks it in the same step that grants the role (the
manager tells each session when a box starts over it, before the box runs), so no writer that requires no boxes
gets the role once a box has started. A
box that opens while a writer holds the role does not take the role back, and once a box's `Stop` or `Remove`
returned, the guard no longer counts that box; a host that wants the box to have the
keyboard releases the role itself. Holders from before this guard leave it to the manager's own check, which is
not one step with the grant.

## E15. Testing

A test binary that starts real holders or managers runs the host's code again in those processes, so its `TestMain`
calls `wisp.Main` first, with the same prefix as the host:

```go
import (
	"github.com/nmeilick/wisp"
	_ "github.com/nmeilick/wisp/service" // links in the holder and manager roles
)

func TestMain(m *testing.M) {
	if wisp.Main(wisp.WithEnvPrefix("MYHOST_")) {
		return
	}
	os.Exit(m.Run())
}
```

For unit tests of host code, `wisptest.New` returns an in-memory `wisp.Service` whose sessions run nothing: the test
decides what each session shows through its script handle and checks what the code under test typed.

```go
func TestConfirm(t *testing.T) {
	ctx := context.Background()
	svc := wisptest.New(wisptest.Options{})
	s, err := svc.Start(ctx, api.Spec{Name: "deploy", Program: api.Program{Argv: []string{"deploy"}}})
	// ...
	script := svc.Script(s.ID())
	go script.Print("Continue? [y/N] ")

	if err := confirm(ctx, s); err != nil { // the host code under test
		t.Fatal(err)
	}
	if in := script.Inputs(); len(in) != 1 || in[0].Steps[0].Text != "y" {
		t.Fatalf("typed %+v", in)
	}
}
```

The fake validates requests, resolves references, returns the documented error codes, evaluates waits against the
scripted screen, and serves every stream kind in memory. `svc.As(principal)` authorizes like the manager: with
`Options.Authorizer`, or without one by the tokens and roles of package `access`, including locked sessions and groups,
assistant tokens, the assistants' pause, group policy reductions, topic limits, and boxes. `svc.Principals()` lists the
principals views were made for, so a test can check what a transport passed on. From the output it follows the terminal
modes (alternate screen, cursor keys, mouse, focus events, bracketed paste) and sends mode frames when they change, and
it follows the shell's OSC 133 marks for `Shell.State`, `PromptSeq`, and the prompt guard (`Require.Prompt`). Attach
streams with `AttachOptions.Input` get typed input under the same recording rules as on the manager, with typed frames
for suspected secrets and unechoed lines, and bridge feeds place their marks as a client's. Output passes the same
filters as on the manager (clipboard operations by the session's policy, `FilterQueries`, `FilterStrict`), input a
group display marks as its own follows the group's `GroupPolicy.Type`, and `GroupSpec.IfExists` keep is create-only.
Recording paths follow the manager's rules (E5) with `Options.RecordDir` and `Options.AllowOutsideDir`, though the fake
writes no files. A conformance test in package `wisptest` runs the same scenarios against the fake and a real
in-process manager, bridges, the prompt guard, recording secrets and paths, display policies, filters, and create-only
groups included. The fake does not model the unseen time of boxes, topic call timeouts, the bounded
topic and attach queues (so it never drops frames for a slow reader), command records from the shell's marks, or a
history of events: an events stream resumes (`EventFilter.Since`) only from the latest cursor, and any other cursor
gets a resync and a fresh snapshot.

## E16. Holder executable

Holders run the host's binary by default. `HolderConfig.Executable` names a different binary, and a self-upgrade moves
that setting to the upgraded binary. Without `Executable`, new holders keep starting when the host's binary is deleted
or replaced while the manager runs (an update, a cache cleanup, a `go test` binary removed at the end): on Linux the
manager runs them from a descriptor of its own binary, opened when it takes the realm; on macOS from a hard link to
the binary in the realm's runtime directory, or a private copy there when the binary lies on another volume. On
Windows a running binary cannot be deleted; an update that renames it aside and puts a new file at its path makes new
holders start from the new file. After `UpgradeHolders`, new holders run the upgraded binary, pinned the same way, so
deleting it later does not stop them either; a manager started again (a re-exec, the next manager of the realm) pins
its own binary when it takes the realm. A pin is released only once no holder start still uses it; on macOS its file
stays while a holder runs from it, since that holder upgrades from that file. Holders report the binary they run
from, and when a manager has adopted every holder of the realm, or an upgrade moved them all, it removes the pinned
binaries (links or copies) that
neither new holders nor any running holder use; while a holder from before this report runs, it keeps them all. A named
`Executable` is always started from its path. A holder whose realm directory is deleted (a test's temporary realm, an uninstalled
host) stops its program and exits once no manager has connected for `HolderConfig.Orphan` (10 minutes by default),
the same limit after which the holder of an ended session exits. A large host binary runs every package's `init` in each holder, so a host should
measure holder memory with its own binary and, if it is too high, build a small helper that does nothing but run
holders:

```go
// Command myhost-holder runs wisp holders for myhost and nothing else.
package main

import (
	"os"

	"github.com/nmeilick/wisp"
	_ "github.com/nmeilick/wisp/service" // links in the holder role
)

func main() {
	wisp.Main(wisp.WithEnvPrefix("MYHOST_"), wisp.WithVersion(version)) // the same options as the host's main
	os.Exit(2) // started for anything but a holder
}
```

## E17. Signals of in-process programs

Programs a holder starts get the default action for hang-up, interrupt, quit, terminate, broken pipe, and the job-control
signals, even when the host started with them ignored (under `nohup`, or as a script's background job): the holder
handles them, so they reset when it starts a program. A host that runs programs in its own process through `session` or
`pty` keeps its signals untouched, and its programs inherit what it ignores. A Go host started with SIGHUP or SIGINT
ignored keeps them ignored unless `signal.Notify` handles them while it starts programs (`signal.Stop` and
`signal.Reset` bring the ignore back); without that, a stop's hang-up and a typed Ctrl-C do not reach its programs.

## E18. Third-party notices

The terminal engine in package `vt` is translated from Ghostty, the Zig standard library, and the uucode Unicode tables,
whose licenses travel with every binary that contains it: MIT licenses for those three and for the UTF-8 decoder uucode
uses, and the Unicode License V3 for the Unicode data in its tables. `vt.Notices()` returns those notices as one text, embedded
at build time, so a host writes it next to its binary or shows it in an about screen without copying files from the
module:

```go
if err := os.WriteFile(filepath.Join(dist, "THIRD_PARTY_NOTICES.txt"), []byte(vt.Notices()), 0o644); err != nil {
	return err
}
```
