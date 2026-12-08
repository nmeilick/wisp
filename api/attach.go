package api

import (
	"fmt"
	"time"
)

// AttachRole is a client's role on an attach stream.
type AttachRole string

// Attach roles; the zero value is viewer.
const (
	RoleViewer  AttachRole = "viewer"  // sees the terminal; counts as a viewer
	RoleWriter  AttachRole = "writer"  // sees and types; one writer per session at a time
	RolePreview AttachRole = "preview" // sees the terminal without counting as a viewer (thumbnails, recordings)
)

// OnSlow says what happens when an attach client reads too slowly and its queue overflows.
type OnSlow string

// Slow-client policies.
const (
	// OnSlowResync drops the queued output once about 1 MiB is queued and sends a reset with a fresh redraw. The
	// default for plain attaches.
	OnSlowResync OnSlow = "resync"
	// OnSlowEnd ends the stream with end reason too_slow once about 1 MiB is queued, so no output is ever skipped.
	OnSlowEnd OnSlow = "end"
	// OnSlowRetain keeps everything queued for the client up to the server's live retention (16 MiB unless the
	// server sets another), so a reader that falls behind loses nothing and goes on where it stopped. Past the
	// retention the queued frames are dropped, and the client gets a gap frame (to clients that take it) followed by
	// a reset with resync set; the stream never ends for being slow. The default with Timestamps.
	OnSlowRetain OnSlow = "retain"
)

// DefaultHeartbeat is the ping interval end-on-close streams must keep when Heartbeat is zero. A stream that misses
// three intervals counts as closed.
const DefaultHeartbeat = 10 * time.Second

// AttachOptions open an attach stream.
type AttachOptions struct {
	Role AttachRole `json:"role,omitzero"`
	// Force, for a writer, takes the role from the current writer instead of failing with busy.
	Force bool `json:"force,omitzero"`
	// Label is shown as the writer's label and in the client list.
	Label string `json:"label,omitzero"`
	// Cols and Rows, for a writer, resize the terminal before the first reset. Give both or neither.
	Cols int `json:"cols,omitzero"`
	Rows int `json:"rows,omitzero"`
	// From resumes at this output offset: when the server still holds the output from there, the stream starts with
	// that output and no reset; otherwise it starts with a reset as usual.
	From *uint64 `json:"from,omitzero"`
	// History puts up to this many rows of scrollback into the first reset's redraw.
	History int `json:"history,omitzero"`
	// RedrawOnResize sends a fresh reset after every size change.
	RedrawOnResize bool `json:"redraw_on_resize,omitzero"`
	// FilterQueries removes terminal queries (device attributes, cursor position reports, and similar) from the
	// output, for clients that are not terminals and must not answer them.
	FilterQueries bool `json:"filter_queries,omitzero"`
	// FilterStrict applies the strict profile of package vtfilter, which implies FilterQueries: of all strings
	// (OSC, DCS, APC, PM, SOS) only titles and hyperlinks pass, clipboard operations are removed whatever the
	// session's clipboard policy, and so are keyboard protocol changes and the modes that change what the terminal
	// sends as input (cursor and keypad keys, mouse, focus, and locator reporting, bracketed paste). For a viewer
	// that must not let the program reach past its picture.
	FilterStrict bool   `json:"filter_strict,omitzero"`
	OnSlow       OnSlow `json:"on_slow,omitzero"`
	// Timestamps sends output, input, and redraw as timestamped binary frames: the live recording stream.
	Timestamps bool `json:"timestamps,omitzero"`
	// Input also delivers what writers and batches typed, as input frames. Secret steps are left out. Unless
	// Passwords, typed lines follow the rules of a file recording (RecordingSpec): Secrets, SealKey, and
	// SecretPrompt choose what happens to suspected secrets, and the server's recording policy sets the floor. Marked
	// lines come as TypedLine frames to clients that list TypeTyped in Frames; other clients get unechoed lines as
	// plain input and never a suspected secret.
	Input        bool       `json:"input,omitzero"`
	Passwords    bool       `json:"passwords,omitzero"`
	Secrets      SecretMode `json:"secrets,omitzero"`
	SealKey      string     `json:"seal_key,omitzero"`
	SecretPrompt string     `json:"secret_prompt,omitzero"`
	// Respawn keeps the stream open when the program ends: the exit frame comes without an end frame, and when the
	// program starts again in the same session (Respawn), a respawn frame reports it. The stream then ends only with
	// the session (removed, shutdown) or for the reasons every stream may end. Not for writers or end-on-close
	// streams, whose roles end with the program.
	Respawn bool `json:"respawn,omitzero"`
	// EndOnClose makes the stream a lease: when it ends, by a close frame or three missed heartbeats, the session
	// stops (ended_by lease). A dropped connection alone does not end it before the heartbeats are missed.
	EndOnClose bool `json:"end_on_close,omitzero"`
	// Heartbeat is the ping interval an end-on-close client keeps; zero means DefaultHeartbeat.
	Heartbeat Duration `json:"heartbeat_ms,omitzero"`
	// RetainBytes, for a stream with OnSlowRetain, lowers how much it keeps queued for a slow reader below the
	// server's live retention. A manager lowers it further to what its caps on retained bytes leave (all streams
	// together, and each principal's share); past what the stream keeps, it reports a gap.
	RetainBytes int64 `json:"retain_bytes,omitzero"`
	// RequireNoBoxes, for a writer, refuses the writer role while a box (Spec.Over) is shown over the session or
	// starting over it, with code guard and guard "no_boxes", like Require.NoBoxes of a batch. The check and taking
	// the role happen at once. A box that opens later does not take the role back.
	RequireNoBoxes bool `json:"require_no_boxes,omitzero"`
	// Display marks the stream as typing on someone's behalf for a display of the session's group: its writer role
	// and typing then follow the group's GroupPolicy.Type, so "none" and "prompt" refuse the writer role. drawn's
	// group view leaves it unset, since the person at the keyboard types through its attaches.
	Display bool `json:"display,omitzero"`
	// Frames lists the optional frame types the client understands (such as TypeCommand); the server sends optional
	// frames only to clients that list them. It is the frames query parameter of WS {S}/attach; on a raw pipe,
	// Open.Frames fills it when it is empty.
	Frames []string `json:"frames,omitzero"`
	// Colors, for a writer, are the default colors of the terminal the client shows the session on, as AcquireOptions
	// describes (feature acquire.colors). In a query: colors=%23rrggbb,%23rrggbb (foreground, background; # escaped).
	Colors *Colors `json:"colors,omitzero"`
}

