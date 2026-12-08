package api

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Transport is where a session's terminal bytes come from.
type Transport string

// Transports.
const (
	TransportPTY    Transport = "pty"    // a program wisp starts on a pseudo-terminal (the default)
	TransportBridge Transport = "bridge" // bytes a client sends over the session's feed stream
)

// IfExists says what starting a session does when a running session already has the requested name.
type IfExists string

// IfExists policies; the zero value is IfExistsFail.
const (
	IfExistsFail    IfExists = "fail"    // fail with exists
	IfExistsKeep    IfExists = "keep"    // return the running session unchanged
	IfExistsReplace IfExists = "replace" // stop and remove the running session, then start the new one
	IfExistsSuffix  IfExists = "suffix"  // pick a free name by appending "-2", "-3", ...
)

// Spec describes a session to start. Its zero value is invalid only because a PTY session needs Program.Argv.
type Spec struct {
	// Name is the session's name; empty leaves it unnamed (it still has an ID and a number).
	Name     string   `json:"name,omitzero"`
	IfExists IfExists `json:"if_exists,omitzero"`
	// Group and Member put the session into a group: its name becomes "GROUP/MEMBER", and Name must be empty.
	Group  string `json:"group,omitzero"`
	Member string `json:"member,omitzero"`
	// Meta is caller-defined metadata, matched by list and event filters.
	Meta map[string]string `json:"meta,omitzero"`

	Transport Transport `json:"transport,omitzero"`
	// Program is what a PTY session runs; for a bridge, Argv is shown only and never executed.
	Program Program `json:"program,omitzero"`
	// ReadOnly, for a bridge, forwards no input and no resizes to the feed.
	ReadOnly bool `json:"read_only,omitzero"`

	// Cols and Rows are the terminal size; zero means DefaultCols and DefaultRows.
	Cols int `json:"cols,omitzero"`
	Rows int `json:"rows,omitzero"`
	// Scrollback is the history size in bytes; zero means the server's default.
	Scrollback int64 `json:"scrollback,omitzero"`
	// Colors are the default colors the terminal reports to the program.
	Colors *Colors `json:"colors,omitzero"`

	// Lease makes the session live only while a stream opened with end-on-close holds it: it ends unless such a
	// stream opens within 5 s, and when the last one closes or misses its heartbeats (ended_by "lease").
	Lease bool `json:"lease,omitzero"`
	// Lock locks the session at creation with the given tokens.
	Lock *LockSpec `json:"lock,omitzero"`
	// Record starts a recording before the program's first byte, exactly as a PUT of the recording would.
	Record *RecordingSpec `json:"record,omitzero"`
	// Alerts are named persistent conditions watched from the start.
	Alerts []Alert `json:"alerts,omitzero"`
	// Limits end the session after idle or total time.
	Limits SessionLimits `json:"limits,omitzero"`
	// Policy holds the session's opt-in capabilities.
	Policy Policy `json:"policy,omitzero"`
	// Over starts the session as a box drawn over another session (feature "over").
	Over *OverSpec `json:"over,omitzero"`
}

// Program is what a session runs.
type Program struct {
	// Argv is the program and its arguments; Argv[0] is looked up in PATH.
	Argv []string `json:"argv,omitzero"`
	// Env holds "NAME=value" entries. TERM is always set to wisp's terminal type.
	Env []string `json:"env,omitzero"`
	// InheritEnv starts from the server's environment, with Env applied on top; otherwise the environment is
	// exactly Env.
	InheritEnv bool `json:"inherit_env,omitzero"`
	// Dir is the working directory; empty means the server's.
	Dir string `json:"dir,omitzero"`
}

// Colors are the default foreground and background a terminal reports, as "#rrggbb" colors.
type Colors struct {
	Fg Color `json:"fg,omitzero"`
	Bg Color `json:"bg,omitzero"`
}

// checkColors requires both colors of c, when given, to be "#rrggbb".
func checkColors(c *Colors, field string) error {
	if c == nil {
		return nil
	}
	if _, _, _, ok := c.Fg.RGB(); !ok {
		return Invalid(field+".fg", "must be \"#rrggbb\"")
	}
	if _, _, _, ok := c.Bg.RGB(); !ok {
		return Invalid(field+".bg", "must be \"#rrggbb\"")
	}
	return nil
}

