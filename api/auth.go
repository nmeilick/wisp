package api

import (
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

// Role is what a token allows on the session or group it belongs to. Each role includes the ones before it. Roles
// are strings defined by the server; a later role is a new feature ("role.NAME"), not a break.
type Role string

// Roles, lowest first.
const (
	RoleWatch   Role = "watch"   // status, screen, waits, commands, events, viewer attach, live recording
	RoleSuggest Role = "suggest" // watch, plus the group's topics and the meta keys the owner allows
	// RoleOperate is suggest, plus input, writer attach, resize, stop, respawn, alerts, recording, ack, and control
	// (controllers, group PUTs, starting a group's listed members).
	RoleOperate Role = "operate"
	RoleOwn     Role = "own" // operate, plus tokens, rename, remove, detaching other clients
)

// Rank orders roles: 1 for watch up to 4 for own, 0 for an unknown role, which allows nothing.
func (r Role) Rank() int {
	switch r {
	case RoleWatch:
		return 1
	case RoleSuggest:
		return 2
	case RoleOperate:
		return 3
	case RoleOwn:
		return 4
	default:
		return 0
	}
}

// Includes reports whether r allows everything need allows.
func (r Role) Includes(need Role) bool { return r.Rank() > 0 && r.Rank() >= need.Rank() }

// Action is one operation the authorizer decides on. The set is closed: every operation of every backend maps to
// exactly one action, so an authorizer that knows all actions knows everything a principal can do.
type Action string

// Actions. [Action.Role] gives the lowest role that grants each; the ones no role grants need a principal with
// authority over the server itself (the system, the ambient local socket, or the daemon token).
const (
	ActionDiscover Action = "discover" // read discovery; allowed to everyone who reached a listener

	ActionDaemonRead  Action = "daemon.read"  // read daemon diagnostics
	ActionDaemonAdmin Action = "daemon.admin" // shut down or upgrade the server
	ActionSpawn       Action = "spawn"        // start a program the session or group was not set up to run
	ActionRecordFile  Action = "record.file"  // write a recording into a file on the server
	ActionGroupDefine Action = "group.define" // change what a group runs or shows: commands, extensions, policy
	ActionBreakLock   Action = "break_lock"   // remove a locked session without its token (RemoveOptions.BreakLock)

	ActionStatus Action = "status" // see that a session exists and read its status object
	ActionRead   Action = "read"   // read content: screen, waits, commands, event payloads, viewer attach, live recording
	ActionTopic  Action = "topic"  // push, call, emit, and reply on a group's topics as a display or observer
	ActionMeta   Action = "meta"   // set or delete one meta key (Target.Key)
	ActionInput  Action = "input"  // input batches, writer attach, acquiring the writer role
	// ActionPersonInput is input that counts as a person's (Batch.Assistant unset). A token marked as an assistant's
	// (TokenSpec.Assistant) never gets it, so its input always counts as an assistant's; a principal without it that
	// may input types as an assistant.
	ActionPersonInput Action = "input.person"
	ActionSuggest     Action = "suggest" // propose input for a session (SessionPatch.Suggestion)
	ActionResize      Action = "resize"  // resize the terminal
	ActionStop        Action = "stop"    // stop the program
	ActionRespawn     Action = "respawn" // start the same program again in an ended session
	ActionAlert       Action = "alert"   // add or remove alerts
	ActionRecord      Action = "record"  // mark, rotate, or stop a recording
	// ActionRecordStop ends a recording early (stop, until, max_ms) while the server has a recording policy, so
	// only owners can end what the policy governs.
	ActionRecordStop Action = "record.stop"
	ActionAck        Action = "ack"     // acknowledge attention counters and set the attention flag
	ActionControl    Action = "control" // open a group's topics as a controller
	ActionRename     Action = "rename"  // rename a session
	ActionRemove     Action = "remove"  // remove a session or a group
	ActionDetach     Action = "detach"  // detach another client from a session
	ActionTokens     Action = "tokens"  // list, add, or remove tokens; lock an object
	ActionSelf       Action = "self"    // a program's own session through its self endpoint
)

// Actions returns every action, in declaration order.
func Actions() []Action {
	return []Action{
		ActionDiscover, ActionDaemonRead, ActionDaemonAdmin, ActionSpawn, ActionRecordFile, ActionGroupDefine,
		ActionBreakLock, ActionStatus, ActionRead, ActionTopic, ActionMeta, ActionSuggest, ActionInput, ActionPersonInput,
		ActionResize, ActionStop, ActionRespawn,
		ActionAlert, ActionRecord, ActionRecordStop, ActionAck, ActionControl, ActionRename, ActionRemove, ActionDetach, ActionTokens,
		ActionSelf,
	}
}

// Role returns the lowest token role that grants the action on its target, and false when no role does (daemon
// actions, spawn, record.file, group.define, break_lock, and self, which only a self credential grants).
func (a Action) Role() (Role, bool) {
	switch a {
	case ActionStatus, ActionRead:
		return RoleWatch, true
	case ActionTopic, ActionMeta, ActionSuggest:
		return RoleSuggest, true
	case ActionInput, ActionPersonInput, ActionResize, ActionStop, ActionRespawn, ActionAlert, ActionRecord, ActionAck, ActionControl:
		return RoleOperate, true
	case ActionRename, ActionRemove, ActionDetach, ActionTokens, ActionRecordStop:
		return RoleOwn, true
	default:
		return "", false
	}
}

// Target is what an action applies to. Fields that do not apply stay zero.
type Target struct {
	Session ID     // the session, once resolved
	Group   string // the group: the session's group label, or the group named by the request
	Key     string // ActionMeta: the meta key
	Path    string // ActionRecordFile: the file path the client chose
}

// PrincipalKind says where a principal's authority comes from.
type PrincipalKind string

// Principal kinds. The zero kind is anonymous and is allowed nothing beyond discovery.
const (
	PrincipalAnonymous PrincipalKind = ""
	// PrincipalSystem is trusted code inside the host process; it is allowed everything. It exists only as an explicit
	// value passed to a scoping call, never as a default.
	PrincipalSystem PrincipalKind = "system"
	// PrincipalLocal is a peer on the ambient local socket, checked to be the same OS user. It may use open sessions and
	// start programs; locked objects still need tokens.
	PrincipalLocal PrincipalKind = "local"
	// PrincipalRemote is a peer on a token-only listener (the token socket, a network listener, the web login). It
	// gets only what its tokens grant; the daemon token reaches open sessions and may start programs.
	PrincipalRemote PrincipalKind = "remote"
	// PrincipalSelf is a program inside a session using its self credential; it may only patch its own session's
	// allowed meta keys and attention flag.
	PrincipalSelf PrincipalKind = "self"
	// PrincipalHost is an identity the embedding program defines; the host's own authorizer decides what it may do.
	PrincipalHost PrincipalKind = "host"
)

// Principal is who asks. Transports build it from the connection (listener kind, peer credentials, presented
// tokens), and every operation passes it to the authorizer with the action and target.
type Principal struct {
	Kind PrincipalKind
	// ID identifies the principal for logs and for host authorizers: a host user name, a peer process description,
	// or the session ID of a self credential. It is never a secret.
	ID string
	// Tokens are the token secrets the connection presented, as given. They stay in memory only and are never
	// logged, formatted, or encoded.
	Tokens []string
}

// String describes the principal without its tokens.
func (p Principal) String() string {
	kind := string(p.Kind)
	if kind == "" {
		kind = "anonymous"
	}
	s := kind
	if p.ID != "" {
		s += ":" + p.ID
	}
	if len(p.Tokens) > 0 {
		s += fmt.Sprintf(" (%d tokens)", len(p.Tokens))
	}
	return s
}

// LogValue logs the principal without its tokens.
func (p Principal) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("kind", string(p.Kind)),
		slog.String("id", p.ID),
		slog.Int("tokens", len(p.Tokens)),
	)
}

