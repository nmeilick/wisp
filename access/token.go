package access

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/nmeilick/wisp/api"
)

// Hash is the SHA-256 digest of a token secret. It is all a server keeps of a token.
type Hash [sha256.Size]byte

// HashSecret returns the hash of a token secret.
func HashSecret(secret string) Hash { return sha256.Sum256([]byte(secret)) }

// Equal compares two hashes in constant time.
func (h Hash) Equal(o Hash) bool { return subtle.ConstantTimeCompare(h[:], o[:]) == 1 }

// String returns the hash in hexadecimal.
func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// ParseHash parses a hash in hexadecimal.
func ParseHash(s string) (Hash, error) {
	var h Hash
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(h) {
		return h, fmt.Errorf("not a SHA-256 digest in hexadecimal")
	}
	copy(h[:], b)
	return h, nil
}

// Token is a stored token: its label, role, the hash of its secret, and its lifetime.
type Token struct {
	Label   string
	Role    api.Role
	Hash    Hash
	Created time.Time
	Expires time.Time // zero never expires
	// Assistant marks an assistant's token: input with it always counts as an assistant's.
	Assistant bool `json:",omitzero"`
}

// Info describes the token without its hash.
func (t Token) Info() api.TokenInfo {
	return api.TokenInfo{Label: t.Label, Role: t.Role, Created: t.Created, Expires: t.Expires, Assistant: t.Assistant}
}

// expired reports whether the token no longer counts at now.
func (t Token) expired(now time.Time) bool { return !t.Expires.IsZero() && !now.Before(t.Expires) }

// newToken turns a token spec into a stored token created at now.
func newToken(spec api.TokenSpec, now time.Time) Token {
	t := Token{Label: spec.Label, Role: spec.Role, Hash: HashSecret(spec.Secret), Created: now, Assistant: spec.Assistant}
	if spec.TTL > 0 {
		t.Expires = now.Add(spec.TTL.Std())
	}
	return t
}

// ObjectKind says what a lock belongs to.
type ObjectKind string

// Object kinds.
const (
	ObjectDaemon  ObjectKind = "daemon"  // the daemon token
	ObjectSession ObjectKind = "session" // a session outside any group, by ID
	ObjectGroup   ObjectKind = "group"   // a group, by name; its sessions use its tokens
)

// Object names what a set of tokens belongs to.
type Object struct {
	Kind ObjectKind
	Name string // the session ID or group name; empty for the daemon
}

// Daemon is the object of the daemon token.
func Daemon() Object { return Object{Kind: ObjectDaemon} }

// Session is the object of a session's own lock.
func Session(id api.ID) Object { return Object{Kind: ObjectSession, Name: string(id)} }

// Group is the object of a group's lock.
func Group(name string) Object { return Object{Kind: ObjectGroup, Name: name} }

// String names the object for logs.
func (o Object) String() string {
	if o.Name == "" {
		return string(o.Kind)
	}
	return string(o.Kind) + " " + o.Name
}

// Lock is the tokens of one object, as a backend that keeps a session's lock state (a holder) stores and returns it.
type Lock struct {
	Object Object
	Tokens []Token
	// SuggestMeta is the meta allowlist of suggest tokens (api.LockSpec.SuggestMeta); nil means the default.
	SuggestMeta []string
	// Revision grows with every change of the object's lock, so of two copies the newer one wins (see
	// Store.Restore); zero means unknown, older than any change.
	Revision uint64
}

// Role returns the highest role an unexpired token of the lock grants to the presented secrets at now, and false
// when none matches.
func (l Lock) Role(secrets []string, now time.Time) (api.Role, bool) {
	return bestRole(l.Tokens, hashes(secrets), now)
}

// hashes hashes every presented secret once.
func hashes(secrets []string) []Hash {
	out := make([]Hash, len(secrets))
	for i, s := range secrets {
		out[i] = HashSecret(s)
	}
	return out
}

// bestRole returns the highest role among the unexpired tokens that one of the presented hashes matches. Every
// comparison runs, so the time taken does not depend on which token matched.
func bestRole(tokens []Token, presented []Hash, now time.Time) (api.Role, bool) {
	return bestRoleOf(tokens, presented, now, false)
}

// bestRoleOf is bestRole, leaving out the tokens marked as an assistant's when people is set.
func bestRoleOf(tokens []Token, presented []Hash, now time.Time, people bool) (api.Role, bool) {
	var best api.Role
	found := false
	for _, t := range tokens {
		if people && t.Assistant {
			continue
		}
		match := 0
		for _, h := range presented {
			match |= subtle.ConstantTimeCompare(t.Hash[:], h[:])
		}
		if match == 1 && !t.expired(now) && t.Role.Rank() > best.Rank() {
			best, found = t.Role, true
		}
	}
	return best, found
}