// SessionLimits end a session after a time.
type SessionLimits struct {
	// Idle stops the session after it had no viewer or writer attached (previews do not count) for this long.
	Idle Duration `json:"idle_ms,omitzero"`
	// Lifetime stops the session this long after its program started.
	Lifetime Duration `json:"lifetime_ms,omitzero"`
	// Memory caps the memory of the session's terminal engine in bytes (screen, scrollback, images): past it the
	// engine keeps working but drops what it cannot allocate. Zero takes the server's default (1 GiB unless the
	// host set another); otherwise MinMemoryCap to MaxMemoryCap.
	Memory int64 `json:"memory_bytes,omitzero"`
}

// Bounds of SessionLimits.Memory.
const (
	MinMemoryCap = 8 << 20
	MaxMemoryCap = 16 << 30
)

// Clipboard says whether a program's clipboard writes (OSC 52) reach attached clients.
type Clipboard string

// Clipboard policies. The zero value takes the server's default, which is ClipboardStrip unless the host changed it.
const (
	ClipboardStrip Clipboard = "strip" // remove OSC 52 writes from attach streams
	ClipboardAllow Clipboard = "allow" // pass them through
)

func (c Clipboard) valid() bool { return c == "" || c == ClipboardStrip || c == ClipboardAllow }

// Policy holds a session's opt-in capabilities; every zero value is the safe default.
type Policy struct {
	Clipboard Clipboard `json:"clipboard,omitzero"`
	// SelfMeta enables the self endpoint: the program gets a credential in its environment that may only set these
	// meta keys and the attention flag of its own session.
	SelfMeta []string `json:"self_meta,omitzero"`
	// Assistant says when input marked as an assistant's waits for people (feature assistant).
	Assistant AssistantPolicy `json:"assistant,omitzero"`
}

// Backdrop is what a box shows behind itself.
type Backdrop string

// Backdrops.
const (
	BackdropFrozen Backdrop = "frozen" // the underlying screen as it was when the box opened (the default)
	BackdropLive   Backdrop = "live"   // the underlying screen as it changes
)

// Grab says when a box takes the underlying session's keyboard.
type Grab string

// Grabs.
const (
	GrabPause Grab = "pause" // when a writer pauses typing (the default)
	GrabNow   Grab = "now"   // at once
	GrabNever Grab = "never" // never; the box only shows
)

// MaxUnseen is the longest OverSpec.Unseen: a day.
const MaxUnseen = Duration(24 * time.Hour)

// MaxBoxes is how many boxes a session has over it at most, running or starting.
const MaxBoxes = 16

// OverSpec starts a session as a box drawn over another session's attaches.
type OverSpec struct {
	Session  string   `json:"session"` // reference to the underlying session
	Title    string   `json:"title,omitzero"`
	Backdrop Backdrop `json:"backdrop,omitzero"`
	Grab     Grab     `json:"grab,omitzero"`
	// Unseen stops the box when it ran this long without anyone seeing it.
	Unseen Duration `json:"unseen_ms,omitzero"`
}

