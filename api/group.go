package api

import (
	"fmt"
	"time"
)

// A group is a label on sessions plus a set of topics on the manager. Sessions join a group with Spec.Group and
// Spec.Member; a declarative GroupSpec (PUT) additionally lists the members' commands, the group's policy, its
// extensions, and its lock. A group without a spec exists while it has sessions; a group with a spec exists until it
// is deleted.

// GroupSpec declares a group. A PUT makes the group match it: members it no longer lists are stopped and removed,
// listed members that are not running are started unless Later is set.
type GroupSpec struct {
	Members []MemberSpec `json:"members,omitzero"`
	Policy  GroupPolicy  `json:"policy,omitzero"`
	// Extensions run in every display of the group (feature "extensions").
	Extensions []Extension `json:"extensions,omitzero"`
	// Lock locks the group at creation; a PUT that adds a lock to an existing open group fails with conflict.
	Lock *LockSpec `json:"lock,omitzero"`
	// IfExists says what the PUT does to a group that exists already. Empty makes the group match the spec.
	// IfExistsKeep makes the PUT create-only: it never stops, removes, or restarts a session. A declared group is
	// returned unchanged; a group that exists only through its sessions' label is declared with the spec, its
	// sessions stay as they are whether listed or not, and listed members without a session start unless Later. The
	// field is not kept in the declaration.
	IfExists IfExists `json:"if_exists,omitzero"`
}

// MemberSpec is one listed member: a command the group may run under a member name.
type MemberSpec struct {
	Member  string  `json:"member"`
	Program Program `json:"program"`
	// Later lists the member without starting it; displays or controllers start it when needed.
	Later bool `json:"later,omitzero"`
	// Cols and Rows size the member's terminal; zero means the defaults.
	Cols int `json:"cols,omitzero"`
	Rows int `json:"rows,omitzero"`
}

// GroupPolicy limits what the group's displays and extensions may do. Values only go down after creation: a PUT
// that raises one needs the group.define action.
type GroupPolicy struct {
	// Start: "listed" lets displays start listed members (the default); "none" forbids it.
	Start string `json:"start,omitzero"`
	// Read: "screen" lets extensions read members' screens (the default); "none" forbids it.
	Read string `json:"read,omitzero"`
	// Type: what displays and extensions may type into members on someone's behalf: "free" (the default), "keys"
	// (keys and input while the terminal echoes), "prompt" (one pasted line at a shell prompt, no writer role), or
	// "none". The server applies it to input a display marks as its own (Batch.Display, AttachOptions.Display), which
	// extensions, and keys they pass in drawn's group views, are; it never limits the person at the keyboard, whose
	// own typing in a group view goes unmarked. Input without the mark is judged by the principal's rights on the
	// session alone.
	Type string `json:"type,omitzero"`
	// Manage: "remove" lets displays remove members (the default); "none" forbids it.
	Manage string `json:"manage,omitzero"`
	// Clipboard is the members' clipboard policy on displays.
	Clipboard Clipboard `json:"clipboard,omitzero"`
}

// StateTopicPrefix starts the topics that hold an extension's persistent state: the extension named NAME keeps its
// state, a JSON object, as the retained push of topic StateTopicPrefix+NAME. Unlike other topics, the display
// holding the keyboard may push these, so the state survives the display and reaches the next one.
const StateTopicPrefix = "wisp.state/"

// Extension is code run by the group's displays.
type Extension struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// Validate checks the spec.
func (g GroupSpec) Validate(l Limits) error {
	if len(g.Members) > l.MaxMembers {
		return Invalid("members", "takes at most %d members", l.MaxMembers)
	}
	seen := map[string]bool{}
	for i, m := range g.Members {
		f := fmt.Sprintf("members[%d]", i)
		if err := CheckName(m.Member); err != nil {
			return Invalid(f+".member", "member name %v", err)
		}
		if seen[m.Member] {
			return Invalid(f+".member", "member %q is listed twice", m.Member)
		}
		seen[m.Member] = true
		if len(m.Program.Argv) == 0 {
			return Invalid(f+".program.argv", "a listed member needs a program")
		}
		if err := m.Program.validate(f+".program", l); err != nil {
			return err
		}
		if m.Cols < 0 || m.Cols > l.MaxCols || m.Rows < 0 || m.Rows > l.MaxRows {
			return Invalid(f+".cols", "the size must be at most %dx%d", l.MaxCols, l.MaxRows)
		}
	}
	p := g.Policy
	if !oneOf(p.Start, "", "listed", "none") {
		return Invalid("policy.start", "must be listed or none")
	}
	if !oneOf(p.Read, "", "screen", "none") {
		return Invalid("policy.read", "must be screen or none")
	}
	if !oneOf(p.Type, "", "free", "keys", "prompt", "none") {
		return Invalid("policy.type", "must be free, keys, prompt, or none")
	}
	if !oneOf(p.Manage, "", "remove", "none") {
		return Invalid("policy.manage", "must be remove or none")
	}
	if !p.Clipboard.valid() {
		return Invalid("policy.clipboard", "must be strip or allow")
	}
	names := map[string]bool{}
	var total int64
	for i, e := range g.Extensions {
		f := fmt.Sprintf("extensions[%d]", i)
		if err := CheckName(e.Name); err != nil {
			return Invalid(f+".name", "extension name %v", err)
		}
		if names[e.Name] {
			return Invalid(f+".name", "extension %q is listed twice", e.Name)
		}
		names[e.Name] = true
		if int64(len(e.Source)) > l.MaxRequestBytes {
			return Invalid(f+".source", "is too large")
		}
		total += int64(len(e.Source))
	}
	// Displays get every source in one ready frame; half a frame leaves room for JSON's escapes.
	if total > l.MaxFrameBytes/2 {
		return Invalid("extensions", "the sources take at most %d bytes together", l.MaxFrameBytes/2)
	}
	if g.IfExists != "" && g.IfExists != IfExistsKeep {
		return Invalid("if_exists", "must be keep or empty")
	}
	if g.Lock != nil {
		return g.Lock.Validate("lock")
	}
	return nil
}

func oneOf(s string, values ...string) bool {
	for _, v := range values {
		if s == v {
			return true
		}
	}
	return false
}

// GroupInfo describes a group.
type GroupInfo struct {
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	// Declared reports a group made by a PUT; otherwise it exists only through its sessions' label.
	Declared bool         `json:"declared,omitzero"`
	Locked   bool         `json:"locked,omitzero"`
	Members  []MemberSpec `json:"members,omitzero"`
	Policy   GroupPolicy  `json:"policy"`
	// Extensions lists the extensions by name with the SHA-256 of their source, never the source.
	Extensions []ExtensionInfo `json:"extensions,omitzero"`
	// Sessions are the group's sessions, running and ended.
	Sessions []GroupSession `json:"sessions"`
	// Topics are the topics with retained pushes.
	Topics []string   `json:"topics,omitzero"`
	State  GroupState `json:"state"`
}

// ExtensionInfo identifies an extension without its source.
type ExtensionInfo struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// GroupSession is a session as a group lists it.
type GroupSession struct {
	ID     ID     `json:"id"`
	Member string `json:"member"`
	Number int    `json:"number"`
	State  State  `json:"state"`
}
