package api

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ID is a stable random identity: an underscore, a kind letter, and 16 lowercase base32 characters (80 random bits),
// such as "_sk3m9q2x7a4b5c6d". IDs are never reused, survive manager restarts and holder upgrades, and can never be
// mistaken for a name or a number, because names start with a letter or digit.
type ID string

// IDKind is the letter after the underscore that says what an ID names.
type IDKind byte

// ID kinds.
const (
	KindSession  IDKind = 's' // a session
	KindInstance IDKind = 'i' // a server instance, created at a clean start and kept across adoptions
	KindClient   IDKind = 'c' // one connected stream (attach, feed, lease, events, topics)
)

const idRandomBytes = 10

// idEncoding is lowercase RFC 4648 base32 without padding.
func idEncoding() *base32.Encoding {
	return base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
}

// idLen is the length of every valid ID: "_" + kind + 16 base32 characters.
const idLen = 2 + 16

// NewID returns a fresh ID of the kind, reading randomness from r, or from crypto/rand when r is nil.
func NewID(kind IDKind, r io.Reader) (ID, error) {
	var b [idRandomBytes]byte
	var err error
	if r == nil {
		_, err = rand.Read(b[:])
	} else {
		_, err = io.ReadFull(r, b[:])
	}
	if err != nil {
		return "", fmt.Errorf("reading randomness for an id: %w", err)
	}
	return ID("_" + string(kind) + idEncoding().EncodeToString(b[:])), nil
}

// Kind returns the ID's kind letter, or 0 when the ID is malformed.
func (id ID) Kind() IDKind {
	if !id.wellFormed() {
		return 0
	}
	return IDKind(id[1])
}

// Valid reports whether id is a well-formed ID of the kind.
func (id ID) Valid(kind IDKind) bool { return id.Kind() == kind }

func (id ID) wellFormed() bool {
	if len(id) != idLen || id[0] != '_' {
		return false
	}
	switch IDKind(id[1]) {
	case KindSession, KindInstance, KindClient:
	default:
		return false
	}
	for i := 2; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

// CheckName reports why s cannot name a session, member, group, alert, or token label, or nil when it can. A name
// is 1 to 64 bytes, starts with an ASCII letter or digit, continues with letters, digits, '.', '_', or '-', and is
// not all digits (those are session numbers).
func CheckName(s string) error {
	if s == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(s) > MaxNameBytes {
		return fmt.Errorf("is longer than %d bytes", MaxNameBytes)
	}
	digits := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if c < '0' || c > '9' {
			digits = false
		}
		if i == 0 && !alnum {
			return fmt.Errorf("must start with a letter or digit")
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("may contain only letters, digits, '.', '_', and '-'")
		}
	}
	if digits {
		return fmt.Errorf("must not be all digits: those are session numbers")
	}
	return nil
}

// MemberName is the session name of a group member: "GROUP/MEMBER".
func MemberName(group, member string) string { return group + "/" + member }

// RefKind says how a session reference is resolved.
type RefKind int

// Reference kinds, in the order the resolver tries them.
const (
	RefID     RefKind = iota + 1 // a session ID: that session, running or ended
	RefNumber                    // a short number: the session that currently has it
	RefName                      // a name or GROUP/MEMBER: the running session with it, else the newest ended one
)

// Ref is a parsed session reference.
type Ref struct {
	Kind   RefKind
	ID     ID     // RefID
	Number int    // RefNumber
	Name   string // RefName: the full name, "GROUP/MEMBER" for members
	Group  string // RefName of a member: the group part
	Member string // RefName of a member: the member part
}

// ParseRef parses a session reference. Every component resolves references through this one contract:
//
//   - An ID ("_s" plus base32) names that session, running or ended, for as long as the server keeps it.
//   - Digits without a leading zero name the session with that short number. Numbers are small, assigned from 1 per
//     server instance, and reused only after their session is removed.
//   - A name names the running session with that name, else the most recently ended one with it. "GROUP/MEMBER"
//     names a group member the same way.
//
// A reference resolves once, when a request arrives (or when a service's Resolve is called); a long-running
// operation keeps acting on the session it resolved to even if the name moves to another session.
func ParseRef(s string) (Ref, error) {
	if strings.HasPrefix(s, "_") {
		id := ID(s)
		if !id.Valid(KindSession) {
			return Ref{}, fmt.Errorf("%q is not a valid session id", s)
		}
		return Ref{Kind: RefID, ID: id}, nil
	}
	if s != "" && s[0] >= '0' && s[0] <= '9' && strings.Trim(s, "0123456789") == "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 || s[0] == '0' {
			return Ref{}, fmt.Errorf("%q is not a valid session number", s)
		}
		return Ref{Kind: RefNumber, Number: n}, nil
	}
	if group, member, ok := strings.Cut(s, "/"); ok {
		if err := CheckName(group); err != nil {
			return Ref{}, fmt.Errorf("group name %q %w", group, err)
		}
		if err := CheckName(member); err != nil {
			return Ref{}, fmt.Errorf("member name %q %w", member, err)
		}
		return Ref{Kind: RefName, Name: s, Group: group, Member: member}, nil
	}
	if err := CheckName(s); err != nil {
		return Ref{}, fmt.Errorf("session name %q %w", s, err)
	}
	return Ref{Kind: RefName, Name: s}, nil
}

// String returns the reference as it was written.
func (r Ref) String() string {
	switch r.Kind {
	case RefID:
		return string(r.ID)
	case RefNumber:
		return strconv.Itoa(r.Number)
	default:
		return r.Name
	}
}