// Validate checks the spec against the limits.
func (s Spec) Validate(l Limits) error {
	if s.Name != "" {
		if err := CheckName(s.Name); err != nil {
			return Invalid("name", "name %v", err)
		}
	}
	switch s.IfExists {
	case "", IfExistsFail, IfExistsKeep, IfExistsReplace, IfExistsSuffix:
	default:
		return Invalid("if_exists", "unknown policy %q", s.IfExists)
	}
	if s.Member != "" && s.Group == "" {
		return Invalid("member", "member needs group")
	}
	if s.Group != "" && s.Member == "" {
		return Invalid("member", "a group session needs a member name")
	}
	if s.Group != "" {
		if err := CheckName(s.Group); err != nil {
			return Invalid("group", "group name %v", err)
		}
	}
	if s.Member != "" {
		if err := CheckName(s.Member); err != nil {
			return Invalid("member", "member name %v", err)
		}
		if s.Name != "" {
			return Invalid("name", "a group member is named GROUP/MEMBER; leave name empty")
		}
	}
	if err := checkMeta(s.Meta, "meta", l); err != nil {
		return err
	}
	switch s.Transport {
	case "", TransportPTY:
		if len(s.Program.Argv) == 0 {
			return Invalid("program.argv", "a pty session needs a program to run")
		}
		if s.ReadOnly {
			return Invalid("read_only", "read_only applies to bridges")
		}
	case TransportBridge:
		if len(s.Program.Env) > 0 || s.Program.InheritEnv || s.Program.Dir != "" {
			return Invalid("program", "a bridge runs nothing: only program.argv, for display, applies")
		}
		if s.Over != nil && s.ReadOnly {
			return Invalid("over", "a read-only bridge cannot be a box")
		}
	default:
		return Invalid("transport", "unknown transport %q", s.Transport)
	}
	if err := s.Program.validate("program", l); err != nil {
		return err
	}
	if s.Cols < 0 || s.Cols > l.MaxCols {
		return Invalid("cols", "must be 1 to %d", l.MaxCols)
	}
	if s.Rows < 0 || s.Rows > l.MaxRows {
		return Invalid("rows", "must be 1 to %d", l.MaxRows)
	}
	if s.Scrollback < 0 || s.Scrollback > l.MaxScrollback {
		return Invalid("scrollback", "must be at most %d bytes", l.MaxScrollback)
	}
	if err := checkColors(s.Colors, "colors"); err != nil {
		return err
	}
	if s.Lock != nil {
		if s.Lease || s.Transport == TransportBridge {
			return Invalid("lock", "leased and bridge sessions live only as long as their client; they are not locked")
		}
		if err := s.Lock.Validate("lock"); err != nil {
			return err
		}
	}
	if s.Record != nil {
		if err := s.Record.Validate(l); err != nil {
			return prefixed(err, "record")
		}
	}
	if err := ValidateAlerts(s.Alerts, "alerts", l); err != nil {
		return err
	}
	if err := s.Limits.validate("limits", l); err != nil {
		return err
	}
	if s.Over != nil {
		if s.Limits != (SessionLimits{}) {
			return Invalid("limits", "a box ends with its underlying session; it takes no limits")
		}
		if s.Group != "" {
			return Invalid("group", "a box belongs to the session it is shown over; it joins no group")
		}
		if s.Lease {
			return Invalid("lease", "a box ends with its underlying session; it takes no lease")
		}
		if s.Over.Unseen < 0 || s.Over.Unseen > MaxUnseen {
			return Invalid("over.unseen_ms", "must be 1 to %d ms (a day)", MaxUnseen.Millis())
		}
		if s.Over.Grab == GrabNever && s.Over.Backdrop != "" {
			return Invalid("over.backdrop", "a box with grab never takes no keyboard and has no backdrop")
		}
		if _, err := ParseRef(s.Over.Session); err != nil {
			return Invalid("over.session", "%v", err)
		}
		switch s.Over.Backdrop {
		case "", BackdropFrozen, BackdropLive:
		default:
			return Invalid("over.backdrop", "unknown backdrop %q", s.Over.Backdrop)
		}
		switch s.Over.Grab {
		case "", GrabPause, GrabNow, GrabNever:
		default:
			return Invalid("over.grab", "unknown grab %q", s.Over.Grab)
		}
	}
	if !s.Policy.Clipboard.valid() {
		return Invalid("policy.clipboard", "must be strip or allow")
	}
	for i, k := range s.Policy.SelfMeta {
		if err := checkMetaKey(k); err != nil {
			return Invalid(fmt.Sprintf("policy.self_meta[%d]", i), "meta key %v", err)
		}
	}
	return s.Policy.Assistant.validate("policy.assistant")
}

func (p Program) validate(field string, l Limits) error {
	if len(p.Argv) > l.MaxArgs {
		return Invalid(field+".argv", "takes at most %d entries", l.MaxArgs)
	}
	for i, a := range p.Argv {
		if strings.IndexByte(a, 0) >= 0 || !utf8.ValidString(a) {
			return Invalid(fmt.Sprintf("%s.argv[%d]", field, i), "must be UTF-8 without NUL bytes")
		}
	}
	if len(p.Argv) > 0 && p.Argv[0] == "" {
		return Invalid(field+".argv[0]", "the program name must not be empty")
	}
	if err := checkEnv(p.Env, field+".env", l); err != nil {
		return err
	}
	if strings.IndexByte(p.Dir, 0) >= 0 {
		return Invalid(field+".dir", "must not contain NUL bytes")
	}
	return nil
}

func checkEnv(env []string, field string, l Limits) error {
	if len(env) > l.MaxArgs {
		return Invalid(field, "takes at most %d entries", l.MaxArgs)
	}
	for i, e := range env {
		name, _, ok := strings.Cut(e, "=")
		if !ok || name == "" || strings.IndexByte(e, 0) >= 0 {
			return Invalid(fmt.Sprintf("%s[%d]", field, i), "must be NAME=value without NUL bytes")
		}
	}
	return nil
}

