# wisp wire API, version 1

Status: reference for the implemented API v1 (2026-12-08). The Go types in package `api` are the source of truth; this
document describes the JSON they produce and the rules around them. Where the two disagree, the types win and this
document is fixed.

## 1. Conventions

### 1.1 Transports

- Clients talk only to the manager. The API is HTTP/1.1 with keep-alive (no HTTP/2) on a local socket (a named pipe on
  Windows) and, when turned on, on TCP with TLS 1.3. Network listeners use TLS by default unless they listen on a
  loopback address; an operator can turn TLS on or off explicitly. Streams are WebSockets (RFC 6455, fragmented messages
  supported) with the subprotocol `wisp.v1`; a stream request without a WebSocket upgrade or without that subprotocol
  fails with `bad_request`.
- A host may carry streams over its own byte pipe (an SSH channel, a gateway connection). There the first frame from the
  client is `open` (section 7.2), and frames are length-delimited by the pipe's own message framing.
- Request bodies are JSON (`Content-Type: application/json`), at most `max_request_bytes` (1 MiB by default). Headers are
  at most 16 KiB. An empty body counts as `{}`; a non-empty body with another content type fails with `bad_request`.
  Routes that take a body take no query parameters.
- A path the server does not serve, or a known path with a method it does not serve, fails with `no_route` (404).

### 1.2 JSON

- Members are `snake_case`. Unknown request members, duplicate member names, invalid UTF-8, and trailing data fail with
  `bad_request` and `field` set to the dotted path of the offending member, such as `steps[2].keys[0]` or
  `any[1].regex`. Unknown query parameters fail the same way.
- Every zero value means "the default": an absent member, `false`, `0`, `""`, and `[]` all mean the same as leaving the
  member out, unless a member's description says otherwise. A few members need a distinct "unset" and are nullable
  (marked `?` below: `hidden_input` and `alt_screen` in guards, `alt_screen` in conditions, `require.input_seq`,
  `attach.from`, the `hidden_input` of screens, the `hidden_input` and `tty` of mode frames and the session object,
  `last_exit`, `exit.code`, and the `exit` of command records and `command` frames); for those, absent and `null` mean unset and `0` or `false` is a real value.
- Responses leave out members with zero values unless the table shows them as always present. Clients treat a missing
  member as its zero value.
- Identities are strings: session IDs `_s…`, instance IDs `_i…`, client IDs `_c…` (an underscore, a kind letter, and 16
  characters of lowercase base32, 80 random bits). Per-session counters (seqs, offsets, record numbers) are integers.
- Durations are non-negative integer milliseconds in members ending in `_ms`. Points in time are RFC 3339 strings in
  UTC, such as `"2026-12-08T10:30:00.123456Z"`.
- Colors are `"#rrggbb"` strings, palette indexes 0 to 255 as integers, or absent for the terminal's default color.

### 1.3 Names and references

- A name (session, member, group, alert, token label, extension) is 1 to 64 bytes: an ASCII letter or digit, then
  letters, digits, `.`, `_`, or `-`, and not all digits.
- A group member's session name is `GROUP/MEMBER`.
- Meta keys are 1 to 64 bytes of letters, digits, and `. _ - : /`; values are UTF-8 of at most 4096 bytes; at most 64
  pairs per session.
- A session reference (`{ref}` below) is resolved once per request, in this order:
  1. An ID names that session, running or ended, for as long as the server keeps it.
  2. Digits without a leading zero name the session with that short number. Numbers start at 1 per server instance and
     are reused only after their session is removed.
  3. A name or `GROUP/MEMBER` names the running session with that name, else the most recently ended one.
- Names are unique among the sessions a server keeps. A session that takes a name (a start, a rename) takes it from an
  ended session that holds it: that one keeps its ID, number, screen, and history, and its `name` becomes empty (a
  group member keeps `group` and `member`). A server that adopts or restores sessions an earlier one left gives a name
  held twice to the running session, else to the one that ended last.
- In paths, `GROUP/MEMBER` is written as `/v1/groups/{group}/members/{member}`, never as `dev%2Fdb`; both forms name the
  same session, so `{S}` below stands for `/v1/sessions/{ref}` or `/v1/groups/{group}/members/{member}`.

### 1.4 Versioning and features

- `/v1` is the major version. Responses and server frames only gain members, frame types, and enum values; clients ignore
  what they do not know, and treat an unknown error code by its class (an unknown class as `internal`).
- Requests are strict. A request member added after the first release is listed in discovery's `features` before a client
  may send it. Plain feature names name a capability; dotted names (such as `acquire.colors`) name single request
  members added later. The feature names (`api.Feature*`) are:

  | Feature | Covers |
  | --- | --- |
  | `locks` | `lock` in specs and group specs, the token resources, and roles |
  | `network` | TCP listeners with TLS |
  | `bridge` | the `bridge` transport and the feed stream |
  | `events` | the events stream |
  | `groups` | the group resources and the topics stream |
  | `recording` | file recordings in the `cast` format |
  | `trace` | file recordings in the `trace` format |
  | `over` | boxes (`over` in specs) and the `no_boxes` guard |
  | `extensions` | `extensions` in group specs |
  | `self` | `policy.self_meta` and the self endpoint |
  | `hidden` | hidden-input conditions and guards; missing on Windows ConPTY |
  | `persist` | ended sessions and recordings kept across restarts; listed only when persistence is on |
  | `assistant` | `assistant` in batches and tokens, `policy.assistant`, `paused` and `suggestion` in patches |
  | `acquire.colors` | `colors` in `acquire` frames and attach options |

  Which names a server lists depends on its platform and configuration: the standalone server lists `locks` only when
  it enforces tokens itself, leaves out `self` when the host turned the self endpoint off, and lists `network` when
  it has its network side (the network listeners and the browser login of `wisp daemon run`). Servers before this
  version listed neither `network` nor `trace`, although trace recordings worked.
- New optional frame types go only to clients that list them in `open.frames` or the `frames` query parameter. Discovery
  lists the optional frame types a server can send in `frames`.
- Never changing across versions: the URL major prefix, the error body shape, `GET /v1`, and the stream `end` frame.

## 2. Errors

Every failed request answers with the class's status and this body:

```json
{"error": {"class": "precondition", "code": "guard", "message": "a writer is attached", "guard": "unattended"}}
```

| Member | Type | Meaning |
| --- | --- | --- |
| `class` | string | how to react; one HTTP status per class (table below) |
| `code` | string | the specific failure |
| `message` | string | human-readable text |
| `field` | string | dotted path of the offending request member |
| `guard` | string | the `require` guard that refused |
| `need` | string | the lowest role that would be allowed (only after a valid token with too low a role) |
| `done` | integer | input steps written completely before a batch failed |

| Class | Status | Codes |
| --- | --- | --- |
| `invalid` | 400 | `bad_request` |
| `unauthorized` | 401 | `unauthorized` |
| `forbidden` | 403 | `forbidden`, `refused`, `paused` |
| `not_found` | 404 | `no_session`, `no_group`, `no_alert`, `no_recording`, `no_client`, `no_route`, `no_token` |
| `conflict` | 409 | `exists`, `running`, `ended`, `busy`, `realm_locked`, `failed`, `locked`, `not_locked`, `last_owner` |
| `precondition` | 412 | `guard`, `stale` |
| `too_large` | 413 | `too_large` |
| `limit` | 429 | `limit`, `session_limit`, `viewer_limit`, `bridge_limit`, `alert_limit`, `stream_limit`, `request_limit` |
| `unsupported` | 422 | `unsupported` |
| `unavailable` | 503 | `stopping`, `closed`, `unavailable`, `not_shown` |
| `timeout` | 504 | `stalled`, `timeout` |
| `internal` | 500 | `internal`, `damaged` |

| Code | When |
| --- | --- |
| `bad_request` | malformed JSON, unknown member or parameter, bad value or combination |
| `unauthorized` | no valid credential for the object; on token-only listeners also a nonexistent object, so existence never leaks; also a malformed token, more than 16 tokens in one request, or an `Authorization` scheme other than `Bearer` |
| `forbidden` | a valid token's role is too low (`need` set), or no role grants the action (spawn, record.file, group.define); a `Host` or `Origin` header the listener does not serve; a meta key outside `policy.self_meta` on the self endpoint |
| `refused` | the object's own policy refuses: input to a read-only bridge, renaming a group member, raising a group policy, starting a listed member against the group's `start: none`; the host's `VerifyBinary` hook refusing the binary of a holder upgrade; locking a group member, bridge, or leased session later; breaking the lock of a group member |
| `paused` | a person paused the session's assistants (section 6.8), and the principal may read the session but not type into it |
| `no_session`, `no_group`, `no_alert`, `no_client` | the reference names nothing |
| `no_recording` | mark, rotate, or stop without an active recording |
| `no_route` | no such resource or stream |
| `no_token` | no token has the label |
| `exists` | a running session, a group, an alert, or a token already has the name or label; a recording path inside the recording directory names an existing file; `if_exists:"keep"` found a session without the spec's lock; a `PUT` with `lock` on an existing open group |
| `running` | the program still runs (remove without `force`, respawn, delete a group whose member runs) |
| `ended` | the program has ended (input, resize, acquire, start recording, open a feed, show a box over it), or its holder died (state `lost`) |
| `busy` | another writer is attached (attach as writer without `force`), another feed is connected, a batch runs, a recording runs, a session with the name is starting, a group is being updated or deleted, a shutdown with `if_idle` while sessions run or streams are open |
| `failed` | a topic call's handler answered with a failure |
| `guard` | a `require` guard refused; `guard` names it |
| `stale` | `require.input_seq` or a seq the request refers to is no longer current |
| `too_large` | body, frame, or answer over its byte limit |
| `limit` | a queue, concurrency slot, or memory budget is exhausted; a session has 16 boxes; a group retains its maximum of topics; a client of the token socket presented too many wrong tokens (section 3.2) |
| `session_limit`, `viewer_limit`, `bridge_limit` | the configured maximum of sessions, attach streams (per session or per server), or bridges is reached |
| `alert_limit`, `stream_limit`, `request_limit` | a session's alerts, a principal's open streams (256 by default), or its requests in flight (64 by default) are at their maximum |
| `realm_locked` | another manager holds the realm (starting a second manager) |
| `locked` | the session is locked already (`PUT {S}/lock`) |
| `not_locked` | the session or group is open, so it has no tokens to add, and break-lock does not apply |
| `last_owner` | removing the last unexpired `own` token of a lock; unlock instead |
| `unsupported` | platform, transport, format, or feature not available (hidden input on Windows ConPTY, respawn of a bridge, a feed on a session that is not a bridge, patch or respawn of a restored session, session upgrades without holders, an optional operation the service does not implement) |
| `stopping` | the server is shutting down |
| `closed` | an in-process server was shut down for good (Go API only: over HTTP the same server answers `stopping`, since a successor may adopt its sessions) |
| `unavailable` | the session's holder is not reachable right now (the manager is reconnecting to it, or it is upgrading); a client found no manager for the realm |
| `not_shown` | a topic call has nobody to answer it: no display holds the keyboard, the keyboard moved, or the last controller left |
| `stalled` | the program or bridge did not read input for 5 s |
| `timeout` | a topic call got no reply in time |
| `internal`, `damaged` | a server-side failure; a saved or handed-over session that failed validation |