// MaxFrameTypes bounds the entries of AttachOptions.Frames and Open.Frames.
const MaxFrameTypes = 32

// Validate checks the options.
func (o AttachOptions) Validate(l Limits) error {
	if err := checkFrameTypes(o.Frames, "frames"); err != nil {
		return err
	}
	switch o.Role {
	case "", RoleViewer, RoleWriter, RolePreview:
	default:
		return Invalid("role", "unknown role %q", o.Role)
	}
	if o.Force && o.Role != RoleWriter {
		return Invalid("force", "force goes with role writer")
	}
	if (o.Cols == 0) != (o.Rows == 0) {
		return Invalid("cols", "give cols and rows together")
	}
	if o.Cols != 0 && o.Role != RoleWriter {
		return Invalid("cols", "only a writer sets the size")
	}
	if o.Cols < 0 || o.Cols > l.MaxCols || o.Rows < 0 || o.Rows > l.MaxRows {
		return Invalid("cols", "the size must be at most %dx%d", l.MaxCols, l.MaxRows)
	}
	if o.History < 0 {
		return Invalid("history", "must not be negative")
	}
	if o.RequireNoBoxes && o.Role != RoleWriter {
		return Invalid("require_no_boxes", "require_no_boxes goes with role writer")
	}
	if o.Colors != nil && o.Role != RoleWriter {
		return Invalid("colors", "colors go with role writer")
	}
	if err := checkColors(o.Colors, "colors"); err != nil {
		return err
	}
	if o.RetainBytes < 0 {
		return Invalid("retain_bytes", "must not be negative")
	}
	switch o.OnSlow {
	case "", OnSlowResync, OnSlowEnd, OnSlowRetain:
	default:
		return Invalid("on_slow", "unknown policy %q", o.OnSlow)
	}
	if o.Respawn && (o.Role == RoleWriter || o.EndOnClose) {
		return Invalid("respawn", "respawn goes with the viewer and preview roles, without end_on_close")
	}
	if o.Passwords && !o.Input {
		return Invalid("passwords", "passwords goes with input")
	}
	if (o.Secrets != "" || o.SealKey != "" || o.SecretPrompt != "") && !o.Input {
		return Invalid("secrets", "secrets, seal_key, and secret_prompt go with input")
	}
	if err := o.InputSpec().Validate(l); err != nil {
		return err
	}
	if err := checkLabel(o.Label, "label"); err != nil {
		return err
	}
	return checkHeartbeat(o.Heartbeat, o.EndOnClose, "heartbeat_ms")
}