func (s SessionLimits) validate(field string, l Limits) error {
	if s.Idle > l.MaxLifetime {
		return Invalid(field+".idle_ms", "must be at most %d ms", l.MaxLifetime.Millis())
	}
	if s.Lifetime > l.MaxLifetime {
		return Invalid(field+".lifetime_ms", "must be at most %d ms", l.MaxLifetime.Millis())
	}
	if s.Memory != 0 && (s.Memory < MinMemoryCap || s.Memory > MaxMemoryCap) {
		return Invalid(field+".memory_bytes", "must be %d to %d bytes", MinMemoryCap, MaxMemoryCap)
	}
	return nil
}

func checkMeta(m map[string]string, field string, l Limits) error {
	if len(m) > l.MaxMetaKeys {
		return Invalid(field, "takes at most %d keys", l.MaxMetaKeys)
	}
	for k, v := range m {
		if err := checkMetaKey(k); err != nil {
			return Invalid(field+"."+k, "meta key %v", err)
		}
		if len(v) > MaxMetaValueBytes || !utf8.ValidString(v) {
			return Invalid(field+"."+k, "meta values are UTF-8 of at most %d bytes", MaxMetaValueBytes)
		}
	}
	return nil
}

// checkMetaKey allows the name characters plus ':' and '/', so keys can be namespaced ("host/role").
func checkMetaKey(k string) error {
	if k == "" || len(k) > MaxMetaKeyBytes {
		return fmt.Errorf("must be 1 to %d bytes", MaxMetaKeyBytes)
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._-:/", c) >= 0) {
			return fmt.Errorf("may contain only letters, digits, and . _ - : /")
		}
	}
	return nil
}

// StopOptions say how to stop a program. The zero value hangs up the terminal, then escalates.
type StopOptions struct {
	// Grace is how long the program gets after the hang-up (SIGHUP, then SIGTERM; on Windows the console close) before
	// it is killed; zero means the server's default of 2 s.
	Grace Duration `json:"grace_ms,omitzero"`
	// Kill kills the program tree at once.
	Kill bool `json:"kill,omitzero"`
}

// Validate checks the options; the grace period is at most Limits.MaxWait.
func (o StopOptions) Validate(l Limits) error {
	if o.Grace > l.MaxWait {
		return Invalid("grace_ms", "must be at most %d ms", l.MaxWait.Millis())
	}
	if o.Kill && o.Grace != 0 {
		return Invalid("grace_ms", "kill takes no grace period")
	}
	return nil
}

// RespawnOptions start the program of an ended session again in the same session: same ID, number, name, alerts,
// and terminal. Every zero field keeps the previous value; any non-zero Program field needs the spawn action.
type RespawnOptions struct {
	// Program replaces what runs. Argv empty keeps the previous argv; Env nil keeps the previous environment, while an
	// empty non-nil Env (JSON []) clears it.
	Program Program `json:"program,omitzero"`
	// Meta is merged into the session's meta like a PATCH.
	Meta map[string]*string `json:"meta,omitzero"`
}

// Validate checks the options.
func (r RespawnOptions) Validate(l Limits) error {
	if err := r.Program.validate("program", l); err != nil {
		return err
	}
	return checkMetaPatch(r.Meta, "meta", l)
}

// Changes reports whether the options change what runs, which needs the spawn action.
func (r RespawnOptions) Changes() bool {
	return len(r.Program.Argv) > 0 || r.Program.Env != nil || r.Program.InheritEnv || r.Program.Dir != ""
}

// RemoveOptions say how to remove a session or group.
type RemoveOptions struct {
	// Force stops what still runs first; without it, removing a running session fails with running.
	Force bool `json:"force,omitzero"`
	// BreakLock removes a locked session without its token, stopping it first (feature locks). It is allowed only
	// to the server's own user on the local socket (api.ActionBreakLock), never reveals the session's content, and
	// is logged. Group members and groups are not removed this way.
	BreakLock bool `json:"break_lock,omitzero"`
}

// SessionPatch is a JSON merge patch (RFC 7396) on a session: absent members stay, null resets.
type SessionPatch struct {
	// Name renames the session; "" or null removes the name. Group members cannot be renamed.
	Name Opt[string] `json:"name,omitzero"`
	// Meta sets keys; a null value deletes the key.
	Meta map[string]*string `json:"meta,omitzero"`
	// Attention sets the attention flag text; "" or null clears it.
	Attention Opt[string] `json:"attention,omitzero"`
	// Paused pauses (true) or resumes (false or null) the session's assistants; it needs operate, so an assistant
	// cannot resume itself (feature assistant).
	Paused Opt[bool] `json:"paused,omitzero"`
	// Suggestion sets the session's open input proposal (action suggest); null withdraws it (feature assistant).
	Suggestion Opt[Suggestion] `json:"suggestion,omitzero"`
}