In Go, codes and classes are sentinel errors: `errors.Is(err, api.CodeNoSession)` and `errors.Is(err, api.ClassLimit)`
match an `*api.Error` with that code or class.

On streams, a failed client frame comes back as an `error` frame and the stream stays open; a stream that cannot open
fails as a plain HTTP error before the upgrade (or with `end{reason:"error"}` on a raw pipe).

## 3. Authorization

### 3.1 Credentials on the wire

- Tokens travel as `Authorization: Bearer <token>`; a request that needs several repeats `Wisp-Token: <token>` headers.
  On WebSockets from browsers, which cannot set headers, the credential travels in `Sec-WebSocket-Protocol`
  (`wisp.v1, auth.<credential>`), so every stream is authorized before the upgrade. Tokens never appear in URLs. A
  request presents at most 16 tokens; another `Authorization` scheme, more tokens, or a malformed token fails with
  `unauthorized`.
- Tokens wisp generates are `wtk_` plus 52 lowercase base32 characters (256 bits). Any other visible-ASCII string of 1
  to 512 bytes is accepted as a human-chosen token; a string that starts with `wtk_` but is malformed is rejected.
  Clients generate the tokens they put into specs, so no answer ever carries a secret.
- A program started with `policy.self_meta` finds its self credential, a generated token, in the environment variable
  `WISP_SELF` (the prefix follows the server's environment prefix). It presents it as a bearer token to `/v1/self` on
  the local socket. With holders, the credential is derived from the realm's key, so it stays valid when a new manager
  adopts the session; in-process sessions get a random one.
- A network listener also accepts basic auth: a user and password from its password file, or, when the operator allows
  it, a token as the password (the user name is then ignored). A verified TLS client certificate counts as well. A
  request authenticated by a password, a browser login, or a client certificate acts with the daemon token's authority
  (section 3.2): role `own` on open sessions and starting programs. Locked objects still need their own tokens, and
  shutdown and break-lock stay with the local socket.
- Browser login on a network listener (`wisp web`): the server writes a page with a single-use code (valid for one
  minute) into a 0600 file in a private directory and opens it, so the code never appears in a URL or a command line.
  Through the local socket, `POST /v1/daemon/login` hands out such a code; the standalone server then opens a login
  listener on a free port of `127.0.0.1` (without TLS, since it is loopback) on first use.
  The page posts the code to `POST /v1/login` (form field `code`). The answer, on the listener's own origin, leaves a
  login credential (`wlg_` plus 43 base64url characters, 256 bits) in the tab's session storage under
  `wisp-web-token` and replaces itself with the web UI; no cookie is set. The web UI sends the credential like a token:
  `Authorization: Bearer` on requests and `auth.<credential>` on streams. Browsers keep session storage per tab and
  per scheme, host, and port, and never send it on their own, so a server of another user on another port of the same
  host never receives it. The server takes login credentials out of the presented tokens before the authorizer sees
  them. A login lasts 12 hours by default and ends on `POST /v1/logout` (with the credential) or when the listener
  closes. Origin checks apply to logout and every API request; the login itself comes from a local file
  (`Origin: null`) and is protected by the code. The web UI's static files are served without a credential, since a
  page load cannot carry the header, except on listeners that offer basic auth, which ask for it.
- `POST /v1/login` and `POST /v1/logout` exist only on network listeners and answer in plain text or HTML, not with the
  error body: a login answers 200 with the page that stores the credential, 401 for an unknown, used, or expired code,
  400 for a malformed form, and 403 for a foreign `Origin`; a logout answers 204 and ends every login whose credential
  the request presents; both answer 405 to other methods.

### 3.2 Principals, roles, and actions

The listener a connection reached decides its principal kind; discovery's `listener` reports it.

| Listener | Principal | Without a token |
| --- | --- | --- |
| `ambient` | `local` | may use open sessions, start programs, shut down; locked objects need their tokens |
| `token` | `remote` | nothing; the daemon token reaches open sessions with its role and, with role `own`, may start programs |
| `host` | `host` | whatever the embedding program's authorizer decides |

The token listeners are the token socket, network listeners, and the browser login's listener. With the standalone
server's authorizer (package `access`), a `host` principal counts as ambient, like `local`. A program's self credential
makes a fourth principal kind, `self`, which reaches only its own session's self endpoint; a request without any
credential the listener accepts is anonymous and may only use discovery.

Roles include the ones before them: `watch` < `suggest` < `operate` < `own`. Every operation maps to one action, and
some operations need several:

| Action | Lowest role | Operations |
| --- | --- | --- |
| `discover` | anyone | `GET /v1` |
| `status` | watch | seeing a session in lists and events, resolving a reference, `GET {S}`, `GET {S}/clients`, seeing a group (`GET /v1/groups`, `GET /v1/groups/{g}`) |
| `read` | watch | screen, wait, commands, alerts list, recording status, event payloads, viewer and preview attach, live recording, the session under a new box |
| `topic` | suggest | topics stream as display or observer |
| `meta` | suggest | setting or deleting a meta key the owner allows (per key), in a patch or a respawn |
| `suggest` | suggest | proposing input for a session (`PATCH {S}` with `suggestion`) |
| `input` | operate | input batches, the feed stream of a bridge; the base of `input.person` |
| `input.person` | operate | input that counts as a person's (batches without `assistant`, writer attach, `acquire` and input frames) and pausing or resuming assistants; never granted to a token marked as an assistant's |
| `resize` | operate | `POST {S}/resize`, `resize` frames of a writer |
| `stop` | operate | `POST {S}/stop`, opening a lease stream or an end-on-close attach, replacing a session with `if_exists:"replace"` (with `remove`) |
| `respawn` | operate | respawn with the same program |
| `alert` | operate | adding, replacing, and removing alerts |
| `record` | operate | starting, marking, rotating, and stopping a recording; `mark` frames on attach streams |
| `record.stop` | own | while the server has a recording policy: stopping a recording, or starting one with `until` or `max_ms` |
| `ack` | operate | `POST {S}/ack`, the attention flag in a patch, and pausing or resuming assistants (with `input.person`) |
| `control` | operate | topics as controller or as the keyboard display, `PUT /v1/groups/{g}`, `PATCH /v1/groups/{g}/policy`, starting a declared group's listed member with its listed program |
| `rename` | own | renaming a session |
| `remove` | own | removing a session, deleting a group, a group `PUT` that drops members, replacing a session |
| `detach` | own | detaching another client |
| `tokens` | own | listing, adding, and removing tokens; locking later and unlocking; a `PUT` with `lock` on a locked group |
| `daemon.read` | none | `GET /v1/daemon` |
| `daemon.admin` | none | shutdown, upgrade, daemon tokens, browser login codes |
| `break_lock` | none | removing a locked session without its token (`DELETE {S}?break_lock=true`) |
| `spawn` | none | starting a program the session or group was not set up to run: `POST /v1/sessions`, respawn with a new program, a group member with a new command, a box |
| `record.file` | none | writing a recording into a file on the server (a recording with a `path` outside the recording directory, where the server allows that at all, and only for the host's own code, users the host identified, and same-user local clients: remote ones record only inside the directory) |
| `group.define` | none | changing a group's members' commands, extensions, or raising its policy |
| `self` | self credential | `GET /v1/self`, `PATCH /v1/self` |

"None" means no token role grants the action: it needs the ambient socket, a daemon token with role `own`, or the host's
authorizer.
`daemon.admin` and `break_lock` need the ambient socket even then. On a locked object, the actions no role grants also
need one of its `own` tokens. A 401 never reveals whether an object exists; a 403 with `need` comes only after a valid
token.

The standalone server's rules (package `access`):

- A session or group is open or locked. A session in a locked group uses the group's tokens; a group member cannot be
  locked on its own. Groups lock only at creation (`lock` in the `PUT` that creates them); a `PUT` with `lock` on an
  existing open group fails with `exists`, and on a locked group it needs one of its `own` tokens and leaves the tokens
  as they are. A start with `if_exists:"keep"` and `lock` succeeds only when the running session accepts one of the
  spec's `own` tokens, so a look-alike is never mistaken for one's own session.
- A session locks later with `PUT {S}/lock`: every stream on it that the new tokens did not open ends with `revoked`,
  and its recording and alerts are removed, since nobody can tell who set them up. Leased sessions, bridges, and group
  members cannot be locked this way (`refused`), and a session that is locked already fails with `locked`.
  `DELETE {S}/lock` unlocks with an `own` token; a group member stays under its group's lock (`refused`), and an open
  session fails with `not_locked`.
- On the ambient socket, a keyless list, status, or events stream shows a locked session only as `{id, number, name,
  group, member, locked, created}` (in events, an `upsert` with empty `sections`, sent again only when the name
  changes); on token-only listeners it does not appear at all.
- Break-lock (`DELETE {S}?break_lock=true`) is for the server's own user who lost a session's tokens: it stops and
  removes the session without showing its content, logs it without the session's name, and events streams that showed
  the session get `gone{reason:"lock_broken"}`. It needs the ambient socket; a group member fails with `refused` and
  an open session with `not_locked`.
- A token with `ttl_ms` stops counting when it expires; removing a token or its expiry ends the streams it opened with
  `revoked`. The last unexpired `own` token cannot be removed.
- Only generated tokens (`wtk_` plus 256 random bits) are accepted in locks and token requests, unless the server
  was configured for weak tokens (`service.Config.WeakTokens`): a human-chosen secret behind a fast hash can be guessed.
  Other secrets fail with `bad_request`.
- On the token socket, every request that presents a token the server never had counts toward a backoff of its client,
  the peer's user: after three such requests, the client waits a second, doubling with each further one up to a
  minute, before it may present tokens again (`limit`). The count is forgotten ten minutes after the last one. A token
  that expired or was removed does not count, and a valid token does not reset the count.
- A network listener refuses a request when any of its tokens is wrong, and counts every wrong password or token
  toward a backoff of the client's address (an IPv4 address or an IPv6 /64): the first five failures are free, and
  each further one makes the client wait a second, doubling up to a minute; the count is forgotten 15 minutes after
  the last one. That refusal is a 429 (`limit`) with `Retry-After`, with the error body on API paths and plain text
  elsewhere.
- Tokens below `operate` (that is, `suggest`) may set or delete only the meta keys their lock's `suggest_meta` lists (a
  key, or a prefix ending in `.`); without a list, the keys under `suggest.`. A `suggest` daemon token on an open
  session gets the keys under `suggest.` too. `operate` and `own` set any key.
- The server keeps only SHA-256 hashes of the secrets, in memory and in a 0600 file in the realm's state directory, so
  locks survive a manager restart. A same-user process outside a sandbox can read that file or debug the server; locks
  protect against what reaches the server only through its API (architecture section 8).
- The token-only endpoint (`token.sock` next to the manager's socket, or a named pipe on Windows) serves the same API
  to sandboxed programs: a peer's identity counts for nothing there. Give a sandbox that endpoint, never the runtime
  directory.

## 4. Resources

`{S}` is a session path (section 1.3). Requests marked "body" take a JSON object; "query" members map one to one to the
Go type's JSON members (booleans as `true`/`false`, lists as repeated parameters, meta filters as `meta.KEY=VALUE`); a
single member given twice fails with `bad_request`. Stream URLs also take `frames` (section 1.4).

| Method and path | Request | Answer |
| --- | --- | --- |
| `GET /v1` | | 200 Discovery (4.1) |
| `GET /v1/daemon` | | 200 DaemonInfo (4.1) |
| `POST /v1/daemon/shutdown` | body `{"if_idle"?: bool, "stop"?: bool}` | 204; `if_idle` refuses with `busy` while a session runs or a stream is open; `stop` ends every session, while without it holders keep theirs for the next manager |
| `POST /v1/daemon/upgrade` | no body | 200 `{"upgrades": [{"id", "from", "to", "method", "fallback", "error", "duration_ms"}]}`: every running holder moves to the binary new holders start from (as updated in place), stopping at the first that fails or falls back to its old binary; holder backend on Linux and macOS only, else `unsupported` |
| `GET /v1/daemon/tokens`, `POST /v1/daemon/tokens`, `DELETE /v1/daemon/tokens/{label}` | POST: body TokenSpec | feature `locks`; ambient socket only; 200 `{"tokens": [TokenInfo]}`, 201 TokenInfo, 204 |
| `POST /v1/daemon/login` | no body | ambient socket only; 200 `{"code", "expires", "url"}`: a single-use browser login for the network listener, posted to `url` as the form field `code`; `unsupported` when the server opens no login listener |
| `POST /v1/login`, `POST /v1/logout` | form field `code`; the login credential | network listeners only, plain-text answers (section 3.1) |
| `GET /v1/sessions` | query Filter: `match`, `group`, `state`, `meta.K` | 200 `{"sessions": [Session]}` ordered by number |
| `POST /v1/sessions` | body Spec (4.2) | 201 Session; 200 Session when `if_exists:"keep"` found one |
| `GET {S}` | | 200 Session (section 5) |
| `PATCH {S}` | body SessionPatch (4.3), `Content-Type: application/merge-patch+json` or `application/json` | 200 Session |
| `DELETE {S}` | query `force`, `break_lock` | 204 |
| `POST {S}/input` | body Batch (6.3) | 200 `{"input_seq", "seq"}` |
| `POST {S}/wait` | body Until (6.2) | 200 WaitResult (6.2); closing the connection cancels |
| `POST {S}/resize` | body `{"cols", "rows"}` | 204 |
| `POST {S}/stop` | body StopOptions (4.4) | 204 once the program has ended |
| `POST {S}/respawn` | body RespawnOptions (4.4) | 200 Session |
| `POST {S}/ack` | body Ack (4.3) | 200 Session |
| `GET {S}/screen` | query ViewSpec (6.1); `region=row,col,rows,cols` | 200 Screen (6.1) |
| `GET {S}/commands` | query `last`, `after` | 200 `{"commands": [Command]}` oldest first (6.5) |
| `GET {S}/alerts` | | 200 `{"alerts": [Alert]}` |
| `PUT {S}/alerts/{name}` | body Alert (6.4); `name` may be left out | 204; adds or replaces |
| `DELETE {S}/alerts/{name}` | | 204 |
| `GET {S}/recording` | | 200 Recording (6.6) |
| `PUT {S}/recording` | body RecordingSpec (6.6) | 201 Recording; the only way to start one on a running session |
| `POST {S}/recording/mark` | body `{"label"}` | 204 |
| `POST {S}/recording/rotate` | no body or `{}` | 200 Recording with `previous` |
| `DELETE {S}/recording` | | 200 Recording with `reason` |
| `GET {S}/clients` | | 200 `{"clients": [ClientInfo]}` |
| `DELETE {S}/clients/{id}` | | 204; the client's stream ends with `detached` |
| `GET {S}/tokens`, `POST {S}/tokens`, `DELETE {S}/tokens/{label}` | POST: body TokenSpec | feature `locks`; 200 `{"tokens": [TokenInfo]}` (empty for an open session), 201 TokenInfo (`not_locked` on an open session), 204; a group member's are its group's |
| `PUT {S}/lock`, `DELETE {S}/lock` | PUT: body LockSpec | feature `locks`; 200 Session; lock later and unlock (section 3.2) |
| `GET /v1/groups` | | 200 `{"groups": [GroupInfo]}` |
| `GET /v1/groups/{g}` | | 200 GroupInfo (6.7) |
| `PUT /v1/groups/{g}` | body GroupSpec (6.7) | 200 GroupInfo (201 when created) |
| `PATCH /v1/groups/{g}/policy` | body GroupPolicy (6.7): only the fields to lower | 200 GroupInfo; `refused` when a field would raise the policy |
| `DELETE /v1/groups/{g}` | query `force` | 204 |
| `GET /v1/self` | self credential | feature `self`; 200 Session of the caller's own session; served on the ambient socket and, for self principals, on host listeners; `no_route` elsewhere |
| `PATCH /v1/self` | self credential; body SelfPatch `{"meta"?, "attention"?}` | feature `self`; 200 Session; every meta key must be in the session's `policy.self_meta` (else `forbidden`) |
| WS `{S}/attach` | query AttachOptions (7.4) | attach stream |
| WS `{S}/recording/live` | query AttachOptions | attach stream with `role=preview`, `timestamps=true`, `on_slow=retain` as defaults |
| WS `{S}/feed` | query FeedOptions | feed stream (7.5), bridge sessions |
| WS `{S}/lease` | query LeaseOptions | lease stream (7.6) |
| WS `/v1/events` | query EventFilter (7.7) | events stream |
| WS `/v1/groups/{g}/topics` | query TopicOptions (7.8) | topics stream |

In Go, a service that implements `wisp.Creator` reports whether `POST /v1/sessions` created a session and whether
`PUT /v1/groups/{g}` created the group, which decides between 201 and 200; the remote client reports the same from the
status. The other optional operations a service may implement are `wisp.Shutdowner` (shutdown),
`wisp.SessionUpgrader` (upgrade), `wisp.Selfer` (the self endpoint), `wisp.TokenKeeper` (session tokens), `wisp.Locker`
(lock later and unlock), `wisp.DaemonTokenKeeper` (daemon tokens), `wisp.LoginIssuer` (browser login codes), and
`wisp.PolicyReducer` (lowering a group's policy); without them the server answers `unsupported`.

### 4.1 Discovery and diagnostics

Discovery (`GET /v1`, served on every listener without a token):

| Member | Type | Meaning |
| --- | --- | --- |
| `product` | string | `"wisp"` |
| `version` | string | server release |
| `api` | string | `"v1"` |
| `instance` | ID `_i…` | created at a clean start, kept across adoptions and upgrades; a new instance voids every earlier ID, number, and cursor |
| `listener` | string | `ambient`, `token`, or `host` |
| `features` | [string] | section 1.4 |
| `frames` | [string] | optional frame types the server can send (`command`, `typed`, `gap`); absent when there are none |
| `limits` | Limits | below |

Limits (`api.Limits`; every member is always present, and `api.DefaultLimits` gives the defaults):

| Member | Default | Bounds |
| --- | --- | --- |
| `max_cols`, `max_rows` | 1000 | terminal width and height; never above `api.MaxCols` and `api.MaxRows` (1000) |
| `max_scrollback` | 1 GiB | scrollback bytes per session |
| `max_request_bytes` | 1 MiB | one JSON request body |
| `max_frame_bytes` | 1 MiB | one stream frame, text or binary |
| `max_screen_bytes` | 16 MiB − 1 | one screen answer; larger views are cut |
| `max_wait_ms` | 600000 | a wait's timeout (also its default), a stop's grace, a topic call's timeout |
| `max_steps` | 1024 | steps in one input batch |
| `max_sleep_ms` | 1000 | one sleep step |
| `max_sleep_total_ms` | 2000 | all sleep steps of one batch |
| `max_conditions` | 64 | conditions in a wait's `any` |
| `max_match_bytes` | 4096 | text and regex patterns, typed text |
| `max_alerts` | 32 | alerts per session |
| `max_args` | 4096 | argv entries and env entries, each |
| `max_meta_keys` | 64 | meta pairs per session or request |
| `max_members` | 256 | member specs per group |
| `max_lifetime_ms` | 365 days | an idle or lifetime limit, a feed's grace |
| `max_recording_ms` | 1 day | a recording's `max_ms` |
| `max_topic_data` | 256 KiB | the data of one topic message |

Fixed limits, the same on every server: names 64 bytes, topics 128 bytes, labels 256 bytes, meta keys 64 bytes, meta
values 4096 bytes, 8 clauses per `all`, foreground names 256 bytes, the paste of a prompt-guarded batch 4096 bytes, 32
entries in a `frames` list, and 16 tokens of 1 to 512 bytes per request.

DaemonInfo (`GET /v1/daemon`): `pid`, `started`, `version`, `instance`, `epoch` (manager generation, grows with every
adoption), `sessions` (`pending`, `running`, `ended`, `lost`), `streams` (`attach`, `feed`, `lease`, `events`, `topics`,
`requests`), `memory` (`budget`, absent when unlimited; `used`; `trimmed`, the sessions whose scrollback the budget
lowered; `processes`), `stopping`. `processes` breaks `used` down by process, the manager first: `session` (empty for
the manager), `pid`, `resident`, `go_heap`, `go_total`, and `engine` (holders only), all in bytes, and `fds`, the
open file descriptors (Linux only). Holders of older versions report `pid` and `fds` as 0.

### 4.2 Spec (`POST /v1/sessions`)

| Member | Type | Default | Meaning |
| --- | --- | --- | --- |
| `name` | name | none | the session's name |
| `if_exists` | string | `fail` | when a running session has the name: `fail` (exists), `keep` (return it), `replace` (stop and remove it, ended_by `replace`), `suffix` (append `-2`, `-3`, …); an ended session with the name gives it up (1.3) |
| `group`, `member` | names | | join a group: both are required, the name becomes `GROUP/MEMBER`, and `name` must be empty |
| `meta` | {string: string} | | caller metadata |
| `transport` | string | `pty` | `pty` runs `program`; `bridge` takes bytes from the feed stream |
| `program.argv` | [string] | | required for `pty`; display only for `bridge` |
| `program.env` | [string] | | `NAME=value` entries; `TERM` is always wisp's |
| `program.inherit_env` | bool | false | start from the server's environment, `env` on top |
| `program.dir` | string | server's | working directory |
| `read_only` | bool | false | bridge only: no input or resizes reach the feed |
| `cols`, `rows` | int | 120, 40 | terminal size, 1 to `max_cols`/`max_rows` |
| `scrollback` | int | server's | history bytes, at most `max_scrollback` |
| `colors` | `{"fg","bg"}` | the server's, `#dcd7ba` on `#1f1f28` | default colors the terminal reports to the program's color queries (OSC 10, 11, 12), both `"#rrggbb"`; they win over a writer's (`acquire`) |
| `lease` | bool | false | the session lives only while an end-on-close stream holds it; it ends unless one opens within 5 s (state `pending` until then) |
| `lock` | `{"tokens": [TokenSpec], "suggest_meta"?: [key or prefix.]}` | | feature `locks`: lock at creation; at least one `own` token, labels unique; not with `lease`, `bridge`, or `group` (a member uses its group's lock) |
| `record` | RecordingSpec | | start a recording before the first byte, exactly as `PUT {S}/recording` would |
| `alerts` | [Alert] | | named persistent conditions, at most `max_alerts` |
| `limits.idle_ms` | duration | none | stop after this long without a viewer or writer (previews do not count), ended_by `idle` |
| `limits.lifetime_ms` | duration | none | stop this long after the program started, ended_by `lifetime` |
| `limits.memory_bytes` | int | server default (1 GiB) | cap on the session's terminal engine memory (screen, scrollback, images), 8 MiB to 16 GiB; past it the engine keeps working and drops what it cannot allocate |
| `policy.clipboard` | string | server's (`strip` unless the host changed it) | `strip` removes the program's clipboard writes (OSC 52) from attach streams; `allow` passes them through |
| `policy.self_meta` | [string] | | feature `self`: give the program a self credential that may set these meta keys and the attention flag |
| `policy.assistant` | object | | feature `assistant`: when assistant input waits for people (section 6.8): `yield` (`writer` default, `typing`, `off`), `quiet_ms` (default 2000, at most 600000), `wait_ms` (default 0: fail at once; at most 600000) |
| `over` | OverSpec | | feature `over`: start as a box over `over.session` (`title`, `backdrop` `frozen`/`live`, `grab` `pause`/`now`/`never`, `unseen_ms`) |

Boxes (feature `over`): a session started with `over` is a box that drawn views show over `over.session`. The box
needs the `spawn` action and `read` on the session underneath. It takes no `group`, `lease`, or `limits`, and a
read-only bridge cannot be a box; a session has at most 16 boxes over it, running or starting (`limit`); no box is
shown over a box (`bad_request`) or over a session that ended (`ended`). `grab` defaults to `pause` and `backdrop` to
`frozen`; with `grab: "never"` the box takes no keyboard and has no backdrop. `unseen_ms` (1 ms to a day) stops the box
(ended_by `unseen`) unless it was held by then, or shown for `grab: "never"`. A box counts as shown once a viewer or
writer attaches to it (previews do not count) and as held once a client holds its writer role; both show in its
`over.under`. When the session underneath ends, its boxes stop (ended_by `under`). Where sessions outlive the manager
(holders), the manager keeps the relation in `boxes.state` in the runtime directory, so a restarted manager knows which
adopted sessions are boxes, and over what.

TokenSpec: `label` (name), `role`, `secret`, `ttl_ms` (zero never expires), `assistant` (feature `assistant`: input with
the token always counts as an assistant's, section 6.8). TokenInfo (answers): `label`, `role`, `created`, `expires`,
`assistant`.

### 4.3 Patch and ack

SessionPatch is a JSON merge patch (RFC 7396): absent members stay, `null` resets.

| Member | Meaning |
| --- | --- |
| `name` | rename (action `rename`); `""` or `null` removes the name; group members are refused; a name a running session has fails with `exists` |
| `meta` | `{key: value}` sets, `{key: null}` deletes |
| `attention` | the attention flag text; `""` or `null` clears it |
| `paused` | feature `assistant`: `true` pauses the session's assistants, `false` or `null` resumes them (actions `ack` and `input.person`; section 6.8) |
| `suggestion` | feature `assistant`: an assistant's input proposal `{"text", "note"?, "by"?}`; `null` withdraws it (action `suggest`; section 6.8) |

Ack marks attention counters as seen: `seq`, `bells`, `notifications`, `hit`, each "up to this value"; a zero or absent
member acknowledges the current value, so `{}` acknowledges everything.

### 4.4 Stop, respawn, remove

- StopOptions: `grace_ms` (default 2000, at most `max_wait_ms`: time after the hang-up, SIGHUP then SIGTERM, or the
  console close on Windows, before the program tree is killed), `kill` (kill at once; takes no `grace_ms`). Stopping an
  ended session succeeds and does nothing. A bridge is stopped through its feed: the feed gets a `stop` frame, after
  the grace one with `force:true`, and after another grace the bridge ends on its own.
- RespawnOptions: `program` (same members as in Spec; empty `argv` keeps the previous argv, absent `env` keeps the
  previous environment, `"env": []` clears it) and `meta` (merged like a patch). Any non-empty `program` member needs
  the `spawn` action. The session keeps its ID, number, name, alerts, and terminal contents. A running session fails
  with `running`, a bridge with `unsupported`.
- `DELETE {S}?force=true` stops a running session before removing it; without `force` it fails with `running`.
- With feature `persist`, ended sessions survive a server restart (package `persist`; it writes to the realm's state
  directory, and is off unless the host or the `[daemon] persist` config key turns it on). A restored session is ended:
  it lists, resolves, and answers status, every view, waits, command records, alerts, and attach streams from its final
  picture, and removing it deletes its file. Input, resize, recordings, and the writer role fail with `ended`, ack
  succeeds and changes nothing, and patch, alert changes, and respawn fail with `unsupported`; start its program as a
  new session instead. The standalone server keeps at most 100 sessions, none that ended more than 30 days ago, and at
  most 64 MiB of files, dropping the oldest first; sessions that are locked when they end are not kept.

### 4.5 In-process and holder-backed sessions

A manager runs its sessions in one of two backends: inside its own process, or each in a holder process of its own.
Every request, frame, and answer in this document is the same for both, apart from these differences:

- Holder-backed sessions outlive the manager. A manager that starts adopts the holders of its realm before it serves
  anything; the instance stays and the epoch grows by one, so IDs, numbers, seqs, and offsets stay valid and only
  events cursors are void. In-process sessions end with the manager, so a restart always starts a new instance.
- `POST /v1/daemon/upgrade` works only with holders on Linux and macOS; everywhere else it fails with `unsupported`.
- Only a holder-backed session can become `lost` (ended_by `lost`): its holder died without reporting an end. The
  manager keeps its last session object and screen, so status and screen views still answer, a wait ends at once with
  outcome `ended`, and stop does nothing; other operations fail with `ended`, and removing it only forgets it.
- While the manager cannot reach a session's holder, for example while it reconnects after the connection dropped or
  while the holder upgrades, requests on the session may fail with `unavailable`; retry them.
- A self credential, a session's lock (as hashes), its suggestion, and the box relation (in `boxes.state`) survive a
  manager restart only with holders, since in-process sessions do not survive it at all.

## 5. The session object

`GET {S}`, lists, and starts answer with the full object. Its members are facts that change only when something happens;
clients derive idle time from the timestamps. The object is grouped into sections; events name the sections that changed.

```json
{
  "id": "_sk3m9q2x7a4b5c6d", "number": 3, "name": "build", "created": "2026-12-08T10:30:00Z",
  "process":   {"state": "running", "transport": "pty", "pid": 4242, "argv": ["make"], "dir": "/src",
                "started": "2026-12-08T10:30:00Z", "foreground": {"pgid": 4250, "name": "cc"},
                "tty": {"canonical": true, "echo": true}},
  "terminal":  {"cols": 120, "rows": 40, "title": "make", "modes": {}, "history": 812},
  "activity":  {"seq": 931, "start_seq": 1, "input_seq": 4, "resize_seq": 0, "offset": 182044,
                "last_output": "…", "last_text": "…", "last_change": "…", "last_input": "…"},
  "attention": {"bells": 0, "notifications": 0, "seen": {"seq": 900, "bells": 0, "notifications": 0, "hit": 0}},
  "recording": {"active": false},
  "shell":     {"state": "running", "prompt_seq": 4, "commands": 3, "last_exit": 0},
  "policy":    {},
  "clients":   {"viewers": 1, "previews": 0, "leases": 0, "feeds": 0},
  "over":      {}
}
```

| Section | Member | Type | Meaning |
| --- | --- | --- | --- |
| top | `id` | ID | always present |
| | `number` | int | short per-instance number |
| | `name`, `group`, `member` | string | |
| | `locked` | bool | a client on the ambient socket without the session's token sees only `id`, `number`, `name`, `group`, `member`, `locked`, and `created` (section 3.2) |
| | `meta` | {string: string} | |
| | `created` | time | |
| process | `state` | string | `pending` (a lease or bridge waiting at most 5 s for its stream), `running`, `ended`, `lost` (holder vanished without reporting an end; section 4.5) |
| | `transport` | string | `pty`, `bridge` |
| | `pid` | int | program's process ID; absent for bridges |
| | `argv`, `dir` | | as started; `argv` always present |
| | `started`, `ended` | time | |
| | `exit` | object | `code` (absent after a signal), `signal` (`"SIGTERM"`), `ended_by` (closed set: `stop`, `shutdown`, `lease`, `idle`, `lifetime`, `unseen`, `under`, `feed_close`, `replace`, `lost`, `internal_error` (the session's own code failed; its program was killed and the server and its other sessions kept running); absent for a natural exit), `alt_screen` |
| | `foreground` | object | `pgid`, `name` of the foreground process group |
| | `tty` | object | `canonical`, `echo` |
| terminal | `cols`, `rows` | int | always present |
| | `title` | string | cleaned OSC 0/2 title |
| | `dir` | object | `path`, `host` from OSC 7 |
| | `alt_screen` | bool | |
| | `hidden_input` | bool? | reads without echo; absent where the platform cannot tell |
| | `modes` | object | `bracketed_paste`, `mouse` (`x10`, `normal`, `button`, `any`), `focus_events`, `cursor_keys`, `kitty_keyboard` |
| | `history` | int | scrollback rows, always present |
| | `history_trimmed` | bool | the memory budget lowered the scrollback |
| | `colors` | object | `fg`, `bg` the program set (OSC 10, 11); absent while it set none, whatever the terminal reports to queries |
| activity | `seq` | int | grows with every change of screen, size, or state |
| | `start_seq` | int | seq at the program's (last) start |
| | `input_seq` | int | latest input batch, 0 before any |
| | `resize_seq` | int | seq of the latest size change |
| | `offset` | int | raw output bytes since the session started; attach resumes from it |
| | `last_output`, `last_text`, `last_change`, `last_input` | time | latest raw output, text change (the clock of idle conditions), visible change, input |
| attention | `flag` | string | attention text set by PATCH |
| | `bells`, `notifications` | int | counts of BEL and OSC 9/777 |
| | `notification` | object | latest: `title`, `text`, `at` |
| | `hit`, `hit_alerts` | int, [string] | latest alert hit number and its alerts |
| | `alerts` | [string] | configured alert names |
| | `seen` | object | acknowledged `seq`, `bells`, `notifications`, `hit`, and `at` |
| | `assistant` | object | section 6.8: `paused`, `paused_at`, `unseen` (commands that ended while paused), `waiting` and `yield` (assistant batches waiting for people now, and why: `paused`, `hidden_input`, `writer`, `typed`, `box`), `refused` (assistant batches that gave up), `suggestion` (the open input proposal) |
| recording | `active`, `path`, `format`, `started`, `segments` | | summary of section 6.6 |
| shell | `state` | string | `unknown`, `prompt`, `running` (OSC 133) |
| | `prompt_seq` | int | counts primary prompts; `require.prompt` refers to it |
| | `commands` | int | number of the latest command record |
| | `last_exit` | int? | exit code of the latest command record; absent when it has none (guessed records never do) |
| | `last_line` | string | last non-blank screen line, cleaned |
| policy | `read_only`, `self_meta`, `limits`, `assistant` | | as in the spec |
| | `clipboard` | bool | the effective policy: clipboard writes reach attached clients |
| | `expires` | time | when a limit will next stop the session |
| clients | `writer` | object | `id`, `label` of the writer |
| | `viewers`, `previews`, `leases`, `feeds` | int | always present |
| over | `under` | object | on a box: `session`, `title`, `backdrop`, `grab`, `shown`, `held` |
| | `boxes` | [ID] | on a session with boxes over it |

ClientInfo (`GET {S}/clients`): `id`, `stream` (`attach`, `feed`, `lease`, `events`, `topics`), `role`, `label`,
`since`, `end_on_close`, `principal` (a description without secrets).

## 6. Screens, conditions, input, and records

### 6.1 Views and screens

ViewSpec (query of `GET {S}/screen`, member `view` of a wait):

| Member | Default | Meaning |
| --- | --- | --- |
| `format` | `plain` | `plain` (text), `vt` (text with escape sequences for colors and attributes), `html` (fragment with inline styles), `grid` (cell grid, no text) |
| `scrollback` | false | include the history above the screen |
| `unwrap` | false | join soft-wrapped rows into one line |
| `tail` | all | keep only the last N lines that contain text |
| `region` | whole screen | `{"row","col","rows","cols"}`, counting from 1; not with `scrollback`, `unwrap`, `tail`, `since`, `after_input` |
| `since` | | only lines that changed after this seq |
| `after_input` | | only lines that changed after the input: an input_seq or `"latest"` |
| `max_bytes` | `max_screen_bytes` | cap; the end of the screen is kept and `cut` is set |

Screen: `format`; `text` (formats other than grid; lines separated by `\n`); `grid`; `cols`, `rows`; `cursor`
(`row`, `col` counting from 1, `visible`, `style` `block`/`bar`/`underline`, `blinking`); `alt_screen`; `hidden_input`?;
`seq` (usable as `since`);
`line_rows` (formats plain, vt, and html: the row of each text line, 1 for the top visible row, 0 and below for
history; the text leaves out the blank rows at the bottom of the screen, and `tail`, `region`, `max_bytes`, and `since`
start it at some row, so this says where each line is, for example the top visible row after a `clear`); `cut`; `history_dropped` (lines this view would show are gone: with `scrollback`, the history dropped
lines at its limit since it was last empty; with `since` or `after_input`, lines that changed after that point were
dropped or erased from the history, or lie beyond the history rows whose changes are tracked). Every member is read
atomically with the text.

Grid, the one structured cell format:

```json
{"styles": [{}, {"fg": 1, "bold": true}],
 "lines": [{"row": 1, "runs": [{"col": 1, "text": "$ make"}, {"col": 8, "text": "error", "style": 1},
                               {"col": 14, "text": "日", "cells": 2}]}],
 "colors": {"bg": "#002b36"}}
```

- `styles[0]` is always the default style; runs refer to styles by index (`style` absent means 0). A style has `fg`,
  `bg`, `underline_color` (colors), `underline` (`single`, `double`, `curly`, `dotted`, `dashed`), `bold`, `faint`,
  `italic`, `blink`, `inverse`, `invisible`, `strikethrough`, `overline`, and `link` (OSC 8 target).
- `lines` hold rows top to bottom with `row` (1 for the top visible row, 0 and below for history) and `wrapped` (the row
  continues on the next). Rows entirely blank in the default style may be left out.
- A run without `cells` puts each code point of `text` into one cell, starting at `col`. A run with `cells` holds one
  grapheme filling that many cells: 2 for a wide character, 1 for a grapheme of several code points. Columns no run
  covers are blank in the default style. Clients never need width tables or grapheme segmentation.
- `colors`: `fg`, `bg`, `cursor`, and `palette` (`[{"index","color"}]`), only what the program changed. `reverse`
  reports reverse video (DECSCNM).

### 6.2 Waits and conditions

Until (body of `POST {S}/wait`):

| Member | Meaning |
| --- | --- |
| `any` | conditions, 1 to `max_conditions`; the first one that holds, in order, ends the wait |
| `timeout_ms` | default and maximum `max_wait_ms`; running out is outcome `timeout`, not an error |
| `view` | ViewSpec; the screen at the moment the wait ended goes into the result |

A condition is either a conjunction or a leaf. A conjunction is `{"all": [leaf, …], "fail"?: true}` with 1 to 8 leaves;
`all` does not nest, and leaves inside it carry no `fail`. A leaf names exactly one kind; combine kinds with `all`.

| Kind | Members | Holds when |
| --- | --- | --- |
| text | `text` (literal) or `regex` (RE2; `^` and `$` at line ends), `icase`, `typed` | a logical line contains the text |
| gone | `text` or `regex`, `gone: true`, `icase` | the text was on the screen at the start or appeared since, and is now gone |
| changed | `changed: true` | some line's text changed |
| idle | `idle_ms` | the screen's text has not changed for this long |
| settled | `settled_ms`, `past_input_line` | after a change of text or style, the text was quiet this long and no output waits to be processed |
| ended | `ended: true` | the program has ended |
| hidden_input | `hidden_input: true` | the terminal reads a line without echo |
| prompt | `prompt: true` | the shell shows its primary prompt (OSC 133) |
| command_ended | `command_ended: true` | a shell command ended; the result carries its record |
| alt_screen | `alt_screen: true` or `false` | the alternate screen is or is not showing |
| foreground | `foreground` | the foreground process group runs a program with this name |
| alert | `alert` (a name or `"*"`), `after_hit` | the alert has a hit (numbered above `after_hit`) |

Modifiers:

- `since` (a seq) or `after_input` (an input_seq or `"latest"`), not both: only what happened after that point counts.
  For text, a line whose text changed after it (with `after_input`: text the screen did not show at the input); for
  changed, settled, idle, ended, hidden_input, prompt, command_ended, and alert, an event after it. Without either,
  changed and settled count from the wait's start. gone, alt_screen, and foreground are present states and take neither.
- `typed` (a string, with text or regex and `after_input`; at most `max_match_bytes`, without CR or LF) is what that
  input typed: its echo on the cursor's line does not count.
- `past_input_line` (with settled and `after_input`): the change must be on a line other than the cursor's line at the
  input.
- `fail: true` on a top-level condition ends the wait with outcome `failed` when it holds.

Text is matched on logical lines: rows joined across soft wraps, wide-character spacer cells skipped, empty cells inside
a line read as spaces. Patterns are at most `max_match_bytes` and contain no line breaks.

WaitResult:

| Member | Meaning |
| --- | --- |
| `outcome` | `met`, `failed`, `timeout`, `ended` (the program ended and nothing can hold any more), `gone` (session removed) |
| `met` | index in `any` of the condition that held (outcomes met and failed) |
| `seq`, `input_seq` | always present; pass `seq` as `since` to see only newer changes |
| `screen` | the requested view |
| `command` | the record that met `command_ended` |
| `hits` | the alert hits that met `alert` conditions |
| `missed` | hits after `after_hit` the hit log no longer holds |
| `lost` | rows that scrolled out of the history before they could be checked |

`input` never waits: a client that wants the effect of its input calls `wait` with `after_input` set to the returned
`input_seq`. No request answers twice.

### 6.3 Input batches

Batch: `steps` (1 to `max_steps`), `require`, `assistant` (feature `assistant`: the batch is an assistant's input and
first waits for people as section 6.8 says), `display` (the batch is typed by a display of the session's group and
follows the group's `type` policy, section 6.7), and `label` (who types, for the command records the input starts, as a
writer's attach label is; the server fills in the caller's principal, such as `local:uid:1000 pid:4242`, when it is
empty). The steps run in order while the batch holds the session's write lock,
so no other input lands in between; keys and mouse events are encoded when their step runs, against the terminal's
modes at that moment. The answer comes once the last byte is written: `{"input_seq", "seq"}`.

| Step | Meaning |
| --- | --- |
| `{"text": "ls"}` | written as is |
| `{"paste": "…"}` | bracketed paste when the program enabled it, else as is |
| `{"keys": ["C-c", "enter"]}` | keys by name (below) |
| `{"mouse": {"button", "action"?, "mods"?, "x", "y"}}` | `button`: `none`, `left`, `middle`, `right`, `wheel-up`, `wheel-down`, `wheel-left`, `wheel-right`, `8`, `9`; `action`: `press` (default), `release`, `motion`; `mods`: `ctrl`, `alt`, `shift`, `super`; `x`, `y` count from 1 |
| `{"focus": "in"}` | focus in or out, when the program asked for focus events |
| `{"sleep_ms": 50}` | pause, at most `max_sleep_ms` each and `max_sleep_total_ms` per batch; the write lock is kept and terminal queries are still answered |
| `"secret": true` | with text or paste: kept out of recordings and live input frames |

Key names: modifier prefixes `C-` (Ctrl), `M-` or `A-` (Alt), `S-` (Shift), `D-` (Super) in any order, then a key name
or one printable character. Names ignore case: `enter` (`return`, `cr`), `tab`, `escape` (`esc`), `space`, `backspace`
(`bs`), `delete` (`del`), `insert` (`ins`), `home`, `end`, `up`, `down`, `left`, `right`, `pageup` (`pgup`), `pagedown`
(`pgdn`, `pgdown`), `f1` to `f25`. `C-C` means `C-c`; Shift is explicit (`C-S-c`). `-` is the minus key and `C--` is
Ctrl+minus.

A batch contains no condition waits, because holding the write lock across an open-ended wait would starve attached
writers. "Type, wait, type" is a chain of batches kept atomic with `require.input_seq`.

Require (each guard refuses the whole batch before its first byte, with code `guard` and `guard` set to the member's
name; `input_seq` fails with `stale`):

| Guard | Requires |
| --- | --- |
| `unattended` | no writer attached |
| `input_seq` | the latest input is this one (`0`: none yet) |
| `hidden_input` | the terminal reads without echo (`true`) or with echo (`false`); checked again right before each write |
| `alt_screen` | the alternate screen is (`true`) or is not (`false`) showing |
| `foreground_pgid` | this foreground process group; checked again right before each write |
| `prompt` | the shell waits at its primary prompt with this `prompt_seq` and nothing typed; the batch must be one paste of one line of printable text, at most 4096 bytes |
| `hit` | the latest alert hit is this one |
| `reply_to` | no input happened since this alert hit, which the hit log still holds |
| `no_boxes` | feature `over`: no box is shown over the session or starting over it |

A batch that fails after writing some steps (`stalled`, `ended`, a guard checked before each write) reports the
completed steps in the error's `done`. Closing the connection stops the batch between steps.

### 6.4 Alerts

An alert is a named persistent condition: `{"name": "err", "when": {"regex": "error|fail", "icase": true}}`. While the
session runs, each time the condition comes to hold the session records a hit: text conditions hit once per line that
comes to show the text, other kinds on each edge from not holding to holding. `when` is a leaf or an `all` of leaves of
the kinds text, idle, hidden_input, prompt, command_ended, alt_screen, foreground, or ended, without `since`,
`after_input`, `gone`, `typed`, or `fail`.

AlertHit: `n` (from 1 per session), `alerts` (names), `at`, `seq`, `line` (text alerts, cut to 512 bytes), `region`
(`visible`, `scrollback`, `lost`), `row`, `suppressed` (hits folded in by the limit of ten per second per alert).

### 6.5 Command records

Command: `n` (from 1 per session), `line` (cut to 4 KiB), `exit` (absent when the shell reported none), `start_seq`,
`end_seq`, `started`, `ended`, `duration_ms`, `dir` (working directory at the start), `head` and `tail` (start and end of
the output; output that fits is all in `head`), `cut` (the middle was left out), `guessed` (inferred without shell marks
from what the writer typed at a prompt-looking line), `paused` (ended while the session's assistants were paused; never
shown to them), `by` and `assistant` (who sent the latest input before the command started: the writer's label or the
batch's `label`, and whether that input was an assistant's; both absent when no input came first). Labels are what
clients call themselves; `assistant` is enforced for tokens marked as an assistant's. `GET {S}/commands?last=N&after=M` returns at most N of the newest records numbered above M.

Without OSC 133 marks (a shell without integration, or one on a host reached through ssh), records are guessed: a
command is the line typed at a line that looks like a prompt (the cursor stands one space after a `$`, `#`, `%`, `>`,
`❯`, `➜`, `»`, `λ`, or `›` that ends the row's text, or right after a `>`), up to the next such line. The line is the
typed text with backspace, Ctrl-U, and Ctrl-W applied, or the screen's text when other keys (Tab, arrows) edited it;
text typed while input is hidden is ignored. Guessed records have no exit code and share the numbering with marked
ones. While the shell marks its prompt or a marked command runs, nothing is guessed, so a command is recorded from marks
or guessed, never both; inside ssh started from a shell with integration, the remote commands are therefore not
guessed.

### 6.6 Recordings

RecordingSpec (`PUT {S}/recording`, Spec `record`): `format` (`cast`, asciicast v2, default; `trace`, feature `trace`),
`path` (absolute path on the server; inside the recording directory an existing file is never replaced (`exists`);
a path outside it is refused (`forbidden`) unless the server allows such paths, as the `wisp` command's own server
does, and then needs `record.file` and a host-identified or same-user local client, never a remote one, and replaces an
existing regular file (servers in other programs accepted outside
paths by default until 2026-12-08; now their host opts in); empty numbers files in the recording directory, which the
`wisp` command's own server keeps under its state directory and a server without one refuses as `invalid`),
`input` (record typed text; trace recordings always do), `secrets` (`mark`, the default; `seal`; `drop`), `seal_key`
(an auditor's public key, `wisp-seal-pub:` and 32 bytes in unpadded base64url; a key without `secrets` means
`seal`), `secret_prompt` (RE2 a prompt asking for a secret matches; empty uses the default below),
`passwords` (record every line as typed, without marks; not with `secrets` or `seal_key`), `until` (conditions as in a
wait, without `fail`), `max_ms` (at most `max_recording_ms`), `rotate_bytes` (cast only: start a new segment past this
size).

Recorded input is never dropped by default: every key is recorded as typed, also keys typed into full-screen programs,
Tab, Alt chords, and control keys. Typed input is grouped into lines. A line ends at Enter or at a key that makes a
shell drop it (Ctrl-C, Ctrl-D, Ctrl-Z, Ctrl-\\), and a line is decided once the program answered its Enter (its next line
break), or after half a second. A line is a **suspected secret** when the terminal hid input while it was typed (canonical
mode with echo off, as sudo and ssh's password prompts set it; Linux and macOS only), or when it ended, the program did
not echo its text, and the cursor's line at its first key matched the prompt pattern. The default pattern,
`(?i)(password|passphrase|passcode|\bpin\b|\botp\b|token|secret|verification code)[^\n]*:\s*$`, matches lines such as
`Password:`, `[sudo] password for ann:`, and `Enter PIN:`. The prompt is the text left of the cursor when the line's
first key or its Enter is typed (on the alternate screen, where keys are written at once, only at each key: keys typed
there before a password prompt appears are recorded as typed). The pattern is the only test on Windows, behind ssh,
and inside a terminal multiplexer, where the local terminal cannot tell. A line cut before its Enter at such a prompt
(the recording ends, a secret step comes) counts as a secret too. The `secrets` mode decides what happens to a suspected secret:

| Mode | The line in the file |
| --- | --- |
| `mark` | as typed, marked as a secret with its prompt; players mask it unless asked to reveal it |
| `seal` | encrypted to `seal_key` (HPKE, RFC 9180: DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, info `wisp recording secret v1`), never in plain text |
| `drop` | left out: a placeholder with its prompt |

Another line that ended while the program printed nothing for it (outside the alternate screen) is recorded as typed
and marked `unechoed`, so silent input such as `read -s X; eval "$X"` stands out. Every rule can be fooled: a program
that prints `Password:` and reads without echo gets its input treated as a secret, so `drop` lets a user keep input out
of the recording on purpose. Strict audits use `mark` or `seal`. Secret batch steps (`"secret": true`) are always left
out.

The marks, for tools that read recordings:

| Line | Trace (`ev: "i"`) | Cast (a marker right before the line) |
| --- | --- | --- |
| suspected secret | `data`, `mark: "secret"`, `prompt` | `[t, "m", "secret: PROMPT"]`, then `[t, "i", DATA]` |
| sealed secret | `mark: "secret"`, `prompt`, `sealed` (base64), no `data` | `[t, "m", "secret sealed: PROMPT BASE64"]` (the message is the last word), no `"i"` event |
| unechoed line | `data`, `mark: "unechoed"` | `[t, "m", "unechoed"]`, then `[t, "i", DATA]` |
| dropped secret, secret step | `secret: true`, `prompt` when known | `[t, "m", "secret input"]` or `[t, "m", "secret input: PROMPT"]` |

A marked line is one input event holding the whole line, at the time of its first key. Casts stay standard asciicast
v2: players show markers as chapters and do not draw input events. A client or program mark whose label starts with
`secret` or is `unechoed` is written as `mark: LABEL` in a cast (also by `wisp record live`), so only the recorder
writes these labels.

The live recording stream follows the same rules: an attach stream with `input` takes `secrets`, `seal_key`, and
`secret_prompt` as a recording spec does, and sends marked lines as `typed` frames (section 7) to clients that list
`typed` in `frames`: the text in mark mode, only the ciphertext in seal mode, and only the prompt in drop mode. Other
clients get unechoed lines as plain input and never a suspected secret. With `passwords`, every line comes as typed.

**Server policy.** The server's own configuration (`[daemon]` `seal_key`, `record_secrets`, and `record_input`, or the
`daemon run` flags) sets a floor that no client lowers, for file recordings and live recording streams alike: a seal
key makes every recording seal to that key, `record_secrets` is the weakest mode allowed (`drop` is below `mark`,
`mark` below `seal`), and `record_input` makes casts record input. A host program can also set a ceiling
(`api.RecordPolicy.AllowSecrets`): the only modes recordings may use. A spec that leaves these out gets the server's
values (under a ceiling, the floor or `mark` when allowed, else the weakest allowed mode above the floor), and
Recording reports the settled `secrets` and `input`; one that asks for less (`passwords`, a weaker mode, another seal
key, or, under a floor or a ceiling, a `secret_prompt` of its own) or for a mode the ceiling leaves out fails with
`forbidden`. A ceiling of only `drop` keeps suspected secrets out of every recording, neither marked nor sealed. While a policy is
set, ending a recording early (stop, or `until` and `max_ms` when starting one) needs the `record.stop` action, which
only the owner role grants. A session keeps the policy the server had when it started.

Recording: `active`, `path`, `format`, `input`, `secrets` (the settled mode), `policy` (the server's policy governs
the session's recordings), `bytes`, `started`, `segments` (completed: `path`, `bytes`, `started`, `ended`, `reason`),
and in answers to a stop `reason`, to a rotate `previous` and `seal_error`. Reasons: `request`, `met`, `max`, `ended`,
`rotate`, `failed`, `limit` (the server's size cap for one recording; the file ends with a mark `recording limit
reached` and the session runs on). A server may keep a quota for its recording directory: while it is used up, a new
recording into it fails with `limit`.

A live recording is not a file: it is an attach stream with timestamps (`WS {S}/recording/live`).

### 6.7 Groups

A group is a label on sessions plus topics on the manager. Sessions join with `group` and `member` in their spec. A group
without a spec exists while it has sessions; `PUT /v1/groups/{g}` declares one that exists until deleted.

GroupSpec: `members` (`[{"member", "program", "later"?, "cols"?, "rows"?}]`; unlisted members are stopped and removed,
listed ones started unless `later`), `policy` (`start`: `listed`/`none`; `read`: `screen`/`none`; `type`:
`free`/`keys`/`prompt`/`none`; `manage`: `remove`/`none`; `clipboard`: `strip`/`allow`; `PATCH /v1/groups/{g}/policy`
(action `control`) lowers single values without the rest of the declaration; values only go down unless the principal has
`group.define`), `extensions` (`[{"name", "source"}]`, feature `extensions`), `lock` (only at creation; adding one to an
existing open group fails with `exists`), `if_exists` (`keep` makes the `PUT` create-only: it never stops, removes, or
restarts a session; a declared group is answered unchanged with 200, and a group that exists only through its sessions'
label is declared with the spec while its sessions stay, listed or not, and listed members without a session start
unless `later`; the member is not kept in the declaration).

The `type` policy limits what displays and extensions type into the group's members on someone's behalf, never what
the person at the keyboard types. The server enforces it for input a display marks as its own (`display` in a batch or
an attach; extensions set it, and so do drawn's group views for the keys an extension passes, while the person's own
typing goes unmarked): `none`
refuses such input and the writer role, `prompt` accepts only one pasted line at a shell's primary prompt and refuses
the writer role, `keys` accepts batches while the terminal echoes and allows the writer role (whose key-by-key typing
the server does not check for echo), and `free` anything. Input without the mark is judged
by the principal's rights on the session alone, so a principal with operate rights that types through its own attach
or batch is not limited by it.

A `PUT` needs the `control` action; it also needs `group.define` when it adds members, changes their commands,
changes the extensions, or raises the policy, and `remove` when it leaves out members that have sessions (never with
`if_exists=keep`). Deleting a
group needs `remove`, and without `force` fails with `running` while a member runs. A `PUT` or delete while another one
is under way fails with `busy`.

GroupInfo: `name`, `created`, `declared`, `locked`, `members`, `policy`, `extensions` (`name`, `sha256`; never the
source, which only displays with `control` get, in their topics `ready`), `sessions` (`id`, `member`, `number`, `state`), `topics` (topics with retained pushes), `state` (as the `group`
frame).

### 6.8 Assistants

wisp contains no AI; it gives assistants a few hooks and enforces the limits. An assistant is a principal that may read
a session but not type into it: a `watch` or `suggest` token (or whatever a host authorizer decides).

- Pause. `PATCH {S}` with `{"paused": true}` (action `ack`, so operate) pauses the session's assistants until
  `{"paused": false}`. While paused, every request of an assistant on the session fails with `paused`, and so do its
  requests on the session's group (topics, the group object), which carries what the group's displays show; the
  session leaves its events streams (`gone` with reason `hidden`), and the streams it holds on the session or its
  group's topics end with reason `revoked`. Commands that run during a pause are marked `paused` and left out of what
  assistants see afterwards (records, waits, events), and so are the events of the pause for a reader that fell
  behind; the attention section's `assistant.unseen` counts those commands.
- After a resume, what stays on the screen or in its history stays readable to assistants. The design promises that
  assistants learn only how many commands ran during a pause, never what they were, and records, waits, and events
  keep that promise; hiding the screen as well would mean redacting every view, the snapshot an attach starts from, its
  replayed output, and live recordings, and would still leave what a person deliberately leaves on screen. A person who
  wants a pause-time screen kept private clears it (and its history) before resuming.
- Suggestions. A `suggest` token proposes input for any session, alone or in a group, with `PATCH {S}`
  `{"suggestion": {"text", "note"?, "by"?}}` (action `suggest`): text 1 to 16 KiB without control characters but tabs, so
  it can never press Enter; a note without control characters but tabs and newlines. The session keeps one open
  proposal, stamps it with `at`, and reports it in `attention.assistant.suggestion`, so it reaches displays and events
  streams like any status change and survives a restart of the manager (the holder keeps it). `{"suggestion": null}`
  withdraws it. A proposal reaches the program only when a person with operate types it with their own rights; the
  built-in assistant extension of a single session's drawn view shows it with keys to accept (F9) or dismiss (F10)
  it, binds F12 to pause and resume, and shows a badge while paused. A group's view runs it only when the group lists
  it among its extensions (`lua.AssistSource`), since acting in a group needs the group's keyboard.
- Assistant input. A principal that may type (operate) marks its batches with `"assistant": true`; input with a token
  marked as an assistant's (TokenSpec `assistant`) always counts as an assistant's, because such a token never gets the
  action `input.person`, which a writer attach, `acquire`, input frames, and pausing or resuming also need. Such a
  batch waits before its first step while the assistants are paused, the terminal reads
  hidden input, or a box is shown over the session or starting over it, and, as `policy.assistant` says, while a writer
  is attached (`yield: writer`, the default) or a person typed within `quiet_ms` (`writer` and `typing`). It fails with
  code `guard`, `guard: "assistant"`, once `wait_ms` passed (at once by default); waiting for boxes and for people
  each take at most `wait_ms`, and a box that starts between the two waits does not stop the batch. An authorizer that
  does not know `input.person` makes all its principals assistants: their input waits for people, they cannot attach
  as writer or pause, and a pause hides sessions from them.

## 7. Streams

### 7.1 Frames

- Text frames are JSON objects with `type` first. Binary frames start with a kind byte:

  | Kind | Name | Payload |
  | --- | --- | --- |
  | `0x01` | output | terminal output |
  | `0x02` | input | typed bytes |
  | `0x03` | redraw | the bytes that follow a reset |

  Kind bit `0x80` means timestamped: 8 bytes of big-endian microseconds since the Unix epoch follow the kind byte, then
  the payload. Example: `81 0006621cd3133c40 78` is output `x` at 2026-12-08T10:30:00.123456Z. Kind bit `0x40`, on
  output frames only, means an offset follows: 8 bytes of big-endian output offset, after the timestamp when both bits
  are set. Servers set it on every attach output frame (section 7.4), live recordings included. Bridge clients send
  feed output without it. An offset of 0 means none was given, so an encoder leaves the bit out then. Example:
  `41 00000000000003e8 78` is output `x` ending at offset 1000; `c1 0006621cd3133c40 00000000000003e8 78` is the same
  output timestamped. The offset bit on input or redraw frames, or a frame too short for the bytes its bits promise,
  fails with `bad_request`. A kind byte whose kind without these bits is unknown is an unknown binary kind. There is no
  base64 anywhere.
- A frame is at most `max_frame_bytes`. Servers reject unknown client frame types and members, and client frames that
  do not belong on the stream (the client-to-server tables below; `api.ValidateFrame`), with an `error` frame; clients
  ignore unknown server members, text frame types, and binary kinds.
- `api/testdata/frames.golden` holds the encoding of every frame type; it changes only by adding vectors.

### 7.2 Opening, ready, closing

- Over HTTP the WebSocket URL and query are the opening request. Over a raw pipe the first client frame is `open`:
  `{"type":"open","stream":"attach","session":"dev/db","attach":{…},"frames":[…]}` with `stream` (`attach`, `feed`,
  `lease`, `events`, `topics`), `session` (a reference, for the first three), `group` (for `topics`), at most the
  options member that matches the stream (`attach`, `feed`, `lease`, `events`, `topics`), and `frames`.
- The server answers `ready` or `end{reason:"error", error}`. `ready`: `client` (this stream's client ID), `role` (on
  attach streams), `session` (full session object, on attach, feed, and lease streams), `group` (on topics streams),
  `extensions` (on a display's topics stream that asked for them with `extensions` and whose principal has the
  `control` action: the group's declared extensions with their sources, `[{"name", "source"}]`, which drawn views run),
  `heartbeat_ms` (on end-on-close attach streams, and always on feed and lease streams, 10000 unless the options set
  it). Events streams get only `client`.
- Closing: the client sends `{"type":"close"}` and reads until `end`. `end` is always the last frame: `reason` and, for
  `error`, `error`. Reasons: `closed`, `exited`, `removed`, `detached`, `too_slow`, `heartbeat`, `shutdown`, `revoked`
  (the stream's credential stopped counting: its token was removed or expired, the session was locked later, or a
  person paused the session's assistants), `error`.
- `ping{id}` is answered by `pong{id}` after everything sent before it, so it is also an ordering barrier.
- End-on-close (attach with `end_on_close`, every lease stream, every feed): the stream's end stops the session (ended_by
  `lease`, or `feed_close` for feeds). A `close` frame ends it at once. Every client frame counts as a heartbeat, so a
  client with nothing else to send sends `ping` at least every `heartbeat_ms`. Attach and lease streams end after
  three missed heartbeats (`heartbeat_ms`, default 10000, 1000 to 300000), never on a dropped connection alone,
  because WebSockets and named pipes have no half-close. Feeds follow section 7.5: a dropped connection or three missed
  heartbeats end the bridge after `grace_ms`, during which a new feed may take over.

### 7.3 Backpressure

- Attach keeps about 1 MiB per client. On overflow with `on_slow=resync` the queued output is dropped and the client
  gets a `reset` with `resync:true`; with `on_slow=end` the stream ends with `too_slow`. With `on_slow=retain` (the
  default with `timestamps`) the stream keeps up to the server's live retention (16 MiB unless the server sets
  another, and within the server's caps on what all such streams and each principal's keep together) in memory, so a
  reader that falls behind loses nothing; past it the queued frames are dropped and the
  client gets a `gap` frame (section 7.4) and a `reset` with `resync:true`, and the stream never ends for being slow.
- Events coalesce state: a session's changed sections go out at most ten times a second. Discrete events go through a
  bounded ring; a client that falls a full ring behind gets `resync`.
- A bridge's input is pushed back by not reading; a program that does not read input for 5 s makes writes fail with
  `stalled`.

### 7.4 Attach (`WS {S}/attach`)

AttachOptions:

| Member | Default | Meaning |
| --- | --- | --- |
| `role` | `viewer` | `viewer`, `writer`, `preview` (not counted as a viewer) |
| `force` | false | writer: take the role from the current writer instead of failing with `busy` |
| `label` | | shown as writer label and in the client list |
| `cols`, `rows` | | writer: resize before the first reset; both or neither |
| `from` | | resume at this output offset (the `offset` of the last output frame applied): if the server still holds the output from there, the stream starts with that output, and the size changes in between, and no reset |
| `history` | 0 | scrollback rows in the first reset's redraw |
| `redraw_on_resize` | false | a fresh reset after every size change |
| `filter_queries` | false | remove terminal queries from the output, for clients that are not terminals |
| `filter_strict` | false | the strict profile, which implies `filter_queries`: of all strings (OSC, DCS, APC, PM, SOS) only titles and hyperlinks with the schemes `http`, `https`, `file`, or `mailto` pass (another scheme keeps its text and loses the link), every number in a control sequence is lowered to at most 10000, clipboard operations are removed whatever the policy, and so are keyboard protocol changes and the modes that change what the terminal sends (cursor and keypad keys, mouse, focus, locator, bracketed paste) |
| `on_slow` | `resync` (`retain` with `timestamps`) | `resync`, `end`, or `retain`; section 7.3 |
| `timestamps` | false | output, input, and redraw as timestamped frames |
| `input` | false | also deliver what was typed, as input frames, typed lines decided as a recording decides them (section 6.6); secret steps left out |
| `passwords` | false | with `input`: every line as typed, without marks; refused when the server's policy sets a secrets floor |
| `secrets`, `seal_key`, `secret_prompt` | | with `input`: as in RecordingSpec, under the server's policy |
| `respawn` | false | the stream outlives the program: `exit` comes without `end`, and a `respawn` frame reports a program started again in the session; not with `writer` or `end_on_close` |
| `end_on_close` | false | section 7.2 |
| `heartbeat_ms` | 10000 | with `end_on_close` |
| `retain_bytes` | | with `on_slow=retain`: keep at most this much for a slow reader; the server lowers it to what its caps on retained bytes leave. A holder-backed session whose holder still runs a binary from before this option keeps its full live retention until its holder is upgraded |
| `require_no_boxes` | false | writer, feature `over`: refuse the writer role with code `guard`, guard `no_boxes`, while a box is shown over the session or starting over it; the check and taking the role are one step. A box that opens while the role is held does not take it back |
| `display` | false | the stream types on someone's behalf for a display of the session's group: its writer role and typing follow the group's `type` policy (section 6.7); drawn's group view leaves it off, since the person types through it |
| `frames` | | optional frame types the client understands, such as `command`; on a raw pipe `open.frames` fills it |
| `colors` | | writer, feature `acquire.colors`: `{"fg","bg"}`, both `"#rrggbb"`, the default colors of the terminal the client shows the session on, as the `acquire` frame takes them; in the query `colors=%23rrggbb,%23rrggbb` (foreground first, `#` escaped) |

Server to client:

| Frame | Members | Meaning |
| --- | --- | --- |
| `reset` | `cols`, `rows`, `alt_screen`, `offset`, `seq`, `redraw`, `history`, `resync` | discard state, size to cols×rows, apply the `redraw` bytes that follow in redraw frames; output continues at `offset` |
| binary redraw | bytes | after a reset |
| binary output | bytes, offset | terminal output (with `filter_queries`, queries removed; with `filter_strict`, as that profile says; clipboard writes removed unless policy allows); the offset is where its bytes end in the session's raw output (bytes from the program since the session started), counting bytes the stream removed |
| binary input | bytes | with `input`: what was typed |
| `resize` | `cols`, `rows`, `seq` | size changed |
| `writer` | `change` (`acquired`, `released`, `taken`, `changed`), `writer` (`id`, `label`; absent when none), `id` | the writer role changed; also answers acquire and release |
| `mode` | `alt_screen`, `hidden_input`?, `tty`? (`canonical`, `echo`), `modes` | the complete terminal modes and line discipline after any of them changed, in order with the output, so secret prompts can be followed without an events stream |
| `mark` | `label`, `offset`, `at`, `source` (`client`, `program`) | a mark placed into the output timeline |
| `command` | `phase` (`prompt`, `start`, `end`), `n`, `line` (start), `exit` (end), `offset`, `at` | optional: a shell command boundary (OSC 133); sent with `timestamps` and to clients that list `command` in `frames` |
| `typed` | `mark` (`secret`, `unechoed`), `prompt`, `data` (base64), `sealed` (base64), `dropped`, `time` | optional: a marked typed line on a stream with `input`, to clients that list `typed` in `frames` (section 6.6) |
| `gap` | `from`, `to`, `output`, `at` | optional: frames the stream could not deliver, sent with `timestamps` and to clients that list `gap` in `frames`. `from` is the output offset the client had reached, `to` where the stream goes on. With `output` the output in between is lost and a `reset` at `to` follows (a reader past the live retention, or a resume the server can no longer replay); without it the output was replayed and only typed input, or marks, commands, and mode changes older than the server remembers, may be missing. A gap with `output` after an overflow also covers typed input and, past twice the retention, every other frame queued then (marks, resizes, an exit); the current modes follow the reset in a `mode` frame |
| `exit` | `code`, `signal`, `ended_by`, `alt_screen` | the program ended; `end{reason:"exited"}` follows, unless `respawn` |
| `respawn` | `seq`, `offset`, `session` | with `respawn`: the program started again; the terminal keeps its contents and output continues at `offset`; `session` is the full session object |
| `error` | `id`, `error` | a client frame failed; the stream stays open |
| `pong` | `id` | |
| `end` | `reason`, `error` | last frame |

Client to server:

| Frame | Members | Meaning |
| --- | --- | --- |
| binary input | bytes | writer input |
| `resize` | `cols`, `rows` | writer resize |
| `acquire` | `id`, `force`, `label`, `cols`, `rows`, `require_no_boxes`, `colors` | become the writer; with `require_no_boxes`, refused like the attach option. `colors` (feature `acquire.colors`; `{"fg","bg"}`, both `"#rrggbb"`) are the default colors of the client's terminal, as it answered its own OSC 10 and 11 queries: once the role is held, the session answers the program's color queries (OSC 10, 11, and 12, whose cursor color is the foreground) with them instead of the server's defaults, unless the spec set `colors`, and keeps them after the writer leaves, also across holder upgrades, until another
writer brings others. The writer may acquire again just to send them, as a drawn view does when its terminal answers late |
| `release` | `id` | stop being the writer; the size returns to what it was before this writer resized |
| `mark` | `id`, `label` | place a mark; it never overtakes output sent before it |
| `redraw` | | ask for a fresh reset |
| `ping` | `id` | |
| `close` | | end the stream |

The `ready` frame carries the complete session object at open. A viewer or preview needs the `read` action, a writer
`input.person`, and `end_on_close` also `stop`. A session or server at its configured maximum of attach streams
refuses with `viewer_limit`. Attaching to a session that has ended gives the reset, the `exit` frame, and
`end{reason:"exited"}`, or with `respawn` the reset and `exit` while the stream stays open.

A program sets a mark itself by printing
`ESC ] 7770 ; mark ; LABEL ST` (ST is `ESC \` or BEL; the label is at most 256 bytes of UTF-8); it reaches clients and
recordings as a `mark` frame with `source:"program"`.

The live recording stream (`WS {S}/recording/live`) is this stream with timestamps: output, `resize`, input frames (with
`input`), `mode` frames for hidden-input changes, client and program marks, and `command` boundaries, all in order.
It keeps up to the server's live retention for a reader that falls behind (section 7.3), and a reader that reconnects
resumes with `from` as below; whatever it cannot deliver it reports with a `gap` frame instead of ending.

In Go, `wisp.Attachment` adds synchronous `Acquire(ctx, api.AcquireOptions)` and `Release(ctx)`, which send the frame
and return the server's answer.

A client resumes after a disconnect with `from` set to the offset it has applied: the `offset` of the last output frame
it applied, or the reset's `offset` when no output followed. Offsets count raw output, so bytes the stream removed
(queries, clipboard writes) never shift them. The resumed stream continues exactly after that point: it replays the
output from there, with the `resize` frames of size changes in between at their places (a size change right at
`from` is sent once more, since the client may have missed it), and resumes the stream's filtering where it stood. The
filter finds its place from the latest point at or before `from` where a filter of its kind stood idle, and reads up to
1 MiB of output from there. The stream starts with a reset instead when the filter finds no such point within 1 MiB
before `from`, when the server no longer holds that output or no longer remembers every size change since `from`, when the program was respawned
at or after `from`, and with `redraw_on_resize` when the size changed after `from`; a client that takes `gap` frames
then gets one with `output` first. Marks, `command` frames (for clients that take them), and `mode` frames are
replayed at their places too, those at `from` itself once more since the client may have missed them. Typed input is
never replayed: a stream with `input` gets a `gap` without `output` before the replay when input was typed at or
after `from`, and so does any stream that takes gaps when the server no longer remembers every mark and mode change
since `from` (it keeps the newest 1024, and none from before a holder's self-upgrade).

### 7.5 Feed (`WS {S}/feed`, bridge sessions)

The bridge client sends binary output (its program's terminal output), `state` (`tty`, `foreground`, `title`, `dir`;
absent members unchanged), `exit` (`code`, `signal`; the server answers `end{reason:"exited"}`), `mark`, `ping`, and
`close`. The server sends binary input (suppressed for read-only bridges), `resize` (`cols`, `rows`, `seq`; coalesced),
`stop` (`reason`, `force`: a first stop, then `force:true` if ignored), `pong`, and `end`. One feed is connected at a
time; another fails with `busy`. Opening a feed needs the `input` action; a session that is not a bridge fails with
`unsupported`, and one that ended with `ended`.

FeedOptions: `heartbeat_ms` and `grace_ms`. A `close` frame ends the bridge at once (ended_by `feed_close`). A feed that
drops (its connection closes, or it misses three heartbeats) ends the bridge after `grace_ms` (default 0: at once, at
most `max_lifetime_ms`); a new feed that connects within the window takes over and the bridge keeps running.

### 7.6 Lease (`WS {S}/lease`)

After `ready` (which carries `heartbeat_ms`), carries only `ping`/`pong`, `close`, and `end`. Options: `label`,
`heartbeat_ms`. Opening it needs the `stop` action. Its end stops the session (ended_by `lease`). A session started
with `lease:true` ends unless a lease stream or an end-on-close attach opens within 5 s.

### 7.7 Events (`WS /v1/events`)

EventFilter: `sessions` (IDs), `match` (glob on names), `group`, `meta.K`, `sections` (upserts only for these sections),
`kinds` (happened events only of these kinds), `since` (a cursor). Sessions that start, are renamed, or change meta and
come to match are included.

| Frame | Members | Meaning |
| --- | --- | --- |
| `upsert` | `cursor`, `id`, `sections`, `session` | a session appeared, changed, or came to match; `session` carries the top-level members and the named sections, each of which replaces the client's copy |
| `gone` | `cursor`, `id`, `reason` (`removed`, `unmatched`, `hidden`, `lock_broken`) | the session left the stream; a removed session's final `process` section, with its exit, comes in an `upsert` before it, also when a forced removal stopped it |
| `happened` | `cursor`, `id`, `kind`, `at`, and per kind `notification`, `hit`, `command`, `segment` | a discrete event: `bell`, `notification`, `alert`, `command` (a command ended, full record), `recording` (a segment ended) |
| `synced` | `cursor` | the snapshot is complete |
| `resync` | `missed` | drop the table; a fresh snapshot of upserts and `synced` follow |
| `end` | `reason`, `error` | last frame |

A stream opens with one `upsert` per matching session (all sections) and `synced`. A session counts only when the
principal has the `status` action on it; `happened` frames go only to principals that also have `read`. Cursors are
opaque strings (the instance and manager epoch plus a sequence number). `since` resumes after that cursor; a cursor the
server no longer holds, or one from an earlier manager epoch, gets `resync` and a fresh snapshot. Per-session seqs and
output offsets live in the holders and stay valid across manager restarts; only cursors do not. The client sends only
`ping` and `close`.

### 7.8 Topics (`WS /v1/groups/{g}/topics`)

TopicOptions: `role` (`observer` default, `display`, `controller`), `label`, `keyboard` (a display takes the group's
keyboard when free; a principal without the `control` action shows the group without it, because the keyboard display
acts for the group),
`force` (with `keyboard`: also from another display), `extensions` (a display asks for the group's extension sources in
`ready`; only with the `control` action). The sources of a group's extensions take at most half of `max_frame_bytes`
together.

| Frame | Direction | Members | Meaning |
| --- | --- | --- | --- |
| `push` | controller → server → displays | `topic`, `data` | retained state: the server keeps the newest data per topic and replays it to every display that starts showing the group. The keyboard display may also push topics that start with `wisp.state/` (`api.StateTopicPrefix`): `wisp.state/NAME` holds the state of the extension NAME, for the names the group declares in `extensions` only |
| `call` | controller → keyboard display; keyboard display → controllers | `topic`, `id` (not 0), `timeout_ms` (default 10000, at most `max_wait_ms`), `data` | expects one `reply`; from a display, the first controller reply wins; the server renumbers `id` on delivery |
| `reply` | either | `reply_to`, `data` or `error` (`not_shown`, `timeout`, `refused`, `failed`, `limit`) | answers a call |
| `emit` | keyboard display → controllers and observers | `topic`, `data` | an event, not retained |
| `group` | server → all | `displays`, `controllers`, `keyboard`, `policy` | who is connected and the group's policy, on every change of either |
| `dropped` | server → any | `count` | messages dropped because the receiver read too slowly |

A display that joins gets a `group` frame first, saying whether it holds the keyboard, and then the retained pushes,
so its handlers of those pushes may already emit.
Topics are 1 to 128 bytes without control characters; `data` is any JSON value up to `max_topic_data`.
A group retains at most 256 topics and 4 MiB of pushes; a push past that fails with `limit`, and a
controller clears a topic by pushing `null`. Pending calls fail
promptly with `not_shown` when the keyboard moves or the last controller leaves, and a call nobody can receive fails
at once with `not_shown`. A frame from a client whose role may not send it (a push from anyone but a controller,
except the keyboard display's pushes of its extensions' state; an emit from a display without the keyboard; a call
from an observer) gets an
`error` frame with `forbidden`. Opening the stream needs `topic` as an observer or display, and `control` as a
controller or keyboard display; a group that does not exist fails with `no_group`. An assistant with a `suggest` token
receives what the group's displays and controllers send as a display or observer over these topics, and proposes input
with `PATCH {S}` (section 6.8); it never types.

## 8. Decisions behind this API

- One way per thing: PATCH carries rename, meta, and attention; respawn takes an optional new program (no separate
  "like"); the cell grid is the only structured screen format; alerts are named persistent conditions; the live recording
  is a timestamped attach; end-on-close is an option of any stream (the lease stream is the minimal case); groups are a
  label plus topics, and retained pushes replace a separate group state store.
- Left out on purpose: requests that answer twice, client UI state in the server, the global seq, the proxy, and the
  ephemeral flag (nothing is written unless persistence is on).
- A condition leaf names exactly one kind, so `all` is the only conjunction and validation can say precisely what is
  wrong.
- Limits too large for a request get 413 (`too_large`); exhausted counts and budgets get 429 (`limit`), so each class
  keeps exactly one status.
