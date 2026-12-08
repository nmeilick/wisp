// Package access implements locked sessions and groups: token hashes, the token store, and the authorizer of the
// standalone server (docs/architecture.md section 8, docs/api.md section 3).
//
// A session or group is open or locked. A locked object has tokens, each with one role (watch < suggest < operate <
// own); a session in a locked group uses the group's tokens. The daemon token is a separate set of tokens with a role
// on every open session, never on a locked one, and it grants the actions no role grants (spawn, record.file,
// group.define, daemon.read) when its role is own.
//
// The [Store] keeps only SHA-256 hashes of the secrets and compares them in constant time. It lives in the manager's
// memory and, when given a path, in a file of mode 0600 that is rewritten atomically after every change, so locks
// survive a manager restart. A file that exists but cannot be read fails [Open]: a lock must never silently turn
// into an open session.
//
// The [Authorizer] decides every operation of a scoped service:
//
//   - discover is allowed to everyone, and the system principal everything;
//   - a self principal reaches only its own session's self endpoint;
//   - ambient principals (a same-user peer on the local socket, or a host identity) use open sessions and may do
//     what no role grants, but a locked object needs one of its tokens with the action's role;
//   - remote principals (token-only listeners) get only what their tokens grant: a locked object's tokens on that
//     object, and the daemon token on open objects;
//   - shutting down and breaking a lock (removing a locked session without its token) need an ambient principal.
//
// Locks protect against everything that reaches the server only through its API: sandboxed programs given the
// token-only socket, remote clients, and browser pages. A process of the same user outside a sandbox can read the
// token file, debug the server, or replace its binary; no lock can stop that, which is also why the ambient
// principal's extra powers (shutdown, break-lock) cost nothing.
package access