func checkFrameTypes(frames []string, field string) error {
	if len(frames) > MaxFrameTypes {
		return Invalid(field, "lists at most %d frame types", MaxFrameTypes)
	}
	for i, f := range frames {
		if f == "" || len(f) > MaxNameBytes {
			return Invalid(fmt.Sprintf("%s[%d]", field, i), "a frame type is 1 to %d bytes", MaxNameBytes)
		}
	}
	return nil
}

// Acquire returns the acquire options of a writer's attach, which takes the role as it opens.
func (o AttachOptions) Acquire() AcquireOptions {
	return AcquireOptions{Force: o.Force, Label: o.Label, Cols: o.Cols, Rows: o.Rows, RequireNoBoxes: o.RequireNoBoxes,
		Colors: o.Colors}
}

// InputSpec returns the recording rules of the stream's typed input, as a cast recording spec with input.
func (o AttachOptions) InputSpec() RecordingSpec {
	return RecordingSpec{Input: true, Passwords: o.Passwords, Secrets: o.Secrets, SealKey: o.SealKey, SecretPrompt: o.SecretPrompt}
}

// WantsFrame reports whether the client listed the optional frame type.
func (o AttachOptions) WantsFrame(t string) bool {
	for _, f := range o.Frames {
		if f == t {
			return true
		}
	}
	return false
}

// SlowPolicy returns the effective OnSlow: the given one, else retain with Timestamps and resync without.
func (o AttachOptions) SlowPolicy() OnSlow {
	switch {
	case o.OnSlow != "":
		return o.OnSlow
	case o.Timestamps:
		return OnSlowRetain
	default:
		return OnSlowResync
	}
}

func checkLabel(s, field string) error {
	if len(s) > MaxLabelBytes || hasControl(s) {
		return Invalid(field, "must be at most %d bytes without control characters", MaxLabelBytes)
	}
	return nil
}

func checkHeartbeat(d Duration, endOnClose bool, field string) error {
	if d != 0 && !endOnClose {
		return Invalid(field, "a heartbeat goes with end_on_close")
	}
	if d != 0 && (d < Duration(time.Second) || d > Duration(5*time.Minute)) {
		return Invalid(field, "must be 1000 to 300000 ms")
	}
	return nil
}

// LeaseOptions open a lease stream: a stream that carries only heartbeats and keeps its session alive. Its end, by a
// close frame or three missed heartbeats, stops the session.
type LeaseOptions struct {
	Label     string   `json:"label,omitzero"`
	Heartbeat Duration `json:"heartbeat_ms,omitzero"`
}

// Validate checks the options.
func (o LeaseOptions) Validate() error {
	if err := checkLabel(o.Label, "label"); err != nil {
		return err
	}
	return checkHeartbeat(o.Heartbeat, true, "heartbeat_ms")
}

// FeedOptions open the feed stream of a bridge session. A close frame ends the bridge at once (ended_by
// feed_close). A feed that drops (the connection closes, or three heartbeats are missed) ends the bridge after Grace;
// during the grace window a new feed may connect and take over, and the bridge keeps running.
type FeedOptions struct {
	Heartbeat Duration `json:"heartbeat_ms,omitzero"`
	// Grace is how long a bridge outlives a dropped feed; zero ends it at once. At most Limits.MaxLifetime.
	Grace Duration `json:"grace_ms,omitzero"`
}

// Validate checks the options.
func (o FeedOptions) Validate(l Limits) error {
	if o.Grace > l.MaxLifetime {
		return Invalid("grace_ms", "must be at most %d ms", l.MaxLifetime.Millis())
	}
	return checkHeartbeat(o.Heartbeat, true, "heartbeat_ms")
}

// AcquireOptions ask for the writer role on an open attach stream (the Go form of the acquire frame).
type AcquireOptions struct {
	// Force takes the role from the current writer, who gets a writer frame (change taken) naming this client.
	Force bool `json:"force,omitzero"`
	// Label is shown as the writer's label.
	Label string `json:"label,omitzero"`
	// Cols and Rows resize the terminal once the role is held; both or neither.
	Cols int `json:"cols,omitzero"`
	Rows int `json:"rows,omitzero"`
	// RequireNoBoxes refuses the role while a box is shown over the session or starting over it, as
	// AttachOptions.RequireNoBoxes does.
	RequireNoBoxes bool `json:"require_no_boxes,omitzero"`
	// Colors are the default colors of the terminal the client shows the session on, as that terminal answered its
	// own OSC 10 and 11 queries; both "#rrggbb". Once the role is held, the session reports them to the program's
	// color queries (OSC 10, 11, and 12, whose cursor color is the foreground) in place of the server's defaults,
	// unless the session's spec set colors, and keeps them after the writer leaves until another writer brings
	// others. A writer may send them again with a later acquire. Only servers that list feature acquire.colors take
	// them.
	Colors *Colors `json:"colors,omitzero"`
}