// Validate checks the patch.
func (p SessionPatch) Validate(l Limits) error {
	if p.Name.Set && p.Name.Value != "" {
		if err := CheckName(p.Name.Value); err != nil {
			return Invalid("name", "name %v", err)
		}
	}
	if len(p.Attention.Value) > MaxMetaValueBytes || !utf8.ValidString(p.Attention.Value) {
		return Invalid("attention", "must be UTF-8 of at most %d bytes", MaxMetaValueBytes)
	}
	if p.Suggestion.Set && p.Suggestion.Value != (Suggestion{}) {
		if err := p.Suggestion.Value.Validate(); err != nil {
			return prefixed(err, "suggestion")
		}
	}
	return checkMetaPatch(p.Meta, "meta", l)
}

func checkMetaPatch(m map[string]*string, field string, l Limits) error {
	if len(m) > l.MaxMetaKeys {
		return Invalid(field, "takes at most %d keys", l.MaxMetaKeys)
	}
	for k, v := range m {
		if err := checkMetaKey(k); err != nil {
			return Invalid(field+"."+k, "meta key %v", err)
		}
		if v != nil && (len(*v) > MaxMetaValueBytes || !utf8.ValidString(*v)) {
			return Invalid(field+"."+k, "meta values are UTF-8 of at most %d bytes", MaxMetaValueBytes)
		}
	}
	return nil
}

// SelfPatch is the body of PATCH /v1/self: a program inside a session, holding its self credential, sets the meta
// keys its session's Policy.SelfMeta allows and the attention flag. GET /v1/self returns the session object. The self
// credential reaches only its own session, on local listeners only.
type SelfPatch struct {
	// Meta sets keys; a null value deletes the key. Every key must be in the allowlist.
	Meta map[string]*string `json:"meta,omitzero"`
	// Attention sets the attention flag text; "" or null clears it.
	Attention Opt[string] `json:"attention,omitzero"`
}

// Validate checks the patch against the session's allowlist of meta keys.
func (p SelfPatch) Validate(allowed []string, l Limits) error {
	if err := (SessionPatch{Meta: p.Meta, Attention: p.Attention}).Validate(l); err != nil {
		return err
	}
	for k := range p.Meta {
		ok := false
		for _, a := range allowed {
			ok = ok || a == k
		}
		if !ok {
			e := Errorf(CodeForbidden, "meta key %q is not allowed for the self endpoint", k)
			e.Field = "meta." + k
			return e
		}
	}
	return nil
}

// Ack acknowledges what a client has shown a person, so attention counters read as seen. Each zero field
// acknowledges the current value; an empty Ack acknowledges everything.
type Ack struct {
	Seq           uint64 `json:"seq,omitzero"`           // changes up to this seq, including an end at or before it
	Bells         uint64 `json:"bells,omitzero"`         // bells up to this count
	Notifications uint64 `json:"notifications,omitzero"` // notifications up to this count
	Hit           uint64 `json:"hit,omitzero"`           // alert hits up to this number
}

// Filter selects sessions for a list. Every zero field matches everything.
type Filter struct {
	// Match is a glob on session names ("ci-*", "dev/*"); "*" does not match unnamed sessions.
	Match string `json:"match,omitzero"`
	Group string `json:"group,omitzero"`
	State State  `json:"state,omitzero"`
	// Meta matches sessions that have every given pair.
	Meta map[string]string `json:"meta,omitzero"`
}

// Validate checks the filter.
func (f Filter) Validate(l Limits) error {
	if err := checkGlob(f.Match, "match"); err != nil {
		return err
	}
	switch f.State {
	case "", StatePending, StateRunning, StateEnded, StateLost:
	default:
		return Invalid("state", "unknown state %q", f.State)
	}
	return checkMeta(f.Meta, "meta", l)
}

func checkGlob(g, field string) error {
	if len(g) > 2*MaxNameBytes+1 {
		return Invalid(field, "is too long")
	}
	for i := 0; i < len(g); i++ {
		c := g[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._-/*?", c) >= 0) {
			return Invalid(field, "a glob takes name characters, '/', '*', and '?'")
		}
	}
	return nil
}

// CommandsQuery selects command records.
type CommandsQuery struct {
	// Last returns at most this many of the newest records; zero means all the session keeps.
	Last int `json:"last,omitzero"`
	// After returns only records numbered above it.
	After uint64 `json:"after,omitzero"`
}

// Validate checks the query.
func (q CommandsQuery) Validate() error {
	if q.Last < 0 {
		return Invalid("last", "must not be negative")
	}
	return nil
}