// Format prints the principal like String for every verb, so %v and %+v never reveal tokens.
func (p Principal) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, p.String()) }

// TokenPrefix starts every token wisp generates. A presented string with this prefix that is not a well-formed
// generated token is rejected, so typos never fall back to the slow hash for human-chosen secrets.
const TokenPrefix = "wtk_"

const tokenRandomBytes = 32

// NewToken returns a fresh token secret: TokenPrefix plus 256 random bits in lowercase base32, read from r, or from
// crypto/rand when r is nil. Clients generate the tokens they put into specs, so a server never has to hand a secret
// back.
func NewToken(r io.Reader) (string, error) {
	var b [tokenRandomBytes]byte
	var err error
	if r == nil {
		_, err = rand.Read(b[:])
	} else {
		_, err = io.ReadFull(r, b[:])
	}
	if err != nil {
		return "", fmt.Errorf("reading randomness for a token: %w", err)
	}
	return TokenPrefix + idEncoding().EncodeToString(b[:]), nil
}

// CheckToken reports why secret cannot be a token, or nil. Any visible-ASCII string of 1 to 512 bytes may be a
// token; one that starts with TokenPrefix must be exactly a generated token.
func CheckToken(secret string) error {
	if secret == "" || len(secret) > 512 {
		return fmt.Errorf("must be 1 to 512 bytes")
	}
	for i := 0; i < len(secret); i++ {
		if secret[i] <= ' ' || secret[i] > '~' {
			return fmt.Errorf("must be visible ASCII")
		}
	}
	if rest, ok := strings.CutPrefix(secret, TokenPrefix); ok {
		if b, err := idEncoding().DecodeString(rest); err != nil || len(b) != tokenRandomBytes ||
			idEncoding().EncodeToString(b) != rest {
			return fmt.Errorf("starts with %q but is not a well-formed generated token", TokenPrefix)
		}
	}
	return nil
}