// Frame returns the acquire frame that asks for the role with these options. Every client builds the frame here,
// so an option added later reaches the server on every path (TestAcquireFrameCarriesEveryOption).
func (o AcquireOptions) Frame(id uint64) Acquire {
	return Acquire{ID: id, Force: o.Force, Label: o.Label, Cols: o.Cols, Rows: o.Rows, RequireNoBoxes: o.RequireNoBoxes,
		Colors: o.Colors}
}

// Validate checks the options.
func (o AcquireOptions) Validate(l Limits) error {
	return ValidateFrame(StreamAttach, o.Frame(0), l)
}

// EventFilter selects what an events stream carries. Every zero field selects everything.
type EventFilter struct {
	// Sessions limits the stream to these session IDs.
	Sessions []ID `json:"sessions,omitzero"`
	// Match, Group, and Meta select sessions like a list Filter, also sessions that start or come to match later.
	Match string            `json:"match,omitzero"`
	Group string            `json:"group,omitzero"`
	Meta  map[string]string `json:"meta,omitzero"`
	// Sections limits upserts to these sections; upserts that change none of them are not sent.
	Sections []Section `json:"sections,omitzero"`
	// Kinds limits happened events to these kinds.
	Kinds []EventKind `json:"kinds,omitzero"`
	// Since resumes after the event with this cursor; a cursor the server no longer holds, or one from an earlier
	// manager, gets a resync and a fresh snapshot.
	Since string `json:"since,omitzero"`
}

// Validate checks the filter.
func (f EventFilter) Validate(l Limits) error {
	for i, id := range f.Sessions {
		if !id.Valid(KindSession) {
			return Invalid(fmt.Sprintf("sessions[%d]", i), "%q is not a session id", id)
		}
	}
	if err := (Filter{Match: f.Match, Group: f.Group, Meta: f.Meta}).Validate(l); err != nil {
		return err
	}
	for i, s := range f.Sections {
		if !s.Valid() {
			return Invalid(fmt.Sprintf("sections[%d]", i), "unknown section %q", s)
		}
	}
	for i, k := range f.Kinds {
		if !k.Valid() {
			return Invalid(fmt.Sprintf("kinds[%d]", i), "unknown event kind %q", k)
		}
	}
	return nil
}

// TopicRole is a client's role on a group's topics stream.
type TopicRole string

// Topic roles; the zero value is observer.
const (
	// TopicObserver receives emits and group state; it sends nothing.
	TopicObserver TopicRole = "observer"
	// TopicDisplay is a client showing the group to a person (an attach running the group's extensions). It receives
	// pushes and calls; while it holds the keyboard it may emit and call controllers.
	TopicDisplay TopicRole = "display"
	// TopicController drives the group: it pushes retained state, calls the keyboard display, and receives emits.
	TopicController TopicRole = "controller"
)

// TopicOptions open a group's topics stream.
type TopicOptions struct {
	Role  TopicRole `json:"role,omitzero"`
	Label string    `json:"label,omitzero"`
	// Keyboard, for a display, takes the group's keyboard when no other display holds it; with Force, also from
	// another display.
	Keyboard bool `json:"keyboard,omitzero"`
	Force    bool `json:"force,omitzero"`
	// Extensions, for a display, asks for the group's declared extensions with their sources in the ready frame. A
	// principal without the control action gets none, as it gets no keyboard.
	Extensions bool `json:"extensions,omitzero"`
}

// Validate checks the options.
func (o TopicOptions) Validate() error {
	switch o.Role {
	case "", TopicObserver, TopicDisplay, TopicController:
	default:
		return Invalid("role", "unknown role %q", o.Role)
	}
	if (o.Keyboard || o.Force) && o.Role != TopicDisplay {
		return Invalid("keyboard", "the keyboard belongs to displays")
	}
	if o.Force && !o.Keyboard {
		return Invalid("force", "force goes with keyboard")
	}
	return checkLabel(o.Label, "label")
}

// CheckTopic reports why s cannot name a topic, or nil: 1 to 128 bytes of UTF-8 without control characters.
func CheckTopic(s string) error {
	if s == "" || len(s) > MaxTopicBytes || hasControl(s) {
		return fmt.Errorf("a topic is 1 to %d bytes without control characters", MaxTopicBytes)
	}
	return nil
}