// TokenSpec is a token given at creation (in a LockSpec) or added later. The secret travels only in requests.
type TokenSpec struct {
	Label  string   `json:"label"`           // a name for the token, unique within its object
	Role   Role     `json:"role"`            // what it allows
	Secret string   `json:"secret"`          // the token itself; see NewToken and CheckToken
	TTL    Duration `json:"ttl_ms,omitzero"` // the token expires this long after it is added; zero never expires
	// Assistant marks the token as an assistant's: input with it always counts as an assistant's (ActionPersonInput).
	Assistant bool `json:"assistant,omitzero"`
}

// Validate checks the token spec; field prefixes error paths.
func (t TokenSpec) Validate(field string) error {
	if err := CheckName(t.Label); err != nil {
		return Invalid(joinField(field, "label"), "token label %v", err)
	}
	if t.Role.Rank() == 0 {
		return Invalid(joinField(field, "role"), "unknown role %q", t.Role)
	}
	if err := CheckToken(t.Secret); err != nil {
		return Invalid(joinField(field, "secret"), "token %v", err)
	}
	return nil
}

// TokenInfo describes a token without its secret.
type TokenInfo struct {
	Label     string    `json:"label"`
	Role      Role      `json:"role"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires,omitzero"`
	Assistant bool      `json:"assistant,omitzero"`
}

// LockSpec locks a session or group at creation: from then on nothing works on it without one of its tokens. At least
// one token must have the own role.
type LockSpec struct {
	Tokens []TokenSpec `json:"tokens"`
	// SuggestMeta lists the meta keys that tokens below operate (suggest) may set or delete: a key, or a prefix
	// ending in "." for every key under it. Empty means DefaultSuggestMeta. Operate and own set any key.
	SuggestMeta []string `json:"suggest_meta,omitzero"`
}

// DefaultSuggestMeta is the meta prefix suggest tokens may write when a lock names no SuggestMeta.
const DefaultSuggestMeta = "suggest."

// SuggestMetaAllows reports whether a suggest token may set key under the allowlist (see LockSpec.SuggestMeta).
func SuggestMetaAllows(allow []string, key string) bool {
	if len(allow) == 0 {
		return strings.HasPrefix(key, DefaultSuggestMeta)
	}
	for _, a := range allow {
		if a == key || strings.HasSuffix(a, ".") && strings.HasPrefix(key, a) {
			return true
		}
	}
	return false
}

// Validate checks the lock; field prefixes error paths.
func (l LockSpec) Validate(field string) error {
	owner := false
	seen := map[string]bool{}
	for i, t := range l.Tokens {
		f := fmt.Sprintf("%s[%d]", joinField(field, "tokens"), i)
		if err := t.Validate(f); err != nil {
			return err
		}
		if seen[t.Label] {
			return Invalid(f+".label", "token label %q is used twice", t.Label)
		}
		seen[t.Label] = true
		owner = owner || t.Role == RoleOwn
	}
	if !owner {
		return Invalid(joinField(field, "tokens"), "a lock needs at least one token with role own")
	}
	for i, k := range l.SuggestMeta {
		if err := checkMetaKey(k); err != nil {
			return Invalid(fmt.Sprintf("%s[%d]", joinField(field, "suggest_meta"), i), "meta key %v", err)
		}
	}
	return nil
}

// LoginCode is a single-use browser login for a network listener (POST /v1/daemon/login). The code is a secret:
// hand it to a browser only through a private file or a form post, never in a URL or a command line.
type LoginCode struct {
	Code    string    `json:"code"`
	Expires time.Time `json:"expires"`
	// URL is where the browser posts the code as the form field "code".
	URL string `json:"url"`
}
